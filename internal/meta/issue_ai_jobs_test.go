package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/db/ent/issue"
)

type testAtomicClock struct {
	mu  sync.RWMutex
	now time.Time
}

func newTestAtomicClock(start time.Time) *testAtomicClock {
	return &testAtomicClock{now: start.UTC().Truncate(time.Millisecond)}
}

func (c *testAtomicClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

func (c *testAtomicClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

func (c *testAtomicClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t.UTC().Truncate(time.Millisecond)
}

type capturedLogRecord struct {
	Level slog.Level
	Msg   string
	Attrs map[string]any
}

type capturingLogHandler struct {
	mu      sync.Mutex
	records []capturedLogRecord
}

func (h *capturingLogHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *capturingLogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedLogRecord{
		Level: r.Level,
		Msg:   r.Message,
		Attrs: attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *capturingLogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *capturingLogHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *capturingLogHandler) snapshot() []capturedLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]capturedLogRecord, len(h.records))
	copy(out, h.records)
	return out
}

func (h *capturingLogHandler) reset() {
	h.mu.Lock()
	h.records = nil
	h.mu.Unlock()
}

func enableGlobalAIForTest(t *testing.T, store *Store, retryCount, budgetBytes int) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if err := store.UpsertAISettings(ctx, AISettings{
		Enabled:   true,
		Provider:  "deepseek",
		Model:     "deepseek-reasoner",
		UpdatedAt: now,
		UpdatedBy: "admin",
	}); err != nil {
		t.Fatalf("UpsertAISettings: %v", err)
	}
	if _, err := store.db.ExecContext(
		ctx,
		bind(
			store.dialect,
			`UPDATE ai_settings SET issue_analysis_retry_count = ?, issue_analysis_context_budget_bytes = ? WHERE id = 1`,
		),
		retryCount,
		budgetBytes,
	); err != nil {
		t.Fatalf("update ai_settings issue analysis fields: %v", err)
	}
}

func configureProjectAIForTest(
	t *testing.T,
	store *Store,
	projectID int,
	autoEnabled bool,
	dailyLimit int64,
	notifyOnAuto bool,
) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if _, err := store.db.ExecContext(
		ctx,
		bind(store.dialect, `INSERT INTO project_ai_configs(
			project_id, automatic_issue_analysis_enabled, automatic_daily_limit,
			notify_on_automatic_analysis, updated_at, updated_by
		) VALUES (?, ?, ?, ?, ?, 'admin')
		ON CONFLICT(project_id) DO UPDATE SET
			automatic_issue_analysis_enabled = excluded.automatic_issue_analysis_enabled,
			automatic_daily_limit = excluded.automatic_daily_limit,
			notify_on_automatic_analysis = excluded.notify_on_automatic_analysis,
			updated_at = excluded.updated_at`),
		projectID,
		autoEnabled,
		dailyLimit,
		notifyOnAuto,
		now,
	); err != nil {
		t.Fatalf("configure project_ai_configs: %v", err)
	}
}

func sampleInvocationInput() IssueAIAttemptInvocationInput {
	return IssueAIAttemptInvocationInput{
		SystemPrompt:          "Analyze the issue strictly as JSON.",
		Messages:              json.RawMessage(`[{"role":"user","content":"telemetry"}]`),
		ModelParams:           json.RawMessage(`{"temperature":0.1}`),
		Provider:              "deepseek",
		Model:                 "deepseek-reasoner",
		ThinkingConfig:        json.RawMessage(`{"type":"enabled","reasoning_effort":"high"}`),
		BaseURL:               "https://api.deepseek.com",
		Protocol:              "openai_compatible",
		ConnectTimeoutSeconds: 3,
		TotalTimeoutSeconds:   300,
		MaxResponseBytes:      8 << 20,
	}
}

func sampleSnapshotInput() IssueAIContextSnapshotInput {
	return IssueAIContextSnapshotInput{
		ContextText:      `{"issue":"TypeError: cannot read property"}`,
		Digest:           "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		OmissionManifest: json.RawMessage(`{"occurrences":{"candidate":5,"included":3,"omitted":2}}`),
		ContextBytes:     41,
	}
}

func sampleSnapshotInputPtr() *IssueAIContextSnapshotInput {
	s := sampleSnapshotInput()
	return &s
}

func TestIssueAIJobConcurrentCreateCoalescesToSingleActive(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 2, 32768)
		proj, err := store.CreateProject(ctx, "ConcurrentCreate", "conc-create")
		if err != nil {
			t.Fatal(err)
		}
		configureProjectAIForTest(t, store, proj.ID, true, 20, false)
		issueID := seedIssueForAITest(t, store, proj.ID, "conc-fp", issue.StatusOpen, clock.Now())

		// 1. Concurrent manual creates with distinct keys -> exactly 1 active job.
		const workers = 8
		start := make(chan struct{})
		results := make(chan CreateIssueAIJobResult, workers)
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				res, callErr := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
					ProjectID:      proj.ID,
					IssueID:        issueID,
					Actor:          fmt.Sprintf("user-%d", idx),
					IdempotencyKey: fmt.Sprintf("key-%d", idx),
				})
				if callErr != nil {
					errs <- callErr
					return
				}
				results <- res
			}(i)
		}
		close(start)
		wg.Wait()
		close(results)
		close(errs)

		for callErr := range errs {
			t.Fatalf("concurrent CreateManualIssueAIJob error: %v", callErr)
		}
		createdCount := 0
		coalescedCount := 0
		var jobID int
		for res := range results {
			if jobID == 0 {
				jobID = res.Job.ID
			} else if res.Job.ID != jobID {
				t.Fatalf("concurrent creates yielded different job IDs: %d vs %d", jobID, res.Job.ID)
			}
			if res.Job.MaxAttempts != 3 || res.Job.ContextBudgetBytes != 32768 {
				t.Fatalf("unexpected settings snapshot: max_attempts=%d budget=%d",
					res.Job.MaxAttempts, res.Job.ContextBudgetBytes)
			}
			switch res.Outcome {
			case IssueAICreateOutcomeCreated:
				createdCount++
				if res.Coalesced {
					t.Fatal("created outcome unexpectedly marked coalesced=true")
				}
			case IssueAICreateOutcomeCoalesced:
				coalescedCount++
				if !res.Coalesced {
					t.Fatal("coalesced outcome unexpectedly marked coalesced=false")
				}
			default:
				t.Fatalf("unexpected outcome: %s", res.Outcome)
			}
		}
		if createdCount != 1 || coalescedCount != workers-1 {
			t.Fatalf("created=%d coalesced=%d, want 1 and %d", createdCount, coalescedCount, workers-1)
		}
		if got := countTableRows(t, store, `SELECT COUNT(*) FROM issue_ai_jobs WHERE issue_id = ?`, issueID); got != 1 {
			t.Fatalf("total jobs for issue=%d, want 1", got)
		}

		// 2. Manual request coalesced into an automatic job keeps trigger = automatic.
		issue2ID := seedIssueForAITest(t, store, proj.ID, "auto-coalesce-fp", issue.StatusOpen, clock.Now())
		autoRes, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID:        proj.ID,
			IssueID:          issue2ID,
			LifecycleEventID: 5001,
		})
		if err != nil || autoRes.Outcome != IssueAICreateOutcomeCreated {
			t.Fatalf("create automatic job: res=%+v err=%v", autoRes, err)
		}
		manualRes, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID:      proj.ID,
			IssueID:        issue2ID,
			Actor:          "alice",
			IdempotencyKey: "manual-into-auto",
		})
		if err != nil {
			t.Fatalf("manual coalesce into automatic: %v", err)
		}
		if manualRes.Outcome != IssueAICreateOutcomeCoalesced || !manualRes.Coalesced ||
			manualRes.Job.ID != autoRes.Job.ID || manualRes.Job.Trigger != IssueAIJobTriggerAutomatic {
			t.Fatalf("manual coalesce into auto = %+v, want coalesced into automatic job %d",
				manualRes, autoRes.Job.ID)
		}
	})
}

func TestIssueAIJobManualIdempotencyKeys(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		projA, err := store.CreateProject(ctx, "IdemA", "idem-a")
		if err != nil {
			t.Fatal(err)
		}
		projB, err := store.CreateProject(ctx, "IdemB", "idem-b")
		if err != nil {
			t.Fatal(err)
		}
		issue1 := seedIssueForAITest(t, store, projA.ID, "idem-1", issue.StatusOpen, clock.Now())
		issue2 := seedIssueForAITest(t, store, projA.ID, "idem-2", issue.StatusOpen, clock.Now())
		issueB := seedIssueForAITest(t, store, projB.ID, "idem-b", issue.StatusOpen, clock.Now())

		// First key creates job (coalesced=false).
		r1, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: projA.ID, IssueID: issue1, Actor: "alice", IdempotencyKey: "k-1",
		})
		if err != nil || r1.Outcome != IssueAICreateOutcomeCreated || r1.Coalesced {
			t.Fatalf("first create: res=%+v err=%v", r1, err)
		}

		// Same key for same issue returns idempotent replay with stored coalesced=false.
		r1Replay, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: projA.ID, IssueID: issue1, Actor: "alice", IdempotencyKey: "k-1",
		})
		if err != nil || r1Replay.Outcome != IssueAICreateOutcomeIdempotentReplay ||
			r1Replay.Coalesced || r1Replay.Job.ID != r1.Job.ID {
			t.Fatalf("replay of creator key: res=%+v err=%v", r1Replay, err)
		}

		// Different key for same issue coalesces (coalesced=true).
		r2, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: projA.ID, IssueID: issue1, Actor: "alice", IdempotencyKey: "k-2",
		})
		if err != nil || r2.Outcome != IssueAICreateOutcomeCoalesced || !r2.Coalesced || r2.Job.ID != r1.Job.ID {
			t.Fatalf("second key coalesce: res=%+v err=%v", r2, err)
		}

		// Replay of coalesced key preserves stored coalesced=true.
		r2Replay, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: projA.ID, IssueID: issue1, Actor: "alice", IdempotencyKey: "k-2",
		})
		if err != nil || r2Replay.Outcome != IssueAICreateOutcomeIdempotentReplay ||
			!r2Replay.Coalesced || r2Replay.Job.ID != r1.Job.ID {
			t.Fatalf("replay of coalesced key: res=%+v err=%v", r2Replay, err)
		}

		// Reusing k-1 for ANOTHER issue returns ErrIssueAIIdempotencyKeyConflict (409).
		if _, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: projA.ID, IssueID: issue2, Actor: "alice", IdempotencyKey: "k-1",
		}); !errors.Is(err, ErrIssueAIIdempotencyKeyConflict) {
			t.Fatalf("cross-issue reuse err=%v, want ErrIssueAIIdempotencyKeyConflict", err)
		}

		// Same key for a DIFFERENT actor or DIFFERENT project succeeds independently.
		rBob, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: projA.ID, IssueID: issue2, Actor: "bob", IdempotencyKey: "k-1",
		})
		if err != nil || rBob.Outcome != IssueAICreateOutcomeCreated {
			t.Fatalf("same key different actor: res=%+v err=%v", rBob, err)
		}
		rProjB, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: projB.ID, IssueID: issueB, Actor: "alice", IdempotencyKey: "k-1",
		})
		if err != nil || rProjB.Outcome != IssueAICreateOutcomeCreated {
			t.Fatalf("same key different project: res=%+v err=%v", rProjB, err)
		}

		// Missing project or cross-project issue returns IsNotFound.
		if _, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: 999999, IssueID: issue1, Actor: "alice", IdempotencyKey: "k-missing-proj",
		}); !IsNotFound(err) {
			t.Fatalf("missing project err=%v, want IsNotFound", err)
		}
		if _, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: projA.ID, IssueID: issueB, Actor: "alice", IdempotencyKey: "k-wrong-proj",
		}); !IsNotFound(err) {
			t.Fatalf("cross-project issue err=%v, want IsNotFound", err)
		}
	})
}

func TestIssueAIJobAutomaticDedupeAndPolicyRefusals(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		proj, err := store.CreateProject(ctx, "AutoPolicy", "auto-policy")
		if err != nil {
			t.Fatal(err)
		}
		issueID := seedIssueForAITest(t, store, proj.ID, "auto-fp", issue.StatusOpen, clock.Now())

		// Global AI missing/off -> Disabled (not an error).
		res, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: issueID, LifecycleEventID: 101,
		})
		if err != nil || res.Outcome != IssueAICreateOutcomeDisabled {
			t.Fatalf("global disabled: res=%+v err=%v", res, err)
		}

		// Global AI on, no project_ai_configs row -> ProjectDisabled (plan default is OFF).
		enableGlobalAIForTest(t, store, 0, 16384)
		res, err = store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: issueID, LifecycleEventID: 101,
		})
		if err != nil || res.Outcome != IssueAICreateOutcomeProjectDisabled {
			t.Fatalf("missing project config: res=%+v err=%v", res, err)
		}

		// Explicit project_ai_configs row with automatic_issue_analysis_enabled=false -> ProjectDisabled.
		configureProjectAIForTest(t, store, proj.ID, false, 20, false)
		res, err = store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: issueID, LifecycleEventID: 101,
		})
		if err != nil || res.Outcome != IssueAICreateOutcomeProjectDisabled {
			t.Fatalf("disabled project config: res=%+v err=%v", res, err)
		}

		// Enable project config -> creates job (retry_count=0 => max_attempts=1).
		configureProjectAIForTest(t, store, proj.ID, true, 20, false)
		created, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: issueID, LifecycleEventID: 101,
		})
		if err != nil || created.Outcome != IssueAICreateOutcomeCreated || created.Job.MaxAttempts != 1 {
			t.Fatalf("create automatic: res=%+v err=%v", created, err)
		}

		// Redelivery while active -> DuplicateLifecycleEvent.
		dupActive, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: issueID, LifecycleEventID: 101,
		})
		if err != nil || dupActive.Outcome != IssueAICreateOutcomeDuplicateLifecycleEvent ||
			dupActive.Job.ID != created.Job.ID {
			t.Fatalf("redeliver active lifecycle event: res=%+v err=%v", dupActive, err)
		}

		// Cancel job so it reaches terminal state, then redeliver the SAME lifecycle_event_id.
		if _, err := store.CancelIssueAIJob(
			ctx,
			proj.ID,
			created.Job.ID,
			IssueAITerminalReasonUserCancelled,
		); err != nil {
			t.Fatalf("cancel job: %v", err)
		}
		dupTerminal, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: issueID, LifecycleEventID: 101,
		})
		if err != nil || dupTerminal.Outcome != IssueAICreateOutcomeDuplicateLifecycleEvent ||
			dupTerminal.Job.ID != created.Job.ID || dupTerminal.Job.Status != IssueAIJobStatusCancelled {
			t.Fatalf("redeliver after terminal: res=%+v err=%v", dupTerminal, err)
		}
		if got := countTableRows(t, store, `SELECT COUNT(*) FROM issue_ai_jobs WHERE issue_id = ?`, issueID); got != 1 {
			t.Fatalf("jobs created=%d, want 1", got)
		}
	})
}

