package query

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/storage"
)

func TestStorageQuerierProjectIsolationFailClosedAndLimits(t *testing.T) {
	var seenHeaders http.Header
	var seenQuery url.Values
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHeaders = r.Header.Clone()
		seenQuery = r.URL.Query()
		switch r.URL.Path {
		case "/api/v1/labels":
			_, _ = w.Write([]byte(`{"status":"success","data":["job","service"]}`))
		case "/select/logsql/query":
			_, _ = w.Write([]byte(`{"_msg":"ok"}` + "\n"))
		case "/large":
			_, _ = w.Write(bytes.Repeat([]byte("a"), 2048))
		case "/fail":
			http.Error(w, "upstream exploded", http.StatusBadGateway)
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer upstream.Close()

	backend, err := storage.New(
		upstream.URL,
		upstream.URL,
		upstream.URL,
		upstream.URL,
		upstream.Client(),
	)
	if err != nil {
		t.Fatal(err)
	}
	q := NewStorageQuerier(StorageQuerierConfig{
		Backend: backend,
		Client:  upstream.Client(),
		IsolateMetrics: func(values url.Values, slug string) error {
			if slug == "" {
				return errors.New("empty slug")
			}
			values.Set("extra_filters[]", fmt.Sprintf(`{project_id=%q}`, slug))
			return nil
		},
	})

	// 1. Metrics isolation must not mutate caller params and must fail closed on empty slug.
	params := url.Values{"limit": {"50"}}
	labels, err := q.MetricsStringList(
		context.Background(),
		meta.ProjectInfo{ID: 7, Slug: "alpha"},
		"/api/v1/labels",
		params,
	)
	if err != nil || len(labels) != 2 {
		t.Fatalf("MetricsStringList=%v err=%v", labels, err)
	}
	if params.Get("extra_filters[]") != "" {
		t.Fatalf("caller params mutated: %v", params)
	}
	if seenQuery.Get("extra_filters[]") != `{project_id="alpha"}` {
		t.Fatalf("missing metrics isolation: %v", seenQuery)
	}
	if _, err := q.Query(
		context.Background(),
		meta.ProjectInfo{ID: 7, Slug: ""},
		SignalMetrics,
		"/api/v1/query",
		nil,
	); err == nil {
		t.Fatal("expected fail-closed error for empty project slug")
	}

	// 2. Logs and traces fail closed when project.ID <= 0 and set tenant headers when > 0.
	for _, sig := range []Signal{SignalLogs, SignalTraces} {
		if _, err := q.Query(
			context.Background(),
			meta.ProjectInfo{ID: 0, Slug: "alpha"},
			sig,
			"/select/logsql/query",
			nil,
		); !errors.Is(err, storage.ErrInvalidTenant) {
			t.Fatalf("expected ErrInvalidTenant for %s with project ID 0, got %v", sig, err)
		}
	}
	if _, err := q.Query(
		context.Background(),
		meta.ProjectInfo{ID: 9, Slug: "alpha"},
		SignalTraces,
		"/select/logsql/query",
		url.Values{"query": {"*"}},
	); err != nil {
		t.Fatalf("traces query err=%v", err)
	}
	if seenHeaders.Get("AccountID") != "0" || seenHeaders.Get("ProjectID") != "9" ||
		seenQuery.Get("disable_latency_offset") != "true" {
		t.Fatalf("traces headers=%v query=%v", seenHeaders, seenQuery)
	}

	// 2b. Verify read/write URL separation: queries must target LogsQueryBase/TracesQueryBase, never ingest URLs.
	ingestCalled := false
	ingestOnly := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ingestCalled = true
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ingestOnly.Close()
	splitBackend, err := storage.NewWithOptions(storage.BackendOptions{
		MetricsQueryURL:  upstream.URL,
		MetricsIngestURL: ingestOnly.URL,
		Logs:             storage.SignalEndpoint{QueryURL: upstream.URL, IngestURL: ingestOnly.URL},
		Traces:           storage.SignalEndpoint{QueryURL: upstream.URL, IngestURL: ingestOnly.URL},
	}, upstream.Client())
	if err != nil {
		t.Fatal(err)
	}
	splitQ := NewStorageQuerier(StorageQuerierConfig{
		Backend: splitBackend,
		Client:  upstream.Client(),
	})
	if _, err := splitQ.Query(
		context.Background(),
		meta.ProjectInfo{ID: 9, Slug: "alpha"},
		SignalLogs,
		"/select/logsql/query",
		nil,
	); err != nil {
		t.Fatalf("split logs query err=%v", err)
	}
	if _, err := splitQ.Query(
		context.Background(),
		meta.ProjectInfo{ID: 9, Slug: "alpha"},
		SignalTraces,
		"/select/logsql/query",
		nil,
	); err != nil {
		t.Fatalf("split traces query err=%v", err)
	}
	if ingestCalled {
		t.Fatal("read-only StorageQuerier routed a query to ingest endpoint instead of query endpoint")
	}

	// 3. Size ceiling and non-2xx errors.
	if _, err := q.QueryWithLimit(
		context.Background(),
		meta.ProjectInfo{ID: 9, Slug: "alpha"},
		SignalLogs,
		"/large",
		nil,
		1024,
	); !errors.Is(
		err,
		ErrResponseTooLarge,
	) {
		t.Fatalf("large response err=%v want ErrResponseTooLarge", err)
	}
	if _, err := q.Query(
		context.Background(),
		meta.ProjectInfo{ID: 9, Slug: "alpha"},
		SignalLogs,
		"/fail",
		nil,
	); err == nil ||
		!strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("502 err=%v want HTTP 502", err)
	}
}

