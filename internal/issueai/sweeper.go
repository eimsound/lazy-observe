package issueai

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/eimsound/lazy-observe/internal/meta"
)

type SweeperConfig struct {
	Store interface {
		SweepIssueAIJobs(context.Context, meta.SweepIssueAIJobsInput) (meta.SweepIssueAIJobsResult, error)
	}
	Interval          time.Duration
	BatchSize         int
	MaxBatchesPerTick int
	Metrics           *Metrics
	Logger            *slog.Logger
}

type sweepHook struct {
	name string
	run  func(context.Context) error
}

type Sweeper struct {
	cfg    SweeperConfig
	mu     sync.Mutex
	hooks  []sweepHook
	cancel context.CancelFunc
	done   chan struct{}
	closed bool
}

func NewSweeper(cfg SweeperConfig) (*Sweeper, error) {
	if cfg.Store == nil {
		return nil, errors.New("issue AI sweep store is required")
	}
	if cfg.Interval < 0 || cfg.BatchSize < 0 || cfg.MaxBatchesPerTick < 0 {
		return nil, errors.New("invalid issue AI sweep limits")
	}
	if cfg.Interval == 0 {
		cfg.Interval = 30 * time.Second
	}
	if cfg.BatchSize == 0 {
		cfg.BatchSize = meta.DefaultIssueAISweepBatchSize
	}
	if cfg.MaxBatchesPerTick == 0 {
		cfg.MaxBatchesPerTick = 16
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Metrics == nil {
		cfg.Metrics = NewMetrics(nil)
	}
	return &Sweeper{cfg: cfg}, nil
}

func (s *Sweeper) RegisterHook(name string, fn func(context.Context) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hooks = append(s.hooks, sweepHook{name, fn})
}

func (s *Sweeper) runHook(ctx context.Context, h sweepHook) {
	defer func() {
		if r := recover(); r != nil {
			s.cfg.Logger.ErrorContext(
				ctx,
				"issue AI sweep hook panicked",
				"hook",
				h.name,
				"panic",
				r,
				"stack",
				string(debug.Stack()),
			)
		}
	}()
	if err := h.run(ctx); err != nil && ctx.Err() == nil {
		s.cfg.Logger.WarnContext(ctx, "issue AI sweep hook failed", "hook", h.name, "error", err)
	}
}

func (s *Sweeper) RunOnce(ctx context.Context) (meta.SweepIssueAIJobsResult, error) {
	var total meta.SweepIssueAIJobsResult
	input := meta.SweepIssueAIJobsInput{
		BatchSize:             s.cfg.BatchSize,
		LeaseLostBackoff:      infrastructureBackoff,
		PrepareFailureBackoff: infrastructureBackoff,
	}
	var sweepErr error
	for range s.cfg.MaxBatchesPerTick {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		r, err := s.cfg.Store.SweepIssueAIJobs(ctx, input)
		if err != nil {
			sweepErr = err
			break
		}
		s.cfg.Metrics.swept(ctx, "sweeper", r)
		total.LeaseLostRequeued += r.LeaseLostRequeued
		total.LeaseLostFailed += r.LeaseLostFailed
		total.PrepareExpiredRequeued += r.PrepareExpiredRequeued
		total.PrepareExpiredFailed += r.PrepareExpiredFailed
		total.PendingExpiredCancelled += r.PendingExpiredCancelled
		running := r.LeaseLostRequeued + r.LeaseLostFailed + r.PrepareExpiredRequeued + r.PrepareExpiredFailed
		if running < input.BatchSize && r.PendingExpiredCancelled < input.BatchSize {
			break
		}
	}
	s.mu.Lock()
	hooks := slices.Clone(s.hooks)
	s.mu.Unlock()
	for _, h := range hooks {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		s.runHook(ctx, h)
	}
	return total, sweepErr
}

func (s *Sweeper) Start(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.done != nil {
		return
	}
	ctx, s.cancel = context.WithCancel(ctx)
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		ticker := time.NewTicker(s.cfg.Interval)
		defer ticker.Stop()
		for ctx.Err() == nil {
			s.tick(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (s *Sweeper) tick(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			s.cfg.Logger.ErrorContext(ctx, "issue AI sweep panicked", "panic", r, "stack", string(debug.Stack()))
		}
	}()
	if _, err := s.RunOnce(ctx); err != nil && ctx.Err() == nil {
		s.cfg.Logger.WarnContext(ctx, "issue AI sweep failed", "error", err)
	}
}

func (s *Sweeper) Close(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	done, cancel := s.done, s.cancel
	s.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