func TestIssueAIJobConcurrentDailyLimit(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "DailyLimit", "daily-limit")
		if err != nil {
			t.Fatal(err)
		}
		const limit = 2
		configureProjectAIForTest(t, store, proj.ID, true, limit, false)

		const workers = 8
		issueIDs := make([]int, workers)
		for i := range workers {
			issueIDs[i] = seedIssueForAITest(
				t,
				store,
				proj.ID,
				fmt.Sprintf("dl-fp-%d", i),
				issue.StatusOpen,
				clock.Now(),
			)
		}

		start := make(chan struct{})
		results := make(chan CreateIssueAIJobResult, workers)
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				res, callErr := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
					ProjectID:        proj.ID,
					IssueID:          issueIDs[idx],
					LifecycleEventID: 2000 + idx,
				})
				if callErr != nil {
					errs <- callErr
					return
				}
				results <- res
			}(i)
		}
		close(start)
		wg.Wait()
		close(results)
		close(errs)

		for callErr := range errs {
			t.Fatalf("concurrent daily limit create error: %v", callErr)
		}
		created, limited := 0, 0
		for res := range results {
			switch res.Outcome {
			case IssueAICreateOutcomeCreated:
				created++
			case IssueAICreateOutcomeDailyLimitReached:
				limited++
			default:
				t.Fatalf("unexpected outcome: %s", res.Outcome)
			}
		}
		if created != limit || limited != workers-limit {
			t.Fatalf("created=%d limited=%d, want %d and %d", created, limited, limit, workers-limit)
		}

		// Manual jobs are NOT blocked by automatic_daily_limit.
		manualRes, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: issueIDs[workers-1], Actor: "alice", IdempotencyKey: "manual-ok",
		})
		if err != nil ||
			(manualRes.Outcome != IssueAICreateOutcomeCreated && manualRes.Outcome != IssueAICreateOutcomeCoalesced) {
			t.Fatalf("manual create under auto limit: res=%+v err=%v", manualRes, err)
		}

		// Advance DB clock by 24h: sliding window expires, automatic creation succeeds again.
		clock.Advance(IssueAIDailyLimitWindow)
		issueFresh := seedIssueForAITest(t, store, proj.ID, "dl-after-24h", issue.StatusOpen, clock.Now())
		afterRes, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: issueFresh, LifecycleEventID: 9999,
		})
		if err != nil || afterRes.Outcome != IssueAICreateOutcomeCreated {
			t.Fatalf("automatic create after 24h window: res=%+v err=%v", afterRes, err)
		}
	})
}

func TestIssueAIJobClaimOrderBackoffAndPerAgentCap(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 2, 24576)
		proj, err := store.CreateProject(ctx, "ClaimOrder", "claim-order")
		if err != nil {
			t.Fatal(err)
		}

		// Create 4 jobs: job1 at T0, job2 at T0+1s, job3 at T0+2s, job4 at T0+2s.
		var jobIDs []int
		for i, offset := range []time.Duration{0, time.Second, 2 * time.Second, 2 * time.Second} {
			clock.Set(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC).Add(offset))
			iss := seedIssueForAITest(t, store, proj.ID, fmt.Sprintf("ord-%d", i), issue.StatusOpen, clock.Now())
			res, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: fmt.Sprintf("ord-k-%d", i),
			})
			if err != nil || res.Outcome != IssueAICreateOutcomeCreated {
				t.Fatalf("create job %d: res=%+v err=%v", i, res, err)
			}
			jobIDs = append(jobIDs, res.Job.ID)
		}

		// Claim job1, start attempt, fail retryably with 10m backoff so job1 has future eligible_at.
		c1, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-1",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      2,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second, SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(c1.Claims) != 1 || c1.Claims[0].Job.ID != jobIDs[0] {
			t.Fatalf("first claim = %+v err=%v, want job %d", c1, err, jobIDs[0])
		}
		st1, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 c1.Claims[0].Job.ID,
			Owner:                 "agent-1",
			ClaimEpoch:            c1.Claims[0].ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		if err != nil || st1.Outcome != IssueAIStartAttemptStarted {
			t.Fatalf("start attempt 1: %+v err=%v", st1, err)
		}
		comp1, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID:          c1.Claims[0].Job.ID,
			AttemptID:      st1.Attempt.ID,
			Owner:          "agent-1",
			ClaimEpoch:     c1.Claims[0].ClaimEpoch,
			Kind:           IssueAICompleteRetryableFailure,
			ErrorClass:     "timeout",
			RetryDelay:     10 * time.Minute,
			TerminalReason: "timeout",
		})
		if err != nil || comp1.Outcome != IssueAICompleteOutcomeSettled || !comp1.Requeued {
			t.Fatalf("retryable fail job1: %+v err=%v", comp1, err)
		}

		// Future retry (job1) must NOT block ready jobs (job2, job3, job4),
		// and MaxInFlightPerOwner=2 must cap agent-1 to 2 jobs even when Limit=5.
		c2, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-1",
			Limit:                    5,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      2,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second, SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(c2.Claims) != 2 {
			t.Fatalf("second claim = %+v err=%v, want 2 jobs", c2, err)
		}
		if c2.Claims[0].Job.ID != jobIDs[1] || c2.Claims[1].Job.ID != jobIDs[2] {
			t.Fatalf("claim order = [%d, %d], want [%d, %d]",
				c2.Claims[0].Job.ID, c2.Claims[1].Job.ID, jobIDs[1], jobIDs[2])
		}

		// agent-1 is now at cap (2/2) -> claims 0 more.
		cCap, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-1",
			Limit:                    5,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      2,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second, SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(cCap.Claims) != 0 {
			t.Fatalf("at-cap claim = %+v err=%v, want 0", cCap, err)
		}

		// agent-2 can still claim job4.
		c3, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-2",
			Limit:                    5,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      IssueAISQLiteMaxPerAgentConcurrency,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second, SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(c3.Claims) != 1 || c3.Claims[0].Job.ID != jobIDs[3] {
			t.Fatalf("agent-2 claim = %+v err=%v, want job %d", c3, err, jobIDs[3])
		}

		// Advance DB clock 10 minutes -> job1 is now due and claimable by agent-2.
		clock.Advance(10 * time.Minute)
		// Renew agent-1 and agent-2 jobs before advancing? They expired after 10m; claim will settle them!
		// Instead test global AI switch off claims nothing.
		if _, err := store.DisableGlobalAIAndCancelIssueAIJobs(
			ctx,
			"admin",
			IssueAITerminalReasonAIDisabled,
		); err != nil {
			t.Fatalf("disable global AI: %v", err)
		}
		cOff, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-2",
			Limit:                    5,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second, SweepLimit: DefaultIssueAISweepBatchSize,
		})
		if err != nil || !cOff.AIDisabled || len(cOff.Claims) != 0 {
			t.Fatalf("claim when disabled = %+v err=%v, want AIDisabled=true, 0 claims", cOff, err)
		}
	})
}

func TestIssueAIJobDatabaseClockOffsetNoEarlyTakeover(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		// Set DB clock far in the past (2020) relative to host wall clock so any
		// accidental host time.Now() comparison would immediately expire the lease.
		clock := newTestAtomicClock(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "ClockOffset", "clock-offset")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "clock-fp", issue.StatusOpen, clock.Now())
		created, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "clk-1",
		})
		if err != nil || created.Outcome != IssueAICreateOutcomeCreated {
			t.Fatalf("create: %+v err=%v", created, err)
		}

		claimed, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-a",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(claimed.Claims) != 1 {
			t.Fatalf("claim: %+v err=%v", claimed, err)
		}
		st, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 created.Job.ID,
			Owner:                 "agent-a",
			ClaimEpoch:            claimed.Claims[0].ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		if err != nil || st.Outcome != IssueAIStartAttemptStarted {
			t.Fatalf("start attempt: %+v err=%v", st, err)
		}

		// At T0 + 29.9s (100ms before lease expiry on DB clock): NO takeover!
		clock.Advance(29*time.Second + 900*time.Millisecond)
		earlyClaim, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-b",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(earlyClaim.Claims) != 0 || earlyClaim.Swept.LeaseLostRequeued != 0 {
			t.Fatalf("early takeover before DB clock expiry: %+v err=%v", earlyClaim, err)
		}

		// At T0 + 30s: lease expired on DB clock -> claim settles it to pending
		// with 5s backoff and MUST NOT immediately claim it in the same call!
		clock.Advance(100 * time.Millisecond)
		expiredClaim, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-b",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(expiredClaim.Claims) != 0 || expiredClaim.Swept.LeaseLostRequeued != 1 {
			t.Fatalf("expiry claim should settle to backoff without immediate claim: %+v err=%v", expiredClaim, err)
		}

		// Advance 5s backoff -> now agent-b claims it at epoch 2.
		clock.Advance(5 * time.Second)
		takeover, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-b",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(takeover.Claims) != 1 || takeover.Claims[0].ClaimEpoch != 2 {
			t.Fatalf("takeover after backoff: %+v err=%v", takeover, err)
		}
	})
}

func TestIssueAIJobStartAttemptIdempotentSnapshotAndBudget(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		// retry_count = 0 -> max_attempts = 1.
		enableGlobalAIForTest(t, store, 0, 24576)
		proj, err := store.CreateProject(ctx, "StartAtt", "start-att")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "start-fp", issue.StatusOpen, clock.Now())
		created, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "sa-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		claim, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-1",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(claim.Claims) != 1 || claim.Claims[0].Job.ID != created.Job.ID {
			t.Fatalf("claim: %+v err=%v", claim, err)
		}
		c := claim.Claims[0]

		// Save snapshot via SaveIssueAIContextSnapshot (B6 path), then replay it -> reused unchanged.
		snapIn := sampleSnapshotInput()
		snapRes1, err := store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
			JobID: c.Job.ID, Owner: "agent-1", ClaimEpoch: c.ClaimEpoch, Snapshot: snapIn,
		})
		if err != nil || snapRes1.Outcome != IssueAIFenceOutcomeOK || !snapRes1.Created {
			t.Fatalf("first save snapshot: %+v err=%v", snapRes1, err)
		}
		snapIn2 := sampleSnapshotInput()
		snapIn2.ContextText = `{"issue":"mutated"}`
		snapRes2, err := store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
			JobID: c.Job.ID, Owner: "agent-1", ClaimEpoch: c.ClaimEpoch, Snapshot: snapIn2,
		})
		if err != nil || snapRes2.Outcome != IssueAIFenceOutcomeOK || snapRes2.Created ||
			snapRes2.Snapshot.ContextText != snapIn.ContextText {
			t.Fatalf("second save snapshot should reuse original unchanged: %+v err=%v", snapRes2, err)
		}

		// Start attempt (attempts_used becomes 1 == max_attempts).
		st1, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 c.Job.ID,
			Owner:                 "agent-1",
			ClaimEpoch:            c.ClaimEpoch,
			Snapshot:              nil,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if err != nil || st1.Outcome != IssueAIStartAttemptStarted || st1.Job.AttemptsUsed != 1 ||
			st1.Attempt.Seq != 1 || st1.Snapshot == nil || st1.Snapshot.ContextText != snapIn.ContextText {
			t.Fatalf("first start attempt: %+v err=%v", st1, err)
		}

		// Replay StartIssueAIAttempt in the SAME epoch even though attempts_used == max_attempts:
		// must return the exact same attempt unchanged without consuming more budget!
		otherInv := sampleInvocationInput()
		otherInv.Model = "different-model"
		stReplay, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 c.Job.ID,
			Owner:                 "agent-1",
			ClaimEpoch:            c.ClaimEpoch,
			Invocation:            otherInv,
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		if err != nil || stReplay.Outcome != IssueAIStartAttemptReplayed ||
			stReplay.Attempt.ID != st1.Attempt.ID || stReplay.Attempt.Model != "deepseek-reasoner" ||
			stReplay.Job.AttemptsUsed != 1 {
			t.Fatalf("replay start attempt: %+v err=%v", stReplay, err)
		}

		// Budget exhaustion check on a running job whose attempts_used already equals max_attempts
		// in a NEW epoch (simulate by directly advancing a running job with attempts_used == max_attempts).
		iss2 := seedIssueForAITest(t, store, proj.ID, "budget-fp", issue.StatusOpen, clock.Now())
		created2, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss2, Actor: "alice", IdempotencyKey: "sa-budget",
		})
		if err != nil {
			t.Fatal(err)
		}
		claim2, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-1",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(claim2.Claims) != 1 {
			t.Fatalf("claim2: %+v err=%v", claim2, err)
		}
		if _, err := store.db.ExecContext(
			ctx,
			bind(store.dialect, `UPDATE issue_ai_jobs SET attempts_used = max_attempts WHERE id = ?`),
			created2.Job.ID,
		); err != nil {
			t.Fatal(err)
		}
		exhausted, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 created2.Job.ID,
			Owner:                 "agent-1",
			ClaimEpoch:            claim2.Claims[0].ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		if err != nil || exhausted.Outcome != IssueAIStartAttemptBudgetExhausted ||
			exhausted.Job.Status != IssueAIJobStatusFailed || exhausted.Job.TerminalReason == nil {
			t.Fatalf("budget exhausted start: %+v err=%v", exhausted, err)
		}
	})
}

