package meta

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	dbent "github.com/eimsound/lazy-observe/internal/db/ent"
	"github.com/eimsound/lazy-observe/internal/db/ent/issue"
	"github.com/eimsound/lazy-observe/internal/errortrack"
)

func TestIssueAggregationLifecycleAndIsolation(t *testing.T) {
	forEachDialect(t, testIssueAggregationLifecycleAndIsolation)
}

func testIssueAggregationLifecycleAndIsolation(t *testing.T, store *Store) {
	ctx := context.Background()
	p1, _ := store.CreateProject(ctx, "One", "one")
	p2, _ := store.CreateProject(ctx, "Two", "two")
	now := time.Now().UTC().Truncate(time.Millisecond)
	delta := errortrack.IssueDelta{
		ProjectID:   p1.ID,
		Fingerprint: "same",
		Title:       "Type: value 1",
		Level:       "error",
		Count:       3,
		SessionBits: 3,
		FirstSeen:   now,
		LastSeen:    now,
		LastEventID: "e3",
		AcceptedAt:  now,
	}
	changes, err := store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{delta})
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Kind != "new_issue" || changes[0].Title != delta.Title {
		t.Fatalf("new issue changes=%#v", changes)
	}
	rows, err := store.ListIssues(ctx, p1.ID, IssueListOptions{})
	if err != nil || len(rows) != 1 || rows[0].Count != 3 || rows[0].UserCount != 2 {
		t.Fatalf("initial rows=%#v err=%v", rows, err)
	}
	total, err := store.CountIssues(ctx, p1.ID, IssueListOptions{})
	if err != nil || total != 1 {
		t.Fatalf("initial total=%d err=%v", total, err)
	}
	issueID := rows[0].ID
	dbNow := now.Add(30 * time.Second)
	store.SetDatabaseClockForTest(func() time.Time { return dbNow })
	t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })
	if _, err := store.SetIssueStatus(ctx, p1.ID, issueID, "resolved"); err != nil {
		t.Fatal(err)
	}
	delta.Count, delta.LastSeen, delta.LastEventID = 1, now.Add(time.Minute), "e4"
	delta.AcceptedAt = now.Add(time.Minute)
	dbNow = delta.AcceptedAt.Add(time.Second)
	changes, err = store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{delta})
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Kind != "regression" || changes[0].IssueID != issueID {
		t.Fatalf("regression changes=%#v", changes)
	}
	resolved, _ := store.GetIssue(ctx, p1.ID, issueID)
	if resolved.Status != "open" || resolved.Count != 4 || resolved.RegressedAt == nil {
		t.Fatalf("regressed issue=%#v", resolved)
	}
	dbNow = now.Add(90 * time.Second)
	if _, err := store.SetIssueStatus(ctx, p1.ID, issueID, "ignored"); err != nil {
		t.Fatal(err)
	}
	delta.LastSeen, delta.LastEventID = now.Add(2*time.Minute), "e5"
	delta.AcceptedAt = now.Add(2 * time.Minute)
	dbNow = delta.AcceptedAt.Add(time.Second)
	changes, err = store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{delta})
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 0 {
		t.Fatalf("ignored issue changes=%#v", changes)
	}
	ignored, _ := store.GetIssue(ctx, p1.ID, issueID)
	if ignored.Status != "ignored" || ignored.Count != 5 {
		t.Fatalf("ignored issue=%#v", ignored)
	}
	other, err := store.ListIssues(ctx, p2.ID, IssueListOptions{})
	if err != nil || len(other) != 0 {
		t.Fatalf("cross-project rows=%#v err=%v", other, err)
	}
	otherTotal, err := store.CountIssues(ctx, p2.ID, IssueListOptions{})
	if err != nil || otherTotal != 0 {
		t.Fatalf("cross-project total=%d err=%v", otherTotal, err)
	}

	concurrent, err := store.CreateProject(ctx, "Concurrent", "concurrent")
	if err != nil {
		t.Fatal(err)
	}
	const writers = 20
	writersStores := []*Store{store}
	if store.dialect == "postgres" {
		second, openErr := OpenStore(ctx, store.dbURL)
		if openErr != nil {
			t.Fatal(openErr)
		}
		defer second.Close()
		writersStores = append(writersStores, second)
	}
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			writer := writersStores[i%len(writersStores)]
			_, err := writer.ApplyIssueDeltas(
				ctx,
				[]errortrack.IssueDelta{
					{
						ProjectID:   concurrent.ID,
						Fingerprint: "read-committed",
						Title:       "Concurrent",
						Level:       "error",
						Count:       1,
						SessionBits: uint64(1) << (i % 10),
						FirstSeen:   now,
						LastSeen:    now.Add(time.Duration(i) * time.Microsecond),
						LastEventID: fmt.Sprint(i),
						AcceptedAt:  now.Add(time.Duration(i) * time.Microsecond),
					},
				},
			)
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	concurrentRows, err := store.ListIssues(ctx, concurrent.ID, IssueListOptions{})
	if err != nil || len(concurrentRows) != 1 || concurrentRows[0].Count != writers {
		t.Fatalf("concurrent issue rows=%#v err=%v", concurrentRows, err)
	}
}

