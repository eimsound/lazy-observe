package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/db/ent/issue"
	"github.com/eimsound/lazy-observe/internal/errortrack"
)

// --- Helpers for Round-2 tests ---

// publishSucceededIssueAIJobForTest creates, claims, starts, and completes an
// automatic or manual job with a published projection on issueID at clock.Now().
func publishSucceededIssueAIJobForTest(
	t *testing.T,
	store *Store,
	projectID, issueID int,
	owner, key, summary string,
) IssueAIJob {
	t.Helper()
	ctx := context.Background()
	cr, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
		ProjectID: projectID, IssueID: issueID, Actor: "alice", IdempotencyKey: key,
	})
	if err != nil || cr.Outcome != IssueAICreateOutcomeCreated {
		t.Fatalf("create job %s: %+v err=%v", key, cr, err)
	}
	cl, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
		Owner: owner, Limit: 10, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 16,
		LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
		SweepLimit: DefaultIssueAISweepBatchSize,
	})
	if err != nil {
		t.Fatalf("claim job %s: %v", key, err)
	}
	var claimed *IssueAIJobClaim
	for i := range cl.Claims {
		if cl.Claims[i].Job.ID == cr.Job.ID {
			claimed = &cl.Claims[i]
			break
		}
	}
	if claimed == nil {
		t.Fatalf("job %d not claimed in %+v", cr.Job.ID, cl.Claims)
	}
	st, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
		JobID: claimed.Job.ID, Owner: owner, ClaimEpoch: claimed.ClaimEpoch,
		Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
		BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
	})
	if err != nil || st.Outcome != IssueAIStartAttemptStarted {
		t.Fatalf("start job %s: %+v err=%v", key, st, err)
	}
	comp, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
		JobID: claimed.Job.ID, AttemptID: st.Attempt.ID, Owner: owner, ClaimEpoch: claimed.ClaimEpoch,
		Kind: IssueAICompleteSuccess, Projection: json.RawMessage(fmt.Sprintf(`{"summary":%q}`, summary)),
	})
	if err != nil || comp.Outcome != IssueAICompleteOutcomeSettled || !comp.Published {
		t.Fatalf("complete job %s: %+v err=%v", key, comp, err)
	}
	return comp.Job
}

// --- Item 1: History deletion never waits and never deadlocks (PostgreSQL) ---

