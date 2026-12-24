package issueai

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/eimsound/lazy-observe/internal/meta"
)

type Metrics struct {
	conflicts, takeovers, leaseLost, settlements, notices metric.Int64Counter
}

func NewMetrics(provider metric.MeterProvider) *Metrics {
	if provider == nil {
		provider = otel.GetMeterProvider()
	}
	meter := provider.Meter("github.com/eimsound/lazy-observe/internal/issueai")
	counter := func(name string) metric.Int64Counter {
		c, err := meter.Int64Counter("lazy_observe.issue_ai." + name)
		if err != nil {
			return noop.Int64Counter{}
		}
		return c
	}
	return &Metrics{
		conflicts:   counter("claim_conflicts"),
		takeovers:   counter("takeovers"),
		leaseLost:   counter("lease_lost"),
		settlements: counter("settlements"),
		notices:     counter("completion_notices"),
	}
}

func (m *Metrics) RecordCompletionNotice(ctx context.Context, outcome string) {
	switch outcome {
	case "pending", "enqueued", "skipped", "failed", "error", "already_enqueued", "already_skipped":
	default:
		outcome = "other"
	}
	m.notices.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

func (m *Metrics) conflict(ctx context.Context, reason string) {
	m.conflicts.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", reason)))
}

func (m *Metrics) settlement(ctx context.Context, outcome, class string) {
	m.settlements.Add(
		ctx,
		1,
		metric.WithAttributes(attribute.String("outcome", outcome), attribute.String("error_class", class)),
	)
}

func (m *Metrics) swept(ctx context.Context, source string, r meta.SweepIssueAIJobsResult) {
	record := func(c metric.Int64Counter, n int, outcome string) {
		if n > 0 {
			c.Add(
				ctx,
				int64(n),
				metric.WithAttributes(attribute.String("source", source), attribute.String("outcome", outcome)),
			)
		}
	}
	record(m.leaseLost, r.LeaseLostRequeued, "requeued")
	record(m.leaseLost, r.LeaseLostFailed, "failed")
	record(m.takeovers, r.LeaseLostRequeued+r.PrepareExpiredRequeued, "requeued")
	record(m.takeovers, r.LeaseLostFailed+r.PrepareExpiredFailed, "failed")
	record(m.takeovers, r.PendingExpiredCancelled, "pending_expired")
}
