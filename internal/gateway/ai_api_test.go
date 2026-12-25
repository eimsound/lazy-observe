package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/gofiber/fiber/v3"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestAIStatusTestAndRBAC(t *testing.T) {
	const secret = "gateway-secret-must-not-leak"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+secret {
			t.Fatalf("provider request path=%q authorization=%q", r.URL.Path, r.Header.Get("Authorization"))
		}
		body, _ := io.ReadAll(r.Body)
		if !bytes.Contains(body, []byte("Reply with exactly: pong")) {
			t.Fatalf("connectivity prompt missing: %s", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "fake-openai-model",
			"choices": []any{
				map[string]any{"message": map[string]any{"role": "assistant", "content": strings.Repeat("界", 101)}},
			},
		})
	}))
	defer provider.Close()
	client, err := ai.New(ai.Config{
		Provider: "openai", BaseURL: provider.URL, APIKey: secret,
		Model: "configured-model", MaxTokens: 1024, Timeout: time.Second, Client: provider.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}

	store := testStore(t)
	admin := sessionCookie(t, store, "ai-admin", "password", meta.RoleAdmin)
	viewer := sessionCookie(t, store, "ai-viewer", "password", meta.RoleUser)
	app := newMetadataTestGateway(store,
		Config{
			Tokens:     store,
			Store:      store,
			AIEnabled:  true,
			AIProvider: "openai",
			AIModel:    "configured-model",
			AIClient:   client,
		},
	).App()

	request := func(method, path string, cookie *http.Cookie) (*http.Response, []byte) {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.AddCookie(cookie)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		if bytes.Contains(body, []byte(secret)) {
			t.Fatalf("API response leaked key: %s", body)
		}
		return resp, body
	}

	resp, body := request(http.MethodGet, "/api/ai/status", viewer)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"enabled":true`)) ||
		bytes.Contains(body, []byte("api_key")) {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	resp, _ = request(http.MethodPost, "/api/ai/test", viewer)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("viewer test status=%d", resp.StatusCode)
	}
	resp, body = request(http.MethodPost, "/api/ai/test", admin)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin test status=%d body=%s", resp.StatusCode, body)
	}
	var result struct {
		Latency      int64  `json:"latency_ms"`
		ExecutedFrom string `json:"executed_from"`
		Model        string `json:"model"`
		Echo         string `json:"echo"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	if result.ExecutedFrom != "gateway" || result.Latency < 0 || result.Model != "fake-openai-model" ||
		len([]rune(result.Echo)) != 100 {
		t.Fatalf("result=%#v", result)
	}
}