func TestPostgresIssueAIHistoryDeletionNeverWaitsAndNoDeadlock(t *testing.T) {
	if os.Getenv("LO_TEST_PG") != "1" {
		t.Skip("set LO_TEST_PG=1 to run PostgreSQL metadata tests")
	}

	t.Run("reproduction_ingestion_reversed_order_no_deadlock", func(t *testing.T) {
		store := newPostgresTestStore(t)
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "HistIngest", "hist-ingest")
		if err != nil {
			t.Fatal(err)
		}
		issA := seedIssueForAITest(t, store, proj.ID, "fp-a", issue.StatusOpen, clock.Now())
		issB := seedIssueForAITest(t, store, proj.ID, "fp-b", issue.StatusOpen, clock.Now())

		// Publish issue B first, then issue A (reversed relative to (project_id, fingerprint)).
		jobB := publishSucceededIssueAIJobForTest(t, store, proj.ID, issB, "agent-h", "hist-b", "summary-b")
		clock.Advance(time.Minute)
		jobA := publishSucceededIssueAIJobForTest(t, store, proj.ID, issA, "agent-h", "hist-a", "summary-a")

		clock.Advance(48 * time.Hour)

		// Gate BEFORE UPDATE on issues for issB (simulating the reviewer's SET NULL gate).
		// With the never-wait history deletion, locking issA then issB in (project_id, fingerprint)
		// order with FOR NO KEY UPDATE SKIP LOCKED ensures ingestion and history deletion never deadlock.
		const gateClassID int32 = 992101
		const gateObjID int32 = 1

		gateConn, err := store.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer gateConn.Close()
		if _, err := gateConn.ExecContext(ctx, `SELECT pg_advisory_lock($1, $2)`, gateClassID, gateObjID); err != nil {
			t.Fatal(err)
		}
		var unlocked atomic.Bool
		unlockGate := func() {
			if unlocked.CompareAndSwap(false, true) {
				_, _ = gateConn.ExecContext(ctx, `SELECT pg_advisory_unlock($1, $2)`, gateClassID, gateObjID)
			}
		}
		defer unlockGate()

		if _, err := store.db.ExecContext(ctx, fmt.Sprintf(`
			CREATE OR REPLACE FUNCTION test_hist_ingest_gate_fn() RETURNS trigger AS $$
			BEGIN
				IF NEW.id = %d AND OLD.ai_analysis_job_id IS NOT NULL AND NEW.ai_analysis_job_id IS NULL THEN
					PERFORM pg_advisory_lock(%d, %d);
					PERFORM pg_advisory_unlock(%d, %d);
				END IF;
				RETURN NEW;
			END;
			$$ LANGUAGE plpgsql;
		`, issB, gateClassID, gateObjID, gateClassID, gateObjID)); err != nil {
			t.Fatal(err)
		}
		runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer func() {
			unlockGate()
			cancel()
			_, _ = store.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS test_hist_ingest_gate ON issues`)
			_, _ = store.db.ExecContext(ctx, `DROP FUNCTION IF EXISTS test_hist_ingest_gate_fn()`)
		}()
		if _, err := store.db.ExecContext(ctx, `
			CREATE TRIGGER test_hist_ingest_gate
			BEFORE UPDATE ON issues
			FOR EACH ROW EXECUTE FUNCTION test_hist_ingest_gate_fn()
		`); err != nil {
			t.Fatal(err)
		}

		histDeletedCh := make(chan int64, 1)
		histErrCh := make(chan error, 1)
		go func() {
			n, callErr := store.DeleteExpiredIssueAIJobs(runCtx, IssueAIJobStatusSucceeded, 24*time.Hour, 10)
			histDeletedCh <- n
			histErrCh <- callErr
		}()

		histPID := waitForPostgresLockWaiter(
			t,
			store.db,
			5*time.Second,
			`SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND classid = $1 AND objid = $2 AND NOT granted LIMIT 1`,
			gateClassID,
			gateObjID,
		)

		ingestErrCh := make(chan error, 1)
		go func() {
			_, callErr := store.ApplyIssueDeltas(runCtx, []errortrack.IssueDelta{
				{
					ProjectID: proj.ID, Fingerprint: "fp-a", Title: "Err A", Level: "error",
					LastEventID: "ev-a-2", Count: 1, FirstSeen: clock.Now(), LastSeen: clock.Now(),
					AcceptedAt: clock.Now(), AppliedAt: clock.Now(),
				},
				{
					ProjectID: proj.ID, Fingerprint: "fp-b", Title: "Err B", Level: "error",
					LastEventID: "ev-b-2", Count: 1, FirstSeen: clock.Now(), LastSeen: clock.Now(),
					AcceptedAt: clock.Now(), AppliedAt: clock.Now(),
				},
			})
			ingestErrCh <- callErr
		}()

		// Wait until ingestion blocks on issA (locked in (project_id, fingerprint) order by history deletion).
		waitForPostgresLockWaiter(
			t, store.db, 5*time.Second,
			`SELECT pid FROM pg_locks
			 WHERE pid <> $1 AND NOT granted AND $1 = ANY(pg_blocking_pids(pid))
			 LIMIT 1`,
			histPID,
		)

		unlockGate()
		histErr := <-histErrCh
		histDeleted := <-histDeletedCh
		ingestErr := <-ingestErrCh
		if histErr != nil {
			t.Fatalf("DeleteExpiredIssueAIJobs failed: %v", histErr)
		}
		if ingestErr != nil {
			t.Fatalf("ApplyIssueDeltas failed: %v", ingestErr)
		}
		if histDeleted != 2 {
			t.Fatalf("histDeleted = %d, want 2 (jobs %d, %d)", histDeleted, jobB.ID, jobA.ID)
		}

		// Verify projections preserved and ai_analysis_job_id NULL.
		for _, id := range []int{issA, issB} {
			var analysis *string
			var jobID *int
			if err := store.db.QueryRowContext(
				ctx,
				`SELECT ai_analysis, ai_analysis_job_id FROM issues WHERE id = $1`,
				id,
			).Scan(&analysis, &jobID); err != nil {
				t.Fatal(err)
			}
			if analysis == nil || *analysis == "" || jobID != nil {
				t.Fatalf(
					"issue %d projection=%v jobID=%v, want non-empty projection and NULL jobID",
					id,
					analysis,
					jobID,
				)
			}
		}
	})

	t.Run("held_issue_or_job_lock_returns_promptly_and_deletes_others", func(t *testing.T) {
		store := newPostgresTestStore(t)
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "HistSkip", "hist-skip")
		if err != nil {
			t.Fatal(err)
		}
		iss1 := seedIssueForAITest(t, store, proj.ID, "skip-1", issue.StatusOpen, clock.Now())
		iss2 := seedIssueForAITest(t, store, proj.ID, "skip-2", issue.StatusOpen, clock.Now())
		iss3 := seedIssueForAITest(t, store, proj.ID, "skip-3", issue.StatusOpen, clock.Now())

		job1 := publishSucceededIssueAIJobForTest(t, store, proj.ID, iss1, "agent-s", "sk-1", "s1")
		clock.Advance(time.Minute)
		job2 := publishSucceededIssueAIJobForTest(t, store, proj.ID, iss2, "agent-s", "sk-2", "s2")
		clock.Advance(time.Minute)
		// Publish two jobs on iss3 so job3Old owns no projection while job3Cur owns iss3.
		job3Old := publishSucceededIssueAIJobForTest(t, store, proj.ID, iss3, "agent-s", "sk-3a", "s3a")
		clock.Advance(time.Minute)
		job3Cur := publishSucceededIssueAIJobForTest(t, store, proj.ID, iss3, "agent-s", "sk-3b", "s3b")

		clock.Advance(48 * time.Hour)

		// Part A: hold FOR UPDATE on owning issue iss1.
		holderTx, err := store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holderTx.Rollback() }()
		if _, err := holderTx.ExecContext(ctx, `SELECT id FROM issues WHERE id = $1 FOR UPDATE`, iss1); err != nil {
			t.Fatal(err)
		}

		// Must return promptly (well within 2s timeout), deleting job2, job3Old, job3Cur, leaving job1.
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		del1, err := store.DeleteExpiredIssueAIJobs(probeCtx, IssueAIJobStatusSucceeded, 24*time.Hour, 10)
		if err != nil {
			t.Fatalf("DeleteExpiredIssueAIJobs while issue held: %v", err)
		}
		if del1 != 3 {
			t.Fatalf("deleted = %d, want 3 (leaving held iss1's job %d)", del1, job1.ID)
		}
		if _, err := store.GetIssueAIJob(ctx, job1.ID); err != nil {
			t.Fatalf("held job1 should remain, got err=%v", err)
		}
		for _, gone := range []int{job2.ID, job3Old.ID, job3Cur.ID} {
			if _, err := store.GetIssueAIJob(ctx, gone); !IsNotFound(err) {
				t.Fatalf("job %d should be deleted, got err=%v", gone, err)
			}
		}

		if err := holderTx.Rollback(); err != nil {
			t.Fatal(err)
		}

		// Next batch deletes job1 now that iss1 is unlocked.
		del2, err := store.DeleteExpiredIssueAIJobs(ctx, IssueAIJobStatusSucceeded, 24*time.Hour, 10)
		if err != nil || del2 != 1 {
			t.Fatalf("second DeleteExpiredIssueAIJobs = (%d, %v), want (1, nil)", del2, err)
		}
		if _, err := store.GetIssueAIJob(ctx, job1.ID); !IsNotFound(err) {
			t.Fatalf("job1 should now be deleted, got err=%v", err)
		}

		// Part B: hold FOR UPDATE directly on candidate job row job4 while job5 is unlocked.
		job4 := publishSucceededIssueAIJobForTest(t, store, proj.ID, iss1, "agent-s", "sk-4", "s4")
		clock.Advance(time.Minute)
		job5 := publishSucceededIssueAIJobForTest(t, store, proj.ID, iss2, "agent-s", "sk-5", "s5")
		clock.Advance(48 * time.Hour)

		jobHolderTx, err := store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = jobHolderTx.Rollback() }()
		if _, err := jobHolderTx.ExecContext(
			ctx,
			`SELECT id FROM issue_ai_jobs WHERE id = $1 FOR UPDATE`,
			job4.ID,
		); err != nil {
			t.Fatal(err)
		}

		probeCtx2, cancel2 := context.WithTimeout(ctx, 2*time.Second)
		defer cancel2()
		del3, err := store.DeleteExpiredIssueAIJobs(probeCtx2, IssueAIJobStatusSucceeded, 24*time.Hour, 10)
		if err != nil || del3 != 1 {
			t.Fatalf("DeleteExpiredIssueAIJobs while job4 held = (%d, %v), want (1, nil)", del3, err)
		}
		if _, err := store.GetIssueAIJob(ctx, job5.ID); !IsNotFound(err) {
			t.Fatalf("job5 should be deleted, got err=%v", err)
		}
		if _, err := store.GetIssueAIJob(ctx, job4.ID); err != nil {
			t.Fatalf("job4 should remain while locked, got err=%v", err)
		}

		if err := jobHolderTx.Rollback(); err != nil {
			t.Fatal(err)
		}
		del4, err := store.DeleteExpiredIssueAIJobs(ctx, IssueAIJobStatusSucceeded, 24*time.Hour, 10)
		if err != nil || del4 != 1 {
			t.Fatalf("DeleteExpiredIssueAIJobs after job4 release = (%d, %v), want (1, nil)", del4, err)
		}
	})

	t.Run("explain_uses_indexes", func(t *testing.T) {
		store := newPostgresTestStore(t)
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "HistExplain", "hist-explain")
		if err != nil {
			t.Fatal(err)
		}
		// Seed 2000 issues + jobs in bulk + ANALYZE so PG naturally prefers
		// index scans over seq scans under default planner settings.
		if _, err := store.db.ExecContext(
			ctx,
			`INSERT INTO issues(
				project_id, fingerprint, title, level, status, status_changed_at,
				count, user_count, user_bitmap, first_seen, last_seen, last_event_id,
				ai_analysis, ai_analysis_at
			)
			SELECT $1, 'exp-' || gs, 'Err', 'error', 'open', NOW(),
			       1, 1, 1, NOW(), NOW(), 'ev-' || gs,
			       '{"summary":"ok"}', NOW()
			FROM generate_series(1, 2000) AS gs`,
			proj.ID,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(
			ctx,
			store.alertClockSQL(`INSERT INTO issue_ai_jobs(
				project_id, issue_id, trigger, status, context_cutoff_at,
				max_attempts, context_budget_bytes, attempts_used, prepare_failures,
				eligible_at, claim_epoch, created_at, finished_at, updated_at
			)
			SELECT $1, i.id, 'manual', 'succeeded', CURRENT_TIMESTAMP,
			       2, 24576, 1, 0,
			       CURRENT_TIMESTAMP, 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP
			FROM issues i WHERE i.project_id = $1`),
			proj.ID,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(
			ctx,
			`UPDATE issues i
			 SET ai_analysis_job_id = j.id
			 FROM issue_ai_jobs j
			 WHERE j.issue_id = i.id AND i.project_id = $1`,
			proj.ID,
		); err != nil {
			t.Fatal(err)
		}
		rowsSample, err := store.db.QueryContext(
			ctx,
			`SELECT id FROM issue_ai_jobs WHERE project_id = $1 ORDER BY id ASC LIMIT 5`,
			proj.ID,
		)
		if err != nil {
			t.Fatal(err)
		}
		defer rowsSample.Close()
		var sampleJobIDs []int32
		for rowsSample.Next() {
			var id int32
			if err := rowsSample.Scan(&id); err != nil {
				t.Fatal(err)
			}
			sampleJobIDs = append(sampleJobIDs, id)
		}
		if err := rowsSample.Err(); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `ANALYZE issue_ai_jobs; ANALYZE issues;`); err != nil {
			t.Fatal(err)
		}

		// Force planner check on candidate select and issue lookup.
		conn, err := store.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		explainPlan := func(query string, args ...any) string {
			t.Helper()
			rows, qErr := conn.QueryContext(ctx, "EXPLAIN (COSTS OFF) "+query, args...)
			if qErr != nil {
				t.Fatalf("EXPLAIN failed: %v", qErr)
			}
			defer rows.Close()
			var lines []string
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					t.Fatal(err)
				}
				lines = append(lines, line)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			return strings.Join(lines, "\n")
		}

		cutoffExpr, cutoffArg := store.alertLeaseExpiry(-24 * time.Hour)
		candPlan := explainPlan(
			store.alertClockSQL(`SELECT id FROM issue_ai_jobs
				WHERE status = ?
				  AND finished_at < `+cutoffExpr+`
				  AND (completion_notice_state IS NULL OR completion_notice_state <> 'pending')
				ORDER BY finished_at ASC, id ASC
				LIMIT ?
				FOR UPDATE SKIP LOCKED`),
			string(IssueAIJobStatusSucceeded), cutoffArg, 10,
		)
		t.Logf("EXPLAIN candidate select:\n%s", candPlan)
		if !strings.Contains(candPlan, "issue_ai_jobs_status_finished") || strings.Contains(candPlan, "Seq Scan") {
			t.Fatalf("expected index scan on issue_ai_jobs_status_finished without Seq Scan, got:\n%s", candPlan)
		}

		issuePlan := explainPlan(
			`SELECT ai_analysis_job_id
			FROM issues
			WHERE ai_analysis_job_id IS NOT NULL
			  AND ai_analysis_job_id = ANY($1::integer[])
			ORDER BY project_id ASC, fingerprint ASC
			FOR NO KEY UPDATE SKIP LOCKED`,
			sampleJobIDs,
		)
		t.Logf("EXPLAIN issue lookup:\n%s", issuePlan)
		if !strings.Contains(issuePlan, "issues_ai_analysis_job_id") || strings.Contains(issuePlan, "Seq Scan") {
			t.Fatalf("expected index scan on issues_ai_analysis_job_id without Seq Scan, got:\n%s", issuePlan)
		}
	})

	t.Run("ungated_stress_25_rounds_zero_deadlocks", func(t *testing.T) {
		store := newPostgresTestStore(t)
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)

		const rounds = 25

		seedBatch := func(prefix string, status issue.Status) (int, []int, []string) {
			t.Helper()
			proj, err := store.CreateProject(ctx, "Stress-"+prefix, "stress-"+prefix)
			if err != nil {
				t.Fatal(err)
			}
			const n = 4
			ids := make([]int, n)
			fps := make([]string, n)
			for i := range n {
				fps[i] = fmt.Sprintf("%s-fp-%d", prefix, i)
				ids[i] = seedIssueForAITest(t, store, proj.ID, fps[i], status, clock.Now().Add(-72*time.Hour))
			}
			// Publish in reverse fingerprint order to maximize lock-order inversion pressure.
			for i := n - 1; i >= 0; i-- {
				publishSucceededIssueAIJobForTest(
					t, store, proj.ID, ids[i], "agent-st", fmt.Sprintf("%s-k-%d", prefix, i), "ok",
				)
				clock.Advance(time.Second)
			}
			clock.Advance(48 * time.Hour)
			return proj.ID, ids, fps
		}

		// Pair 1: History deletion vs ApplyIssueDeltas.
		var histVictims, peerVictims int
		for r := range rounds {
			projID, _, fps := seedBatch(fmt.Sprintf("ing-%d", r), issue.StatusOpen)
			deltas := make([]errortrack.IssueDelta, len(fps))
			for i, fp := range fps {
				deltas[i] = errortrack.IssueDelta{
					ProjectID: projID, Fingerprint: fp, Title: "Err", Level: "error",
					LastEventID: fmt.Sprintf("ev-%d-%d", r, i), Count: 1,
					FirstSeen: clock.Now(), LastSeen: clock.Now(),
					AcceptedAt: clock.Now(), AppliedAt: clock.Now(),
				}
			}
			var wg sync.WaitGroup
			start := make(chan struct{})
			var hErr, pErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, hErr = store.DeleteExpiredIssueAIJobs(ctx, IssueAIJobStatusSucceeded, 24*time.Hour, 100)
			}()
			go func() {
				defer wg.Done()
				<-start
				_, pErr = store.ApplyIssueDeltas(ctx, deltas)
			}()
			close(start)
			wg.Wait()
			if errors.Is(hErr, ErrIssueAIRetryableDeadlock) || isPostgresDeadlock(hErr) {
				histVictims++
			} else if hErr != nil {
				t.Fatalf("round %d history vs ingestion hist err: %v", r, hErr)
			}
			if isPostgresDeadlock(pErr) {
				peerVictims++
			} else if pErr != nil {
				t.Fatalf("round %d history vs ingestion peer err: %v", r, pErr)
			}
		}
		if histVictims != 0 || peerVictims != 0 {
			t.Fatalf("history vs ApplyIssueDeltas deadlocks: hist=%d peer=%d, want 0/0", histVictims, peerVictims)
		}

		// Pair 2: History deletion vs DeleteExpiredClosedIssues.
		histVictims, peerVictims = 0, 0
		for r := range rounds {
			_, _, _ = seedBatch(fmt.Sprintf("ret-%d", r), issue.StatusResolved)
			var wg sync.WaitGroup
			start := make(chan struct{})
			var hErr, pErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, hErr = store.DeleteExpiredIssueAIJobs(ctx, IssueAIJobStatusSucceeded, 24*time.Hour, 100)
			}()
			go func() {
				defer wg.Done()
				<-start
				_, pErr = store.DeleteExpiredClosedIssues(ctx, clock.Now().Add(-24*time.Hour))
			}()
			close(start)
			wg.Wait()
			if errors.Is(hErr, ErrIssueAIRetryableDeadlock) || isPostgresDeadlock(hErr) {
				histVictims++
			} else if hErr != nil {
				t.Fatalf("round %d history vs retention hist err: %v", r, hErr)
			}
			if isPostgresDeadlock(pErr) {
				peerVictims++
			} else if pErr != nil {
				t.Fatalf("round %d history vs retention peer err: %v", r, pErr)
			}
		}
		if histVictims != 0 || peerVictims != 0 {
			t.Fatalf(
				"history vs DeleteExpiredClosedIssues deadlocks: hist=%d peer=%d, want 0/0",
				histVictims,
				peerVictims,
			)
		}

		// Pair 3: History deletion vs raw issue delete.
		histVictims, peerVictims = 0, 0
		for r := range rounds {
			_, ids, _ := seedBatch(fmt.Sprintf("raw-%d", r), issue.StatusOpen)
			ids32 := make([]int32, len(ids))
			for i, id := range ids {
				ids32[i] = int32(id)
			}
			var wg sync.WaitGroup
			start := make(chan struct{})
			var hErr, pErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, hErr = store.DeleteExpiredIssueAIJobs(ctx, IssueAIJobStatusSucceeded, 24*time.Hour, 100)
			}()
			go func() {
				defer wg.Done()
				<-start
				_, pErr = store.db.ExecContext(ctx, `DELETE FROM issues WHERE id = ANY($1::integer[])`, ids32)
			}()
			close(start)
			wg.Wait()
			if errors.Is(hErr, ErrIssueAIRetryableDeadlock) || isPostgresDeadlock(hErr) {
				histVictims++
			} else if hErr != nil {
				t.Fatalf("round %d history vs raw delete hist err: %v", r, hErr)
			}
			if isPostgresDeadlock(pErr) {
				peerVictims++
			} else if pErr != nil {
				t.Fatalf("round %d history vs raw delete peer err: %v", r, pErr)
			}
		}
		if histVictims != 0 || peerVictims != 0 {
			t.Fatalf("history vs raw issue delete deadlocks: hist=%d peer=%d, want 0/0", histVictims, peerVictims)
		}

		// Pair 4: History deletion vs DeleteProject.
		histVictims, peerVictims = 0, 0
		for r := range rounds {
			projID, _, _ := seedBatch(fmt.Sprintf("dp-%d", r), issue.StatusOpen)
			var wg sync.WaitGroup
			start := make(chan struct{})
			var hErr, pErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, hErr = store.DeleteExpiredIssueAIJobs(ctx, IssueAIJobStatusSucceeded, 24*time.Hour, 100)
			}()
			go func() {
				defer wg.Done()
				<-start
				pErr = store.DeleteProject(ctx, projID)
			}()
			close(start)
			wg.Wait()
			if errors.Is(hErr, ErrIssueAIRetryableDeadlock) || isPostgresDeadlock(hErr) {
				histVictims++
			} else if hErr != nil {
				t.Fatalf("round %d history vs DeleteProject hist err: %v", r, hErr)
			}
			if isPostgresDeadlock(pErr) {
				peerVictims++
			} else if pErr != nil {
				t.Fatalf("round %d history vs DeleteProject peer err: %v", r, pErr)
			}
		}
		if histVictims != 0 || peerVictims != 0 {
			t.Fatalf("history vs DeleteProject deadlocks: hist=%d peer=%d, want 0/0", histVictims, peerVictims)
		}
	})
}

// --- Item 2: Typed retryable deadlock error on PostgreSQL write operations ---

func TestPostgresIssueAIDeadlockWrappedAsTypedError(t *testing.T) {
	if os.Getenv("LO_TEST_PG") != "1" {
		t.Skip("set LO_TEST_PG=1 to run PostgreSQL metadata tests")
	}

	t.Run("disable_vs_two_issue_delete_reversed_job_order", func(t *testing.T) {
		store := newPostgresTestStore(t)
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		handler := &capturingLogHandler{}
		prevLogger := slog.Default()
		slog.SetDefault(slog.New(handler))
		t.Cleanup(func() { slog.SetDefault(prevLogger) })

		proj, err := store.CreateProject(ctx, "DisableDL", "disable-dl")
		if err != nil {
			t.Fatal(err)
		}

		// Run deterministic gated scenario:
		// Two issues iss1, iss2 with jobs in reversed order (job1 on iss2, job2 on iss1).
		// Delete issues in order (iss1, iss2) -> locks iss1 -> cascades job2 (gated BEFORE DELETE),
		// then Disable locks job1 (id ASC) and blocks on job2. Releasing gate makes Delete cascade
		// iss2 -> job1 -> 40P01! Because Disable starts waiting BEFORE Delete tries job1, Disable's
		// deadlock_timeout fires first so Disable is chosen as victim.
		observedDisableVictim := false
		for attempt := range 5 {
			enableGlobalAIForTest(t, store, 1, 24576)
			handler.reset()

			iss1 := seedIssueForAITest(
				t,
				store,
				proj.ID,
				fmt.Sprintf("ddl-1-%d", attempt),
				issue.StatusResolved,
				clock.Now(),
			)
			iss2 := seedIssueForAITest(
				t,
				store,
				proj.ID,
				fmt.Sprintf("ddl-2-%d", attempt),
				issue.StatusResolved,
				clock.Now(),
			)

			// job1 on iss2 first, job2 on iss1 second.
			j1, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss2, Actor: "alice", IdempotencyKey: fmt.Sprintf("ddl-j1-%d", attempt),
			})
			if err != nil {
				t.Fatal(err)
			}
			j2, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss1, Actor: "alice", IdempotencyKey: fmt.Sprintf("ddl-j2-%d", attempt),
			})
			if err != nil {
				t.Fatal(err)
			}

			const gateClassID int32 = 992201
			const gateObjID int32 = 1
			gateConn, err := store.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := gateConn.ExecContext(
				ctx,
				`SELECT pg_advisory_lock($1, $2)`,
				gateClassID,
				gateObjID,
			); err != nil {
				gateConn.Close()
				t.Fatal(err)
			}
			var unlocked atomic.Bool
			unlockGate := func() {
				if unlocked.CompareAndSwap(false, true) {
					_, _ = gateConn.ExecContext(ctx, `SELECT pg_advisory_unlock($1, $2)`, gateClassID, gateObjID)
				}
			}

			if _, err := store.db.ExecContext(ctx, fmt.Sprintf(`
				CREATE OR REPLACE FUNCTION test_disable_dl_gate_fn() RETURNS trigger AS $$
				BEGIN
					IF OLD.id = %d THEN
						PERFORM pg_advisory_lock(%d, %d);
						PERFORM pg_advisory_unlock(%d, %d);
					END IF;
					RETURN OLD;
				END;
				$$ LANGUAGE plpgsql;
			`, j2.Job.ID, gateClassID, gateObjID, gateClassID, gateObjID)); err != nil {
				unlockGate()
				gateConn.Close()
				t.Fatal(err)
			}
			runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			cleanup := func() {
				unlockGate()
				cancel()
				_, _ = store.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS test_disable_dl_gate ON issue_ai_jobs`)
				_, _ = store.db.ExecContext(ctx, `DROP FUNCTION IF EXISTS test_disable_dl_gate_fn()`)
				gateConn.Close()
			}
			if _, err := store.db.ExecContext(ctx, `
				CREATE TRIGGER test_disable_dl_gate
				BEFORE DELETE ON issue_ai_jobs
				FOR EACH ROW EXECUTE FUNCTION test_disable_dl_gate_fn()
			`); err != nil {
				cleanup()
				t.Fatal(err)
			}

			delErrCh := make(chan error, 1)
			go func() {
				// Delete iss1 then iss2 in a single tx so iss1 cascades j2 first, then iss2 cascades j1.
				dtx, bErr := store.db.BeginTx(runCtx, nil)
				if bErr != nil {
					delErrCh <- bErr
					return
				}
				defer func() { _ = dtx.Rollback() }()
				if _, eErr := dtx.ExecContext(runCtx, `DELETE FROM issues WHERE id = $1`, iss1); eErr != nil {
					delErrCh <- eErr
					return
				}
				if _, eErr := dtx.ExecContext(runCtx, `DELETE FROM issues WHERE id = $1`, iss2); eErr != nil {
					delErrCh <- eErr
					return
				}
				delErrCh <- dtx.Commit()
			}()

			delPID := waitForPostgresLockWaiter(
				t,
				store.db,
				5*time.Second,
				`SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND classid = $1 AND objid = $2 AND NOT granted LIMIT 1`,
				gateClassID,
				gateObjID,
			)

			disErrCh := make(chan error, 1)
			go func() {
				_, callErr := store.DisableGlobalAIAndCancelIssueAIJobs(
					runCtx, "admin", IssueAITerminalReasonAIDisabled,
				)
				disErrCh <- callErr
			}()

			// Wait until Disable has locked j1 and is waiting on j2 (held by delPID).
			waitForPostgresLockWaiter(
				t, store.db, 5*time.Second,
				`SELECT pid FROM pg_locks
				 WHERE pid <> $1 AND NOT granted AND $1 = ANY(pg_blocking_pids(pid))
				 LIMIT 1`,
				delPID,
			)

			unlockGate()
			disErr := <-disErrCh
			delErr := <-delErrCh
			cleanup()

			if errors.Is(disErr, ErrIssueAIRetryableDeadlock) {
				observedDisableVictim = true
				if delErr != nil {
					t.Fatalf("expected issue delete to commit when disable lost deadlock, got %v", delErr)
				}
				// Verify nothing half-written: ai_settings.enabled must STILL be true!
				settings, ok, sErr := store.GetAISettings(ctx)
				if sErr != nil || !ok || !settings.Enabled {
					t.Fatalf("after rolled-back deadlock, ai_settings should stay enabled=true: %+v ok=%v err=%v",
						settings, ok, sErr)
				}
				// Verify Warn log recorded operation name.
				foundWarn := false
				for _, rec := range handler.snapshot() {
					if rec.Level == slog.LevelWarn && rec.Attrs["operation"] != nil {
						foundWarn = true
						break
					}
				}
				if !foundWarn {
					t.Fatalf("expected slog.Warn with operation on deadlock, got %+v", handler.snapshot())
				}
				// Retry must succeed cleanly.
				if _, retryErr := store.DisableGlobalAIAndCancelIssueAIJobs(
					ctx, "admin", IssueAITerminalReasonAIDisabled,
				); retryErr != nil {
					t.Fatalf("retry DisableGlobalAIAndCancelIssueAIJobs failed: %v", retryErr)
				}
				settingsAfter, _, _ := store.GetAISettings(ctx)
				if settingsAfter.Enabled {
					t.Fatalf("expected enabled=false after retry")
				}
				break
			}
			if disErr == nil && isPostgresDeadlock(delErr) {
				// Clean up remaining active jobs before next attempt.
				_, _ = store.db.ExecContext(ctx, `DELETE FROM issues WHERE id IN ($1, $2)`, iss1, iss2)
				continue
			}
			t.Fatalf("attempt %d unexpected outcome: disErr=%v delErr=%v (j1=%d j2=%d)",
				attempt, disErr, delErr, j1.Job.ID, j2.Job.ID)
		}
		if !observedDisableVictim {
			t.Fatal("did not observe DisableGlobalAIAndCancelIssueAIJobs as deadlock victim")
		}
	})

	t.Run("cancel_one_job_forced_deadlock_returns_typed_error_with_job_id_warn", func(t *testing.T) {
		store := newPostgresTestStore(t)
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		handler := &capturingLogHandler{}
		prevLogger := slog.Default()
		slog.SetDefault(slog.New(handler))
		t.Cleanup(func() { slog.SetDefault(prevLogger) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "CancelDL", "cancel-dl")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "cdl-1", issue.StatusOpen, clock.Now())
		cr, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "cdl-k1",
		})
		if err != nil {
			t.Fatal(err)
		}
		cl, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-cdl", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(cl.Claims) != 1 {
			t.Fatalf("claim: %+v err=%v", cl, err)
		}
		st, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: cr.Job.ID, Owner: "agent-cdl", ClaimEpoch: cl.Claims[0].ClaimEpoch,
			Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Peer tx locks issue_ai_attempts(att) first; CancelIssueAIJob locks issue_ai_jobs(job)
		// then blocks on issue_ai_attempts(att); peer then requests issue_ai_jobs(job) -> 40P01!
		observedCancelVictim := false
		for range 5 {
			handler.reset()
			peerTx, err := store.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			var peerPID int
			if err := peerTx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&peerPID); err != nil {
				_ = peerTx.Rollback()
				t.Fatal(err)
			}
			if _, err := peerTx.ExecContext(
				ctx,
				`SELECT id FROM issue_ai_attempts WHERE id = $1 FOR UPDATE`,
				st.Attempt.ID,
			); err != nil {
				_ = peerTx.Rollback()
				t.Fatal(err)
			}

			cancelErrCh := make(chan error, 1)
			go func() {
				_, callErr := store.CancelIssueAIJob(ctx, proj.ID, cr.Job.ID, IssueAITerminalReasonUserCancelled)
				cancelErrCh <- callErr
			}()

			// Wait until CancelIssueAIJob has locked issue_ai_jobs and is waiting on peerTx's attempt lock.
			waitForPostgresLockWaiter(
				t, store.db, 5*time.Second,
				`SELECT pid FROM pg_locks
				 WHERE pid <> $1 AND NOT granted AND $1 = ANY(pg_blocking_pids(pid))
				 LIMIT 1`,
				peerPID,
			)

			// Trigger cycle from peerTx.
			_, peerErr := peerTx.ExecContext(ctx, `SELECT id FROM issue_ai_jobs WHERE id = $1 FOR UPDATE`, cr.Job.ID)
			cancelErr := <-cancelErrCh
			_ = peerTx.Rollback()

			if errors.Is(cancelErr, ErrIssueAIRetryableDeadlock) {
				observedCancelVictim = true
				// Nothing half-written: job and attempt are both still running.
				gotJob, gErr := store.GetIssueAIJob(ctx, cr.Job.ID)
				if gErr != nil || gotJob.Status != IssueAIJobStatusRunning {
					t.Fatalf("job should remain running after rollback, got %+v err=%v", gotJob, gErr)
				}
				atts, aErr := store.ListIssueAIAttempts(ctx, cr.Job.ID)
				if aErr != nil || len(atts) != 1 || atts[0].Status != IssueAIAttemptStatusRunning {
					t.Fatalf("attempt should remain running after rollback, got %+v err=%v", atts, aErr)
				}
				// Verify Warn log carries operation and job_id.
				foundWarn := false
				for _, rec := range handler.snapshot() {
					if rec.Level == slog.LevelWarn &&
						rec.Attrs["operation"] == "CancelIssueAIJob" &&
						fmt.Sprint(rec.Attrs["job_id"]) == fmt.Sprint(cr.Job.ID) {
						foundWarn = true
						break
					}
				}
				if !foundWarn {
					t.Fatalf("expected slog.Warn with operation=CancelIssueAIJob and job_id=%d, got %+v",
						cr.Job.ID, handler.snapshot())
				}
				// Retry succeeds.
				res, retryErr := store.CancelIssueAIJob(ctx, proj.ID, cr.Job.ID, IssueAITerminalReasonUserCancelled)
				if retryErr != nil || !res.Cancelled || res.CancelledAttempts != 1 {
					t.Fatalf(
						"retry CancelIssueAIJob = (%+v, %v), want Cancelled=true CancelledAttempts=1",
						res,
						retryErr,
					)
				}
				break
			}
			if cancelErr == nil && isPostgresDeadlock(peerErr) {
				// Re-seed a fresh running job/attempt if peer lost the coin flip.
				cr, err = store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
					ProjectID: proj.ID, IssueID: iss, Actor: "alice",
					IdempotencyKey: fmt.Sprintf("cdl-re-%d", time.Now().UnixNano()),
				})
				if err != nil {
					t.Fatal(err)
				}
				cl, err = store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
					Owner: "agent-cdl", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
					LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
					SweepLimit: DefaultIssueAISweepBatchSize,
				})
				if err != nil {
					t.Fatal(err)
				}
				st, err = store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
					JobID: cr.Job.ID, Owner: "agent-cdl", ClaimEpoch: cl.Claims[0].ClaimEpoch,
					Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
					BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
				})
				if err != nil {
					t.Fatal(err)
				}
				continue
			}
			t.Fatalf("unexpected deadlock result: cancelErr=%v peerErr=%v", cancelErr, peerErr)
		}
		if !observedCancelVictim {
			t.Fatal("did not observe CancelIssueAIJob as deadlock victim")
		}
	})
}

