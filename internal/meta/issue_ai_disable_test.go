package meta

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/db/ent/issue"
)

func TestCompareAndSwapAISettingsAndCancelIssueAIJobs(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *Store) {
		ctx := t.Context()
		peer, err := OpenStore(ctx, s.dbURL)
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()
		const reason = IssueAITerminalReasonAIDisabled
		disabled := DefaultAISettings()
		if ok, _, err := s.CompareAndSwapAISettingsAndCancelIssueAIJobs(ctx, nil, disabled, reason); !ok || err != nil {
			t.Fatal(ok, err)
		}
		p, err := s.CreateProject(ctx, "CAS", "cas")
		if err != nil {
			t.Fatal(err)
		}
		configureProjectAIForTest(t, s, p.ID, true, 100, false)
		check := func() {
			if n := countTableRows(
				t,
				s,
				"SELECT COUNT(*) FROM issue_ai_jobs WHERE status IN ('pending','running')",
			); n != 0 {
				t.Fatalf("%d active", n)
			}
			if n := countTableRows(
				t,
				s,
				"SELECT COUNT(*) FROM issue_ai_attempts WHERE status='running' OR finished_at IS NULL",
			); n != 0 {
				t.Fatalf("%d unfinished", n)
			}
		}
		for i := range 12 {
			prev, _, err := s.GetAISettings(ctx)
			if err != nil {
				t.Fatal(err)
			}
			enabled := prev
			enabled.Enabled = true
			enabled.APIKeyCiphertext = "cipher"
			if ok, err := s.CompareAndSwapAISettings(ctx, &prev, enabled); !ok || err != nil {
				t.Fatal(ok, err)
			}
			check()
			current, _, err := s.GetAISettings(ctx)
			if err != nil {
				t.Fatal(err)
			}
			seed := func(k int) int {
				return seedIssueForAITest(t, s, p.ID, fmt.Sprintf("job-%d-%d", i, k), issue.StatusOpen, time.Now())
			}
			manual := func(id int) error {
				_, err := peer.CreateManualIssueAIJob(
					ctx,
					CreateManualIssueAIJobInput{
						ProjectID:      p.ID,
						IssueID:        id,
						Actor:          "admin",
						IdempotencyKey: fmt.Sprint(id),
					},
				)
				return err
			}
			if err := manual(seed(0)); err != nil {
				t.Fatal(err)
			}
			cl, err := s.ClaimIssueAIJobs(
				ctx,
				ClaimIssueAIJobsInput{
					Owner:                    "worker",
					Limit:                    1,
					LeaseDuration:            30 * time.Second,
					MaxInFlightPerOwner:      1,
					LeaseLostRetryDelay:      time.Second,
					PrepareFailureRetryDelay: time.Second,
					SweepLimit:               DefaultIssueAISweepBatchSize,
				},
			)
			if err != nil || len(cl.Claims) != 1 {
				t.Fatal(cl, err)
			}
			c := cl.Claims[0]
			if _, err := s.StartIssueAIAttempt(
				ctx,
				StartIssueAIAttemptInput{
					JobID:                 c.Job.ID,
					Owner:                 "worker",
					ClaimEpoch:            c.ClaimEpoch,
					Snapshot:              sampleSnapshotInputPtr(),
					Invocation:            sampleInvocationInput(),
					BudgetExhaustedReason: IssueAITerminalReasonBudgetExhausted,
				},
			); err != nil {
				t.Fatal(err)
			}
			if ok, _, err := s.CompareAndSwapAISettingsAndCancelIssueAIJobs(
				ctx,
				&prev,
				disabled,
				reason,
			); ok ||
				err != nil {
				t.Fatal(ok, err)
			}
			start := make(chan struct{})
			errs := make(chan error, 4)
			for j := range 4 {
				id := seed(j + 1)
				go func() {
					<-start
					if j%2 == 0 {
						errs <- manual(id)
						return
					}
					_, err := peer.CreateAutomaticIssueAIJob(
						ctx,
						CreateAutomaticIssueAIJobInput{ProjectID: p.ID, IssueID: id, LifecycleEventID: id},
					)
					errs <- err
				}()
			}
			close(start)
			ok, res, err := s.CompareAndSwapAISettingsAndCancelIssueAIJobs(ctx, &current, disabled, reason)
			for range 4 {
				if e := <-errs; e != nil {
					t.Error(e)
				}
			}
			if !ok || err != nil || res.CancelledAttempts != 1 || res.CancelledJobs < 1 {
				t.Fatal(ok, res, err)
			}
			check()
			got, _, err := peer.GetAISettings(ctx)
			if err != nil || got.Enabled || got.APIKeyCiphertext != "" || !got.UpdatedAt.After(current.UpdatedAt) {
				t.Fatal(got, err)
			}
		}
	})
}

func TestIssueAIDisableCASRollback(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *Store) {
		ctx := t.Context()
		enableGlobalAIForTest(t, s, 1, 24576)
		before, ok, err := s.GetAISettings(ctx)
		if err != nil || !ok || !before.Enabled {
			t.Fatal("expected enabled settings", err)
		}
		project, err := s.CreateProject(ctx, "Rollback", "rollback")
		if err != nil {
			t.Fatal(err)
		}
		id := seedIssueForAITest(t, s, project.ID, "rollback", issue.StatusOpen, time.Now())
		created, err := s.CreateManualIssueAIJob(ctx, CreateManualIssueAIJobInput{
			ProjectID: project.ID, IssueID: id, Actor: "admin", IdempotencyKey: "rollback",
		})
		if err != nil || created.Job.Status != "pending" {
			t.Fatal(created, err)
		}

		install := func(create, drop string) {
			t.Helper()
			if _, err := s.db.ExecContext(ctx, create); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := s.db.ExecContext(context.Background(), drop); err != nil {
					t.Error(err)
				}
			})
		}
		if s.IsClustered() {
			install(`CREATE FUNCTION fail_cancel() RETURNS trigger LANGUAGE plpgsql AS $$
                BEGIN RAISE EXCEPTION 'blocked cancellation'; END; $$`, `DROP FUNCTION fail_cancel()`)
			install(`CREATE TRIGGER fail_cancel BEFORE UPDATE ON issue_ai_jobs
                FOR EACH ROW WHEN (NEW.status = 'cancelled') EXECUTE FUNCTION fail_cancel()`,
				`DROP TRIGGER fail_cancel ON issue_ai_jobs`)
		} else {
			install(`CREATE TRIGGER fail_cancel BEFORE UPDATE ON issue_ai_jobs
                WHEN NEW.status = 'cancelled' BEGIN SELECT RAISE(ABORT, 'blocked cancellation'); END`,
				`DROP TRIGGER fail_cancel`)
		}
		disabled := before
		disabled.Enabled = false
		swapped, _, err := s.CompareAndSwapAISettingsAndCancelIssueAIJobs(
			ctx,
			&before,
			disabled,
			IssueAITerminalReasonAIDisabled,
		)
		if swapped || err == nil || !strings.Contains(err.Error(), "blocked cancellation") {
			t.Fatalf("swapped=%v err=%v", swapped, err)
		}
		after, ok, err := s.GetAISettings(ctx)
		if err != nil || !ok || !after.Enabled || !before.Equal(after) {
			t.Fatalf("settings changed despite rollback: enabled=%t err=%v", after.Enabled, err)
		}
		job, err := s.GetIssueAIJob(ctx, created.Job.ID)
		if err != nil || job.Status != "pending" {
			t.Fatal(job, err)
		}
	})
}