func TestIssueAIJobRenewLeaseAndFencing(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "Renew", "renew")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "renew-fp", issue.StatusOpen, clock.Now())
		created, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "rn-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		claim, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-1",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		c := claim.Claims[0]

		clock.Advance(10 * time.Second)
		renewed, err := store.RenewIssueAIJobLease(ctx, RenewIssueAIJobLeaseInput{
			JobID: c.Job.ID, Owner: "agent-1", ClaimEpoch: c.ClaimEpoch, LeaseDuration: 45 * time.Second,
		})
		if err != nil || renewed.Outcome != IssueAIRenewOutcomeRenewed ||
			renewed.LeaseDuration != 45*time.Second || renewed.Remaining != 45*time.Second {
			t.Fatalf("renew = %+v err=%v", renewed, err)
		}

		// Wrong owner -> StaleEpoch.
		staleOwner, err := store.RenewIssueAIJobLease(ctx, RenewIssueAIJobLeaseInput{
			JobID: c.Job.ID, Owner: "agent-2", ClaimEpoch: c.ClaimEpoch, LeaseDuration: 30 * time.Second,
		})
		if err != nil || staleOwner.Outcome != IssueAIRenewOutcomeStaleEpoch {
			t.Fatalf("wrong owner renew = %+v err=%v", staleOwner, err)
		}

		// Cancel job -> renew returns Cancelled.
		if _, err := store.CancelIssueAIJob(
			ctx,
			proj.ID,
			created.Job.ID,
			IssueAITerminalReasonUserCancelled,
		); err != nil {
			t.Fatal(err)
		}
		cancelledRenew, err := store.RenewIssueAIJobLease(ctx, RenewIssueAIJobLeaseInput{
			JobID: c.Job.ID, Owner: "agent-1", ClaimEpoch: c.ClaimEpoch, LeaseDuration: 30 * time.Second,
		})
		if err != nil || cancelledRenew.Outcome != IssueAIRenewOutcomeCancelled {
			t.Fatalf("cancelled renew = %+v err=%v", cancelledRenew, err)
		}
	})
}

func TestIssueAIJobCompleteAttemptSemantics(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576) // max_attempts = 2
		proj, err := store.CreateProject(ctx, "Complete", "complete")
		if err != nil {
			t.Fatal(err)
		}
		configureProjectAIForTest(t, store, proj.ID, true, 20, true) // notify_on_automatic_analysis = true
		iss := seedIssueForAITest(t, store, proj.ID, "comp-fp", issue.StatusOpen, clock.Now())

		// 1. Automatic job with manual coalesce keeps trigger=automatic and sets completion_notice_state='pending'.
		autoJob, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, LifecycleEventID: 3001,
		})
		if err != nil || autoJob.Outcome != IssueAICreateOutcomeCreated {
			t.Fatalf("create auto job: %+v err=%v", autoJob, err)
		}
		if _, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "coal-auto",
		}); err != nil {
			t.Fatal(err)
		}

		clock.Advance(IssueAIAutomaticSettlingDelay)
		claim1, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-1",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(claim1.Claims) != 1 {
			t.Fatalf("claim1: %+v err=%v", claim1, err)
		}
		st1, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 autoJob.Job.ID,
			Owner:                 "agent-1",
			ClaimEpoch:            claim1.Claims[0].ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		if err != nil {
			t.Fatal(err)
		}

		// Complete with success: raw_usage verbatim, 0 input_tokens vs nil output_tokens.
		http200 := 200
		rawUsage := `{"z_key":  42, "a_key": 0}`
		var zeroTok int64
		respContent := `{"summary":"first analysis"}`
		finishStop := "stop"
		reqID := "req-abc"
		compOK, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: autoJob.Job.ID, AttemptID: st1.Attempt.ID, Owner: "agent-1", ClaimEpoch: claim1.Claims[0].ClaimEpoch,
			Kind:              IssueAICompleteSuccess,
			HTTPStatus:        &http200,
			ResponseContent:   &respContent,
			RawUsage:          &rawUsage,
			InputTokens:       &zeroTok,
			ProviderRequestID: &reqID,
			FinishReason:      &finishStop,
			Projection:        json.RawMessage(`{"summary":"first analysis"}`),
		})
		if err != nil || compOK.Outcome != IssueAICompleteOutcomeSettled || !compOK.Published ||
			!compOK.CompletionNoticePending || compOK.Job.Status != IssueAIJobStatusSucceeded ||
			compOK.Job.TerminalReason != nil || compOK.Job.CompletionNoticeState == nil ||
			*compOK.Job.CompletionNoticeState != IssueAICompletionNoticePending {
			t.Fatalf("complete success: %+v err=%v", compOK, err)
		}
		if compOK.Attempt.RawUsage == nil || *compOK.Attempt.RawUsage != rawUsage ||
			compOK.Attempt.InputTokens == nil || *compOK.Attempt.InputTokens != 0 ||
			compOK.Attempt.OutputTokens != nil {
			t.Fatalf("attempt facts mismatch: %+v", compOK.Attempt)
		}

		// Verify issue projection written atomically.
		entIss, err := store.client.Issue.Get(ctx, iss)
		if err != nil {
			t.Fatal(err)
		}
		if entIss.AiAnalysis["summary"] != "first analysis" || entIss.AiAnalysisJobID == nil ||
			*entIss.AiAnalysisJobID != autoJob.Job.ID || entIss.AiAnalysisAt == nil {
			t.Fatalf("issue projection mismatch: analysis=%v job_id=%v at=%v",
				entIss.AiAnalysis, entIss.AiAnalysisJobID, entIss.AiAnalysisAt)
		}

		// 2. Repeated completion returns FIRST settlement's result and does not settle twice.
		compReplay, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: autoJob.Job.ID, AttemptID: st1.Attempt.ID, Owner: "agent-1", ClaimEpoch: claim1.Claims[0].ClaimEpoch,
			Kind:           IssueAICompleteTerminalFailure,
			ErrorClass:     "unexpected_second_call",
			TerminalReason: "should_not_apply",
		})
		if err != nil || compReplay.Outcome != IssueAICompleteOutcomeAlreadySettled ||
			compReplay.Published || compReplay.Attempt.Status != IssueAIAttemptStatusSucceeded ||
			compReplay.Job.Status != IssueAIJobStatusSucceeded {
			t.Fatalf("repeated completion: %+v err=%v", compReplay, err)
		}

		// 3. Manual refresh that FAILS must NEVER clear the previous successful projection.
		refresh, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "refresh-fail",
		})
		if err != nil || refresh.Outcome != IssueAICreateOutcomeCreated {
			t.Fatalf("create manual refresh: %+v err=%v", refresh, err)
		}
		claim2, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-1",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(claim2.Claims) != 1 {
			t.Fatalf("claim2: %+v err=%v", claim2, err)
		}
		st2, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 refresh.Job.ID,
			Owner:                 "agent-1",
			ClaimEpoch:            claim2.Claims[0].ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		if err != nil {
			t.Fatal(err)
		}
		// Attempt 1 fails retryably with zero delay (configuration_changed), Attempt 2 fails terminally.
		emptyMsg := ""
		failRetry, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: refresh.Job.ID, AttemptID: st2.Attempt.ID, Owner: "agent-1", ClaimEpoch: claim2.Claims[0].ClaimEpoch,
			Kind: IssueAICompleteRetryableFailure, ErrorClass: IssueAIErrorClassConfigurationChanged,
			ErrorMessage: &emptyMsg, RetryDelay: 0, TerminalReason: IssueAIErrorClassConfigurationChanged,
		})
		if err != nil || failRetry.Outcome != IssueAICompleteOutcomeSettled || !failRetry.Requeued ||
			failRetry.Attempt.ErrorMessage != nil {
			t.Fatalf("retryable failure with empty error_message: %+v err=%v", failRetry, err)
		}
		// Replay of the failed attempt returns AlreadySettled with failed status.
		failReplay, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: refresh.Job.ID, AttemptID: st2.Attempt.ID, Owner: "agent-1", ClaimEpoch: claim2.Claims[0].ClaimEpoch,
			Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"must not apply"}`),
		})
		if err != nil || failReplay.Outcome != IssueAICompleteOutcomeAlreadySettled ||
			failReplay.Attempt.Status != IssueAIAttemptStatusFailed {
			t.Fatalf("replay of failed attempt: %+v err=%v", failReplay, err)
		}

		claim3, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-1",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(claim3.Claims) != 1 || claim3.Claims[0].ClaimEpoch != 2 {
			t.Fatalf("claim3 after 0-delay requeue: %+v err=%v", claim3, err)
		}
		st3, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 refresh.Job.ID,
			Owner:                 "agent-1",
			ClaimEpoch:            claim3.Claims[0].ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		if err != nil {
			t.Fatal(err)
		}
		failTerm, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: refresh.Job.ID, AttemptID: st3.Attempt.ID, Owner: "agent-1", ClaimEpoch: claim3.Claims[0].ClaimEpoch,
			Kind: IssueAICompleteTerminalFailure, ErrorClass: "output_truncated", TerminalReason: "output_truncated",
		})
		if err != nil || failTerm.Outcome != IssueAICompleteOutcomeSettled || failTerm.Requeued ||
			failTerm.Job.Status != IssueAIJobStatusFailed || *failTerm.Job.TerminalReason != "output_truncated" {
			t.Fatalf("terminal failure: %+v err=%v", failTerm, err)
		}

		// Previous successful projection MUST still be intact!
		entIssAfter, err := store.client.Issue.Get(ctx, iss)
		if err != nil {
			t.Fatal(err)
		}
		if entIssAfter.AiAnalysis["summary"] != "first analysis" || entIssAfter.AiAnalysisJobID == nil ||
			*entIssAfter.AiAnalysisJobID != autoJob.Job.ID {
			t.Fatalf("failed refresh corrupted previous projection: analysis=%v job_id=%v",
				entIssAfter.AiAnalysis, entIssAfter.AiAnalysisJobID)
		}

		// 4. Succeeded MANUAL job leaves completion_notice_state NULL even when notify_on_automatic_analysis=true.
		manualOKJob, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "manual-ok-2",
		})
		if err != nil {
			t.Fatal(err)
		}
		claim4, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-1",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		st4, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 manualOKJob.Job.ID,
			Owner:                 "agent-1",
			ClaimEpoch:            claim4.Claims[0].ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		if err != nil {
			t.Fatal(err)
		}
		compManual, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID:      manualOKJob.Job.ID,
			AttemptID:  st4.Attempt.ID,
			Owner:      "agent-1",
			ClaimEpoch: claim4.Claims[0].ClaimEpoch,
			Kind:       IssueAICompleteSuccess,
			Projection: json.RawMessage(`{"summary":"second manual analysis"}`),
		})
		if err != nil || compManual.Outcome != IssueAICompleteOutcomeSettled ||
			compManual.CompletionNoticePending || compManual.Job.CompletionNoticeState != nil {
			t.Fatalf("manual job must not set completion_notice_state: %+v err=%v", compManual, err)
		}

		// 5. Completing a non-existent job returns StaleEpoch.
		missingComp, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: 999999, AttemptID: 1, Owner: "agent-1", ClaimEpoch: 1,
			Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"ghost"}`),
		})
		if err != nil || missingComp.Outcome != IssueAICompleteOutcomeStaleEpoch {
			t.Fatalf("non-existent job complete = %+v err=%v, want StaleEpoch", missingComp, err)
		}
	})
}