// --- Item 3: Storage failures return non-nil error, never typed outcome ---

func TestIssueAIJobStorageFailuresReturnErrorNeverOutcome(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 2, 24576)
		proj, err := store.CreateProject(ctx, "StorageFail", "storage-fail")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "sf-1", issue.StatusOpen, clock.Now())
		cr, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "sf-k1",
		})
		if err != nil {
			t.Fatal(err)
		}
		cl, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-sf", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		epoch := cl.Claims[0].ClaimEpoch
		st, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: cr.Job.ID, Owner: "agent-sf", ClaimEpoch: epoch,
			Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Subtest A: Cancelled and expired contexts across all 7 fenced operations.
		cancelledCtx, cancelNow := context.WithCancel(ctx)
		cancelNow()
		expiredCtx, cancelExpired := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		defer cancelExpired()

		for _, tc := range []struct {
			name string
			ctx  context.Context
		}{
			{name: "cancelled_ctx", ctx: cancelledCtx},
			{name: "expired_ctx", ctx: expiredCtx},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if res, err := store.SaveIssueAIContextSnapshot(tc.ctx, SaveIssueAIContextSnapshotInput{
					JobID: cr.Job.ID, Owner: "agent-sf", ClaimEpoch: epoch, Snapshot: sampleSnapshotInput(),
				}); err == nil || res.Outcome != "" {
					t.Fatalf("SaveIssueAIContextSnapshot = (%+v, %v), want error & empty outcome", res, err)
				}
				if res, err := store.StartIssueAIAttempt(tc.ctx, StartIssueAIAttemptInput{
					JobID: cr.Job.ID, Owner: "agent-sf", ClaimEpoch: epoch,
					Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
					BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
				}); err == nil || res.Outcome != "" {
					t.Fatalf("StartIssueAIAttempt = (%+v, %v), want error & empty outcome", res, err)
				}
				if res, err := store.RecordIssueAIPrepareFailure(tc.ctx, RecordIssueAIPrepareFailureInput{
					JobID: cr.Job.ID, Owner: "agent-sf", ClaimEpoch: epoch, RetryDelay: 5 * time.Second,
				}); err == nil || res.Outcome != "" {
					t.Fatalf("RecordIssueAIPrepareFailure = (%+v, %v), want error & empty outcome", res, err)
				}
				if res, err := store.AppendIssueAIAttemptEvents(tc.ctx, AppendIssueAIAttemptEventsInput{
					JobID: cr.Job.ID, AttemptID: st.Attempt.ID, Owner: "agent-sf", ClaimEpoch: epoch,
					Events: []IssueAIAttemptEventInput{{Seq: 1, Kind: IssueAIAttemptEventKindContent, Data: "hi"}},
				}); err == nil || res.Outcome != "" {
					t.Fatalf("AppendIssueAIAttemptEvents = (%+v, %v), want error & empty outcome", res, err)
				}
				if res, err := store.RenewIssueAIJobLease(tc.ctx, RenewIssueAIJobLeaseInput{
					JobID: cr.Job.ID, Owner: "agent-sf", ClaimEpoch: epoch, LeaseDuration: 30 * time.Second,
				}); err == nil || res.Outcome != "" {
					t.Fatalf("RenewIssueAIJobLease = (%+v, %v), want error & empty outcome", res, err)
				}
				if res, err := store.CompleteIssueAIAttempt(tc.ctx, CompleteIssueAIAttemptInput{
					JobID: cr.Job.ID, AttemptID: st.Attempt.ID, Owner: "agent-sf", ClaimEpoch: epoch,
					Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"x"}`),
				}); err == nil || res.Outcome != "" {
					t.Fatalf("CompleteIssueAIAttempt = (%+v, %v), want error & empty outcome", res, err)
				}
				if res, err := store.ReleaseIssueAIJob(tc.ctx, ReleaseIssueAIJobInput{
					JobID: cr.Job.ID, Owner: "agent-sf", ClaimEpoch: epoch,
				}); err == nil || res.Outcome != "" {
					t.Fatalf("ReleaseIssueAIJob = (%+v, %v), want error & empty outcome", res, err)
				}
			})
		}

		// Subtest B: Reviewer's renamed-table reproduction for AppendIssueAIAttemptEvents.
		if _, err := store.db.ExecContext(
			ctx,
			`ALTER TABLE issue_ai_attempts RENAME TO issue_ai_attempts_broken`,
		); err != nil {
			t.Fatalf("rename issue_ai_attempts: %v", err)
		}
		restored := false
		defer func() {
			if !restored {
				_, _ = store.db.ExecContext(ctx, `ALTER TABLE issue_ai_attempts_broken RENAME TO issue_ai_attempts`)
			}
		}()

		appRes, appErr := store.AppendIssueAIAttemptEvents(ctx, AppendIssueAIAttemptEventsInput{
			JobID: cr.Job.ID, AttemptID: st.Attempt.ID, Owner: "agent-sf", ClaimEpoch: epoch,
			Events: []IssueAIAttemptEventInput{{Seq: 1, Kind: IssueAIAttemptEventKindContent, Data: "chunk"}},
		})
		if appErr == nil || appRes.Outcome != "" {
			t.Fatalf("AppendIssueAIAttemptEvents with missing table = (%+v, %v), want non-nil error and empty outcome",
				appRes, appErr)
		}

		if _, err := store.db.ExecContext(
			ctx,
			`ALTER TABLE issue_ai_attempts_broken RENAME TO issue_ai_attempts`,
		); err != nil {
			t.Fatalf("restore issue_ai_attempts: %v", err)
		}
		restored = true

		// Once DB is healthy again, the exact same call succeeds.
		okRes, okErr := store.AppendIssueAIAttemptEvents(ctx, AppendIssueAIAttemptEventsInput{
			JobID: cr.Job.ID, AttemptID: st.Attempt.ID, Owner: "agent-sf", ClaimEpoch: epoch,
			Events: []IssueAIAttemptEventInput{{Seq: 1, Kind: IssueAIAttemptEventKindContent, Data: "chunk"}},
		})
		if okErr != nil || okRes.Outcome != IssueAIAppendEventsOK || okRes.Inserted != 1 {
			t.Fatalf("AppendIssueAIAttemptEvents after restore = (%+v, %v), want OK Inserted=1", okRes, okErr)
		}
	})
}

// --- Item 4: Per-owner advisory lock namespace 7305 vs admin role 7304 ---

func TestPostgresIssueAIClaimAdvisoryLockIndependentOfAdminRole(t *testing.T) {
	if os.Getenv("LO_TEST_PG") != "1" {
		t.Skip("set LO_TEST_PG=1 to run PostgreSQL metadata tests")
	}
	const collidingOwner = "agent-btei3a1"
	if got := hashIssueAIOwner(collidingOwner); got != 0 {
		t.Fatalf("expected hashIssueAIOwner(%q) == 0, got %d", collidingOwner, got)
	}

	store := newPostgresTestStore(t)
	ctx := context.Background()
	clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	store.SetDatabaseClockForTest(clock.Now)
	t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

	enableGlobalAIForTest(t, store, 1, 24576)
	proj, err := store.CreateProject(ctx, "AdvNS", "adv-ns")
	if err != nil {
		t.Fatal(err)
	}
	iss := seedIssueForAITest(t, store, proj.ID, "adv-1", issue.StatusOpen, clock.Now())
	if _, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
		ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "adv-k1",
	}); err != nil {
		t.Fatal(err)
	}

	// Direction 1: Admin role advisory lock held -> Claim by agent-btei3a1 completes without waiting.
	adminTx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = adminTx.Rollback() }()
	if _, err := adminTx.ExecContext(
		ctx,
		`SELECT pg_advisory_xact_lock($1, $2)`,
		adminRoleAdvisoryLockNamespace,
		0,
	); err != nil {
		t.Fatal(err)
	}

	claimCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cl, err := store.ClaimIssueAIJobs(claimCtx, ClaimIssueAIJobsInput{
		Owner: collidingOwner, Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
		LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
		SweepLimit: DefaultIssueAISweepBatchSize,
	})
	if err != nil || len(cl.Claims) != 1 {
		t.Fatalf("claim while admin lock held = (%+v, %v), want 1 claim without waiting", cl, err)
	}
	if err := adminTx.Rollback(); err != nil {
		t.Fatal(err)
	}

	// Direction 2: Claim advisory lock held for agent-btei3a1 -> Admin role advisory lock acquires without waiting.
	claimTx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = claimTx.Rollback() }()
	if _, err := claimTx.ExecContext(
		ctx,
		`SELECT pg_advisory_xact_lock($1, $2)`,
		issueAIOwnerClaimAdvisoryLockNamespace,
		hashIssueAIOwner(collidingOwner),
	); err != nil {
		t.Fatal(err)
	}

	adminTx2, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = adminTx2.Rollback() }()
	adminCtx, cancel2 := context.WithTimeout(ctx, 2*time.Second)
	defer cancel2()
	var acquired bool
	if err := adminTx2.QueryRowContext(
		adminCtx,
		`SELECT pg_try_advisory_xact_lock($1, $2)`,
		adminRoleAdvisoryLockNamespace,
		0,
	).Scan(&acquired); err != nil || !acquired {
		t.Fatalf("admin lock while claim lock held: acquired=%v err=%v, want true/nil", acquired, err)
	}
}

// --- Item 5: Cross-dialect input validation parity ---

func TestIssueAIJobInputValidationParity(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 2, 24576)
		proj, err := store.CreateProject(ctx, "ValParity", "val-parity")
		if err != nil {
			t.Fatal(err)
		}
		configureProjectAIForTest(t, store, proj.ID, true, 20, false)
		iss := seedIssueForAITest(t, store, proj.ID, "vp-1", issue.StatusOpen, clock.Now())
		cr, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "vp-seed",
		})
		if err != nil {
			t.Fatal(err)
		}
		cl, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-vp", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		epoch := cl.Claims[0].ClaimEpoch

		// 1. JSON validation (surrogates + extreme numbers + accepted counterparts) across every JSONB field.
		badJSONs := []struct {
			name string
			raw  json.RawMessage
		}{
			{name: "lone_high_surrogate", raw: json.RawMessage(`{"x":"\ud83d"}`)},
			{name: "lone_low_surrogate", raw: json.RawMessage(`{"x":"\ude00"}`)},
			{name: "reversed_surrogate_pair", raw: json.RawMessage(`{"x":"\ude00\ud83d"}`)},
			{name: "nul_escape", raw: json.RawMessage(`{"x":"a\u0000b"}`)},
			{name: "exp_200000", raw: json.RawMessage(`{"n":1e200000}`)},
			{name: "exp_1000000", raw: json.RawMessage(`{"n":1e1000000}`)},
			{name: "exp_neg_20000", raw: json.RawMessage(`{"n":1e-20000}`)},
			{name: "exp_1001", raw: json.RawMessage(`{"n":1e1001}`)},
			{name: "exp_neg_1001", raw: json.RawMessage(`{"n":1e-1001}`)},
		}

		for _, tc := range badJSONs {
			t.Run("bad_json/"+tc.name, func(t *testing.T) {
				snap := sampleSnapshotInput()
				snap.OmissionManifest = tc.raw
				if _, err := store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
					JobID: cr.Job.ID, Owner: "agent-vp", ClaimEpoch: epoch, Snapshot: snap,
				}); !errors.Is(err, ErrIssueAIInvalidText) {
					t.Fatalf("SaveSnapshot(%s) = %v, want ErrIssueAIInvalidText", tc.name, err)
				}

				for _, field := range []string{"messages", "model_params", "thinking_config", "snapshot"} {
					inv := sampleInvocationInput()
					snapIn := sampleSnapshotInput()
					switch field {
					case "messages":
						inv.Messages = tc.raw
					case "model_params":
						inv.ModelParams = tc.raw
					case "thinking_config":
						inv.ThinkingConfig = tc.raw
					case "snapshot":
						snapIn.OmissionManifest = tc.raw
					}
					if _, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
						JobID: cr.Job.ID, Owner: "agent-vp", ClaimEpoch: epoch,
						Snapshot: &snapIn, Invocation: inv,
						BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
					}); !errors.Is(err, ErrIssueAIInvalidText) {
						t.Fatalf("StartAttempt(%s/%s) = %v, want ErrIssueAIInvalidText", field, tc.name, err)
					}
				}
			})
		}

		// Verify no snapshot or attempt was created by any rejected JSON.
		if _, found, err := store.GetIssueAIContextSnapshot(ctx, cr.Job.ID); err != nil || found {
			t.Fatalf("rejected bad JSON should leave no snapshot: found=%v err=%v", found, err)
		}
		if atts, err := store.ListIssueAIAttempts(ctx, cr.Job.ID); err != nil || len(atts) != 0 {
			t.Fatalf("rejected bad JSON should leave 0 attempts: atts=%d err=%v", len(atts), err)
		}

		// Accepted JSON counterparts: valid surrogate pair, escaped backslash before ud83d, ordinary numbers, stringified big exp.
		goodJSON := json.RawMessage(
			`{"emoji":"\ud83d\ude00","escaped":"\\ud83d","int64":9223372036854775807,"maxf":1e308,"negz":-0.0,"small":1E-300,"str":"1e200000"}`,
		)
		goodSnap := sampleSnapshotInput()
		goodSnap.OmissionManifest = goodJSON
		goodInv := sampleInvocationInput()
		goodInv.Messages = goodJSON
		goodInv.ModelParams = goodJSON
		goodInv.ThinkingConfig = goodJSON
		st, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: cr.Job.ID, Owner: "agent-vp", ClaimEpoch: epoch,
			Snapshot: &goodSnap, Invocation: goodInv,
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil || st.Outcome != IssueAIStartAttemptStarted {
			t.Fatalf("StartAttempt with accepted JSON = (%+v, %v), want Started", st, err)
		}

		// Test bad JSON on CompleteIssueAIAttempt (Projection and ToolCalls).
		for _, tc := range badJSONs {
			t.Run("bad_complete_json/"+tc.name, func(t *testing.T) {
				if _, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
					JobID: cr.Job.ID, AttemptID: st.Attempt.ID, Owner: "agent-vp", ClaimEpoch: epoch,
					Kind: IssueAICompleteSuccess, Projection: tc.raw,
				}); !errors.Is(err, ErrIssueAIInvalidText) {
					t.Fatalf("Complete(Projection=%s) = %v, want ErrIssueAIInvalidText", tc.name, err)
				}
				if _, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
					JobID: cr.Job.ID, AttemptID: st.Attempt.ID, Owner: "agent-vp", ClaimEpoch: epoch,
					Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"ok"}`),
					ToolCalls: tc.raw,
				}); !errors.Is(err, ErrIssueAIInvalidText) {
					t.Fatalf("Complete(ToolCalls=%s) = %v, want ErrIssueAIInvalidText", tc.name, err)
				}
			})
		}

		// 2. 32-bit integer column bounds -> ErrIssueAIInvalidInput on both dialects.
		overInt32 := math.MaxInt32 + 1
		t.Run("int32_bounds", func(t *testing.T) {
			snapOver := sampleSnapshotInput()
			snapOver.ContextBytes = overInt32
			if _, err := store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
				JobID: cr.Job.ID, Owner: "agent-vp", ClaimEpoch: epoch, Snapshot: snapOver,
			}); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("ContextBytes=2^31: got %v, want ErrIssueAIInvalidInput", err)
			}

			for _, field := range []string{"connect", "total", "max_resp"} {
				inv := sampleInvocationInput()
				switch field {
				case "connect":
					inv.ConnectTimeoutSeconds = overInt32
				case "total":
					inv.TotalTimeoutSeconds = overInt32
				case "max_resp":
					inv.MaxResponseBytes = overInt32
				}
				if _, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
					JobID: cr.Job.ID, Owner: "agent-vp", ClaimEpoch: epoch,
					Invocation: inv, BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
				}); !errors.Is(err, ErrIssueAIInvalidInput) {
					t.Fatalf("StartAttempt %s=2^31: got %v, want ErrIssueAIInvalidInput", field, err)
				}
			}

			if _, err := store.AppendIssueAIAttemptEvents(ctx, AppendIssueAIAttemptEventsInput{
				JobID: cr.Job.ID, AttemptID: st.Attempt.ID, Owner: "agent-vp", ClaimEpoch: epoch,
				Events: []IssueAIAttemptEventInput{{Seq: overInt32, Kind: IssueAIAttemptEventKindContent, Data: "x"}},
			}); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("event seq=2^31: got %v, want ErrIssueAIInvalidInput", err)
			}

			if _, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss, LifecycleEventID: overInt32,
			}); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("LifecycleEventID=2^31: got %v, want ErrIssueAIInvalidInput", err)
			}

			if _, err := store.SweepIssueAIJobs(ctx, SweepIssueAIJobsInput{
				BatchSize: overInt32, LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			}); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("Sweep BatchSize=2^31: got %v, want ErrIssueAIInvalidInput", err)
			}

			if _, err := store.DeleteExpiredIssueAIJobs(
				ctx,
				IssueAIJobStatusSucceeded,
				time.Hour,
				overInt32,
			); !errors.Is(
				err,
				ErrIssueAIInvalidInput,
			) {
				t.Fatalf("DeleteExpired batchSize=2^31: got %v, want ErrIssueAIInvalidInput", err)
			}

			if _, err := store.ListPendingIssueAICompletionNotices(
				ctx,
				overInt32,
			); !errors.Is(
				err,
				ErrIssueAIInvalidInput,
			) {
				t.Fatalf("ListPending limit=2^31: got %v, want ErrIssueAIInvalidInput", err)
			}

			if _, err := store.ListIssueAIAttemptEvents(ctx, st.Attempt.ID, 0, overInt32); !errors.Is(
				err,
				ErrIssueAIInvalidInput,
			) {
				t.Fatalf("ListEvents limit=2^31: got %v, want ErrIssueAIInvalidInput", err)
			}
		})

		// 3. Identifiers > int32 (2^40) on reads and fenced writes -> not found / stale_epoch, never driver error.
		const hugeID = 1 << 40
		t.Run("huge_identifiers_2_40", func(t *testing.T) {
			if _, err := store.GetIssueAIJob(ctx, hugeID); !IsNotFound(err) {
				t.Fatalf("GetIssueAIJob(2^40) = %v, want NotFound", err)
			}
			if _, ok, err := store.GetActiveIssueAIJob(ctx, hugeID, iss); err != nil || ok {
				t.Fatalf("GetActiveIssueAIJob(2^40, iss) = (%v, %v), want (false, nil)", ok, err)
			}
			if _, ok, err := store.GetActiveIssueAIJob(ctx, proj.ID, hugeID); err != nil || ok {
				t.Fatalf("GetActiveIssueAIJob(proj, 2^40) = (%v, %v), want (false, nil)", ok, err)
			}
			if _, ok, err := store.GetIssueAIContextSnapshot(ctx, hugeID); err != nil || ok {
				t.Fatalf("GetIssueAIContextSnapshot(2^40) = (%v, %v), want (false, nil)", ok, err)
			}
			if list, err := store.ListIssueAIAttempts(ctx, hugeID); err != nil || len(list) != 0 {
				t.Fatalf("ListIssueAIAttempts(2^40) = (%d, %v), want (0, nil)", len(list), err)
			}
			if evs, err := store.ListIssueAIAttemptEvents(ctx, hugeID, 0, 10); err != nil || len(evs) != 0 {
				t.Fatalf("ListIssueAIAttemptEvents(2^40) = (%d, %v), want (0, nil)", len(evs), err)
			}
			if evs, err := store.ListIssueAIAttemptEvents(ctx, st.Attempt.ID, hugeID, 10); err != nil || len(evs) != 0 {
				t.Fatalf("ListIssueAIAttemptEvents(afterSeq=2^40) = (%d, %v), want (0, nil)", len(evs), err)
			}

			if res, err := store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
				JobID: hugeID, Owner: "agent-vp", ClaimEpoch: 1, Snapshot: sampleSnapshotInput(),
			}); err != nil || res.Outcome != IssueAIFenceOutcomeStaleEpoch {
				t.Fatalf("SaveSnapshot(2^40) = (%+v, %v), want StaleEpoch", res, err)
			}
			if res, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID: hugeID, Owner: "agent-vp", ClaimEpoch: 1,
				Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
				BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			}); err != nil || res.Outcome != IssueAIStartAttemptStaleEpoch {
				t.Fatalf("StartAttempt(2^40) = (%+v, %v), want StaleEpoch", res, err)
			}
			if res, err := store.RecordIssueAIPrepareFailure(ctx, RecordIssueAIPrepareFailureInput{
				JobID: hugeID, Owner: "agent-vp", ClaimEpoch: 1, RetryDelay: 5 * time.Second,
			}); err != nil || res.Outcome != IssueAIPrepareFailureStaleEpoch {
				t.Fatalf("PrepareFailure(2^40) = (%+v, %v), want StaleEpoch", res, err)
			}
			if res, err := store.AppendIssueAIAttemptEvents(ctx, AppendIssueAIAttemptEventsInput{
				JobID: hugeID, AttemptID: 1, Owner: "agent-vp", ClaimEpoch: 1,
				Events: []IssueAIAttemptEventInput{{Seq: 1, Kind: IssueAIAttemptEventKindContent, Data: "x"}},
			}); err != nil || res.Outcome != IssueAIAppendEventsStaleEpoch {
				t.Fatalf("AppendEvents(job=2^40) = (%+v, %v), want StaleEpoch", res, err)
			}
			if res, err := store.AppendIssueAIAttemptEvents(ctx, AppendIssueAIAttemptEventsInput{
				JobID: cr.Job.ID, AttemptID: hugeID, Owner: "agent-vp", ClaimEpoch: epoch,
				Events: []IssueAIAttemptEventInput{{Seq: 1, Kind: IssueAIAttemptEventKindContent, Data: "x"}},
			}); err != nil || res.Outcome != IssueAIAppendEventsStaleEpoch {
				t.Fatalf("AppendEvents(attempt=2^40) = (%+v, %v), want StaleEpoch", res, err)
			}
			if res, err := store.RenewIssueAIJobLease(ctx, RenewIssueAIJobLeaseInput{
				JobID: hugeID, Owner: "agent-vp", ClaimEpoch: 1, LeaseDuration: 30 * time.Second,
			}); err != nil || res.Outcome != IssueAIRenewOutcomeStaleEpoch {
				t.Fatalf("Renew(2^40) = (%+v, %v), want StaleEpoch", res, err)
			}
			if res, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
				JobID: hugeID, AttemptID: 1, Owner: "agent-vp", ClaimEpoch: 1,
				Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"x"}`),
			}); err != nil || res.Outcome != IssueAICompleteOutcomeStaleEpoch {
				t.Fatalf("Complete(job=2^40) = (%+v, %v), want StaleEpoch", res, err)
			}
			if res, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
				JobID: cr.Job.ID, AttemptID: hugeID, Owner: "agent-vp", ClaimEpoch: epoch,
				Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"x"}`),
			}); err != nil || res.Outcome != IssueAICompleteOutcomeStaleEpoch {
				t.Fatalf("Complete(attempt=2^40) = (%+v, %v), want StaleEpoch", res, err)
			}
			if res, err := store.ReleaseIssueAIJob(ctx, ReleaseIssueAIJobInput{
				JobID: hugeID, Owner: "agent-vp", ClaimEpoch: 1,
			}); err != nil || res.Outcome != IssueAIReleaseOutcomeStaleEpoch {
				t.Fatalf("Release(2^40) = (%+v, %v), want StaleEpoch", res, err)
			}
			if _, err := store.CancelIssueAIJob(
				ctx,
				proj.ID,
				hugeID,
				IssueAITerminalReasonUserCancelled,
			); !IsNotFound(
				err,
			) {
				t.Fatalf("CancelIssueAIJob(job=2^40) = %v, want NotFound", err)
			}
			if _, err := store.MarkIssueAICompletionNoticeEnqueued(ctx, hugeID); !IsNotFound(err) {
				t.Fatalf("MarkEnqueued(2^40) = %v, want NotFound", err)
			}
			if _, err := store.MarkIssueAICompletionNoticeSkipped(ctx, hugeID); !IsNotFound(err) {
				t.Fatalf("MarkSkipped(2^40) = %v, want NotFound", err)
			}
			if _, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
				ProjectID: hugeID, IssueID: iss, LifecycleEventID: 1,
			}); !IsNotFound(err) {
				t.Fatalf("CreateAuto(project=2^40) = %v, want NotFound", err)
			}
			if _, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
				ProjectID: proj.ID, IssueID: hugeID, LifecycleEventID: 1,
			}); !IsNotFound(err) {
				t.Fatalf("CreateAuto(issue=2^40) = %v, want NotFound", err)
			}
			if _, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: hugeID, IssueID: iss, Actor: "alice", IdempotencyKey: "k-huge-p",
			}); !IsNotFound(err) {
				t.Fatalf("CreateManual(project=2^40) = %v, want NotFound", err)
			}
			if _, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: hugeID, Actor: "alice", IdempotencyKey: "k-huge-i",
			}); !IsNotFound(err) {
				t.Fatalf("CreateManual(issue=2^40) = %v, want NotFound", err)
			}
		})

		// 4. Complete with accepted goodJSON in both Projection and ToolCalls succeeds.
		compRes, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: cr.Job.ID, AttemptID: st.Attempt.ID, Owner: "agent-vp", ClaimEpoch: epoch,
			Kind: IssueAICompleteSuccess, Projection: goodJSON, ToolCalls: goodJSON,
		})
		if err != nil || compRes.Outcome != IssueAICompleteOutcomeSettled || !compRes.Published {
			t.Fatalf("Complete with accepted JSON = (%+v, %v), want Settled+Published", compRes, err)
		}

		// 5. Idempotency key and actor length bounds (max 255 bytes).
		t.Run("idempotency_key_and_actor_lengths", func(t *testing.T) {
			key255 := strings.Repeat("k", IssueAIMaxIdempotencyKeyBytes)
			key256 := strings.Repeat("k", IssueAIMaxIdempotencyKeyBytes+1)
			key9000 := make([]byte, 9000)
			for i := range key9000 {
				key9000[i] = byte('a' + (i*31+7)%26)
			}
			actor255 := strings.Repeat("a", IssueAIMaxActorBytes)
			actor256 := strings.Repeat("a", IssueAIMaxActorBytes+1)

			if _, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: key256,
			}); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("key 256 bytes = %v, want ErrIssueAIInvalidInput", err)
			}
			if _, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: string(key9000),
			}); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("key 9000 bytes = %v, want ErrIssueAIInvalidInput", err)
			}
			if _, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss, Actor: actor256, IdempotencyKey: "k-ok-1",
			}); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("actor 256 bytes = %v, want ErrIssueAIInvalidInput", err)
			}
			if _, err := store.DisableGlobalAIAndCancelIssueAIJobs(
				ctx, actor256, IssueAITerminalReasonAIDisabled,
			); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("disable updatedBy 256 bytes = %v, want ErrIssueAIInvalidInput", err)
			}

			// Exact 255-byte key and actor succeed.
			okCr, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss, Actor: actor255, IdempotencyKey: key255,
			})
			if err != nil || okCr.Outcome != IssueAICreateOutcomeCreated {
				t.Fatalf("255-byte key/actor = (%+v, %v), want Created", okCr, err)
			}
		})
	})
}

