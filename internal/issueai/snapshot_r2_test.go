package issueai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/query"
	"github.com/eimsound/lazy-observe/internal/storage"
)

func openSQLiteSnapshotEnv(t *testing.T) snapshotDialectEnv {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "meta.db")
	store, err := meta.OpenStore(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return snapshotDialectEnv{name: "sqlite", isPG: false, dbURL: dbPath, store: store}
}

func writeSingleEvent(
	t *testing.T,
	writer *errortrack.VictoriaLogsWriter,
	proj meta.ProjectInfo,
	fp string,
	ev errortrack.Event,
	raw json.RawMessage,
) {
	t.Helper()
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	errs := writer.WriteErrorEvents(context.Background(), []errortrack.PreparedEvent{{
		Project:     errortrack.Project{ID: proj.ID, Slug: proj.Slug},
		Raw:         raw,
		Event:       ev,
		Fingerprint: fp,
	}})
	if len(errs) != 1 || errs[0] != nil {
		t.Fatalf("WriteErrorEvents(%s): %v", ev.EventID, errs)
	}
}

func TestSnapshotParsersRejectMalformed200Responses(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	zeroWait := time.Duration(0)
	const traceID = "0123456789abcdef0123456789abcdef"

	const (
		html502Body  = `<html><body><h1>502 Bad Gateway</h1></body></html>`
		errorRowBody = `{"error":"too many rows"}`
	)

	// 1. Occurrences parser (core): malformed 200 bodies and valid-but-empty body
	// all fail as context unavailable (stage "events") and leave 0 snapshot rows.
	occCases := []struct {
		name string
		body string
	}{
		{"html_502", html502Body},
		{"truncated_record", `{"event_id":"ev-1","symbolicated_event":"{\"event_id\":\"ev-1"`},
		{"error_json", errorRowBody},
		{"valid_empty", ""},
		{
			"mixed_valid_and_malformed",
			fmt.Sprintf(
				`{"_time":%q,"event_id":"ev-ok","symbolicated_event":%q}`+"\n"+`{"event_id":"ev-bad","symbolicated_event":123}`,
				clock.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano),
				fmt.Sprintf(
					`{"event_id":"ev-ok","timestamp":%q,"level":"error","message":"ok"}`,
					clock.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano),
				),
			),
		},
	}
	for i, tc := range occCases {
		t.Run("occurrences/"+tc.name, func(t *testing.T) {
			owner := fmt.Sprintf("agent-parse-occ-%d", i)
			_, _, claim := createIssueAndClaimJob(
				t, env, clock,
				fmt.Sprintf("parse-occ-%d", i), fmt.Sprintf("fp-parse-occ-%d", i),
				"ParseOccErr", testDefaultContextBudgetBytes, fmt.Sprintf("idem-occ-%d", i), owner,
			)
			backend := newSnapshotTestBackend()
			body := tc.body
			backend.rawEventsBody = &body
			querier, _ := newTestStorageQuerierAndWriter(t, backend)
			builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
				Store:          env.store,
				Querier:        querier,
				VisibilityWait: &zeroWait,
			})
			_, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
			var unavail *ContextUnavailableError
			if !errors.Is(err, ErrContextUnavailable) || !errors.As(err, &unavail) || unavail.Stage != "events" {
				t.Fatalf("occurrences %s: err=%v want ContextUnavailableError(events)", tc.name, err)
			}
			if rows := countContextSnapshotRows(t, env, claim.Job.ID); rows != 0 {
				t.Fatalf("occurrences %s: rows=%d want=0", tc.name, rows)
			}
		})
	}

	// 2. Trace parser: non-conforming 200 bodies -> source_unavailable ([trace]);
	// valid empty {"data":[]} -> no_data (not unavailable).
	traceCases := []struct {
		name            string
		body            string
		wantUnavailable bool
	}{
		{"html_502", html502Body, true},
		{"truncated_json", `{"data":[{"traceID":"` + traceID + `","spans":[{`, true},
		{"error_json", errorRowBody, true},
		{"missing_data_key", `{}`, true},
		{"errors_array_nonempty", `{"data":[],"errors":[{"code":500,"msg":"query failed"}]}`, true},
		{"trailing_garbage", `{"data":[]} trailing`, true},
		{"valid_empty", `{"data":[]}`, false},
	}
	for i, tc := range traceCases {
		t.Run("trace/"+tc.name, func(t *testing.T) {
			owner := fmt.Sprintf("agent-parse-trace-%d", i)
			fp := fmt.Sprintf("fp-parse-trace-%d", i)
			proj, _, claim := createIssueAndClaimJob(
				t, env, clock,
				fmt.Sprintf("parse-trace-%d", i), fp,
				"ParseTraceErr", testDefaultContextBudgetBytes, fmt.Sprintf("idem-trace-%d", i), owner,
			)
			backend := newSnapshotTestBackend()
			body := tc.body
			backend.rawTraceBody = &body
			emptyLogs := ""
			backend.rawTraceLogsBody = &emptyLogs
			querier, writer := newTestStorageQuerierAndWriter(t, backend)
			writeSingleEvent(t, writer, proj, fp, errortrack.Event{
				EventID:   "ev-trace-1",
				Timestamp: claim.Job.ContextCutoffAt.Add(-time.Minute),
				Level:     "error",
				Exception: errortrack.Exception{Type: "Err", Value: "boom"},
				Contexts:  &errortrack.Contexts{Trace: &errortrack.TraceContext{TraceID: traceID}},
			}, nil)
			builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
				Store:          env.store,
				Querier:        querier,
				VisibilityWait: &zeroWait,
			})
			res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
			if err != nil {
				t.Fatalf("trace %s: err=%v", tc.name, err)
			}
			m := assertManifestInvariants(
				t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, owner, claim.ClaimEpoch,
			)
			cat2 := m.Categories[1]
			if tc.wantUnavailable {
				if cat2.Reason != ContextOmissionReasonSourceUnavailable ||
					len(cat2.UnavailableSources) != 1 || cat2.UnavailableSources[0] != ContextSourceTrace {
					t.Fatalf("trace %s: cat2=%+v want source_unavailable [trace]", tc.name, cat2)
				}
			} else {
				if cat2.Reason != ContextOmissionReasonNoData || len(cat2.UnavailableSources) != 0 {
					t.Fatalf("trace %s: cat2=%+v want no_data with no unavailable_sources", tc.name, cat2)
				}
			}
		})
	}

	// 3. Trace-ID logs parser: non-conforming 200 bodies -> source_unavailable ([trace_logs]);
	// valid empty "" -> no_data (not unavailable).
	logCases := []struct {
		name            string
		body            string
		wantUnavailable bool
	}{
		{"html_502", html502Body, true},
		{"truncated_record", `{"_time":"2026-12-20T09:59:00Z","message":"cut`, true},
		{"error_json", errorRowBody, true},
		{"json_without_timestamp_or_error", "{\"_msg\":\"x\"}\n{\"_msg\":\"y\"}\n", true},
		{
			"mixed_valid_and_malformed",
			fmt.Sprintf(
				`{"_time":%q,"level":"error","trace_id":%q,"message":"good"}`+"\n"+`{"_time":truncated`,
				clock.Now().Add(-30*time.Second).UTC().Format(time.RFC3339Nano),
				traceID,
			),
			true,
		},
		{"valid_empty", "", false},
	}
	for i, tc := range logCases {
		t.Run("trace_logs/"+tc.name, func(t *testing.T) {
			owner := fmt.Sprintf("agent-parse-logs-%d", i)
			fp := fmt.Sprintf("fp-parse-logs-%d", i)
			proj, _, claim := createIssueAndClaimJob(
				t, env, clock,
				fmt.Sprintf("parse-logs-%d", i), fp,
				"ParseLogsErr", testDefaultContextBudgetBytes, fmt.Sprintf("idem-logs-%d", i), owner,
			)
			backend := newSnapshotTestBackend()
			emptyTrace := `{"data":[]}`
			backend.rawTraceBody = &emptyTrace
			body := tc.body
			backend.rawTraceLogsBody = &body
			querier, writer := newTestStorageQuerierAndWriter(t, backend)
			writeSingleEvent(t, writer, proj, fp, errortrack.Event{
				EventID:   "ev-log-1",
				Timestamp: claim.Job.ContextCutoffAt.Add(-time.Minute),
				Level:     "error",
				Exception: errortrack.Exception{Type: "Err", Value: "boom"},
				Contexts:  &errortrack.Contexts{Trace: &errortrack.TraceContext{TraceID: traceID}},
			}, nil)
			builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
				Store:          env.store,
				Querier:        querier,
				VisibilityWait: &zeroWait,
			})
			res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
			if err != nil {
				t.Fatalf("trace_logs %s: err=%v", tc.name, err)
			}
			m := assertManifestInvariants(
				t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, owner, claim.ClaimEpoch,
			)
			cat2 := m.Categories[1]
			if tc.wantUnavailable {
				if cat2.Reason != ContextOmissionReasonSourceUnavailable ||
					len(cat2.UnavailableSources) != 1 || cat2.UnavailableSources[0] != ContextSourceTraceLogs {
					t.Fatalf("trace_logs %s: cat2=%+v want source_unavailable [trace_logs]", tc.name, cat2)
				}
			} else {
				if cat2.Reason != ContextOmissionReasonNoData || len(cat2.UnavailableSources) != 0 {
					t.Fatalf("trace_logs %s: cat2=%+v want no_data with no unavailable_sources", tc.name, cat2)
				}
			}
		})
	}

	// 4. Metrics parser: non-conforming 200 bodies -> source_unavailable;
	// valid empty {"status":"success","data":{"result":[]}} -> no_data.
	metricCases := []struct {
		name            string
		body            string
		wantUnavailable bool
	}{
		{"html_502", html502Body, true},
		{"truncated_json", `{"status":"success","data":{"result":[{"metric":{"a":"b"}`, true},
		{"error_json", errorRowBody, true},
		{"status_error", `{"status":"error","error":"too many series"}`, true},
		{
			"status_error_with_empty_matrix_result",
			`{"status":"error","data":{"resultType":"matrix","result":[]}}`,
			true,
		},
		{"missing_result", `{"status":"success","data":{}}`, true},
		{"trailing_garbage", `{"status":"success","data":{"result":[]}} extra`, true},
		{"valid_empty", `{"status":"success","data":{"result":[]}}`, false},
	}
	for i, tc := range metricCases {
		t.Run("metrics/"+tc.name, func(t *testing.T) {
			owner := fmt.Sprintf("agent-parse-met-%d", i)
			fp := fmt.Sprintf("fp-parse-met-%d", i)
			proj, _, claim := createIssueAndClaimJob(
				t, env, clock,
				fmt.Sprintf("parse-met-%d", i), fp,
				"ParseMetErr", testDefaultContextBudgetBytes, fmt.Sprintf("idem-met-%d", i), owner,
			)
			backend := newSnapshotTestBackend()
			body := tc.body
			backend.rawMetricsBody = &body
			querier, writer := newTestStorageQuerierAndWriter(t, backend)
			writeSingleEvent(t, writer, proj, fp, errortrack.Event{
				EventID:   "ev-met-1",
				Timestamp: claim.Job.ContextCutoffAt.Add(-time.Minute),
				Level:     "error",
				Exception: errortrack.Exception{Type: "Err", Value: "boom"},
			}, nil)
			builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
				Store:          env.store,
				Querier:        querier,
				VisibilityWait: &zeroWait,
			})
			res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
			if err != nil {
				t.Fatalf("metrics %s: err=%v", tc.name, err)
			}
			m := assertManifestInvariants(
				t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, owner, claim.ClaimEpoch,
			)
			cat5 := m.Categories[4]
			if tc.wantUnavailable {
				if cat5.Reason != ContextOmissionReasonSourceUnavailable ||
					len(cat5.UnavailableSources) != 2 ||
					cat5.UnavailableSources[0] != ContextSourceMetricsErrorRate ||
					cat5.UnavailableSources[1] != ContextSourceMetricsRequestRate {
					t.Fatalf(
						"metrics %s: cat5=%+v want source_unavailable [metrics_error_rate metrics_request_rate]",
						tc.name,
						cat5,
					)
				}
			} else {
				if cat5.Reason != ContextOmissionReasonNoData || len(cat5.UnavailableSources) != 0 {
					t.Fatalf("metrics %s: cat5=%+v want no_data with no unavailable_sources", tc.name, cat5)
				}
			}
		})
	}
}

