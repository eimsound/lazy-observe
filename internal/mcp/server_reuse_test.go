package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type headerInjectingTransport struct {
	base    http.RoundTripper
	token   string
	project string
}

func (t headerInjectingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if t.token != "" {
		clone.Header.Set("Authorization", "Bearer "+t.token)
	}
	if t.project != "" {
		clone.Header.Set("X-LO-Project", t.project)
	}
	return t.base.RoundTrip(clone)
}

func TestHTTPHandlerReusesSingleServerInstance(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(
			w,
			`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"__name__":"up"},"value":[1,"1"]}]}}`,
		)
	}))
	defer api.Close()

	var builds atomic.Int64
	handler := newHTTPHandler(api.URL, api.Client(), func(client QueryClient) *sdkmcp.Server {
		builds.Add(1)
		return NewServerWithClient(client)
	})
	if got := builds.Load(); got != 0 {
		t.Fatalf("NewServerWithClient calls before first request = %d, want 0 (lazy build)", got)
	}

	requests := []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"query_metrics","arguments":{"query":"up"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"query_metrics","arguments":{"query":"up"}}}`,
	}
	for i, payload := range requests {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer lou_reuse_test")
		req.Header.Set("X-LO-Project", "default")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}

	if got := builds.Load(); got != 1 {
		t.Fatalf("NewServerWithClient calls = %d, want 1", got)
	}
}

func TestContextQueryClientFailsClosedWithoutRequestClient(t *testing.T) {
	var c contextQueryClient
	if _, err := c.JSON(context.Background(), "/api/v1/alerts", nil); err == nil {
		t.Fatal("JSON without context client succeeded, want error")
	}
	if _, err := c.Metrics(context.Background(), "/api/v1/query", nil); err == nil {
		t.Fatal("Metrics without context client succeeded, want error")
	}
	if _, err := c.Logs(context.Background(), nil, 10); err == nil {
		t.Fatal("Logs without context client succeeded, want error")
	}
}

func TestHTTPHandlerConcurrentUsersNoStateLeakage(t *testing.T) {
	var seenMismatch atomic.Int64
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		project := r.Header.Get("X-LO-Project")

		checkIdentity := func(wantToken, wantProject, detail string) bool {
			if auth != wantToken || project != wantProject {
				seenMismatch.Add(1)
				http.Error(
					w,
					fmt.Sprintf("leakage (%s): got auth=%q project=%q", detail, auth, project),
					http.StatusForbidden,
				)
				return false
			}
			return true
		}

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/query":
			q := r.URL.Query().Get("query")
			switch q {
			case "metric_alpha":
				if !checkIdentity("Bearer lou_user_alpha", "proj-alpha", q) {
					return
				}
			case "metric_beta":
				if !checkIdentity("Bearer lou_user_beta", "proj-beta", q) {
					return
				}
			default:
				seenMismatch.Add(1)
				http.Error(w, "unexpected query "+q, http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprintf(
				w,
				`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"__name__":%q,"project":%q},"value":[1,"1"]}]}}`,
				q,
				project,
			)
		case "/api/v1/issues/101":
			if !checkIdentity("Bearer lou_user_alpha", "proj-alpha", "issue-101") {
				return
			}
			_, _ = io.WriteString(
				w,
				`{"id":101,"title":"alpha boom","level":"error","events":[{"event_id":"ev-alpha","timestamp":"2026-07-18T00:00:00Z"}]}`,
			)
		case "/api/v1/issues/101/events/ev-alpha":
			if !checkIdentity("Bearer lou_user_alpha", "proj-alpha", "event-alpha") {
				return
			}
			_, _ = io.WriteString(w, `{"message":"alpha-only-event","level":"error"}`)
		case "/api/v1/issues/202":
			if !checkIdentity("Bearer lou_user_beta", "proj-beta", "issue-202") {
				return
			}
			_, _ = io.WriteString(
				w,
				`{"id":202,"title":"beta boom","level":"error","events":[{"event_id":"ev-beta","timestamp":"2026-07-18T00:00:00Z"}]}`,
			)
		case "/api/v1/issues/202/events/ev-beta":
			if !checkIdentity("Bearer lou_user_beta", "proj-beta", "event-beta") {
				return
			}
			_, _ = io.WriteString(w, `{"message":"beta-only-event","level":"error"}`)
		default:
			seenMismatch.Add(1)
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer api.Close()

	mcpHTTP := httptest.NewServer(NewHTTPHandler(api.URL, api.Client()))
	defer mcpHTTP.Close()

	connectUser := func(name, token, project string) *sdkmcp.ClientSession {
		t.Helper()
		httpClient := &http.Client{
			Transport: headerInjectingTransport{
				base:    http.DefaultTransport,
				token:   token,
				project: project,
			},
		}
		client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: name, Version: "1"}, nil)
		session, err := client.Connect(
			context.Background(),
			&sdkmcp.StreamableClientTransport{
				Endpoint:             mcpHTTP.URL,
				HTTPClient:           httpClient,
				DisableStandaloneSSE: true,
			},
			nil,
		)
		if err != nil {
			t.Fatalf("connect %s: %v", name, err)
		}
		return session
	}

	alphaSession := connectUser("alpha", "lou_user_alpha", "proj-alpha")
	defer alphaSession.Close()
	betaSession := connectUser("beta", "lou_user_beta", "proj-beta")
	defer betaSession.Close()

	// Both users see the full static tool catalog through the shared server.
	for _, tc := range []struct {
		name    string
		session *sdkmcp.ClientSession
	}{
		{"alpha", alphaSession},
		{"beta", betaSession},
	} {
		tools, err := tc.session.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatalf("%s ListTools: %v", tc.name, err)
		}
		if len(tools.Tools) != 14 {
			t.Fatalf("%s ListTools count=%d want 14", tc.name, len(tools.Tools))
		}
	}

	const workersPerUser = 4
	const callsPerWorker = 20
	var wg sync.WaitGroup
	errCh := make(chan error, workersPerUser*2)

	runUser := func(session *sdkmcp.ClientSession, query, wantProject string, issueID int, wantMsg string) {
		defer wg.Done()
		for i := range callsPerWorker {
			res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
				Name:      "query_metrics",
				Arguments: map[string]any{"query": query},
			})
			if err != nil {
				errCh <- fmt.Errorf("%s query iter %d err=%w", wantProject, i, err)
				return
			}
			if res.IsError || len(res.Content) != 1 {
				errCh <- fmt.Errorf("%s query iter %d unexpected result=%#v", wantProject, i, res)
				return
			}
			text, ok := res.Content[0].(*sdkmcp.TextContent)
			if !ok || !strings.Contains(text.Text, `"project":"`+wantProject+`"`) {
				errCh <- fmt.Errorf("%s query iter %d mismatched content=%v", wantProject, i, res.Content)
				return
			}

			// Also exercise multi-request tool enrichment (get_issue + event detail).
			issueRes, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
				Name:      "get_issue",
				Arguments: map[string]any{"issue_id": issueID},
			})
			if err != nil {
				errCh <- fmt.Errorf("%s issue iter %d err=%w", wantProject, i, err)
				return
			}
			if issueRes.IsError || len(issueRes.Content) != 1 {
				errCh <- fmt.Errorf("%s issue iter %d unexpected result=%#v", wantProject, i, issueRes)
				return
			}
			issueText, ok := issueRes.Content[0].(*sdkmcp.TextContent)
			if !ok || !strings.Contains(issueText.Text, wantMsg) {
				errCh <- fmt.Errorf("%s issue iter %d mismatched content=%v", wantProject, i, issueRes.Content)
				return
			}
		}
	}

	for range workersPerUser {
		wg.Add(2)
		go runUser(alphaSession, "metric_alpha", "proj-alpha", 101, "alpha-only-event")
		go runUser(betaSession, "metric_beta", "proj-beta", 202, "beta-only-event")
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if got := seenMismatch.Load(); got != 0 {
		t.Fatalf("detected %d cross-user auth/project mismatches", got)
	}
}

func BenchmarkMCPHTTPListTools(b *testing.B) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer api.Close()

	handler := NewHTTPHandler(api.URL, api.Client())
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer lou_bench_token")
		req.Header.Set("X-LO-Project", "default")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkMCPHTTPCallTool(b *testing.B) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(
			w,
			`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"__name__":"up"},"value":[1,"1"]}]}}`,
		)
	}))
	defer api.Close()

	handler := NewHTTPHandler(api.URL, api.Client())
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "query_metrics",
			"arguments": map[string]any{"query": "up"},
		},
	})

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer lou_bench_token")
		req.Header.Set("X-LO-Project", "default")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
}
