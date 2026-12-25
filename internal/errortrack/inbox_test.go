package errortrack_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/meta"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

type inboxTestWriter struct {
	started chan struct{}
	release chan struct{}
	fail    bool
	calls   atomic.Int64
}

func (w *inboxTestWriter) WriteErrorEvent(
	ctx context.Context,
	_ errortrack.Project,
	_ json.RawMessage,
	_ errortrack.Event,
) error {
	w.calls.Add(1)
	if w.started != nil {
		select {
		case w.started <- struct{}{}:
		default:
		}
	}
	if w.release != nil {
		select {
		case <-w.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if w.fail {
		return errors.New("controlled VLogs failure")
	}
	return nil
}

func TestInboxCapacityNeverEvictsAcceptedWork(t *testing.T) {
	store, project := newInboxTestStore(t, "capacity")
	writer := &inboxTestWriter{started: make(chan struct{}, 1), release: make(chan struct{})}
	inbox, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{
		Capacity:     errortrack.InboxCapacity{MaxItems: 1, MaxBytes: 1 << 20},
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = inbox.Close(ctx)
	})

	if err := inbox.Accept(
		context.Background(),
		project,
		[]errortrack.AcceptedEvent{inboxEvent("accepted-first")},
	); err != nil {
		t.Fatal(err)
	}
	select {
	case <-writer.started:
	case <-time.After(time.Second):
		t.Fatal("accepted item was not claimed")
	}
	if err := inbox.Accept(
		context.Background(),
		project,
		[]errortrack.AcceptedEvent{inboxEvent("rejected-second")},
	); !errors.Is(err, errortrack.ErrCapacity) {
		t.Fatalf("second acceptance error=%v", err)
	}
	diagnostics, err := inbox.Diagnostics(context.Background())
	if err != nil || diagnostics.ActiveItems != 1 || diagnostics.RejectionsTotal != 1 {
		t.Fatalf("capacity diagnostics=%#v err=%v", diagnostics, err)
	}

	close(writer.release)
	waitInbox(t, inbox, func(d errortrack.InboxDiagnostics) bool { return d.ActiveItems == 0 })
	if err := inbox.Accept(
		context.Background(),
		project,
		[]errortrack.AcceptedEvent{inboxEvent("accepted-after-space")},
	); err != nil {
		t.Fatalf("accept after completion: %v", err)
	}
	waitInbox(t, inbox, func(d errortrack.InboxDiagnostics) bool { return d.ActiveItems == 0 })
	issues, err := store.ListIssues(context.Background(), project.ID, meta.IssueListOptions{})
	if err != nil || len(issues) != 1 || issues[0].Count != 2 {
		t.Fatalf("accepted issues=%#v err=%v", issues, err)
	}
}

func TestInboxClaimExpiresAndResumes(t *testing.T) {
	store, project := newInboxTestStore(t, "claim")
	now := time.Now().UTC().Truncate(time.Millisecond)
	var dbNow atomic.Int64
	dbNow.Store(now.UnixNano())
	store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, dbNow.Load()).UTC() })
	t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

	event := inboxEvent("claim-event")
	payload, _ := json.Marshal(event.Event)
	if err := store.AcceptErrorEvents(context.Background(), []errortrack.InboxEntry{{
		ProjectID: project.ID, EventID: event.Event.EventID, CanonicalDigest: "claim-digest",
		Payload: payload, PayloadBytes: int64(len(payload)), OccurredAt: event.Event.Timestamp,
	}}, errortrack.InboxCapacity{MaxItems: 10, MaxBytes: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	first, err := store.ClaimErrorEvents(context.Background(), "worker-a", 1, time.Second)
	if err != nil || len(first) != 1 || first[0].Attempts != 1 {
		t.Fatalf("first claim=%#v err=%v", first, err)
	}
	dbNow.Store(now.Add(time.Second - time.Millisecond).UnixNano())
	early, err := store.ClaimErrorEvents(
		context.Background(),
		"worker-b",
		1,
		time.Second,
	)
	if err != nil || len(early) != 0 {
		t.Fatalf("early claim=%#v err=%v", early, err)
	}
	dbNow.Store(now.Add(time.Second).UnixNano())
	recovered, err := store.ClaimErrorEvents(context.Background(), "worker-b", 1, time.Second)
	if err != nil || len(recovered) != 1 || recovered[0].ID != first[0].ID || recovered[0].Attempts != 2 {
		t.Fatalf("recovered claim=%#v err=%v", recovered, err)
	}
}

func TestInboxExhaustionClearsPayloadAndReportsDrop(t *testing.T) {
	store, project := newInboxTestStore(t, "exhaustion")
	writer := &inboxTestWriter{fail: true}
	inbox, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{
		Capacity:     errortrack.InboxCapacity{MaxItems: 10, MaxBytes: 1 << 20},
		MaxAttempts:  20,
		RetryInitial: time.Millisecond,
		RetryCap:     time.Millisecond,
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = inbox.Close(ctx)
	})
	if err := inbox.Accept(
		context.Background(),
		project,
		[]errortrack.AcceptedEvent{inboxEvent("terminal-event")},
	); err != nil {
		t.Fatal(err)
	}
	diagnostics := waitInbox(t, inbox, func(d errortrack.InboxDiagnostics) bool { return d.TerminalFailuresTotal == 1 })
	if diagnostics.ActiveItems != 0 || diagnostics.ActiveBytes != 0 || diagnostics.RetriesTotal != 19 ||
		diagnostics.DropsTotal != 1 || len(diagnostics.RecentTerminal) != 1 {
		t.Fatalf("terminal diagnostics=%#v", diagnostics)
	}
	terminal := diagnostics.RecentTerminal[0]
	if terminal.EventID != "terminal-event" || terminal.Attempts != 20 || terminal.PayloadBytes != 0 ||
		terminal.LastError == "" || terminal.CompletedAt == nil {
		t.Fatalf("terminal item=%#v", terminal)
	}
	if calls := writer.calls.Load(); calls != 20 {
		t.Fatalf("writer calls=%d", calls)
	}
}

func TestInboxMetricsUseOneLowCardinalitySeries(t *testing.T) {
	store, project := newInboxTestStore(t, "metrics")
	var clock atomic.Int64
	clock.Store(time.Now().Add(-time.Hour).UnixMilli())
	store.SetDatabaseClockForTest(func() time.Time { return time.UnixMilli(clock.Load()) })
	t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	writer := &inboxTestWriter{started: make(chan struct{}, 1), release: make(chan struct{})}
	inbox, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{
		Capacity:      errortrack.InboxCapacity{MaxItems: 1, MaxBytes: 1 << 20},
		PollInterval:  time.Millisecond,
		MeterProvider: provider,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		close(writer.release)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = inbox.Close(ctx)
	})
	if err := inbox.Accept(
		context.Background(),
		project,
		[]errortrack.AcceptedEvent{inboxEvent("metrics-first")},
	); err != nil {
		t.Fatal(err)
	}
	select {
	case <-writer.started:
	case <-time.After(time.Second):
		t.Fatal("metrics item was not claimed")
	}
	if err := inbox.Accept(
		context.Background(),
		project,
		[]errortrack.AcceptedEvent{inboxEvent("metrics-rejected")},
	); !errors.Is(err, errortrack.ErrCapacity) {
		t.Fatalf("metrics capacity error=%v", err)
	}
	clock.Add(7500)
	var metrics metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &metrics); err != nil {
		t.Fatal(err)
	}
	values := make(map[string]int64)
	for _, scope := range metrics.ScopeMetrics {
		for _, measured := range scope.Metrics {
			switch data := measured.Data.(type) {
			case metricdata.Gauge[int64]:
				if len(data.DataPoints) != 1 || data.DataPoints[0].Attributes.Len() != 0 {
					t.Fatalf("metric %s data points=%#v", measured.Name, data.DataPoints)
				}
				values[measured.Name] = data.DataPoints[0].Value
			case metricdata.Sum[int64]:
				if len(data.DataPoints) != 1 || data.DataPoints[0].Attributes.Len() != 0 {
					t.Fatalf("metric %s data points=%#v", measured.Name, data.DataPoints)
				}
				values[measured.Name] = data.DataPoints[0].Value
			}
		}
	}
	for _, name := range []string{
		"lazy_observe.error_inbox.active_items",
		"lazy_observe.error_inbox.active_bytes",
		"lazy_observe.error_inbox.oldest_age_seconds",
		"lazy_observe.error_inbox.retries",
		"lazy_observe.error_inbox.rejections",
		"lazy_observe.error_inbox.terminal_failures",
		"lazy_observe.error_inbox.drops",
	} {
		if _, ok := values[name]; !ok {
			t.Fatalf("missing metric %q in %#v", name, values)
		}
	}
	if values["lazy_observe.error_inbox.active_items"] != 1 ||
		values["lazy_observe.error_inbox.active_bytes"] <= 0 ||
		values["lazy_observe.error_inbox.oldest_age_seconds"] != 7 ||
		values["lazy_observe.error_inbox.rejections"] != 1 {
		t.Fatalf("Inbox metric values=%#v", values)
	}
}