func TestIssueRegressionUsesAcceptedAtCutoff(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "Acceptance Cutoff", "acceptance-cutoff")
		if err != nil {
			t.Fatal(err)
		}
		base := time.Now().UTC().Truncate(time.Millisecond)
		dbNow := base.Add(2 * time.Second)
		store.SetDatabaseClockForTest(func() time.Time { return dbNow })
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })
		initial := errortrack.IssueDelta{
			ProjectID: project.ID, Fingerprint: "cutoff", Title: "CutoffError: boom", Level: "error",
			Count: 1, FirstSeen: base, LastSeen: base, LastEventID: "cutoff-initial",
			AcceptedAt: base.Add(time.Second),
		}
		changes, err := store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{initial})
		if err != nil || len(changes) != 1 {
			t.Fatalf("initial changes=%#v err=%v", changes, err)
		}
		issueID := changes[0].IssueID
		created, err := store.GetIssue(ctx, project.ID, issueID)
		if err != nil || !created.StatusChangedAt.Equal(dbNow) {
			t.Fatalf("created issue=%#v err=%v", created, err)
		}

		resolvedAt := base.Add(10 * time.Second)
		dbNow = resolvedAt
		if _, err := store.SetIssueStatus(ctx, project.ID, issueID, "resolved"); err != nil {
			t.Fatal(err)
		}
		backlog := initial
		backlog.Count = 1
		backlog.FirstSeen = base.Add(-time.Second)
		backlog.LastSeen = base.Add(-time.Second)
		backlog.LastEventID = "accepted-before-resolve"
		backlog.AcceptedAt = resolvedAt.Add(-time.Millisecond)
		dbNow = resolvedAt.Add(time.Minute)
		changes, err = store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{backlog})
		if err != nil || len(changes) != 0 {
			t.Fatalf("older accepted backlog changes=%#v err=%v", changes, err)
		}
		stillResolved, err := store.GetIssue(ctx, project.ID, issueID)
		if err != nil || stillResolved.Status != "resolved" || stillResolved.Count != 2 ||
			!stillResolved.StatusChangedAt.Equal(resolvedAt) {
			t.Fatalf("older accepted backlog issue=%#v err=%v", stillResolved, err)
		}

		firstRegression := initial
		firstRegression.Count = 1
		firstRegression.FirstSeen = base.Add(11 * time.Second)
		firstRegression.LastSeen = base.Add(11 * time.Second)
		firstRegression.LastEventID = "accepted-after-resolve-1"
		firstRegression.AcceptedAt = resolvedAt.Add(time.Millisecond)
		dbNow = resolvedAt.Add(2 * time.Minute)
		secondRegression := firstRegression
		secondRegression.LastSeen = base.Add(12 * time.Second)
		secondRegression.LastEventID = "accepted-after-resolve-2"
		secondRegression.AcceptedAt = resolvedAt.Add(2 * time.Millisecond)
		changes, err = store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{firstRegression, secondRegression})
		if err != nil || len(changes) != 1 || changes[0].Kind != "regression" {
			t.Fatalf("later accepted regressions=%#v err=%v", changes, err)
		}
		regressed, err := store.GetIssue(ctx, project.ID, issueID)
		if err != nil || regressed.Status != "open" || regressed.Count != 4 ||
			!regressed.StatusChangedAt.Equal(dbNow) {
			t.Fatalf("regressed issue=%#v err=%v", regressed, err)
		}

		ignoredAt := base.Add(4 * time.Minute)
		dbNow = ignoredAt
		if _, err := store.SetIssueStatus(ctx, project.ID, issueID, "ignored"); err != nil {
			t.Fatal(err)
		}
		ignoredEvent := secondRegression
		ignoredEvent.LastEventID = "accepted-after-ignore"
		ignoredEvent.AcceptedAt = ignoredAt.Add(time.Millisecond)
		dbNow = ignoredAt.Add(time.Minute)
		changes, err = store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{ignoredEvent})
		ignored, getErr := store.GetIssue(ctx, project.ID, issueID)
		if err != nil || getErr != nil || len(changes) != 0 || ignored.Status != "ignored" || ignored.Count != 5 ||
			!ignored.StatusChangedAt.Equal(ignoredAt) {
			t.Fatalf("ignored event changes=%#v issue=%#v err=%v get_err=%v", changes, ignored, err, getErr)
		}
	})
}