func TestAIDisabledReturnsConflict(t *testing.T) {
	store := testStore(t)
	admin := sessionCookie(t, store, "disabled-ai-admin", "password", "admin")
	app := newMetadataTestGateway(store, Config{Tokens: store, Store: store, AIProvider: "openai"}).App()
	req := httptest.NewRequest(http.MethodPost, "/api/ai/test", nil)
	req = req.WithContext(context.Background())
	req.AddCookie(admin)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusConflict || !bytes.Contains(body, []byte("AI integration is disabled")) {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
}

func TestAIKeyNeverAppearsInErrorResponseOrLogs(t *testing.T) {
	const secret = "error-secret-must-not-leak"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"rejected error-secret-must-not-leak"}}`)
	}))
	defer provider.Close()
	client, _ := ai.New(
		ai.Config{
			Provider:  "openai",
			BaseURL:   provider.URL,
			APIKey:    secret,
			Model:     "test",
			MaxTokens: 20,
			Timeout:   time.Second,
			Client:    provider.Client(),
		},
	)
	store := testStore(t)
	admin := sessionCookie(t, store, "error-ai-admin", "password", "admin")
	app := newMetadataTestGateway(store,
		Config{Tokens: store, Store: store, AIEnabled: true, AIProvider: "openai", AIModel: "test", AIClient: client},
	).App()

	// Background workers from other tests can also write to the default logger.
	var logs lockedBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	req := httptest.NewRequest(http.MethodPost, "/api/ai/test", nil)
	req.AddCookie(admin)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if bytes.Contains(body, []byte(secret)) || strings.Contains(logs.String(), secret) {
		t.Fatalf("secret leaked: response=%s logs=%s", body, logs.String())
	}
}

func TestGatewayAIUsageMetricsRecordedInOTel(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "usage-model",
			"choices": []any{
				map[string]any{"message": map[string]any{"role": "assistant", "content": "pong"}},
			},
			"usage": map[string]any{"prompt_tokens": 11, "completion_tokens": 4},
		})
	}))
	defer provider.Close()

	client, err := ai.New(ai.Config{
		Provider:  "openai",
		BaseURL:   provider.URL,
		APIKey:    "sk-test",
		Model:     "usage-model",
		MaxTokens: 64,
		Timeout:   time.Second,
		Client:    provider.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	store := testStore(t)
	admin := sessionCookie(t, store, "usage-admin", "password", "admin")
	app := newMetadataTestGateway(store, Config{
		Tokens:        store,
		Store:         store,
		AIEnabled:     true,
		AIProvider:    "openai",
		AIModel:       "usage-model",
		AIClient:      client,
		MeterProvider: mp,
	}).App()

	req := httptest.NewRequest(http.MethodPost, "/api/ai/test", nil)
	req.AddCookie(admin)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/ai/test status=%d want 200", resp.StatusCode)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	gotTokens := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "lazy_observe.ai.tokens" {
				continue
			}
			sum := m.Data.(metricdata.Sum[int64])
			for _, pt := range sum.DataPoints {
				dir, _ := pt.Attributes.Value("direction")
				op, _ := pt.Attributes.Value("operation")
				if op.AsString() == "connectivity_test" {
					gotTokens[dir.AsString()] += pt.Value
				}
			}
		}
	}
	if gotTokens["input"] != 11 || gotTokens["output"] != 4 || gotTokens["total"] != 15 {
		t.Fatalf("gateway AI usage tokens=%v want input=11 output=4 total=15", gotTokens)
	}
}

func TestAIConnectivityIssuePolicy(t *testing.T) {
	_, gw, _, admin, _, key := dynamicAITestApp(t)
	for _, tc := range []struct {
		provider, model string
		override        any
		want            any
	}{
		{"deepseek", "deepseek-chat", nil, nil},
		{"anthropic", "claude", nil, 16384.0},
		{"anthropic", "claude", 2048, 2048.0},
		{"openai", "o3-mini", 4096, 4096.0},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req map[string]any
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if req["stream"] != false || req["model"] != tc.model {
					t.Errorf("request=%v", req)
				}
				w.Header().Set("X-Request-ID", "request-123")
				if tc.provider == "anthropic" {
					if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != key ||
						req["max_tokens"] != tc.want ||
						req["thinking"] != nil ||
						req["reasoning_effort"] != nil {
						t.Errorf("anthropic request=%v", req)
					}
					_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"pong"}],"stop_reason":"end_turn"}`)
					return
				}
				if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+key {
					t.Error("bad path or authorization")
				}
				if _, ok := req["max_tokens"]; ok {
					t.Errorf("legacy max_tokens sent: %v", req)
				}
				if tc.provider == "deepseek" {
					thinking, _ := req["thinking"].(map[string]any)
					if thinking["type"] != "disabled" || req["reasoning_effort"] != "max" ||
						req["temperature"] != 0.0 ||
						req["max_completion_tokens"] != nil {
						t.Errorf("deepseek request=%v", req)
					}
				} else if req["max_completion_tokens"] != tc.want || req["temperature"] != nil {
					t.Errorf("reasoning request=%v", req)
				}
				_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"pong"},"finish_reason":"stop"}]}`)
			}))
			defer server.Close()
			payload := map[string]any{
				"enabled":                          true,
				"provider":                         tc.provider,
				"api_key":                          key,
				"base_url":                         server.URL,
				"model":                            tc.model,
				"max_tokens":                       456,
				"issue_analysis_max_output_tokens": tc.override,
			}
			if tc.provider == "deepseek" {
				payload["provider_settings"] = map[string]any{"thinking.type": "disabled", "reasoning_effort": "max"}
			}
			aiSettingsRequest(t, gw, admin, payload, 200)
			resp, body := requestJSON(t, gw, http.MethodPost, "/api/ai/test", admin, nil)
			defer resp.Body.Close()
			var got map[string]any
			if resp.StatusCode != 200 || json.Unmarshal(body, &got) != nil || got["executed_from"] != "gateway" ||
				got["finish_reason"] != "stop" ||
				got["model"] != tc.model ||
				got["echo"] != "pong" ||
				got["provider_request_id"] != "request-123" ||
				got["latency_ms"] == nil {
				t.Fatalf("test response %d %s", resp.StatusCode, body)
			}
		})
	}
}

func TestAIConnectivityFailureLeavesSettingsActive(t *testing.T) {
	_, gw, _, admin, _, key := dynamicAITestApp(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow/v1/chat/completions" {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		http.Error(w, "sensitive provider error "+key, http.StatusUnauthorized)
	}))
	defer server.Close()
	for _, tc := range []struct{ path, kind string }{{"", "http_error"}, {"/slow", "total_timeout"}} {
		before := aiSettingsRequest(
			t,
			gw,
			admin,
			map[string]any{"enabled": true, "provider": "deepseek", "model": "m", "base_url": server.URL + tc.path,
				"api_key": key, "issue_analysis_total_timeout_seconds": 30},
			200,
		)
		// Use a shorter caller deadline to exercise a real timeout without waiting 30 seconds.
		app := fiber.New()
		app.Post("/api/ai/test", func(c fiber.Ctx) error {
			ctx, cancel := context.WithTimeout(c.Context(), 250*time.Millisecond)
			defer cancel()
			c.SetContext(ctx)
			return gw.aiTest(c)
		})
		resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/api/ai/test", nil))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var got map[string]any
		if resp.StatusCode != 502 || json.Unmarshal(body, &got) != nil ||
			got["error"] != "AI connectivity test failed" ||
			got["kind"] != tc.kind ||
			got["executed_from"] != "gateway" ||
			bytes.Contains(body, []byte(key)) ||
			bytes.Contains(body, []byte("sensitive")) {
			t.Fatalf("response %d %s", resp.StatusCode, body)
		}
		after := aiSettingsRequest(t, gw, admin, nil, 200)
		if after["enabled"] != true || after["revision"] != before["revision"] || after["has_api_key"] != true {
			t.Fatal(after)
		}
	}
}

func TestAIConnectivitySavedConnectTimeout(t *testing.T) {
	_, gw, _, admin, _, key := dynamicAITestApp(t)
	// Leave the TLS handshake pending. The saved one-second connect budget
	// expires before either the default three seconds or the total timeout.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	aiSettingsRequest(t, gw, admin, map[string]any{"enabled": true, "provider": "openai", "model": "m", "api_key": key,
		"base_url": "https://" + listener.Addr().String(), "issue_analysis_connect_timeout_seconds": 1}, 200)
	req := httptest.NewRequest(http.MethodPost, "/api/ai/test", nil)
	req.AddCookie(admin)
	resp, err := gw.App().Test(req, fiber.TestConfig{Timeout: 2500 * time.Millisecond, FailOnTimeout: true})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 502 || !bytes.Contains(body, []byte(`"kind":"connect_timeout"`)) {
		t.Fatalf("test %d %s", resp.StatusCode, body)
	}
}