func TestIssueAIJobRejectedWritesLogWarn(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		handler := &capturingLogHandler{}
		prevLogger := slog.Default()
		slog.SetDefault(slog.New(handler))
		t.Cleanup(func() { slog.SetDefault(prevLogger) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "WarnLog", "warn-log")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "warn-fp", issue.StatusOpen, clock.Now())
		if _, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "wl-1",
		}); err != nil {
			t.Fatal(err)
		}
		claim, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-real",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		c := claim.Claims[0]
		st, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 c.Job.ID,
			Owner:                 "agent-real",
			ClaimEpoch:            c.ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		if err != nil {
			t.Fatal(err)
		}

		assertWarnLogged := func(label string, wantJobID int, wantOwner string, wantEpoch int64) {
			t.Helper()
			recs := handler.snapshot()
			for _, rec := range recs {
				if rec.Level != slog.LevelWarn {
					continue
				}
				if fmt.Sprint(rec.Attrs["job_id"]) == fmt.Sprint(wantJobID) &&
					fmt.Sprint(rec.Attrs["owner"]) == wantOwner &&
					fmt.Sprint(rec.Attrs["claim_epoch"]) == fmt.Sprint(wantEpoch) {
					handler.reset()
					return
				}
			}
			t.Fatalf("%s: expected Warn log with job_id=%d owner=%q claim_epoch=%d, got %+v",
				label, wantJobID, wantOwner, wantEpoch, recs)
		}

		handler.reset()
		_, _ = store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
			JobID: c.Job.ID, Owner: "agent-stale", ClaimEpoch: c.ClaimEpoch, Snapshot: sampleSnapshotInput(),
		})
		assertWarnLogged("SaveIssueAIContextSnapshot", c.Job.ID, "agent-stale", c.ClaimEpoch)

		_, _ = store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 c.Job.ID,
			Owner:                 "agent-stale",
			ClaimEpoch:            c.ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		assertWarnLogged("StartIssueAIAttempt", c.Job.ID, "agent-stale", c.ClaimEpoch)

		_, _ = store.RecordIssueAIPrepareFailure(ctx, RecordIssueAIPrepareFailureInput{
			JobID: c.Job.ID, Owner: "agent-stale", ClaimEpoch: c.ClaimEpoch, RetryDelay: time.Second,
		})
		assertWarnLogged("RecordIssueAIPrepareFailure", c.Job.ID, "agent-stale", c.ClaimEpoch)

		_, _ = store.RenewIssueAIJobLease(ctx, RenewIssueAIJobLeaseInput{
			JobID: c.Job.ID, Owner: "agent-stale", ClaimEpoch: c.ClaimEpoch, LeaseDuration: 30 * time.Second,
		})
		assertWarnLogged("RenewIssueAIJobLease", c.Job.ID, "agent-stale", c.ClaimEpoch)

		_, _ = store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: c.Job.ID, AttemptID: st.Attempt.ID, Owner: "agent-stale", ClaimEpoch: c.ClaimEpoch,
			Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"nope"}`),
		})
		assertWarnLogged("CompleteIssueAIAttempt", c.Job.ID, "agent-stale", c.ClaimEpoch)

		_, _ = store.ReleaseIssueAIJob(ctx, ReleaseIssueAIJobInput{
			JobID: c.Job.ID, Owner: "agent-stale", ClaimEpoch: c.ClaimEpoch,
		})
		assertWarnLogged("ReleaseIssueAIJob", c.Job.ID, "agent-stale", c.ClaimEpoch)
	})
}

func TestIssueAIJobLeaseLostConsumesBudget(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576) // max_attempts = 2
		proj, err := store.CreateProject(ctx, "LeaseLost", "lease-lost")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "ll-fp", issue.StatusOpen, clock.Now())
		created, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "ll-1",
		})
		if err != nil {
			t.Fatal(err)
		}

		// Attempt 1 starts, then lease expires -> sweep marks attempt 1 lease_lost and requeues job.
		c1, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-1",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(c1.Claims) != 1 {
			t.Fatalf("c1: %+v err=%v", c1, err)
		}
		st1, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 created.Job.ID,
			Owner:                 "agent-1",
			ClaimEpoch:            c1.Claims[0].ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		if err != nil {
			t.Fatal(err)
		}

		clock.Advance(31 * time.Second)
		sw1, err := store.SweepIssueAIJobs(ctx, SweepIssueAIJobsInput{
			BatchSize: 10, LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
		})
		if err != nil || sw1.LeaseLostRequeued != 1 || sw1.LeaseLostFailed != 0 {
			t.Fatalf("sweep 1: %+v err=%v", sw1, err)
		}

		// Late completion from agent-1 on lease_lost attempt must be rejected as StaleEpoch.
		lateComp, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: created.Job.ID, AttemptID: st1.Attempt.ID, Owner: "agent-1", ClaimEpoch: c1.Claims[0].ClaimEpoch,
			Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"late"}`),
		})
		if err != nil || lateComp.Outcome != IssueAICompleteOutcomeStaleEpoch {
			t.Fatalf("late complete after lease_lost: %+v err=%v", lateComp, err)
		}

		// Attempt 2 starts after 5s backoff (attempts_used = 2 == max_attempts), then expires -> terminal failed/lease_lost!
		clock.Advance(5 * time.Second)
		c2, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-2",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(c2.Claims) != 1 || c2.Claims[0].ClaimEpoch != 2 {
			t.Fatalf("c2: %+v err=%v", c2, err)
		}
		st2, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 created.Job.ID,
			Owner:                 "agent-2",
			ClaimEpoch:            c2.Claims[0].ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		if err != nil || st2.Job.AttemptsUsed != 2 {
			t.Fatalf("st2: %+v err=%v", st2, err)
		}

		clock.Advance(31 * time.Second)
		sw2, err := store.SweepIssueAIJobs(ctx, SweepIssueAIJobsInput{
			BatchSize: 10, LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
		})
		if err != nil || sw2.LeaseLostFailed != 1 || sw2.LeaseLostRequeued != 0 {
			t.Fatalf("sweep 2: %+v err=%v", sw2, err)
		}

		finalJob, err := store.GetIssueAIJob(ctx, created.Job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if finalJob.Status != IssueAIJobStatusFailed || finalJob.AttemptsUsed != 2 ||
			finalJob.TerminalReason == nil || *finalJob.TerminalReason != IssueAITerminalReasonLeaseLost {
			t.Fatalf("final job after 2 lease_lost = %+v", finalJob)
		}
		attempts, err := store.ListIssueAIAttempts(ctx, created.Job.ID)
		if err != nil || len(attempts) != 2 ||
			attempts[0].Status != IssueAIAttemptStatusLeaseLost ||
			attempts[1].Status != IssueAIAttemptStatusLeaseLost {
			t.Fatalf("attempts = %+v err=%v", attempts, err)
		}
	})
}

func TestIssueAIJobPrepareFailuresPostponeAndTerminateAtTen(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "PrepFail", "prep-fail")
		if err != nil {
			t.Fatal(err)
		}

		// Path A: Explicit RecordIssueAIPrepareFailure 1..10.
		iss1 := seedIssueForAITest(t, store, proj.ID, "prep-1", issue.StatusOpen, clock.Now())
		job1, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss1, Actor: "alice", IdempotencyKey: "pf-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		for attempt := 1; attempt <= IssueAIMaxPrepareFailures; attempt++ {
			claimed, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
				Owner:                    "agent-1",
				Limit:                    1,
				LeaseDuration:            30 * time.Second,
				MaxInFlightPerOwner:      8,
				LeaseLostRetryDelay:      5 * time.Second,
				PrepareFailureRetryDelay: 5 * time.Second,
				SweepLimit:               DefaultIssueAISweepBatchSize,
			})
			if err != nil || len(claimed.Claims) != 1 {
				t.Fatalf("cycle %d claim: %+v err=%v", attempt, claimed, err)
			}
			pf, err := store.RecordIssueAIPrepareFailure(ctx, RecordIssueAIPrepareFailureInput{
				JobID: job1.Job.ID, Owner: "agent-1", ClaimEpoch: claimed.Claims[0].ClaimEpoch,
				RetryDelay: 10 * time.Second,
			})
			if err != nil {
				t.Fatalf("cycle %d prepare failure: %v", attempt, err)
			}
			if pf.Job.AttemptsUsed != 0 || pf.Job.PrepareFailures != attempt {
				t.Fatalf("cycle %d job=%+v", attempt, pf.Job)
			}
			if attempt < IssueAIMaxPrepareFailures {
				if pf.Outcome != IssueAIPrepareFailureRequeued || pf.Job.Status != IssueAIJobStatusPending {
					t.Fatalf("cycle %d want requeued, got %+v", attempt, pf)
				}
				// Verify postponed: not claimable immediately.
				notYet, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
					Owner:                    "agent-1",
					Limit:                    1,
					LeaseDuration:            30 * time.Second,
					MaxInFlightPerOwner:      8,
					LeaseLostRetryDelay:      5 * time.Second,
					PrepareFailureRetryDelay: 5 * time.Second,
					SweepLimit:               DefaultIssueAISweepBatchSize,
				})
				if err != nil || len(notYet.Claims) != 0 {
					t.Fatalf("cycle %d should be postponed, got %+v err=%v", attempt, notYet, err)
				}
				clock.Advance(10 * time.Second)
			} else {
				if pf.Outcome != IssueAIPrepareFailureTerminated || pf.Job.Status != IssueAIJobStatusFailed ||
					pf.Job.TerminalReason == nil || *pf.Job.TerminalReason != IssueAITerminalReasonContextUnavailable {
					t.Fatalf("10th prepare failure should terminate as context_unavailable: %+v", pf)
				}
			}
		}

		// Path B: Pre-attempt lease expiry via SweepIssueAIJobs also counts as prepare_failures and terminates at 10.
		iss2 := seedIssueForAITest(t, store, proj.ID, "prep-2", issue.StatusOpen, clock.Now())
		job2, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss2, Actor: "alice", IdempotencyKey: "pf-2",
		})
		if err != nil {
			t.Fatal(err)
		}
		for cycle := 1; cycle <= IssueAIMaxPrepareFailures; cycle++ {
			claimed, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
				Owner:                    "agent-1",
				Limit:                    1,
				LeaseDuration:            30 * time.Second,
				MaxInFlightPerOwner:      8,
				LeaseLostRetryDelay:      5 * time.Second,
				PrepareFailureRetryDelay: 5 * time.Second,
				SweepLimit:               DefaultIssueAISweepBatchSize,
			})
			if err != nil || len(claimed.Claims) != 1 {
				t.Fatalf("sweep-prep cycle %d claim: %+v err=%v", cycle, claimed, err)
			}
			clock.Advance(31 * time.Second)
			sw, err := store.SweepIssueAIJobs(ctx, SweepIssueAIJobsInput{
				BatchSize: 10, LeaseLostRetryDelay: 5 * time.Second, PrepareFailureRetryDelay: 5 * time.Second,
			})
			if err != nil {
				t.Fatalf("sweep-prep cycle %d sweep: %v", cycle, err)
			}
			if cycle < IssueAIMaxPrepareFailures {
				if sw.PrepareExpiredRequeued != 1 {
					t.Fatalf("sweep-prep cycle %d want PrepareExpiredRequeued=1, got %+v", cycle, sw)
				}
				clock.Advance(5 * time.Second)
			} else if sw.PrepareExpiredFailed != 1 {
				t.Fatalf("sweep-prep 10th cycle want PrepareExpiredFailed=1, got %+v", sw)
			}
		}
		got2, err := store.GetIssueAIJob(ctx, job2.Job.ID)
		if err != nil || got2.Status != IssueAIJobStatusFailed || got2.AttemptsUsed != 0 ||
			got2.PrepareFailures != IssueAIMaxPrepareFailures ||
			got2.TerminalReason == nil || *got2.TerminalReason != IssueAITerminalReasonContextUnavailable {
			t.Fatalf("job2 after 10 pre-attempt expiries = %+v err=%v", got2, err)
		}
	})
}

func TestIssueAIJobReleaseSemantics(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "Release", "release")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "rel-fp", issue.StatusOpen, clock.Now())
		created, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "rel-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		originalEligibleAt := created.Job.EligibleAt

		// Claim 2 hours later, then release before starting any attempt.
		clock.Advance(2 * time.Hour)
		c1, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-1",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(c1.Claims) != 1 {
			t.Fatalf("claim1: %+v err=%v", c1, err)
		}

		rel, err := store.ReleaseIssueAIJob(ctx, ReleaseIssueAIJobInput{
			JobID: created.Job.ID, Owner: "agent-1", ClaimEpoch: c1.Claims[0].ClaimEpoch,
		})
		if err != nil || rel.Outcome != IssueAIReleaseOutcomeReleased ||
			rel.Job.Status != IssueAIJobStatusPending || rel.Job.PrepareFailures != 0 ||
			!rel.Job.EligibleAt.Equal(originalEligibleAt) {
			t.Fatalf("release = %+v err=%v, want eligible_at=%v unchanged and prepare_failures=0",
				rel, err, originalEligibleAt)
		}

		// Re-claim, start an attempt, then Release MUST NOT release it.
		c2, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-2",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(c2.Claims) != 1 || c2.Claims[0].ClaimEpoch != 2 {
			t.Fatalf("claim2: %+v err=%v", c2, err)
		}
		if _, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 created.Job.ID,
			Owner:                 "agent-2",
			ClaimEpoch:            c2.Claims[0].ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		}); err != nil {
			t.Fatal(err)
		}
		relAfterStart, err := store.ReleaseIssueAIJob(ctx, ReleaseIssueAIJobInput{
			JobID: created.Job.ID, Owner: "agent-2", ClaimEpoch: c2.Claims[0].ClaimEpoch,
		})
		if err != nil || relAfterStart.Outcome != IssueAIReleaseOutcomeAttemptStarted ||
			relAfterStart.Job.Status != IssueAIJobStatusRunning {
			t.Fatalf("release after start attempt = %+v err=%v, want AttemptStarted", relAfterStart, err)
		}
	})
}

func TestIssueAIJobPendingPast24HoursTerminatedNotClaimed(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 2, 24576)
		proj, err := store.CreateProject(ctx, "Pending24h", "pending-24h")
		if err != nil {
			t.Fatal(err)
		}

		// Job A: never attempted, sits pending for > 24h (even with a release at 20h).
		issA := seedIssueForAITest(t, store, proj.ID, "p24-a", issue.StatusOpen, clock.Now())
		jobA, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: issA, Actor: "alice", IdempotencyKey: "p24-a",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Job B: had 1 attempt (failed retryably to pending), then Agent disappears for > 24h.
		issB := seedIssueForAITest(t, store, proj.ID, "p24-b", issue.StatusOpen, clock.Now())
		jobB, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: issB, Actor: "alice", IdempotencyKey: "p24-b",
		})
		if err != nil {
			t.Fatal(err)
		}
		cB, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-1",
			Limit:                    2,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(cB.Claims) != 2 {
			t.Fatalf("claim A+B: %+v err=%v", cB, err)
		}
		// Release A (keeps original eligible_at = T0); start & retryably fail B with 10s delay (eligible_at = T0+10s).
		if _, err := store.ReleaseIssueAIJob(ctx, ReleaseIssueAIJobInput{
			JobID: jobA.Job.ID, Owner: "agent-1", ClaimEpoch: cB.Claims[0].ClaimEpoch,
		}); err != nil {
			t.Fatal(err)
		}
		stB, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 jobB.Job.ID,
			Owner:                 "agent-1",
			ClaimEpoch:            cB.Claims[1].ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: jobB.Job.ID, AttemptID: stB.Attempt.ID, Owner: "agent-1", ClaimEpoch: cB.Claims[1].ClaimEpoch,
			Kind: IssueAICompleteRetryableFailure, ErrorClass: "timeout", RetryDelay: 10 * time.Second,
			TerminalReason: "timeout",
		}); err != nil {
			t.Fatal(err)
		}

		// Advance past 24h + 10s + 1ms; create a fresh Job C that IS claimable.
		clock.Advance(IssueAIPendingMaxWait + 11*time.Second)
		issC := seedIssueForAITest(t, store, proj.ID, "p24-c", issue.StatusOpen, clock.Now())
		jobC, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: issC, Actor: "alice", IdempotencyKey: "p24-c",
		})
		if err != nil {
			t.Fatal(err)
		}

		claimed, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-2",
			Limit:                    5,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatalf("claim past 24h: %v", err)
		}
		if claimed.Swept.PendingExpiredCancelled != 2 || len(claimed.Claims) != 1 ||
			claimed.Claims[0].Job.ID != jobC.Job.ID {
			t.Fatalf("expected 2 expired pending cancelled and only jobC claimed, got %+v", claimed)
		}
		for _, id := range []int{jobA.Job.ID, jobB.Job.ID} {
			got, err := store.GetIssueAIJob(ctx, id)
			if err != nil || got.Status != IssueAIJobStatusCancelled ||
				got.TerminalReason == nil || *got.TerminalReason != IssueAITerminalReasonAgentUnavailable {
				t.Fatalf("expired pending job %d = %+v err=%v", id, got, err)
			}
		}
	})
}