// --- Item 6: Lifecycle dedupe after coalescing ---

func TestIssueAIJobLifecycleDedupeAfterCoalesce(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "LCDedupe", "lc-dedupe")
		if err != nil {
			t.Fatal(err)
		}
		configureProjectAIForTest(t, store, proj.ID, true, 1, false)

		// Case 1: Reviewer's exact sequence (manual active -> event 77 coalesces -> redelivery while active ->
		// job succeeds -> event 77 redelivered -> duplicate_lifecycle_event, no second job).
		iss1 := seedIssueForAITest(t, store, proj.ID, "lc-1", issue.StatusOpen, clock.Now())
		man1, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss1, Actor: "alice", IdempotencyKey: "lc-m1",
		})
		if err != nil || man1.Job.Trigger != IssueAIJobTriggerManual {
			t.Fatalf("create manual 1: %+v err=%v", man1, err)
		}

		coal1, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss1, LifecycleEventID: 77,
		})
		if err != nil || coal1.Outcome != IssueAICreateOutcomeCoalesced || !coal1.Coalesced ||
			coal1.Job.ID != man1.Job.ID || coal1.Job.Trigger != IssueAIJobTriggerManual ||
			coal1.Job.LifecycleEventID == nil || *coal1.Job.LifecycleEventID != 77 {
			t.Fatalf("coalesce event 77 = (%+v, %v), want Coalesced on manual job with lifecycle_event_id=77",
				coal1, err)
		}

		// Redelivery while the job is STILL active returns duplicate_lifecycle_event.
		redelActive, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss1, LifecycleEventID: 77,
		})
		if err != nil || redelActive.Outcome != IssueAICreateOutcomeDuplicateLifecycleEvent ||
			redelActive.Job.ID != man1.Job.ID {
			t.Fatalf("redelivery while active = (%+v, %v), want DuplicateLifecycleEvent", redelActive, err)
		}

		// Complete job 1 as succeeded.
		cl1, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-lc", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(cl1.Claims) != 1 {
			t.Fatalf("claim1: %+v err=%v", cl1, err)
		}
		st1, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: man1.Job.ID, Owner: "agent-lc", ClaimEpoch: cl1.Claims[0].ClaimEpoch,
			Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: man1.Job.ID, AttemptID: st1.Attempt.ID, Owner: "agent-lc", ClaimEpoch: cl1.Claims[0].ClaimEpoch,
			Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"ok"}`),
		}); err != nil {
			t.Fatal(err)
		}

		// Redeliver event 77 after succeeded -> duplicate_lifecycle_event, no second job!
		redelAfterSucc, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss1, LifecycleEventID: 77,
		})
		if err != nil || redelAfterSucc.Outcome != IssueAICreateOutcomeDuplicateLifecycleEvent ||
			redelAfterSucc.Job.ID != man1.Job.ID {
			t.Fatalf("redelivery after succeeded = (%+v, %v), want DuplicateLifecycleEvent", redelAfterSucc, err)
		}
		if cnt := countTableRows(t, store, `SELECT COUNT(*) FROM issue_ai_jobs WHERE issue_id = ?`, iss1); cnt != 1 {
			t.Fatalf("expected 1 job for iss1, got %d", cnt)
		}

		// Case 2: Same with job failing.
		iss2 := seedIssueForAITest(t, store, proj.ID, "lc-2", issue.StatusOpen, clock.Now())
		man2, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss2, Actor: "alice", IdempotencyKey: "lc-m2",
		})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss2, LifecycleEventID: 78,
		}); err != nil || res.Outcome != IssueAICreateOutcomeCoalesced {
			t.Fatalf("coalesce 78: %+v err=%v", res, err)
		}
		cl2, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-lc", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		st2, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: man2.Job.ID, Owner: "agent-lc", ClaimEpoch: cl2.Claims[0].ClaimEpoch,
			Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: man2.Job.ID, AttemptID: st2.Attempt.ID, Owner: "agent-lc", ClaimEpoch: cl2.Claims[0].ClaimEpoch,
			Kind: IssueAICompleteTerminalFailure, ErrorClass: "auth_failed", TerminalReason: "auth_failed",
		}); err != nil {
			t.Fatal(err)
		}
		if res, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss2, LifecycleEventID: 78,
		}); err != nil || res.Outcome != IssueAICreateOutcomeDuplicateLifecycleEvent || res.Job.ID != man2.Job.ID {
			t.Fatalf("redelivery 78 after fail = (%+v, %v), want DuplicateLifecycleEvent", res, err)
		}

		// Case 3: Same with job cancelled.
		iss3 := seedIssueForAITest(t, store, proj.ID, "lc-3", issue.StatusOpen, clock.Now())
		man3, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss3, Actor: "alice", IdempotencyKey: "lc-m3",
		})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss3, LifecycleEventID: 79,
		}); err != nil || res.Outcome != IssueAICreateOutcomeCoalesced {
			t.Fatalf("coalesce 79: %+v err=%v", res, err)
		}
		if _, err := store.CancelIssueAIJob(ctx, proj.ID, man3.Job.ID, IssueAITerminalReasonUserCancelled); err != nil {
			t.Fatal(err)
		}
		if res, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss3, LifecycleEventID: 79,
		}); err != nil || res.Outcome != IssueAICreateOutcomeDuplicateLifecycleEvent || res.Job.ID != man3.Job.ID {
			t.Fatalf("redelivery 79 after cancel = (%+v, %v), want DuplicateLifecycleEvent", res, err)
		}

		// Case 4: 8 concurrent deliveries of one event (80) into an active manual job.
		iss4 := seedIssueForAITest(t, store, proj.ID, "lc-4", issue.StatusOpen, clock.Now())
		man4, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss4, Actor: "alice", IdempotencyKey: "lc-m4",
		})
		if err != nil {
			t.Fatal(err)
		}
		const concurrency = 8
		var wg sync.WaitGroup
		start := make(chan struct{})
		outcomes := make([]CreateIssueAIJobOutcome, concurrency)
		errs := make([]error, concurrency)
		for i := range concurrency {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				r, cErr := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
					ProjectID: proj.ID, IssueID: iss4, LifecycleEventID: 80,
				})
				outcomes[idx] = r.Outcome
				errs[idx] = cErr
			}(i)
		}
		close(start)
		wg.Wait()

		coalescedCount, dupCount := 0, 0
		for i := range concurrency {
			if errs[i] != nil {
				t.Fatalf("concurrent delivery %d failed: %v", i, errs[i])
			}
			switch outcomes[i] {
			case IssueAICreateOutcomeCoalesced:
				coalescedCount++
			case IssueAICreateOutcomeDuplicateLifecycleEvent:
				dupCount++
			default:
				t.Fatalf("concurrent delivery %d unexpected outcome %q", i, outcomes[i])
			}
		}
		if coalescedCount != 1 || dupCount != concurrency-1 {
			t.Fatalf("8 concurrent deliveries: coalesced=%d dup=%d, want 1/%d", coalescedCount, dupCount, concurrency-1)
		}
		// Cancel man4 and redeliver event 80 -> still duplicate, no second job.
		if _, err := store.CancelIssueAIJob(ctx, proj.ID, man4.Job.ID, IssueAITerminalReasonUserCancelled); err != nil {
			t.Fatal(err)
		}
		if res, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss4, LifecycleEventID: 80,
		}); err != nil || res.Outcome != IssueAICreateOutcomeDuplicateLifecycleEvent {
			t.Fatalf("redelivery 80 after cancel = (%+v, %v), want DuplicateLifecycleEvent", res, err)
		}

		// Case 5: Stamped manual jobs (iss1..iss4, 4 of them!) MUST NOT count against daily_limit=1.
		iss5 := seedIssueForAITest(t, store, proj.ID, "lc-5", issue.StatusOpen, clock.Now())
		auto5, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss5, LifecycleEventID: 81,
		})
		if err != nil || auto5.Outcome != IssueAICreateOutcomeCreated {
			t.Fatalf(
				"first real automatic job with daily_limit=1 after 4 stamped manual jobs = (%+v, %v), want Created",
				auto5,
				err,
			)
		}

		// Case 6: Active job already carrying a DIFFERENT lifecycle id coalesces without overwriting.
		diffCoal, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss5, LifecycleEventID: 82,
		})
		if err != nil || diffCoal.Outcome != IssueAICreateOutcomeCoalesced ||
			diffCoal.Job.LifecycleEventID == nil || *diffCoal.Job.LifecycleEventID != 81 {
			t.Fatalf("different lifecycle id coalesce = (%+v, %v), want Coalesced preserving id=81", diffCoal, err)
		}
	})
}

// --- Item 7: Fence matrix, replay attempts_used, disable attempts, SKIP LOCKED, DeleteProject lock, order/24h, daily/notify ---

func TestIssueAIJobFenceMatrixAndAllRejectionWarns(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		handler := &capturingLogHandler{}
		prevLogger := slog.Default()
		slog.SetDefault(slog.New(handler))
		t.Cleanup(func() { slog.SetDefault(prevLogger) })

		enableGlobalAIForTest(t, store, 3, 24576)
		proj, err := store.CreateProject(ctx, "FenceMatrix", "fence-matrix")
		if err != nil {
			t.Fatal(err)
		}

		type dbSnapshot struct {
			jobs      int
			attempts  int
			snapshots int
			events    int
			jobStatus string
			jobEpoch  int64
			jobOwner  string
			attemptsU int
			prepFails int
			attStatus string
			issueAI   string
		}
		captureState := func(jobID, attID, issueID int) dbSnapshot {
			t.Helper()
			var s dbSnapshot
			s.jobs = countTableRows(t, store, `SELECT COUNT(*) FROM issue_ai_jobs`)
			s.attempts = countTableRows(t, store, `SELECT COUNT(*) FROM issue_ai_attempts`)
			s.snapshots = countTableRows(t, store, `SELECT COUNT(*) FROM issue_ai_context_snapshots`)
			s.events = countTableRows(t, store, `SELECT COUNT(*) FROM issue_ai_attempt_events`)
			if jobID > 0 {
				var owner *string
				_ = store.db.QueryRowContext(
					ctx,
					bind(
						store.dialect,
						`SELECT status, claim_epoch, claim_owner, attempts_used, prepare_failures FROM issue_ai_jobs WHERE id = ?`,
					),
					jobID,
				).Scan(&s.jobStatus, &s.jobEpoch, &owner, &s.attemptsU, &s.prepFails)
				if owner != nil {
					s.jobOwner = *owner
				}
			}
			if attID > 0 {
				_ = store.db.QueryRowContext(
					ctx,
					bind(store.dialect, `SELECT status FROM issue_ai_attempts WHERE id = ?`),
					attID,
				).Scan(&s.attStatus)
			}
			if issueID > 0 {
				var ai *string
				_ = store.db.QueryRowContext(
					ctx,
					bind(store.dialect, `SELECT ai_analysis FROM issues WHERE id = ?`),
					issueID,
				).Scan(&ai)
				if ai != nil {
					s.issueAI = *ai
				}
			}
			return s
		}

		assertOneWarn := func(t *testing.T, jobID int, owner string, epoch int64) {
			t.Helper()
			recs := handler.snapshot()
			warns := 0
			for _, r := range recs {
				if r.Level != slog.LevelWarn {
					continue
				}
				warns++
				if fmt.Sprint(r.Attrs["job_id"]) != fmt.Sprint(jobID) ||
					r.Attrs["owner"] != owner ||
					fmt.Sprint(r.Attrs["claim_epoch"]) != fmt.Sprint(epoch) {
					t.Fatalf("Warn attrs mismatch: got %+v, want job_id=%d owner=%q claim_epoch=%d",
						r.Attrs, jobID, owner, epoch)
				}
			}
			if warns != 1 {
				t.Fatalf("expected exactly 1 Warn log, got %d (%+v)", warns, recs)
			}
		}

		// Helper to run all 7 fenced operations against a (jobID, attID, owner, epoch) tuple and assert unchanged state + 1 Warn each.
		runAll7Ops := func(
			t *testing.T,
			jobID, attID, issueID int,
			owner string,
			epoch int64,
			wantSave IssueAIFenceOutcome,
			wantStart IssueAIStartAttemptOutcome,
			wantPrep IssueAIPrepareFailureOutcome,
			wantAppend IssueAIAppendEventsOutcome,
			wantRenew IssueAIRenewOutcome,
			wantComplete IssueAICompleteOutcome,
			wantRelease IssueAIReleaseOutcome,
		) {
			t.Helper()
			before := captureState(jobID, attID, issueID)

			handler.reset()
			if res, err := store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
				JobID: jobID, Owner: owner, ClaimEpoch: epoch, Snapshot: sampleSnapshotInput(),
			}); err != nil || res.Outcome != wantSave {
				t.Fatalf("SaveSnapshot = (%+v, %v), want %q", res, err, wantSave)
			}
			assertOneWarn(t, jobID, owner, epoch)
			if after := captureState(jobID, attID, issueID); after != before {
				t.Fatalf("SaveSnapshot mutated state: before=%+v after=%+v", before, after)
			}

			handler.reset()
			if res, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID: jobID, Owner: owner, ClaimEpoch: epoch,
				Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
				BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			}); err != nil || res.Outcome != wantStart {
				t.Fatalf("StartAttempt = (%+v, %v), want %q", res, err, wantStart)
			}
			assertOneWarn(t, jobID, owner, epoch)
			if after := captureState(jobID, attID, issueID); after != before {
				t.Fatalf("StartAttempt mutated state: before=%+v after=%+v", before, after)
			}

			handler.reset()
			if res, err := store.RecordIssueAIPrepareFailure(ctx, RecordIssueAIPrepareFailureInput{
				JobID: jobID, Owner: owner, ClaimEpoch: epoch, RetryDelay: 5 * time.Second,
			}); err != nil || res.Outcome != wantPrep {
				t.Fatalf("PrepareFailure = (%+v, %v), want %q", res, err, wantPrep)
			}
			assertOneWarn(t, jobID, owner, epoch)
			if after := captureState(jobID, attID, issueID); after != before {
				t.Fatalf("PrepareFailure mutated state: before=%+v after=%+v", before, after)
			}

			handler.reset()
			if res, err := store.AppendIssueAIAttemptEvents(ctx, AppendIssueAIAttemptEventsInput{
				JobID: jobID, AttemptID: max(attID, 1), Owner: owner, ClaimEpoch: epoch,
				Events: []IssueAIAttemptEventInput{{Seq: 99, Kind: IssueAIAttemptEventKindContent, Data: "stale"}},
			}); err != nil || res.Outcome != wantAppend {
				t.Fatalf("AppendEvents = (%+v, %v), want %q", res, err, wantAppend)
			}
			assertOneWarn(t, jobID, owner, epoch)
			if after := captureState(jobID, attID, issueID); after != before {
				t.Fatalf("AppendEvents mutated state: before=%+v after=%+v", before, after)
			}

			handler.reset()
			if res, err := store.RenewIssueAIJobLease(ctx, RenewIssueAIJobLeaseInput{
				JobID: jobID, Owner: owner, ClaimEpoch: epoch, LeaseDuration: 30 * time.Second,
			}); err != nil || res.Outcome != wantRenew {
				t.Fatalf("Renew = (%+v, %v), want %q", res, err, wantRenew)
			}
			assertOneWarn(t, jobID, owner, epoch)
			if after := captureState(jobID, attID, issueID); after != before {
				t.Fatalf("Renew mutated state: before=%+v after=%+v", before, after)
			}

			handler.reset()
			if res, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
				JobID: jobID, AttemptID: max(attID, 1), Owner: owner, ClaimEpoch: epoch,
				Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"stale"}`),
			}); err != nil || res.Outcome != wantComplete {
				t.Fatalf("Complete = (%+v, %v), want %q", res, err, wantComplete)
			}
			assertOneWarn(t, jobID, owner, epoch)
			if after := captureState(jobID, attID, issueID); after != before {
				t.Fatalf("Complete mutated state: before=%+v after=%+v", before, after)
			}

			handler.reset()
			if res, err := store.ReleaseIssueAIJob(ctx, ReleaseIssueAIJobInput{
				JobID: jobID, Owner: owner, ClaimEpoch: epoch,
			}); err != nil || res.Outcome != wantRelease {
				t.Fatalf("Release = (%+v, %v), want %q", res, err, wantRelease)
			}
			assertOneWarn(t, jobID, owner, epoch)
			if after := captureState(jobID, attID, issueID); after != before {
				t.Fatalf("Release mutated state: before=%+v after=%+v", before, after)
			}
		}

		// Seed a running job at epoch 2 held by "same-owner" (claimed epoch 1, released, re-claimed epoch 2 by SAME owner).
		iss1 := seedIssueForAITest(t, store, proj.ID, "fm-1", issue.StatusOpen, clock.Now())
		j1, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss1, Actor: "alice", IdempotencyKey: "fm-k1",
		})
		if err != nil {
			t.Fatal(err)
		}
		c1, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "same-owner", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(c1.Claims) != 1 || c1.Claims[0].ClaimEpoch != 1 {
			t.Fatalf("claim epoch 1: %+v err=%v", c1, err)
		}
		// Release epoch 1, then re-claim epoch 2 with the SAME owner!
		if rel, err := store.ReleaseIssueAIJob(ctx, ReleaseIssueAIJobInput{
			JobID: j1.Job.ID, Owner: "same-owner", ClaimEpoch: 1,
		}); err != nil || rel.Outcome != IssueAIReleaseOutcomeReleased {
			t.Fatalf("release epoch 1: %+v err=%v", rel, err)
		}
		c2, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "same-owner", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(c2.Claims) != 1 || c2.Claims[0].ClaimEpoch != 2 {
			t.Fatalf("claim epoch 2: %+v err=%v", c2, err)
		}

		// Condition 1: Stale epoch (1) with the SAME owner ("same-owner") while job is running at epoch 2 with NO attempt yet!
		// This kills removing claim_epoch from the fence in Save, Start, PrepareFailure, Renew, Release!
		t.Run("stale_epoch_same_owner", func(t *testing.T) {
			runAll7Ops(
				t, j1.Job.ID, 0, iss1, "same-owner", 1,
				IssueAIFenceOutcomeStaleEpoch,
				IssueAIStartAttemptStaleEpoch,
				IssueAIPrepareFailureStaleEpoch,
				IssueAIAppendEventsStaleEpoch,
				IssueAIRenewOutcomeStaleEpoch,
				IssueAICompleteOutcomeStaleEpoch,
				IssueAIReleaseOutcomeStaleEpoch,
			)
		})

		// Condition 2: Wrong owner with valid current epoch (2).
		t.Run("wrong_owner", func(t *testing.T) {
			runAll7Ops(
				t, j1.Job.ID, 0, iss1, "other-owner", 2,
				IssueAIFenceOutcomeStaleEpoch,
				IssueAIStartAttemptStaleEpoch,
				IssueAIPrepareFailureStaleEpoch,
				IssueAIAppendEventsStaleEpoch,
				IssueAIRenewOutcomeStaleEpoch,
				IssueAICompleteOutcomeStaleEpoch,
				IssueAIReleaseOutcomeStaleEpoch,
			)
		})

		// Start attempt in epoch 2, then fail retryably -> re-claim epoch 3 -> test attempt of another epoch & already settled!
		stEp2, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: j1.Job.ID, Owner: "same-owner", ClaimEpoch: 2,
			Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Test PrepareFailure and Release rejected when attempt already started (Warn check).
		t.Run("attempt_already_started_warns", func(t *testing.T) {
			handler.reset()
			if res, err := store.RecordIssueAIPrepareFailure(ctx, RecordIssueAIPrepareFailureInput{
				JobID: j1.Job.ID, Owner: "same-owner", ClaimEpoch: 2, RetryDelay: 5 * time.Second,
			}); err != nil || res.Outcome != IssueAIPrepareFailureAttemptAlreadyStarted {
				t.Fatalf("PrepareFailure after start = (%+v, %v)", res, err)
			}
			assertOneWarn(t, j1.Job.ID, "same-owner", 2)

			handler.reset()
			if res, err := store.ReleaseIssueAIJob(ctx, ReleaseIssueAIJobInput{
				JobID: j1.Job.ID, Owner: "same-owner", ClaimEpoch: 2,
			}); err != nil || res.Outcome != IssueAIReleaseOutcomeAttemptStarted {
				t.Fatalf("Release after start = (%+v, %v)", res, err)
			}
			assertOneWarn(t, j1.Job.ID, "same-owner", 2)
		})

		// Complete attempt of epoch 2 as retryable failure -> settles attempt, requeues job.
		if _, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: j1.Job.ID, AttemptID: stEp2.Attempt.ID, Owner: "same-owner", ClaimEpoch: 2,
			Kind: IssueAICompleteRetryableFailure, ErrorClass: "timeout", RetryDelay: time.Second,
			TerminalReason: "timeout",
		}); err != nil {
			t.Fatal(err)
		}

		// Re-claim job at epoch 3 by same-owner and start attempt 2.
		clock.Advance(2 * time.Second)
		c3, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "same-owner", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(c3.Claims) != 1 || c3.Claims[0].ClaimEpoch != 3 {
			t.Fatalf("claim epoch 3: %+v err=%v", c3, err)
		}

		// Condition 3: Attempt of another epoch (stEp2 belongs to epoch 2, job is running at epoch 3).
		t.Run("attempt_of_another_epoch", func(t *testing.T) {
			before := captureState(j1.Job.ID, stEp2.Attempt.ID, iss1)
			handler.reset()
			if res, err := store.AppendIssueAIAttemptEvents(ctx, AppendIssueAIAttemptEventsInput{
				JobID: j1.Job.ID, AttemptID: stEp2.Attempt.ID, Owner: "same-owner", ClaimEpoch: 3,
				Events: []IssueAIAttemptEventInput{{Seq: 1, Kind: IssueAIAttemptEventKindContent, Data: "x"}},
			}); err != nil || res.Outcome != IssueAIAppendEventsStaleEpoch {
				t.Fatalf("Append(other epoch attempt) = (%+v, %v), want StaleEpoch", res, err)
			}
			assertOneWarn(t, j1.Job.ID, "same-owner", 3)

			handler.reset()
			if res, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
				JobID: j1.Job.ID, AttemptID: stEp2.Attempt.ID, Owner: "same-owner", ClaimEpoch: 3,
				Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"x"}`),
			}); err != nil || res.Outcome != IssueAICompleteOutcomeStaleEpoch {
				t.Fatalf("Complete(other epoch attempt) = (%+v, %v), want StaleEpoch", res, err)
			}
			assertOneWarn(t, j1.Job.ID, "same-owner", 3)

			if after := captureState(j1.Job.ID, stEp2.Attempt.ID, iss1); after != before {
				t.Fatalf("attempt_of_another_epoch mutated state: before=%+v after=%+v", before, after)
			}
		})

		// Condition 4: Attempt already settled (complete replay -> already_settled; append -> stale_epoch/settled).
		t.Run("attempt_already_settled", func(t *testing.T) {
			before := captureState(j1.Job.ID, stEp2.Attempt.ID, iss1)
			handler.reset()
			if res, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
				JobID: j1.Job.ID, AttemptID: stEp2.Attempt.ID, Owner: "same-owner", ClaimEpoch: 2,
				Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"replay"}`),
			}); err != nil || res.Outcome != IssueAICompleteOutcomeAlreadySettled {
				t.Fatalf("Complete(already settled) = (%+v, %v), want AlreadySettled", res, err)
			}
			assertOneWarn(t, j1.Job.ID, "same-owner", 2)
			if after := captureState(j1.Job.ID, stEp2.Attempt.ID, iss1); after != before {
				t.Fatalf("already_settled mutated state: before=%+v after=%+v", before, after)
			}
		})

		// Condition 5: Terminal job (succeeded).
		stEp3, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: j1.Job.ID, Owner: "same-owner", ClaimEpoch: 3,
			Invocation: sampleInvocationInput(), BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: j1.Job.ID, AttemptID: stEp3.Attempt.ID, Owner: "same-owner", ClaimEpoch: 3,
			Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"final"}`),
		}); err != nil {
			t.Fatal(err)
		}
		t.Run("job_terminal", func(t *testing.T) {
			runAll7Ops(
				t, j1.Job.ID, stEp3.Attempt.ID, iss1, "same-owner", 3,
				IssueAIFenceOutcomeStaleEpoch,
				IssueAIStartAttemptStaleEpoch,
				IssueAIPrepareFailureStaleEpoch,
				IssueAIAppendEventsStaleEpoch,
				IssueAIRenewOutcomeStaleEpoch,
				IssueAICompleteOutcomeAlreadySettled,
				IssueAIReleaseOutcomeStaleEpoch,
			)
		})

		// Condition 6: Cancelled job (with a cancelled attempt AND without attempt matching epoch).
		iss2 := seedIssueForAITest(t, store, proj.ID, "fm-2", issue.StatusOpen, clock.Now())
		j2, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss2, Actor: "alice", IdempotencyKey: "fm-k2",
		})
		if err != nil {
			t.Fatal(err)
		}
		cJ2, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-c", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		stJ2, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: j2.Job.ID, Owner: "agent-c", ClaimEpoch: cJ2.Claims[0].ClaimEpoch,
			Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CancelIssueAIJob(ctx, proj.ID, j2.Job.ID, IssueAITerminalReasonUserCancelled); err != nil {
			t.Fatal(err)
		}
		t.Run("job_cancelled", func(t *testing.T) {
			runAll7Ops(
				t, j2.Job.ID, stJ2.Attempt.ID, iss2, "agent-c", cJ2.Claims[0].ClaimEpoch,
				IssueAIFenceOutcomeCancelled,
				IssueAIStartAttemptCancelled,
				IssueAIPrepareFailureCancelled,
				IssueAIAppendEventsCancelled,
				IssueAIRenewOutcomeCancelled,
				IssueAICompleteOutcomeCancelled,
				IssueAIReleaseOutcomeCancelled,
			)
			// Complete with missing attemptID but matching cancelled job epoch also logs Warn + returns Cancelled.
			handler.reset()
			if res, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
				JobID: j2.Job.ID, AttemptID: 999999, Owner: "agent-c", ClaimEpoch: cJ2.Claims[0].ClaimEpoch,
				Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"x"}`),
			}); err != nil || res.Outcome != IssueAICompleteOutcomeCancelled {
				t.Fatalf("Complete(cancelled job, missing attempt) = (%+v, %v), want Cancelled", res, err)
			}
			assertOneWarn(t, j2.Job.ID, "agent-c", cJ2.Claims[0].ClaimEpoch)
		})

		// Condition 7: Job deleted (non-existent).
		t.Run("job_deleted", func(t *testing.T) {
			runAll7Ops(
				t, 999999, 999999, 0, "agent-del", 1,
				IssueAIFenceOutcomeStaleEpoch,
				IssueAIStartAttemptStaleEpoch,
				IssueAIPrepareFailureStaleEpoch,
				IssueAIAppendEventsStaleEpoch,
				IssueAIRenewOutcomeStaleEpoch,
				IssueAICompleteOutcomeStaleEpoch,
				IssueAIReleaseOutcomeStaleEpoch,
			)
		})

		// Condition 8: Remaining rejection Warns (ai_disabled on Save/Start/Complete, lease_lost on Complete,
		// budget_exhausted on Start, attempt_settled on Append).
		t.Run("remaining_rejection_warns", func(t *testing.T) {
			// Lease-lost attempt -> Complete logs Warn + returns StaleEpoch.
			iss3 := seedIssueForAITest(t, store, proj.ID, "fm-3", issue.StatusOpen, clock.Now())
			j3, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss3, Actor: "alice", IdempotencyKey: "fm-k3",
			})
			if err != nil {
				t.Fatal(err)
			}
			c3, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
				Owner: "agent-ll", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
				LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
				SweepLimit: DefaultIssueAISweepBatchSize,
			})
			if err != nil {
				t.Fatal(err)
			}
			st3, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID: j3.Job.ID, Owner: "agent-ll", ClaimEpoch: c3.Claims[0].ClaimEpoch,
				Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
				BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			})
			if err != nil {
				t.Fatal(err)
			}
			clock.Advance(31 * time.Second)
			if _, err := store.SweepIssueAIJobs(ctx, SweepIssueAIJobsInput{
				BatchSize: 10, LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			}); err != nil {
				t.Fatal(err)
			}
			handler.reset()
			if res, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
				JobID: j3.Job.ID, AttemptID: st3.Attempt.ID, Owner: "agent-ll", ClaimEpoch: c3.Claims[0].ClaimEpoch,
				Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"x"}`),
			}); err != nil || res.Outcome != IssueAICompleteOutcomeStaleEpoch {
				t.Fatalf("Complete(lease_lost) = (%+v, %v), want StaleEpoch", res, err)
			}
			assertOneWarn(t, j3.Job.ID, "agent-ll", c3.Claims[0].ClaimEpoch)

			// Budget exhausted on Start logs Warn.
			clock.Advance(10 * time.Second)
			c3b, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
				Owner: "agent-ll", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
				LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
				SweepLimit: DefaultIssueAISweepBatchSize,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.db.ExecContext(
				ctx,
				bind(store.dialect, `UPDATE issue_ai_jobs SET attempts_used = max_attempts WHERE id = ?`),
				j3.Job.ID,
			); err != nil {
				t.Fatal(err)
			}
			handler.reset()
			if res, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID: j3.Job.ID, Owner: "agent-ll", ClaimEpoch: c3b.Claims[0].ClaimEpoch,
				Invocation: sampleInvocationInput(), BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			}); err != nil || res.Outcome != IssueAIStartAttemptBudgetExhausted {
				t.Fatalf("Start(budget_exhausted) = (%+v, %v), want BudgetExhausted", res, err)
			}
			assertOneWarn(t, j3.Job.ID, "agent-ll", c3b.Claims[0].ClaimEpoch)

			// AI disabled on Save, Start, Complete (direct ai_settings.enabled=false while job still running).
			iss4 := seedIssueForAITest(t, store, proj.ID, "fm-4", issue.StatusOpen, clock.Now())
			j4, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss4, Actor: "alice", IdempotencyKey: "fm-k4",
			})
			if err != nil {
				t.Fatal(err)
			}
			c4, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
				Owner: "agent-dis", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
				LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
				SweepLimit: DefaultIssueAISweepBatchSize,
			})
			if err != nil {
				t.Fatal(err)
			}
			st4, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID: j4.Job.ID, Owner: "agent-dis", ClaimEpoch: c4.Claims[0].ClaimEpoch,
				Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
				BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.db.ExecContext(ctx, `UPDATE ai_settings SET enabled = FALSE WHERE id = 1`); err != nil {
				t.Fatal(err)
			}
			handler.reset()
			if res, err := store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
				JobID: j4.Job.ID, Owner: "agent-dis", ClaimEpoch: c4.Claims[0].ClaimEpoch,
				Snapshot: sampleSnapshotInput(),
			}); err != nil || res.Outcome != IssueAIFenceOutcomeAIDisabled {
				t.Fatalf("Save(ai_disabled) = (%+v, %v)", res, err)
			}
			assertOneWarn(t, j4.Job.ID, "agent-dis", c4.Claims[0].ClaimEpoch)

			handler.reset()
			if res, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID: j4.Job.ID, Owner: "agent-dis", ClaimEpoch: c4.Claims[0].ClaimEpoch,
				Invocation: sampleInvocationInput(), BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			}); err != nil || res.Outcome != IssueAIStartAttemptAIDisabled {
				t.Fatalf("Start(ai_disabled) = (%+v, %v)", res, err)
			}
			assertOneWarn(t, j4.Job.ID, "agent-dis", c4.Claims[0].ClaimEpoch)

			handler.reset()
			if res, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
				JobID: j4.Job.ID, AttemptID: st4.Attempt.ID, Owner: "agent-dis", ClaimEpoch: c4.Claims[0].ClaimEpoch,
				Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"x"}`),
			}); err != nil || res.Outcome != IssueAICompleteOutcomeAIDisabled {
				t.Fatalf("Complete(ai_disabled) = (%+v, %v)", res, err)
			}
			assertOneWarn(t, j4.Job.ID, "agent-dis", c4.Claims[0].ClaimEpoch)

			// Append when attempt is already settled (simulate settled attempt under running job).
			if _, err := store.db.ExecContext(
				ctx,
				store.alertClockSQL(
					`UPDATE issue_ai_attempts SET status = 'succeeded', finished_at = CURRENT_TIMESTAMP WHERE id = ?`,
				),
				st4.Attempt.ID,
			); err != nil {
				t.Fatal(err)
			}
			handler.reset()
			if res, err := store.AppendIssueAIAttemptEvents(ctx, AppendIssueAIAttemptEventsInput{
				JobID: j4.Job.ID, AttemptID: st4.Attempt.ID, Owner: "agent-dis", ClaimEpoch: c4.Claims[0].ClaimEpoch,
				Events: []IssueAIAttemptEventInput{{Seq: 1, Kind: IssueAIAttemptEventKindContent, Data: "x"}},
			}); err != nil || res.Outcome != IssueAIAppendEventsAttemptSettled {
				t.Fatalf("Append(attempt_settled) = (%+v, %v)", res, err)
			}
			assertOneWarn(t, j4.Job.ID, "agent-dis", c4.Claims[0].ClaimEpoch)

			// Out-of-range int32 attemptID on Append and jobID on Renew also emit 1 Warn.
			const hugeID = 1 << 40
			handler.reset()
			if res, err := store.AppendIssueAIAttemptEvents(ctx, AppendIssueAIAttemptEventsInput{
				JobID: j4.Job.ID, AttemptID: hugeID, Owner: "agent-dis", ClaimEpoch: c4.Claims[0].ClaimEpoch,
				Events: []IssueAIAttemptEventInput{{Seq: 1, Kind: IssueAIAttemptEventKindContent, Data: "x"}},
			}); err != nil || res.Outcome != IssueAIAppendEventsStaleEpoch {
				t.Fatalf("Append(huge attemptID) = (%+v, %v)", res, err)
			}
			assertOneWarn(t, j4.Job.ID, "agent-dis", c4.Claims[0].ClaimEpoch)

			handler.reset()
			if res, err := store.RenewIssueAIJobLease(ctx, RenewIssueAIJobLeaseInput{
				JobID: hugeID, Owner: "agent-dis", ClaimEpoch: 1, LeaseDuration: 30 * time.Second,
			}); err != nil || res.Outcome != IssueAIRenewOutcomeStaleEpoch {
				t.Fatalf("Renew(huge jobID) = (%+v, %v)", res, err)
			}
			assertOneWarn(t, hugeID, "agent-dis", 1)

			// Defensive invariant branches: cancelled attempt under running job on Append,
			// and cancelled job with running attempt on Complete.
			if _, err := store.db.ExecContext(
				ctx,
				store.alertClockSQL(
					`UPDATE issue_ai_attempts SET status = 'cancelled', finished_at = CURRENT_TIMESTAMP WHERE id = ?`,
				),
				st4.Attempt.ID,
			); err != nil {
				t.Fatal(err)
			}
			handler.reset()
			if res, err := store.AppendIssueAIAttemptEvents(ctx, AppendIssueAIAttemptEventsInput{
				JobID: j4.Job.ID, AttemptID: st4.Attempt.ID, Owner: "agent-dis", ClaimEpoch: c4.Claims[0].ClaimEpoch,
				Events: []IssueAIAttemptEventInput{{Seq: 1, Kind: IssueAIAttemptEventKindContent, Data: "x"}},
			}); err != nil || res.Outcome != IssueAIAppendEventsCancelled {
				t.Fatalf("Append(attempt_cancelled) = (%+v, %v)", res, err)
			}
			assertOneWarn(t, j4.Job.ID, "agent-dis", c4.Claims[0].ClaimEpoch)

			if _, err := store.db.ExecContext(
				ctx,
				store.alertClockSQL(`UPDATE issue_ai_attempts SET status = 'running', finished_at = NULL WHERE id = ?`),
				st4.Attempt.ID,
			); err != nil {
				t.Fatal(err)
			}
			if _, err := store.db.ExecContext(
				ctx,
				store.alertClockSQL(
					`UPDATE issue_ai_jobs SET status = 'cancelled', terminal_reason = 'user_cancelled', claim_owner = NULL, lease_until = NULL, finished_at = CURRENT_TIMESTAMP WHERE id = ?`,
				),
				j4.Job.ID,
			); err != nil {
				t.Fatal(err)
			}
			handler.reset()
			if res, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
				JobID: j4.Job.ID, AttemptID: st4.Attempt.ID, Owner: "agent-dis", ClaimEpoch: c4.Claims[0].ClaimEpoch,
				Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"x"}`),
			}); err != nil || res.Outcome != IssueAICompleteOutcomeCancelled {
				t.Fatalf("Complete(job_cancelled with running attempt) = (%+v, %v)", res, err)
			}
			assertOneWarn(t, j4.Job.ID, "agent-dis", c4.Claims[0].ClaimEpoch)
		})
	})
}

func TestIssueAIJobReplayDoesNotIncrementAttemptsUsed(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		// max_attempts = 4 so incrementing on replay would NOT hit budget exhaustion —
		// re-reading the job row catches any bug immediately!
		enableGlobalAIForTest(t, store, 3, 24576)
		proj, err := store.CreateProject(ctx, "ReplayBudget", "replay-budget")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "rb-1", issue.StatusOpen, clock.Now())
		cr, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "rb-k1",
		})
		if err != nil {
			t.Fatal(err)
		}
		cl, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-rb", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		epoch := cl.Claims[0].ClaimEpoch

		// Sequential start + replay.
		st1, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: cr.Job.ID, Owner: "agent-rb", ClaimEpoch: epoch,
			Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil || st1.Outcome != IssueAIStartAttemptStarted || st1.Job.AttemptsUsed != 1 {
			t.Fatalf("first start: %+v err=%v", st1, err)
		}
		st2, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: cr.Job.ID, Owner: "agent-rb", ClaimEpoch: epoch,
			Invocation: sampleInvocationInput(), BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil || st2.Outcome != IssueAIStartAttemptReplayed || st2.Attempt.ID != st1.Attempt.ID {
			t.Fatalf("replay start: %+v err=%v", st2, err)
		}
		gotJob, err := store.GetIssueAIJob(ctx, cr.Job.ID)
		if err != nil || gotJob.AttemptsUsed != 1 {
			t.Fatalf("GetIssueAIJob after sequential replay: attempts_used=%d (want 1) err=%v",
				gotJob.AttemptsUsed, err)
		}

		// Concurrent replays in the same epoch.
		const n = 8
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make(chan error, n)
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				r, cErr := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
					JobID: cr.Job.ID, Owner: "agent-rb", ClaimEpoch: epoch,
					Invocation: sampleInvocationInput(), BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
				})
				if cErr != nil {
					errs <- cErr
					return
				}
				if r.Outcome != IssueAIStartAttemptReplayed || r.Attempt.ID != st1.Attempt.ID {
					errs <- fmt.Errorf("unexpected replay result: %+v", r)
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for cErr := range errs {
			t.Fatal(cErr)
		}

		gotJob2, err := store.GetIssueAIJob(ctx, cr.Job.ID)
		if err != nil || gotJob2.AttemptsUsed != 1 {
			t.Fatalf("GetIssueAIJob after concurrent replays: attempts_used=%d (want 1) err=%v",
				gotJob2.AttemptsUsed, err)
		}
		atts, err := store.ListIssueAIAttempts(ctx, cr.Job.ID)
		if err != nil || len(atts) != 1 {
			t.Fatalf("ListIssueAIAttempts after concurrent replays: len=%d (want 1) err=%v", len(atts), err)
		}
	})
}

func TestIssueAIJobDisableCancelsRunningAttempts(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 2, 24576)
		proj, err := store.CreateProject(ctx, "DisableAtt", "disable-att")
		if err != nil {
			t.Fatal(err)
		}
		iss1 := seedIssueForAITest(t, store, proj.ID, "da-1", issue.StatusOpen, clock.Now())
		iss2 := seedIssueForAITest(t, store, proj.ID, "da-2", issue.StatusOpen, clock.Now())
		j1, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss1, Actor: "alice", IdempotencyKey: "da-k1",
		})
		if err != nil {
			t.Fatal(err)
		}
		j2, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss2, Actor: "alice", IdempotencyKey: "da-k2",
		})
		if err != nil {
			t.Fatal(err)
		}
		cl, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-da", Limit: 2, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(cl.Claims) != 2 {
			t.Fatalf("claim: %+v err=%v", cl, err)
		}
		for _, c := range cl.Claims {
			if _, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID: c.Job.ID, Owner: "agent-da", ClaimEpoch: c.ClaimEpoch,
				Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
				BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			}); err != nil {
				t.Fatal(err)
			}
		}

		res, err := store.DisableGlobalAIAndCancelIssueAIJobs(ctx, "admin", IssueAITerminalReasonAIDisabled)
		if err != nil || res.CancelledJobs != 2 || res.CancelledAttempts != 2 {
			t.Fatalf("DisableGlobalAIAndCancelIssueAIJobs = (%+v, %v), want 2 jobs / 2 attempts", res, err)
		}
		for _, jobID := range []int{j1.Job.ID, j2.Job.ID} {
			atts, err := store.ListIssueAIAttempts(ctx, jobID)
			if err != nil || len(atts) != 1 || atts[0].Status != IssueAIAttemptStatusCancelled ||
				atts[0].FinishedAt == nil {
				t.Fatalf(
					"job %d attempts after disable = %+v err=%v, want cancelled with finished_at",
					jobID,
					atts,
					err,
				)
			}
		}
	})
}

func TestPostgresIssueAIClaimAndSweepSkipLocked(t *testing.T) {
	if os.Getenv("LO_TEST_PG") != "1" {
		t.Skip("set LO_TEST_PG=1 to run PostgreSQL metadata tests")
	}
	store := newPostgresTestStore(t)
	ctx := context.Background()
	clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	store.SetDatabaseClockForTest(clock.Now)
	t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

	enableGlobalAIForTest(t, store, 2, 24576)
	proj, err := store.CreateProject(ctx, "SkipLocked", "skip-locked")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Claim SKIP LOCKED: hold job1 FOR UPDATE, claim returns job2 and job3 promptly.
	var claimJobs []int
	for i := range 3 {
		iss := seedIssueForAITest(t, store, proj.ID, fmt.Sprintf("sl-c-%d", i), issue.StatusOpen, clock.Now())
		cr, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: fmt.Sprintf("sl-ck-%d", i),
		})
		if err != nil {
			t.Fatal(err)
		}
		claimJobs = append(claimJobs, cr.Job.ID)
	}
	tx1, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx1.Rollback() }()
	if _, err := tx1.ExecContext(
		ctx,
		`SELECT id FROM issue_ai_jobs WHERE id = $1 FOR UPDATE`,
		claimJobs[0],
	); err != nil {
		t.Fatal(err)
	}
	claimCtx, cancel1 := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel1()
	cl, err := store.ClaimIssueAIJobs(claimCtx, ClaimIssueAIJobsInput{
		Owner: "agent-sl", Limit: 3, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
		LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
		SweepLimit: DefaultIssueAISweepBatchSize,
	})
	if err != nil || len(cl.Claims) != 2 {
		t.Fatalf("claim with job0 locked = (%+v, %v), want 2 claims promptly", cl, err)
	}
	if err := tx1.Rollback(); err != nil {
		t.Fatal(err)
	}

	// 2. Sweep (expired running) SKIP LOCKED: claim job0 too, advance past lease, hold job0, sweep settles the other 2 promptly.
	cl0, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
		Owner: "agent-sl", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
		LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
		SweepLimit: DefaultIssueAISweepBatchSize,
	})
	if err != nil || len(cl0.Claims) != 1 {
		t.Fatalf("claim job0: %+v err=%v", cl0, err)
	}
	clock.Advance(31 * time.Second)
	tx2, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx2.Rollback() }()
	if _, err := tx2.ExecContext(
		ctx,
		`SELECT id FROM issue_ai_jobs WHERE id = $1 FOR UPDATE`,
		claimJobs[0],
	); err != nil {
		t.Fatal(err)
	}
	sweepCtx, cancel2 := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel2()
	sw, err := store.SweepIssueAIJobs(sweepCtx, SweepIssueAIJobsInput{
		BatchSize: 10, LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
	})
	if err != nil || sw.PrepareExpiredRequeued != 2 {
		t.Fatalf("sweep expired running with job0 locked = (%+v, %v), want PrepareExpiredRequeued=2 promptly", sw, err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatal(err)
	}
	// Sweep remaining job0 cleanly.
	if _, err := store.SweepIssueAIJobs(ctx, SweepIssueAIJobsInput{
		BatchSize: 10, LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Sweep (stale >24h pending) SKIP LOCKED: advance 25h, hold job0, sweep cancels the other 2 promptly.
	clock.Advance(25 * time.Hour)
	tx3, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx3.Rollback() }()
	if _, err := tx3.ExecContext(
		ctx,
		`SELECT id FROM issue_ai_jobs WHERE id = $1 FOR UPDATE`,
		claimJobs[0],
	); err != nil {
		t.Fatal(err)
	}
	sweepCtx2, cancel3 := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel3()
	sw2, err := store.SweepIssueAIJobs(sweepCtx2, SweepIssueAIJobsInput{
		BatchSize: 10, LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
	})
	if err != nil || sw2.PendingExpiredCancelled != 2 {
		t.Fatalf("sweep stale pending with job0 locked = (%+v, %v), want PendingExpiredCancelled=2 promptly", sw2, err)
	}
	_ = tx3.Rollback()
}

func TestPostgresDeleteProjectLocksJobsBeforeAttemptsAgainstComplete(t *testing.T) {
	if os.Getenv("LO_TEST_PG") != "1" {
		t.Skip("set LO_TEST_PG=1 to run PostgreSQL metadata tests")
	}
	store := newPostgresTestStore(t)
	ctx := context.Background()
	clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	store.SetDatabaseClockForTest(clock.Now)
	t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

	enableGlobalAIForTest(t, store, 1, 24576)
	proj, err := store.CreateProject(ctx, "DPLockJobs", "dp-lock-jobs")
	if err != nil {
		t.Fatal(err)
	}
	iss := seedIssueForAITest(t, store, proj.ID, "dplj-1", issue.StatusOpen, clock.Now())
	cr, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
		ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "dplj-k1",
	})
	if err != nil {
		t.Fatal(err)
	}
	cl, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
		Owner: "agent-dplj", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
		LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
		SweepLimit: DefaultIssueAISweepBatchSize,
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
		JobID: cr.Job.ID, Owner: "agent-dplj", ClaimEpoch: cl.Claims[0].ClaimEpoch,
		Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
		BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Gate DeleteProject at BEFORE DELETE ON issue_ai_context_snapshots (which runs AFTER
	// DELETE FROM issue_ai_attempts and BEFORE DELETE FROM issue_ai_jobs).
	// - WITH lockProjectIssueAIJobsTx: DeleteProject already locked issue_ai_jobs first, so
	//   Complete blocks on issue_ai_jobs, DeleteProject commits, Complete sees job deleted -> StaleEpoch (0 deadlocks).
	// - WITHOUT lockProjectIssueAIJobsTx: DeleteProject holds issue_ai_attempts, Complete locks
	//   issue_ai_jobs and blocks on issue_ai_attempts, releasing gate causes DeleteProject to try
	//   deleting issue_ai_jobs -> deterministic 40P01 deadlock!
	const gateClassID int32 = 992701
	const gateObjID int32 = 1
	gateConn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gateConn.Close()
	if _, err := gateConn.ExecContext(ctx, `SELECT pg_advisory_lock($1, $2)`, gateClassID, gateObjID); err != nil {
		t.Fatal(err)
	}
	var unlocked atomic.Bool
	unlockGate := func() {
		if unlocked.CompareAndSwap(false, true) {
			_, _ = gateConn.ExecContext(ctx, `SELECT pg_advisory_unlock($1, $2)`, gateClassID, gateObjID)
		}
	}
	defer unlockGate()

	if _, err := store.db.ExecContext(ctx, fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION test_dplj_gate_fn() RETURNS trigger AS $$
		BEGIN
			PERFORM pg_advisory_lock(%d, %d);
			PERFORM pg_advisory_unlock(%d, %d);
			RETURN OLD;
		END;
		$$ LANGUAGE plpgsql;
	`, gateClassID, gateObjID, gateClassID, gateObjID)); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer func() {
		unlockGate()
		cancel()
		_, _ = store.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS test_dplj_gate ON issue_ai_context_snapshots`)
		_, _ = store.db.ExecContext(ctx, `DROP FUNCTION IF EXISTS test_dplj_gate_fn()`)
	}()
	if _, err := store.db.ExecContext(ctx, `
		CREATE TRIGGER test_dplj_gate
		BEFORE DELETE ON issue_ai_context_snapshots
		FOR EACH ROW EXECUTE FUNCTION test_dplj_gate_fn()
	`); err != nil {
		t.Fatal(err)
	}

	delErrCh := make(chan error, 1)
	go func() {
		delErrCh <- store.DeleteProject(runCtx, proj.ID)
	}()

	delPID := waitForPostgresLockWaiter(
		t, store.db, 5*time.Second,
		`SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND classid = $1 AND objid = $2 AND NOT granted LIMIT 1`,
		gateClassID, gateObjID,
	)

	compResCh := make(chan CompleteIssueAIAttemptResult, 1)
	compErrCh := make(chan error, 1)
	go func() {
		r, cErr := store.CompleteIssueAIAttempt(runCtx, CompleteIssueAIAttemptInput{
			JobID: cr.Job.ID, AttemptID: st.Attempt.ID, Owner: "agent-dplj", ClaimEpoch: cl.Claims[0].ClaimEpoch,
			Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"dplj"}`),
		})
		compResCh <- r
		compErrCh <- cErr
	}()

	waitForPostgresLockWaiter(
		t, store.db, 5*time.Second,
		`SELECT pid FROM pg_locks
		 WHERE pid <> $1 AND NOT granted AND $1 = ANY(pg_blocking_pids(pid))
		 LIMIT 1`,
		delPID,
	)

	unlockGate()
	delErr := <-delErrCh
	compErr := <-compErrCh
	compRes := <-compResCh
	if delErr != nil {
		t.Fatalf("DeleteProject deadlocked or failed: %v", delErr)
	}
	if compErr != nil || compRes.Outcome != IssueAICompleteOutcomeStaleEpoch {
		t.Fatalf("Complete after DeleteProject = (%+v, %v), want StaleEpoch with nil err", compRes, compErr)
	}
}

