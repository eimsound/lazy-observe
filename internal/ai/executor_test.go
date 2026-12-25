package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/eimsound/lazy-observe/internal/outbound"
)

func testExecutor() *Executor {
	return NewExecutor(ExecutorConfig{Outbound: outbound.Policy{AllowPrivate: true}, UserAgent: "executor-test"})
}

func TestExecutorRequests(t *testing.T) {
	const openAI = `{"choices":[{"message":{"content":"ok"}}]}`
	const ollama = `{"message":{"content":"ok"}}`
	const anthropic = `{"content":[{"type":"text","text":"ok"}]}`
	for _, tc := range []struct {
		protocol               Protocol
		model, base, path, key string
		limit                  *int
		sampling               bool
		extra                  map[string]any
		params                 string
		response               string
	}{
		{ProtocolOpenAICompatible, "deepseek-chat", "/v1/", "/v1/chat/completions", "abc", nil, true,
			map[string]any{"thinking": map[string]any{"type": "enabled"}, "reasoning_effort": "high"},
			`{"thinking":{"type":"enabled"},"reasoning_effort":"high","temperature":0,"top_p":0.9}`, openAI},
		{ProtocolOpenAICompatible, "gpt-4o", "", "/v1/chat/completions", "", new(2048), false, nil, `{"max_tokens":2048}`, openAI},
		{ProtocolOpenAICompatible, "openai/gpt-5.1", "/p/v1", "/p/v1/chat/completions", "abc", new(4096), true, nil, `{"max_completion_tokens":4096}`, openAI},
		{ProtocolAnthropic, "claude", "/v1", "/v1/messages", "abc", nil, true, map[string]any{"metadata": true},
			`{"system":"instructions","metadata":true,"max_tokens":16384,"temperature":0,"top_p":0.9}`, anthropic},
		{ProtocolAnthropic, "claude", "", "/v1/messages", "", new(2048), false, nil, `{"system":"instructions","max_tokens":2048}`, anthropic},
		{ProtocolOllama, "local", "/api/", "/api/chat", "", nil, false, nil, `{}`, ollama},
		{ProtocolOllama, "local", "", "/api/chat", "abc", new(1024), true, map[string]any{"think": true, "options": map[string]any{"seed": 7}},
			`{"think":true,"options":{"seed":7,"num_predict":1024,"temperature":0,"top_p":0.9}}`, ollama},
	} {
		t.Run(tc.model, func(t *testing.T) {
			var count atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count.Add(1)
				if r.Method != "POST" || r.URL.Path != tc.path || r.Header.Get("Content-Type") != "application/json" ||
					r.UserAgent() != "executor-test" {
					t.Errorf("unexpected request %v %v", r.URL, r.Header)
				}
				var auth, key, version string
				if tc.protocol == ProtocolAnthropic {
					key = tc.key
					version = "2023-06-01"
				} else if tc.key != "" {
					auth = "Bearer " + tc.key
				}
				if r.Header.Get("Authorization") != auth || r.Header.Get("x-api-key") != key ||
					r.Header.Get("anthropic-version") != version {
					t.Error("wrong auth or version")
				}
				var got, want map[string]any
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Error(err)
				}
				if err := json.Unmarshal([]byte(tc.params), &want); err != nil {
					t.Error(err)
				}
				messages := []any{map[string]any{"role": "user", "content": "question"}}
				if tc.protocol != ProtocolAnthropic {
					messages = append([]any{map[string]any{"role": "system", "content": "instructions"}}, messages...)
				}
				want["model"], want["messages"], want["stream"] = tc.model, messages, false
				if !reflect.DeepEqual(got, want) {
					t.Errorf("got %#v want %#v", got, want)
				}
				io.WriteString(w, tc.response)
			}))
			defer server.Close()
			s := testSpec(tc.protocol, " "+server.URL+tc.base+" ")
			s.Model, s.MaxOutputTokens, s.ProviderFields = " "+tc.model+" ", tc.limit, tc.extra
			if tc.sampling {
				s.Temperature = new(float64)
				s.TopP = new(0.9)
			}
			before, _ := json.Marshal(s)
			result, err := testExecutor().Execute(context.Background(), Invocation{Spec: s, APIKey: NewSecret(tc.key)})
			after, _ := json.Marshal(s)
			if err != nil || result.Content != "ok" || count.Load() != 1 || string(before) != string(after) {
				t.Fatalf("got %+v err %v count %d spec %s", result, err, count.Load(), after)
			}
		})
	}
}