func TestIssueAIJobCancelRunningCancelsAttempt(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "CancelRun", "cancel-run")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "cr-fp", issue.StatusOpen, clock.Now())
		created, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "cr-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		c, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-1",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil || len(c.Claims) != 1 {
			t.Fatalf("claim: %+v err=%v", c, err)
		}
		st, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 created.Job.ID,
			Owner:                 "agent-1",
			ClaimEpoch:            c.Claims[0].ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		if err != nil {
			t.Fatal(err)
		}

		cancelRes, err := store.CancelIssueAIJob(ctx, proj.ID, created.Job.ID, IssueAITerminalReasonUserCancelled)
		if err != nil || !cancelRes.Cancelled || cancelRes.CancelledAttempts != 1 ||
			cancelRes.Job.Status != IssueAIJobStatusCancelled {
			t.Fatalf("cancel running job: %+v err=%v", cancelRes, err)
		}

		// Zero running attempts left!
		if got := countTableRows(
			t, store, `SELECT COUNT(*) FROM issue_ai_attempts WHERE job_id = ? AND status = 'running'`, created.Job.ID,
		); got != 0 {
			t.Fatalf("leftover running attempts = %d, want 0", got)
		}
		attempts, err := store.ListIssueAIAttempts(ctx, created.Job.ID)
		if err != nil || len(attempts) != 1 || attempts[0].Status != IssueAIAttemptStatusCancelled ||
			attempts[0].FinishedAt == nil {
			t.Fatalf("cancelled attempt state = %+v err=%v", attempts, err)
		}

		// Completion under the same epoch returns Cancelled and does NOT publish.
		compRes, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: created.Job.ID, AttemptID: st.Attempt.ID, Owner: "agent-1", ClaimEpoch: c.Claims[0].ClaimEpoch,
			Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"must not publish"}`),
		})
		if err != nil || compRes.Outcome != IssueAICompleteOutcomeCancelled || compRes.Published {
			t.Fatalf("completion after cancel = %+v err=%v, want Cancelled", compRes, err)
		}
		entIss, err := store.client.Issue.Get(ctx, iss)
		if err != nil {
			t.Fatal(err)
		}
		if entIss.AiAnalysis != nil || entIss.AiAnalysisJobID != nil {
			t.Fatalf("cancelled job unexpectedly published projection: %+v", entIss)
		}
	})
}

func TestIssueAIJobDisableRaceWithCreateLeavesNoActiveJob(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		proj, err := store.CreateProject(ctx, "DisableRace", "disable-race")
		if err != nil {
			t.Fatal(err)
		}
		configureProjectAIForTest(t, store, proj.ID, true, 100, false)

		for round := range 10 {
			enableGlobalAIForTest(t, store, 1, 24576)
			const creators = 4
			issueIDs := make([]int, creators)
			for i := range creators {
				issueIDs[i] = seedIssueForAITest(
					t, store, proj.ID, fmt.Sprintf("dr-%d-%d", round, i), issue.StatusOpen, clock.Now(),
				)
			}

			start := make(chan struct{})
			errs := make(chan error, creators+1)
			var wg sync.WaitGroup
			for i := range creators {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					if idx%2 == 0 {
						_, callErr := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
							ProjectID: proj.ID, IssueID: issueIDs[idx],
							Actor: "alice", IdempotencyKey: fmt.Sprintf("dr-%d-%d", round, idx),
						})
						if callErr != nil {
							errs <- callErr
						}
					} else {
						_, callErr := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
							ProjectID: proj.ID, IssueID: issueIDs[idx],
							LifecycleEventID: 10000 + round*10 + idx,
						})
						if callErr != nil {
							errs <- callErr
						}
					}
				}(i)
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if _, callErr := store.DisableGlobalAIAndCancelIssueAIJobs(
					ctx, "admin", IssueAITerminalReasonAIDisabled,
				); callErr != nil {
					errs <- callErr
				}
			}()
			close(start)
			wg.Wait()
			close(errs)
			for callErr := range errs {
				t.Fatalf("round %d race error: %v", round, callErr)
			}

			// Invariant: NEVER an active job left after global switch-off!
			if active := countTableRows(
				t, store, `SELECT COUNT(*) FROM issue_ai_jobs WHERE status IN ('pending', 'running')`,
			); active != 0 {
				t.Fatalf("round %d left %d active jobs after disable!", round, active)
			}
		}

		// Re-enabling global AI does NOT resurrect cancelled jobs.
		enableGlobalAIForTest(t, store, 1, 24576)
		if active := countTableRows(
			t, store, `SELECT COUNT(*) FROM issue_ai_jobs WHERE status IN ('pending', 'running')`,
		); active != 0 {
			t.Fatalf("re-enabling AI resurrected %d jobs", active)
		}

		// Verify caller-supplied transaction composition (B8a pattern):
		// caller locks ai_settings exclusively, sets enabled=FALSE, calls CancelAllActiveIssueAIJobsTx.
		issTx := seedIssueForAITest(t, store, proj.ID, "tx-cancel", issue.StatusOpen, clock.Now())
		jTx, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: issTx, Actor: "alice", IdempotencyKey: "tx-cancel-k",
		})
		if err != nil || jTx.Outcome != IssueAICreateOutcomeCreated {
			t.Fatalf("create job for tx cancel: %+v err=%v", jTx, err)
		}
		tx, err := store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(
			ctx,
			bind(store.dialect, `UPDATE ai_settings SET enabled = FALSE WHERE id = 1`),
		); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		res, err := store.CancelAllActiveIssueAIJobsTx(ctx, tx, IssueAITerminalReasonAIDisabled)
		if err != nil || res.CancelledJobs != 1 {
			_ = tx.Rollback()
			t.Fatalf("CancelAllActiveIssueAIJobsTx = %+v err=%v", res, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestIssueAIJobHistoryDeletionAndCompletionNotices(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "History", "history")
		if err != nil {
			t.Fatal(err)
		}
		configureProjectAIForTest(t, store, proj.ID, true, 50, true)

		// Create 3 succeeded automatic jobs (all with completion_notice_state='pending') at T0, T0+1m, T0+2m.
		var jobIDs []int
		var issueIDs []int
		for i := range 3 {
			iss := seedIssueForAITest(t, store, proj.ID, fmt.Sprintf("hist-%d", i), issue.StatusOpen, clock.Now())
			issueIDs = append(issueIDs, iss)
			j, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss, LifecycleEventID: 4000 + i,
			})
			if err != nil {
				t.Fatal(err)
			}
			clock.Advance(IssueAIAutomaticSettlingDelay)
			c, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
				Owner:                    "agent-1",
				Limit:                    1,
				LeaseDuration:            30 * time.Second,
				MaxInFlightPerOwner:      8,
				LeaseLostRetryDelay:      5 * time.Second,
				PrepareFailureRetryDelay: 5 * time.Second,
				SweepLimit:               DefaultIssueAISweepBatchSize,
			})
			if err != nil {
				t.Fatal(err)
			}
			st, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID:                 j.Job.ID,
				Owner:                 "agent-1",
				ClaimEpoch:            c.Claims[0].ClaimEpoch,
				Invocation:            sampleInvocationInput(),
				BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
				Snapshot:              sampleSnapshotInputPtr(),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
				JobID: j.Job.ID, AttemptID: st.Attempt.ID, Owner: "agent-1", ClaimEpoch: c.Claims[0].ClaimEpoch,
				Kind: IssueAICompleteSuccess, Projection: json.RawMessage(fmt.Sprintf(`{"summary":"hist-%d"}`, i)),
			}); err != nil {
				t.Fatal(err)
			}
			jobIDs = append(jobIDs, j.Job.ID)
			clock.Advance(time.Minute - IssueAIAutomaticSettlingDelay)
		}

		// List pending completion notices ordered by (finished_at, id).
		pendingNotices, err := store.ListPendingIssueAICompletionNotices(ctx, 10)
		if err != nil || len(pendingNotices) != 3 ||
			pendingNotices[0].ID != jobIDs[0] || pendingNotices[1].ID != jobIDs[1] || pendingNotices[2].ID != jobIDs[2] {
			t.Fatalf("ListPendingIssueAICompletionNotices = %+v err=%v", pendingNotices, err)
		}

		// Transition job0 -> enqueued (idempotent), job1 -> skipped (idempotent), leave job2 pending.
		tr0, err := store.MarkIssueAICompletionNoticeEnqueued(ctx, jobIDs[0])
		if err != nil || !tr0.Transitioned || tr0.AlreadyInTargetState ||
			*tr0.State != IssueAICompletionNoticeEnqueued {
			t.Fatalf("mark enqueued: %+v err=%v", tr0, err)
		}
		tr0Again, err := store.MarkIssueAICompletionNoticeEnqueued(ctx, jobIDs[0])
		if err != nil || tr0Again.Transitioned || !tr0Again.AlreadyInTargetState {
			t.Fatalf("mark enqueued replay: %+v err=%v", tr0Again, err)
		}
		tr0Cross, err := store.MarkIssueAICompletionNoticeSkipped(ctx, jobIDs[0])
		if err != nil || tr0Cross.Transitioned || tr0Cross.AlreadyInTargetState ||
			*tr0Cross.State != IssueAICompletionNoticeEnqueued {
			t.Fatalf("mark skipped after enqueued: %+v err=%v", tr0Cross, err)
		}

		tr1, err := store.MarkIssueAICompletionNoticeSkipped(ctx, jobIDs[1])
		if err != nil || !tr1.Transitioned || *tr1.State != IssueAICompletionNoticeSkipped {
			t.Fatalf("mark skipped: %+v err=%v", tr1, err)
		}

		// Advance DB clock 10 days -> retention 7 days expires all 3 by age,
		// but job2 (completion_notice_state='pending') MUST NOT be deleted!
		clock.Advance(10 * 24 * time.Hour)

		// Bounded batch size = 1 deletes job0 first (oldest finished_at).
		del1, err := store.DeleteExpiredIssueAIJobs(ctx, IssueAIJobStatusSucceeded, 7*24*time.Hour, 1)
		if err != nil || del1 != 1 {
			t.Fatalf("delete batch 1 = %d err=%v, want 1", del1, err)
		}
		if _, err := store.GetIssueAIJob(ctx, jobIDs[0]); !IsNotFound(err) {
			t.Fatalf("expected job0 deleted first, err=%v", err)
		}
		// Issue 0 projection preserved while ai_analysis_job_id nulled by FK.
		iss0, err := store.client.Issue.Get(ctx, issueIDs[0])
		if err != nil || iss0.AiAnalysis["summary"] != "hist-0" || iss0.AiAnalysisAt == nil ||
			iss0.AiAnalysisJobID != nil {
			t.Fatalf("issue 0 projection after history delete: %+v err=%v", iss0, err)
		}

		// Next batch deletes job1, leaves job2 (pending notice) untouched!
		del2, err := store.DeleteExpiredIssueAIJobs(ctx, IssueAIJobStatusSucceeded, 7*24*time.Hour, 10)
		if err != nil || del2 != 1 {
			t.Fatalf("delete batch 2 = %d err=%v, want 1", del2, err)
		}
		if _, err := store.GetIssueAIJob(ctx, jobIDs[2]); err != nil {
			t.Fatalf("job2 with pending notice was unexpectedly deleted: %v", err)
		}

		// Active statuses are rejected by DeleteExpiredIssueAIJobs.
		if _, err := store.DeleteExpiredIssueAIJobs(
			ctx,
			IssueAIJobStatusPending,
			time.Hour,
			10,
		); !errors.Is(
			err,
			ErrIssueAIInvalidInput,
		) {
			t.Fatalf("non-terminal delete err=%v, want ErrIssueAIInvalidInput", err)
		}
	})
}

func TestIssueAIJobInvalidTextAndJSONNULRejectedIdentically(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "TextVal", "text-val")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "tv-fp", issue.StatusOpen, clock.Now())
		job, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "tv-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		claim, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-1",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		c := claim.Claims[0]

		// NUL byte and invalid UTF-8 in snapshot text rejected.
		badSnap := sampleSnapshotInput()
		badSnap.ContextText = "hello\x00world"
		if _, err := store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
			JobID: c.Job.ID, Owner: "agent-1", ClaimEpoch: c.ClaimEpoch, Snapshot: badSnap,
		}); !errors.Is(err, ErrIssueAIInvalidText) {
			t.Fatalf("NUL in context_text err=%v, want ErrIssueAIInvalidText", err)
		}
		badSnap.ContextText = string([]byte{0xff, 0xfe})
		if _, err := store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
			JobID: c.Job.ID, Owner: "agent-1", ClaimEpoch: c.ClaimEpoch, Snapshot: badSnap,
		}); !errors.Is(err, ErrIssueAIInvalidText) {
			t.Fatalf("invalid UTF-8 in context_text err=%v, want ErrIssueAIInvalidText", err)
		}

		// \u0000 inside JSONB column rejected identically on SQLite and PostgreSQL.
		badSnap = sampleSnapshotInput()
		badSnap.OmissionManifest = json.RawMessage(`{"reason":"bad\u0000null"}`)
		if _, err := store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
			JobID: c.Job.ID, Owner: "agent-1", ClaimEpoch: c.ClaimEpoch, Snapshot: badSnap,
		}); !errors.Is(err, ErrIssueAIInvalidText) {
			t.Fatalf(`\u0000 in omission_manifest err=%v, want ErrIssueAIInvalidText`, err)
		}

		// Escaped literal \\u0000 in JSON string IS valid on both dialects!
		goodSnap := sampleSnapshotInput()
		goodSnap.OmissionManifest = json.RawMessage(`{"literal":"\\u0000"}`)
		if res, err := store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
			JobID: c.Job.ID, Owner: "agent-1", ClaimEpoch: c.ClaimEpoch, Snapshot: goodSnap,
		}); err != nil || res.Outcome != IssueAIFenceOutcomeOK {
			t.Fatalf(`escaped \\u0000 should succeed on both dialects: res=%+v err=%v`, res, err)
		}

		st, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 c.Job.ID,
			Owner:                 "agent-1",
			ClaimEpoch:            c.ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		if err != nil {
			t.Fatal(err)
		}

		// \u0000 in tool_calls rejected identically on both dialects.
		if _, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: c.Job.ID, AttemptID: st.Attempt.ID, Owner: "agent-1", ClaimEpoch: c.ClaimEpoch,
			Kind:       IssueAICompleteSuccess,
			ToolCalls:  json.RawMessage(`[{"name":"fn","args":"\u0000"}]`),
			Projection: json.RawMessage(`{"summary":"ok"}`),
		}); !errors.Is(err, ErrIssueAIInvalidText) {
			t.Fatalf(`\u0000 in tool_calls err=%v, want ErrIssueAIInvalidText`, err)
		}
		_ = job
	})
}

func TestIssueAIJobPureReadHelpersAndNoFencedDataLeak(t *testing.T) {
	// Static structural guarantee: reader-safe DTOs never carry owner/epoch/lease.
	for _, typ := range []reflect.Type{
		reflect.TypeOf(IssueAIJob{}),
		reflect.TypeOf(IssueAIAttempt{}),
		reflect.TypeOf(IssueAIContextSnapshot{}),
	} {
		for _, forbidden := range []string{"ClaimOwner", "ClaimEpoch", "LeaseUntil"} {
			if _, exists := typ.FieldByName(forbidden); exists {
				t.Fatalf("reader-safe DTO %s must not expose %s", typ.Name(), forbidden)
			}
		}
	}

	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "PureRead", "pure-read")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "pr-fp", issue.StatusOpen, clock.Now())
		if _, found, err := store.GetActiveIssueAIJob(ctx, proj.ID, iss); err != nil || found {
			t.Fatalf("expected no active job initially: found=%v err=%v", found, err)
		}
		created, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "pr-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		active, found, err := store.GetActiveIssueAIJob(ctx, proj.ID, iss)
		if err != nil || !found || active.ID != created.Job.ID {
			t.Fatalf("GetActiveIssueAIJob = %+v found=%v err=%v", active, found, err)
		}
		if _, snapFound, err := store.GetIssueAIContextSnapshot(ctx, created.Job.ID); err != nil || snapFound {
			t.Fatalf("expected no snapshot yet: found=%v err=%v", snapFound, err)
		}
	})
}

func TestIssueAIJobDeleteProjectAndIssueDeletionConcurrency(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)

		// Race DeleteProject against Create, Claim, and Complete(Success).
		for round := range 5 {
			proj, err := store.CreateProject(ctx, fmt.Sprintf("DelRace-%d", round), fmt.Sprintf("del-race-%d", round))
			if err != nil {
				t.Fatal(err)
			}
			configureProjectAIForTest(t, store, proj.ID, true, 50, true)
			issPub := seedIssueForAITest(t, store, proj.ID, "del-pub", issue.StatusOpen, clock.Now())
			issClaim := seedIssueForAITest(t, store, proj.ID, "del-claim", issue.StatusOpen, clock.Now())
			issCreate := seedIssueForAITest(t, store, proj.ID, "del-create", issue.StatusOpen, clock.Now())

			pubJob, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: issPub, Actor: "alice", IdempotencyKey: "dp-pub",
			})
			if err != nil {
				t.Fatal(err)
			}
			claimPub, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
				Owner:                    "agent-pub",
				Limit:                    1,
				LeaseDuration:            30 * time.Second,
				MaxInFlightPerOwner:      8,
				LeaseLostRetryDelay:      5 * time.Second,
				PrepareFailureRetryDelay: 5 * time.Second,
				SweepLimit:               DefaultIssueAISweepBatchSize,
			})
			if err != nil || len(claimPub.Claims) != 1 {
				t.Fatalf("claim pub: %+v err=%v", claimPub, err)
			}
			stPub, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID:                 pubJob.Job.ID,
				Owner:                 "agent-pub",
				ClaimEpoch:            claimPub.Claims[0].ClaimEpoch,
				Invocation:            sampleInvocationInput(),
				BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
				Snapshot:              sampleSnapshotInputPtr(),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: issClaim, Actor: "alice", IdempotencyKey: "dp-claim",
			}); err != nil {
				t.Fatal(err)
			}

			start := make(chan struct{})
			var wg sync.WaitGroup
			errs := make(chan error, 4)

			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := store.DeleteProject(ctx, proj.ID); err != nil {
					errs <- fmt.Errorf("DeleteProject: %w", err)
				}
			}()
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
					ProjectID: proj.ID, IssueID: issCreate, Actor: "bob", IdempotencyKey: "dp-create",
				})
				if err != nil && !IsNotFound(err) {
					errs <- fmt.Errorf("CreateManualIssueAIJob: %w", err)
				}
			}()
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if _, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
					Owner:                    "agent-race",
					Limit:                    5,
					LeaseDuration:            30 * time.Second,
					MaxInFlightPerOwner:      8,
					LeaseLostRetryDelay:      5 * time.Second,
					PrepareFailureRetryDelay: 5 * time.Second,
					SweepLimit:               DefaultIssueAISweepBatchSize,
				}); err != nil {
					errs <- fmt.Errorf("ClaimIssueAIJobs: %w", err)
				}
			}()
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
					JobID: pubJob.Job.ID, AttemptID: stPub.Attempt.ID,
					Owner: "agent-pub", ClaimEpoch: claimPub.Claims[0].ClaimEpoch,
					Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"raced"}`),
				})
				if err != nil && !errors.Is(err, ErrIssueAIRetryableDeadlock) {
					errs <- fmt.Errorf("CompleteIssueAIAttempt: %w", err)
				}
			}()

			close(start)
			wg.Wait()
			close(errs)
			for callErr := range errs {
				t.Fatalf("round %d DeleteProject race error: %v", round, callErr)
			}

			// Zero orphans left for the deleted project!
			if got := countTableRows(
				t,
				store,
				`SELECT COUNT(*) FROM issue_ai_jobs WHERE project_id = ?`,
				proj.ID,
			); got != 0 {
				t.Fatalf("round %d left %d orphan issue_ai_jobs", round, got)
			}
			if got := countTableRows(
				t,
				store,
				`SELECT COUNT(*) FROM issue_ai_attempts WHERE job_id = ?`,
				pubJob.Job.ID,
			); got != 0 {
				t.Fatalf("round %d left %d orphan issue_ai_attempts", round, got)
			}
		}

		// Race standalone DeleteIssue against Create, Claim, and Complete(Success).
		for round := range 5 {
			proj, err := store.CreateProject(
				ctx,
				fmt.Sprintf("DelIssRace-%d", round),
				fmt.Sprintf("del-iss-race-%d", round),
			)
			if err != nil {
				t.Fatal(err)
			}
			issTarget := seedIssueForAITest(t, store, proj.ID, "del-iss-target", issue.StatusOpen, clock.Now())
			issClaim := seedIssueForAITest(t, store, proj.ID, "del-iss-claim", issue.StatusOpen, clock.Now())
			issCreate := seedIssueForAITest(t, store, proj.ID, "del-iss-create", issue.StatusOpen, clock.Now())

			pubJob, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: issTarget, Actor: "alice", IdempotencyKey: "di-pub",
			})
			if err != nil {
				t.Fatal(err)
			}
			claimPub, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
				Owner:                    "agent-di",
				Limit:                    1,
				LeaseDuration:            30 * time.Second,
				MaxInFlightPerOwner:      8,
				LeaseLostRetryDelay:      5 * time.Second,
				PrepareFailureRetryDelay: 5 * time.Second,
				SweepLimit:               DefaultIssueAISweepBatchSize,
			})
			if err != nil || len(claimPub.Claims) != 1 {
				t.Fatalf("claim pub: %+v err=%v", claimPub, err)
			}
			stPub, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID:                 pubJob.Job.ID,
				Owner:                 "agent-di",
				ClaimEpoch:            claimPub.Claims[0].ClaimEpoch,
				Invocation:            sampleInvocationInput(),
				BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
				Snapshot:              sampleSnapshotInputPtr(),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: issClaim, Actor: "alice", IdempotencyKey: "di-claim",
			}); err != nil {
				t.Fatal(err)
			}

			start := make(chan struct{})
			var wg sync.WaitGroup
			errs := make(chan error, 6)

			for _, doomedIssueID := range []int{issTarget, issClaim, issCreate} {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					<-start
					if err := store.client.Issue.DeleteOneID(id).Exec(ctx); err != nil && !isPostgresDeadlock(err) {
						errs <- fmt.Errorf("DeleteIssue %d: %w", id, err)
					}
				}(doomedIssueID)
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
					ProjectID: proj.ID, IssueID: issCreate, Actor: "bob", IdempotencyKey: "di-create",
				})
				if err != nil && !IsNotFound(err) {
					errs <- fmt.Errorf("CreateManualIssueAIJob: %w", err)
				}
			}()
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if _, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
					Owner:                    "agent-di-race",
					Limit:                    5,
					LeaseDuration:            30 * time.Second,
					MaxInFlightPerOwner:      8,
					LeaseLostRetryDelay:      5 * time.Second,
					PrepareFailureRetryDelay: 5 * time.Second,
					SweepLimit:               DefaultIssueAISweepBatchSize,
				}); err != nil {
					errs <- fmt.Errorf("ClaimIssueAIJobs: %w", err)
				}
			}()
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
					JobID: pubJob.Job.ID, AttemptID: stPub.Attempt.ID,
					Owner: "agent-di", ClaimEpoch: claimPub.Claims[0].ClaimEpoch,
					Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"di-raced"}`),
				})
				if err != nil && !errors.Is(err, ErrIssueAIRetryableDeadlock) {
					errs <- fmt.Errorf("CompleteIssueAIAttempt: %w", err)
				}
			}()

			close(start)
			wg.Wait()
			close(errs)
			for callErr := range errs {
				t.Fatalf("round %d DeleteIssue race error: %v", round, callErr)
			}

			// Ensure any deadlocked issue delete finishes cleanly, then verify zero orphans.
			for _, doomedIssueID := range []int{issTarget, issClaim, issCreate} {
				if err := store.client.Issue.DeleteOneID(doomedIssueID).Exec(ctx); err != nil && !IsNotFound(err) {
					t.Fatalf("cleanup DeleteIssue %d: %v", doomedIssueID, err)
				}
			}
			if got := countTableRows(
				t,
				store,
				`SELECT COUNT(*) FROM issue_ai_jobs WHERE project_id = ?`,
				proj.ID,
			); got != 0 {
				t.Fatalf("round %d left %d orphan issue_ai_jobs after issue deletion", round, got)
			}
			if got := countTableRows(
				t,
				store,
				`SELECT COUNT(*) FROM issue_ai_attempts WHERE job_id = ?`,
				pubJob.Job.ID,
			); got != 0 {
				t.Fatalf("round %d left %d orphan issue_ai_attempts after issue deletion", round, got)
			}
			if got := countTableRows(
				t,
				store,
				`SELECT COUNT(*) FROM issues WHERE project_id = ? AND ai_analysis_job_id IS NOT NULL`,
				proj.ID,
			); got != 0 {
				t.Fatalf("round %d left %d issues pointing at deleted job", round, got)
			}
		}
	})
}

func TestIssueAIJobConcurrentClaimDisjointAndPerAgentCap(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "ConcClaim", "conc-claim")
		if err != nil {
			t.Fatal(err)
		}

		// 1. 4 concurrent Agents claiming from 12 ready jobs: every job claimed at most once.
		const totalJobs = 12
		for i := range totalJobs {
			iss := seedIssueForAITest(t, store, proj.ID, fmt.Sprintf("cc-%d", i), issue.StatusOpen, clock.Now())
			if _, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: fmt.Sprintf("cc-k-%d", i),
			}); err != nil {
				t.Fatal(err)
			}
		}
		const agents = 4
		start := make(chan struct{})
		claimedCh := make(chan []IssueAIJobClaim, agents)
		errs := make(chan error, agents)
		var wg sync.WaitGroup
		for a := range agents {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				res, callErr := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
					Owner:                    fmt.Sprintf("agent-%d", idx),
					Limit:                    4,
					LeaseDuration:            30 * time.Second,
					MaxInFlightPerOwner:      8,
					LeaseLostRetryDelay:      5 * time.Second,
					PrepareFailureRetryDelay: 5 * time.Second, SweepLimit: DefaultIssueAISweepBatchSize,
				})
				if callErr != nil {
					errs <- callErr
					return
				}
				claimedCh <- res.Claims
			}(a)
		}
		close(start)
		wg.Wait()
		close(claimedCh)
		close(errs)
		for callErr := range errs {
			t.Fatalf("concurrent claim error: %v", callErr)
		}
		seen := make(map[int]string, totalJobs)
		for batch := range claimedCh {
			for _, c := range batch {
				if prev, dup := seen[c.Job.ID]; dup {
					t.Fatalf("job %d claimed twice by %q and %q", c.Job.ID, prev, c.ClaimOwner)
				}
				seen[c.Job.ID] = c.ClaimOwner
			}
		}
		if len(seen) != totalJobs {
			t.Fatalf("claimed unique jobs = %d, want %d", len(seen), totalJobs)
		}

		// 2. Concurrent claims from the SAME owner cannot exceed MaxInFlightPerOwner.
		for i := range 8 {
			iss := seedIssueForAITest(t, store, proj.ID, fmt.Sprintf("cap-%d", i), issue.StatusOpen, clock.Now())
			if _, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: fmt.Sprintf("cap-k-%d", i),
			}); err != nil {
				t.Fatal(err)
			}
		}
		const sameOwnerCap = 3
		start2 := make(chan struct{})
		var totalSameOwner atomic.Int64
		errs2 := make(chan error, 4)
		var wg2 sync.WaitGroup
		for range 4 {
			wg2.Add(1)
			go func() {
				defer wg2.Done()
				<-start2
				res, callErr := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
					Owner:                    "same-agent",
					Limit:                    3,
					LeaseDuration:            30 * time.Second,
					MaxInFlightPerOwner:      sameOwnerCap,
					LeaseLostRetryDelay:      5 * time.Second,
					PrepareFailureRetryDelay: 5 * time.Second, SweepLimit: DefaultIssueAISweepBatchSize,
				})
				if callErr != nil {
					errs2 <- callErr
					return
				}
				totalSameOwner.Add(int64(len(res.Claims)))
			}()
		}
		close(start2)
		wg2.Wait()
		close(errs2)
		for callErr := range errs2 {
			t.Fatalf("concurrent same-owner claim error: %v", callErr)
		}
		if totalSameOwner.Load() != sameOwnerCap {
			t.Fatalf("same-owner total claimed = %d, want %d", totalSameOwner.Load(), sameOwnerCap)
		}
	})
}

func TestPostgresIssueAIDisableAndCreateDeterministicLockOrder(t *testing.T) {
	if os.Getenv("LO_TEST_PG") != "1" {
		t.Skip("set LO_TEST_PG=1 to run PostgreSQL metadata tests")
	}
	store := newPostgresTestStore(t)
	ctx := context.Background()
	clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	store.SetDatabaseClockForTest(clock.Now)
	t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

	enableGlobalAIForTest(t, store, 1, 24576)
	proj, err := store.CreateProject(ctx, "PGDisableLock", "pg-disable-lock")
	if err != nil {
		t.Fatal(err)
	}
	iss := seedIssueForAITest(t, store, proj.ID, "pg-dl-1", issue.StatusOpen, clock.Now())

	// Gate BEFORE INSERT on issue_ai_jobs: Create holds ai_settings FOR SHARE,
	// Disable must wait on ai_settings exclusive lock, and once Create commits,
	// Disable cancels the newly created job so 0 active jobs remain.
	const gateClassID int32 = 991102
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
		CREATE OR REPLACE FUNCTION test_ai_create_gate_fn() RETURNS trigger AS $$
		BEGIN
			PERFORM pg_advisory_lock(%d, %d);
			PERFORM pg_advisory_unlock(%d, %d);
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;
	`, gateClassID, gateObjID, gateClassID, gateObjID)); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer func() {
		unlockGate()
		cancel()
		_, _ = store.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS test_ai_create_gate ON issue_ai_jobs`)
		_, _ = store.db.ExecContext(ctx, `DROP FUNCTION IF EXISTS test_ai_create_gate_fn()`)
	}()
	if _, err := store.db.ExecContext(ctx, `
		CREATE TRIGGER test_ai_create_gate
		BEFORE INSERT ON issue_ai_jobs
		FOR EACH ROW EXECUTE FUNCTION test_ai_create_gate_fn()
	`); err != nil {
		t.Fatal(err)
	}

	createErrCh := make(chan error, 1)
	go func() {
		_, callErr := store.CreateManualIssueAIJob(runCtx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "pg-gate-1",
		})
		createErrCh <- callErr
	}()

	createPID := waitForPostgresLockWaiter(
		t, store.db, 10*time.Second,
		`SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND classid = $1 AND objid = $2 AND NOT granted LIMIT 1`,
		gateClassID, gateObjID,
	)

	disableErrCh := make(chan error, 1)
	go func() {
		_, callErr := store.DisableGlobalAIAndCancelIssueAIJobs(runCtx, "admin", IssueAITerminalReasonAIDisabled)
		disableErrCh <- callErr
	}()

	// Disable must block on ai_settings exclusive lock held by Create's FOR SHARE!
	waitForPostgresLockWaiter(
		t, store.db, 10*time.Second,
		`SELECT pid FROM pg_locks
		 WHERE pid <> $1 AND NOT granted AND $1 = ANY(pg_blocking_pids(pid))
		 LIMIT 1`,
		createPID,
	)

	unlockGate()
	if err := <-createErrCh; err != nil {
		t.Fatalf("CreateManualIssueAIJob failed: %v", err)
	}
	if err := <-disableErrCh; err != nil {
		t.Fatalf("DisableGlobalAIAndCancelIssueAIJobs failed: %v", err)
	}

	if active := countTableRows(
		t,
		store,
		`SELECT COUNT(*) FROM issue_ai_jobs WHERE status IN ('pending', 'running')`,
	); active != 0 {
		t.Fatalf("expected 0 active jobs after Create vs Disable serialization, got %d", active)
	}

	// Reverse ordering: Disable holds ai_settings exclusive lock first, Create
	// blocks on ai_settings FOR SHARE, and once Disable commits, Create sees
	// enabled=FALSE and creates nothing.
	enableGlobalAIForTest(t, store, 1, 24576)
	iss2 := seedIssueForAITest(t, store, proj.ID, "pg-dl-2", issue.StatusOpen, clock.Now())
	holderTx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holderTx.Rollback() }()
	var holderPID int
	if err := holderTx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	if _, err := holderTx.ExecContext(ctx, `UPDATE ai_settings SET enabled = FALSE WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CancelAllActiveIssueAIJobsTx(ctx, holderTx, IssueAITerminalReasonAIDisabled); err != nil {
		t.Fatal(err)
	}

	revResCh := make(chan CreateIssueAIJobResult, 1)
	revErrCh := make(chan error, 1)
	go func() {
		res, callErr := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss2, Actor: "alice", IdempotencyKey: "pg-gate-2",
		})
		revResCh <- res
		revErrCh <- callErr
	}()

	waitForPostgresLockWaiter(
		t, store.db, 10*time.Second,
		`SELECT pid FROM pg_locks
		 WHERE pid <> $1 AND NOT granted AND $1 = ANY(pg_blocking_pids(pid))
		 LIMIT 1`,
		holderPID,
	)
	if err := holderTx.Commit(); err != nil {
		t.Fatal(err)
	}
	revRes := <-revResCh
	revErr := <-revErrCh
	if revErr != nil || revRes.Outcome != IssueAICreateOutcomeDisabled {
		t.Fatalf("reverse Disable->Create = (%+v, %v), want Disabled", revRes, revErr)
	}
	if active := countTableRows(
		t,
		store,
		`SELECT COUNT(*) FROM issue_ai_jobs WHERE status IN ('pending', 'running')`,
	); active != 0 {
		t.Fatalf("expected 0 active jobs after reverse Disable->Create, got %d", active)
	}
}

