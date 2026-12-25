package issueai

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/meta"
)

func TestSweeperNoAgents(t *testing.T) {
	forEachSnapshotDialect(t, func(t *testing.T, env snapshotDialectEnv) {
		f := newPortFixture(t, env)
		job := f.create("first")
		f.start(f.claim())
		f.create("second")
		f.claim()
		f.create("third")
		f.claim()
		f.clock.Advance(31 * time.Second)
		s, err := NewSweeper(
			SweeperConfig{
				Store:             env.store,
				BatchSize:         1,
				MaxBatchesPerTick: 2,
				Metrics:           f.port.cfg.Metrics,
				Logger:            f.port.cfg.Logger,
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		s.RegisterHook("panic", func(context.Context) error { panic("bad hook") })
		s.RegisterHook("error", func(context.Context) error { return errors.New("failed") })
		s.RegisterHook("notice", func(context.Context) error { calls++; return nil })
		ctx := t.Context()
		res, err := s.RunOnce(ctx)
		if err != nil || res.LeaseLostRequeued != 1 || res.PrepareExpiredRequeued != 1 || calls != 1 {
			t.Fatal(res, err, calls)
		}
		if !strings.Contains(f.logs.String(), `panic="bad hook"`) || !strings.Contains(f.logs.String(), "stack=") {
			t.Fatal(f.logs.String())
		}
		if f.job(job.ID).Status != "pending" || f.attempts(job.ID)[0].Status != "lease_lost" {
			t.Fatal("lease lost not settled")
		}
		res, err = s.RunOnce(ctx)
		if err != nil || res.PrepareExpiredRequeued != 1 || calls != 2 {
			t.Fatal(res, err)
		}
		f.clock.Advance(25 * time.Hour)
		res, err = s.RunOnce(ctx)
		if err != nil || res.PendingExpiredCancelled != 2 || calls != 3 {
			t.Fatal(res, err)
		}
		res, err = s.RunOnce(ctx)
		if err != nil || res.PendingExpiredCancelled != 1 || calls != 4 {
			t.Fatal(res, err)
		}
		got := f.job(job.ID)
		if got.Status != "cancelled" || *got.TerminalReason != "agent_unavailable" {
			t.Fatal(got)
		}
		created, err := env.store.CreateManualIssueAIJob(
			ctx,
			meta.CreateManualIssueAIJobInput{
				ProjectID:      job.ProjectID,
				IssueID:        job.IssueID,
				Actor:          "user",
				IdempotencyKey: "refresh",
			},
		)
		if err != nil || created.Outcome != "created" || created.Job.ID == job.ID {
			t.Fatal(created, err)
		}
		f.checkMetrics("lease_lost", "takeovers")
	})
}

func TestSweeperLifecycle(t *testing.T) {
	forEachSnapshotDialect(t, func(t *testing.T, env snapshotDialectEnv) {
		s, err := NewSweeper(SweeperConfig{Store: env.store, Interval: time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		entered := make(chan struct{}, 1)
		s.RegisterHook("blocking", func(ctx context.Context) error {
			entered <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		})
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		s.Start(ctx)
		s.Start(ctx)
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		s.RegisterHook("later", func(context.Context) error { return nil })
		for range 2 {
			if err := s.Close(ctx); err != nil {
				t.Fatal(err)
			}
		}
	})
}

type panicSweepStore struct{ called chan struct{} }

func (s panicSweepStore) SweepIssueAIJobs(
	context.Context,
	meta.SweepIssueAIJobsInput,
) (meta.SweepIssueAIJobsResult, error) {
	close(s.called)
	panic("store panic")
}

func TestSweeperTickRecoversStorePanic(t *testing.T) {
	var logs bytes.Buffer
	store := panicSweepStore{make(chan struct{})}
	s, err := NewSweeper(SweeperConfig{Store: store, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s.Start(ctx)
	select {
	case <-store.called:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"level=ERROR", `panic="store panic"`, "stack="} {
		if !strings.Contains(logs.String(), want) {
			t.Fatal(logs.String())
		}
	}
}
