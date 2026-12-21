package issueai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/query"
)

func totalRecordedWait(waits []time.Duration) time.Duration {
	var total time.Duration
	for _, d := range waits {
		total += d
	}
	return total
}

func assertExactBackendQueryCounts(
	t *testing.T,
	backend *snapshotTestBackend,
	wantEvents, wantTrace, wantTraceLogs, wantMetrics int64,
) {
	t.Helper()
	gotEvents := backend.eventQueryCalls.Load()
	gotTrace := backend.traceQueryCalls.Load()
	gotTraceLogs := backend.traceLogQueryCalls.Load()
	gotMetrics := backend.metricsQueryCalls.Load()
	gotTotal := backend.queryCalls.Load()
	wantTotal := wantEvents + wantTrace + wantTraceLogs + wantMetrics
	if gotEvents != wantEvents || gotTrace != wantTrace ||
		gotTraceLogs != wantTraceLogs || gotMetrics != wantMetrics || gotTotal != wantTotal {
		t.Fatalf(
			"query counts events=%d trace=%d trace_logs=%d metrics=%d total=%d; want events=%d trace=%d trace_logs=%d metrics=%d total=%d",
			gotEvents,
			gotTrace,
			gotTraceLogs,
			gotMetrics,
			gotTotal,
			wantEvents,
			wantTrace,
			wantTraceLogs,
			wantMetrics,
			wantTotal,
		)
	}
}

func assertVisibilityWaitContextError(t *testing.T, err error, wantCause error) {
	t.Helper()
	if !errors.Is(err, ErrContextUnavailable) || !errors.Is(err, wantCause) {
		t.Fatalf("err=%v want ErrContextUnavailable wrapping %v", err, wantCause)
	}
	var unavailErr *ContextUnavailableError
	if !errors.As(err, &unavailErr) {
		t.Fatalf("err=%v (%T) does not unwrap to *ContextUnavailableError", err, err)
	}
	if unavailErr.Stage != "visibility_wait" {
		t.Fatalf("ContextUnavailableError.Stage=%q want %q (err=%v)", unavailErr.Stage, "visibility_wait", err)
	}
	if !errors.Is(unavailErr.Cause, wantCause) {
		t.Fatalf("ContextUnavailableError.Cause=%v want %v", unavailErr.Cause, wantCause)
	}
	if errors.Is(wantCause, context.DeadlineExceeded) && errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v unexpectedly matched context.Canceled", err)
	}
	if errors.Is(wantCause, context.Canceled) && errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v unexpectedly matched context.DeadlineExceeded", err)
	}
}

// manualDeadlineContext is a deterministic, zero-sleep context rooted at
// context.Background() whose immutable Deadline() satisfies Go's context.Context
// contract while expiring on demand with context.DeadlineExceeded.
type manualDeadlineContext struct {
	context.Context
	mu       sync.Mutex
	done     chan struct{}
	expired  bool
	deadline time.Time
}

func newManualDeadlineContext() (*manualDeadlineContext, func()) {
	c := &manualDeadlineContext{
		Context:  context.Background(),
		done:     make(chan struct{}),
		deadline: time.Now().Add(time.Hour),
	}
	expire := func() {
		c.mu.Lock()
		if !c.expired {
			c.expired = true
			close(c.done)
		}
		c.mu.Unlock()
	}
	return c, expire
}

func (c *manualDeadlineContext) Deadline() (time.Time, bool) {
	return c.deadline, true
}

func (c *manualDeadlineContext) Done() <-chan struct{} {
	return c.done
}

func (c *manualDeadlineContext) Err() error {
	c.mu.Lock()
	expired := c.expired
	c.mu.Unlock()
	if expired {
		return context.DeadlineExceeded
	}
	return nil
}

func writeOccurrenceWithTrace(
	t *testing.T,
	writer *errortrack.VictoriaLogsWriter,
	proj meta.ProjectInfo,
	fp string,
	eventID string,
	at time.Time,
	traceID string,
) {
	t.Helper()
	ev := errortrack.Event{
		EventID:   eventID,
		Timestamp: at,
		Level:     "error",
		Exception: errortrack.Exception{Type: "VisErr", Value: "visibility test failure"},
	}
	if traceID != "" {
		ev.Contexts = &errortrack.Contexts{
			Trace: &errortrack.TraceContext{TraceID: traceID, SpanID: "span-root"},
		}
	}
	writeSingleEvent(t, writer, proj, fp, ev, nil)
}

func makePreCutoffTrace(traceID string, cutoff time.Time) testTraceData {
	return testTraceData{
		TraceID: traceID,
		Processes: map[string]struct {
			ServiceName string `json:"serviceName"`
		}{
			"p1": {ServiceName: "checkout-api"},
		},
		Spans: []testTraceSpan{
			{
				SpanID:        "span-vis-01",
				OperationName: "POST /api/v1/checkout/vis",
				ProcessID:     "p1",
				StartTime:     cutoff.Add(-10 * time.Second).UnixMicro(),
				Duration:      15000,
			},
		},
	}
}

type traceTimeoutQuerier struct {
	base       TelemetryQuerier
	traceCalls int
}

func (q *traceTimeoutQuerier) Query(
	ctx context.Context,
	project meta.ProjectInfo,
	signal query.Signal,
	path string,
	params url.Values,
) ([]byte, error) {
	if signal == query.SignalTraces {
		q.traceCalls++
		return nil, context.DeadlineExceeded
	}
	return q.base.Query(ctx, project, signal, path, params)
}

func TestSnapshotVisibilityTraceImmediateNoPause(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC))
	const traceID = "11111111111111111111111111111111"

	proj, _, claim := createIssueAndClaimJob(
		t, env, clock, "vis-trace-imm", "fp-vis-trace-imm", "VisTraceImm",
		testDefaultContextBudgetBytes, "idem-vis-trace-imm", "agent-vis",
	)
	backend := newSnapshotTestBackend()
	querier, writer := newTestStorageQuerierAndWriter(t, backend)
	writeOccurrenceWithTrace(
		t,
		writer,
		proj,
		"fp-vis-trace-imm",
		"ev-imm",
		claim.Job.ContextCutoffAt.Add(-time.Second),
		traceID,
	)
	backend.addTrace(proj.ID, makePreCutoffTrace(traceID, claim.Job.ContextCutoffAt))

	waitClock := newSnapshotAtomicClock(clock.Now())
	waiter := &fakeVisibilityWaiter{clock: waitClock}
	builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
		Store:            env.store,
		Querier:          querier,
		VisibilityWaiter: waiter,
		Now:              waitClock.Now,
	})

	res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
	if err != nil {
		t.Fatalf("EnsureContextSnapshot err=%v", err)
	}
	if waits := waiter.recorded(); len(waits) != 0 {
		t.Fatalf("expected 0 pauses when trace immediately visible, got %v", waits)
	}
	if !strings.Contains(res.Snapshot.ContextText, "span-vis-01") {
		t.Fatalf("expected trace span in snapshot:\n%s", res.Snapshot.ContextText)
	}
	if got := backend.eventQueryCalls.Load(); got != 2 {
		t.Fatalf("eventQueryCalls=%d want=2 (1 phase-1 probe + 1 build)", got)
	}
	if got := backend.traceQueryCalls.Load(); got != 2 {
		t.Fatalf("traceQueryCalls=%d want=2 (1 phase-2 probe + 1 build)", got)
	}
	assertManifestInvariants(
		t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-vis", claim.ClaimEpoch,
	)
}