func TestValidateTraceIDAndIssueEventsLogsQL(t *testing.T) {
	for _, good := range []string{"0", "deadbeef", "0123456789abcdefABCDEF0123456789"} {
		if len(good) <= 32 && !ValidateTraceID(good) {
			t.Fatalf("ValidateTraceID(%q)=false want true", good)
		}
	}
	for _, bad := range []string{"", " ", "../issues", "services", "trace-1", strings.Repeat("a", 33)} {
		if ValidateTraceID(bad) {
			t.Fatalf("ValidateTraceID(%q)=true want false", bad)
		}
	}
	expr := IssueEventsLogsQL("fp-1", "ev-2", 10)
	if !strings.Contains(expr, `fingerprint:="fp-1"`) || !strings.Contains(expr, `event_id:="ev-2"`) ||
		!strings.Contains(expr, "uniq by") || !strings.Contains(expr, "sort by (_time) desc") ||
		!strings.Contains(expr, "limit 10") {
		t.Fatalf("IssueEventsLogsQL=%q", expr)
	}
	var lines []string
	err := ReadVLogsLines(strings.NewReader("{\"a\":1}\n\n{\"b\":2}\n"), 1024, func(line []byte) {
		lines = append(lines, string(line))
	})
	if err != nil || len(lines) != 2 {
		t.Fatalf("ReadVLogsLines lines=%v err=%v", lines, err)
	}
}

func TestStorageQuerierSanitizesTransportErrorsAndEnforcesDefaultTimeout(t *testing.T) {
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer stalled.Close()

	// Closed server triggers *url.Error + dial tcp connection refused containing internal host:port.
	closedSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()

	backend, err := storage.New(closedURL, closedURL, closedURL, closedURL, &http.Client{})
	if err != nil {
		t.Fatal(err)
	}
	q := NewStorageQuerier(StorageQuerierConfig{
		Backend:        backend,
		Client:         &http.Client{}, // Timeout == 0, matching gateway's shared transport client
		DefaultTimeout: 80 * time.Millisecond,
	})
	_, err = q.Query(
		context.Background(),
		meta.ProjectInfo{ID: 7, Slug: "alpha"},
		SignalLogs,
		"/select/logsql/query",
		url.Values{"query": {"*"}},
	)
	if err == nil {
		t.Fatal("expected error against closed upstream")
	}
	if strings.Contains(err.Error(), closedURL) || strings.Contains(err.Error(), "127.0.0.1") ||
		strings.Contains(err.Error(), "/select/logsql/query") {
		t.Fatalf("transport error leaked internal upstream URL/IP: %v", err)
	}

	stalledBackend, err := storage.New(stalled.URL, stalled.URL, stalled.URL, stalled.URL, &http.Client{})
	if err != nil {
		t.Fatal(err)
	}
	stalledQ := NewStorageQuerier(StorageQuerierConfig{
		Backend:        stalledBackend,
		Client:         &http.Client{}, // Timeout == 0
		DefaultTimeout: 80 * time.Millisecond,
	})
	_, err = stalledQ.Query(
		context.Background(), // no deadline, matching Fiber c.Context()
		meta.ProjectInfo{ID: 7, Slug: "alpha"},
		SignalLogs,
		"/select/logsql/query",
		url.Values{"query": {"*"}},
	)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected default timeout error, got %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout error must keep its context cause for 504 mapping, got %v", err)
	}
	if strings.Contains(err.Error(), stalled.URL) || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("timeout error leaked internal upstream URL/IP: %v", err)
	}
}
