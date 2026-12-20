package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/db/ent/issue"
	"github.com/jackc/pgx/v5/pgconn"
)

// dumpIssueAIQueryRows formats every column of every row returned by query so
// before/after comparisons prove rows are byte-for-byte unchanged.
func dumpIssueAIQueryRows(t *testing.T, store *Store, query string, args ...any) string {
	t.Helper()
	rows, err := store.db.QueryContext(context.Background(), bind(store.dialect, query), args...)
	if err != nil {
		t.Fatalf("dump query %q: %v", query, err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("dump columns %q: %v", query, err)
	}
	var sb strings.Builder
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if scanErr := rows.Scan(ptrs...); scanErr != nil {
			t.Fatalf("dump scan %q: %v", query, scanErr)
		}
		for i, col := range cols {
			if i > 0 {
				sb.WriteByte('|')
			}
			sb.WriteString(col)
			sb.WriteByte('=')
			switch v := vals[i].(type) {
			case nil:
				sb.WriteString("<nil>")
			case []byte:
				fmt.Fprintf(&sb, "%q", string(v))
			case string:
				fmt.Fprintf(&sb, "%q", v)
			case time.Time:
				sb.WriteString(v.UTC().Format(time.RFC3339Nano))
			default:
				fmt.Fprintf(&sb, "%T(%v)", v, v)
			}
		}
		sb.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("dump rows err %q: %v", query, err)
	}
	return sb.String()
}

func dumpIssueAIJobFullState(t *testing.T, store *Store, jobID int) string {
	t.Helper()
	var sb strings.Builder
	sb.WriteString("==issue_ai_jobs==\n")
	sb.WriteString(dumpIssueAIQueryRows(t, store, `SELECT * FROM issue_ai_jobs WHERE id = ? ORDER BY id ASC`, jobID))
	sb.WriteString("==issue_ai_attempts==\n")
	sb.WriteString(
		dumpIssueAIQueryRows(t, store, `SELECT * FROM issue_ai_attempts WHERE job_id = ? ORDER BY id ASC`, jobID),
	)
	sb.WriteString("==issue_ai_context_snapshots==\n")
	sb.WriteString(
		dumpIssueAIQueryRows(
			t,
			store,
			`SELECT * FROM issue_ai_context_snapshots WHERE job_id = ? ORDER BY id ASC`,
			jobID,
		),
	)
	return sb.String()
}

func dumpAllIssueAITablesForPGTest(t *testing.T, store *Store) string {
	t.Helper()
	tables := []string{
		"ai_settings",
		"issues",
		"issue_ai_jobs",
		"issue_ai_job_requests",
		"issue_ai_context_snapshots",
		"issue_ai_attempts",
		"issue_ai_attempt_events",
	}
	var sb strings.Builder
	for _, tbl := range tables {
		sb.WriteString("==")
		sb.WriteString(tbl)
		sb.WriteString("==\n")
		sb.WriteString(dumpIssueAIQueryRows(t, store, `SELECT * FROM `+tbl+` ORDER BY id ASC`))
	}
	return sb.String()
}

func assertSingleIssueAIWarn(
	t *testing.T,
	handler *capturingLogHandler,
	wantJobID int,
	wantOwner string,
	wantEpoch int64,
) {
	t.Helper()
	var warns []capturedLogRecord
	for _, rec := range handler.snapshot() {
		if rec.Level == slog.LevelWarn {
			warns = append(warns, rec)
		}
	}
	if len(warns) != 1 {
		t.Fatalf("expected exactly 1 Warn log, got %d: %+v", len(warns), warns)
	}
	w := warns[0]
	if fmt.Sprint(w.Attrs["job_id"]) != fmt.Sprint(wantJobID) ||
		fmt.Sprint(w.Attrs["owner"]) != wantOwner ||
		fmt.Sprint(w.Attrs["claim_epoch"]) != fmt.Sprint(wantEpoch) {
		t.Fatalf(
			"Warn attrs = %+v, want job_id=%d owner=%q claim_epoch=%d",
			w.Attrs,
			wantJobID,
			wantOwner,
			wantEpoch,
		)
	}
}

func makeSnapshotInput(contextText, digest string) IssueAIContextSnapshotInput {
	return IssueAIContextSnapshotInput{
		ContextText:      contextText,
		Digest:           digest,
		OmissionManifest: json.RawMessage(`{"events":{"candidates":1,"included":1,"omitted":0}}`),
		ContextBytes:     len(contextText),
	}
}

func makeInvocationForContext(contextText string) IssueAIAttemptInvocationInput {
	inv := sampleInvocationInput()
	inv.Messages = json.RawMessage(fmt.Sprintf(`[{"role":"user","content":%q}]`, contextText))
	return inv
}

// --- Round-3 Item 1: StartIssueAIAttempt rejects mismatched context snapshots ---