func newInboxTestStore(t *testing.T, slug string) (*meta.Store, errortrack.Project) {
	t.Helper()
	store, err := meta.OpenStore(context.Background(), filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(context.Background(), slug, slug)
	if err != nil {
		t.Fatal(err)
	}
	return store, errortrack.Project{ID: project.ID, Slug: project.Slug}
}

func inboxEvent(id string) errortrack.AcceptedEvent {
	event := errortrack.Event{
		EventID: id, Timestamp: time.Now().UTC(), Platform: "go", Level: "error",
		Exception: errortrack.Exception{
			Type: "InboxError", Value: "boom",
			Stacktrace: errortrack.Stacktrace{Frames: []errortrack.Frame{{
				Function: "main.handle", Filename: "main.go", InApp: true,
			}}},
		},
	}
	raw, _ := json.Marshal(event)
	return errortrack.AcceptedEvent{Raw: raw, Event: event}
}

func waitInbox(
	t *testing.T,
	inbox *errortrack.Inbox,
	ready func(errortrack.InboxDiagnostics) bool,
) errortrack.InboxDiagnostics {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		diagnostics, err := inbox.Diagnostics(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if ready(diagnostics) {
			return diagnostics
		}
		if time.Now().After(deadline) {
			t.Fatalf("Inbox condition timed out: %#v", diagnostics)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestInboxGeneratesUniqueOwnersAcrossInstances(t *testing.T) {
	store, _ := newInboxTestStore(t, "unique-owner")
	writer := &inboxTestWriter{}
	a, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{PollInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close(context.Background()) }()
	b, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{PollInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close(context.Background()) }()
	if a.Owner() == "" || b.Owner() == "" || a.Owner() == b.Owner() {
		t.Fatalf("expected distinct non-empty owners, got a=%q b=%q", a.Owner(), b.Owner())
	}
}

func TestInboxClampsOccurredAtClockSkew(t *testing.T) {
	store, project := newInboxTestStore(t, "clock-skew")
	fixedNow := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	store.SetDatabaseClockForTest(func() time.Time { return fixedNow })
	t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })
	writer := &inboxTestWriter{}
	inbox, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{
		Now:          func() time.Time { return fixedNow.Add(-time.Hour) },
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inbox.Close(context.Background()) }()

	mkEvent := func(id, typ string, ts time.Time) errortrack.AcceptedEvent {
		e := errortrack.Event{
			EventID: id, Timestamp: ts, Platform: "go", Level: "error",
			Exception: errortrack.Exception{
				Type:  typ,
				Value: "skew",
				Stacktrace: errortrack.Stacktrace{
					Frames: []errortrack.Frame{{Function: typ, Filename: "a.go", InApp: true}},
				},
			},
		}
		raw, _ := json.Marshal(e)
		return errortrack.AcceptedEvent{Raw: raw, Event: e}
	}
	farFuture := fixedNow.Add(10 * 365 * 24 * time.Hour)
	farPast := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	validPast := fixedNow.Add(-2 * time.Minute)
	if err := inbox.Accept(context.Background(), project, []errortrack.AcceptedEvent{
		mkEvent("future", "FutureErr", farFuture),
		mkEvent("past", "PastErr", farPast),
		mkEvent("normal", "NormalErr", validPast),
	}); err != nil {
		t.Fatal(err)
	}
	waitInbox(t, inbox, func(d errortrack.InboxDiagnostics) bool { return d.ActiveItems == 0 })
	issues, err := store.ListIssues(context.Background(), project.ID, meta.IssueListOptions{})
	if err != nil || len(issues) != 3 {
		t.Fatalf("issues=%#v err=%v", issues, err)
	}
	byEvent := make(map[string]meta.IssueView)
	for _, iss := range issues {
		byEvent[iss.LastEventID] = iss
	}
	if !byEvent["future"].LastSeen.Equal(fixedNow) {
		t.Fatalf("far future occurred_at was not clamped: got %s want %s", byEvent["future"].LastSeen, fixedNow)
	}
	if !byEvent["past"].LastSeen.Equal(fixedNow) {
		t.Fatalf("far past occurred_at was not clamped: got %s want %s", byEvent["past"].LastSeen, fixedNow)
	}
	if !byEvent["normal"].LastSeen.Equal(validPast) {
		t.Fatalf("valid occurred_at was unexpectedly modified: got %s want %s", byEvent["normal"].LastSeen, validPast)
	}
}

type panicSymbolicator struct {
	calls atomic.Int64
}

func (p *panicSymbolicator) Symbolicate(
	_ context.Context,
	_ string,
	_ json.RawMessage,
	event errortrack.Event,
) (errortrack.Event, error) {
	p.calls.Add(1)
	panic("simulated go-sourcemap panic")
}

func TestInboxWorkerRecoversFromPanicAndMarksTerminal(t *testing.T) {
	store, project := newInboxTestStore(t, "panic-recover")
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	sym := &panicSymbolicator{}
	inbox, err := errortrack.NewInbox(store, &inboxTestWriter{}, errortrack.InboxOptions{
		Logger:       logger,
		Symbolicator: sym,
		MaxAttempts:  2,
		RetryInitial: time.Millisecond,
		RetryCap:     time.Millisecond,
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inbox.Close(context.Background()) }()

	if err := inbox.Accept(
		context.Background(),
		project,
		[]errortrack.AcceptedEvent{inboxEvent("poison")},
	); err != nil {
		t.Fatal(err)
	}
	diagnostics := waitInbox(t, inbox, func(d errortrack.InboxDiagnostics) bool { return d.TerminalFailuresTotal == 1 })
	if diagnostics.ActiveItems != 0 || diagnostics.DropsTotal != 1 || sym.calls.Load() != 2 {
		t.Fatalf("diagnostics=%#v calls=%d", diagnostics, sym.calls.Load())
	}
	if !strings.Contains(logBuf.String(), "recovered panic") {
		t.Fatalf("expected structured panic recovery log, got: %s", logBuf.String())
	}
}

type flakySymbolicator struct {
	failOnce atomic.Bool
	calls    atomic.Int64
}

func (f *flakySymbolicator) Symbolicate(
	_ context.Context,
	_ string,
	_ json.RawMessage,
	event errortrack.Event,
) (errortrack.Event, error) {
	f.calls.Add(1)
	if f.failOnce.CompareAndSwap(true, false) {
		return event, errors.New("transient s3 timeout")
	}
	event.Exception.Stacktrace.Frames[0].Symbolicated = true
	return event, nil
}

func TestInboxRetriesTransientSymbolicationError(t *testing.T) {
	store, project := newInboxTestStore(t, "sym-retry")
	sym := &flakySymbolicator{}
	sym.failOnce.Store(true)
	writer := &inboxTestWriter{}
	inbox, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{
		Symbolicator: sym,
		RetryInitial: time.Millisecond,
		RetryCap:     time.Millisecond,
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inbox.Close(context.Background()) }()

	if err := inbox.Accept(
		context.Background(),
		project,
		[]errortrack.AcceptedEvent{inboxEvent("sym-ev")},
	); err != nil {
		t.Fatal(err)
	}
	diagnostics := waitInbox(t, inbox, func(d errortrack.InboxDiagnostics) bool { return d.ActiveItems == 0 })
	if diagnostics.RetriesTotal != 1 || sym.calls.Load() != 2 || writer.calls.Load() != 1 {
		t.Fatalf("diagnostics=%#v symCalls=%d writerCalls=%d", diagnostics, sym.calls.Load(), writer.calls.Load())
	}
}

type blockingSymbolicator struct {
	firstStarted chan struct{}
	releaseFirst chan struct{}
	calls        atomic.Int64
}

func (b *blockingSymbolicator) Symbolicate(
	ctx context.Context,
	_ string,
	_ json.RawMessage,
	event errortrack.Event,
) (errortrack.Event, error) {
	n := b.calls.Add(1)
	if n == 1 {
		close(b.firstStarted)
		select {
		case <-b.releaseFirst:
		case <-ctx.Done():
			return event, ctx.Err()
		}
	}
	return event, nil
}

func TestInboxCloseStopsRemainingClaimedBatchAndReleasesItems(t *testing.T) {
	store, project := newInboxTestStore(t, "close-release")
	sym := &blockingSymbolicator{firstStarted: make(chan struct{}), releaseFirst: make(chan struct{})}
	inbox, err := errortrack.NewInbox(store, &inboxTestWriter{}, errortrack.InboxOptions{
		Symbolicator: sym,
		ClaimBatch:   4,
		ClaimTTL:     time.Minute,
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := inbox.Accept(context.Background(), project, []errortrack.AcceptedEvent{
		inboxEvent("shut-1"), inboxEvent("shut-2"), inboxEvent("shut-3"),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sym.firstStarted:
	case <-time.After(time.Second):
		t.Fatal("first item did not start")
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := inbox.Close(closeCtx); err != nil {
		t.Fatalf("Close error: %v", err)
	}
	if calls := sym.calls.Load(); calls != 1 {
		t.Fatalf("symbolicator ran %d times after Close, want 1", calls)
	}
	// All 3 items must be released back to pending so a new worker can claim
	// them immediately without waiting for ClaimTTL.
	claimed, err := store.ClaimErrorEvents(context.Background(), "next-worker", 10, time.Minute)
	if err != nil || len(claimed) != 3 {
		t.Fatalf("expected 3 immediately claimable items after shutdown release, got %d err=%v", len(claimed), err)
	}
}

func TestInboxLogsWarningOnClaimLost(t *testing.T) {
	store, project := newInboxTestStore(t, "claim-lost-log")
	var dbNow atomic.Int64
	dbNow.Store(time.Now().UTC().Truncate(time.Millisecond).UnixNano())
	store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, dbNow.Load()).UTC() })
	t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, nil))
	writer := &inboxTestWriter{started: make(chan struct{}, 1), release: make(chan struct{})}
	inbox, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{
		Owner:        "replica-a",
		Logger:       logger,
		ClaimTTL:     50 * time.Millisecond,
		PollInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inbox.Close(context.Background()) }()

	if err := inbox.Accept(
		context.Background(),
		project,
		[]errortrack.AcceptedEvent{inboxEvent("fenced-ev")},
	); err != nil {
		t.Fatal(err)
	}
	select {
	case <-writer.started:
	case <-time.After(time.Second):
		t.Fatal("replica-a did not claim event")
	}
	// Advance DB clock past replica-a's lease so Replica B steals it while replica-a is blocked in writer.
	dbNow.Add(int64(time.Second))
	recovered, err := store.ClaimErrorEvents(
		context.Background(),
		"replica-b",
		1,
		time.Minute,
	)
	if err != nil || len(recovered) != 1 || recovered[0].ClaimEpoch != 2 {
		t.Fatalf("replica-b steal=%#v err=%v", recovered, err)
	}
	close(writer.release)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		logMu.Lock()
		logged := logBuf.String()
		logMu.Unlock()
		if strings.Contains(logged, "losing claim lease") &&
			strings.Contains(logged, "owner=replica-a") &&
			strings.Contains(logged, "claim_epoch=1") {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	logMu.Lock()
	defer logMu.Unlock()
	t.Fatalf("expected slog.Warn with owner and claim_epoch on ErrClaimLost, got: %s", logBuf.String())
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

type summaryOnlySpyStore struct {
	errortrack.InboxStore
	summaryCalls     atomic.Int64
	diagnosticsCalls atomic.Int64
}

func (s *summaryOnlySpyStore) ErrorInboxSummary(ctx context.Context) (errortrack.InboxSummary, error) {
	s.summaryCalls.Add(1)
	return s.InboxStore.ErrorInboxSummary(ctx)
}

func (s *summaryOnlySpyStore) ErrorInboxDiagnostics(
	ctx context.Context,
	limit int,
) (errortrack.InboxDiagnostics, error) {
	s.diagnosticsCalls.Add(1)
	return s.InboxStore.ErrorInboxDiagnostics(ctx, limit)
}

func TestInboxReadinessUsesO1SummaryOnly(t *testing.T) {
	store, _ := newInboxTestStore(t, "o1-ready")
	spy := &summaryOnlySpyStore{InboxStore: store}
	inbox, err := errortrack.NewInbox(spy, &inboxTestWriter{}, errortrack.InboxOptions{PollInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inbox.Close(context.Background()) }()
	if err := inbox.Readiness(context.Background()); err != nil {
		t.Fatalf("Readiness error: %v", err)
	}
	if spy.summaryCalls.Load() != 1 || spy.diagnosticsCalls.Load() != 0 {
		t.Fatalf("Readiness summaryCalls=%d diagnosticsCalls=%d, want 1 and 0",
			spy.summaryCalls.Load(), spy.diagnosticsCalls.Load())
	}
}

func TestInboxPersistsAndRedeliversIssueLifecycleAcrossRestarts(t *testing.T) {
	store, project := newInboxTestStore(t, "durable-lifecycle")
	// First worker completes the Inbox item without an OnChange callback
	// (simulating a crash right after CompleteErrorEvent commits).
	first, err := errortrack.NewInbox(store, &inboxTestWriter{}, errortrack.InboxOptions{
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Accept(
		context.Background(),
		project,
		[]errortrack.AcceptedEvent{inboxEvent("life-1")},
	); err != nil {
		t.Fatal(err)
	}
	waitInbox(t, first, func(d errortrack.InboxDiagnostics) bool { return d.ActiveItems == 0 })
	if err := first.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Second worker starts with a flaky OnChange that fails once, then succeeds.
	var delivered []errortrack.IssueChange
	var mu sync.Mutex
	var attempts atomic.Int64
	second, err := errortrack.NewInbox(store, &inboxTestWriter{}, errortrack.InboxOptions{
		RetryInitial: time.Millisecond,
		RetryCap:     time.Millisecond,
		PollInterval: time.Millisecond,
		OnChange: func(_ context.Context, change errortrack.IssueChange) error {
			if attempts.Add(1) == 1 {
				return errors.New("temporary downstream failure")
			}
			mu.Lock()
			delivered = append(delivered, change)
			mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Close(context.Background()) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(delivered)
		mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(delivered) != 1 || delivered[0].Kind != "new_issue" || delivered[0].ProjectID != project.ID {
		t.Fatalf("delivered lifecycle changes=%#v attempts=%d", delivered, attempts.Load())
	}
}

type batchLifecycleSpyStore struct {
	*meta.Store
	clustered           bool
	completeBatchCalls  atomic.Int64
	completeSingleCalls atomic.Int64
	claimLifecycleCalls atomic.Int64
	claimLifecycleCh    chan struct{}
}

func (s *batchLifecycleSpyStore) IsClustered() bool {
	return s.clustered
}

func (s *batchLifecycleSpyStore) CompleteErrorEvent(
	ctx context.Context,
	id int64,
	owner string,
	claimEpoch int64,
	delta errortrack.IssueDelta,
	processedAt time.Time,
) ([]errortrack.IssueChange, error) {
	s.completeSingleCalls.Add(1)
	return s.Store.CompleteErrorEvent(ctx, id, owner, claimEpoch, delta, processedAt)
}

func (s *batchLifecycleSpyStore) CompleteErrorEvents(
	ctx context.Context,
	owner string,
	completions []errortrack.ErrorCompletion,
) (errortrack.BatchCompletionResult, error) {
	s.completeBatchCalls.Add(1)
	return s.Store.CompleteErrorEvents(ctx, owner, completions)
}

func (s *batchLifecycleSpyStore) ClaimIssueLifecycleEvents(
	ctx context.Context,
	owner string,
	limit int,
	ttl time.Duration,
) ([]errortrack.LifecycleEvent, error) {
	s.claimLifecycleCalls.Add(1)
	events, err := s.Store.ClaimIssueLifecycleEvents(ctx, owner, limit, ttl)
	if s.claimLifecycleCh != nil {
		select {
		case s.claimLifecycleCh <- struct{}{}:
		default:
		}
	}
	return events, err
}

func TestInboxBatchWritesOnceAndDispatchesLifecycleOncePerBatch(t *testing.T) {
	baseStore, project := newInboxTestStore(t, "batch-lifecycle")
	spy := &batchLifecycleSpyStore{Store: baseStore, claimLifecycleCh: make(chan struct{}, 4)}

	var vlogsPosts atomic.Int64
	var vlogsLines atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		vlogsPosts.Add(1)
		vlogsLines.Add(int64(bytes.Count(bytes.TrimSpace(body), []byte("\n")) + 1))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	var changeMu sync.Mutex
	var changes []errortrack.IssueChange
	writer := errortrack.NewVictoriaLogsWriter(&testLogsBackend{baseURL: srv.URL}, srv.Client())
	inbox, err := errortrack.NewInbox(spy, writer, errortrack.InboxOptions{
		PollInterval: time.Hour,
		OnChange: func(_ context.Context, change errortrack.IssueChange) error {
			changeMu.Lock()
			changes = append(changes, change)
			changeMu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inbox.Close(context.Background()) }()

	select {
	case <-spy.claimLifecycleCh:
	case <-time.After(2 * time.Second):
		t.Fatal("initial startup lifecycle poll did not complete")
	}

	firstBatch := make([]errortrack.AcceptedEvent, 10)
	for i := range firstBatch {
		firstBatch[i] = inboxEvent(fmt.Sprintf("batch1-%d", i))
	}
	if err := inbox.Accept(context.Background(), project, firstBatch); err != nil {
		t.Fatal(err)
	}
	waitInbox(t, inbox, func(d errortrack.InboxDiagnostics) bool { return d.ActiveItems == 0 })
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		changeMu.Lock()
		n := len(changes)
		changeMu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	changeMu.Lock()
	gotChanges := len(changes)
	changeMu.Unlock()
	if gotChanges != 1 {
		t.Fatalf("delivered changes=%d want 1", gotChanges)
	}
	if vlogsPosts.Load() != 1 || vlogsLines.Load() != 10 {
		t.Fatalf("after batch 1: vlogsPosts=%d vlogsLines=%d want 1 and 10", vlogsPosts.Load(), vlogsLines.Load())
	}
	if spy.completeBatchCalls.Load() != 1 || spy.completeSingleCalls.Load() != 0 {
		t.Fatalf("completeBatch=%d completeSingle=%d", spy.completeBatchCalls.Load(), spy.completeSingleCalls.Load())
	}
	lifecycleCallsAfterFirst := spy.claimLifecycleCalls.Load()

	// Second batch on the same open issue produces 0 lifecycle changes -> must
	// not call ClaimIssueLifecycleEvents at batch end.
	secondBatch := make([]errortrack.AcceptedEvent, 10)
	for i := range secondBatch {
		secondBatch[i] = inboxEvent(fmt.Sprintf("batch2-%d", i))
	}
	if err := inbox.Accept(context.Background(), project, secondBatch); err != nil {
		t.Fatal(err)
	}
	waitInbox(t, inbox, func(d errortrack.InboxDiagnostics) bool { return d.ActiveItems == 0 })
	if vlogsPosts.Load() != 2 || vlogsLines.Load() != 20 {
		t.Fatalf("after batch 2: vlogsPosts=%d vlogsLines=%d want 2 and 20", vlogsPosts.Load(), vlogsLines.Load())
	}
	if spy.claimLifecycleCalls.Load() != lifecycleCallsAfterFirst {
		t.Fatalf(
			"expected no extra ClaimIssueLifecycleEvents when batch has no changes: before=%d after=%d",
			lifecycleCallsAfterFirst,
			spy.claimLifecycleCalls.Load(),
		)
	}
	issues, err := baseStore.ListIssues(context.Background(), project.ID, meta.IssueListOptions{})
	if err != nil || len(issues) != 1 || issues[0].Count != 20 {
		t.Fatalf("issues=%#v err=%v", issues, err)
	}
}

func TestInboxBatch4xxFallbackCompletesGoodAndRetriesBad(t *testing.T) {
	store, project := newInboxTestStore(t, "inbox-4xx-fallback")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte(`"bad-4xx"`)) {
			http.Error(w, "bad payload", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	writer := errortrack.NewVictoriaLogsWriter(&testLogsBackend{baseURL: srv.URL}, srv.Client())
	inbox, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{
		MaxAttempts:  2,
		RetryInitial: time.Millisecond,
		RetryCap:     time.Millisecond,
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inbox.Close(context.Background()) }()

	if err := inbox.Accept(context.Background(), project, []errortrack.AcceptedEvent{
		inboxEvent("good-1"),
		inboxEvent("bad-4xx"),
		inboxEvent("good-2"),
		inboxEvent("good-3"),
	}); err != nil {
		t.Fatal(err)
	}
	diag := waitInbox(t, inbox, func(d errortrack.InboxDiagnostics) bool {
		return d.ActiveItems == 0 && d.TerminalFailuresTotal == 1
	})
	if len(diag.RecentTerminal) != 1 || diag.RecentTerminal[0].EventID != "bad-4xx" {
		t.Fatalf("terminal diagnostics=%#v", diag.RecentTerminal)
	}
	issues, err := store.ListIssues(context.Background(), project.ID, meta.IssueListOptions{})
	if err != nil || len(issues) != 1 || issues[0].Count != 3 {
		t.Fatalf("expected 3 good events in issue, got issues=%#v err=%v", issues, err)
	}
}

func TestInboxBatch5xxRetriesPerEvent(t *testing.T) {
	store, project := newInboxTestStore(t, "inbox-5xx-retry")
	var attempts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			http.Error(w, "vlogs down", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	writer := errortrack.NewVictoriaLogsWriter(&testLogsBackend{baseURL: srv.URL}, srv.Client())
	inbox, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{
		MaxAttempts:  5,
		RetryInitial: time.Millisecond,
		RetryCap:     time.Millisecond,
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inbox.Close(context.Background()) }()

	if err := inbox.Accept(context.Background(), project, []errortrack.AcceptedEvent{
		inboxEvent("retry-1"), inboxEvent("retry-2"), inboxEvent("retry-3"), inboxEvent("retry-4"),
	}); err != nil {
		t.Fatal(err)
	}
	diag := waitInbox(t, inbox, func(d errortrack.InboxDiagnostics) bool { return d.ActiveItems == 0 })
	if diag.RetriesTotal != 4 || attempts.Load() < 2 {
		t.Fatalf("diag=%#v attempts=%d", diag, attempts.Load())
	}
	issues, err := store.ListIssues(context.Background(), project.ID, meta.IssueListOptions{})
	if err != nil || len(issues) != 1 || issues[0].Count != 4 {
		t.Fatalf("issues=%#v err=%v", issues, err)
	}
}

type blockingBatchWriter struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int64
}

func (w *blockingBatchWriter) WriteErrorEvent(
	_ context.Context,
	_ errortrack.Project,
	_ json.RawMessage,
	_ errortrack.Event,
) error {
	return nil
}

func (w *blockingBatchWriter) WriteErrorEvents(ctx context.Context, events []errortrack.PreparedEvent) []error {
	w.calls.Add(1)
	if w.started != nil {
		select {
		case w.started <- struct{}{}:
		default:
		}
	}
	if w.release != nil {
		select {
		case <-w.release:
		case <-ctx.Done():
			errs := make([]error, len(events))
			for i := range errs {
				errs[i] = ctx.Err()
			}
			return errs
		}
	}
	return make([]error, len(events))
}

func TestInboxBatchPartialClaimLostLogsWarnAndCompletesValid(t *testing.T) {
	store, project := newInboxTestStore(t, "batch-partial-claim-lost")
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, nil))
	fixedNow := time.Date(2026, 11, 23, 2, 0, 0, 0, time.UTC)
	var dbNow atomic.Int64
	dbNow.Store(fixedNow.UnixNano())
	store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, dbNow.Load()).UTC() })
	t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

	writer := &blockingBatchWriter{started: make(chan struct{}, 1), release: make(chan struct{})}
	var onEventCalls atomic.Int64

	inbox, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{
		Owner:        "replica-a",
		Logger:       logger,
		Now:          func() time.Time { return fixedNow },
		ClaimTTL:     time.Minute,
		PollInterval: time.Hour,
		OnEvents: func(_ context.Context, occurrences []errortrack.ErrorOccurrence) error {
			onEventCalls.Add(int64(len(occurrences)))
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inbox.Close(context.Background()) }()

	if err := inbox.Accept(context.Background(), project, []errortrack.AcceptedEvent{
		inboxEvent("partial-1"),
		inboxEvent("partial-2"),
		inboxEvent("partial-3"),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-writer.started:
	case <-time.After(time.Second):
		t.Fatal("batch writer was not invoked")
	}

	// Advance DB clock past replica-a's lease so Replica B steals ONLY the first item while replica-a is blocked in writer.
	dbNow.Store(fixedNow.Add(2 * time.Minute).UnixNano())
	stolen, err := store.ClaimErrorEvents(
		context.Background(),
		"replica-b",
		1,
		time.Minute,
	)
	if err != nil || len(stolen) != 1 || stolen[0].EventID != "partial-1" {
		t.Fatalf("stolen=%#v err=%v", stolen, err)
	}
	close(writer.release)

	// Items 2 and 3 must commit while item 1 remains owned by replica-b.
	waitInbox(t, inbox, func(d errortrack.InboxDiagnostics) bool {
		return d.ActiveItems == 1 && onEventCalls.Load() >= 2
	})
	if err := inbox.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := onEventCalls.Load(); got != 2 {
		t.Fatalf("onEventCalls=%d want 2 (must skip lost item)", got)
	}
	issues, err := store.ListIssues(context.Background(), project.ID, meta.IssueListOptions{})
	if err != nil || len(issues) != 1 || issues[0].Count != 2 {
		t.Fatalf("issues=%#v err=%v", issues, err)
	}
	logMu.Lock()
	logged := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logged, "losing claim lease") ||
		!strings.Contains(logged, "event_id=partial-1") ||
		!strings.Contains(logged, "owner=replica-a") ||
		!strings.Contains(logged, "claim_epoch=1") {
		t.Fatalf("expected slog.Warn with event_id, owner, and claim_epoch, got: %s", logged)
	}
}

type clockAdvancingSymbolicator struct {
	now   *atomic.Int64
	step  time.Duration
	calls atomic.Int64
}

func (s *clockAdvancingSymbolicator) Symbolicate(
	_ context.Context,
	_ string,
	_ json.RawMessage,
	event errortrack.Event,
) (errortrack.Event, error) {
	if s.calls.Add(1) == 1 {
		s.now.Add(int64(s.step))
	}
	return event, nil
}

func TestInboxSkipsSymbolicationWhenRemainingLeaseIsLow(t *testing.T) {
	store, project := newInboxTestStore(t, "low-lease-symbolicate")
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, nil))

	start := time.Date(2026, 11, 23, 3, 0, 0, 0, time.UTC)
	seedEntries := make([]errortrack.InboxEntry, 0, 2)
	for _, id := range []string{"lease-1", "lease-2"} {
		ev := inboxEvent(id)
		ev.Event.Timestamp = start
		payload, err := json.Marshal(ev.Event)
		if err != nil {
			t.Fatal(err)
		}
		seedEntries = append(seedEntries, errortrack.InboxEntry{
			ProjectID:       project.ID,
			EventID:         ev.Event.EventID,
			CanonicalDigest: "digest-" + id,
			Payload:         payload,
			PayloadBytes:    int64(len(payload)),
			OccurredAt:      start,
		})
	}
	if err := store.AcceptErrorEvents(
		context.Background(),
		seedEntries,
		errortrack.InboxCapacity{MaxItems: 10, MaxBytes: 1 << 20},
	); err != nil {
		t.Fatal(err)
	}

	var nowNanos atomic.Int64
	nowNanos.Store(start.UnixNano())
	sym := &clockAdvancingSymbolicator{now: &nowNanos, step: 58 * time.Second}

	inbox, err := errortrack.NewInbox(store, &inboxTestWriter{}, errortrack.InboxOptions{
		Logger:       logger,
		Now:          func() time.Time { return time.Unix(0, nowNanos.Load()).UTC() },
		Symbolicator: sym,
		ClaimTTL:     time.Minute,
		PollInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inbox.Close(context.Background()) }()

	waitInbox(t, inbox, func(d errortrack.InboxDiagnostics) bool {
		return d.ActiveItems == 1 && d.PendingItems == 1
	})
	if err := inbox.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sym.calls.Load() != 1 {
		t.Fatalf("symbolicator calls=%d want 1 (item 2 skipped due to low remaining lease)", sym.calls.Load())
	}
	logMu.Lock()
	logged := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logged, "insufficient remaining lease") {
		t.Fatalf("expected low-lease warning log, got: %s", logged)
	}
	// Item 2 was released back to pending and can be claimed cleanly now.
	claimed, err := store.ClaimErrorEvents(
		context.Background(),
		"next-worker",
		10,
		time.Minute,
	)
	if err != nil || len(claimed) != 1 || claimed[0].EventID != "lease-2" || claimed[0].Attempts != 1 {
		t.Fatalf("claimed=%#v err=%v", claimed, err)
	}
}

func TestInboxWorkersClampedOnSQLiteAndScaledWhenClustered(t *testing.T) {
	store, _ := newInboxTestStore(t, "workers-mode")
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, nil))

	sqliteInbox, err := errortrack.NewInbox(store, &inboxTestWriter{}, errortrack.InboxOptions{
		Logger:       logger,
		Workers:      4,
		PollInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sqliteInbox.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sqliteInbox.Workers() != 1 {
		t.Fatalf("SQLite Inbox.Workers()=%d want 1", sqliteInbox.Workers())
	}
	logMu.Lock()
	logged := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logged, "forcing error Inbox worker count to 1") {
		t.Fatalf("expected SQLite worker clamp warning, got: %s", logged)
	}

	clustered := &batchLifecycleSpyStore{Store: store, clustered: true}
	for _, tc := range []struct {
		requested int
		want      int
	}{
		{requested: 0, want: errortrack.DefaultClusteredWorkers},
		{requested: 3, want: 3},
		{requested: 10, want: errortrack.MaxClusteredWorkers},
	} {
		inbox, err := errortrack.NewInbox(clustered, &inboxTestWriter{}, errortrack.InboxOptions{
			Workers:      tc.requested,
			PollInterval: time.Hour,
		})
		if err != nil {
			t.Fatal(err)
		}
		got := inbox.Workers()
		if err := inbox.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Fatalf("clustered Workers(requested=%d)=%d want %d", tc.requested, got, tc.want)
		}
	}
}

func BenchmarkInbox(b *testing.B) {
	store, err := meta.OpenStore(context.Background(), filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	projectRow, err := store.CreateProject(context.Background(), "Bench", "bench")
	if err != nil {
		b.Fatal(err)
	}
	project := errortrack.Project{ID: projectRow.ID, Slug: projectRow.Slug}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	const batchSize = 16
	doneCh := make(chan struct{}, batchSize*4)
	writer := errortrack.NewVictoriaLogsWriter(&testLogsBackend{baseURL: srv.URL}, srv.Client())
	inbox, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{
		PollInterval: 10 * time.Millisecond,
		OnEvents: func(_ context.Context, occurrences []errortrack.ErrorOccurrence) error {
			for range occurrences {
				doneCh <- struct{}{}
			}
			return nil
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = inbox.Close(ctx)
	}()

	ts := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)
	baseEvents := make([]errortrack.AcceptedEvent, batchSize)
	for j := range baseEvents {
		ev := errortrack.Event{
			EventID:   fmt.Sprintf("seed-%d", j),
			Timestamp: ts,
			Platform:  "go",
			Level:     "error",
			Exception: errortrack.Exception{
				Type:  "BenchError",
				Value: "boom",
				Stacktrace: errortrack.Stacktrace{Frames: []errortrack.Frame{
					{Function: "main.bench", Filename: "bench.go", InApp: true},
				}},
			},
		}
		raw, _ := json.Marshal(ev)
		baseEvents[j] = errortrack.AcceptedEvent{Raw: raw, Event: ev}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		batch := make([]errortrack.AcceptedEvent, batchSize)
		for j := range batchSize {
			batch[j] = baseEvents[j]
			batch[j].Event.EventID = fmt.Sprintf("bench-%d-%d", i, j)
		}
		if err := inbox.Accept(context.Background(), project, batch); err != nil {
			b.Fatal(err)
		}
		for range batchSize {
			<-doneCh
		}
	}
	b.StopTimer()
}

// perItemInboxStore hides BatchInboxStore so completeBatch takes the
// per-item CompleteErrorEvent path.
type perItemInboxStore struct {
	errortrack.InboxStore
}

// Issue #375: error-rate accounting receives each completed batch in one
// callback (so the metadata store can apply it in one write transaction) and a
// callback failure is logged with the batch context instead of discarded.
func TestInboxRecordsErrorOccurrencesOncePerBatchAndLogsFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store func(*meta.Store) errortrack.InboxStore
	}{
		{name: "batch store", store: func(s *meta.Store) errortrack.InboxStore { return s }},
		{name: "per-item store", store: func(s *meta.Store) errortrack.InboxStore { return perItemInboxStore{s} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, project := newInboxTestStore(t, "occurrence-batch")
			var logBuf bytes.Buffer
			var logMu sync.Mutex
			logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, nil))
			var (
				mu    sync.Mutex
				calls [][]errortrack.ErrorOccurrence
			)
			inbox, err := errortrack.NewInbox(tc.store(store), &inboxTestWriter{}, errortrack.InboxOptions{
				Owner:        "replica-a",
				Logger:       logger,
				PollInterval: time.Hour,
				OnEvents: func(_ context.Context, occurrences []errortrack.ErrorOccurrence) error {
					mu.Lock()
					calls = append(calls, slices.Clone(occurrences))
					mu.Unlock()
					return errors.New("metadata busy")
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = inbox.Close(context.Background()) }()
			if err := inbox.Accept(context.Background(), project, []errortrack.AcceptedEvent{
				inboxEvent("occ-1"), inboxEvent("occ-2"), inboxEvent("occ-3"),
			}); err != nil {
				t.Fatal(err)
			}
			waitInbox(t, inbox, func(d errortrack.InboxDiagnostics) bool {
				mu.Lock()
				defer mu.Unlock()
				return d.ActiveItems == 0 && len(calls) > 0
			})
			if err := inbox.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(calls) != 1 || len(calls[0]) != 3 {
				t.Fatalf("OnEvents calls=%#v want one call with 3 occurrences", calls)
			}
			for _, occ := range calls[0] {
				if occ.ProjectID != project.ID || occ.OccurredAt.IsZero() || occ.AcceptedAt.IsZero() {
					t.Fatalf("occurrence=%#v", occ)
				}
			}
			logMu.Lock()
			logged := logBuf.String()
			logMu.Unlock()
			for _, want := range []string{
				"level=WARN",
				"record error rate accounting for completed error Inbox batch",
				"owner=replica-a",
				"events=3",
				fmt.Sprintf("project_ids=[%d]", project.ID),
				`error="metadata busy"`,
			} {
				if !strings.Contains(logged, want) {
					t.Fatalf("log missing %q:\n%s", want, logged)
				}
			}
		})
	}
}

func TestInboxHostClockSkewCannotStealUnexpiredClaim(t *testing.T) {
	store, project := newInboxTestStore(t, "skew-no-steal")
	baseNow := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	var dbNow atomic.Int64
	dbNow.Store(baseNow.UnixNano())
	store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, dbNow.Load()).UTC() })
	t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

	writerA := &inboxTestWriter{started: make(chan struct{}, 1), release: make(chan struct{})}
	writerB := &inboxTestWriter{}
	writerC := &inboxTestWriter{}
	var releaseAOnce sync.Once
	releaseA := func() { releaseAOnce.Do(func() { close(writerA.release) }) }

	// Replica A has a database-aligned host clock and holds an unexpired 1m lease.
	replicaA, err := errortrack.NewInbox(store, writerA, errortrack.InboxOptions{
		Owner:        "replica-a",
		Now:          func() time.Time { return baseNow },
		ClaimTTL:     time.Minute,
		PollInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		releaseA()
		_ = replicaA.Close(context.Background())
	}()

	if err := replicaA.Accept(
		context.Background(),
		project,
		[]errortrack.AcceptedEvent{inboxEvent("skew-ev-1")},
	); err != nil {
		t.Fatal(err)
	}
	select {
	case <-writerA.started:
	case <-time.After(2 * time.Second):
		t.Fatal("replica-a failed to claim/write its event")
	}

	// Replica B's host clock is 10 minutes ahead; Replica C's host clock is 10 minutes behind.
	// Neither replica may steal replica-a's unexpired 1-minute claim.
	replicaB, err := errortrack.NewInbox(store, writerB, errortrack.InboxOptions{
		Owner:        "replica-b-ahead",
		Now:          func() time.Time { return baseNow.Add(10 * time.Minute) },
		ClaimTTL:     time.Minute,
		PollInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = replicaB.Close(context.Background()) }()

	replicaC, err := errortrack.NewInbox(store, writerC, errortrack.InboxOptions{
		Owner:        "replica-c-behind",
		Now:          func() time.Time { return baseNow.Add(-10 * time.Minute) },
		ClaimTTL:     time.Minute,
		PollInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = replicaC.Close(context.Background()) }()

	// Advance DB clock to 1ms before lease expiry: still no takeover.
	dbNow.Store(baseNow.Add(time.Minute - time.Millisecond).UnixNano())
	time.Sleep(50 * time.Millisecond)
	if calls := writerB.calls.Load(); calls != 0 {
		t.Fatalf("replica-b with +10m host clock skew stole unexpired claim (writer calls=%d)", calls)
	}
	if calls := writerC.calls.Load(); calls != 0 {
		t.Fatalf("replica-c with -10m host clock skew stole unexpired claim (writer calls=%d)", calls)
	}

	// Advance DB clock past lease expiry: one of the other replicas now takes over and completes the item.
	dbNow.Store(baseNow.Add(time.Minute).UnixNano())
	waitInbox(t, replicaB, func(d errortrack.InboxDiagnostics) bool { return d.ActiveItems == 0 })
	if writerB.calls.Load()+writerC.calls.Load() != 1 {
		t.Fatalf("expected exactly 1 takeover write after DB lease expiry, got b=%d c=%d",
			writerB.calls.Load(), writerC.calls.Load())
	}
}

type retryLifecycleNotifyStore struct {
	*meta.Store
	retried chan struct{}
}

func (s *retryLifecycleNotifyStore) RetryIssueLifecycleEvent(
	ctx context.Context,
	id int64,
	owner string,
	claimEpoch int64,
	retryAfter time.Duration,
	reason string,
) error {
	err := s.Store.RetryIssueLifecycleEvent(ctx, id, owner, claimEpoch, retryAfter, reason)
	select {
	case s.retried <- struct{}{}:
	default:
	}
	return err
}

func TestInboxLifecycleHostClockSkewAndRetryBackoffUseDatabaseClock(t *testing.T) {
	store, project := newInboxTestStore(t, "skew-lifecycle")
	baseNow := time.Date(2026, 11, 24, 11, 0, 0, 0, time.UTC)
	var dbNow atomic.Int64
	dbNow.Store(baseNow.UnixNano())
	store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, dbNow.Load()).UTC() })
	t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

	// Seed a durable issue_lifecycle_events row using a DB-aligned host clock
	// and no OnChange callback.
	seeder, err := errortrack.NewInbox(store, &inboxTestWriter{}, errortrack.InboxOptions{
		Owner:        "seeder",
		Now:          func() time.Time { return baseNow },
		ClaimTTL:     time.Minute,
		PollInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := seeder.Accept(
		context.Background(),
		project,
		[]errortrack.AcceptedEvent{inboxEvent("lc-skew-1")},
	); err != nil {
		t.Fatal(err)
	}
	waitInbox(t, seeder, func(d errortrack.InboxDiagnostics) bool { return d.ActiveItems == 0 })
	if err := seeder.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Replica A (DB-aligned host clock) claims the lifecycle event and blocks in OnChange.
	startedA := make(chan struct{}, 1)
	releaseA := make(chan struct{})
	retriedB := make(chan struct{}, 1)
	var releaseAOnce sync.Once
	closeA := func() { releaseAOnce.Do(func() { close(releaseA) }) }
	var callsB, callsC atomic.Int64

	dispatcherA, err := errortrack.NewInbox(store, &inboxTestWriter{}, errortrack.InboxOptions{
		Owner:        "lc-a",
		Now:          func() time.Time { return baseNow },
		ClaimTTL:     time.Minute,
		PollInterval: time.Hour,
		OnChange: func(ctx context.Context, _ errortrack.IssueChange) error {
			select {
			case startedA <- struct{}{}:
			default:
			}
			select {
			case <-releaseA:
				return errors.New("transient alert failure")
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		closeA()
		_ = dispatcherA.Close(context.Background())
	}()

	select {
	case <-startedA:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatcher-a did not claim its lifecycle event")
	}

	// Competing skewed replicas (+10m ahead and -10m behind) cannot steal the unexpired lease.
	dispatcherB, err := errortrack.NewInbox(
		&retryLifecycleNotifyStore{Store: store, retried: retriedB},
		&inboxTestWriter{},
		errortrack.InboxOptions{
			Owner:        "lc-b-ahead",
			Now:          func() time.Time { return baseNow.Add(10 * time.Minute) },
			ClaimTTL:     time.Minute,
			RetryInitial: 30 * time.Second,
			RetryCap:     30 * time.Second,
			PollInterval: 5 * time.Millisecond,
			OnChange: func(_ context.Context, _ errortrack.IssueChange) error {
				callsB.Add(1)
				return errors.New("transient alert failure")
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dispatcherB.Close(context.Background()) }()

	dispatcherC, err := errortrack.NewInbox(store, &inboxTestWriter{}, errortrack.InboxOptions{
		Owner:        "lc-c-behind",
		Now:          func() time.Time { return baseNow.Add(-10 * time.Minute) },
		ClaimTTL:     time.Minute,
		PollInterval: 5 * time.Millisecond,
		OnChange: func(_ context.Context, _ errortrack.IssueChange) error {
			callsC.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dispatcherC.Close(context.Background()) }()

	dbNow.Store(baseNow.Add(time.Minute - time.Millisecond).UnixNano())
	time.Sleep(50 * time.Millisecond)
	if callsB.Load() != 0 || callsC.Load() != 0 {
		t.Fatalf("skewed lifecycle dispatchers stole unexpired claim: b=%d c=%d", callsB.Load(), callsC.Load())
	}

	// Stop C so B (+10m host clock) deterministically takes over once the DB clock
	// reaches lease expiry, fails with a transient error, and persists a 30s retry
	// backoff that must be measured from the DB clock (baseNow+1m), not B's +10m host clock.
	_ = dispatcherC.Close(context.Background())
	dbNow.Store(baseNow.Add(time.Minute).UnixNano())
	select {
	case <-retriedB:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatcher-b did not take over and persist lifecycle retry after DB lease expiry")
	}
	if callsB.Load() != 1 {
		t.Fatalf("expected exactly 1 takeover dispatch by lc-b-ahead, got %d", callsB.Load())
	}
	if err := dispatcherB.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	closeA()
	if err := dispatcherA.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	dbNow.Store(baseNow.Add(time.Minute + 30*time.Second - time.Millisecond).UnixNano())
	early, err := store.ClaimIssueLifecycleEvents(context.Background(), "probe", 10, time.Minute)
	if err != nil || len(early) != 0 {
		t.Fatalf("lifecycle retry became claimable before DB backoff elapsed: %#v err=%v", early, err)
	}
	dbNow.Store(baseNow.Add(time.Minute + 30*time.Second).UnixNano())
	due, err := store.ClaimIssueLifecycleEvents(context.Background(), "probe", 10, time.Minute)
	if err != nil || len(due) != 1 {
		t.Fatalf("lifecycle retry not claimable at DB clock + 30s: %#v err=%v", due, err)
	}
}

type zeroClaimUntilStore struct {
	*meta.Store
}

func (s *zeroClaimUntilStore) ClaimErrorEvents(
	ctx context.Context,
	owner string,
	limit int,
	ttl time.Duration,
) ([]errortrack.InboxItem, error) {
	items, err := s.Store.ClaimErrorEvents(ctx, owner, limit, ttl)
	for idx := range items {
		items[idx].ClaimUntil = time.Time{}
	}
	return items, err
}

func (s *zeroClaimUntilStore) ClaimIssueLifecycleEvents(
	ctx context.Context,
	owner string,
	limit int,
	ttl time.Duration,
) ([]errortrack.LifecycleEvent, error) {
	events, err := s.Store.ClaimIssueLifecycleEvents(ctx, owner, limit, ttl)
	for idx := range events {
		events[idx].ClaimUntil = time.Time{}
	}
	return events, err
}

func TestInboxRetryBackoffAndLocalExpiryIgnoreHostDBSkew(t *testing.T) {
	t.Run("holder with +10m host clock ahead does not drop its own claim", func(t *testing.T) {
		store, project := newInboxTestStore(t, "skew-holder-ahead")
		baseNow := time.Date(2026, 11, 24, 12, 30, 0, 0, time.UTC)
		store.SetDatabaseClockForTest(func() time.Time { return baseNow })
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		var logBuf bytes.Buffer
		var logMu sync.Mutex
		logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, nil))
		var hostNanos atomic.Int64
		hostNanos.Store(baseNow.Add(10 * time.Minute).UnixNano())
		sym := &clockAdvancingSymbolicator{now: &hostNanos, step: 0}
		writer := &inboxTestWriter{}
		dispatched := make(chan errortrack.IssueChange, 1)

		inbox, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{
			Owner:        "replica-ahead",
			Logger:       logger,
			Now:          func() time.Time { return time.Unix(0, hostNanos.Load()).UTC() },
			Symbolicator: sym,
			ClaimTTL:     time.Minute,
			PollInterval: 5 * time.Millisecond,
			OnChange: func(_ context.Context, change errortrack.IssueChange) error {
				select {
				case dispatched <- change:
				default:
				}
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = inbox.Close(context.Background()) }()

		if err := inbox.Accept(
			context.Background(),
			project,
			[]errortrack.AcceptedEvent{inboxEvent("ahead-holder-1")},
		); err != nil {
			t.Fatal(err)
		}
		waitInbox(t, inbox, func(d errortrack.InboxDiagnostics) bool { return d.ActiveItems == 0 })
		select {
		case <-dispatched:
		case <-time.After(2 * time.Second):
			t.Fatal("replica with +10m host clock dropped its own lifecycle claim")
		}
		if err := inbox.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if sym.calls.Load() != 1 || writer.calls.Load() != 1 {
			t.Fatalf("expected 1 symbolication and 1 write, got sym=%d writer=%d",
				sym.calls.Load(), writer.calls.Load())
		}
		logMu.Lock()
		logged := logBuf.String()
		logMu.Unlock()
		if strings.Contains(logged, "claim lease expired") || strings.Contains(logged, "insufficient remaining lease") {
			t.Fatalf("ahead holder unexpectedly treated its fresh claim as expired:\n%s", logged)
		}
	})

	t.Run("error inbox retry backoff uses database clock despite +10m host skew", func(t *testing.T) {
		store, project := newInboxTestStore(t, "skew-retry-backoff")
		baseNow := time.Date(2026, 11, 24, 13, 0, 0, 0, time.UTC)
		var dbNow atomic.Int64
		dbNow.Store(baseNow.UnixNano())
		store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, dbNow.Load()).UTC() })
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		writer := &inboxTestWriter{fail: true}
		inbox, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{
			Owner:        "replica-retry-ahead",
			Now:          func() time.Time { return baseNow.Add(10 * time.Minute) },
			ClaimTTL:     time.Minute,
			MaxAttempts:  5,
			RetryInitial: 30 * time.Second,
			RetryCap:     30 * time.Second,
			PollInterval: time.Hour,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := inbox.Accept(
			context.Background(),
			project,
			[]errortrack.AcceptedEvent{inboxEvent("retry-skew-1")},
		); err != nil {
			t.Fatal(err)
		}
		waitInbox(t, inbox, func(d errortrack.InboxDiagnostics) bool { return d.RetriesTotal == 1 })
		if err := inbox.Close(context.Background()); err != nil {
			t.Fatal(err)
		}

		// Backoff must be measured from baseNow (DB clock), not baseNow+10m (host clock).
		dbNow.Store(baseNow.Add(30*time.Second - time.Millisecond).UnixNano())
		early, err := store.ClaimErrorEvents(context.Background(), "probe", 10, time.Minute)
		if err != nil || len(early) != 0 {
			t.Fatalf("early claim at DB delay-1ms=%#v err=%v", early, err)
		}
		dbNow.Store(baseNow.Add(30 * time.Second).UnixNano())
		due, err := store.ClaimErrorEvents(context.Background(), "probe", 10, time.Minute)
		if err != nil || len(due) != 1 || due[0].EventID != "retry-skew-1" {
			t.Fatalf("due claim at DB delay=%#v err=%v", due, err)
		}
	})

	t.Run("local lease expiry still fires when host clock lags DB clock by 10m", func(t *testing.T) {
		store, project := newInboxTestStore(t, "skew-local-expiry")
		dbTime := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
		store.SetDatabaseClockForTest(func() time.Time { return dbTime })
		t.Cleanup(func() { store.SetDatabaseClockForTest(nil) })

		var logBuf bytes.Buffer
		var logMu sync.Mutex
		logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, nil))

		// Host clock is 10 minutes behind DB clock; item 1 symbolication consumes
		// the full 1-minute ClaimTTL locally. Item 2 must be skipped locally even
		// though hostNow (dbTime - 9m) is still well before db ClaimUntil (dbTime + 1m).
		var hostNanos atomic.Int64
		hostNanos.Store(dbTime.Add(-10 * time.Minute).UnixNano())
		sym := &clockAdvancingSymbolicator{now: &hostNanos, step: time.Minute}
		writer := &inboxTestWriter{}

		inbox, err := errortrack.NewInbox(store, writer, errortrack.InboxOptions{
			Owner:        "replica-behind",
			Logger:       logger,
			Now:          func() time.Time { return time.Unix(0, hostNanos.Load()).UTC() },
			Symbolicator: sym,
			ClaimTTL:     time.Minute,
			PollInterval: time.Hour,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = inbox.Close(context.Background()) }()

		if err := inbox.Accept(context.Background(), project, []errortrack.AcceptedEvent{
			inboxEvent("local-exp-1"),
			inboxEvent("local-exp-2"),
		}); err != nil {
			t.Fatal(err)
		}

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			logMu.Lock()
			logged := logBuf.String()
			logMu.Unlock()
			if strings.Contains(logged, "skip error Inbox item after claim lease expired") {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := inbox.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if sym.calls.Load() != 1 || writer.calls.Load() != 0 {
			t.Fatalf("expected item 1 symbolicated and both skipped after full lease elapsed, got sym=%d writer=%d",
				sym.calls.Load(), writer.calls.Load())
		}
		logMu.Lock()
		logged := logBuf.String()
		logMu.Unlock()
		if !strings.Contains(logged, "skip error Inbox item after claim lease expired") {
			t.Fatalf("expected local lease expiry warning log, got: %s", logged)
		}
	})

	t.Run("store omitting claim metadata cannot disable local lease expiry check", func(t *testing.T) {
		baseStore, project := newInboxTestStore(t, "zero-claim-meta-local-expiry")
		wrapped := &zeroClaimUntilStore{Store: baseStore}
		dbTime := time.Date(2026, 11, 24, 15, 0, 0, 0, time.UTC)
		baseStore.SetDatabaseClockForTest(func() time.Time { return dbTime })
		t.Cleanup(func() { baseStore.SetDatabaseClockForTest(nil) })

		var logBuf bytes.Buffer
		var logMu sync.Mutex
		logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, nil))

		var hostNanos atomic.Int64
		hostNanos.Store(dbTime.UnixNano())
		sym := &clockAdvancingSymbolicator{now: &hostNanos, step: time.Minute}
		writer := &inboxTestWriter{}

		inbox, err := errortrack.NewInbox(wrapped, writer, errortrack.InboxOptions{
			Owner:        "replica-zero-meta",
			Logger:       logger,
			Now:          func() time.Time { return time.Unix(0, hostNanos.Load()).UTC() },
			Symbolicator: sym,
			ClaimTTL:     time.Minute,
			PollInterval: time.Hour,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = inbox.Close(context.Background()) }()

		if err := inbox.Accept(context.Background(), project, []errortrack.AcceptedEvent{
			inboxEvent("zero-meta-1"),
			inboxEvent("zero-meta-2"),
		}); err != nil {
			t.Fatal(err)
		}

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			logMu.Lock()
			logged := logBuf.String()
			logMu.Unlock()
			if strings.Contains(logged, "skip error Inbox item after claim lease expired") {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := inbox.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if sym.calls.Load() != 1 || writer.calls.Load() != 0 {
			t.Fatalf("expected local expiry enforced from worker ClaimTTL, got sym=%d writer=%d",
				sym.calls.Load(), writer.calls.Load())
		}
		logMu.Lock()
		logged := logBuf.String()
		logMu.Unlock()
		if !strings.Contains(logged, "skip error Inbox item after claim lease expired") {
			t.Fatalf("expected local lease expiry warning log, got: %s", logged)
		}

		// Also verify lifecycle dispatch enforces worker ClaimTTL when ClaimUntil is zeroed.
		seeder, err := errortrack.NewInbox(baseStore, &inboxTestWriter{}, errortrack.InboxOptions{
			Owner:        "lc-zero-meta-seeder",
			Now:          func() time.Time { return dbTime },
			ClaimTTL:     time.Minute,
			PollInterval: 5 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Use distinct event types so two separate Issues (and two lifecycle events) are created.
		ev1 := inboxEvent("lc-zero-meta-1")
		ev1.Event.Exception.Type = "ZeroMetaErrorA"
		ev1.Raw, _ = json.Marshal(ev1.Event)
		ev2 := inboxEvent("lc-zero-meta-2")
		ev2.Event.Exception.Type = "ZeroMetaErrorB"
		ev2.Raw, _ = json.Marshal(ev2.Event)
		if err := seeder.Accept(context.Background(), project, []errortrack.AcceptedEvent{ev1, ev2}); err != nil {
			t.Fatal(err)
		}
		// Advance DB clock so the previous two unprocessed items are not blocking seeder; just wait for our 2 events.
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			issues, err := baseStore.ListIssues(context.Background(), project.ID, meta.IssueListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(issues) >= 2 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := seeder.Close(context.Background()); err != nil {
			t.Fatal(err)
		}

		var lcLogBuf bytes.Buffer
		var lcLogMu sync.Mutex
		lcLogger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &lcLogMu, buf: &lcLogBuf}, nil))
		var lcHostNanos atomic.Int64
		lcHostNanos.Store(dbTime.UnixNano())
		var lcCalls atomic.Int64

		lcInbox, err := errortrack.NewInbox(wrapped, &inboxTestWriter{}, errortrack.InboxOptions{
			Owner:        "lc-replica-zero-meta",
			Logger:       lcLogger,
			Now:          func() time.Time { return time.Unix(0, lcHostNanos.Load()).UTC() },
			ClaimTTL:     time.Minute,
			PollInterval: time.Hour,
			OnChange: func(_ context.Context, _ errortrack.IssueChange) error {
				if lcCalls.Add(1) == 1 {
					lcHostNanos.Add(int64(time.Minute))
				}
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lcInbox.Close(context.Background()) }()

		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			lcLogMu.Lock()
			logged := lcLogBuf.String()
			lcLogMu.Unlock()
			if strings.Contains(logged, "skip issue lifecycle event after claim lease expired") {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := lcInbox.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if lcCalls.Load() != 1 {
			t.Fatalf("expected 1 lifecycle dispatch before local expiry skipped the 2nd, got %d", lcCalls.Load())
		}
		lcLogMu.Lock()
		lcLogged := lcLogBuf.String()
		lcLogMu.Unlock()
		if !strings.Contains(lcLogged, "skip issue lifecycle event after claim lease expired") {
			t.Fatalf("expected lifecycle local lease expiry warning log, got: %s", lcLogged)
		}
	})
}