func TestSnapshotVisibilityTraceAppearsAfterNotFoundPolls(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 21, 1, 5, 0, 0, time.UTC))
	const traceID = "22222222222222222222222222222222"
	const otherTraceID = "22222222222222222222222222222223"
	const otherSpanID = "span-other-trace-99"

	cases := []struct {
		name          string
		missingPolls  int64
		configure     func(b *snapshotTestBackend, cutoff time.Time)
		forbidSubstrs []string
	}{
		{
			name:         "real_404_body",
			missingPolls: 3,
			configure: func(b *snapshotTestBackend, _ time.Time) {
				b.tracesVisibleAfter = 4
			},
		},
		{
			name:         "minimal_404_body",
			missingPolls: 2,
			configure: func(b *snapshotTestBackend, _ time.Time) {
				b.onTraceCall = func(callNum int64, w http.ResponseWriter, _ *http.Request) bool {
					if callNum <= 2 {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusNotFound)
						_, _ = w.Write([]byte(`{"errors":[{"code":404,"msg":"trace not found"}]}`))
						return true
					}
					return false
				}
			},
		},
		{
			name:         "healthy_empty_data",
			missingPolls: 2,
			configure: func(b *snapshotTestBackend, _ time.Time) {
				b.onTraceCall = func(callNum int64, w http.ResponseWriter, _ *http.Request) bool {
					if callNum <= 2 {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"data":[]}`))
						return true
					}
					return false
				}
			},
		},
		{
			name:         "healthy_empty_spans_array",
			missingPolls: 2,
			configure: func(b *snapshotTestBackend, _ time.Time) {
				b.onTraceCall = func(callNum int64, w http.ResponseWriter, _ *http.Request) bool {
					if callNum <= 2 {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"data":[{"traceID":"` + traceID + `","spans":[]}]}`))
						return true
					}
					return false
				}
			},
		},
		{
			name:         "other_trace_id_spans_only",
			missingPolls: 2,
			configure: func(b *snapshotTestBackend, cutoff time.Time) {
				otherTrace := testTraceData{
					TraceID: otherTraceID,
					Processes: map[string]struct {
						ServiceName string `json:"serviceName"`
					}{
						"p1": {ServiceName: "other-service"},
					},
					Spans: []testTraceSpan{
						{
							SpanID:        otherSpanID,
							OperationName: "GET /api/v1/other-trace",
							ProcessID:     "p1",
							StartTime:     cutoff.Add(-5 * time.Second).UnixMicro(),
							Duration:      10000,
						},
					},
				}
				payload, err := json.Marshal(map[string]any{"data": []testTraceData{otherTrace}})
				if err != nil {
					t.Fatalf("marshal other trace: %v", err)
				}
				b.onTraceCall = func(callNum int64, w http.ResponseWriter, _ *http.Request) bool {
					if callNum <= 2 {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write(payload)
						return true
					}
					return false
				}
			},
			forbidSubstrs: []string{otherSpanID, otherTraceID, "other-service", "/api/v1/other-trace"},
		},
		{
			name:         "mixed_other_before_requested",
			missingPolls: 0,
			configure: func(b *snapshotTestBackend, cutoff time.Time) {
				otherTrace := testTraceData{
					TraceID: otherTraceID,
					Processes: map[string]struct {
						ServiceName string `json:"serviceName"`
					}{
						"p1": {ServiceName: "other-service"},
					},
					Spans: []testTraceSpan{
						{
							SpanID:        otherSpanID,
							OperationName: "GET /api/v1/other-trace",
							ProcessID:     "p1",
							StartTime:     cutoff.Add(-5 * time.Second).UnixMicro(),
							Duration:      10000,
						},
					},
				}
				requestedTrace := makePreCutoffTrace(traceID, cutoff)
				payload, err := json.Marshal(map[string]any{"data": []testTraceData{otherTrace, requestedTrace}})
				if err != nil {
					t.Fatalf("marshal mixed traces: %v", err)
				}
				b.onTraceCall = func(_ int64, w http.ResponseWriter, _ *http.Request) bool {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(payload)
					return true
				}
			},
			forbidSubstrs: []string{otherSpanID, otherTraceID, "other-service", "/api/v1/other-trace"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slug := "vis-trace-retry-" + tc.name
			fp := "fp-" + slug
			proj, _, claim := createIssueAndClaimJob(
				t, env, clock, slug, fp, "VisTraceRetry",
				testDefaultContextBudgetBytes, "idem-"+slug, "agent-vis",
			)
			backend := newSnapshotTestBackend()
			tc.configure(backend, claim.Job.ContextCutoffAt)
			querier, writer := newTestStorageQuerierAndWriter(t, backend)
			writeOccurrenceWithTrace(
				t, writer, proj, fp, "ev-"+tc.name, claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
			)
			backend.addTrace(proj.ID, makePreCutoffTrace(traceID, claim.Job.ContextCutoffAt))

			waitClock := newSnapshotAtomicClock(clock.Now())
			waiter := &fakeVisibilityWaiter{clock: waitClock}
			builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
				Store:            env.store,
				Querier:          querier,
				VisibilityWaiter: waiter,
				Now:              waitClock.Now,
			})

			res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
			if err != nil {
				t.Fatalf("EnsureContextSnapshot err=%v", err)
			}
			if !res.Created || countContextSnapshotRows(t, env, claim.Job.ID) != 1 {
				t.Fatalf("expected snapshot to be saved, created=%t rows=%d",
					res.Created, countContextSnapshotRows(t, env, claim.Job.ID))
			}
			waits := waiter.recorded()
			if int64(len(waits)) != tc.missingPolls {
				t.Fatalf("waits=%v len=%d want=%d", waits, len(waits), tc.missingPolls)
			}
			wantTotal := time.Duration(tc.missingPolls) * DefaultSnapshotVisibilityPollInterval
			if gotTotal := totalRecordedWait(
				waits,
			); gotTotal != wantTotal ||
				gotTotal >= DefaultSnapshotVisibilityWait {
				t.Fatalf("total wait=%v want=%v (< %v)", gotTotal, wantTotal, DefaultSnapshotVisibilityWait)
			}
			if !strings.Contains(res.Snapshot.ContextText, "span-vis-01") {
				t.Fatalf("expected trace span after polling:\n%s", res.Snapshot.ContextText)
			}
			for _, forbidden := range tc.forbidSubstrs {
				if strings.Contains(res.Snapshot.ContextText, forbidden) {
					t.Fatalf("snapshot must not contain unrelated trace token %q:\n%s",
						forbidden, res.Snapshot.ContextText)
				}
			}
			// Exact per-source counts:
			// events: 1 phase-1 probe + 1 build = 2
			// trace: (missingPolls + 1) phase-2 probes/hit + 1 build = missingPolls + 2
			// trace_logs: 1 build only (never polled during phase 2)
			// metrics: 2 build queries (error_rate + request_rate)
			assertExactBackendQueryCounts(t, backend, 2, tc.missingPolls+2, 1, 2)
			m := assertManifestInvariants(
				t,
				res.Snapshot,
				testDefaultContextBudgetBytes,
				claim.Job.ContextCutoffAt,
				"agent-vis",
				claim.ClaimEpoch,
			)
			if m.Categories[1].Reason != ContextOmissionReasonNone {
				t.Fatalf("Cat2 reason=%s want=none", m.Categories[1].Reason)
			}
		})
	}
}