func TestIssueAIJobClaimOrderingAnd24hEligibleAtRule(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
		clock := newTestAtomicClock(base)
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 3, 24576)
		proj, err := store.CreateProject(ctx, "OrderAnd24h", "order-24h")
		if err != nil {
			t.Fatal(err)
		}

		// Part 1: 24-hour rule MUST use eligible_at, NOT created_at!
		// Create job24 at T0, claim & fail retryably at T0+10h with 2h delay -> created_at=T0, eligible_at=T0+12h.
		// At T0+25h: created_at is 25h old (>24h), eligible_at is 13h old (<24h) -> MUST be claimed!
		iss24 := seedIssueForAITest(t, store, proj.ID, "o24-1", issue.StatusOpen, clock.Now())
		j24, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss24, Actor: "alice", IdempotencyKey: "o24-k1",
		})
		if err != nil {
			t.Fatal(err)
		}
		c24, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-24", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		st24, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: j24.Job.ID, Owner: "agent-24", ClaimEpoch: c24.Claims[0].ClaimEpoch,
			Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil {
			t.Fatal(err)
		}
		clock.Set(base.Add(10 * time.Hour))
		if _, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: j24.Job.ID, AttemptID: st24.Attempt.ID, Owner: "agent-24", ClaimEpoch: c24.Claims[0].ClaimEpoch,
			Kind: IssueAICompleteRetryableFailure, ErrorClass: "timeout", RetryDelay: 2 * time.Hour,
			TerminalReason: "timeout",
		}); err != nil {
			t.Fatal(err)
		}

		// Advance to T0+25h: created_at is >24h old, eligible_at (T0+12h) is only 13h old!
		clock.Set(base.Add(25 * time.Hour))
		c24b, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-24", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(c24b.Claims) != 1 || c24b.Claims[0].Job.ID != j24.Job.ID ||
			c24b.Swept.PendingExpiredCancelled != 0 {
			t.Fatalf("job with created_at 25h old but eligible_at 13h old MUST be claimed, got %+v err=%v", c24b, err)
		}
		// Finish j24 so it's out of the way for Part 2.
		if _, err := store.CancelIssueAIJob(ctx, proj.ID, j24.Job.ID, IssueAITerminalReasonUserCancelled); err != nil {
			t.Fatal(err)
		}

		// Part 2: Claim ordering where eligible_at, created_at, and id orders ALL differ!
		// Create 4 jobs at base2:
		//   jA (id lowest): created_at = T+0m, requeued with eligible_at = T+20m -> should be 4th!
		//   jB (id 2nd):    created_at = T+5m, requeued with eligible_at = T+10m -> should be 3rd!
		//   jC (id 3rd):    created_at = T+6m, eligible_at = T+6m                -> should be 1st!
		//   jD (id 4th):    created_at = T+2m (via clock), requeued eligible_at = T+10m -> ties jB on eligible_at, beats jB on created_at -> should be 2nd!
		base2 := base.Add(48 * time.Hour)
		makeJob := func(fp string, createdAt time.Time, requeueEligible *time.Time) int {
			t.Helper()
			clock.Set(createdAt)
			iss := seedIssueForAITest(t, store, proj.ID, fp, issue.StatusOpen, createdAt)
			cr, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "ord-" + fp,
			})
			if err != nil {
				t.Fatal(err)
			}
			if requeueEligible != nil {
				cl, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
					Owner: "agent-ord-prep", Limit: 10, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 16,
					LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
					SweepLimit: DefaultIssueAISweepBatchSize,
				})
				if err != nil {
					t.Fatal(err)
				}
				var claimed IssueAIJobClaim
				for _, c := range cl.Claims {
					if c.Job.ID == cr.Job.ID {
						claimed = c
					}
				}
				if claimed.Job.ID != cr.Job.ID {
					t.Fatalf("did not claim %d", cr.Job.ID)
				}
				if _, err := store.RecordIssueAIPrepareFailure(ctx, RecordIssueAIPrepareFailureInput{
					JobID: cr.Job.ID, Owner: "agent-ord-prep", ClaimEpoch: claimed.ClaimEpoch,
					RetryDelay: requeueEligible.Sub(createdAt),
				}); err != nil {
					t.Fatal(err)
				}
			}
			return cr.Job.ID
		}

		t20 := base2.Add(20 * time.Minute)
		t10 := base2.Add(10 * time.Minute)
		jA := makeJob("ord-a", base2, &t20)                    // lowest id, latest eligible_at (+20m)
		jB := makeJob("ord-b", base2.Add(5*time.Minute), &t10) // id 2, created +5m, eligible +10m
		jC := makeJob("ord-c", base2.Add(6*time.Minute), nil)  // id 3, created +6m, eligible +6m (earliest!)
		jD := makeJob(
			"ord-d",
			base2.Add(2*time.Minute),
			&t10,
		) // highest id, created +2m, eligible +10m (beats jB via created_at!)

		clock.Set(base2.Add(25 * time.Minute))
		claimed, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-ord", Limit: 4, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(claimed.Claims) != 4 {
			t.Fatalf("claim 4 ordered jobs = (%+v, %v)", claimed, err)
		}
		gotOrder := []int{
			claimed.Claims[0].Job.ID,
			claimed.Claims[1].Job.ID,
			claimed.Claims[2].Job.ID,
			claimed.Claims[3].Job.ID,
		}
		wantOrder := []int{jC, jD, jB, jA}
		for i := range wantOrder {
			if gotOrder[i] != wantOrder[i] {
				t.Fatalf("claim order = %v, want %v (jC=%d, jD=%d, jB=%d, jA=%d)",
					gotOrder, wantOrder, jC, jD, jB, jA)
			}
		}
	})
}