func TestSnapshotTraceNotFoundVsOutages(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC))
	zeroWait := time.Duration(0)
	const traceID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	// Subcases using real StorageQuerier against HTTP status/body fixtures.
	httpCases := []struct {
		name            string
		status          int
		body            string
		wantUnavailable bool
	}{
		{
			name:            "real_vtraces_404_not_found",
			status:          http.StatusNotFound,
			body:            `{"errors":[{"code":404,"msg":"trace not found"}]}`,
			wantUnavailable: false,
		},
		{
			name:            "jaeger_envelope_404_not_found",
			status:          http.StatusNotFound,
			body:            `{"data":null,"total":0,"limit":0,"offset":0,"errors":[{"code":404,"msg":"trace not found"}]}`,
			wantUnavailable: false,
		},
		{
			name:            "proxy_plain_404_stays_unavailable",
			status:          http.StatusNotFound,
			body:            `404 page not found`,
			wantUnavailable: true,
		},
		{
			name:            "wrong_json_404_stays_unavailable",
			status:          http.StatusNotFound,
			body:            `{"errors":[{"code":404,"msg":"endpoint not found"}]}`,
			wantUnavailable: true,
		},
		{
			name:            "http_404_with_code_500_stays_unavailable",
			status:          http.StatusNotFound,
			body:            `{"errors":[{"code":500,"msg":"trace not found"}]}`,
			wantUnavailable: true,
		},
		{
			name:            "http_500_even_with_not_found_body_stays_unavailable",
			status:          http.StatusInternalServerError,
			body:            `{"errors":[{"code":404,"msg":"trace not found"}]}`,
			wantUnavailable: true,
		},
	}

	for i, tc := range httpCases {
		t.Run(tc.name, func(t *testing.T) {
			fp := fmt.Sprintf("fp-t404-%d", i)
			proj, _, claim := createIssueAndClaimJob(
				t, env, clock,
				fmt.Sprintf("t404-proj-%d", i), fp, "Trace404Err",
				testDefaultContextBudgetBytes, fmt.Sprintf("idem-t404-%d", i), "agent-t404",
			)
			backend := newSnapshotTestBackend()
			body := tc.body
			backend.rawTraceBody = &body
			backend.rawTraceStatus = tc.status
			querier, writer := newTestStorageQuerierAndWriter(t, backend)
			writeSingleEvent(t, writer, proj, fp, errortrack.Event{
				EventID:   "ev-t404",
				Timestamp: claim.Job.ContextCutoffAt.Add(-time.Minute),
				Level:     "error",
				Exception: errortrack.Exception{Type: "Err", Value: "boom"},
				Contexts:  &errortrack.Contexts{Trace: &errortrack.TraceContext{TraceID: traceID}},
			}, nil)

			builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
				Store:          env.store,
				Querier:        querier,
				VisibilityWait: &zeroWait,
			})
			res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
			if err != nil {
				t.Fatalf("%s: EnsureContextSnapshot err=%v", tc.name, err)
			}
			m := assertManifestInvariants(
				t,
				res.Snapshot,
				testDefaultContextBudgetBytes,
				claim.Job.ContextCutoffAt,
				"agent-t404",
				claim.ClaimEpoch,
			)
			cat2 := m.Categories[1]
			if tc.wantUnavailable {
				if cat2.Reason != ContextOmissionReasonSourceUnavailable ||
					len(cat2.UnavailableSources) != 1 || cat2.UnavailableSources[0] != ContextSourceTrace {
					t.Fatalf("%s: cat2=%+v want source_unavailable [trace]", tc.name, cat2)
				}
			} else {
				if cat2.Reason != ContextOmissionReasonNoData || len(cat2.UnavailableSources) != 0 {
					t.Fatalf("%s: cat2=%+v want no_data with no unavailable_sources", tc.name, cat2)
				}
			}
		})
	}

	// Connection refused on traces backend (logs & metrics healthy) -> source_unavailable ([trace]).
	t.Run("connection_refused", func(t *testing.T) {
		fp := "fp-t404-refused"
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "t404-refused", fp, "RefusedErr",
			testDefaultContextBudgetBytes, "idem-t404-refused", "agent-t404",
		)
		backend := newSnapshotTestBackend()
		liveSrv := httptest.NewServer(backend)
		t.Cleanup(liveSrv.Close)

		// Grab an ephemeral port and close it immediately so TCP connect fails with connection refused.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		deadAddr := "http://" + ln.Addr().String()
		_ = ln.Close()

		sig, err := storage.New(liveSrv.URL, liveSrv.URL, liveSrv.URL, deadAddr, liveSrv.Client())
		if err != nil {
			t.Fatal(err)
		}
		querier := query.NewStorageQuerier(query.StorageQuerierConfig{
			Backend:        sig,
			Client:         liveSrv.Client(),
			IsolateMetrics: sig.ApplyMetricsQueryIsolation,
		})
		writer := errortrack.NewVictoriaLogsWriter(sig, liveSrv.Client())
		writeSingleEvent(t, writer, proj, fp, errortrack.Event{
			EventID:   "ev-refused",
			Timestamp: claim.Job.ContextCutoffAt.Add(-time.Minute),
			Level:     "error",
			Exception: errortrack.Exception{Type: "Err", Value: "boom"},
			Contexts:  &errortrack.Contexts{Trace: &errortrack.TraceContext{TraceID: traceID}},
		}, nil)

		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:          env.store,
			Querier:        querier,
			VisibilityWait: &zeroWait,
		})
		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("connection_refused err=%v", err)
		}
		m := assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-t404", claim.ClaimEpoch,
		)
		if m.Categories[1].Reason != ContextOmissionReasonSourceUnavailable ||
			len(m.Categories[1].UnavailableSources) != 1 ||
			m.Categories[1].UnavailableSources[0] != ContextSourceTrace {
			t.Fatalf("connection_refused cat2=%+v want source_unavailable [trace]", m.Categories[1])
		}
	})

	// Traces backend timeout (querier default timeout fires while caller ctx stays live) -> source_unavailable ([trace]).
	t.Run("trace_backend_timeout", func(t *testing.T) {
		fp := "fp-t404-timeout"
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "t404-timeout", fp, "TimeoutErr",
			testDefaultContextBudgetBytes, "idem-t404-timeout", "agent-t404",
		)
		backend := newSnapshotTestBackend()
		liveSrv := httptest.NewServer(backend)
		t.Cleanup(liveSrv.Close)

		unblock := make(chan struct{})
		slowTracesSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		}))
		t.Cleanup(func() {
			close(unblock)
			slowTracesSrv.Close()
		})

		sig, err := storage.New(liveSrv.URL, liveSrv.URL, liveSrv.URL, slowTracesSrv.URL, liveSrv.Client())
		if err != nil {
			t.Fatal(err)
		}
		querier := query.NewStorageQuerier(query.StorageQuerierConfig{
			Backend:        sig,
			Client:         &http.Client{},
			IsolateMetrics: sig.ApplyMetricsQueryIsolation,
			DefaultTimeout: 50 * time.Millisecond,
		})
		writer := errortrack.NewVictoriaLogsWriter(sig, liveSrv.Client())
		writeSingleEvent(t, writer, proj, fp, errortrack.Event{
			EventID:   "ev-timeout",
			Timestamp: claim.Job.ContextCutoffAt.Add(-time.Minute),
			Level:     "error",
			Exception: errortrack.Exception{Type: "Err", Value: "boom"},
			Contexts:  &errortrack.Contexts{Trace: &errortrack.TraceContext{TraceID: traceID}},
		}, nil)

		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:          env.store,
			Querier:        querier,
			VisibilityWait: &zeroWait,
		})
		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("trace_backend_timeout err=%v", err)
		}
		m := assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-t404", claim.ClaimEpoch,
		)
		if m.Categories[1].Reason != ContextOmissionReasonSourceUnavailable ||
			len(m.Categories[1].UnavailableSources) != 1 ||
			m.Categories[1].UnavailableSources[0] != ContextSourceTrace {
			t.Fatalf("trace_backend_timeout cat2=%+v want source_unavailable [trace]", m.Categories[1])
		}
	})
}