func TestIssueAIJobStartAttemptSnapshotMismatchRejected(t *testing.T) {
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
		proj, err := store.CreateProject(ctx, "SnapMismatch", "snap-mismatch")
		if err != nil {
			t.Fatal(err)
		}

		claimJob := func(t *testing.T, owner string, wantJobID int) IssueAIJobClaim {
			t.Helper()
			cl, clErr := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
				Owner:                    owner,
				Limit:                    10,
				LeaseDuration:            30 * time.Second,
				MaxInFlightPerOwner:      8,
				LeaseLostRetryDelay:      5 * time.Second,
				PrepareFailureRetryDelay: 5 * time.Second,
				SweepLimit:               DefaultIssueAISweepBatchSize,
			})
			if clErr != nil {
				t.Fatalf("claim: %v", clErr)
			}
			for _, c := range cl.Claims {
				if c.Job.ID == wantJobID {
					return c
				}
			}
			t.Fatalf("job %d not claimed in %+v", wantJobID, cl.Claims)
			return IssueAIJobClaim{}
		}

		snapA := makeSnapshotInput("CONTEXT-A", "digest-a")
		snapB := makeSnapshotInput("CONTEXT-B", "digest-b")
		invA := makeInvocationForContext("CONTEXT-A")
		invB := makeInvocationForContext("CONTEXT-B")

		t.Run("reproduction_retry_mismatch_rejected_then_nil_and_identical_succeed", func(t *testing.T) {
			runRepro := func(t *testing.T, suffix string, recoverySnap *IssueAIContextSnapshotInput) {
				t.Helper()
				iss := seedIssueForAITest(t, store, proj.ID, "repro-"+suffix, issue.StatusOpen, clock.Now())
				cr, crErr := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
					ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "repro-k-" + suffix,
				})
				if crErr != nil {
					t.Fatal(crErr)
				}
				owner := "agent-repro-" + suffix
				c1 := claimJob(t, owner, cr.Job.ID)

				// Attempt 1 starts with snapshot A and messages built from A.
				st1, stErr := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
					JobID:                 cr.Job.ID,
					Owner:                 owner,
					ClaimEpoch:            c1.ClaimEpoch,
					Snapshot:              &snapA,
					Invocation:            invA,
					BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
				})
				if stErr != nil || st1.Outcome != IssueAIStartAttemptStarted || st1.Snapshot == nil ||
					st1.Snapshot.ContextText != "CONTEXT-A" || st1.Snapshot.Digest != "digest-a" {
					t.Fatalf("attempt 1 start = (%+v, %v)", st1, stErr)
				}

				// Complete attempt 1 with a retryable failure and claim again in epoch 2.
				if comp, cErr := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
					JobID:          cr.Job.ID,
					AttemptID:      st1.Attempt.ID,
					Owner:          owner,
					ClaimEpoch:     c1.ClaimEpoch,
					Kind:           IssueAICompleteRetryableFailure,
					ErrorClass:     "upstream_timeout",
					RetryDelay:     time.Second,
					TerminalReason: "upstream_timeout",
				}); cErr != nil || !comp.Requeued {
					t.Fatalf("complete retryable = (%+v, %v)", comp, cErr)
				}
				clock.Advance(2 * time.Second)
				c2 := claimJob(t, owner, cr.Job.ID)

				// Dump job, attempts, and snapshot before the mismatched start.
				before := dumpIssueAIJobFullState(t, store, cr.Job.ID)
				handler.reset()

				// Start attempt 2 with mismatched snapshot B and messages built from B -> rejected.
				resMismatch, mErr := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
					JobID:                 cr.Job.ID,
					Owner:                 owner,
					ClaimEpoch:            c2.ClaimEpoch,
					Snapshot:              &snapB,
					Invocation:            invB,
					BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
				})
				if !errors.Is(mErr, ErrIssueAIContextSnapshotMismatch) {
					t.Fatalf(
						"mismatched retry start = (%+v, %v), want ErrIssueAIContextSnapshotMismatch",
						resMismatch,
						mErr,
					)
				}
				if errors.Is(mErr, ErrIssueAIInvalidInput) {
					t.Fatalf("ErrIssueAIContextSnapshotMismatch must be distinct from ErrIssueAIInvalidInput: %v", mErr)
				}
				if resMismatch.Outcome != "" {
					t.Fatalf("expected empty outcome on mismatch error, got %q", resMismatch.Outcome)
				}

				// Job row, attempts, and snapshot must be byte-for-byte unchanged.
				after := dumpIssueAIJobFullState(t, store, cr.Job.ID)
				if after != before {
					t.Fatalf(
						"state mutated on snapshot mismatch:\n--- before ---\n%s\n--- after ---\n%s",
						before,
						after,
					)
				}
				assertSingleIssueAIWarn(t, handler, cr.Job.ID, owner, c2.ClaimEpoch)

				// Following start with Snapshot: nil (or identical snapshot A) succeeds and returns snapshot A.
				handler.reset()
				st2, st2Err := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
					JobID:                 cr.Job.ID,
					Owner:                 owner,
					ClaimEpoch:            c2.ClaimEpoch,
					Snapshot:              recoverySnap,
					Invocation:            invA,
					BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
				})
				if st2Err != nil || st2.Outcome != IssueAIStartAttemptStarted || st2.Snapshot == nil ||
					st2.Snapshot.ContextText != "CONTEXT-A" || st2.Snapshot.Digest != "digest-a" ||
					st2.Job.AttemptsUsed != 2 || st2.Attempt.Seq != 2 {
					t.Fatalf("recovery start (%v) = (%+v, %v), want started with snapshot A", recoverySnap, st2, st2Err)
				}
				if _, cErr := store.CancelIssueAIJob(
					ctx,
					proj.ID,
					cr.Job.ID,
					IssueAITerminalReasonUserCancelled,
				); cErr != nil {
					t.Fatal(cErr)
				}
			}

			runRepro(t, "nil", nil)
			identA := makeSnapshotInput("CONTEXT-A", "digest-a")
			runRepro(t, "identical", &identA)
		})

		t.Run("save_A_then_start_with_B_rejected_unchanged", func(t *testing.T) {
			iss := seedIssueForAITest(t, store, proj.ID, "save-then-start", issue.StatusOpen, clock.Now())
			cr, crErr := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "save-then-start-k",
			})
			if crErr != nil {
				t.Fatal(crErr)
			}
			c := claimJob(t, "agent-sts", cr.Job.ID)

			if sv, svErr := store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
				JobID: cr.Job.ID, Owner: "agent-sts", ClaimEpoch: c.ClaimEpoch, Snapshot: snapA,
			}); svErr != nil || sv.Outcome != IssueAIFenceOutcomeOK || !sv.Created {
				t.Fatalf("save A = (%+v, %v)", sv, svErr)
			}

			before := dumpIssueAIJobFullState(t, store, cr.Job.ID)
			handler.reset()

			res, stErr := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID:                 cr.Job.ID,
				Owner:                 "agent-sts",
				ClaimEpoch:            c.ClaimEpoch,
				Snapshot:              &snapB,
				Invocation:            invB,
				BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			})
			if !errors.Is(stErr, ErrIssueAIContextSnapshotMismatch) || errors.Is(stErr, ErrIssueAIInvalidInput) ||
				res.Outcome != "" {
				t.Fatalf("save A then start B = (%+v, %v), want ErrIssueAIContextSnapshotMismatch", res, stErr)
			}
			if after := dumpIssueAIJobFullState(t, store, cr.Job.ID); after != before {
				t.Fatalf(
					"state mutated on save-A-start-B mismatch:\n--- before ---\n%s\n--- after ---\n%s",
					before,
					after,
				)
			}
			assertSingleIssueAIWarn(t, handler, cr.Job.ID, "agent-sts", c.ClaimEpoch)

			if _, cErr := store.CancelIssueAIJob(
				ctx,
				proj.ID,
				cr.Job.ID,
				IssueAITerminalReasonUserCancelled,
			); cErr != nil {
				t.Fatal(cErr)
			}
		})

		t.Run("differing_digest_only_or_context_only_rejected_identical_accepted", func(t *testing.T) {
			iss := seedIssueForAITest(t, store, proj.ID, "field-cmp", issue.StatusOpen, clock.Now())
			cr, crErr := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "field-cmp-k",
			})
			if crErr != nil {
				t.Fatal(crErr)
			}
			c := claimJob(t, "agent-fc", cr.Job.ID)

			if sv, svErr := store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
				JobID: cr.Job.ID, Owner: "agent-fc", ClaimEpoch: c.ClaimEpoch, Snapshot: snapA,
			}); svErr != nil || sv.Outcome != IssueAIFenceOutcomeOK || !sv.Created {
				t.Fatalf("save A = (%+v, %v)", sv, svErr)
			}

			before := dumpIssueAIJobFullState(t, store, cr.Job.ID)

			// Differing ONLY in digest.
			diffDigest := makeSnapshotInput("CONTEXT-A", "digest-different")
			handler.reset()
			if res, stErr := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID:                 cr.Job.ID,
				Owner:                 "agent-fc",
				ClaimEpoch:            c.ClaimEpoch,
				Snapshot:              &diffDigest,
				Invocation:            invA,
				BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			}); !errors.Is(stErr, ErrIssueAIContextSnapshotMismatch) || res.Outcome != "" {
				t.Fatalf("digest-only mismatch = (%+v, %v), want ErrIssueAIContextSnapshotMismatch", res, stErr)
			}
			if after := dumpIssueAIJobFullState(t, store, cr.Job.ID); after != before {
				t.Fatalf("state mutated on digest-only mismatch")
			}
			assertSingleIssueAIWarn(t, handler, cr.Job.ID, "agent-fc", c.ClaimEpoch)

			// Differing ONLY in context_text.
			diffContext := makeSnapshotInput("CONTEXT-DIFFERENT", "digest-a")
			handler.reset()
			if res, stErr := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID:                 cr.Job.ID,
				Owner:                 "agent-fc",
				ClaimEpoch:            c.ClaimEpoch,
				Snapshot:              &diffContext,
				Invocation:            invB,
				BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			}); !errors.Is(stErr, ErrIssueAIContextSnapshotMismatch) || res.Outcome != "" {
				t.Fatalf("context-only mismatch = (%+v, %v), want ErrIssueAIContextSnapshotMismatch", res, stErr)
			}
			if after := dumpIssueAIJobFullState(t, store, cr.Job.ID); after != before {
				t.Fatalf("state mutated on context-only mismatch")
			}
			assertSingleIssueAIWarn(t, handler, cr.Job.ID, "agent-fc", c.ClaimEpoch)

			// Identical context_text and digest -> accepted.
			sameA := makeSnapshotInput("CONTEXT-A", "digest-a")
			handler.reset()
			st, stErr := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID:                 cr.Job.ID,
				Owner:                 "agent-fc",
				ClaimEpoch:            c.ClaimEpoch,
				Snapshot:              &sameA,
				Invocation:            invA,
				BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			})
			if stErr != nil || st.Outcome != IssueAIStartAttemptStarted || st.Snapshot == nil ||
				st.Snapshot.ContextText != "CONTEXT-A" || st.Snapshot.Digest != "digest-a" {
				t.Fatalf("identical snapshot start = (%+v, %v), want started with snapshot A", st, stErr)
			}
			for _, rec := range handler.snapshot() {
				if rec.Level == slog.LevelWarn {
					t.Fatalf("unexpected Warn on identical snapshot start: %+v", rec)
				}
			}

			if _, cErr := store.CancelIssueAIJob(
				ctx,
				proj.ID,
				cr.Job.ID,
				IssueAITerminalReasonUserCancelled,
			); cErr != nil {
				t.Fatal(cErr)
			}
		})

		// Same-epoch idempotent replay with a different snapshot MUST still return
		// the existing attempt unchanged (replay check precedes snapshot check).
		t.Run("same_epoch_replay_with_different_snapshot_returns_existing_attempt_unchanged", func(t *testing.T) {
			iss := seedIssueForAITest(t, store, proj.ID, "replay-diff-snap", issue.StatusOpen, clock.Now())
			cr, crErr := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: "replay-diff-snap-k",
			})
			if crErr != nil {
				t.Fatal(crErr)
			}
			c := claimJob(t, "agent-rep", cr.Job.ID)

			st1, stErr := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID:                 cr.Job.ID,
				Owner:                 "agent-rep",
				ClaimEpoch:            c.ClaimEpoch,
				Snapshot:              &snapA,
				Invocation:            invA,
				BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			})
			if stErr != nil || st1.Outcome != IssueAIStartAttemptStarted {
				t.Fatalf("initial start = (%+v, %v)", st1, stErr)
			}

			before := dumpIssueAIJobFullState(t, store, cr.Job.ID)
			handler.reset()

			// Replay in the SAME epoch passing a DIFFERENT snapshot B and DIFFERENT messages B.
			replayed, repErr := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
				JobID:                 cr.Job.ID,
				Owner:                 "agent-rep",
				ClaimEpoch:            c.ClaimEpoch,
				Snapshot:              &snapB,
				Invocation:            invB,
				BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
			})
			if repErr != nil || replayed.Outcome != IssueAIStartAttemptReplayed {
				t.Fatalf("same-epoch replay with different snapshot = (%+v, %v), want replayed", replayed, repErr)
			}
			if replayed.Attempt.ID != st1.Attempt.ID ||
				replayed.Job.AttemptsUsed != 1 ||
				replayed.Snapshot == nil ||
				replayed.Snapshot.ContextText != "CONTEXT-A" ||
				replayed.Snapshot.Digest != "digest-a" {
				t.Fatalf("replayed result drifted: %+v vs initial %+v", replayed, st1)
			}
			if after := dumpIssueAIJobFullState(t, store, cr.Job.ID); after != before {
				t.Fatalf("state mutated on same-epoch replay:\n--- before ---\n%s\n--- after ---\n%s", before, after)
			}
			for _, rec := range handler.snapshot() {
				if rec.Level == slog.LevelWarn {
					t.Fatalf("unexpected Warn on same-epoch replay: %+v", rec)
				}
			}

			if _, cErr := store.CancelIssueAIJob(
				ctx,
				proj.ID,
				cr.Job.ID,
				IssueAITerminalReasonUserCancelled,
			); cErr != nil {
				t.Fatal(cErr)
			}
		})
	})
}