func TestSnapshotVisibilityTraceNeverAppearsStopsAtBound(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 21, 1, 10, 0, 0, time.UTC))
	const traceID = "33333333333333333333333333333333"

	t.Run("missing_trace_no_logs", func(t *testing.T) {
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "vis-trace-miss", "fp-vis-trace-miss", "VisTraceMiss",
			testDefaultContextBudgetBytes, "idem-vis-trace-miss", "agent-vis",
		)
		backend := newSnapshotTestBackend()
		querier, writer := newTestStorageQuerierAndWriter(t, backend)
		writeOccurrenceWithTrace(
			t, writer, proj, "fp-vis-trace-miss", "ev-miss", claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
		)

		waitClock := newSnapshotAtomicClock(clock.Now())
		waiter := &fakeVisibilityWaiter{clock: waitClock}
		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:            env.store,
			Querier:          querier,
			VisibilityWaiter: waiter,
			Now:              waitClock.Now,
		})

		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("missing trace at deadline must proceed without error, got err=%v", err)
		}
		if !res.Created || countContextSnapshotRows(t, env, claim.Job.ID) != 1 {
			t.Fatalf("expected snapshot to be saved, created=%t rows=%d",
				res.Created, countContextSnapshotRows(t, env, claim.Job.ID))
		}
		waits := waiter.recorded()
		const wantPauses = int(DefaultSnapshotVisibilityWait / DefaultSnapshotVisibilityPollInterval)
		if len(waits) != wantPauses {
			t.Fatalf("pauses=%d want=%d (waits=%v)", len(waits), wantPauses, waits)
		}
		if gotTotal := totalRecordedWait(waits); gotTotal != DefaultSnapshotVisibilityWait {
			t.Fatalf("total wait=%v want=%v", gotTotal, DefaultSnapshotVisibilityWait)
		}
		// Exact per-source counts: 2 events (1 phase-1 + 1 build), 26 traces
		// (25 phase-2 probes + 1 build), 1 trace_log (build), 2 metrics (build).
		assertExactBackendQueryCounts(t, backend, 2, int64(wantPauses)+1, 1, 2)
		m := assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-vis", claim.ClaimEpoch,
		)
		if m.Categories[1].Reason != ContextOmissionReasonNoData || len(m.Categories[1].UnavailableSources) != 0 {
			t.Fatalf("Cat2=%+v want reason=no_data with empty unavailable_sources", m.Categories[1])
		}
	})

	t.Run("missing_trace_with_trace_logs", func(t *testing.T) {
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "vis-trace-miss-logs", "fp-vis-trace-miss-logs", "VisTraceMissLogs",
			testDefaultContextBudgetBytes, "idem-vis-trace-miss-logs", "agent-vis",
		)
		backend := newSnapshotTestBackend()
		querier, writer := newTestStorageQuerierAndWriter(t, backend)
		writeOccurrenceWithTrace(
			t, writer, proj, "fp-vis-trace-miss-logs", "ev-miss-logs",
			claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
		)
		backend.addTraceLogLine(
			proj.ID,
			`{"_time":"`+claim.Job.ContextCutoffAt.Add(-2*time.Second).
				UTC().
				Format(time.RFC3339Nano)+
				`","level":"error","trace_id":"`+traceID+`","message":"still got trace log"}`,
		)

		waitClock := newSnapshotAtomicClock(clock.Now())
		waiter := &fakeVisibilityWaiter{clock: waitClock}
		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:            env.store,
			Querier:          querier,
			VisibilityWaiter: waiter,
			Now:              waitClock.Now,
		})

		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("EnsureContextSnapshot err=%v", err)
		}
		const wantPauses = int(DefaultSnapshotVisibilityWait / DefaultSnapshotVisibilityPollInterval)
		if waits := waiter.recorded(); len(waits) != wantPauses ||
			totalRecordedWait(waits) != DefaultSnapshotVisibilityWait {
			t.Fatalf("waits=%v want %d pauses totaling %v", waits, wantPauses, DefaultSnapshotVisibilityWait)
		}
		assertExactBackendQueryCounts(t, backend, 2, int64(wantPauses)+1, 1, 2)
		m := assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-vis", claim.ClaimEpoch,
		)
		if m.Categories[1].Reason != ContextOmissionReasonNone || len(m.Categories[1].UnavailableSources) != 0 {
			t.Fatalf("Cat2=%+v want reason=none when trace logs exist", m.Categories[1])
		}
		if !strings.Contains(res.Snapshot.ContextText, "still got trace log") {
			t.Fatalf("missing trace log in snapshot:\n%s", res.Snapshot.ContextText)
		}
	})

	t.Run("non_multiple_bound_clamps_last_pause", func(t *testing.T) {
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "vis-trace-nonmult", "fp-vis-trace-nonmult", "VisTraceNonMult",
			testDefaultContextBudgetBytes, "idem-vis-trace-nonmult", "agent-vis",
		)
		backend := newSnapshotTestBackend()
		querier, writer := newTestStorageQuerierAndWriter(t, backend)
		writeOccurrenceWithTrace(
			t, writer, proj, "fp-vis-trace-nonmult", "ev-nonmult",
			claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
		)

		bound := 500 * time.Millisecond
		waitClock := newSnapshotAtomicClock(clock.Now())
		waiter := &fakeVisibilityWaiter{clock: waitClock}
		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:            env.store,
			Querier:          querier,
			VisibilityWait:   &bound,
			VisibilityWaiter: waiter,
			Now:              waitClock.Now,
		})

		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("EnsureContextSnapshot err=%v", err)
		}
		waits := waiter.recorded()
		if len(waits) != 3 ||
			waits[0] != 200*time.Millisecond ||
			waits[1] != 200*time.Millisecond ||
			waits[2] != 100*time.Millisecond {
			t.Fatalf("waits=%v want [200ms 200ms 100ms]", waits)
		}
		if gotTotal := totalRecordedWait(waits); gotTotal != bound {
			t.Fatalf("total wait=%v want=%v", gotTotal, bound)
		}
		// Exact per-source counts: 2 events, 4 traces (3 phase-2 probes + 1 build), 1 trace_log, 2 metrics.
		assertExactBackendQueryCounts(t, backend, 2, 4, 1, 2)
		m := assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-vis", claim.ClaimEpoch,
		)
		if m.Categories[1].Reason != ContextOmissionReasonNoData {
			t.Fatalf("Cat2 reason=%s want=no_data", m.Categories[1].Reason)
		}
	})

	t.Run("probe_crosses_shared_deadline", func(t *testing.T) {
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "vis-trace-probe-cross", "fp-vis-trace-probe-cross", "VisTraceProbeCross",
			testDefaultContextBudgetBytes, "idem-vis-trace-probe-cross", "agent-vis",
		)
		bound := 500 * time.Millisecond
		start := clock.Now()
		waitClock := newSnapshotAtomicClock(start)
		waiter := &fakeVisibilityWaiter{clock: waitClock}

		backend := newSnapshotTestBackend()
		backend.onTraceCall = func(callNum int64, w http.ResponseWriter, _ *http.Request) bool {
			switch callNum {
			case 1:
				// Probe 1 takes 150ms (remaining 350ms > 0) -> triggers 1 pause of 200ms (t=350ms).
				waitClock.Advance(150 * time.Millisecond)
			case 2:
				// Probe 2 starts at t=350ms (pre-probe remaining 150ms > 0) and takes 200ms,
				// crossing the 500ms bound (t=550ms, post-probe remaining -50ms <= 0).
				waitClock.Advance(200 * time.Millisecond)
			default:
				return false
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(testRealVictoriaTracesNotFoundBody))
			return true
		}
		querier, writer := newTestStorageQuerierAndWriter(t, backend)
		writeOccurrenceWithTrace(
			t, writer, proj, "fp-vis-trace-probe-cross", "ev-probe-cross",
			claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
		)

		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:            env.store,
			Querier:          querier,
			VisibilityWait:   &bound,
			VisibilityWaiter: waiter,
			Now:              waitClock.Now,
		})

		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("final probe crossing shared deadline must proceed without error, got err=%v", err)
		}
		if !res.Created || countContextSnapshotRows(t, env, claim.Job.ID) != 1 {
			t.Fatalf("expected snapshot to be saved, created=%t rows=%d",
				res.Created, countContextSnapshotRows(t, env, claim.Job.ID))
		}
		waits := waiter.recorded()
		if len(waits) != 1 || waits[0] != 200*time.Millisecond {
			t.Fatalf("waits=%v want [200ms] (no pause after probe crosses deadline)", waits)
		}
		if elapsed := waitClock.Now().Sub(start); elapsed != 550*time.Millisecond {
			t.Fatalf("simulated elapsed=%v want=550ms (150ms probe1 + 200ms pause + 200ms probe2)", elapsed)
		}
		// Exact per-source counts: 2 events (1 phase-1 + 1 build), 3 traces
		// (2 phase-2 probes + 1 build), 1 trace_log (build), 2 metrics (build).
		assertExactBackendQueryCounts(t, backend, 2, 3, 1, 2)
		m := assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-vis", claim.ClaimEpoch,
		)
		if m.Categories[1].Reason != ContextOmissionReasonNoData || len(m.Categories[1].UnavailableSources) != 0 {
			t.Fatalf("Cat2=%+v want reason=no_data with empty unavailable_sources", m.Categories[1])
		}
	})

	t.Run("probe_finishes_at_exact_shared_deadline", func(t *testing.T) {
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "vis-trace-probe-exact", "fp-vis-trace-probe-exact", "VisTraceProbeExact",
			testDefaultContextBudgetBytes, "idem-vis-trace-probe-exact", "agent-vis",
		)
		bound := 500 * time.Millisecond
		poll := 200 * time.Millisecond
		start := clock.Now()
		waitClock := newSnapshotAtomicClock(start)
		waiter := &fakeVisibilityWaiter{
			clock: waitClock,
			onWaitFn: func(_ context.Context, d time.Duration) error {
				return fmt.Errorf("unexpected waiter call with duration %v at exact shared deadline", d)
			},
		}

		backend := newSnapshotTestBackend()
		backend.onTraceCall = func(callNum int64, w http.ResponseWriter, _ *http.Request) bool {
			if callNum != 1 {
				return false
			}
			// First missing-trace probe advances the clock by the exact shared bound (500ms),
			// leaving post-probe remaining == 0.
			waitClock.Advance(bound)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(testRealVictoriaTracesNotFoundBody))
			return true
		}
		querier, writer := newTestStorageQuerierAndWriter(t, backend)
		writeOccurrenceWithTrace(
			t, writer, proj, "fp-vis-trace-probe-exact", "ev-probe-exact",
			claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
		)

		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:                  env.store,
			Querier:                querier,
			VisibilityWait:         &bound,
			VisibilityPollInterval: &poll,
			VisibilityWaiter:       waiter,
			Now:                    waitClock.Now,
		})

		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("probe finishing at exact shared deadline must proceed without error, got err=%v", err)
		}
		if !res.Created || countContextSnapshotRows(t, env, claim.Job.ID) != 1 {
			t.Fatalf("expected snapshot to be saved, created=%t rows=%d",
				res.Created, countContextSnapshotRows(t, env, claim.Job.ID))
		}
		if waits := waiter.recorded(); len(waits) != 0 {
			t.Fatalf("waits=%v want [] (no waiter call at exact shared deadline)", waits)
		}
		if elapsed := waitClock.Now().Sub(start); elapsed != bound {
			t.Fatalf("simulated elapsed=%v want=%v", elapsed, bound)
		}
		// Exact per-source counts: 2 events (1 phase-1 + 1 build), 2 traces
		// (1 phase-2 probe + 1 build), 1 trace_log (build), 2 metrics (build).
		assertExactBackendQueryCounts(t, backend, 2, 2, 1, 2)
		m := assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-vis", claim.ClaimEpoch,
		)
		if m.Categories[1].Reason != ContextOmissionReasonNoData || len(m.Categories[1].UnavailableSources) != 0 {
			t.Fatalf("Cat2=%+v want reason=no_data with empty unavailable_sources", m.Categories[1])
		}
	})
}