func TestSnapshotLargeStacksFieldProjectionAndResponseCapDegradation(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	zeroWait := time.Duration(0)

	// 1. Normal case: verifies LogsQL field projection and normal candidate_limit (100/99/100).
	t.Run("normal_cap_and_field_projection", func(t *testing.T) {
		fp := "fp-cap-normal"
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "cap-normal", fp, "NormalErr",
			testDefaultContextBudgetBytes, "idem-cap-normal", "agent-cap",
		)
		backend := newSnapshotTestBackend()
		querier, writer := newTestStorageQuerierAndWriter(t, backend)
		ingestRichFixture(t, writer, backend, proj, fp, claim.Job.ContextCutoffAt, "")

		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:          env.store,
			Querier:        querier,
			VisibilityWait: &zeroWait,
		})
		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("normal cap build err=%v", err)
		}
		m := assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-cap", claim.ClaimEpoch,
		)
		backend.mu.Lock()
		qExpr := backend.lastEventsQuery
		backend.mu.Unlock()
		wantProjection := "| fields " + snapshotEventProjectedFields
		if !strings.Contains(qExpr, wantProjection) {
			t.Fatalf("events query %q missing projection %q", qExpr, wantProjection)
		}
		if m.Categories[0].CandidateLimit != DefaultSnapshotMaxEvents ||
			m.Categories[2].CandidateLimit != DefaultSnapshotMaxOlderOccurrences ||
			m.Categories[3].CandidateLimit != DefaultSnapshotMaxEvents {
			t.Fatalf(
				"normal candidate_limit mismatch: cat1=%d cat3=%d cat4=%d",
				m.Categories[0].CandidateLimit,
				m.Categories[2].CandidateLimit,
				m.Categories[3].CandidateLimit,
			)
		}
		if !strings.Contains(res.Snapshot.ContextText, `"sampled_occurrences":18,"sampled_occurrences_limit":100`) {
			t.Fatalf("normal identity missing sampled_occurrences_limit=100:\n%s", res.Snapshot.ContextText)
		}
	})

	// 2. 100 events of ~45 KB each (symbolicated_event ~45 KB + raw_event ~45 KB ->
	// > 8 MiB for 100 even after dropping raw_stacktrace/symbolicated_stacktrace)
	// through real StorageQuerier enforcing the default 8 MiB cap:
	// degrades deterministically, succeeds, latest event present, candidate_limit reduced,
	// identical bytes across 20 runs.
	t.Run("100_events_45kb_degrades_deterministically", func(t *testing.T) {
		fp := "fp-cap-large"
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "cap-large", fp, "LargeStackErr",
			testDefaultContextBudgetBytes, "idem-cap-large", "agent-cap",
		)
		backend := newSnapshotTestBackend()
		querier, writer := newTestStorageQuerierAndWriter(t, backend)

		// Build 100 events, each ~45 KB symbolicated_event + ~45 KB raw_event.
		frames := make([]errortrack.Frame, 0, 220)
		for f := range 220 {
			ln := f + 10
			frames = append(frames, errortrack.Frame{
				Function: fmt.Sprintf(
					"com.example.deep.service.CheckoutOrchestrator.executePipelineStageNumber%03d",
					f,
				),
				Filename: fmt.Sprintf(
					"/srv/checkout-service/src/main/java/com/example/deep/service/Stage%03d.java",
					f,
				),
				Lineno:       &ln,
				InApp:        true,
				Symbolicated: true,
			})
		}
		rawPad := strings.Repeat("r", 44*1024)
		for i := range DefaultSnapshotMaxEvents {
			ev := errortrack.Event{
				EventID:     fmt.Sprintf("ev-large-%03d", i),
				Timestamp:   claim.Job.ContextCutoffAt.Add(-time.Duration(i+1) * time.Second),
				Platform:    "java",
				Release:     fmt.Sprintf("v2.0.%d", i%4),
				Environment: "production",
				Level:       "error",
				Exception: errortrack.Exception{
					Type:       "DeepStackOverflowError",
					Value:      fmt.Sprintf("large stack occurrence %03d", i),
					Stacktrace: errortrack.Stacktrace{Frames: frames},
				},
			}
			rawBytes, err := json.Marshal(map[string]any{
				"event_id": ev.EventID,
				"extra":    rawPad,
				"contexts": map[string]any{
					"browser": map[string]any{"name": "Chrome"},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			writeSingleEvent(t, writer, proj, fp, ev, rawBytes)
		}

		rawDB := openRawTestDB(t, env)
		var baseline meta.IssueAIContextSnapshot
		for run := range 20 {
			builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
				Store:          env.store,
				Querier:        querier,
				VisibilityWait: &zeroWait,
			})
			res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
			if err != nil {
				t.Fatalf("run=%d EnsureContextSnapshot err=%v", run, err)
			}
			m := assertManifestInvariants(
				t,
				res.Snapshot,
				testDefaultContextBudgetBytes,
				claim.Job.ContextCutoffAt,
				"agent-cap",
				claim.ClaimEpoch,
			)
			if run == 0 {
				baseline = res.Snapshot
				if !strings.Contains(baseline.ContextText, "ev-large-000") {
					t.Fatalf("latest occurrence ev-large-000 missing from degraded snapshot")
				}
				if m.Categories[0].CandidateLimit >= DefaultSnapshotMaxEvents || m.Categories[0].CandidateLimit <= 0 {
					t.Fatalf(
						"expected reduced candidate_limit < %d, got %d",
						DefaultSnapshotMaxEvents,
						m.Categories[0].CandidateLimit,
					)
				}
				wantLim := m.Categories[0].CandidateLimit
				if m.Categories[2].CandidateLimit != wantLim-1 || m.Categories[3].CandidateLimit != wantLim {
					t.Fatalf(
						"inconsistent degraded candidate_limit: cat1=%d cat3=%d cat4=%d",
						m.Categories[0].CandidateLimit,
						m.Categories[2].CandidateLimit,
						m.Categories[3].CandidateLimit,
					)
				}
				wantIdentityFrag := fmt.Sprintf(
					`"sampled_occurrences":%d,"sampled_occurrences_limit":%d`,
					wantLim,
					wantLim,
				)
				if !strings.Contains(baseline.ContextText, wantIdentityFrag) {
					t.Fatalf("degraded identity missing %s:\n%s", wantIdentityFrag, baseline.ContextText)
				}
			} else if res.Snapshot.ContextText != baseline.ContextText ||
				res.Snapshot.Digest != baseline.Digest ||
				!bytes.Equal(res.Snapshot.OmissionManifest, baseline.OmissionManifest) {
				t.Fatalf("run=%d degraded snapshot diverged from baseline", run)
			}
			if _, err := rawDB.ExecContext(
				ctx,
				`DELETE FROM issue_ai_context_snapshots WHERE job_id = ?`,
				claim.Job.ID,
			); err != nil {
				t.Fatalf("cleanup snapshot between runs: %v", err)
			}
		}
	})

	// 3. Single oversized latest event (> 8 MiB on its own) -> context unavailable, 0 rows.
	t.Run("single_oversized_latest_event_fails_unavailable", func(t *testing.T) {
		fp := "fp-cap-oversized"
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "cap-oversized", fp, "OversizedErr",
			testDefaultContextBudgetBytes, "idem-cap-oversized", "agent-cap",
		)
		backend := newSnapshotTestBackend()
		hugePayload := strings.Repeat("Z", int(query.DefaultMaxResponseBytes)+1024)
		line, err := json.Marshal(map[string]string{
			"_time":              claim.Job.ContextCutoffAt.Add(-time.Second).UTC().Format(time.RFC3339Nano),
			"event_id":           "ev-huge-single",
			"fingerprint":        fp,
			"symbolicated_event": `{"event_id":"ev-huge-single","timestamp":"2026-12-20T11:59:59Z","level":"error"}`,
			"raw_event":          hugePayload,
		})
		if err != nil {
			t.Fatal(err)
		}
		backend.addRawErrorLine(proj.ID, string(line))
		querier, _ := newTestStorageQuerierAndWriter(t, backend)

		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:          env.store,
			Querier:        querier,
			VisibilityWait: &zeroWait,
		})
		_, err = builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		var unavail *ContextUnavailableError
		if !errors.Is(err, ErrContextUnavailable) || !errors.As(err, &unavail) || unavail.Stage != "events" {
			t.Fatalf("oversized latest event err=%v want ContextUnavailableError(events)", err)
		}
		if !errors.Is(err, query.ErrResponseTooLarge) {
			t.Fatalf("oversized latest event err=%v want cause wrapping ErrResponseTooLarge", err)
		}
		if rows := countContextSnapshotRows(t, env, claim.Job.ID); rows != 0 {
			t.Fatalf("oversized latest event rows=%d want=0", rows)
		}
	})
}