// --- Round-3 Item 2: Every PostgreSQL write operation passes through wrapIssueAIDeadlockErr ---

func TestPostgresIssueAIAllWriteOperationsWrapDeadlock(t *testing.T) {
	if os.Getenv("LO_TEST_PG") != "1" {
		t.Skip("set LO_TEST_PG=1 to run PostgreSQL metadata tests")
	}

	store := newPostgresTestStore(t)
	ctx := context.Background()
	clock := newTestAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	store.SetDatabaseClockForTest(clock.Now)
	t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

	handler := &capturingLogHandler{}
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	proj, err := store.CreateProject(ctx, "DeadlockMatrix", "deadlock-matrix")
	if err != nil {
		t.Fatal(err)
	}
	configureProjectAIForTest(t, store, proj.ID, true, 100, true)

	// installErrorTrigger installs a deterministic BEFORE trigger on table/event
	// that raises sqlState and ensures cleanup via t.Cleanup.
	installErrorTrigger := func(t *testing.T, table, event, sqlState string) func() {
		t.Helper()
		const trigName = "test_r3_inject_pg_err_trig"
		const fnName = "test_r3_inject_pg_err_fn"
		drop := func() {
			_, _ = store.db.ExecContext(ctx, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON %s`, trigName, table))
			_, _ = store.db.ExecContext(ctx, fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, fnName))
		}
		t.Cleanup(drop)
		drop()
		if _, err := store.db.ExecContext(ctx, fmt.Sprintf(`
			CREATE OR REPLACE FUNCTION %s() RETURNS trigger AS $$
			BEGIN
				RAISE EXCEPTION 'injected pg error %s' USING ERRCODE = '%s';
			END;
			$$ LANGUAGE plpgsql;
		`, fnName, sqlState, sqlState)); err != nil {
			t.Fatalf("create trigger function: %v", err)
		}
		if _, err := store.db.ExecContext(ctx, fmt.Sprintf(`
			CREATE TRIGGER %s
			BEFORE %s ON %s
			FOR EACH ROW EXECUTE FUNCTION %s();
		`, trigName, event, table, fnName)); err != nil {
			t.Fatalf("create trigger on %s (%s): %v", table, event, err)
		}
		return drop
	}

	resetState := func(t *testing.T) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, `DELETE FROM issue_ai_jobs`); err != nil {
			t.Fatalf("clean issue_ai_jobs: %v", err)
		}
		enableGlobalAIForTest(t, store, 2, 24576)
	}

	nextSeq := 0
	newIssue := func(t *testing.T, label string) int {
		t.Helper()
		nextSeq++
		return seedIssueForAITest(
			t,
			store,
			proj.ID,
			fmt.Sprintf("dl-%s-%d", label, nextSeq),
			issue.StatusOpen,
			clock.Now(),
		)
	}

	createAndClaim := func(t *testing.T, label string, auto bool) (int, int, IssueAIJobClaim) {
		t.Helper()
		iss := newIssue(t, label)
		var jobID int
		if auto {
			nextSeq++
			cr, crErr := store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss, LifecycleEventID: 10000 + nextSeq,
			})
			if crErr != nil || cr.Outcome != IssueAICreateOutcomeCreated {
				t.Fatalf("setup create auto job: (%+v, %v)", cr, crErr)
			}
			jobID = cr.Job.ID
		} else {
			nextSeq++
			cr, crErr := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
				ProjectID: proj.ID, IssueID: iss, Actor: "alice",
				IdempotencyKey: fmt.Sprintf("dl-setup-%s-%d", label, nextSeq),
			})
			if crErr != nil || cr.Outcome != IssueAICreateOutcomeCreated {
				t.Fatalf("setup create manual job: (%+v, %v)", cr, crErr)
			}
			jobID = cr.Job.ID
		}
		cl, clErr := store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
			Owner:                    "agent-dl",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      5 * time.Second,
			PrepareFailureRetryDelay: 5 * time.Second,
			SweepLimit:               DefaultIssueAISweepBatchSize,
		})
		if clErr != nil || len(cl.Claims) != 1 || cl.Claims[0].Job.ID != jobID {
			t.Fatalf("setup claim: (%+v, %v)", cl, clErr)
		}
		return iss, jobID, cl.Claims[0]
	}

	startRunningAttempt := func(t *testing.T, jobID int, epoch int64) int {
		t.Helper()
		st, stErr := store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
			JobID:                 jobID,
			Owner:                 "agent-dl",
			ClaimEpoch:            epoch,
			Snapshot:              sampleSnapshotInputPtr(),
			Invocation:            sampleInvocationInput(),
			BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
		})
		if stErr != nil || st.Outcome != IssueAIStartAttemptStarted {
			t.Fatalf("setup start attempt: (%+v, %v)", st, stErr)
		}
		return st.Attempt.ID
	}

	type opFixture struct {
		wantJobID int
		call      func() (any, error)
		verifyOK  func(t *testing.T, res any)
	}

	type opRow struct {
		name         string
		expectedOp   string
		triggerTable string
		triggerEvent string
		arrange      func(t *testing.T) opFixture
	}

	rows := []opRow{
		{
			name:         "CreateAutomaticIssueAIJob",
			expectedOp:   "CreateAutomaticIssueAIJob",
			triggerTable: "issue_ai_jobs",
			triggerEvent: "INSERT",
			arrange: func(t *testing.T) opFixture {
				iss := newIssue(t, "auto")
				nextSeq++
				lcID := 20000 + nextSeq
				return opFixture{
					call: func() (any, error) {
						return store.CreateAutomaticIssueAIJob(ctx, CreateAutomaticIssueAIJobInput{
							ProjectID: proj.ID, IssueID: iss, LifecycleEventID: lcID,
						})
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(CreateIssueAIJobResult)
						if got.Outcome != IssueAICreateOutcomeCreated || got.Job.Trigger != IssueAIJobTriggerAutomatic {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
		{
			name:         "CreateManualIssueAIJob",
			expectedOp:   "CreateManualIssueAIJob",
			triggerTable: "issue_ai_job_requests",
			triggerEvent: "INSERT",
			arrange: func(t *testing.T) opFixture {
				iss := newIssue(t, "manual")
				nextSeq++
				key := fmt.Sprintf("dl-manual-key-%d", nextSeq)
				return opFixture{
					call: func() (any, error) {
						return store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
							ProjectID: proj.ID, IssueID: iss, Actor: "alice", IdempotencyKey: key,
						})
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(CreateIssueAIJobResult)
						if got.Outcome != IssueAICreateOutcomeCreated || got.Job.Trigger != IssueAIJobTriggerManual {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
		{
			name:         "ClaimIssueAIJobs",
			expectedOp:   "ClaimIssueAIJobs",
			triggerTable: "issue_ai_jobs",
			triggerEvent: "UPDATE",
			arrange: func(t *testing.T) opFixture {
				iss := newIssue(t, "claim")
				nextSeq++
				cr, crErr := store.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
					ProjectID: proj.ID, IssueID: iss, Actor: "alice",
					IdempotencyKey: fmt.Sprintf("dl-claim-%d", nextSeq),
				})
				if crErr != nil {
					t.Fatal(crErr)
				}
				return opFixture{
					call: func() (any, error) {
						return store.ClaimIssueAIJobs(ctx, ClaimIssueAIJobsInput{
							Owner:                    "agent-dl",
							Limit:                    1,
							LeaseDuration:            30 * time.Second,
							MaxInFlightPerOwner:      8,
							LeaseLostRetryDelay:      5 * time.Second,
							PrepareFailureRetryDelay: 5 * time.Second,
							SweepLimit:               DefaultIssueAISweepBatchSize,
						})
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(ClaimIssueAIJobsResult)
						if len(got.Claims) != 1 || got.Claims[0].Job.ID != cr.Job.ID || got.Claims[0].ClaimEpoch != 1 {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
		{
			name:         "SaveIssueAIContextSnapshot",
			expectedOp:   "SaveIssueAIContextSnapshot",
			triggerTable: "issue_ai_context_snapshots",
			triggerEvent: "INSERT",
			arrange: func(t *testing.T) opFixture {
				_, jobID, c := createAndClaim(t, "save-snap", false)
				return opFixture{
					wantJobID: jobID,
					call: func() (any, error) {
						return store.SaveIssueAIContextSnapshot(ctx, SaveIssueAIContextSnapshotInput{
							JobID: jobID, Owner: "agent-dl", ClaimEpoch: c.ClaimEpoch, Snapshot: sampleSnapshotInput(),
						})
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(SaveIssueAIContextSnapshotResult)
						if got.Outcome != IssueAIFenceOutcomeOK || !got.Created {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
		{
			name:         "StartIssueAIAttempt",
			expectedOp:   "StartIssueAIAttempt",
			triggerTable: "issue_ai_attempts",
			triggerEvent: "INSERT",
			arrange: func(t *testing.T) opFixture {
				_, jobID, c := createAndClaim(t, "start-att", false)
				return opFixture{
					wantJobID: jobID,
					call: func() (any, error) {
						return store.StartIssueAIAttempt(ctx, StartIssueAIAttemptInput{
							JobID:                 jobID,
							Owner:                 "agent-dl",
							ClaimEpoch:            c.ClaimEpoch,
							Snapshot:              sampleSnapshotInputPtr(),
							Invocation:            sampleInvocationInput(),
							BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
						})
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(StartIssueAIAttemptResult)
						if got.Outcome != IssueAIStartAttemptStarted || got.Job.AttemptsUsed != 1 ||
							got.Attempt.Seq != 1 {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
		{
			name:         "RecordIssueAIPrepareFailure",
			expectedOp:   "RecordIssueAIPrepareFailure",
			triggerTable: "issue_ai_jobs",
			triggerEvent: "UPDATE",
			arrange: func(t *testing.T) opFixture {
				_, jobID, c := createAndClaim(t, "prep-fail", false)
				return opFixture{
					wantJobID: jobID,
					call: func() (any, error) {
						return store.RecordIssueAIPrepareFailure(ctx, RecordIssueAIPrepareFailureInput{
							JobID: jobID, Owner: "agent-dl", ClaimEpoch: c.ClaimEpoch, RetryDelay: 5 * time.Second,
						})
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(RecordIssueAIPrepareFailureResult)
						if got.Outcome != IssueAIPrepareFailureRequeued || got.Job.PrepareFailures != 1 {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
		{
			name:         "AppendIssueAIAttemptEvents",
			expectedOp:   "AppendIssueAIAttemptEvents",
			triggerTable: "issue_ai_attempt_events",
			triggerEvent: "INSERT",
			arrange: func(t *testing.T) opFixture {
				_, jobID, c := createAndClaim(t, "append-ev", false)
				attID := startRunningAttempt(t, jobID, c.ClaimEpoch)
				return opFixture{
					wantJobID: jobID,
					call: func() (any, error) {
						return store.AppendIssueAIAttemptEvents(ctx, AppendIssueAIAttemptEventsInput{
							JobID: jobID, AttemptID: attID, Owner: "agent-dl", ClaimEpoch: c.ClaimEpoch,
							Events: []IssueAIAttemptEventInput{
								{Seq: 1, Kind: IssueAIAttemptEventKindContent, Data: "hello"},
							},
						})
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(AppendIssueAIAttemptEventsResult)
						if got.Outcome != IssueAIAppendEventsOK || got.Inserted != 1 {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
		{
			name:         "RenewIssueAIJobLease",
			expectedOp:   "RenewIssueAIJobLease",
			triggerTable: "issue_ai_jobs",
			triggerEvent: "UPDATE",
			arrange: func(t *testing.T) opFixture {
				_, jobID, c := createAndClaim(t, "renew", false)
				return opFixture{
					wantJobID: jobID,
					call: func() (any, error) {
						return store.RenewIssueAIJobLease(ctx, RenewIssueAIJobLeaseInput{
							JobID: jobID, Owner: "agent-dl", ClaimEpoch: c.ClaimEpoch, LeaseDuration: 45 * time.Second,
						})
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(RenewIssueAIJobLeaseResult)
						if got.Outcome != IssueAIRenewOutcomeRenewed || got.LeaseDuration != 45*time.Second {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
		{
			name:         "CompleteIssueAIAttempt_success",
			expectedOp:   "CompleteIssueAIAttempt",
			triggerTable: "issues",
			triggerEvent: "UPDATE",
			arrange: func(t *testing.T) opFixture {
				_, jobID, c := createAndClaim(t, "complete-ok", false)
				attID := startRunningAttempt(t, jobID, c.ClaimEpoch)
				return opFixture{
					wantJobID: jobID,
					call: func() (any, error) {
						return store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
							JobID: jobID, AttemptID: attID, Owner: "agent-dl", ClaimEpoch: c.ClaimEpoch,
							Kind:       IssueAICompleteSuccess,
							Projection: json.RawMessage(`{"summary":"published"}`),
						})
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(CompleteIssueAIAttemptResult)
						if got.Outcome != IssueAICompleteOutcomeSettled || !got.Published ||
							got.Job.Status != IssueAIJobStatusSucceeded {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
		{
			name:         "CompleteIssueAIAttempt_failure",
			expectedOp:   "CompleteIssueAIAttempt",
			triggerTable: "issue_ai_attempts",
			triggerEvent: "UPDATE",
			arrange: func(t *testing.T) opFixture {
				_, jobID, c := createAndClaim(t, "complete-fail", false)
				attID := startRunningAttempt(t, jobID, c.ClaimEpoch)
				return opFixture{
					wantJobID: jobID,
					call: func() (any, error) {
						return store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
							JobID: jobID, AttemptID: attID, Owner: "agent-dl", ClaimEpoch: c.ClaimEpoch,
							Kind:           IssueAICompleteRetryableFailure,
							ErrorClass:     "rate_limit",
							RetryDelay:     5 * time.Second,
							TerminalReason: "rate_limit",
						})
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(CompleteIssueAIAttemptResult)
						if got.Outcome != IssueAICompleteOutcomeSettled || !got.Requeued ||
							got.Job.Status != IssueAIJobStatusPending ||
							got.Attempt.Status != IssueAIAttemptStatusFailed {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
		{
			name:         "ReleaseIssueAIJob",
			expectedOp:   "ReleaseIssueAIJob",
			triggerTable: "issue_ai_jobs",
			triggerEvent: "UPDATE",
			arrange: func(t *testing.T) opFixture {
				_, jobID, c := createAndClaim(t, "release", false)
				return opFixture{
					wantJobID: jobID,
					call: func() (any, error) {
						return store.ReleaseIssueAIJob(ctx, ReleaseIssueAIJobInput{
							JobID: jobID, Owner: "agent-dl", ClaimEpoch: c.ClaimEpoch,
						})
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(ReleaseIssueAIJobResult)
						if got.Outcome != IssueAIReleaseOutcomeReleased || got.Job.Status != IssueAIJobStatusPending {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
		{
			name:         "SweepIssueAIJobs",
			expectedOp:   "SweepIssueAIJobs",
			triggerTable: "issue_ai_attempts",
			triggerEvent: "UPDATE",
			arrange: func(t *testing.T) opFixture {
				_, jobID, c := createAndClaim(t, "sweep", false)
				_ = startRunningAttempt(t, jobID, c.ClaimEpoch)
				clock.Advance(45 * time.Second)
				return opFixture{
					call: func() (any, error) {
						return store.SweepIssueAIJobs(ctx, SweepIssueAIJobsInput{
							BatchSize:                DefaultIssueAISweepBatchSize,
							LeaseLostRetryDelay:      5 * time.Second,
							PrepareFailureRetryDelay: 5 * time.Second,
						})
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(SweepIssueAIJobsResult)
						if got.LeaseLostRequeued != 1 {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
		{
			name:         "CancelIssueAIJob",
			expectedOp:   "CancelIssueAIJob",
			triggerTable: "issue_ai_attempts",
			triggerEvent: "UPDATE",
			arrange: func(t *testing.T) opFixture {
				_, jobID, c := createAndClaim(t, "cancel-one", false)
				_ = startRunningAttempt(t, jobID, c.ClaimEpoch)
				return opFixture{
					wantJobID: jobID,
					call: func() (any, error) {
						return store.CancelIssueAIJob(ctx, proj.ID, jobID, IssueAITerminalReasonUserCancelled)
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(CancelIssueAIJobResult)
						if !got.Cancelled || got.CancelledAttempts != 1 || got.Job.Status != IssueAIJobStatusCancelled {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
		{
			name:         "CancelAllActiveIssueAIJobsTx",
			expectedOp:   "CancelAllActiveIssueAIJobsTx",
			triggerTable: "issue_ai_jobs",
			triggerEvent: "UPDATE",
			arrange: func(t *testing.T) opFixture {
				_, jobID, c := createAndClaim(t, "cancel-all-tx", false)
				_ = startRunningAttempt(t, jobID, c.ClaimEpoch)
				return opFixture{
					call: func() (any, error) {
						tx, txErr := store.db.BeginTx(ctx, nil)
						if txErr != nil {
							return nil, txErr
						}
						defer func() { _ = tx.Rollback() }()
						res, cErr := store.CancelAllActiveIssueAIJobsTx(ctx, tx, IssueAITerminalReasonAIDisabled)
						if cErr != nil {
							return res, cErr
						}
						if commitErr := tx.Commit(); commitErr != nil {
							return res, commitErr
						}
						return res, nil
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(CancelAllIssueAIJobsResult)
						if got.CancelledJobs != 1 || got.CancelledAttempts != 1 {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
		{
			name:         "DisableGlobalAIAndCancelIssueAIJobs",
			expectedOp:   "DisableGlobalAIAndCancelIssueAIJobs",
			triggerTable: "ai_settings",
			triggerEvent: "UPDATE",
			arrange: func(t *testing.T) opFixture {
				_, jobID, c := createAndClaim(t, "disable", false)
				_ = startRunningAttempt(t, jobID, c.ClaimEpoch)
				return opFixture{
					call: func() (any, error) {
						return store.DisableGlobalAIAndCancelIssueAIJobs(
							ctx,
							"admin",
							IssueAITerminalReasonAIDisabled,
						)
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(CancelAllIssueAIJobsResult)
						if got.CancelledJobs != 1 || got.CancelledAttempts != 1 {
							t.Fatalf("unexpected retry result: %+v", got)
						}
						settings, ok, sErr := store.GetAISettings(ctx)
						if sErr != nil || !ok || settings.Enabled {
							t.Fatalf("expected global AI disabled after retry: %+v ok=%v err=%v", settings, ok, sErr)
						}
					},
				}
			},
		},
		{
			name:         "DeleteExpiredIssueAIJobs",
			expectedOp:   "DeleteExpiredIssueAIJobs",
			triggerTable: "issue_ai_jobs",
			triggerEvent: "DELETE",
			arrange: func(t *testing.T) opFixture {
				iss := newIssue(t, "delete-exp")
				nextSeq++
				publishSucceededIssueAIJobForTest(
					t,
					store,
					proj.ID,
					iss,
					"agent-dl",
					fmt.Sprintf("dl-exp-%d", nextSeq),
					"expired-summary",
				)
				clock.Advance(48 * time.Hour)
				return opFixture{
					call: func() (any, error) {
						return store.DeleteExpiredIssueAIJobs(ctx, IssueAIJobStatusSucceeded, 24*time.Hour, 10)
					},
					verifyOK: func(t *testing.T, res any) {
						deleted := res.(int64)
						if deleted != 1 {
							t.Fatalf("deleted = %d, want 1", deleted)
						}
					},
				}
			},
		},
		{
			name:         "MarkIssueAICompletionNoticeEnqueued",
			expectedOp:   "MarkIssueAICompletionNoticeEnqueued",
			triggerTable: "issue_ai_jobs",
			triggerEvent: "UPDATE",
			arrange: func(t *testing.T) opFixture {
				_, jobID, c := createAndClaim(t, "notice-enq", true)
				attID := startRunningAttempt(t, jobID, c.ClaimEpoch)
				if comp, cErr := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
					JobID: jobID, AttemptID: attID, Owner: "agent-dl", ClaimEpoch: c.ClaimEpoch,
					Kind:       IssueAICompleteSuccess,
					Projection: json.RawMessage(`{"summary":"auto-enq"}`),
				}); cErr != nil || !comp.CompletionNoticePending {
					t.Fatalf("setup notice-enq complete: (%+v, %v)", comp, cErr)
				}
				return opFixture{
					wantJobID: jobID,
					call: func() (any, error) {
						return store.MarkIssueAICompletionNoticeEnqueued(ctx, jobID)
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(IssueAICompletionNoticeTransitionResult)
						if !got.Transitioned || got.State == nil || *got.State != IssueAICompletionNoticeEnqueued {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
		{
			name:         "MarkIssueAICompletionNoticeSkipped",
			expectedOp:   "MarkIssueAICompletionNoticeSkipped",
			triggerTable: "issue_ai_jobs",
			triggerEvent: "UPDATE",
			arrange: func(t *testing.T) opFixture {
				_, jobID, c := createAndClaim(t, "notice-skip", true)
				attID := startRunningAttempt(t, jobID, c.ClaimEpoch)
				if comp, cErr := store.CompleteIssueAIAttempt(ctx, CompleteIssueAIAttemptInput{
					JobID: jobID, AttemptID: attID, Owner: "agent-dl", ClaimEpoch: c.ClaimEpoch,
					Kind:       IssueAICompleteSuccess,
					Projection: json.RawMessage(`{"summary":"auto-skip"}`),
				}); cErr != nil || !comp.CompletionNoticePending {
					t.Fatalf("setup notice-skip complete: (%+v, %v)", comp, cErr)
				}
				return opFixture{
					wantJobID: jobID,
					call: func() (any, error) {
						return store.MarkIssueAICompletionNoticeSkipped(ctx, jobID)
					},
					verifyOK: func(t *testing.T, res any) {
						got := res.(IssueAICompletionNoticeTransitionResult)
						if !got.Transitioned || got.State == nil || *got.State != IssueAICompletionNoticeSkipped {
							t.Fatalf("unexpected retry result: %+v", got)
						}
					},
				}
			},
		},
	}

	// Positive cases: every write operation wraps SQLSTATE 40P01 into ErrIssueAIRetryableDeadlock.
	for _, tc := range rows {
		t.Run("40P01_"+tc.name, func(t *testing.T) {
			resetState(t)
			fix := tc.arrange(t)

			before := dumpAllIssueAITablesForPGTest(t, store)
			dropTrigger := installErrorTrigger(t, tc.triggerTable, tc.triggerEvent, "40P01")
			handler.reset()

			_, callErr := fix.call()
			if !errors.Is(callErr, ErrIssueAIRetryableDeadlock) {
				t.Fatalf("%s: err = %v, want ErrIssueAIRetryableDeadlock", tc.name, callErr)
			}
			var pgErr *pgconn.PgError
			if !errors.As(callErr, &pgErr) || pgErr.Code != "40P01" {
				t.Fatalf("%s: driver PgError not reachable with SQLSTATE 40P01 (err=%v, pgErr=%+v)",
					tc.name, callErr, pgErr)
			}

			var warns []capturedLogRecord
			for _, rec := range handler.snapshot() {
				if rec.Level == slog.LevelWarn {
					warns = append(warns, rec)
				}
			}
			if len(warns) != 1 {
				t.Fatalf("%s: expected exactly 1 Warn log from wrapper, got %d: %+v", tc.name, len(warns), warns)
			}
			if fmt.Sprint(warns[0].Attrs["operation"]) != tc.expectedOp {
				t.Fatalf("%s: Warn operation = %v, want %q", tc.name, warns[0].Attrs["operation"], tc.expectedOp)
			}
			if fix.wantJobID > 0 {
				if fmt.Sprint(warns[0].Attrs["job_id"]) != fmt.Sprint(fix.wantJobID) {
					t.Fatalf("%s: Warn job_id = %v, want %d", tc.name, warns[0].Attrs["job_id"], fix.wantJobID)
				}
			} else if warns[0].Attrs["job_id"] != nil {
				t.Fatalf("%s: unexpected job_id attr %v on operation without job_id", tc.name, warns[0].Attrs["job_id"])
			}

			after := dumpAllIssueAITablesForPGTest(t, store)
			if after != before {
				t.Fatalf("%s: rows changed after rolled-back 40P01:\n--- before ---\n%s\n--- after ---\n%s",
					tc.name, before, after)
			}

			// Drop the trigger and call again: must return its normal typed result.
			dropTrigger()
			retryRes, retryErr := fix.call()
			if retryErr != nil {
				t.Fatalf("%s: retry after dropping trigger failed: %v", tc.name, retryErr)
			}
			fix.verifyOK(t, retryRes)
		})
	}

	// Negative cases: SQLSTATE 55P03 (lock_not_available) and 57014 (query_canceled)
	// must NOT be wrapped as ErrIssueAIRetryableDeadlock.
	negOps := map[string]bool{
		"CreateAutomaticIssueAIJob":           true,
		"StartIssueAIAttempt":                 true,
		"CompleteIssueAIAttempt_success":      true,
		"DisableGlobalAIAndCancelIssueAIJobs": true,
	}
	for _, tc := range rows {
		if !negOps[tc.name] {
			continue
		}
		for _, sqlState := range []string{"55P03", "57014"} {
			t.Run("negative_"+sqlState+"_"+tc.name, func(t *testing.T) {
				resetState(t)
				fix := tc.arrange(t)

				before := dumpAllIssueAITablesForPGTest(t, store)
				dropTrigger := installErrorTrigger(t, tc.triggerTable, tc.triggerEvent, sqlState)
				handler.reset()

				_, callErr := fix.call()
				dropTrigger()

				if callErr == nil {
					t.Fatalf("%s (%s): expected error, got nil", tc.name, sqlState)
				}
				if errors.Is(callErr, ErrIssueAIRetryableDeadlock) {
					t.Fatalf("%s (%s): error must NOT wrap ErrIssueAIRetryableDeadlock: %v", tc.name, sqlState, callErr)
				}
				var pgErr *pgconn.PgError
				if !errors.As(callErr, &pgErr) || pgErr.Code != sqlState {
					t.Fatalf("%s (%s): driver PgError not reachable with SQLSTATE %s (err=%v, pgErr=%+v)",
						tc.name, sqlState, sqlState, callErr, pgErr)
				}
				for _, rec := range handler.snapshot() {
					if rec.Level == slog.LevelWarn {
						t.Fatalf("%s (%s): unexpected Warn log on non-deadlock error: %+v", tc.name, sqlState, rec)
					}
				}
				if after := dumpAllIssueAITablesForPGTest(t, store); after != before {
					t.Fatalf("%s (%s): rows changed after rolled-back error", tc.name, sqlState)
				}
			})
		}
	}
}