func TestIssueAIJobDailyLimitIgnoresManualAndNotifyRespectsProjectFlag(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "DailyNotify", "daily-notify")
		if err != nil {
			t.Fatal(err)
		}
		// dailyLimit=1, notifyOnAuto=FALSE.
		configureProjectAIForTest(t, store, proj.ID, true, 1, false)

		// Create & finish 2 manual jobs -> MUST NOT count toward automatic daily limit!
		issM1 := seedIssueForAITest(t, store, proj.ID, "dn-m1", issue.StatusOpen, clock.Now())
		issM2 := seedIssueForAITest(t, store, proj.ID, "dn-m2", issue.StatusOpen, clock.Now())
		publishSucceededIssueAIJobForTest(t, store, proj.ID, issM1, "agent-dn", "dn-mk1", "m1")
		publishSucceededIssueAIJobForTest(t, store, proj.ID, issM2, "agent-dn", "dn-mk2", "m2")

		// Automatic job #1 MUST succeed (not hit daily_limit_reached).
		issA1 := seedIssueForAITest(t, store, proj.ID, "dn-a1", issue.StatusOpen, clock.Now())
		auto1, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: issA1, LifecycleEventID: 901,
		})
		if err != nil || auto1.Outcome != IssueAICreateOutcomeCreated {
			t.Fatalf("automatic job after 2 manual jobs (limit=1) = (%+v, %v), want Created", auto1, err)
		}

		// Succeed auto1 while notify_on_automatic_analysis = false -> CompletionNoticeState MUST stay NULL.
		cl1, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-dn", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		st1, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: auto1.Job.ID, Owner: "agent-dn", ClaimEpoch: cl1.Claims[0].ClaimEpoch,
			Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil {
			t.Fatal(err)
		}
		comp1, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: auto1.Job.ID, AttemptID: st1.Attempt.ID, Owner: "agent-dn", ClaimEpoch: cl1.Claims[0].ClaimEpoch,
			Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"no-notify"}`),
		})
		if err != nil || comp1.CompletionNoticePending || comp1.Job.CompletionNoticeState != nil {
			t.Fatalf("notify=false should NOT set completion_notice_state: %+v err=%v", comp1, err)
		}

		// Enable notify_on_automatic_analysis = true and raise daily limit to 2 -> auto2 MUST set pending.
		configureProjectAIForTest(t, store, proj.ID, true, 2, true)
		issA2 := seedIssueForAITest(t, store, proj.ID, "dn-a2", issue.StatusOpen, clock.Now())
		auto2, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: issA2, LifecycleEventID: 902,
		})
		if err != nil || auto2.Outcome != IssueAICreateOutcomeCreated {
			t.Fatalf("auto2: %+v err=%v", auto2, err)
		}
		cl2, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-dn", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		st2, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: auto2.Job.ID, Owner: "agent-dn", ClaimEpoch: cl2.Claims[0].ClaimEpoch,
			Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil {
			t.Fatal(err)
		}
		comp2, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: auto2.Job.ID, AttemptID: st2.Attempt.ID, Owner: "agent-dn", ClaimEpoch: cl2.Claims[0].ClaimEpoch,
			Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"yes-notify"}`),
		})
		if err != nil || !comp2.CompletionNoticePending || comp2.Job.CompletionNoticeState == nil ||
			*comp2.Job.CompletionNoticeState != IssueAICompletionNoticePending {
			t.Fatalf("notify=true should set completion_notice_state=pending: %+v err=%v", comp2, err)
		}
	})
}