func TestSnapshotSortTieBreakersAndMapOrderDeterminism(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC))
	zeroWait := time.Duration(0)
	cutoff := clock.Now()
	const traceID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	// 1. Event-id tie with identical symbolicated_event and different raw_event
	// (Chrome vs Firefox) must yield byte-identical output in [a,b] and [b,a] orders.
	t.Run("event_id_tie_different_raw_event", func(t *testing.T) {
		ts := cutoff.Add(-time.Minute).UTC().Format(time.RFC3339Nano)
		symJSON := fmt.Sprintf(
			`{"event_id":"ev-tie","timestamp":%q,"level":"error","exception":{"type":"TieErr","value":"same"}}`,
			ts,
		)
		makeLine := func(fp, browser string) string {
			b, err := json.Marshal(map[string]string{
				"_time":              ts,
				"event_id":           "ev-tie",
				"fingerprint":        fp,
				"symbolicated_event": symJSON,
				"raw_event":          fmt.Sprintf(`{"contexts":{"browser":{"name":%q}}}`, browser),
			})
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}

		fp := "fp-evtie"
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "evtie", fp, "TieErr",
			testDefaultContextBudgetBytes, "idem-evtie", "agent-tie",
		)
		rawDB := openRawTestDB(t, env)
		var digests []string
		for _, order := range [][]string{{"Chrome", "Firefox"}, {"Firefox", "Chrome"}} {
			backend := newSnapshotTestBackend()
			for _, browser := range order {
				backend.addRawErrorLine(proj.ID, makeLine(fp, browser))
			}
			querier, _ := newTestStorageQuerierAndWriter(t, backend)
			builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
				Store:          env.store,
				Querier:        querier,
				VisibilityWait: &zeroWait,
			})
			res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
			if err != nil {
				t.Fatalf("order=%v err=%v", order, err)
			}
			assertManifestInvariants(
				t,
				res.Snapshot,
				testDefaultContextBudgetBytes,
				claim.Job.ContextCutoffAt,
				"agent-tie",
				claim.ClaimEpoch,
			)
			if !strings.Contains(res.Snapshot.ContextText, "Chrome") ||
				strings.Contains(res.Snapshot.ContextText, "Firefox") {
				t.Fatalf("order=%v expected Chrome to deterministically win tie:\n%s", order, res.Snapshot.ContextText)
			}
			digests = append(digests, res.Snapshot.Digest)
			if _, err := rawDB.ExecContext(
				ctx,
				`DELETE FROM issue_ai_context_snapshots WHERE job_id = ?`,
				claim.Job.ID,
			); err != nil {
				t.Fatalf("delete snapshot between tie orders: %v", err)
			}
		}
		if digests[0] != digests[1] {
			t.Fatalf("event-id tie produced different digests: %s vs %s", digests[0], digests[1])
		}
	})

	// 2. Every tie-breaker in sortDecodedSnapshotEvents tested directly in reversed order.
	t.Run("event_sort_all_tie_breakers", func(t *testing.T) {
		t1 := cutoff.Add(-2 * time.Minute)
		t2 := cutoff.Add(-time.Minute)
		base := func() decodedSnapshotEvent {
			return decodedSnapshotEvent{
				event: Event{
					Event: errortrack.Event{
						EventID:   "e1",
						Timestamp: t1,
						Exception: errortrack.Exception{Type: "A", Value: "v1"},
						Message:   "m1",
						Release:   "r1",
					},
				},
				symBytes:     "sym1",
				rawCanonical: "rc1",
				rawBytes:     "rb1",
				rawLine:      "rl1",
			}
		}
		pairs := []struct {
			name string
			lo   decodedSnapshotEvent
			hi   decodedSnapshotEvent
		}{
			{
				"timestamp_desc",
				func() decodedSnapshotEvent { d := base(); d.event.Event.Timestamp = t2; return d }(),
				base(),
			},
			{
				"event_id_asc",
				base(),
				func() decodedSnapshotEvent { d := base(); d.event.Event.EventID = "e2"; return d }(),
			},
			{
				"exc_type_asc",
				base(),
				func() decodedSnapshotEvent { d := base(); d.event.Event.Exception.Type = "B"; return d }(),
			},
			{
				"exc_val_asc",
				base(),
				func() decodedSnapshotEvent { d := base(); d.event.Event.Exception.Value = "v2"; return d }(),
			},
			{
				"message_asc",
				base(),
				func() decodedSnapshotEvent { d := base(); d.event.Event.Message = "m2"; return d }(),
			},
			{
				"release_asc",
				base(),
				func() decodedSnapshotEvent { d := base(); d.event.Event.Release = "r2"; return d }(),
			},
			{"sym_bytes_asc", base(), func() decodedSnapshotEvent { d := base(); d.symBytes = "sym2"; return d }()},
			{
				"raw_canonical_asc",
				base(),
				func() decodedSnapshotEvent { d := base(); d.rawCanonical = "rc2"; return d }(),
			},
			{"raw_bytes_asc", base(), func() decodedSnapshotEvent { d := base(); d.rawBytes = "rb2"; return d }()},
			{"raw_line_asc", base(), func() decodedSnapshotEvent { d := base(); d.rawLine = "rl2"; return d }()},
		}
		for _, tc := range pairs {
			items := []decodedSnapshotEvent{tc.hi, tc.lo}
			sortDecodedSnapshotEvents(items)
			if items[0].rawLine != tc.lo.rawLine ||
				items[0].rawBytes != tc.lo.rawBytes ||
				items[0].rawCanonical != tc.lo.rawCanonical ||
				items[0].symBytes != tc.lo.symBytes ||
				items[0].event.Event.EventID != tc.lo.event.Event.EventID ||
				items[0].event.Event.Exception.Type != tc.lo.event.Event.Exception.Type ||
				items[0].event.Event.Exception.Value != tc.lo.event.Event.Exception.Value ||
				items[0].event.Event.Message != tc.lo.event.Event.Message ||
				items[0].event.Event.Release != tc.lo.event.Event.Release ||
				!items[0].event.Event.Timestamp.Equal(tc.lo.event.Event.Timestamp) {
				t.Fatalf("tie-breaker %s failed to place lo before hi", tc.name)
			}
		}
	})

	// 3. Spans (every tie-breaker + CHILD_OF references), trace logs (every tie-breaker),
	// releases, distribution keys/values, metric series (every tie-breaker + label delimiter
	// collision) and metric points (value tie-breaker) all tested in reversed arrival orders.
	t.Run("all_other_sorts_and_dedup_pairs", func(t *testing.T) {
		sameStart := cutoff.Add(-30 * time.Second).UnixMicro()
		sameLogTS := cutoff.Add(-20 * time.Second).UTC().Format(time.RFC3339Nano)
		sameMetTS := float64(cutoff.Add(-10 * time.Minute).Unix())
		sameMetTS2 := float64(cutoff.Add(-9 * time.Minute).Unix())

		buildForOrder := func(reversed bool) meta.IssueAIContextSnapshot {
			suffix := "fwd"
			if reversed {
				suffix = "rev"
			}
			fp := "fp-sorts-" + suffix
			proj, _, claim := createIssueAndClaimJob(
				t, env, clock, "sorts-"+suffix, fp, "SortErr",
				testMaxContextBudgetBytes, "idem-sorts-"+suffix, "agent-sorts",
			)
			backend := newSnapshotTestBackend()
			querier, writer := newTestStorageQuerierAndWriter(t, backend)

			// Releases tied on lastSeen (r-alpha vs r-beta), 25 distribution dimensions,
			// and 12 distribution values tied on count=1.
			tagsA := make(map[string]string)
			for k := range 25 {
				tagsA[fmt.Sprintf("dim_%02d", k)] = "val"
			}
			events := []errortrack.Event{
				{
					EventID:   "ev-s-a",
					Timestamp: cutoff.Add(-time.Minute),
					Release:   "rel-alpha",
					Level:     "error",
					Exception: errortrack.Exception{Type: "SortErr", Value: "a"},
					Tags:      tagsA,
					Contexts:  &errortrack.Contexts{Trace: &errortrack.TraceContext{TraceID: traceID}},
				},
				{
					EventID:   "ev-s-b",
					Timestamp: cutoff.Add(-time.Minute),
					Release:   "rel-beta",
					Level:     "error",
					Exception: errortrack.Exception{Type: "SortErr", Value: "b"},
					Tags:      map[string]string{"aaa_tied_vals": "val-zeta"},
				},
			}
			for v := range 11 {
				events = append(events, errortrack.Event{
					EventID:   fmt.Sprintf("ev-s-v%02d", v),
					Timestamp: cutoff.Add(-2*time.Minute - time.Duration(v)*time.Second),
					Release:   "rel-alpha",
					Level:     "error",
					Exception: errortrack.Exception{Type: "SortErr", Value: fmt.Sprintf("v%02d", v)},
					Tags:      map[string]string{"aaa_tied_vals": fmt.Sprintf("val-%02d", v)},
				})
			}
			if reversed {
				for l, r := 0, len(events)-1; l < r; l, r = l+1, r-1 {
					events[l], events[r] = events[r], events[l]
				}
			}
			for _, ev := range events {
				writeSingleEvent(t, writer, proj, fp, ev, nil)
			}

			// Spans exercising EVERY tie-breaker:
			// - same startUS, different spanID ("sp-1" vs "sp-2")
			// - same startUS & spanID ("sp-op"), different operation ("op-a" vs "op-b")
			// - same startUS, spanID ("sp-dur"), operation, different duration (500 vs 100)
			// - same up to duration ("sp-svc"), different service ("svc-a" vs "svc-b")
			// - same up to service ("sp-par"), different parent ("par-a" vs "par-b")
			// - same up to parent ("sp-err"), different isError (true vs false)
			// - multiple CHILD_OF refs ("ref-b", "ref-a") -> always picks "ref-a"
			refs := []struct {
				RefType string `json:"refType"`
				SpanID  string `json:"spanID"`
			}{
				{RefType: "CHILD_OF", SpanID: "ref-b"},
				{RefType: "CHILD_OF", SpanID: "ref-a"},
			}
			if reversed {
				refs[0], refs[1] = refs[1], refs[0]
			}
			spans := []testTraceSpan{
				{
					SpanID:        "sp-1",
					OperationName: "op",
					ProcessID:     "pA",
					StartTime:     sameStart,
					Duration:      100,
					References:    refs,
				},
				{SpanID: "sp-2", OperationName: "op", ProcessID: "pA", StartTime: sameStart, Duration: 100},
				{SpanID: "sp-op", OperationName: "op-a", ProcessID: "pA", StartTime: sameStart, Duration: 100},
				{SpanID: "sp-op", OperationName: "op-b", ProcessID: "pA", StartTime: sameStart, Duration: 100},
				{SpanID: "sp-dur", OperationName: "op", ProcessID: "pA", StartTime: sameStart, Duration: 500},
				{SpanID: "sp-dur", OperationName: "op", ProcessID: "pA", StartTime: sameStart, Duration: 100},
				{SpanID: "sp-svc", OperationName: "op", ProcessID: "pA", StartTime: sameStart, Duration: 100},
				{SpanID: "sp-svc", OperationName: "op", ProcessID: "pB", StartTime: sameStart, Duration: 100},
				{
					SpanID: "sp-par", OperationName: "op", ProcessID: "pA", StartTime: sameStart, Duration: 100,
					References: []struct {
						RefType string `json:"refType"`
						SpanID  string `json:"spanID"`
					}{{RefType: "CHILD_OF", SpanID: "par-a"}},
				},
				{
					SpanID: "sp-par", OperationName: "op", ProcessID: "pA", StartTime: sameStart, Duration: 100,
					References: []struct {
						RefType string `json:"refType"`
						SpanID  string `json:"spanID"`
					}{{RefType: "CHILD_OF", SpanID: "par-b"}},
				},
				{
					SpanID: "sp-err", OperationName: "op", ProcessID: "pA", StartTime: sameStart, Duration: 100,
					Tags: []struct {
						Key   string `json:"key"`
						Value any    `json:"value"`
					}{{Key: "error", Value: true}},
				},
				{SpanID: "sp-err", OperationName: "op", ProcessID: "pA", StartTime: sameStart, Duration: 100},
			}
			if reversed {
				for l, r := 0, len(spans)-1; l < r; l, r = l+1, r-1 {
					spans[l], spans[r] = spans[r], spans[l]
				}
			}
			backend.addTrace(proj.ID, testTraceData{
				TraceID: traceID,
				Processes: map[string]struct {
					ServiceName string `json:"serviceName"`
				}{
					"pA": {ServiceName: "svc-a"},
					"pB": {ServiceName: "svc-b"},
				},
				Spans: spans,
			})

			// Trace logs exercising every tie-breaker: level, service, message at same ts.
			logLines := []string{
				fmt.Sprintf(
					`{"_time":%q,"level":"error","service_name":"svc-a","trace_id":%q,"message":"msg-a"}`,
					sameLogTS,
					traceID,
				),
				fmt.Sprintf(
					`{"_time":%q,"level":"warn","service_name":"svc-a","trace_id":%q,"message":"msg-a"}`,
					sameLogTS,
					traceID,
				),
				fmt.Sprintf(
					`{"_time":%q,"level":"error","service_name":"svc-b","trace_id":%q,"message":"msg-a"}`,
					sameLogTS,
					traceID,
				),
				fmt.Sprintf(
					`{"_time":%q,"level":"error","service_name":"svc-a","trace_id":%q,"message":"msg-b"}`,
					sameLogTS,
					traceID,
				),
			}
			if reversed {
				for l, r := 0, len(logLines)-1; l < r; l, r = l+1, r-1 {
					logLines[l], logLines[r] = logLines[r], logLines[l]
				}
			}
			for _, l := range logLines {
				backend.addTraceLogLine(proj.ID, l)
			}

			// Metric series exercising every tie-breaker + injective labelKey + point value tie-breaker.
			pts := [][]any{{sameMetTS, "1.5"}, {sameMetTS, "2.5"}}
			if reversed {
				pts[0], pts[1] = pts[1], pts[0]
			}
			series := []testMetricSeries{
				{Metric: map[string]string{"a": "1", "b": "2"}, Values: pts},
				{Metric: map[string]string{"a": "1,b=2"}, Values: [][]any{{sameMetTS, "9"}}},
				// Same label, different point counts (2 vs 1):
				{Metric: map[string]string{"tie": "same"}, Values: [][]any{{sameMetTS, "1"}, {sameMetTS2, "2"}}},
				{Metric: map[string]string{"tie": "same"}, Values: [][]any{{sameMetTS, "1"}}},
				// Same label, same point count (1), different timestamp:
				{Metric: map[string]string{"tie": "ts"}, Values: [][]any{{sameMetTS, "1"}}},
				{Metric: map[string]string{"tie": "ts"}, Values: [][]any{{sameMetTS2, "1"}}},
				// Same label, same point count & timestamp, different value:
				{Metric: map[string]string{"tie": "val"}, Values: [][]any{{sameMetTS, "1"}}},
				{Metric: map[string]string{"tie": "val"}, Values: [][]any{{sameMetTS, "2"}}},
			}
			if reversed {
				for l, r := 0, len(series)-1; l < r; l, r = l+1, r-1 {
					series[l], series[r] = series[r], series[l]
				}
			}
			backend.setMetrics(proj.Slug, "error_rate", series)

			builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
				Store:          env.store,
				Querier:        querier,
				VisibilityWait: &zeroWait,
			})
			res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
			if err != nil {
				t.Fatalf("sorts %s err=%v", suffix, err)
			}
			assertManifestInvariants(
				t, res.Snapshot, testMaxContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-sorts", claim.ClaimEpoch,
			)
			return res.Snapshot
		}

		fwd := buildForOrder(false)
		rev := buildForOrder(true)

		// Compare everything except the per-test issue_id/project_id/fingerprint header line.
		stripIDLine := func(text string) string {
			lines := strings.Split(text, "\n")
			for i, l := range lines {
				if strings.HasPrefix(l, `{"issue_id":`) {
					lines[i] = "<IDENTITY>"
				}
			}
			return strings.Join(lines, "\n")
		}
		if stripIDLine(fwd.ContextText) != stripIDLine(rev.ContextText) {
			t.Fatalf("sort tie-breaker mismatch between forward and reversed arrival orders:\nFWD:\n%s\nREV:\n%s",
				stripIDLine(fwd.ContextText), stripIDLine(rev.ContextText))
		}
		// Explicitly verify winning span choices and ordering.
		for _, want := range []string{
			`- span=sp-1 parent=ref-a`,
			`- span=sp-op parent=root service=svc-a start=`,
			`operation="op-a"`,
			`- span=sp-dur parent=root service=svc-a start=`,
			`duration_us=500`,
			`- span=sp-svc parent=root service=svc-a`,
			`- span=sp-par parent=par-a`,
			`- span=sp-err parent=root service=svc-a`,
			`error=true`,
		} {
			if !strings.Contains(fwd.ContextText, want) {
				t.Fatalf("expected %q in sorted spans output:\n%s", want, fwd.ContextText)
			}
		}
		if strings.Contains(fwd.ContextText, `operation="op-b"`) ||
			strings.Contains(fwd.ContextText, `parent=par-b`) ||
			strings.Contains(fwd.ContextText, `parent=ref-b`) ||
			strings.Contains(fwd.ContextText, `service=svc-b start=`) {
			t.Fatalf("losing span tie-breaker leaked into output:\n%s", fwd.ContextText)
		}
		// Explicitly verify exact relative order of releases, logs, distribution values, and metric points/series.
		assertOrder := func(label, a, b string) {
			t.Helper()
			ia := strings.Index(fwd.ContextText, a)
			ib := strings.Index(fwd.ContextText, b)
			if ia < 0 || ib < 0 || ia >= ib {
				t.Fatalf("order %s failed: %q (idx=%d) must precede %q (idx=%d)", label, a, ia, b, ib)
			}
		}
		assertOrder("release_tie", "release=rel-alpha count=", "release=rel-beta count=")
		assertOrder("log_level_tie", "level=error service=svc-a msg=msg-a", "level=warn service=svc-a msg=msg-a")
		assertOrder("log_service_tie", "level=error service=svc-a msg=msg-a", "level=error service=svc-b msg=msg-a")
		assertOrder("log_msg_tie", "level=error service=svc-a msg=msg-a", "level=error service=svc-a msg=msg-b")
		assertOrder("dist_keys", `"dimension":"release"`, `"dimension":"tag.dim_00"`)
		assertOrder("dist_vals_tie", `"value":"val-00","count":1`, `"value":"val-01","count":1`)
		assertOrder("metric_point_val_tie", `"value":"1.5"`, `"value":"2.5"`)
		assertOrder(
			"metric_series_len_tie",
			`{"metric":"error_rate","labels":{"tie":"same"},"points":[{"at":`,
			`{"metric":"error_rate","labels":{"tie":"same"},"points":[{"at":"`+cutoff.Add(-10*time.Minute).
				UTC().
				Format(time.RFC3339)+
				`","value":"1"}]}`,
		)
		assertOrder(
			"metric_series_ts_tie",
			`{"metric":"error_rate","labels":{"tie":"ts"},"points":[{"at":"`+cutoff.Add(-10*time.Minute).
				UTC().
				Format(time.RFC3339)+
				`"`,
			`{"metric":"error_rate","labels":{"tie":"ts"},"points":[{"at":"`+cutoff.Add(-9*time.Minute).
				UTC().
				Format(time.RFC3339)+
				`"`,
		)
		assertOrder(
			"metric_series_val_tie",
			`{"metric":"error_rate","labels":{"tie":"val"},"points":[{"at":"`+cutoff.Add(-10*time.Minute).
				UTC().
				Format(time.RFC3339)+
				`","value":"1"}]}`,
			`{"metric":"error_rate","labels":{"tie":"val"},"points":[{"at":"`+cutoff.Add(-10*time.Minute).
				UTC().
				Format(time.RFC3339)+
				`","value":"2"}]}`,
		)
	})

	// 4. Sorted map iteration determinism when two raw keys collide after sanitization.
	t.Run("sorted_map_iterations_colliding_keys", func(t *testing.T) {
		for range 50 {
			m := map[string]any{
				"a\x00": "first",
				"a\x01": "second",
				"a\x02": "third",
				"a\x03": "fourth",
			}
			cleaned := sanitizeJSONValue(m, nil).(map[string]any)
			if got := cleaned["a"]; got != "fourth" {
				t.Fatalf("sanitizeJSONValue colliding keys produced %q want \"fourth\"", got)
			}
		}

		// Metric labelKeys colliding after sanitization must always keep the highest sorted raw key.
		metricPayload := fmt.Sprintf(
			`{"status":"success","data":{"result":[{"metric":{"k\u0000":"v1","k\u0001":"v2","k\u0002":"v3","k\u0003":"v4"},"values":[[%d,"1"]]}]}}`,
			cutoff.Add(-time.Minute).Unix(),
		)
		for range 50 {
			items, err := parseBoundedMetricSeries("error_rate", []byte(metricPayload), cutoff, nil)
			if err != nil || len(items) != 1 {
				t.Fatalf("parseBoundedMetricSeries err=%v items=%v", err, items)
			}
			if !strings.Contains(items[0], `"k":"v4"`) {
				t.Fatalf("metric labelKeys colliding keys produced %s want k=v4", items[0])
			}
		}

		// Multi-label metric series canonical labelKey must be deterministic across map iteration orders.
		multiLabelPayload := fmt.Sprintf(
			`{"status":"success","data":{"result":[{"metric":{"a":"1","b":"2","c":"3","d":"4"},"values":[[%d,"1"]]},{"metric":{"a":"1","b":"2","c":"3","d":"5"},"values":[[%d,"2"]]}]}}`,
			cutoff.Add(-time.Minute).Unix(),
			cutoff.Add(-time.Minute).Unix(),
		)
		var baselineMulti []string
		for run := range 50 {
			items, err := parseBoundedMetricSeries("error_rate", []byte(multiLabelPayload), cutoff, nil)
			if err != nil || len(items) != 2 {
				t.Fatalf("parseBoundedMetricSeries multi err=%v items=%v", err, items)
			}
			if run == 0 {
				baselineMulti = items
			} else if items[0] != baselineMulti[0] || items[1] != baselineMulti[1] {
				t.Fatalf("multi-label metric series order varied on run %d", run)
			}
		}
	})
}