func TestSnapshotVisibilityTraceUnavailableEndsWaitImmediately(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 21, 1, 15, 0, 0, time.UTC))
	const traceID = "44444444444444444444444444444444"

	t.Run("http_500", func(t *testing.T) {
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "vis-trace-500", "fp-vis-trace-500", "VisTrace500",
			testDefaultContextBudgetBytes, "idem-vis-trace-500", "agent-vis",
		)
		backend := newSnapshotTestBackend()
		body := `internal error`
		backend.rawTraceBody = &body
		backend.rawTraceStatus = http.StatusInternalServerError
		querier, writer := newTestStorageQuerierAndWriter(t, backend)
		writeOccurrenceWithTrace(
			t, writer, proj, "fp-vis-trace-500", "ev-500", claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
		)

		waitClock := newSnapshotAtomicClock(clock.Now())
		waiter := &fakeVisibilityWaiter{clock: waitClock}
		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:            env.store,
			Querier:          querier,
			VisibilityWaiter: waiter,
			Now:              waitClock.Now,
		})

		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("EnsureContextSnapshot err=%v", err)
		}
		if waits := waiter.recorded(); len(waits) != 0 {
			t.Fatalf("HTTP 500 must end wait immediately without pausing, got waits=%v", waits)
		}
		if got := backend.traceQueryCalls.Load(); got != 2 {
			t.Fatalf("traceQueryCalls=%d want=2 (1 phase-2 probe + 1 build)", got)
		}
		m := assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-vis", claim.ClaimEpoch,
		)
		if m.Categories[1].Reason != ContextOmissionReasonSourceUnavailable ||
			len(m.Categories[1].UnavailableSources) != 1 ||
			m.Categories[1].UnavailableSources[0] != ContextSourceTrace {
			t.Fatalf("Cat2=%+v want source_unavailable [trace]", m.Categories[1])
		}
	})

	t.Run("malformed_200_body", func(t *testing.T) {
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "vis-trace-malformed", "fp-vis-trace-malformed", "VisTraceMalformed",
			testDefaultContextBudgetBytes, "idem-vis-trace-malformed", "agent-vis",
		)
		backend := newSnapshotTestBackend()
		body := `<html><body>502 Bad Gateway</body></html>`
		backend.rawTraceBody = &body
		backend.rawTraceStatus = http.StatusOK
		querier, writer := newTestStorageQuerierAndWriter(t, backend)
		writeOccurrenceWithTrace(
			t, writer, proj, "fp-vis-trace-malformed", "ev-malformed",
			claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
		)

		waitClock := newSnapshotAtomicClock(clock.Now())
		waiter := &fakeVisibilityWaiter{clock: waitClock}
		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:            env.store,
			Querier:          querier,
			VisibilityWaiter: waiter,
			Now:              waitClock.Now,
		})

		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("EnsureContextSnapshot err=%v", err)
		}
		if waits := waiter.recorded(); len(waits) != 0 {
			t.Fatalf("malformed 200 body must end wait immediately without pausing, got waits=%v", waits)
		}
		if got := backend.traceQueryCalls.Load(); got != 2 {
			t.Fatalf("traceQueryCalls=%d want=2 (1 phase-2 probe + 1 build)", got)
		}
		m := assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-vis", claim.ClaimEpoch,
		)
		if m.Categories[1].Reason != ContextOmissionReasonSourceUnavailable ||
			len(m.Categories[1].UnavailableSources) != 1 ||
			m.Categories[1].UnavailableSources[0] != ContextSourceTrace {
			t.Fatalf("Cat2=%+v want source_unavailable [trace]", m.Categories[1])
		}
	})

	t.Run("backend_timeout_while_caller_alive", func(t *testing.T) {
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "vis-trace-timeout", "fp-vis-trace-timeout", "VisTraceTimeout",
			testDefaultContextBudgetBytes, "idem-vis-trace-timeout", "agent-vis",
		)
		backend := newSnapshotTestBackend()
		baseQuerier, writer := newTestStorageQuerierAndWriter(t, backend)
		writeOccurrenceWithTrace(
			t, writer, proj, "fp-vis-trace-timeout", "ev-timeout",
			claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
		)

		timeoutQuerier := &traceTimeoutQuerier{base: baseQuerier}
		waitClock := newSnapshotAtomicClock(clock.Now())
		waiter := &fakeVisibilityWaiter{clock: waitClock}
		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:            env.store,
			Querier:          timeoutQuerier,
			VisibilityWaiter: waiter,
			Now:              waitClock.Now,
		})

		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("backend timeout with live caller ctx must proceed, got err=%v", err)
		}
		if waits := waiter.recorded(); len(waits) != 0 {
			t.Fatalf("backend timeout must end wait immediately, got waits=%v", waits)
		}
		if timeoutQuerier.traceCalls != 2 {
			t.Fatalf("traceCalls=%d want=2 (1 phase-2 probe + 1 build)", timeoutQuerier.traceCalls)
		}
		m := assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-vis", claim.ClaimEpoch,
		)
		if m.Categories[1].Reason != ContextOmissionReasonSourceUnavailable ||
			len(m.Categories[1].UnavailableSources) != 1 ||
			m.Categories[1].UnavailableSources[0] != ContextSourceTrace {
			t.Fatalf("Cat2=%+v want source_unavailable [trace]", m.Categories[1])
		}
	})
}

