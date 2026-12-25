package issueai

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"time"

	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/meta"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

type AutomaticJobCreator interface {
	CreateAutomaticIssueAIJob(context.Context, meta.CreateAutomaticIssueAIJobInput) (meta.CreateIssueAIJobResult, error)
}

var _ AutomaticJobCreator = (*meta.Store)(nil)

type AutomaticIntakeConfig struct {
	Store         AutomaticJobCreator
	OnCreated     func()
	MaxRetries    int
	RetryBackoff  func(retry int) time.Duration
	Logger        *slog.Logger
	MeterProvider metric.MeterProvider
}

type AutomaticIntake struct {
	cfg      AutomaticIntakeConfig
	outcomes metric.Int64Counter
}

func NewAutomaticIntake(cfg AutomaticIntakeConfig) *AutomaticIntake {
	if cfg.Store == nil {
		panic("issue AI automatic intake requires a store")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.MaxRetries <= 0 {
		cfg.MaxRetries = 3
	}
	if cfg.RetryBackoff == nil {
		cfg.RetryBackoff = func(retry int) time.Duration { return 25 * time.Millisecond << min(retry-1, 5) }
	}
	return &AutomaticIntake{cfg: cfg, outcomes: newOutcomeCounter(cfg.MeterProvider)}
}

// HandleIssueChange returns exhausted storage errors to the durable lifecycle dispatcher.
func (a *AutomaticIntake) HandleIssueChange(ctx context.Context, change errortrack.IssueChange) error {
	if change.Kind != "new_issue" {
		return nil
	}
	logger := a.cfg.Logger.With(
		"project_id",
		change.ProjectID,
		"issue_id",
		change.IssueID,
		"lifecycle_event_id",
		change.LifecycleID,
	)
	if change.LifecycleID <= 0 || change.LifecycleID > math.MaxInt32 || change.ProjectID <= 0 || change.IssueID <= 0 {
		logger.WarnContext(ctx, "skipping invalid automatic Issue AI event")
		a.record(ctx, "skipped_invalid")
		return nil
	}
	in := meta.CreateAutomaticIssueAIJobInput{
		ProjectID:        change.ProjectID,
		IssueID:          change.IssueID,
		LifecycleEventID: int(change.LifecycleID),
	}
	for attempt := 0; ; attempt++ {
		res, err := a.cfg.Store.CreateAutomaticIssueAIJob(ctx, in)
		if err == nil {
			a.record(ctx, string(res.Outcome))
			if res.Outcome == meta.IssueAICreateOutcomeCreated && a.cfg.OnCreated != nil {
				a.cfg.OnCreated()
			}
			return nil
		}
		if meta.IsNotFound(err) || errors.Is(err, meta.ErrIssueAIInvalidInput) {
			logger.WarnContext(ctx, "skipping invalid automatic Issue AI target", "error", err)
			a.record(ctx, "skipped_invalid")
			return nil
		}
		logger.WarnContext(
			ctx,
			"automatic Issue AI job creation failed",
			"attempt",
			attempt,
			"max_retries",
			a.cfg.MaxRetries,
			"error",
			err,
		)
		if attempt >= a.cfg.MaxRetries {
			a.record(ctx, "error")
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(a.cfg.RetryBackoff(attempt + 1)):
		}
		if err := ctx.Err(); err != nil {
			a.record(ctx, "error")
			return err
		}
	}
}

func (a *AutomaticIntake) record(ctx context.Context, outcome string) {
	a.outcomes.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

func newOutcomeCounter(provider metric.MeterProvider) metric.Int64Counter {
	if provider == nil {
		provider = noop.NewMeterProvider()
	}
	counter, err := provider.Meter("github.com/eimsound/lazy-observe/internal/issueai").Int64Counter(
		"lazy_observe.issue_ai.automatic_outcomes",
		metric.WithDescription("Automatic Issue AI analyses by outcome."),
	)
	if err != nil {
		counter, _ = noop.NewMeterProvider().Meter("").Int64Counter("lazy_observe.issue_ai.automatic_outcomes")
	}
	return counter
}