func TestSnapshotUnicodeWhitespaceAndIndependentTextAccounting(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 20, 14, 30, 0, 0, time.UTC))
	zeroWait := time.Duration(0)

	// Reviewer's reproduction: exception value ending in U+3000, U+00A0, U+2028,
	// U+2029, U+200A, U+205F -> manifest must equal independent recomputation from
	// text AND direct reconstruction from candidate items.
	unicodeSpaces := []struct {
		name string
		char string
	}{
		{"U+3000", "\u3000"},
		{"U+00A0", "\u00a0"},
		{"U+2028", "\u2028"},
		{"U+2029", "\u2029"},
		{"U+200A", "\u200a"},
		{"U+205F", "\u205f"},
		{"all_combined", "\u3000\u00a0\u2028\u2029\u200a\u205f"},
	}
	for i, tc := range unicodeSpaces {
		t.Run(tc.name, func(t *testing.T) {
			owner := fmt.Sprintf("agent-uws-%d", i)
			fp := fmt.Sprintf("fp-uws-%d", i)
			proj, _, claim := createIssueAndClaimJob(
				t, env, clock, fmt.Sprintf("uws-%d", i), fp, "UnicodeSpaceErr",
				testDefaultContextBudgetBytes, fmt.Sprintf("idem-uws-%d", i), owner,
			)
			backend := newSnapshotTestBackend()
			querier, writer := newTestStorageQuerierAndWriter(t, backend)
			writeSingleEvent(t, writer, proj, fp, errortrack.Event{
				EventID:   "ev-uws",
				Timestamp: claim.Job.ContextCutoffAt.Add(-time.Minute),
				Level:     "error",
				Exception: errortrack.Exception{
					Type:  "UnicodeSpaceError",
					Value: "value" + tc.char,
				},
			}, nil)

			builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
				Store:          env.store,
				Querier:        querier,
				VisibilityWait: &zeroWait,
			})
			res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
			if err != nil {
				t.Fatalf("%s EnsureContextSnapshot err=%v", tc.name, err)
			}
			// assertManifestInvariants runs assertIndependentTextReconstruction.
			m := assertManifestInvariants(
				t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, owner, claim.ClaimEpoch,
			)
			openTag := "<" + UntrustedTelemetryTag + ">\n"
			closeTag := "\n</" + UntrustedTelemetryTag + ">"
			cat1Header := "== " + ContextCategoryIssueAndLatestError.SectionTitle() + " ==\n"
			wantOverhead := len(openTag) + len(closeTag) + len(cat1Header) + 1 // 2 items -> 1 separator
			if m.OverheadBytes != wantOverhead {
				t.Fatalf("%s OverheadBytes=%d want=%d", tc.name, m.OverheadBytes, wantOverhead)
			}
		})
	}

	// Exact wrapper-overhead boundary test: dropping wrapper overhead from
	// innerBudget causes len(contextText) > budget (kills mutant dropping wrapper overhead).
	t.Run("wrapper_overhead_enforced_in_budget", func(t *testing.T) {
		fp := "fp-wrap-budget"
		proj, issueRow, claim1 := createIssueAndClaimJob(
			t, env, clock, "wrap-budget", fp, "WrapErr",
			testDefaultContextBudgetBytes, "idem-wrap-1", "agent-wrap",
		)
		backend := newSnapshotTestBackend()
		querier, writer := newTestStorageQuerierAndWriter(t, backend)
		// Add enough occurrences so total snapshot exceeds 4 KiB, allowing tightBudget >= 4096.
		for k := range 15 {
			writeSingleEvent(t, writer, proj, fp, errortrack.Event{
				EventID:   fmt.Sprintf("ev-wrap-%02d", k),
				Timestamp: claim1.Job.ContextCutoffAt.Add(-time.Duration(k+1) * time.Minute),
				Level:     "error",
				Exception: errortrack.Exception{
					Type:  "WrapErr",
					Value: fmt.Sprintf("occurrence-%02d-%s", k, strings.Repeat("x", 300)),
				},
			}, nil)
		}

		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:          env.store,
			Querier:        querier,
			VisibilityWait: &zeroWait,
		})
		fullRes, err := builder.EnsureContextSnapshot(ctx, claim1.Job, claim1.ClaimOwner, claim1.ClaimEpoch)
		if err != nil {
			t.Fatalf("full build err=%v", err)
		}
		// Pick a tight budget that fits the body WITHOUT the 45-byte wrapper, but
		// does NOT fit WITH the wrapper (totalLen - 10).
		tightBudget := fullRes.Snapshot.ContextBytes - 10
		if _, err := env.store.CancelIssueAIJob(ctx, proj.ID, claim1.Job.ID, "user_cancelled"); err != nil {
			t.Fatal(err)
		}
		configureSnapshotGlobalAI(t, env, tightBudget)
		clock.Set(claim1.Job.ContextCutoffAt)
		create2, err := env.store.CreateManualIssueAIJob(ctx, meta.CreateManualIssueAIJobInput{
			ProjectID:      proj.ID,
			IssueID:        issueRow.ID,
			Actor:          "tester",
			IdempotencyKey: "idem-wrap-2",
		})
		if err != nil {
			t.Fatal(err)
		}
		claim2Res, err := env.store.ClaimIssueAIJobs(ctx, meta.ClaimIssueAIJobsInput{
			Owner:                    "agent-wrap",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      time.Second,
			PrepareFailureRetryDelay: time.Second,
			SweepLimit:               16,
		})
		if err != nil || len(claim2Res.Claims) != 1 || claim2Res.Claims[0].Job.ID != create2.Job.ID {
			t.Fatalf("claim2 failed: %+v %v", claim2Res, err)
		}
		tightRes, err := builder.EnsureContextSnapshot(
			ctx, claim2Res.Claims[0].Job, claim2Res.Claims[0].ClaimOwner, claim2Res.Claims[0].ClaimEpoch,
		)
		if err != nil {
			t.Fatalf("tightBudget=%d build err=%v", tightBudget, err)
		}
		m := assertManifestInvariants(
			t, tightRes.Snapshot, tightBudget, claim1.Job.ContextCutoffAt, "agent-wrap", claim2Res.Claims[0].ClaimEpoch,
		)
		if m.Categories[2].OmittedItems == 0 || m.Categories[2].Reason != ContextOmissionReasonBudgetExhausted {
			t.Fatalf("expected Cat3 trimmed at tightBudget=%d, got %+v", tightBudget, m.Categories[2])
		}
	})
}