func TestSetIssuesStatusHandlesLeadingZeroAndListIssuesHandlesOverflowPage(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "Edge", "edge")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		changes, err := store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{
			{
				ProjectID: project.ID, Fingerprint: "fp-1", Title: "One", Level: "error",
				Count: 1, FirstSeen: now, LastSeen: now, LastEventID: "e1", AcceptedAt: now,
			},
			{
				ProjectID: project.ID, Fingerprint: "fp-2", Title: "Two", Level: "error",
				Count: 1, FirstSeen: now, LastSeen: now, LastEventID: "e2", AcceptedAt: now,
			},
		})
		if err != nil || len(changes) != 2 {
			t.Fatalf("changes=%#v err=%v", changes, err)
		}
		cutoff := now.Add(time.Hour)
		store.SetDatabaseClockForTest(func() time.Time { return cutoff })
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })
		updated, err := store.SetIssuesStatus(
			ctx,
			project.ID,
			[]int{0, changes[0].IssueID, changes[1].IssueID},
			"resolved",
		)
		if err != nil || updated != 2 {
			t.Fatalf("SetIssuesStatus with leading zero updated=%d want 2 err=%v", updated, err)
		}
		for _, change := range changes {
			row, err := store.GetIssue(ctx, project.ID, change.IssueID)
			if err != nil || row.Status != "resolved" || row.StatusChangedAt != cutoff {
				t.Fatalf("batch status=%v cutoff=%v err=%v", row.Status, row.StatusChangedAt, err)
			}
		}
		rows, err := store.ListIssues(ctx, project.ID, IssueListOptions{Page: math.MaxInt})
		if err != nil || len(rows) != 0 {
			t.Fatalf("ListIssues with MaxInt page rows=%#v err=%v", rows, err)
		}
	})
}

func TestSaveIssueAnalysisConcurrencyAndRejectsStaleOverwrite(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		p, err := store.CreateProject(ctx, "IssueAI", "issue-ai-meta")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		changes, err := store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{{
			ProjectID:   p.ID,
			Fingerprint: "fp-analysis",
			Title:       "boom",
			Level:       "error",
			Count:       1,
			SessionBits: 1,
			FirstSeen:   now,
			LastSeen:    now,
			LastEventID: "ev-1",
			AcceptedAt:  now,
		}})
		if err != nil || len(changes) != 1 {
			t.Fatalf("ApplyIssueDeltas changes=%#v err=%v", changes, err)
		}
		issueID := changes[0].IssueID

		newerAt := now.Add(2 * time.Minute)
		olderAt := now.Add(time.Minute)
		saved, err := store.SaveIssueAnalysis(ctx, p.ID, issueID, map[string]any{"summary": "newer"}, newerAt)
		if err != nil || saved.AIAnalysis["summary"] != "newer" {
			t.Fatalf("save newer analysis got=%#v err=%v", saved, err)
		}
		kept, err := store.SaveIssueAnalysis(ctx, p.ID, issueID, map[string]any{"summary": "stale"}, olderAt)
		if err != nil {
			t.Fatalf("save older analysis err=%v", err)
		}
		if kept.AIAnalysis["summary"] != "newer" {
			t.Fatalf("stale analysis overwrote newer result: %#v", kept.AIAnalysis)
		}

		var wg sync.WaitGroup
		errs := make(chan error, 16)
		for i := range 8 {
			wg.Add(2)
			go func(idx int) {
				defer wg.Done()
				_, saveErr := store.SaveIssueAnalysis(
					ctx,
					p.ID,
					issueID,
					map[string]any{"summary": fmt.Sprintf("run-%d", idx)},
					newerAt.Add(time.Duration(idx+1)*time.Second),
				)
				if saveErr != nil {
					errs <- saveErr
				}
			}(i)
			go func(idx int) {
				defer wg.Done()
				ts := now.Add(time.Duration(idx+1) * time.Second)
				_, deltaErr := store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{{
					ProjectID:   p.ID,
					Fingerprint: "fp-analysis",
					Title:       "boom",
					Level:       "error",
					Count:       1,
					SessionBits: 1,
					FirstSeen:   now,
					LastSeen:    ts,
					LastEventID: fmt.Sprintf("ev-%d", idx+2),
					AcceptedAt:  ts,
				}})
				if deltaErr != nil {
					errs <- deltaErr
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for runErr := range errs {
			t.Fatalf("concurrent issue update/save error: %v", runErr)
		}
	})
}

