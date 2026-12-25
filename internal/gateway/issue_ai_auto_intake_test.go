package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/alert"
	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/outbound"
)

type wakeRecorder struct {
	recordingIssueAIRuntime
	wakes atomic.Int32
}

func (r *wakeRecorder) Wake() { r.wakes.Add(1) }

func setAutomaticAI(t *testing.T, store *meta.Store, projectID int, global bool) {
	t.Helper()
	if err := store.UpsertAISettings(t.Context(), meta.AISettings{
		Enabled: global, Provider: "ollama", Model: "test", UpdatedAt: time.Now().UTC(), UpdatedBy: "admin",
	}); err != nil {
		t.Fatal(err)
	}
	if projectID != 0 {
		_, err := store.UpsertProjectAIConfig(t.Context(), meta.ProjectAIConfig{
			ProjectID: projectID, AutomaticIssueAnalysisEnabled: true, AutomaticDailyLimit: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestIssueAIAutomaticIntake(t *testing.T) {
	ctx := t.Context()
	store := testStore(t)
	p, err := store.CreateProject(ctx, "Automatic", "automatic")
	if err != nil {
		t.Fatal(err)
	}
	gw := newMetadataTestGateway(store, Config{Store: store, Tokens: store})
	defer func() { _ = gw.Shutdown() }()
	rt := &wakeRecorder{}
	if err := gw.AttachIssueAIRuntime(rt); err != nil {
		t.Fatal(err)
	}
	newIssue := func(id int64) errortrack.IssueChange {
		t.Helper()
		now := time.Now().UTC()
		fp := fmt.Sprintf("auto-%d", id)
		changes, err := store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{
			{
				ProjectID:   p.ID,
				Fingerprint: fp,
				Title:       "Error",
				Level:       "error",
				Count:       1,
				FirstSeen:   now,
				LastSeen:    now,
				AcceptedAt:  now,
				AppliedAt:   now,
				LastEventID: fp,
			},
		})
		if err != nil || len(changes) != 1 {
			t.Fatalf("changes=%+v err=%v", changes, err)
		}
		changes[0].LifecycleID = id
		return changes[0]
	}
	deliver := func(change errortrack.IssueChange, active bool, wakes int32) meta.IssueAIJob {
		t.Helper()
		if err := gw.HandleIssueChange(ctx, change); err != nil {
			t.Fatal(err)
		}
		job, ok, err := store.GetActiveIssueAIJob(ctx, p.ID, change.IssueID)
		if err != nil || ok != active || rt.wakes.Load() != wakes {
			t.Fatalf("change=%+v active=%v wakes=%d err=%v", change, ok, rt.wakes.Load(), err)
		}
		if active && (job.Trigger != meta.IssueAIJobTriggerAutomatic || job.Status != meta.IssueAIJobStatusPending ||
			job.LifecycleEventID == nil || int64(*job.LifecycleEventID) != change.LifecycleID ||
			!job.EligibleAt.Equal(job.CreatedAt.Add(10*time.Second)) || !job.ContextCutoffAt.Equal(job.EligibleAt)) {
			t.Fatalf("unexpected job: %+v", job)
		}
		return job
	}
	setAutomaticAI(t, store, 0, true)
	deliver(newIssue(1), false, 0)
	setAutomaticAI(t, store, p.ID, false)
	deliver(newIssue(2), false, 0)
	setAutomaticAI(t, store, p.ID, true)
	other := newIssue(3)
	for _, kind := range []string{"regression", "reopened"} {
		other.Kind = kind
		deliver(other, false, 0)
	}
	first := newIssue(4)
	job := deliver(first, true, 1)
	if again := deliver(first, true, 1); again.ID != job.ID {
		t.Fatalf("duplicate created job %d", again.ID)
	}
	if _, err := store.CancelIssueAIJob(ctx, p.ID, job.ID, "test"); err != nil {
		t.Fatal(err)
	}
	deliver(first, false, 1)
	deliver(newIssue(5), true, 2)
	deliver(newIssue(6), false, 2)
}

type transientAutomaticStore struct {
	*meta.Store
	calls        atomic.Int32
	missingAlert atomic.Bool
}

func (s *transientAutomaticStore) CreateAutomaticIssueAIJob(
	ctx context.Context,
	in meta.CreateAutomaticIssueAIJobInput,
) (meta.CreateIssueAIJobResult, error) {
	if s.calls.Add(1) <= 4 {
		rows, err := s.ListNotificationOutbox(
			ctx,
			meta.NotificationOutboxListOptions{ProjectID: in.ProjectID, Limit: 10},
		)
		if err != nil || len(rows) != 1 {
			s.missingAlert.Store(true)
		}
		return meta.CreateIssueAIJobResult{}, meta.ErrIssueAIRetryableDeadlock
	}
	return s.Store.CreateAutomaticIssueAIJob(ctx, in)
}

func TestIssueAIAutomaticLifecycleRedelivery(t *testing.T) {
	ctx := t.Context()
	store := testStore(t)
	p, err := store.CreateProject(ctx, "Redelivery", "redelivery")
	if err != nil {
		t.Fatal(err)
	}
	setAutomaticAI(t, store, p.ID, true)
	hook := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
	)
	defer hook.Close()
	alerts := alert.NewService(
		alert.Config{Store: store, OutboundPolicy: outbound.Policy{AllowPrivate: true}, GroupWait: time.Hour},
	)
	defer alerts.Close()
	channel, err := alerts.CreateChannel(
		ctx,
		p.Slug,
		alert.ChannelInput{Type: "webhook", Name: "hook", Config: map[string]any{"url": hook.URL}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alerts.PutProjectAlertConfig(
		ctx,
		p.ID,
		alert.ProjectAlertConfigInput{NewIssue: true, ChannelIDs: []int{channel.ID}},
	); err != nil {
		t.Fatal(err)
	}
	jobs := &transientAutomaticStore{Store: store}
	gw := newTestGateway(Config{Store: store, Alerts: alerts, IssueAIAutoJobs: jobs})
	defer func() { _ = gw.Shutdown() }()
	rt := &wakeRecorder{}
	if err := gw.AttachIssueAIRuntime(rt); err != nil {
		t.Fatal(err)
	}
	// A missing alert target must stop dispatch before the AI store is called.
	if err := gw.HandleIssueChange(
		ctx,
		errortrack.IssueChange{Kind: "new_issue", ProjectID: p.ID + 100, IssueID: 1, LifecycleID: 1},
	); err == nil ||
		jobs.calls.Load() != 0 {
		t.Fatalf("alert failure: err=%v calls=%d", err, jobs.calls.Load())
	}
	type delivery struct {
		change   errortrack.IssueChange
		attempts int32
		err      error
	}
	delivered := make(chan delivery, 2)
	writer := &blockedErrorWriter{release: make(chan struct{})}
	close(writer.release)
	inbox, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{
		Workers: 1, PollInterval: 5 * time.Millisecond, RetryInitial: 10 * time.Millisecond,
		OnChange: func(ctx context.Context, change errortrack.IssueChange) error {
			err := gw.HandleIssueChange(ctx, change)
			select {
			case delivered <- delivery{change, jobs.calls.Load(), err}:
			case <-ctx.Done():
			}
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inbox.Close(context.Background()) }()
	event := errortrack.Event{
		EventID:   "auto-redelivery",
		Timestamp: time.Now().UTC(),
		Platform:  "go",
		Level:     "error",
		Exception: errortrack.Exception{Type: "Error", Value: "boom"},
	}
	raw, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	if err := inbox.Accept(
		ctx,
		errortrack.Project{ID: p.ID, Slug: p.Slug},
		[]errortrack.AcceptedEvent{{Raw: raw, Event: event}},
	); err != nil {
		t.Fatal(err)
	}
	next := func() delivery {
		t.Helper()
		select {
		case d := <-delivered:
			return d
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for lifecycle dispatch")
			return delivery{}
		}
	}
	first, second := next(), next()
	if first.change.Kind != "new_issue" || first.change.LifecycleID <= 0 || first.attempts != 4 ||
		!errors.Is(first.err, meta.ErrIssueAIRetryableDeadlock) || jobs.missingAlert.Load() {
		t.Fatalf("first=%+v missing alert=%v", first, jobs.missingAlert.Load())
	}
	if second.change.LifecycleID != first.change.LifecycleID || second.err != nil || second.attempts != 5 {
		t.Fatalf("unexpected redelivery: %+v", second)
	}
	rows, err := store.ListNotificationOutbox(ctx, meta.NotificationOutboxListOptions{ProjectID: p.ID, Limit: 10})
	if err != nil || len(rows) != 1 || rows[0].ChannelID != channel.ID {
		t.Fatalf("outbox=%+v err=%v", rows, err)
	}
	job, ok, err := store.GetActiveIssueAIJob(ctx, p.ID, first.change.IssueID)
	if err != nil || !ok || job.Trigger != meta.IssueAIJobTriggerAutomatic || job.LifecycleEventID == nil ||
		int64(*job.LifecycleEventID) != first.change.LifecycleID ||
		rt.wakes.Load() != 1 {
		t.Fatalf("job=%+v wakes=%d err=%v", job, rt.wakes.Load(), err)
	}
}