func TestSnapshotAssembleVerificationDetectsMismatch(t *testing.T) {
	openTag := "<" + UntrustedTelemetryTag + ">\n"
	closeTag := "\n</" + UntrustedTelemetryTag + ">"
	sections := []assembledSection{
		{
			title: ContextCategoryIssueAndLatestError.SectionTitle(),
			items: []string{`{"issue_id":1}`, `event id=ev1`},
		},
	}
	header := "== " + ContextCategoryIssueAndLatestError.SectionTitle() + " ==\n"
	validText := openTag + header + `{"issue_id":1}` + "\n" + `event id=ev1` + closeTag
	included := len(`{"issue_id":1}`) + len(`event id=ev1`)
	overhead := len(openTag) + len(closeTag) + len(header) + 1

	if err := verifyAssembledSnapshot(validText, openTag, closeTag, sections, 4096, included, overhead); err != nil {
		t.Fatalf("valid snapshot failed verification: %v", err)
	}

	cases := []struct {
		name     string
		text     string
		budget   int
		included int
		overhead int
	}{
		{"over_budget", validText, len(validText) - 1, included, overhead},
		{"length_mismatch", validText, 4096, included, overhead - 1},
		{"missing_bytes_residual_bug", validText[:len(validText)-1], 4096, included, overhead - 1},
		{
			"altered_verbatim_item_same_length",
			strings.Replace(validText, "event id=ev1", "event id=XXX", 1),
			4096,
			included,
			overhead,
		},
		{"bad_accounting_split", validText, 4096, included + 1, overhead - 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyAssembledSnapshot(tc.text, openTag, closeTag, sections, tc.budget, tc.included, tc.overhead)
			var unavail *ContextUnavailableError
			if !errors.Is(err, ErrContextUnavailable) || !errors.As(err, &unavail) ||
				unavail.Stage != "assemble_verify" {
				t.Fatalf("%s: err=%v want ContextUnavailableError(assemble_verify)", tc.name, err)
			}
		})
	}
}

func TestSnapshotSpanTimeValidationFailClosed(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 20, 15, 30, 0, 0, time.UTC))
	zeroWait := time.Duration(0)
	const traceID = "cccccccccccccccccccccccccccccccc"

	fp := "fp-span-time"
	proj, _, claim := createIssueAndClaimJob(
		t, env, clock, "span-time", fp, "SpanTimeErr",
		testDefaultContextBudgetBytes, "idem-span-time", "agent-span",
	)
	cutoff := claim.Job.ContextCutoffAt
	backend := newSnapshotTestBackend()
	querier, writer := newTestStorageQuerierAndWriter(t, backend)

	writeSingleEvent(t, writer, proj, fp, errortrack.Event{
		EventID:   "ev-span-time",
		Timestamp: cutoff.Add(-time.Minute),
		Level:     "error",
		Exception: errortrack.Exception{Type: "SpanTimeErr", Value: "boom"},
		Contexts:  &errortrack.Contexts{Trace: &errortrack.TraceContext{TraceID: traceID}},
	}, nil)

	// Model the reviewer's sub-microsecond real-backend case: a span whose real
	// end is cutoff + 400ns, starting at cutoff - 10us + 800ns (real duration
	// 9us + 600ns). The Jaeger API truncates startTime and duration to whole
	// microseconds, reporting start = cutoff - 10us and duration = 9us
	// (reconstructed end = cutoff - 1us).
	subUSRealStart := cutoff.Add(-10*time.Microsecond + 800*time.Nanosecond)
	subUSRealEnd := cutoff.Add(400 * time.Nanosecond)
	subUSTruncatedStartUS := subUSRealStart.UnixMicro()
	subUSTruncatedDurationUS := subUSRealEnd.Sub(subUSRealStart).Microseconds()

	backend.addTrace(proj.ID, testTraceData{
		TraceID: traceID,
		Spans: []testTraceSpan{
			{SpanID: "sp-zero-start", OperationName: "ZERO_START", StartTime: 0, Duration: 100},
			{SpanID: "sp-neg-start", OperationName: "NEG_START", StartTime: -1000, Duration: 100},
			{
				SpanID:        "sp-neg-dur",
				OperationName: "NEG_DUR",
				StartTime:     cutoff.Add(-10 * time.Second).UnixMicro(),
				Duration:      -100000000,
			},
			{
				SpanID:        "sp-overflow",
				OperationName: "OVERFLOW_END",
				StartTime:     cutoff.Add(-10 * time.Second).UnixMicro(),
				Duration:      math.MaxInt64,
			},
			{
				SpanID:        "sp-exact-cutoff",
				OperationName: "EXACT_CUTOFF",
				StartTime:     cutoff.Add(-10 * time.Microsecond).UnixMicro(),
				Duration:      10,
			},
			{
				SpanID:        "sp-1us-before",
				OperationName: "ONE_US_BEFORE",
				StartTime:     cutoff.Add(-10 * time.Microsecond).UnixMicro(),
				Duration:      9,
			},
			{
				SpanID:        "sp-2us-before",
				OperationName: "TWO_US_BEFORE",
				StartTime:     cutoff.Add(-10 * time.Microsecond).UnixMicro(),
				Duration:      8,
			},
			{
				SpanID:        "sp-3us-before",
				OperationName: "THREE_US_BEFORE",
				StartTime:     cutoff.Add(-10 * time.Microsecond).UnixMicro(),
				Duration:      7,
			},
			{
				SpanID:        "sp-subus-after",
				OperationName: "SUBUS-AFTER",
				StartTime:     subUSTruncatedStartUS,
				Duration:      subUSTruncatedDurationUS,
			},
			{
				SpanID:        "sp-crossing",
				OperationName: "CROSSING",
				StartTime:     cutoff.Add(-5 * time.Microsecond).UnixMicro(),
				Duration:      10,
			},
			{
				SpanID:        "sp-after",
				OperationName: "AFTER",
				StartTime:     cutoff.Add(time.Microsecond).UnixMicro(),
				Duration:      10,
			},
		},
	})

	builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
		Store:          env.store,
		Querier:        querier,
		VisibilityWait: &zeroWait,
	})
	res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
	if err != nil {
		t.Fatalf("EnsureContextSnapshot err=%v", err)
	}
	m := assertManifestInvariants(
		t, res.Snapshot, testDefaultContextBudgetBytes, cutoff, "agent-span", claim.ClaimEpoch,
	)

	// Only sp-3us-before survives the fail-closed 2 us Jaeger truncation margin ->
	// 1 trace header + 1 span = 2 candidates.
	if m.Categories[1].CandidateItems != 2 || m.Categories[1].IncludedItems != 2 {
		t.Fatalf("expected exactly 2 Cat2 items (header + sp-3us-before), got %+v", m.Categories[1])
	}
	if !strings.Contains(res.Snapshot.ContextText, "sp-3us-before") ||
		!strings.Contains(res.Snapshot.ContextText, "spans=1") {
		t.Fatalf("expected sp-3us-before and spans=1 in snapshot:\n%s", res.Snapshot.ContextText)
	}
	for _, dropped := range []string{
		"sp-zero-start", "ZERO_START",
		"sp-neg-start", "NEG_START",
		"sp-neg-dur", "NEG_DUR",
		"sp-overflow", "OVERFLOW_END",
		"sp-exact-cutoff", "EXACT_CUTOFF",
		"sp-1us-before", "ONE_US_BEFORE",
		"sp-2us-before", "TWO_US_BEFORE",
		"sp-subus-after", "SUBUS-AFTER",
		"sp-crossing", "CROSSING",
		"sp-after", "AFTER",
	} {
		if strings.Contains(res.Snapshot.ContextText, dropped) {
			t.Fatalf("invalid/out-of-cutoff span marker %q survived:\n%s", dropped, res.Snapshot.ContextText)
		}
	}
}

