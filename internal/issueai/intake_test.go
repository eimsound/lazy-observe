package issueai

import (
	"context"
	"errors"
	"maps"
	"math"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/meta"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

type automaticCreateFunc func(context.Context, meta.CreateAutomaticIssueAIJobInput) (meta.CreateIssueAIJobResult, error)

func (f automaticCreateFunc) CreateAutomaticIssueAIJob(
	ctx context.Context,
	in meta.CreateAutomaticIssueAIJobInput,
) (meta.CreateIssueAIJobResult, error) {
	return f(ctx, in)
}

func TestAutomaticIntakeRetries(t *testing.T) {
	change := errortrack.IssueChange{Kind: "new_issue", ProjectID: 1, IssueID: 2, LifecycleID: 3}
	transient := errors.New("store unavailable")
	for _, tc := range []struct {
		name                      string
		storeErr                  error
		failures, attempts, wakes int
		wantErr                   error
	}{
		{"last retry succeeds", meta.ErrIssueAIRetryableDeadlock, 3, 4, 1, nil},
		{"exhausted", transient, 4, 4, 0, transient},
		{"deleted", &meta.NotFoundError{Label: "issue"}, 1, 1, 0, nil},
		{"invalid", meta.ErrIssueAIInvalidInput, 1, 1, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, wakes, retries := 0, 0, 0
			intake := NewAutomaticIntake(AutomaticIntakeConfig{
				Store: automaticCreateFunc(
					func(_ context.Context, in meta.CreateAutomaticIssueAIJobInput) (meta.CreateIssueAIJobResult, error) {
						calls++
						if in.ProjectID != 1 || in.IssueID != 2 || in.LifecycleEventID != 3 {
							t.Fatalf("input=%+v", in)
						}
						if calls <= tc.failures {
							return meta.CreateIssueAIJobResult{}, tc.storeErr
						}
						return meta.CreateIssueAIJobResult{Outcome: meta.IssueAICreateOutcomeCreated}, nil
					},
				),
				OnCreated: func() { wakes++ },
				RetryBackoff: func(retry int) time.Duration {
					retries++
					if retry != retries {
						t.Fatalf("retry=%d", retry)
					}
					return 0
				},
			})
			err := intake.HandleIssueChange(t.Context(), change)
			if !errors.Is(err, tc.wantErr) || calls != tc.attempts || wakes != tc.wakes || retries != calls-1 {
				t.Fatalf("calls=%d retries=%d wakes=%d err=%v", calls, retries, wakes, err)
			}
		})
	}
}

func TestAutomaticIntakeFiltersAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	intake := NewAutomaticIntake(AutomaticIntakeConfig{
		Store: automaticCreateFunc(
			func(context.Context, meta.CreateAutomaticIssueAIJobInput) (meta.CreateIssueAIJobResult, error) {
				calls++
				cancel()
				return meta.CreateIssueAIJobResult{}, meta.ErrIssueAIRetryableDeadlock
			},
		),
		RetryBackoff: func(int) time.Duration { return time.Second },
	})
	for _, change := range []errortrack.IssueChange{
		{Kind: "regression", ProjectID: 1, IssueID: 2, LifecycleID: 3},
		{Kind: "reopened", ProjectID: 1, IssueID: 2, LifecycleID: 3},
		{Kind: "new_issue", ProjectID: 1, IssueID: 2},
		{Kind: "new_issue", ProjectID: 1, IssueID: 2, LifecycleID: math.MaxInt32 + 1},
		{Kind: "new_issue", ProjectID: 1, LifecycleID: 3},
		{Kind: "new_issue", IssueID: 2, LifecycleID: 3},
	} {
		if err := intake.HandleIssueChange(ctx, change); err != nil || calls != 0 {
			t.Fatalf("change=%+v calls=%d err=%v", change, calls, err)
		}
	}
	err := intake.HandleIssueChange(
		ctx,
		errortrack.IssueChange{Kind: "new_issue", ProjectID: 1, IssueID: 2, LifecycleID: 3},
	)
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestAutomaticIntakeOutcomes(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = provider.Shutdown(context.Background()) }()
	var outcome meta.CreateIssueAIJobOutcome
	wakes := 0
	intake := NewAutomaticIntake(AutomaticIntakeConfig{
		MeterProvider: provider,
		OnCreated:     func() { wakes++ },
		Store: automaticCreateFunc(
			func(context.Context, meta.CreateAutomaticIssueAIJobInput) (meta.CreateIssueAIJobResult, error) {
				if outcome == "" {
					return meta.CreateIssueAIJobResult{}, meta.ErrIssueAIRetryableDeadlock
				}
				return meta.CreateIssueAIJobResult{Outcome: outcome}, nil
			},
		),
		RetryBackoff: func(int) time.Duration { return 0 },
	})
	ctx := t.Context()
	change := errortrack.IssueChange{Kind: "new_issue", ProjectID: 1, IssueID: 2, LifecycleID: 3}
	if err := intake.HandleIssueChange(ctx, change); !errors.Is(err, meta.ErrIssueAIRetryableDeadlock) {
		t.Fatal(err)
	}
	for _, outcome = range []meta.CreateIssueAIJobOutcome{
		meta.IssueAICreateOutcomeCreated, meta.IssueAICreateOutcomeCoalesced, meta.IssueAICreateOutcomeDisabled,
		meta.IssueAICreateOutcomeProjectDisabled, meta.IssueAICreateOutcomeDuplicateLifecycleEvent, meta.IssueAICreateOutcomeDailyLimitReached,
	} {
		if err := intake.HandleIssueChange(ctx, change); err != nil || wakes != 1 {
			t.Fatalf("outcome=%s wakes=%d err=%v", outcome, wakes, err)
		}
	}
	change.LifecycleID = 0
	if err := intake.HandleIssueChange(ctx, change); err != nil {
		t.Fatal(err)
	}
	var data metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &data); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "lazy_observe.issue_ai.automatic_outcomes" {
				continue
			}
			for _, point := range m.Data.(metricdata.Sum[int64]).DataPoints {
				attrs := point.Attributes.ToSlice()
				if len(attrs) != 1 || attrs[0].Key != "outcome" {
					t.Fatal(attrs)
				}
				got[attrs[0].Value.AsString()] += point.Value
			}
		}
	}
	want := map[string]int64{
		"created":                   1,
		"coalesced":                 1,
		"ai_disabled":               1,
		"project_disabled":          1,
		"daily_limit_reached":       1,
		"duplicate_lifecycle_event": 1,
		"skipped_invalid":           1,
		"error":                     1,
	}
	if !maps.Equal(got, want) {
		t.Fatalf("outcomes=%v want=%v", got, want)
	}
}
