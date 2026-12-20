package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLogsTruncationIsExplicit(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Fatalf("authorization header = %q", r.Header.Get("Authorization"))
		}
		if got := r.URL.Query().Get("limit"); got != "101" {
			t.Fatalf("upstream limit = %q, want 101", got)
		}
		for i := 0; i < 101; i++ {
			fmt.Fprintf(w, "{\"_msg\":\"row-%d\"}\n", i)
		}
	}))
	defer upstream.Close()
	api, err := NewAPIClient(upstream.URL, "secret", upstream.Client())
	if err != nil {
		t.Fatal(err)
	}
	result, err := api.logs(context.Background(), url.Values{"query": {"*"}}, 100)
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := result["rows"].([]any)
	if len(rows) != MaxLogRows || result["truncated"] != true || result["limit"] != MaxLogRows {
		t.Fatalf("unexpected truncation result: %#v", result)
	}
}

func TestTraceTruncationAndCompactShape(t *testing.T) {
	spans := make([]any, MaxTraceSpans+1)
	for i := range spans {
		span := map[string]any{
			"spanID":        fmt.Sprintf("%04d", i),
			"operationName": fmt.Sprintf("op-%d", i),
			"duration":      float64(i + 1),
			"startTime":     float64(1000 + i),
			"processID":     "p",
			"tags":          []any{},
		}
		if i > 0 {
			span["references"] = []any{map[string]any{"refType": "CHILD_OF", "spanID": fmt.Sprintf("%04d", i-1)}}
		}
		spans[i] = span
	}
	raw := map[string]any{
		"data": []any{
			map[string]any{
				"traceID":   "trace",
				"spans":     spans,
				"processes": map[string]any{"p": map[string]any{"serviceName": "checkout"}},
			},
		},
	}
	result, err := compactTrace(raw)
	if err != nil {
		t.Fatal(err)
	}
	compact, _ := result["spans"].([]traceSpan)
	if len(compact) != MaxTraceSpans || result["truncated"] != true ||
		result["original_span_count"] != MaxTraceSpans+1 {
		t.Fatalf("unexpected trace truncation: %#v", result)
	}
	encoded, _ := json.Marshal(compact[1])
	if string(
		encoded,
	) != `{"span_id":"0001","parent_span_id":"0000","name":"op-1","service":"checkout","duration_us":2,"depth":1,"error":false,"start_time_us":1001}` {
		t.Fatalf("compact span = %s", encoded)
	}
}

func TestParseDSN(t *testing.T) {
	api, err := ParseDSN("https://observe.example/p/default@token-value")
	if err != nil {
		t.Fatal(err)
	}
	if api.BaseURL != "https://observe.example" || api.Token != "token-value" {
		t.Fatalf("parsed DSN = %#v", api)
	}
}

func TestParseDSNSharedCorpus(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to resolve caller path")
	}
	path := filepath.Join(filepath.Dir(file), "..", "..", "sdk", "testdata", "dsn", "cases.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read shared DSN corpus %s: %v", path, err)
	}
	var corpus struct {
		Valid []struct {
			Name     string `json:"name"`
			DSN      string `json:"dsn"`
			Endpoint string `json:"endpoint"`
			Project  string `json:"project"`
			Token    string `json:"token"`
		} `json:"valid"`
		Invalid []struct {
			Name   string `json:"name"`
			DSN    string `json:"dsn"`
			Secret string `json:"secret"`
		} `json:"invalid"`
	}
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatalf("parse shared DSN corpus %s: %v", path, err)
	}
	if len(corpus.Valid) == 0 || len(corpus.Invalid) == 0 {
		t.Fatal("shared DSN corpus must define both valid and invalid cases")
	}
	for _, tc := range corpus.Valid {
		t.Run("valid/"+tc.Name, func(t *testing.T) {
			api, err := ParseDSN(tc.DSN)
			if err != nil {
				t.Fatalf("ParseDSN(%q) error = %v", tc.Name, err)
			}
			if api.BaseURL != tc.Endpoint || api.Project != tc.Project || api.Token != tc.Token {
				t.Fatalf("ParseDSN(%q) = {BaseURL:%q Project:%q Token:%q}, want {%q %q %q}",
					tc.Name, api.BaseURL, api.Project, api.Token, tc.Endpoint, tc.Project, tc.Token)
			}
		})
	}
	for _, tc := range corpus.Invalid {
		t.Run("invalid/"+tc.Name, func(t *testing.T) {
			_, err := ParseDSN(tc.DSN)
			if err == nil {
				t.Fatalf("ParseDSN(%q) unexpectedly succeeded", tc.Name)
			}
			if tc.Secret != "" && strings.Contains(err.Error(), tc.Secret) {
				t.Fatalf("ParseDSN(%q) error leaked secret: %v", tc.Name, err)
			}
		})
	}
}