func TestSnapshotVisibilitySkipsPhase2WithoutValidTraceID(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 21, 1, 20, 0, 0, time.UTC))

	cases := []struct {
		name    string
		traceID string
	}{
		{"no_trace_id", ""},
		{"invalid_trace_id", "not-a-valid-trace-id/../../etc"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slug := "vis-skip-" + tc.name
			fp := "fp-" + slug
			proj, _, claim := createIssueAndClaimJob(
				t, env, clock, slug, fp, "VisSkip",
				testDefaultContextBudgetBytes, "idem-"+slug, "agent-vis",
			)
			backend := newSnapshotTestBackend()
			querier, writer := newTestStorageQuerierAndWriter(t, backend)
			writeOccurrenceWithTrace(
				t, writer, proj, fp, "ev-"+tc.name, claim.Job.ContextCutoffAt.Add(-time.Second), tc.traceID,
			)

			waitClock := newSnapshotAtomicClock(clock.Now())
			waiter := &fakeVisibilityWaiter{clock: waitClock}
			builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
				Store:            env.store,
				Querier:          querier,
				VisibilityWaiter: waiter,
				Now:              waitClock.Now,
			})

			res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
			if err != nil {
				t.Fatalf("EnsureContextSnapshot err=%v", err)
			}
			if waits := waiter.recorded(); len(waits) != 0 {
				t.Fatalf("expected 0 pauses, got %v", waits)
			}
			if got := backend.traceQueryCalls.Load(); got != 0 {
				t.Fatalf("expected 0 trace requests, got %d", got)
			}
			m := assertManifestInvariants(
				t,
				res.Snapshot,
				testDefaultContextBudgetBytes,
				claim.Job.ContextCutoffAt,
				"agent-vis",
				claim.ClaimEpoch,
			)
			if m.Categories[1].Reason != ContextOmissionReasonNoTrace {
				t.Fatalf("Cat2 reason=%s want=no_trace", m.Categories[1].Reason)
			}
		})
	}
}

func TestSnapshotVisibilitySharedDeadlineAcrossBothPhases(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 21, 1, 25, 0, 0, time.UTC))
	const traceID = "55555555555555555555555555555555"

	t.Run("k_phase1_and_m_phase2_within_bound", func(t *testing.T) {
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "vis-shared-km", "fp-vis-shared-km", "VisSharedKM",
			testDefaultContextBudgetBytes, "idem-vis-shared-km", "agent-vis",
		)
		backend := newSnapshotTestBackend()
		backend.eventsVisibleAfter = 3 // K = 2 pauses (400ms)
		backend.tracesVisibleAfter = 3 // M = 2 pauses (400ms)
		querier, writer := newTestStorageQuerierAndWriter(t, backend)
		writeOccurrenceWithTrace(
			t, writer, proj, "fp-vis-shared-km", "ev-km", claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
		)
		backend.addTrace(proj.ID, makePreCutoffTrace(traceID, claim.Job.ContextCutoffAt))

		bound := time.Second
		waitClock := newSnapshotAtomicClock(clock.Now())
		waiter := &fakeVisibilityWaiter{clock: waitClock}
		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:            env.store,
			Querier:          querier,
			VisibilityWait:   &bound,
			VisibilityWaiter: waiter,
			Now:              waitClock.Now,
		})

		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("EnsureContextSnapshot err=%v", err)
		}
		waits := waiter.recorded()
		if len(waits) != 4 || totalRecordedWait(waits) != 800*time.Millisecond {
			t.Fatalf("waits=%v total=%v want 4 pauses totaling 800ms", waits, totalRecordedWait(waits))
		}
		if got := backend.eventQueryCalls.Load(); got != 4 {
			t.Fatalf("eventQueryCalls=%d want=4 (3 phase-1 + 1 build)", got)
		}
		if !strings.Contains(res.Snapshot.ContextText, "span-vis-01") {
			t.Fatalf("missing trace span in snapshot:\n%s", res.Snapshot.ContextText)
		}
		assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-vis", claim.ClaimEpoch,
		)
	})

	t.Run("phase1_partial_then_phase2_capped_by_shared_deadline", func(t *testing.T) {
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "vis-shared-cap", "fp-vis-shared-cap", "VisSharedCap",
			testDefaultContextBudgetBytes, "idem-vis-shared-cap", "agent-vis",
		)
		backend := newSnapshotTestBackend()
		backend.eventsVisibleAfter = 4 // K = 3 pauses (600ms), leaving 400ms (2 pauses) for phase 2
		querier, writer := newTestStorageQuerierAndWriter(t, backend)
		writeOccurrenceWithTrace(
			t, writer, proj, "fp-vis-shared-cap", "ev-cap", claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
		)

		bound := time.Second
		waitClock := newSnapshotAtomicClock(clock.Now())
		waiter := &fakeVisibilityWaiter{clock: waitClock}
		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:            env.store,
			Querier:          querier,
			VisibilityWait:   &bound,
			VisibilityWaiter: waiter,
			Now:              waitClock.Now,
		})

		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("EnsureContextSnapshot err=%v", err)
		}
		waits := waiter.recorded()
		if len(waits) != 5 || totalRecordedWait(waits) != bound {
			t.Fatalf("shared deadline violated: waits=%v total=%v want 5 pauses totaling %v",
				waits, totalRecordedWait(waits), bound)
		}
		if got := backend.eventQueryCalls.Load(); got != 5 {
			t.Fatalf("eventQueryCalls=%d want=5 (4 phase-1 + 1 build)", got)
		}
		if got := backend.traceQueryCalls.Load(); got != 3 {
			t.Fatalf("traceQueryCalls=%d want=3 (2 phase-2 + 1 build)", got)
		}
		m := assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-vis", claim.ClaimEpoch,
		)
		if m.Categories[1].Reason != ContextOmissionReasonNoData {
			t.Fatalf("Cat2 reason=%s want=no_data", m.Categories[1].Reason)
		}
	})

	t.Run("phase1_consumes_entire_bound_phase2_does_not_poll", func(t *testing.T) {
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "vis-shared-full1", "fp-vis-shared-full1", "VisSharedFull1",
			testDefaultContextBudgetBytes, "idem-vis-shared-full1", "agent-vis",
		)
		backend := newSnapshotTestBackend()
		backend.eventsVisibleAfter = 3 // 2 pauses = 400ms == entire bound
		var seqMu sync.Mutex
		var signalSeq []string
		backend.onQuery = func(signal string, _ string, _ url.Values) {
			seqMu.Lock()
			signalSeq = append(signalSeq, signal)
			seqMu.Unlock()
		}
		querier, writer := newTestStorageQuerierAndWriter(t, backend)
		writeOccurrenceWithTrace(
			t, writer, proj, "fp-vis-shared-full1", "ev-full1", claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
		)

		bound := 400 * time.Millisecond
		waitClock := newSnapshotAtomicClock(clock.Now())
		waiter := &fakeVisibilityWaiter{clock: waitClock}
		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:            env.store,
			Querier:          querier,
			VisibilityWait:   &bound,
			VisibilityWaiter: waiter,
			Now:              waitClock.Now,
		})

		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("EnsureContextSnapshot err=%v", err)
		}
		waits := waiter.recorded()
		if len(waits) != 2 || totalRecordedWait(waits) != bound {
			t.Fatalf("waits=%v total=%v want 2 pauses totaling %v", waits, totalRecordedWait(waits), bound)
		}
		if got := backend.traceQueryCalls.Load(); got != 1 {
			t.Fatalf("phase 2 must not poll when bound exhausted: traceQueryCalls=%d want=1 (build only)", got)
		}
		// Verify sequence: 3 phase-1 event probes, then build's event fetch, then build's trace fetch.
		seqMu.Lock()
		gotSeq := append([]string(nil), signalSeq...)
		seqMu.Unlock()
		if len(gotSeq) < 5 ||
			gotSeq[0] != "events" || gotSeq[1] != "events" || gotSeq[2] != "events" ||
			gotSeq[3] != "events" || gotSeq[4] != "trace" {
			t.Fatalf("unexpected signal sequence %v: expected 3 wait events, then build events + trace", gotSeq)
		}
		assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-vis", claim.ClaimEpoch,
		)
	})
}

