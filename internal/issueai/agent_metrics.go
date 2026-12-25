package issueai

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

type AgentMetrics struct {
	renewFailures, settlementRetries metric.Int64Counter
}

func NewAgentMetrics(provider metric.MeterProvider) *AgentMetrics {
	if provider == nil {
		provider = otel.GetMeterProvider()
	}
	meter := provider.Meter("github.com/eimsound/lazy-observe/internal/issueai")
	counter := func(name string) metric.Int64Counter {
		c, err := meter.Int64Counter("lazy_observe.issue_ai.agent." + name)
		if err != nil {
			return noop.Int64Counter{}
		}
		return c
	}
	return &AgentMetrics{renewFailures: counter("renew_failures"), settlementRetries: counter("settlement_retries")}
}

func (m *AgentMetrics) renewFailure(ctx context.Context, reason string) {
	switch reason {
	case "protocol_mismatch":
		return
	case "stale_epoch", "cancelled", "transient", "rejected", "unauthorized":
	default:
		reason = "other"
	}
	m.renewFailures.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", reason)))
}

func (m *AgentMetrics) settlementRetry(ctx context.Context, reason string) {
	switch reason {
	case "protocol_mismatch", "transient":
	default:
		reason = "network"
	}
	m.settlementRetries.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", reason)))
}
