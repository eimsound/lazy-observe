package storage

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWriteMetricSamplesVictoriaMetricsSingleAndCluster(t *testing.T) {
	at := time.Date(2026, 8, 23, 12, 34, 56, 789_000_000, time.UTC)
	samples := []MetricSample{{
		Name: "web_vitals_lcp",
		Labels: []MetricLabel{
			{Name: "project_id", Value: "alpha"},
			{Name: "page", Value: "/checkout"},
		},
		Value:     123.4,
		Timestamp: at,
	}}

	for _, tc := range []struct {
		name     string
		opts     MetricsOptions
		wantPath string
	}{
		{
			name:     "vm single node",
			opts:     MetricsOptions{},
			wantPath: "/api/v1/import/prometheus",
		},
		{
			name:     "vm cluster",
			opts:     MetricsOptions{Cluster: true, TenantAccountID: "7"},
			wantPath: "/insert/7/prometheus/api/v1/import/prometheus",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath, gotContentType, gotBody string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				gotPath = r.URL.Path
				gotContentType = r.Header.Get("Content-Type")
				gotBody = string(raw)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()

			backend, err := NewWithMetricsOptions(srv.URL, srv.URL, srv.URL, srv.URL, tc.opts, srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			if err := WriteMetricSamples(context.Background(), backend, srv.Client(), samples); err != nil {
				t.Fatalf("WriteMetricSamples error: %v", err)
			}
			if gotPath != tc.wantPath {
				t.Fatalf("path=%q want=%q", gotPath, tc.wantPath)
			}
			if gotContentType != "text/plain" {
				t.Fatalf("content-type=%q want=text/plain", gotContentType)
			}
			wantLine := `web_vitals_lcp{project_id="alpha",page="/checkout"} 123.4 1787488496789` + "\n"
			if gotBody != wantLine {
				t.Fatalf("body=%q want=%q", gotBody, wantLine)
			}
		})
	}
}

func TestWriteMetricSamplesValidationAndErrorHandling(t *testing.T) {
	at := time.Date(2026, 8, 23, 12, 34, 56, 0, time.UTC)
	for _, bad := range []MetricSample{
		{Name: "bad metric{x=1}", Value: 1, Timestamp: at},
		{Name: "1starts_with_digit", Value: 1, Timestamp: at},
		{Name: "ok_metric", Labels: []MetricLabel{{Name: "bad-label", Value: "v"}}, Value: 1, Timestamp: at},
		{Name: "ok_metric", Value: 1},
	} {
		if _, err := EncodePrometheusText([]MetricSample{bad}); err == nil {
			t.Fatalf("EncodePrometheusText unexpectedly accepted %#v", bad)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream overloaded", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	backend, err := New(srv.URL, srv.URL, srv.URL, srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	err = WriteMetricSamples(context.Background(), backend, srv.Client(), []MetricSample{{
		Name:      "web_vitals_lcp",
		Labels:    []MetricLabel{{Name: "project_id", Value: "alpha"}},
		Value:     10,
		Timestamp: at,
	}})
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("expected 503 error, got %v", err)
	}
}