func TestSnapshotVisibilityZeroBoundSkipsAllPolling(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 21, 1, 30, 0, 0, time.UTC))
	const traceID = "66666666666666666666666666666666"

	proj, _, claim := createIssueAndClaimJob(
		t, env, clock, "vis-zero", "fp-vis-zero", "VisZero",
		testDefaultContextBudgetBytes, "idem-vis-zero", "agent-vis",
	)
	backend := newSnapshotTestBackend()
	querier, writer := newTestStorageQuerierAndWriter(t, backend)
	writeOccurrenceWithTrace(
		t, writer, proj, "fp-vis-zero", "ev-zero", claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
	)
	backend.addTrace(proj.ID, makePreCutoffTrace(traceID, claim.Job.ContextCutoffAt))

	zeroWait := time.Duration(0)
	waiter := &fakeVisibilityWaiter{
		onWaitFn: func(context.Context, time.Duration) error {
			t.Fatalf("VisibilityWaiter must not be called when VisibilityWait is 0")
			return nil
		},
	}
	builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
		Store:            env.store,
		Querier:          querier,
		VisibilityWait:   &zeroWait,
		VisibilityWaiter: waiter,
	})

	res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
	if err != nil {
		t.Fatalf("EnsureContextSnapshot err=%v", err)
	}
	if got := backend.eventQueryCalls.Load(); got != 1 {
		t.Fatalf("zero bound eventQueryCalls=%d want=1 (build only)", got)
	}
	if got := backend.traceQueryCalls.Load(); got != 1 {
		t.Fatalf("zero bound traceQueryCalls=%d want=1 (build only)", got)
	}
	if !strings.Contains(res.Snapshot.ContextText, "span-vis-01") {
		t.Fatalf("missing trace span in zero-bound build:\n%s", res.Snapshot.ContextText)
	}
	assertManifestInvariants(
		t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-vis", claim.ClaimEpoch,
	)
}

func TestSnapshotVisibilityCallerCancelDuringPhase2(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 21, 1, 35, 0, 0, time.UTC))
	const traceID = "77777777777777777777777777777777"

	t.Run("cancel_during_waiter", func(t *testing.T) {
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "vis-cancel-p2-wait", "fp-vis-cancel-p2-wait", "VisCancelP2Wait",
			testDefaultContextBudgetBytes, "idem-vis-cancel-p2-wait", "agent-vis",
		)
		backend := newSnapshotTestBackend()
		querier, writer := newTestStorageQuerierAndWriter(t, backend)
		writeOccurrenceWithTrace(
			t, writer, proj, "fp-vis-cancel-p2-wait", "ev-cancel-w",
			claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
		)

		beforeGoroutines := runtime.NumGoroutine()
		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		waitClock := newSnapshotAtomicClock(clock.Now())
		waiter := &fakeVisibilityWaiter{
			clock: waitClock,
			onWaitFn: func(context.Context, time.Duration) error {
				cancel()
				return context.Canceled
			},
		}
		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:            env.store,
			Querier:          querier,
			VisibilityWaiter: waiter,
			Now:              waitClock.Now,
		})

		_, err := builder.EnsureContextSnapshot(cancelCtx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		assertVisibilityWaitContextError(t, err, context.Canceled)
		if waits := waiter.recorded(); len(waits) != 1 {
			t.Fatalf("waits=%v want exactly 1 wait call", waits)
		}
		if rows := countContextSnapshotRows(t, env, claim.Job.ID); rows != 0 {
			t.Fatalf("rows=%d want=0 after cancel", rows)
		}
		// Only phase-1 occurrence probe + 1 phase-2 trace probe; no build requests.
		assertExactBackendQueryCounts(t, backend, 1, 1, 0, 0)
		runtime.Gosched()
		if after := runtime.NumGoroutine(); after > beforeGoroutines+4 {
			t.Fatalf("unexpected goroutine growth: before=%d after=%d", beforeGoroutines, after)
		}
	})

	t.Run("cancel_during_trace_probe", func(t *testing.T) {
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "vis-cancel-p2-probe", "fp-vis-cancel-p2-probe", "VisCancelP2Probe",
			testDefaultContextBudgetBytes, "idem-vis-cancel-p2-probe", "agent-vis",
		)
		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		backend := newSnapshotTestBackend()
		backend.onTraceCall = func(_ int64, w http.ResponseWriter, _ *http.Request) bool {
			cancel()
			http.Error(w, "unavailable", http.StatusInternalServerError)
			return true
		}
		querier, writer := newTestStorageQuerierAndWriter(t, backend)
		writeOccurrenceWithTrace(
			t, writer, proj, "fp-vis-cancel-p2-probe", "ev-cancel-p",
			claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
		)

		waitClock := newSnapshotAtomicClock(clock.Now())
		waiter := &fakeVisibilityWaiter{clock: waitClock}
		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:            env.store,
			Querier:          querier,
			VisibilityWaiter: waiter,
			Now:              waitClock.Now,
		})

		_, err := builder.EnsureContextSnapshot(cancelCtx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		assertVisibilityWaitContextError(t, err, context.Canceled)
		if waits := waiter.recorded(); len(waits) != 0 {
			t.Fatalf("expected 0 pauses after probe cancel, got %v", waits)
		}
		// Must abort inside visibility_wait immediately after the cancelled probe:
		// 1 phase-1 occurrence query + 1 cancelled phase-2 trace probe; 0 further requests.
		assertExactBackendQueryCounts(t, backend, 1, 1, 0, 0)
		if rows := countContextSnapshotRows(t, env, claim.Job.ID); rows != 0 {
			t.Fatalf("rows=%d want=0 after probe cancel", rows)
		}
	})

	t.Run("deadline_exceeded_during_phase2", func(t *testing.T) {
		t.Run("waiter", func(t *testing.T) {
			proj, _, claim := createIssueAndClaimJob(
				t, env, clock, "vis-deadline-p2-wait", "fp-vis-deadline-p2-wait", "VisDeadlineP2Wait",
				testDefaultContextBudgetBytes, "idem-vis-deadline-p2-wait", "agent-vis-dl",
			)
			backend := newSnapshotTestBackend()
			querier, writer := newTestStorageQuerierAndWriter(t, backend)
			writeOccurrenceWithTrace(
				t, writer, proj, "fp-vis-deadline-p2-wait", "ev-dl-wait",
				claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
			)

			dlCtx, expire := newManualDeadlineContext()
			defer expire()
			dlBefore, okBefore := dlCtx.Deadline()
			if dlCtx.Err() != nil {
				t.Fatalf("dlCtx.Err()=%v before expiry, want nil", dlCtx.Err())
			}
			waitClock := newSnapshotAtomicClock(clock.Now())
			waiter := &fakeVisibilityWaiter{
				clock: waitClock,
				onWaitFn: func(wctx context.Context, _ time.Duration) error {
					expire()
					return wctx.Err()
				},
			}
			builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
				Store:            env.store,
				Querier:          querier,
				VisibilityWaiter: waiter,
				Now:              waitClock.Now,
			})

			_, err := builder.EnsureContextSnapshot(dlCtx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
			dlAfter, okAfter := dlCtx.Deadline()
			if !okBefore || !okAfter || !dlBefore.Equal(dlAfter) {
				t.Fatalf("Deadline() changed across expiry: before=(%v,%t) after=(%v,%t)",
					dlBefore, okBefore, dlAfter, okAfter)
			}
			if !errors.Is(dlCtx.Err(), context.DeadlineExceeded) {
				t.Fatalf("dlCtx.Err()=%v want context.DeadlineExceeded", dlCtx.Err())
			}
			assertVisibilityWaitContextError(t, err, context.DeadlineExceeded)
			if waits := waiter.recorded(); len(waits) != 1 {
				t.Fatalf("waits=%v want exactly 1 wait call", waits)
			}
			assertExactBackendQueryCounts(t, backend, 1, 1, 0, 0)
			if rows := countContextSnapshotRows(t, env, claim.Job.ID); rows != 0 {
				t.Fatalf("rows=%d want=0 after deadline exceeded during waiter", rows)
			}
		})

		t.Run("trace_probe", func(t *testing.T) {
			proj, _, claim := createIssueAndClaimJob(
				t, env, clock, "vis-deadline-p2-probe", "fp-vis-deadline-p2-probe", "VisDeadlineP2Probe",
				testDefaultContextBudgetBytes, "idem-vis-deadline-p2-probe", "agent-vis-dl",
			)
			dlCtx, expire := newManualDeadlineContext()
			defer expire()
			dlBefore, okBefore := dlCtx.Deadline()
			if dlCtx.Err() != nil {
				t.Fatalf("dlCtx.Err()=%v before expiry, want nil", dlCtx.Err())
			}

			backend := newSnapshotTestBackend()
			backend.onTraceCall = func(_ int64, w http.ResponseWriter, _ *http.Request) bool {
				expire()
				http.Error(w, "unavailable", http.StatusInternalServerError)
				return true
			}
			querier, writer := newTestStorageQuerierAndWriter(t, backend)
			writeOccurrenceWithTrace(
				t, writer, proj, "fp-vis-deadline-p2-probe", "ev-dl-probe",
				claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
			)

			waitClock := newSnapshotAtomicClock(clock.Now())
			waiter := &fakeVisibilityWaiter{clock: waitClock}
			builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
				Store:            env.store,
				Querier:          querier,
				VisibilityWaiter: waiter,
				Now:              waitClock.Now,
			})

			_, err := builder.EnsureContextSnapshot(dlCtx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
			dlAfter, okAfter := dlCtx.Deadline()
			if !okBefore || !okAfter || !dlBefore.Equal(dlAfter) {
				t.Fatalf("Deadline() changed across expiry: before=(%v,%t) after=(%v,%t)",
					dlBefore, okBefore, dlAfter, okAfter)
			}
			if !errors.Is(dlCtx.Err(), context.DeadlineExceeded) {
				t.Fatalf("dlCtx.Err()=%v want context.DeadlineExceeded", dlCtx.Err())
			}
			assertVisibilityWaitContextError(t, err, context.DeadlineExceeded)
			if waits := waiter.recorded(); len(waits) != 0 {
				t.Fatalf("expected 0 pauses after probe deadline expiry, got %v", waits)
			}
			assertExactBackendQueryCounts(t, backend, 1, 1, 0, 0)
			if rows := countContextSnapshotRows(t, env, claim.Job.ID); rows != 0 {
				t.Fatalf("rows=%d want=0 after deadline exceeded during trace probe", rows)
			}
		})
	})
}