// --- Item 8a–8e: Small corrections ---

func TestIssueAIJobDisableMonotonicUpdatedAtAndCAS(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		// Seed ai_settings with updated_at 1 hour in the FUTURE (host clock is behind stored value).
		futureAt := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
		initial := AISettings{
			Enabled:          true,
			Provider:         "deepseek",
			BaseURL:          "https://api.deepseek.com",
			Model:            "deepseek-reasoner",
			APIKeyCiphertext: "enc:secret",
			MaxTokens:        4096,
			UpdatedAt:        futureAt,
			UpdatedBy:        "alice",
		}
		if err := store.UpsertAISettings(ctx, initial); err != nil {
			t.Fatal(err)
		}
		before, ok, err := store.GetAISettings(ctx)
		if err != nil || !ok {
			t.Fatalf("GetAISettings: ok=%v err=%v", ok, err)
		}

		if _, err := store.DisableGlobalAIAndCancelIssueAIJobs(
			ctx, "bob", IssueAITerminalReasonAIDisabled,
		); err != nil {
			t.Fatal(err)
		}

		after, ok, err := store.GetAISettings(ctx)
		if err != nil || !ok {
			t.Fatalf("GetAISettings after disable: ok=%v err=%v", ok, err)
		}
		if after.Enabled {
			t.Fatalf("expected enabled=false after disable")
		}
		if !after.UpdatedAt.After(before.UpdatedAt) {
			t.Fatalf("updated_at must advance monotonically even when host clock is behind: before=%v after=%v",
				before.UpdatedAt, after.UpdatedAt)
		}
		if after.Provider != initial.Provider || after.BaseURL != initial.BaseURL ||
			after.Model != initial.Model || after.APIKeyCiphertext != initial.APIKeyCiphertext ||
			after.MaxTokens != initial.MaxTokens || after.UpdatedBy != "bob" {
			t.Fatalf("disable clobbered settings fields: got %+v, initial %+v", after, initial)
		}

		// Stale CAS using pre-disable snapshot MUST be refused.
		next := before
		next.Enabled = true
		next.UpdatedBy = "stale-writer"
		swapped, err := store.CompareAndSwapAISettings(ctx, &before, next)
		if err != nil || swapped {
			t.Fatalf("stale CAS after disable = (%v, %v), want (false, nil)", swapped, err)
		}
	})
}