func TestPostgresIssueWritesBypassProcessIssueMutexAndAvoidMultiDeltaDeadlock(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		p, err := store.CreateProject(ctx, "MultiDelta", "multi-delta")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		// Opposite-order multi-delta batches must not deadlock on PostgreSQL row locks.
		var wg sync.WaitGroup
		errs := make(chan error, 12)
		for i := range 12 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				a := errortrack.IssueDelta{
					ProjectID: p.ID, Fingerprint: "fp-alpha", Title: "Alpha", Level: "error",
					Count: 1, FirstSeen: now, LastSeen: now.Add(time.Duration(idx) * time.Millisecond),
					LastEventID: fmt.Sprintf("a-%d", idx), AcceptedAt: now,
				}
				b := errortrack.IssueDelta{
					ProjectID: p.ID, Fingerprint: "fp-beta", Title: "Beta", Level: "error",
					Count: 1, FirstSeen: now, LastSeen: now.Add(time.Duration(idx) * time.Millisecond),
					LastEventID: fmt.Sprintf("b-%d", idx), AcceptedAt: now,
				}
				batch := []errortrack.IssueDelta{a, b}
				if idx%2 == 1 {
					batch = []errortrack.IssueDelta{b, a}
				}
				_, runErr := store.ApplyIssueDeltas(ctx, batch)
				errs <- runErr
			}(i)
		}
		wg.Wait()
		close(errs)
		for runErr := range errs {
			if runErr != nil {
				t.Fatalf("concurrent multi-delta ApplyIssueDeltas failed: %v", runErr)
			}
		}
		rows, err := store.ListIssues(ctx, p.ID, IssueListOptions{})
		if err != nil || len(rows) != 2 || rows[0].Count != 12 || rows[1].Count != 12 {
			t.Fatalf("multi-delta rows=%#v err=%v", rows, err)
		}

		// On PostgreSQL, holding the SQLite-only process mutex must not block issue writes.
		if store.dialect == "postgres" {
			store.issueMu.Lock()
			defer store.issueMu.Unlock()
			done := make(chan error, 1)
			go func() {
				_, runErr := store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{{
					ProjectID: p.ID, Fingerprint: "fp-pg-unlocked", Title: "PGUnlocked", Level: "error",
					Count: 1, FirstSeen: now, LastSeen: now, LastEventID: "pg-1", AcceptedAt: now,
				}})
				done <- runErr
			}()
			select {
			case runErr := <-done:
				if runErr != nil {
					t.Fatalf("PG ApplyIssueDeltas failed: %v", runErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("PostgreSQL ApplyIssueDeltas blocked on process-wide issueMu")
			}
		}
	})
}

func TestSaveIssueAnalysisClearsJobID(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := t.Context()
		p, err := store.CreateProject(ctx, "Projection", "projection")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Second)
		id := seedIssueForAITest(t, store, p.ID, "projection", issue.StatusOpen, now)
		jobID, _ := seedFullIssueAIJobGraph(t, store, p.ID, id, "projection", nil, now)
		save := func(at time.Time) {
			t.Helper()
			if _, err := store.SaveIssueAnalysis(ctx, p.ID, id, map[string]any{"summary": "manual"}, at); err != nil {
				t.Fatal(err)
			}
		}
		// The succeeded job published at now + 1s.
		save(now)
		row, err := store.client.Issue.Get(ctx, id)
		if err != nil || row.AiAnalysisJobID == nil || *row.AiAnalysisJobID != jobID ||
			row.AiAnalysis["summary"] != "null deref" {
			t.Fatalf("stale write changed the projection: %+v err=%v", row, err)
		}
		save(now.Add(2 * time.Second))
		row, err = store.client.Issue.Get(ctx, id)
		if err != nil || row.AiAnalysisJobID != nil || row.AiAnalysis["summary"] != "manual" {
			t.Fatalf("manual projection should have no job: %+v err=%v", row, err)
		}
	})
}

func TestIssueViewAIAnalysisJobID(t *testing.T) {
	id := 73
	for _, jobID := range []*int{nil, &id} {
		view := issueView(&dbent.Issue{AiAnalysisJobID: jobID})
		data, err := json.Marshal(view)
		if err != nil || (jobID == nil && bytes.Contains(data, []byte("ai_analysis_job_id"))) ||
			(jobID != nil && (view.AIAnalysisJobID == nil || *view.AIAnalysisJobID != id || !bytes.Contains(data, []byte(`"ai_analysis_job_id":73`)))) {
			t.Fatalf("jobID=%v view=%s err=%v", jobID, data, err)
		}
	}
}