func TestSnapshotVisibilityStoredSnapshotSkipsWaitAndTrace(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 21, 1, 40, 0, 0, time.UTC))
	const traceID = "88888888888888888888888888888888"

	proj, _, claim := createIssueAndClaimJob(
		t, env, clock, "vis-reuse", "fp-vis-reuse", "VisReuse",
		testDefaultContextBudgetBytes, "idem-vis-reuse", "agent-vis",
	)
	backend := newSnapshotTestBackend()
	querier, writer := newTestStorageQuerierAndWriter(t, backend)
	writeOccurrenceWithTrace(
		t, writer, proj, "fp-vis-reuse", "ev-reuse", claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
	)
	backend.addTrace(proj.ID, makePreCutoffTrace(traceID, claim.Job.ContextCutoffAt))

	zeroWait := time.Duration(0)
	firstBuilder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
		Store:          env.store,
		Querier:        querier,
		VisibilityWait: &zeroWait,
	})
	firstRes, err := firstBuilder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
	if err != nil || !firstRes.Created {
		t.Fatalf("first EnsureContextSnapshot created=%t err=%v", firstRes.Created, err)
	}

	backend.queryCalls.Store(0)
	backend.eventQueryCalls.Store(0)
	backend.traceQueryCalls.Store(0)

	waiter := &fakeVisibilityWaiter{
		onWaitFn: func(context.Context, time.Duration) error {
			t.Fatalf("waiter must not be called when snapshot already exists")
			return nil
		},
	}
	reuseBuilder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
		Store:            env.store,
		Querier:          querier,
		VisibilityWaiter: waiter,
	})
	reuseRes, err := reuseBuilder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
	if err != nil {
		t.Fatalf("reuse EnsureContextSnapshot err=%v", err)
	}
	if reuseRes.Created {
		t.Fatalf("expected Created=false on stored snapshot reuse")
	}
	if backend.queryCalls.Load() != 0 || backend.eventQueryCalls.Load() != 0 || backend.traceQueryCalls.Load() != 0 {
		t.Fatalf("stored snapshot reuse must make zero queries, got total=%d events=%d trace=%d",
			backend.queryCalls.Load(), backend.eventQueryCalls.Load(), backend.traceQueryCalls.Load())
	}
	if reuseRes.Snapshot.ContextText != firstRes.Snapshot.ContextText ||
		!bytes.Equal(reuseRes.Snapshot.OmissionManifest, firstRes.Snapshot.OmissionManifest) {
		t.Fatalf("reused snapshot diverged from stored snapshot")
	}
}

func TestSnapshotVisibilityPostCutoffSpansCountAsVisible(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 21, 1, 45, 0, 0, time.UTC))
	const traceID = "99999999999999999999999999999999"

	proj, _, claim := createIssueAndClaimJob(
		t, env, clock, "vis-postcutoff-span", "fp-vis-postcutoff-span", "VisPostCutoffSpan",
		testDefaultContextBudgetBytes, "idem-vis-postcutoff-span", "agent-vis",
	)
	backend := newSnapshotTestBackend()
	querier, writer := newTestStorageQuerierAndWriter(t, backend)
	cutoff := claim.Job.ContextCutoffAt
	writeOccurrenceWithTrace(
		t,
		writer,
		proj,
		"fp-vis-postcutoff-span",
		"ev-postspan",
		cutoff.Add(-time.Second),
		traceID,
	)
	backend.addTrace(proj.ID, testTraceData{
		TraceID: traceID,
		Processes: map[string]struct {
			ServiceName string `json:"serviceName"`
		}{
			"p1": {ServiceName: "checkout-api"},
		},
		Spans: []testTraceSpan{
			{
				SpanID:        "span-at-cutoff",
				OperationName: "POST /at-cutoff",
				ProcessID:     "p1",
				StartTime:     cutoff.Add(-10 * time.Microsecond).UnixMicro(),
				Duration:      10,
			},
			{
				SpanID:        "span-after-cutoff",
				OperationName: "POST /after-cutoff",
				ProcessID:     "p1",
				StartTime:     cutoff.Add(time.Second).UnixMicro(),
				Duration:      1000,
			},
		},
	})

	waitClock := newSnapshotAtomicClock(clock.Now())
	waiter := &fakeVisibilityWaiter{clock: waitClock}
	builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
		Store:            env.store,
		Querier:          querier,
		VisibilityWaiter: waiter,
		Now:              waitClock.Now,
	})

	res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
	if err != nil {
		t.Fatalf("EnsureContextSnapshot err=%v", err)
	}
	if waits := waiter.recorded(); len(waits) != 0 {
		t.Fatalf("trace with post-cutoff spans is already visible and must not pause, got waits=%v", waits)
	}
	if strings.Contains(res.Snapshot.ContextText, "span-at-cutoff") ||
		strings.Contains(res.Snapshot.ContextText, "span-after-cutoff") {
		t.Fatalf("post-cutoff spans must not enter snapshot:\n%s", res.Snapshot.ContextText)
	}
	m := assertManifestInvariants(
		t, res.Snapshot, testDefaultContextBudgetBytes, cutoff, "agent-vis", claim.ClaimEpoch,
	)
	if m.Categories[1].CandidateItems != 0 || m.Categories[1].Reason != ContextOmissionReasonNoData {
		t.Fatalf("Cat2=%+v want 0 candidates and no_data", m.Categories[1])
	}
}