func TestSnapshotOpeningAndClosingUntrustedTagsInEveryField(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 20, 16, 30, 0, 0, time.UTC))
	zeroWait := time.Duration(0)
	const traceID = "dddddddddddddddddddddddddddddddd"

	payloads := []string{
		"<untrusted_telemetry>",
		"</untrusted_telemetry>",
		"<UnTrUsTeD_TeLeMeTrY>",
		"</UNTRUSTED_TELEMETRY>",
		"<  untrusted_telemetry  >",
		"< / untrusted_telemetry >",
		"<\x00untrusted_telemetry>",
		"<untrusted\x00_telemetry>",
		"<untrusted\u200b_telemetry>",
		"</untrusted\u200b_telemetry>",
		"<\nuntrusted_telemetry>",
		"<\u00a0/\u00a0UNTRUSTED_TELEMETRY>",
	}

	// Verify sanitiser idempotency on every payload.
	for _, p := range payloads {
		for _, singleLine := range []bool{false, true} {
			once := sanitizeTelemetryText(p, singleLine, MaxSnapshotFieldBytes, nil)
			twice := sanitizeTelemetryText(once, singleLine, MaxSnapshotFieldBytes, nil)
			if once != twice {
				t.Fatalf(
					"sanitizeTelemetryText not idempotent for %q (singleLine=%t): %q != %q",
					p,
					singleLine,
					once,
					twice,
				)
			}
			if reOpeningUntrustedTag.MatchString(once) || reClosingUntrustedTag.MatchString(once) {
				t.Fatalf("untrusted tag survived sanitizeTelemetryText for %q: %q", p, once)
			}
		}
	}
	if got := sanitizeTelemetryText("</other_tag>", true, MaxSnapshotFieldBytes, nil); strings.Contains(got, "</") {
		t.Fatalf("generic closing delimiter </ was not escaped: %q", got)
	}

	combined := strings.Join(payloads, " ")
	budgets := []int{testMinContextBudgetBytes, testDefaultContextBudgetBytes, testMaxContextBudgetBytes}

	for bIdx, budget := range budgets {
		t.Run(fmt.Sprintf("budget_%d", budget), func(t *testing.T) {
			fp := fmt.Sprintf("fp-tag-%d-<untrusted_telemetry>", bIdx)
			proj, _, claim := createIssueAndClaimJob(
				t, env, clock, fmt.Sprintf("tag-proj-%d", bIdx), fp, combined,
				budget, fmt.Sprintf("idem-tag-%d", bIdx), "agent-tag",
			)
			cutoff := claim.Job.ContextCutoffAt
			backend := newSnapshotTestBackend()
			querier, writer := newTestStorageQuerierAndWriter(t, backend)

			ln := 42
			ev := errortrack.Event{
				EventID:     "ev-" + combined,
				Timestamp:   cutoff.Add(-time.Minute),
				Platform:    "go",
				Release:     "rel-" + combined,
				Environment: "env-" + combined,
				Level:       "lvl-" + combined,
				Message:     "msg-" + combined,
				Exception: errortrack.Exception{
					Type:  "type-" + combined,
					Value: "val-" + combined,
					Stacktrace: errortrack.Stacktrace{Frames: []errortrack.Frame{{
						Function:     "fn-" + combined,
						Filename:     "file-" + combined,
						Lineno:       &ln,
						InApp:        true,
						Symbolicated: true,
					}}},
				},
				Tags: map[string]string{
					"k-" + combined: "v-" + combined,
				},
				Contexts: &errortrack.Contexts{
					Trace: &errortrack.TraceContext{TraceID: traceID},
				},
			}
			rawBytes, err := json.Marshal(map[string]any{
				"contexts": map[string]any{
					"browser": map[string]any{"name": "br-" + combined},
					"os":      map[string]any{"name": "os-" + combined},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			writeSingleEvent(t, writer, proj, fp, ev, rawBytes)

			backend.addTrace(proj.ID, testTraceData{
				TraceID: traceID,
				Processes: map[string]struct {
					ServiceName string `json:"serviceName"`
				}{
					"p1": {ServiceName: "svc-" + combined},
				},
				Spans: []testTraceSpan{{
					SpanID:        "sp-" + combined,
					OperationName: "op-" + combined,
					ProcessID:     "p1",
					StartTime:     cutoff.Add(-30 * time.Second).UnixMicro(),
					Duration:      1000,
					References: []struct {
						RefType string `json:"refType"`
						SpanID  string `json:"spanID"`
					}{{RefType: "CHILD_OF", SpanID: "par-" + combined}},
				}},
			})
			logLine, err := json.Marshal(map[string]string{
				"_time":        cutoff.Add(-20 * time.Second).UTC().Format(time.RFC3339Nano),
				"level":        "error " + combined,
				"service_name": "lsvc-" + combined,
				"trace_id":     traceID,
				"message":      "lmsg-" + combined,
			})
			if err != nil {
				t.Fatal(err)
			}
			backend.addTraceLogLine(proj.ID, string(logLine))
			backend.setMetrics(proj.Slug, "error_rate", []testMetricSeries{{
				Metric: map[string]string{"mk-" + combined: "mv-" + combined},
				Values: [][]any{{float64(cutoff.Add(-5 * time.Minute).Unix()), "1.25"}},
			}})

			builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
				Store:          env.store,
				Querier:        querier,
				VisibilityWait: &zeroWait,
			})
			res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
			if err != nil {
				t.Fatalf("budget=%d EnsureContextSnapshot err=%v", budget, err)
			}
			// assertManifestInvariants enforces exactly 1 opening and 1 closing tag!
			m := assertManifestInvariants(
				t, res.Snapshot, budget, cutoff, "agent-tag", claim.ClaimEpoch,
			)
			if m.Cleaning.DelimitersEscaped == 0 {
				t.Fatalf("budget=%d expected DelimitersEscaped > 0", budget)
			}
		})
	}
}

func TestSnapshotStrictCutoffBoundaryAllSources(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 20, 17, 30, 0, 0, time.UTC))
	zeroWait := time.Duration(0)
	const traceID = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

	for _, ignoreEnd := range []bool{true, false} {
		name := "query_and_post_filter"
		if ignoreEnd {
			name = "post_filter_only"
		}
		t.Run(name, func(t *testing.T) {
			fp := "fp-boundary-" + name
			proj, _, claim := createIssueAndClaimJob(
				t, env, clock, "boundary-"+name, fp, "BoundaryErr",
				testDefaultContextBudgetBytes, "idem-boundary-"+name, "agent-bound",
			)
			cutoff := claim.Job.ContextCutoffAt
			backend := newSnapshotTestBackend()
			backend.ignoreQueryEnd = ignoreEnd
			querier, writer := newTestStorageQuerierAndWriter(t, backend)

			// Occurrence 1 us before cutoff (INCLUDED) and at exact cutoff (EXCLUDED).
			writeSingleEvent(t, writer, proj, fp, errortrack.Event{
				EventID:   "ev-before-1us",
				Timestamp: cutoff.Add(-time.Microsecond),
				Level:     "error",
				Exception: errortrack.Exception{Type: "BoundaryErr", Value: "BEFORE_MARKER"},
				Contexts:  &errortrack.Contexts{Trace: &errortrack.TraceContext{TraceID: traceID}},
			}, nil)
			writeSingleEvent(t, writer, proj, fp, errortrack.Event{
				EventID:   "ev-exact-cutoff",
				Timestamp: cutoff,
				Level:     "error",
				Exception: errortrack.Exception{Type: "BoundaryErr", Value: "EXACT_EVENT_MARKER"},
			}, nil)
			// Untimestamped occurrence (valid JSON, no _time/timestamp) -> MUST be dropped!
			untimestampedLine, err := json.Marshal(map[string]string{
				"event_id":           "ev-no-timestamp",
				"fingerprint":        fp,
				"symbolicated_event": `{"event_id":"ev-no-timestamp","level":"error","exception":{"type":"NoTS","value":"UNTIMESTAMPED_MARKER"}}`,
			})
			if err != nil {
				t.Fatal(err)
			}
			backend.addRawErrorLine(proj.ID, string(untimestampedLine))

			// Spans: end 3 us before cutoff (INCLUDED under the 2 us Jaeger truncation
			// margin) vs end exact cutoff (EXCLUDED).
			backend.addTrace(proj.ID, testTraceData{
				TraceID: traceID,
				Spans: []testTraceSpan{
					{
						SpanID:        "span-before-3us",
						OperationName: "SPAN_BEFORE_MARKER",
						StartTime:     cutoff.Add(-10 * time.Microsecond).UnixMicro(),
						Duration:      7,
					},
					{
						SpanID:        "span-exact-cutoff",
						OperationName: "SPAN_EXACT_MARKER",
						StartTime:     cutoff.Add(-10 * time.Microsecond).UnixMicro(),
						Duration:      10,
					},
				},
			})

			// Trace logs: 1 us before cutoff (INCLUDED) vs exact cutoff (EXCLUDED).
			backend.addTraceLogLine(proj.ID, fmt.Sprintf(
				`{"_time":%q,"level":"error","trace_id":%q,"message":"LOG_BEFORE_MARKER"}`,
				cutoff.Add(-time.Microsecond).UTC().Format(time.RFC3339Nano),
				traceID,
			))
			backend.addTraceLogLine(proj.ID, fmt.Sprintf(
				`{"_time":%q,"level":"error","trace_id":%q,"message":"LOG_EXACT_MARKER"}`,
				cutoff.UTC().Format(time.RFC3339Nano),
				traceID,
			))

			// Metric samples: 1 s before cutoff (INCLUDED) vs exact cutoff (EXCLUDED).
			backend.setMetrics(proj.Slug, "error_rate", []testMetricSeries{{
				Metric: map[string]string{"svc": "api"},
				Values: [][]any{
					{float64(cutoff.Add(-time.Second).Unix()), "12.5"},
					{float64(cutoff.Unix()), "77777"},
				},
			}})

			builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
				Store:          env.store,
				Querier:        querier,
				VisibilityWait: &zeroWait,
			})
			res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
			if err != nil {
				t.Fatalf("%s EnsureContextSnapshot err=%v", name, err)
			}
			m := assertManifestInvariants(
				t, res.Snapshot, testDefaultContextBudgetBytes, cutoff, "agent-bound", claim.ClaimEpoch,
			)

			// Verify pre-cutoff items are included.
			for _, want := range []string{
				"ev-before-1us",
				"BEFORE_MARKER",
				"SPAN_BEFORE_MARKER",
				"LOG_BEFORE_MARKER",
				"12.5",
				`"sampled_occurrences":1`,
			} {
				if !strings.Contains(res.Snapshot.ContextText, want) {
					t.Fatalf("%s missing expected pre-cutoff marker %q:\n%s", name, want, res.Snapshot.ContextText)
				}
			}
			// Verify exact-cutoff and untimestamped items are excluded.
			for _, forbidden := range []string{
				"ev-exact-cutoff",
				"EXACT_EVENT_MARKER",
				"ev-no-timestamp",
				"UNTIMESTAMPED_MARKER",
				"span-exact-cutoff",
				"SPAN_EXACT_MARKER",
				"LOG_EXACT_MARKER",
				"77777",
			} {
				if strings.Contains(res.Snapshot.ContextText, forbidden) {
					t.Fatalf(
						"%s leaked exact-cutoff/untimestamped marker %q:\n%s",
						name,
						forbidden,
						res.Snapshot.ContextText,
					)
				}
			}
			if m.Categories[2].Reason != ContextOmissionReasonNotApplicable {
				t.Fatalf("%s expected Cat3 not_applicable (only 1 valid event), got %+v", name, m.Categories[2])
			}
			// Verify metrics query end is strictly before cutoff.
			backend.mu.Lock()
			metEnd := backend.lastMetricsEndParam
			backend.mu.Unlock()
			parsedMetEnd, parseErr := time.Parse(time.RFC3339Nano, metEnd)
			if parseErr != nil || !parsedMetEnd.Before(cutoff) {
				t.Fatalf("%s metrics end=%q must be strictly before cutoff %s", name, metEnd, cutoff)
			}
		})
	}
}