func TestIssueAIJobNoSilentDefaultsAndBlankContextRejected(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "NoDefaults", "no-defaults")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "nd-1", issue.StatusOpen, clock.Now())
		cr, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "nd-k1",
		})
		if err != nil {
			t.Fatal(err)
		}

		// Zero and negative batch sizes / limits -> ErrIssueAIInvalidInput.
		for _, bad := range []int{0, -1, -100} {
			if _, err := store.SweepIssueAIJobs(ctx, SweepIssueAIJobsInput{
				BatchSize: bad, LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			}); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("Sweep(BatchSize=%d) = %v, want ErrIssueAIInvalidInput", bad, err)
			}
			if _, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
				Owner: "agent-nd", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
				LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
				SweepLimit: bad,
			}); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("Claim(SweepLimit=%d) = %v, want ErrIssueAIInvalidInput", bad, err)
			}
			if _, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
				Owner: "agent-nd", Limit: bad, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
				LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
				SweepLimit: 10,
			}); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("Claim(Limit=%d) = %v, want ErrIssueAIInvalidInput", bad, err)
			}
			if _, err := store.DeleteExpiredIssueAIJobs(ctx, IssueAIJobStatusSucceeded, time.Hour, bad); !errors.Is(
				err,
				ErrIssueAIInvalidInput,
			) {
				t.Fatalf("DeleteExpired(batchSize=%d) = %v, want ErrIssueAIInvalidInput", bad, err)
			}
			if _, err := store.ListPendingIssueAICompletionNotices(ctx, bad); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("ListPending(limit=%d) = %v, want ErrIssueAIInvalidInput", bad, err)
			}
			if _, err := store.ListIssueAIAttemptEvents(ctx, 1, 0, bad); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("ListEvents(limit=%d) = %v, want ErrIssueAIInvalidInput", bad, err)
			}
		}

		// Empty / whitespace terminal reasons -> ErrIssueAIInvalidInput.
		for _, emptyReason := range []string{"", "   ", "\t\n"} {
			if _, err := store.DisableGlobalAIAndCancelIssueAIJobs(ctx, "admin", emptyReason); !errors.Is(
				err,
				ErrIssueAIInvalidInput,
			) {
				t.Fatalf("Disable(reason=%q) = %v, want ErrIssueAIInvalidInput", emptyReason, err)
			}
			if _, err := store.CancelIssueAIJob(ctx, proj.ID, cr.Job.ID, emptyReason); !errors.Is(
				err,
				ErrIssueAIInvalidInput,
			) {
				t.Fatalf("CancelOne(reason=%q) = %v, want ErrIssueAIInvalidInput", emptyReason, err)
			}
			if _, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID: cr.Job.ID, Owner: "agent-nd", ClaimEpoch: 1,
				Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
				BudgetExhaustedReason: emptyReason,
			}); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("StartAttempt(budgetReason=%q) = %v, want ErrIssueAIInvalidInput", emptyReason, err)
			}
		}

		// Claim job to test blank context_text rejection (8c).
		cl, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-nd", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(cl.Claims) != 1 {
			t.Fatalf("claim: %+v err=%v", cl, err)
		}
		for _, blank := range []string{"", " ", "   \t\n\r  "} {
			snap := sampleSnapshotInput()
			snap.ContextText = blank
			if _, err := store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
				JobID: cr.Job.ID, Owner: "agent-nd", ClaimEpoch: cl.Claims[0].ClaimEpoch, Snapshot: snap,
			}); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("SaveSnapshot(blank=%q) = %v, want ErrIssueAIInvalidInput", blank, err)
			}
			if _, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID: cr.Job.ID, Owner: "agent-nd", ClaimEpoch: cl.Claims[0].ClaimEpoch,
				Snapshot: &snap, Invocation: sampleInvocationInput(),
				BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			}); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("StartAttempt(blank=%q) = %v, want ErrIssueAIInvalidInput", blank, err)
			}
		}
	})
}

func TestIssueAIJobStartAttemptSnapshotRules(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 2, 24576)
		proj, err := store.CreateProject(ctx, "SnapRules", "snap-rules")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "sr-1", issue.StatusOpen, clock.Now())
		cr, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "sr-k1",
		})
		if err != nil {
			t.Fatal(err)
		}
		cl, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-sr", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		epoch := cl.Claims[0].ClaimEpoch

		// 1. Neither stored nor passed snapshot -> ErrIssueAIInvalidInput, no attempt created, attempts_used stays 0.
		if res, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: cr.Job.ID, Owner: "agent-sr", ClaimEpoch: epoch,
			Snapshot: nil, Invocation: sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		}); !errors.Is(err, ErrIssueAIInvalidInput) || res.Outcome != "" {
			t.Fatalf("StartAttempt without snapshot = (%+v, %v), want ErrIssueAIInvalidInput", res, err)
		}
		gotJob, err := store.GetIssueAIJob(ctx, cr.Job.ID)
		if err != nil || gotJob.AttemptsUsed != 0 {
			t.Fatalf("attempts_used should stay 0, got %+v err=%v", gotJob, err)
		}
		if atts, err := store.ListIssueAIAttempts(ctx, cr.Job.ID); err != nil || len(atts) != 0 {
			t.Fatalf("no attempt should be created, got %d err=%v", len(atts), err)
		}

		// 2. Save snapshot S1 first; StartAttempt passes a DIFFERENT snapshot S2 -> ErrIssueAIContextSnapshotMismatch,
		// nothing created or modified; passing identical S1 succeeds and returns stored S1.
		s1 := sampleSnapshotInput()
		s1.ContextText = `{"stored":"original-s1"}`
		if res, err := store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
			JobID: cr.Job.ID, Owner: "agent-sr", ClaimEpoch: epoch, Snapshot: s1,
		}); err != nil || res.Outcome != IssueAIFenceOutcomeOK || !res.Created {
			t.Fatalf("save S1: %+v err=%v", res, err)
		}

		s2 := sampleSnapshotInput()
		s2.ContextText = `{"passed":"different-s2"}`
		if res, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: cr.Job.ID, Owner: "agent-sr", ClaimEpoch: epoch,
			Snapshot: &s2, Invocation: sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		}); !errors.Is(err, ErrIssueAIContextSnapshotMismatch) || errors.Is(err, ErrIssueAIInvalidInput) ||
			res.Outcome != "" {
			t.Fatalf(
				"StartAttempt with S2 when S1 stored = (%+v, %v), want ErrIssueAIContextSnapshotMismatch",
				res,
				err,
			)
		}
		if gotJob, err := store.GetIssueAIJob(ctx, cr.Job.ID); err != nil || gotJob.AttemptsUsed != 0 {
			t.Fatalf("attempts_used should stay 0 after mismatch, got %+v err=%v", gotJob, err)
		}
		if atts, err := store.ListIssueAIAttempts(ctx, cr.Job.ID); err != nil || len(atts) != 0 {
			t.Fatalf("no attempt should be created after mismatch, got %d err=%v", len(atts), err)
		}

		st1, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: cr.Job.ID, Owner: "agent-sr", ClaimEpoch: epoch,
			Snapshot: &s1, Invocation: sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil || st1.Outcome != IssueAIStartAttemptStarted || st1.Snapshot == nil ||
			st1.Snapshot.ContextText != s1.ContextText {
			t.Fatalf("StartAttempt with identical S1 = (%+v, %v), want stored S1 returned", st1, err)
		}

		// 3. Requeue and re-claim in epoch 2; StartAttempt with Snapshot: nil succeeds using stored S1!
		if _, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: cr.Job.ID, AttemptID: st1.Attempt.ID, Owner: "agent-sr", ClaimEpoch: epoch,
			Kind: IssueAICompleteRetryableFailure, ErrorClass: "timeout", RetryDelay: time.Second,
			TerminalReason: "timeout",
		}); err != nil {
			t.Fatal(err)
		}
		clock.Advance(2 * time.Second)
		cl2, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-sr", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		st2, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: cr.Job.ID, Owner: "agent-sr", ClaimEpoch: cl2.Claims[0].ClaimEpoch,
			Snapshot: nil, Invocation: sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil || st2.Outcome != IssueAIStartAttemptStarted || st2.Snapshot == nil ||
			st2.Snapshot.ContextText != s1.ContextText {
			t.Fatalf("StartAttempt epoch 2 with Snapshot=nil = (%+v, %v), want stored S1 returned", st2, err)
		}
	})
}

func TestIssueAIJobReadHelpersReturnUTCAndEqualAcrossDialects(t *testing.T) {
	type readBundle struct {
		activeJob    IssueAIJob
		finalJob     IssueAIJob
		snapshot     IssueAIContextSnapshot
		attempts     []IssueAIAttempt
		events       []IssueAIAttemptEvent
		pendingList  []IssueAIJob
		renewLeaseAt time.Time
	}

	assertUTC := func(t *testing.T, name string, tm time.Time) {
		t.Helper()
		if tm.Location() != time.UTC {
			t.Fatalf("%s location = %v, want UTC (time=%v)", name, tm.Location(), tm)
		}
	}
	assertUTCPtr := func(t *testing.T, name string, tm *time.Time) {
		t.Helper()
		if tm != nil {
			assertUTC(t, name, *tm)
		}
	}

	runScenario := func(t *testing.T, store *Store) readBundle {
		t.Helper()
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 123*1e6, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 2, 24576)
		proj, err := store.CreateProject(ctx, "UTCParity", "utc-parity")
		if err != nil {
			t.Fatal(err)
		}
		configureProjectAIForTest(t, store, proj.ID, true, 10, true)
		iss := seedIssueForAITest(t, store, proj.ID, "utc-1", issue.StatusOpen, clock.Now())

		cr, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, LifecycleEventID: 500,
		})
		if err != nil {
			t.Fatal(err)
		}
		clock.Advance(1500 * time.Millisecond)
		cl1, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-utc", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertUTC(t, "claim.LeaseUntil", cl1.Claims[0].LeaseUntil)

		clock.Advance(2 * time.Second)
		rn, err := store.RenewIssueAIJobLease(ctx, RenewIssueAIJobLeaseInput{
			JobID: cr.Job.ID, Owner: "agent-utc", ClaimEpoch: cl1.Claims[0].ClaimEpoch, LeaseDuration: 30 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertUTC(t, "renew.LeaseUntil", rn.LeaseUntil)

		activeJob, ok, err := store.GetActiveIssueAIJob(ctx, proj.ID, iss)
		if err != nil || !ok {
			t.Fatalf("GetActiveIssueAIJob: ok=%v err=%v", ok, err)
		}
		assertUTC(t, "activeJob.ContextCutoffAt", activeJob.ContextCutoffAt)
		assertUTC(t, "activeJob.EligibleAt", activeJob.EligibleAt)
		assertUTC(t, "activeJob.CreatedAt", activeJob.CreatedAt)
		assertUTCPtr(t, "activeJob.StartedAt", activeJob.StartedAt)
		assertUTC(t, "activeJob.UpdatedAt", activeJob.UpdatedAt)

		clock.Advance(time.Second)
		st1, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: cr.Job.ID, Owner: "agent-utc", ClaimEpoch: cl1.Claims[0].ClaimEpoch,
			Snapshot: sampleSnapshotInputPtr(), Invocation: sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Second)
		if _, err := store.AppendIssueAIAttemptEvents(ctx, AppendIssueAIAttemptEventsInput{
			JobID: cr.Job.ID, AttemptID: st1.Attempt.ID, Owner: "agent-utc", ClaimEpoch: cl1.Claims[0].ClaimEpoch,
			Events: []IssueAIAttemptEventInput{
				{Seq: 1, Kind: IssueAIAttemptEventKindReasoning, Data: "step1"},
				{Seq: 2, Kind: IssueAIAttemptEventKindContent, Data: "step2"},
			},
		}); err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Second)
		if _, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: cr.Job.ID, AttemptID: st1.Attempt.ID, Owner: "agent-utc", ClaimEpoch: cl1.Claims[0].ClaimEpoch,
			Kind: IssueAICompleteRetryableFailure, ErrorClass: "timeout", RetryDelay: 5 * time.Second,
			TerminalReason: "timeout",
		}); err != nil {
			t.Fatal(err)
		}

		clock.Advance(6 * time.Second)
		cl2, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner: "agent-utc", Limit: 1, LeaseDuration: 30 * time.Second, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Second)
		st2, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID: cr.Job.ID, Owner: "agent-utc", ClaimEpoch: cl2.Claims[0].ClaimEpoch,
			Invocation: sampleInvocationInput(), BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Second)
		if _, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: cr.Job.ID, AttemptID: st2.Attempt.ID, Owner: "agent-utc", ClaimEpoch: cl2.Claims[0].ClaimEpoch,
			Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"utc-ok"}`),
		}); err != nil {
			t.Fatal(err)
		}

		finalJob, err := store.GetIssueAIJob(ctx, cr.Job.ID)
		if err != nil {
			t.Fatal(err)
		}
		assertUTC(t, "finalJob.ContextCutoffAt", finalJob.ContextCutoffAt)
		assertUTC(t, "finalJob.EligibleAt", finalJob.EligibleAt)
		assertUTC(t, "finalJob.CreatedAt", finalJob.CreatedAt)
		assertUTCPtr(t, "finalJob.StartedAt", finalJob.StartedAt)
		assertUTCPtr(t, "finalJob.FinishedAt", finalJob.FinishedAt)
		assertUTC(t, "finalJob.UpdatedAt", finalJob.UpdatedAt)

		snap, found, err := store.GetIssueAIContextSnapshot(ctx, cr.Job.ID)
		if err != nil || !found {
			t.Fatalf("GetIssueAIContextSnapshot: found=%v err=%v", found, err)
		}
		assertUTC(t, "snapshot.CreatedAt", snap.CreatedAt)

		atts, err := store.ListIssueAIAttempts(ctx, cr.Job.ID)
		if err != nil || len(atts) != 2 {
			t.Fatalf("ListIssueAIAttempts: len=%d err=%v", len(atts), err)
		}
		for i, a := range atts {
			assertUTC(t, fmt.Sprintf("attempt[%d].StartedAt", i), a.StartedAt)
			assertUTCPtr(t, fmt.Sprintf("attempt[%d].FinishedAt", i), a.FinishedAt)
			assertUTCPtr(t, fmt.Sprintf("attempt[%d].NextRetryAt", i), a.NextRetryAt)
		}

		evs, err := store.ListIssueAIAttemptEvents(ctx, st1.Attempt.ID, 0, 10)
		if err != nil || len(evs) != 2 {
			t.Fatalf("ListIssueAIAttemptEvents: len=%d err=%v", len(evs), err)
		}
		for i, e := range evs {
			assertUTC(t, fmt.Sprintf("event[%d].CreatedAt", i), e.CreatedAt)
		}

		pending, err := store.ListPendingIssueAICompletionNotices(ctx, 10)
		if err != nil || len(pending) != 1 {
			t.Fatalf("ListPendingIssueAICompletionNotices: len=%d err=%v", len(pending), err)
		}
		assertUTC(t, "pending[0].FinishedAt", *pending[0].FinishedAt)
		assertUTC(t, "pending[0].CreatedAt", pending[0].CreatedAt)

		return readBundle{
			activeJob:    activeJob,
			finalJob:     finalJob,
			snapshot:     snap,
			attempts:     atts,
			events:       evs,
			pendingList:  pending,
			renewLeaseAt: rn.LeaseUntil,
		}
	}

	sqliteStore, err := OpenStore(context.Background(), filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqliteStore.Close() })
	sqliteRes := runScenario(t, sqliteStore)

	if os.Getenv("LO_TEST_PG") != "1" {
		return
	}
	pgStore := newPostgresTestStore(t)
	pgRes := runScenario(t, pgStore)

	// Compare all read-helper timestamps & statuses for exact equality across dialects!
	if !sqliteRes.renewLeaseAt.Equal(pgRes.renewLeaseAt) {
		t.Fatalf("renewLeaseAt mismatch: sqlite=%v pg=%v", sqliteRes.renewLeaseAt, pgRes.renewLeaseAt)
	}
	if !sqliteRes.activeJob.CreatedAt.Equal(pgRes.activeJob.CreatedAt) ||
		!sqliteRes.activeJob.ContextCutoffAt.Equal(pgRes.activeJob.ContextCutoffAt) ||
		!sqliteRes.activeJob.EligibleAt.Equal(pgRes.activeJob.EligibleAt) ||
		!sqliteRes.activeJob.UpdatedAt.Equal(pgRes.activeJob.UpdatedAt) ||
		!sqliteRes.activeJob.StartedAt.Equal(*pgRes.activeJob.StartedAt) {
		t.Fatalf("activeJob timestamps mismatch:\nsqlite=%+v\npg=%+v", sqliteRes.activeJob, pgRes.activeJob)
	}
	if !sqliteRes.finalJob.FinishedAt.Equal(*pgRes.finalJob.FinishedAt) ||
		!sqliteRes.finalJob.UpdatedAt.Equal(pgRes.finalJob.UpdatedAt) ||
		sqliteRes.finalJob.Status != pgRes.finalJob.Status {
		t.Fatalf("finalJob mismatch:\nsqlite=%+v\npg=%+v", sqliteRes.finalJob, pgRes.finalJob)
	}
	if !sqliteRes.snapshot.CreatedAt.Equal(pgRes.snapshot.CreatedAt) ||
		sqliteRes.snapshot.ContextText != pgRes.snapshot.ContextText {
		t.Fatalf("snapshot mismatch:\nsqlite=%+v\npg=%+v", sqliteRes.snapshot, pgRes.snapshot)
	}
	for i := range sqliteRes.attempts {
		sa, pa := sqliteRes.attempts[i], pgRes.attempts[i]
		if !sa.StartedAt.Equal(pa.StartedAt) || !sa.FinishedAt.Equal(*pa.FinishedAt) || sa.Status != pa.Status {
			t.Fatalf("attempt[%d] mismatch: sqlite=%+v pg=%+v", i, sa, pa)
		}
		if (sa.NextRetryAt == nil) != (pa.NextRetryAt == nil) ||
			(sa.NextRetryAt != nil && !sa.NextRetryAt.Equal(*pa.NextRetryAt)) {
			t.Fatalf("attempt[%d] NextRetryAt mismatch: sqlite=%v pg=%v", i, sa.NextRetryAt, pa.NextRetryAt)
		}
	}
	for i := range sqliteRes.events {
		se, pe := sqliteRes.events[i], pgRes.events[i]
		if !se.CreatedAt.Equal(pe.CreatedAt) || se.Seq != pe.Seq || se.Kind != pe.Kind || se.Data != pe.Data {
			t.Fatalf("event[%d] mismatch: sqlite=%+v pg=%+v", i, se, pe)
		}
	}
	if !sqliteRes.pendingList[0].FinishedAt.Equal(*pgRes.pendingList[0].FinishedAt) {
		t.Fatalf("pending notice mismatch: sqlite=%+v pg=%+v", sqliteRes.pendingList[0], pgRes.pendingList[0])
	}
}