func TestPostgresDeleteProjectRaceWithIssueAICreateAndPublish(t *testing.T) {
	if os.Getenv("LO_TEST_PG") != "1" {
		t.Skip("set LO_TEST_PG=1 to run PostgreSQL metadata tests")
	}

	t.Run("DeleteProject_vs_CreateManualIssueAIJob", func(t *testing.T) {
		store := newPostgresTestStore(t)
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "DPCreate", "dp-create")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "dp-cr-1", issue.StatusOpen, clock.Now())

		runPostgresDeleteProjectConcurrencyCase(
			t, store, "issue_ai_jobs", 11, proj.ID,
			func(ctx context.Context) error {
				_, callErr := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
					ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "dp-cr-k",
				})
				return callErr
			},
		)
		if got := countTableRows(
			t,
			store,
			`SELECT COUNT(*) FROM issue_ai_jobs WHERE project_id = ?`,
			proj.ID,
		); got != 0 {
			t.Fatalf("orphan issue_ai_jobs = %d, want 0", got)
		}
	})

	t.Run("DeleteProject_vs_CompleteIssueAIAttempt_Success", func(t *testing.T) {
		store := newPostgresTestStore(t)
		ctx := context.Background()
		clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		enableGlobalAIForTest(t, store, 1, 24576)
		proj, err := store.CreateProject(ctx, "DPComplete", "dp-complete")
		if err != nil {
			t.Fatal(err)
		}
		iss := seedIssueForAITest(t, store, proj.ID, "dp-comp-1", issue.StatusOpen, clock.Now())
		job, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "dp-comp-k",
		})
		if err != nil {
			t.Fatal(err)
		}
		claim, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-dp",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		st, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 job.Job.ID,
			Owner:                 "agent-dp",
			ClaimEpoch:            claim.Claims[0].ClaimEpoch,
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			Snapshot:              sampleSnapshotInputPtr(),
		})
		if err != nil {
			t.Fatal(err)
		}

		// Gate CompleteIssueAIAttempt after it has locked issue_ai_jobs(id) and
		// updated issue_ai_jobs, right before UPDATE issue_ai_attempts.
		// DeleteProject must serialize cleanly on issue_ai_jobs (via
		// lockProjectIssueAIJobsTx) with ZERO deadlock!
		const gateClassID int32 = 991104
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
			CREATE OR REPLACE FUNCTION test_dp_comp_gate_fn() RETURNS trigger AS $$
			BEGIN
				PERFORM pg_advisory_lock(%d, %d);
				PERFORM pg_advisory_unlock(%d, %d);
				RETURN NEW;
			END;
			$$ LANGUAGE plpgsql;
		`, gateClassID, gateObjID, gateClassID, gateObjID)); err != nil {
			t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer func() {
			unlockGate()
			cancel()
			_, _ = store.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS test_dp_comp_gate ON issue_ai_attempts`)
			_, _ = store.db.ExecContext(ctx, `DROP FUNCTION IF EXISTS test_dp_comp_gate_fn()`)
		}()
		if _, err := store.db.ExecContext(ctx, `
			CREATE TRIGGER test_dp_comp_gate
			BEFORE UPDATE ON issue_ai_attempts
			FOR EACH ROW EXECUTE FUNCTION test_dp_comp_gate_fn()
		`); err != nil {
			t.Fatal(err)
		}

		compErrCh := make(chan error, 1)
		go func() {
			_, callErr := store.CompleteIssueAIAttempt(runCtx, CompleteIssueAIAttemptInput{
				JobID: job.Job.ID, AttemptID: st.Attempt.ID,
				Owner: "agent-dp", ClaimEpoch: claim.Claims[0].ClaimEpoch,
				Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"dp-ok"}`),
			})
			compErrCh <- callErr
		}()

		compPID := waitForPostgresLockWaiter(
			t,
			store.db,
			10*time.Second,
			`SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND classid = $1 AND objid = $2 AND NOT granted LIMIT 1`,
			gateClassID,
			gateObjID,
		)

		delErrCh := make(chan error, 1)
		go func() {
			delErrCh <- store.DeleteProject(runCtx, proj.ID)
		}()

		waitForPostgresLockWaiter(
			t, store.db, 10*time.Second,
			`SELECT pid FROM pg_locks
			 WHERE pid <> $1 AND NOT granted AND $1 = ANY(pg_blocking_pids(pid))
			 LIMIT 1`,
			compPID,
		)

		unlockGate()
		if err := <-compErrCh; err != nil {
			t.Fatalf("CompleteIssueAIAttempt failed under DeleteProject: %v", err)
		}
		if err := <-delErrCh; err != nil {
			t.Fatalf("DeleteProject failed under CompleteIssueAIAttempt: %v", err)
		}
		if got := countTableRows(
			t,
			store,
			`SELECT COUNT(*) FROM issue_ai_jobs WHERE project_id = ?`,
			proj.ID,
		); got != 0 {
			t.Fatalf("orphan issue_ai_jobs = %d, want 0", got)
		}
		if got := countTableRows(
			t,
			store,
			`SELECT COUNT(*) FROM issue_ai_attempts WHERE job_id = ?`,
			job.Job.ID,
		); got != 0 {
			t.Fatalf("orphan issue_ai_attempts = %d, want 0", got)
		}
	})
}

func TestPostgresIssueAIPublishDeadlockWithIssueDelete(t *testing.T) {
	if os.Getenv("LO_TEST_PG") != "1" {
		t.Skip("set LO_TEST_PG=1 to run PostgreSQL metadata tests")
	}
	store := newPostgresTestStore(t)
	ctx := context.Background()
	clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	store.SetDatabaseClockForTest(clock.Now)
	t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

	enableGlobalAIForTest(t, store, 1, 24576)
	proj, err := store.CreateProject(ctx, "PGPubDeadlock", "pg-pub-deadlock")
	if err != nil {
		t.Fatal(err)
	}
	iss := seedIssueForAITest(t, store, proj.ID, "pg-pub-dl", issue.StatusOpen, clock.Now())
	job, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
		ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "pg-pub-dl-k",
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
		Owner:                    "agent-dl",
		Limit:                    1,
		LeaseDuration:            30 * time.Second,
		MaxInFlightPerOwner:      8,
		LeaseLostRetryDelay:      5 * time.Second,
		PrepareFailureRetryDelay: 5 * time.Second,
		SweepLimit:               DefaultIssueAISweepBatchSize,
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
		JobID:                 job.Job.ID,
		Owner:                 "agent-dl",
		ClaimEpoch:            claim.Claims[0].ClaimEpoch,
		Invocation:            sampleInvocationInput(),
		BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		Snapshot:              sampleSnapshotInputPtr(),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Deterministic AB-BA deadlock trigger:
	// Tx A (CompleteIssueAIAttempt) locks issue_ai_jobs(job.ID) and pauses in a
	// BEFORE UPDATE trigger on issue_ai_attempts right before UPDATE issues.
	// Tx B (DeleteIssue) locks issues(iss) and blocks on cascade delete of issue_ai_jobs(job.ID).
	// Releasing Tx A makes it attempt UPDATE issues(iss) -> PG raises SQLSTATE 40P01!
	const gateClassID int32 = 991103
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
		CREATE OR REPLACE FUNCTION test_ai_pub_gate_fn() RETURNS trigger AS $$
		BEGIN
			PERFORM pg_advisory_lock(%d, %d);
			PERFORM pg_advisory_unlock(%d, %d);
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;
	`, gateClassID, gateObjID, gateClassID, gateObjID)); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer func() {
		unlockGate()
		cancel()
		_, _ = store.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS test_ai_pub_gate ON issue_ai_attempts`)
		_, _ = store.db.ExecContext(ctx, `DROP FUNCTION IF EXISTS test_ai_pub_gate_fn()`)
	}()
	if _, err := store.db.ExecContext(ctx, `
		CREATE TRIGGER test_ai_pub_gate
		BEFORE UPDATE ON issue_ai_attempts
		FOR EACH ROW EXECUTE FUNCTION test_ai_pub_gate_fn()
	`); err != nil {
		t.Fatal(err)
	}

	pubErrCh := make(chan error, 1)
	go func() {
		_, callErr := store.CompleteIssueAIAttempt(runCtx, CompleteIssueAIAttemptInput{
			JobID: job.Job.ID, AttemptID: st.Attempt.ID,
			Owner: "agent-dl", ClaimEpoch: claim.Claims[0].ClaimEpoch,
			Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"dl"}`),
		})
		pubErrCh <- callErr
	}()

	pubPID := waitForPostgresLockWaiter(
		t, store.db, 10*time.Second,
		`SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND classid = $1 AND objid = $2 AND NOT granted LIMIT 1`,
		gateClassID, gateObjID,
	)

	delErrCh := make(chan error, 1)
	go func() {
		delErrCh <- store.client.Issue.DeleteOneID(iss).Exec(runCtx)
	}()

	// Wait until DeleteIssue has locked issues(iss) and is waiting on issue_ai_jobs locked by pubPID.
	waitForPostgresLockWaiter(
		t, store.db, 10*time.Second,
		`SELECT pid FROM pg_locks
		 WHERE pid <> $1 AND NOT granted AND $1 = ANY(pg_blocking_pids(pid))
		 LIMIT 1`,
		pubPID,
	)

	unlockGate()
	pubErr := <-pubErrCh
	delErr := <-delErrCh

	// PostgreSQL picks one victim for 40P01:
	// - If CompleteIssueAIAttempt was chosen as victim, it MUST return ErrIssueAIRetryableDeadlock
	//   and DeleteIssue succeeds; retrying CompleteIssueAIAttempt returns StaleEpoch.
	// - If DeleteIssue was chosen as victim, CompleteIssueAIAttempt succeeds and a retry of DeleteIssue succeeds.
	switch {
	case errors.Is(pubErr, ErrIssueAIRetryableDeadlock):
		if delErr != nil {
			t.Fatalf("expected DeleteIssue to commit when publish got deadlock, got %v", delErr)
		}
		retryRes, retryErr := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
			JobID: job.Job.ID, AttemptID: st.Attempt.ID,
			Owner: "agent-dl", ClaimEpoch: claim.Claims[0].ClaimEpoch,
			Kind: IssueAICompleteSuccess, Projection: json.RawMessage(`{"summary":"dl"}`),
		})
		if retryErr != nil || retryRes.Outcome != IssueAICompleteOutcomeStaleEpoch {
			t.Fatalf("retry after issue deletion = %+v err=%v, want StaleEpoch", retryRes, retryErr)
		}
	case pubErr == nil && isPostgresDeadlock(delErr):
		if err := store.client.Issue.DeleteOneID(iss).Exec(ctx); err != nil {
			t.Fatalf("retry DeleteIssue after deadlock: %v", err)
		}
	default:
		t.Fatalf("unexpected deadlock outcome: pubErr=%v delErr=%v", pubErr, delErr)
	}

	if got := countTableRows(t, store, `SELECT COUNT(*) FROM issue_ai_jobs WHERE id = ?`, job.Job.ID); got != 0 {
		t.Fatalf("leftover job rows = %d, want 0", got)
	}
	if got := countTableRows(t, store, `SELECT COUNT(*) FROM issues WHERE id = ?`, iss); got != 0 {
		t.Fatalf("leftover issue rows = %d, want 0", got)
	}
}