func TestParseDSNSelectsProjectOnEveryQuery(t *testing.T) {
	seen := make(chan [2]string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- [2]string{r.Header.Get("Authorization"), r.Header.Get("X-LO-Project")}
		_, _ = w.Write([]byte(`{"issues":[]}`))
	}))
	defer server.Close()
	api, err := ParseDSN(server.URL + "/p/checkout@lou_reader")
	if err != nil {
		t.Fatal(err)
	}
	api.HTTP = server.Client()
	_, _ = api.get(t.Context(), "/api/v1/issues", nil)
	got := <-seen
	if got[0] != "Bearer lou_reader" || got[1] != "checkout" {
		t.Fatalf("Authorization=%q X-LO-Project=%q", got[0], got[1])
	}
}

func TestAPIClientDefaultsToBoundedTimeoutAndHandlesNilHTTP(t *testing.T) {
	api, err := NewAPIClient("https://observe.example", "lou_reader", nil)
	if err != nil {
		t.Fatal(err)
	}
	if api.HTTP == nil || api.HTTP.Timeout <= 0 {
		t.Fatalf("default HTTP client missing timeout: %#v", api.HTTP)
	}
	parsed, err := ParseDSN("https://observe.example/p/default@lou_reader")
	if err != nil {
		t.Fatal(err)
	}
	if parsed.HTTP == nil || parsed.HTTP.Timeout <= 0 {
		t.Fatalf("ParseDSN HTTP client missing timeout: %#v", parsed.HTTP)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	// Manually constructed APIClient with HTTP == nil must not panic.
	bare := &APIClient{BaseURL: server.URL, Token: "lou_reader"}
	if _, err := bare.json(t.Context(), "/api/v1/issues", nil); err != nil {
		t.Fatalf("bare APIClient.json with nil HTTP failed: %v", err)
	}
}

func TestParseDSNRejectsCredentialsQueryFragmentExtraSlashesAndControlChars(t *testing.T) {
	badDSNs := []string{
		"https://user:secret_pw@observe.example/p/default@lou_secret_tok",
		"https://observe.example/p/default@lou_secret_tok?debug=1",
		"https://observe.example/p/default@lou_secret_tok#frag",
		"https://observe.example/p/default@lou_secret_tok/extra/path",
		"https://observe.example/p/default@lou_secret_tok@extra",
		"https://observe.example/p/default@lou_secret%0Atok",
		"ftp://observe.example/p/default@lou_secret_tok",
	}
	for _, raw := range badDSNs {
		_, err := ParseDSN(raw)
		if err == nil {
			t.Fatalf("expected ParseDSN(%q) to fail", raw)
		}
		if strings.Contains(err.Error(), "lou_secret") || strings.Contains(err.Error(), "secret_pw") {
			t.Fatalf("ParseDSN error leaked credential: %v", err)
		}
	}
}

func TestLogsSupportsLargeSymbolicatedErrorEventLinesAndFlamegraphIndirectRecursion(t *testing.T) {
	largeLine := `{"_time":"2026-07-17T12:00:00Z","symbolicated_event":"` + strings.Repeat(
		"x",
		(2<<20)+64,
	) + `"}` + "\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(largeLine))
	}))
	defer upstream.Close()
	api, err := NewAPIClient(upstream.URL, "lou_secret", upstream.Client())
	if err != nil {
		t.Fatal(err)
	}
	got, err := api.logs(context.Background(), url.Values{"query": {"*"}}, 10)
	if err != nil || got["count"] != 1 {
		t.Fatalf("large log row got=%#v err=%v", got, err)
	}

	// Indirect recursion root(100) -> A(100) -> B(80) -> A(60) must report A inclusive = 100 (100%), not 160 (160%).
	tree := map[string]any{
		"name":  "root",
		"value": float64(100),
		"children": []any{
			map[string]any{
				"name":  "pkg.A",
				"value": float64(100),
				"children": []any{
					map[string]any{
						"name":  "pkg.B",
						"value": float64(80),
						"children": []any{
							map[string]any{
								"name":  "pkg.A",
								"value": float64(60),
							},
						},
					},
				},
			},
		},
	}
	summary := flamegraphSummary(tree, 10)
	hotspots, _ := summary["hotspots"].([]hotspot)
	if len(hotspots) != 2 {
		t.Fatalf("hotspots=%#v", hotspots)
	}
	if hotspots[0].Name != "pkg.A" || hotspots[0].Value != 100 || hotspots[0].Percent > 100.0 {
		t.Fatalf("indirect recursion double-counted pkg.A: %#v", hotspots[0])
	}
}