func TestSnapshotVisibilityPollingMatchesZeroBoundManifestByteForByte(t *testing.T) {
	ctx := context.Background()
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 21, 1, 50, 0, 0, time.UTC))
	const traceID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	buildOnce := func(t *testing.T, env snapshotDialectEnv, slug string, withPolling bool) meta.IssueAIContextSnapshot {
		t.Helper()
		fp := "fp-vis-clean-same"
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, slug, fp, "VisClean",
			testDefaultContextBudgetBytes, "idem-"+slug, "agent-vis",
		)
		cutoff := claim.Job.ContextCutoffAt
		backend := newSnapshotTestBackend()

		// Dirty trace JSON wire payload containing raw NUL and invalid UTF-8 bytes so
		// any cleaning accumulator passed during visibility polling would inflate counters.
		tracePayload, err := json.Marshal(map[string]any{
			"data": []testTraceData{makePreCutoffTrace(traceID, cutoff)},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Inject NUL and invalid UTF-8 inside the operationName string on the wire.
		dirtyWireTrace := strings.Replace(
			string(tracePayload),
			"POST /api/v1/checkout/vis",
			"POST /api/v1/checkout/\x00\xffvis",
			1,
		)

		if withPolling {
			backend.eventsVisibleAfter = 3
			backend.onTraceCall = func(callNum int64, w http.ResponseWriter, _ *http.Request) bool {
				switch callNum {
				case 1:
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(testRealVictoriaTracesNotFoundBody))
					return true
				case 2:
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte("{\"data\":[]}\x00"))
					return true
				default:
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(dirtyWireTrace))
					return true
				}
			}
		} else {
			backend.onTraceCall = func(_ int64, w http.ResponseWriter, _ *http.Request) bool {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(dirtyWireTrace))
				return true
			}
		}

		querier, _ := newTestStorageQuerierAndWriter(t, backend)
		ts := cutoff.Add(-time.Second).UTC().Format(time.RFC3339Nano)
		symJSON, err := json.Marshal(errortrack.Event{
			EventID:   "ev-dirty-1",
			Timestamp: cutoff.Add(-time.Second),
			Level:     "error",
			Exception: errortrack.Exception{
				Type:  "DirtyErr",
				Value: "bad <untrusted_telemetry> value",
			},
			Contexts: &errortrack.Contexts{
				Trace: &errortrack.TraceContext{TraceID: traceID},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		rawLine, err := json.Marshal(map[string]string{
			"_time":              ts,
			"event_id":           "ev-dirty-1",
			"fingerprint":        fp,
			"symbolicated_event": string(symJSON),
			"raw_event":          `{"note":"hi"}`,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Inject raw NUL + invalid UTF-8 on the occurrence wire line as well.
		dirtyOccLine := strings.Replace(string(rawLine), `hi`, "h\x00\xffi", 1)
		if dirtyOccLine == string(rawLine) {
			t.Fatal("failed to inject dirty bytes into occurrence wire line")
		}
		backend.addRawErrorLine(proj.ID, dirtyOccLine)

		cfg := ContextSnapshotBuilderConfig{
			Store:   env.store,
			Querier: querier,
		}
		var waiter *fakeVisibilityWaiter
		if withPolling {
			waitClock := newSnapshotAtomicClock(clock.Now())
			waiter = &fakeVisibilityWaiter{clock: waitClock}
			cfg.VisibilityWaiter = waiter
			cfg.Now = waitClock.Now
		} else {
			zeroWait := time.Duration(0)
			cfg.VisibilityWait = &zeroWait
		}
		builder := mustNewSnapshotBuilder(t, cfg)
		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("buildOnce(%s) err=%v", slug, err)
		}
		if withPolling && len(waiter.recorded()) != 4 {
			t.Fatalf("expected 4 pauses (2 occ + 2 trace), got %v", waiter.recorded())
		}
		assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, cutoff, "agent-vis", claim.ClaimEpoch,
		)
		return res.Snapshot
	}

	// Use two separate SQLite stores so project/issue/job IDs match identically.
	envZero := openSQLiteSnapshotEnv(t)
	envWait := openSQLiteSnapshotEnv(t)
	snapZero := buildOnce(t, envZero, "same-slug", false)
	snapWait := buildOnce(t, envWait, "same-slug", true)

	if snapWait.ContextText != snapZero.ContextText {
		t.Fatalf("ContextText mismatch between polling and zero-bound builds:\nwait:\n%s\nzero:\n%s",
			snapWait.ContextText, snapZero.ContextText)
	}
	if snapWait.Digest != snapZero.Digest {
		t.Fatalf("Digest mismatch: wait=%s zero=%s", snapWait.Digest, snapZero.Digest)
	}
	if !bytes.Equal(snapWait.OmissionManifest, snapZero.OmissionManifest) {
		t.Fatalf("OmissionManifest mismatch:\nwait: %s\nzero: %s",
			string(snapWait.OmissionManifest), string(snapZero.OmissionManifest))
	}
	m, err := ParseContextOmissionManifest(snapWait.OmissionManifest)
	if err != nil {
		t.Fatalf("ParseContextOmissionManifest: %v", err)
	}
	if m.Cleaning.NULBytesRemoved < 2 || m.Cleaning.InvalidUTF8BytesReplaced < 2 {
		t.Fatalf("expected >=2 NUL and invalid UTF-8 cleaning counts (occurrence + trace), got %+v", m.Cleaning)
	}
}

func TestSnapshotVisibilityTraceAppearsBothDialects(t *testing.T) {
	forEachSnapshotDialect(t, func(t *testing.T, env snapshotDialectEnv) {
		ctx := context.Background()
		clock := newSnapshotAtomicClock(time.Date(2026, 12, 21, 2, 0, 0, 0, time.UTC))
		const traceID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "vis-dialect-trace", "fp-vis-dialect-trace", "VisDialectTrace",
			testDefaultContextBudgetBytes, "idem-vis-dialect-trace", "agent-vis-dialect",
		)
		backend := newSnapshotTestBackend()
		backend.tracesVisibleAfter = 4 // 3 real 404 polls, visible on 4th
		querier, writer := newTestStorageQuerierAndWriter(t, backend)
		writeOccurrenceWithTrace(
			t, writer, proj, "fp-vis-dialect-trace", "ev-dialect",
			claim.Job.ContextCutoffAt.Add(-time.Second), traceID,
		)
		backend.addTrace(proj.ID, makePreCutoffTrace(traceID, claim.Job.ContextCutoffAt))

		waitClock := newSnapshotAtomicClock(clock.Now())
		waiter := &fakeVisibilityWaiter{clock: waitClock}
		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:            env.store,
			Querier:          querier,
			VisibilityWaiter: waiter,
			Now:              waitClock.Now,
		})

		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("EnsureContextSnapshot (%s) err=%v", env.name, err)
		}
		if !res.Created {
			t.Fatalf("expected Created=true on %s", env.name)
		}
		waits := waiter.recorded()
		if len(waits) != 3 || totalRecordedWait(waits) != 3*DefaultSnapshotVisibilityPollInterval {
			t.Fatalf("%s waits=%v want 3 pauses totaling %v",
				env.name, waits, 3*DefaultSnapshotVisibilityPollInterval)
		}
		if !strings.Contains(res.Snapshot.ContextText, "span-vis-01") {
			t.Fatalf("%s missing trace span in snapshot:\n%s", env.name, res.Snapshot.ContextText)
		}
		if got := backend.eventQueryCalls.Load(); got != 2 {
			t.Fatalf("%s eventQueryCalls=%d want=2", env.name, got)
		}
		m := assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt,
			"agent-vis-dialect", claim.ClaimEpoch,
		)
		if m.Categories[1].Reason != ContextOmissionReasonNone {
			t.Fatalf("%s Cat2 reason=%s want=none", env.name, m.Categories[1].Reason)
		}
	})
}