func TestIssueAIJobSettlingWindow(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := t.Context()
		start := time.Date(2026, 12, 20, 23, 59, 59, 987000000, time.UTC)
		clock := newTestAtomicClock(start)
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })
		enableGlobalAIForTest(t, store, 1, 24576)
		project, err := store.CreateProject(ctx, "Settling", "settling")
		if err != nil {
			t.Fatal(err)
		}
		configureProjectAIForTest(t, store, project.ID, true, 1, false)
		automaticID := seedIssueForAITest(t, store, project.ID, "automatic", issue.StatusOpen, start)
		manualID := seedIssueForAITest(t, store, project.ID, "manual", issue.StatusOpen, start)
		auto, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: project.ID, IssueID: automaticID, LifecycleEventID: 1,
		})
		if err != nil || auto.Outcome != IssueAICreateOutcomeCreated {
			t.Fatalf("automatic creation = %+v, err=%v", auto, err)
		}
		ready := start.Add(10 * time.Second)
		if !auto.Job.CreatedAt.Equal(start) || !auto.Job.UpdatedAt.Equal(start) ||
			!auto.Job.EligibleAt.Equal(ready) || !auto.Job.ContextCutoffAt.Equal(ready) {
			t.Fatalf("automatic job at %v should settle at %v, got %+v", start, ready, auto.Job)
		}
		manual, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: project.ID, IssueID: manualID, Actor: "alice", IdempotencyKey: "immediate",
		})
		if err != nil || manual.Outcome != IssueAICreateOutcomeCreated || !manual.Job.CreatedAt.Equal(start) ||
			!manual.Job.EligibleAt.Equal(start) || !manual.Job.ContextCutoffAt.Equal(start) {
			t.Fatalf("manual job should be ready at %v, got %+v, err=%v", start, manual, err)
		}
		claim := ClaimIssueAIJobsInput{
			Owner: "agent", Limit: 2, LeaseDuration: time.Minute, MaxInFlightPerOwner: 8,
			LeaseLostRetryDelay: time.Second, PrepareFailureRetryDelay: time.Second, SweepLimit: 10,
		}
		got, err := store.ClaimIssueAIJobs(ctx, claim)
		if err != nil || len(got.Claims) != 1 || got.Claims[0].Job.ID != manual.Job.ID {
			t.Fatalf("at creation want only manual job, got %+v, err=%v", got, err)
		}
		clock.Advance(9 * time.Second)
		merged, err := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: project.ID, IssueID: automaticID, Actor: "alice", IdempotencyKey: "merge",
		})
		if err != nil || merged.Outcome != IssueAICreateOutcomeCoalesced || !merged.Coalesced ||
			merged.Job.ID != auto.Job.ID || merged.Job.Trigger != IssueAIJobTriggerAutomatic ||
			merged.Job.Status != IssueAIJobStatusPending || !merged.Job.EligibleAt.Equal(ready) ||
			!merged.Job.ContextCutoffAt.Equal(ready) {
			t.Fatalf("manual request should preserve settling job, got %+v, err=%v", merged, err)
		}
		got, err = store.ClaimIssueAIJobs(ctx, claim)
		if err != nil || len(got.Claims) != 0 {
			t.Fatalf("at +9s want no claims, got %+v, err=%v", got, err)
		}
		clock.Advance(time.Second)
		got, err = store.ClaimIssueAIJobs(ctx, claim)
		if err != nil || len(got.Claims) != 1 || got.Claims[0].Job.ID != auto.Job.ID ||
			!got.Claims[0].Job.ContextCutoffAt.Equal(ready) || !got.Claims[0].Job.EligibleAt.Equal(ready) {
			t.Fatalf("at +10s want automatic job, got %+v, err=%v", got, err)
		}
	})
}