func TestSnapshotBudgetMinimumAndConstructorValidation(t *testing.T) {
	ctx := context.Background()
	env := openSQLiteSnapshotEnv(t)
	clock := newSnapshotAtomicClock(time.Date(2026, 12, 20, 18, 30, 0, 0, time.UTC))
	backend := newSnapshotTestBackend()
	querier, writer := newTestStorageQuerierAndWriter(t, backend)

	// 1. Constructor rejects invalid zero/negative config values and missing dependencies.
	negDur := -time.Second
	zeroDur := time.Duration(0)
	posDur := 100 * time.Millisecond
	zeroInt := 0
	negInt := -5
	posInt := 1 << 20

	badConfigs := []struct {
		name string
		cfg  ContextSnapshotBuilderConfig
	}{
		{"nil_store", ContextSnapshotBuilderConfig{Querier: querier}},
		{"nil_querier", ContextSnapshotBuilderConfig{Store: env.store}},
		{
			"neg_visibility_wait",
			ContextSnapshotBuilderConfig{Store: env.store, Querier: querier, VisibilityWait: &negDur},
		},
		{
			"zero_poll_interval",
			ContextSnapshotBuilderConfig{Store: env.store, Querier: querier, VisibilityPollInterval: &zeroDur},
		},
		{
			"neg_poll_interval",
			ContextSnapshotBuilderConfig{Store: env.store, Querier: querier, VisibilityPollInterval: &negDur},
		},
		{
			"zero_max_error_line",
			ContextSnapshotBuilderConfig{Store: env.store, Querier: querier, MaxErrorLineBytes: &zeroInt},
		},
		{
			"neg_max_error_line",
			ContextSnapshotBuilderConfig{Store: env.store, Querier: querier, MaxErrorLineBytes: &negInt},
		},
	}
	for _, tc := range badConfigs {
		t.Run("ctor/"+tc.name, func(t *testing.T) {
			if _, err := NewContextSnapshotBuilder(tc.cfg); !errors.Is(err, meta.ErrIssueAIInvalidInput) {
				t.Fatalf("%s err=%v want meta.ErrIssueAIInvalidInput", tc.name, err)
			}
		})
	}
	if _, err := NewContextSnapshotBuilder(ContextSnapshotBuilderConfig{
		Store:                  env.store,
		Querier:                querier,
		VisibilityWait:         &zeroDur,
		VisibilityPollInterval: &posDur,
		MaxErrorLineBytes:      &posInt,
	}); err != nil {
		t.Fatalf("valid explicit config failed: %v", err)
	}

	// 2. Always-present minimum (wrapper + Cat1 header + issue identity) budget checks
	// and acceptance of budgets > 1 MiB without duplicated range limits.
	fp := "fp-min-id"
	proj, issueRow, claim := createIssueAndClaimJob(
		t, env, clock, "min-id-proj", fp, "MinID",
		testMinContextBudgetBytes, "idem-min-id-1", "agent-minid",
	)
	cutoff := claim.Job.ContextCutoffAt
	writeSingleEvent(t, writer, proj, fp, errortrack.Event{
		EventID:   "ev-min-id",
		Timestamp: cutoff.Add(-time.Minute),
		Level:     "error",
		Exception: errortrack.Exception{Type: "MinErr", Value: "details"},
	}, nil)

	builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
		Store:          env.store,
		Querier:        querier,
		VisibilityWait: &zeroDur,
	})
	refRes, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
	if err != nil {
		t.Fatalf("ref build err=%v", err)
	}
	// Extract exact minimum bytes: wrapper + Cat1 header + identity JSON line.
	lines := strings.Split(refRes.Snapshot.ContextText, "\n")
	identityLine := lines[2]
	if !strings.HasPrefix(identityLine, `{"issue_id":`) {
		t.Fatalf("unexpected identity line: %q", identityLine)
	}
	exactMin := len("<"+UntrustedTelemetryTag+">\n") +
		len("== "+ContextCategoryIssueAndLatestError.SectionTitle()+" ==\n") +
		len(identityLine) +
		len("\n</"+UntrustedTelemetryTag+">")

	if _, err := env.store.CancelIssueAIJob(ctx, proj.ID, claim.Job.ID, "user_cancelled"); err != nil {
		t.Fatal(err)
	}

	// Helper to run EnsureContextSnapshot with an arbitrary positive budget on a fresh job.
	runWithBudget := func(suffix string, budget int) (EnsureContextSnapshotResult, int, error) {
		t.Helper()
		// Create job using valid settings budget, then override job's budget directly on the struct
		// (or DB) to test the builder's own budget check independent of ai_settings CHECK range.
		configureSnapshotGlobalAI(t, env, testMinContextBudgetBytes)
		clock.Set(cutoff)
		createRes, err := env.store.CreateManualIssueAIJob(ctx, meta.CreateManualIssueAIJobInput{
			ProjectID:      proj.ID,
			IssueID:        issueRow.ID,
			Actor:          "tester",
			IdempotencyKey: "idem-min-id-" + suffix,
		})
		if err != nil {
			t.Fatal(err)
		}
		claimRes, err := env.store.ClaimIssueAIJobs(ctx, meta.ClaimIssueAIJobsInput{
			Owner:                    "agent-minid",
			Limit:                    1,
			LeaseDuration:            30 * time.Second,
			MaxInFlightPerOwner:      8,
			LeaseLostRetryDelay:      time.Second,
			PrepareFailureRetryDelay: time.Second,
			SweepLimit:               16,
		})
		if err != nil || len(claimRes.Claims) != 1 || claimRes.Claims[0].Job.ID != createRes.Job.ID {
			t.Fatalf("claim %s: %+v %v", suffix, claimRes, err)
		}
		job := claimRes.Claims[0].Job
		job.ContextBudgetBytes = budget
		res, buildErr := builder.EnsureContextSnapshot(
			ctx,
			job,
			claimRes.Claims[0].ClaimOwner,
			claimRes.Claims[0].ClaimEpoch,
		)
		rows := countContextSnapshotRows(t, env, job.ID)
		if _, err := env.store.CancelIssueAIJob(ctx, proj.ID, job.ID, "user_cancelled"); err != nil {
			t.Fatal(err)
		}
		return res, rows, buildErr
	}

	// Smaller than wrapper -> ErrContextUnavailable (budget), 0 rows.
	_, rowsTiny, errTiny := runWithBudget("tiny", 16)
	var unavailTiny *ContextUnavailableError
	if !errors.Is(errTiny, ErrContextUnavailable) || !errors.As(errTiny, &unavailTiny) ||
		unavailTiny.Stage != "budget" ||
		rowsTiny != 0 {
		t.Fatalf("tiny budget: err=%v rows=%d want ContextUnavailableError(budget), 0 rows", errTiny, rowsTiny)
	}

	// 1 byte short of identity minimum -> ErrContextUnavailable (budget), 0 rows.
	_, rowsShort, errShort := runWithBudget("short", exactMin-1)
	var unavailShort *ContextUnavailableError
	if !errors.Is(errShort, ErrContextUnavailable) || !errors.As(errShort, &unavailShort) ||
		unavailShort.Stage != "budget" ||
		rowsShort != 0 {
		t.Fatalf("exactMin-1 budget: err=%v rows=%d want ContextUnavailableError(budget), 0 rows", errShort, rowsShort)
	}

	// Exact minimum -> succeeds with identity whole and latest error omitted.
	resExact, rowsExact, errExact := runWithBudget("exact", exactMin)
	if errExact != nil || rowsExact != 1 {
		t.Fatalf("exactMin=%d build: err=%v rows=%d", exactMin, errExact, rowsExact)
	}
	mExact := assertManifestInvariants(t, resExact.Snapshot, exactMin, cutoff, "agent-minid", 1)
	if mExact.Categories[0].IncludedItems != 1 || mExact.Categories[0].OmittedItems != 1 ||
		mExact.Categories[0].Reason != ContextOmissionReasonBudgetExhausted {
		t.Fatalf("exactMin Cat1=%+v want 1 included (identity), 1 omitted (budget_exhausted)", mExact.Categories[0])
	}

	// Above old 1 MiB cap (2 MiB) -> accepted by builder without duplicated range rejection.
	resBig, rowsBig, errBig := runWithBudget("2mib", 2<<20)
	if errBig != nil || rowsBig != 1 {
		t.Fatalf("2 MiB budget build: err=%v rows=%d", errBig, rowsBig)
	}
	assertManifestInvariants(t, resBig.Snapshot, 2<<20, cutoff, "agent-minid", 1)
}