func TestIssueAIJobAutomaticDailyLimitAndPendingExpiry(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := t.Context()
		enableGlobalAIForTest(t, store, 1, 24576)
		project, err := store.CreateProject(ctx, "Automatic windows", "automatic-windows")
		if err != nil {
			t.Fatal(err)
		}
		configureProjectAIForTest(t, store, project.ID, true, 1, false)
		first := seedIssueForAITest(t, store, project.ID, "first", issue.StatusOpen, time.Now().UTC())
		second := seedIssueForAITest(t, store, project.ID, "second", issue.StatusOpen, time.Now().UTC())

		// Use the native database clock first. The test clock would truncate
		// PostgreSQL's microseconds to milliseconds.
		created, err := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: project.ID, IssueID: first, LifecycleEventID: 1,
		})
		if err != nil || created.Outcome != IssueAICreateOutcomeCreated {
			t.Fatalf("first automatic job = %+v, err=%v", created, err)
		}
		job := created.Job
		ready := job.CreatedAt.Add(10 * time.Second)
		if !job.EligibleAt.Equal(ready) || !job.ContextCutoffAt.Equal(ready) || !job.UpdatedAt.Equal(job.CreatedAt) {
			t.Fatalf("expected both timestamps to equal %v, got %+v", ready, job)
		}

		// The daily slot reopens while the first job is still within its
		// 24-hour wait for an agent. Straddle creation time by one clock tick.
		day := job.CreatedAt.Add(24 * time.Hour)
		clock := newTestAtomicClock(day.Add(-time.Millisecond))
		store.SetDatabaseClockForTest(clock.Now)
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })
		next := CreateAutomaticIssueAIJobInput{ProjectID: project.ID, IssueID: second, LifecycleEventID: 2}
		if result, err := store.CreateAutomaticIssueAIJob(ctx, next); err != nil ||
			result.Outcome != IssueAICreateOutcomeDailyLimitReached {
			t.Fatalf("expected daily limit just before 24h, got %+v, err=%v", result, err)
		}
		clock.Set(day.Add(time.Millisecond))
		if result, err := store.CreateAutomaticIssueAIJob(ctx, next); err != nil ||
			result.Outcome != IssueAICreateOutcomeCreated {
			t.Fatalf("expected free daily slot just after 24h, got %+v, err=%v", result, err)
		}
		sweep := SweepIssueAIJobsInput{
			BatchSize: 10, LeaseLostRetryDelay: time.Second, PrepareFailureRetryDelay: time.Second,
		}
		clock.Set(day.Add(9 * time.Second))
		if result, err := store.SweepIssueAIJobs(ctx, sweep); err != nil || result.PendingExpiredCancelled != 0 {
			t.Fatalf("premature cancellation at 24h+9s: %+v, err=%v", result, err)
		}
		if got, err := store.GetIssueAIJob(ctx, job.ID); err != nil || got.Status != IssueAIJobStatusPending {
			t.Fatalf("expected pending job at 24h+9s, got %+v, err=%v", got, err)
		}
		clock.Set(ready.Add(24*time.Hour + time.Millisecond))
		if result, err := store.SweepIssueAIJobs(ctx, sweep); err != nil || result.PendingExpiredCancelled != 1 {
			t.Fatalf("expected one expired job, got %+v, err=%v", result, err)
		}
		if got, err := store.GetIssueAIJob(ctx, job.ID); err != nil || got.Status != IssueAIJobStatusCancelled ||
			got.TerminalReason == nil || *got.TerminalReason != IssueAITerminalReasonAgentUnavailable {
			t.Fatalf("expected agent_unavailable after 24h of eligibility, got %+v, err=%v", got, err)
		}
	})
}

func TestIssueAIJobWaitingForAgent(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *Store) {
		ctx := t.Context()
		clock := newTestAtomicClock(time.Date(2035, 1, 2, 3, 4, 5, 123000000, time.UTC))
		s.SetDatabaseClockForTest(clock.Now)
		enableGlobalAIForTest(t, s, 1, 24576)
		p, err := s.CreateProject(ctx, "Waiting", "waiting")
		if err != nil {
			t.Fatal(err)
		}
		configureProjectAIForTest(t, s, p.ID, true, 1, false)
		issueID := seedIssueForAITest(t, s, p.ID, "waiting", issue.StatusOpen, clock.Now())
		result, err := s.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
			ProjectID: p.ID, IssueID: issueID, LifecycleEventID: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		id := result.Job.ID
		check := func(jobID int, want bool) {
			t.Helper()
			if got, err := s.IsIssueAIJobWaitingForAgent(ctx, jobID); err != nil || got != want {
				t.Fatalf("job %d at %s: waiting=%v, want %v, err=%v", jobID, clock.Now(), got, want, err)
			}
		}
		for _, bad := range []int{0, -1} {
			if _, err := s.IsIssueAIJobWaitingForAgent(ctx, bad); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("job %d: %v", bad, err)
			}
		}
		check(id+1, false)
		check(1<<40, false)
		clock.Advance(10*time.Second - time.Millisecond)
		check(id, false)
		clock.Advance(time.Millisecond)
		check(id, true)
		for _, fields := range []string{
			"status = 'running', claim_owner = 'one', claim_epoch = 1, lease_until = eligible_at",
			"status = 'succeeded', claim_owner = NULL, lease_until = NULL, finished_at = eligible_at",
			"status = 'failed', terminal_reason = 'failure'",
			"status = 'cancelled', terminal_reason = 'cancelled'",
		} {
			if _, err := s.db.ExecContext(
				ctx,
				bind(s.dialect, "UPDATE issue_ai_jobs SET "+fields+" WHERE id = ?"),
				id,
			); err != nil {
				t.Fatal(err)
			}
			check(id, false)
		}
		manual, err := s.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: p.ID, IssueID: issueID, Actor: "alice", IdempotencyKey: "manual",
		})
		if err != nil {
			t.Fatal(err)
		}
		id = manual.Job.ID
		_, err = s.RegisterOrHeartbeatAIAgent(ctx, RegisterAIAgentInput{
			InstanceID:      "one",
			Name:            "agent",
			Mode:            AIAgentModeEmbedded,
			Version:         "1",
			ProtocolVersion: "v1",
			Concurrency:     1,
		})
		if err != nil {
			t.Fatal(err)
		}
		clock.Advance(90 * time.Second)
		check(id, false)
		clock.Advance(time.Second)
		check(id, true)
	})
}
