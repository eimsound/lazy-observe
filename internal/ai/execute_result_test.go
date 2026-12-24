package ai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func executeFixture(
	t *testing.T,
	inv Invocation,
	status int,
	headers map[string]string,
	body string,
) (ExecuteResult, error) {
	t.Helper()
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count.Add(1)
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	defer server.Close()
	inv.Spec.BaseURL = server.URL
	result, err := testExecutor().Execute(t.Context(), inv)
	if count.Load() != 1 {
		t.Fatalf("sent %d requests", count.Load())
	}
	return result, err
}

func TestExecutorResults(t *testing.T) {
	const openUsage = `{ "prompt_tokens": 7, "completion_tokens": 9, "total_tokens":16, "unknown": 2.00,
 "completion_tokens_details":{"reasoning_tokens":4},"prompt_tokens_details":{"cached_tokens":0} }`
	const anthropicUsage = `{ "input_tokens":8,"cache_read_input_tokens":3, "cache_creation_input_tokens":2 }`
	for _, tc := range []struct {
		name   string
		p      Protocol
		header string
		body   string
		want   ExecuteResult
	}{
		{"openai", ProtocolOpenAICompatible, "X-Request-Id",
			`{"id":"ignored","model":"m","choices":[{"message":{"content":"not JSON","reasoning_content":"first","reasoning":"ignored",
    "tool_calls":[{"id":"a","type":"function","function":{"name":"fn","arguments":"{\"a\":1}"}}]},"finish_reason":"tool_calls"}],"usage":` + openUsage + `}`,
			ExecuteResult{Content: "not JSON", Model: "m", Reasoning: "first", ToolCalls: []ToolCall{{"a", "function", "fn", `{"a":1}`}},
				FinishReason: FinishReason{"tool_calls", "tool_calls"}, RawUsage: openUsage,
				Usage: NormalizedUsage{new(int64(7)), new(int64(9)), new(int64(16)), new(int64(4)), new(int64), nil}}},
		{"deepseek", ProtocolOpenAICompatible, "",
			`{"id":"request","choices":[{"message":{"reasoning":"fallback"},"finish_reason":"length"}],"usage":{"prompt_cache_hit_tokens":2}}`,
			ExecuteResult{Reasoning: "fallback", FinishReason: FinishReason{"length", "length"}, RawUsage: `{"prompt_cache_hit_tokens":2}`,
				Usage: NormalizedUsage{CacheReadTokens: new(int64(2))}}},
		{"filtered", ProtocolOpenAICompatible, "Request-Id",
			`{"choices":[{"message":{"content":null},"finish_reason":"content_filter"}],"usage":null}`,
			ExecuteResult{FinishReason: FinishReason{"content_filter", "content_filter"}}},
		{"anthropic", ProtocolAnthropic, "Anthropic-Request-Id",
			`{"model":"m","content":[{"type":"thinking","thinking":"a"},{"type":"text","text":"b"},{"type":"thinking","thinking":"c"},
   {"type":"text","text":"d"},{"type":"tool_use","id":"a","name":"fn","input":{ "k": 1 }}],"stop_reason":"tool_use","usage":` + anthropicUsage + `}`,
			ExecuteResult{Model: "m", Content: "bd", Reasoning: "ac", ToolCalls: []ToolCall{{"a", "tool_use", "fn", `{ "k": 1 }`}},
				FinishReason: FinishReason{"tool_calls", "tool_use"}, RawUsage: anthropicUsage,
				Usage: NormalizedUsage{InputTokens: new(int64(8)), CacheReadTokens: new(int64(3)), CacheCreationTokens: new(int64(2))}}},
		{"anthropic end", ProtocolAnthropic, "", `{"id":"request","content":[{"type":"text","text":"x"}],"stop_reason":"end_turn"}`,
			ExecuteResult{Content: "x", FinishReason: FinishReason{"stop", "end_turn"}}},
		{"ollama", ProtocolOllama, "Request-Id",
			`{"message":{"content":"a","thinking":"b","tool_calls":[{"function":{"name":"fn","arguments":{"x":1}}}]},"done_reason":"stop","prompt_eval_count":4,"eval_count":0}`,
			ExecuteResult{Content: "a", Reasoning: "b", ToolCalls: []ToolCall{{"", "", "fn", `{"x":1}`}}, FinishReason: FinishReason{"stop", "stop"},
				RawUsage: `{"prompt_eval_count":4,"eval_count":0}`, Usage: NormalizedUsage{InputTokens: new(int64(4)), OutputTokens: new(int64)}}},
		{"unknown", ProtocolOllama, "", `{"message":{"content":"a"},"id":"request","done_reason":"custom"}`,
			ExecuteResult{Content: "a", FinishReason: FinishReason{"unknown", "custom"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{}
			if tc.header != "" {
				headers[tc.header] = "request"
			}
			got, err := executeFixture(t, Invocation{Spec: testSpec(tc.p, "")}, 201, headers, tc.body)
			tc.want.HTTPStatus, tc.want.ProviderRequestID = 201, "request"
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v (%v) want %+v", got, err, tc.want)
			}
		})
	}
}

const fixtureKey = `private-value +/&"\;<>|`

func keyForms() []string {
	return []string{
		fixtureKey,
		"private-value%20+%2F&%22%5C%3B%3C%3E%7C",
		"private-value+%2B%2F%26%22%5C%3B%3C%3E%7C",
		`private-value +/\u0026\"\\;\u003c\u003e|`,
	}
}

func TestExecutorMasksValues(t *testing.T) {
	inv := Invocation{Spec: testSpec(ProtocolOpenAICompatible, ""), APIKey: NewSecret(fixtureKey)}
	for _, form := range keyForms() {
		encoded, _ := json.Marshal(form)
		body := strings.ReplaceAll(
			`{"id":KEY,"model":KEY,"choices":[{"message":{"content":KEY,"reasoning":KEY,"tool_calls":[
   {"id":KEY,"type":KEY,"function":{"name":KEY,"arguments":KEY}}]},"finish_reason":KEY}],"usage":{"meta":KEY}}`,
			"KEY",
			string(encoded),
		)
		result, err := executeFixture(t, inv, 200, nil, body)
		if err != nil {
			t.Fatal(err)
		}
		call := result.ToolCalls[0]
		for _, field := range []string{result.ProviderRequestID, result.Model, result.Content, result.Reasoning, result.FinishReason.Raw, call.ID, call.Type, call.Name, call.Arguments} {
			if field != "[REDACTED]" {
				t.Errorf("unmasked %q", field)
			}
		}
		if result.RawUsage != `{"meta":"[REDACTED]"}` {
			t.Errorf("raw usage: %s", result.RawUsage)
		}
	}
}

func TestExecutorEscapedKey(t *testing.T) {
	inv := Invocation{Spec: testSpec(ProtocolOpenAICompatible, ""), APIKey: NewSecret(fixtureKey)}
	for _, literal := range []string{
		`private-value +/&\"\\;<>|`,
		`private-value +\/&\"\\;<>|`,
		`private-value +/\u0026\"\\;\u003c\u003e|`,
		`private-value +\/\u0026\"\\;\u003c\u003e|`,
	} {
		usage := `{"echo":"` + literal + `","prompt_tokens":[]}`
		body := `{"choices":[{"message":{"content":"ok"}}],"usage":` + usage + "}"
		got, err := executeFixture(t, inv, 200, nil, body)
		if err != nil || got.RawUsage != `{"echo":"[REDACTED]","prompt_tokens":[]}` {
			t.Errorf("escaped key in raw usage for %q, err %v", literal, err)
		}
		_, err = executeFixture(t, inv, 401, nil, usage)
		if executionFailure(t, err, ExecuteErrorHTTPError).BodyExcerpt != `{"echo":"[REDACTED]","prompt_tokens":[]}` {
			t.Errorf("escaped key in excerpt for %q", literal)
		}
	}
}

func TestExecutorOptionalDiagnostics(t *testing.T) {
	const answer = `{"choices":[{"message":{"content":"paid answer"}}],"usage":`
	for _, tc := range []struct {
		usage string
		want  NormalizedUsage
	}{
		{`{"prompt_tokens":7.0}`, NormalizedUsage{InputTokens: new(int64(7))}},
		{`{"prompt_tokens":1e3}`, NormalizedUsage{InputTokens: new(int64(1000))}},
		{`{"prompt_tokens":9223372036854775807.0}`, NormalizedUsage{InputTokens: new(int64(9223372036854775807))}},
		{`{"prompt_tokens":90071992547409930e-1}`, NormalizedUsage{InputTokens: new(int64(9007199254740993))}},
		{`{"prompt_tokens":-3}`, NormalizedUsage{}},
		{`{"prompt_tokens":"7"}`, NormalizedUsage{}},
		{`{"prompt_tokens":9223372036854775808}`, NormalizedUsage{}},
		{`{"prompt_tokens":1e99999999999}`, NormalizedUsage{}},
		{`{"prompt_tokens":9007199254740993.01,"completion_tokens":3}`, NormalizedUsage{OutputTokens: new(int64(3))}},
		{`{"prompt_tokens_details":[],"completion_tokens_details":[],"total_tokens":4}`, NormalizedUsage{TotalTokens: new(int64(4))}},
		{`{"prompt_tokens_details":{"cached_tokens":-1},"completion_tokens_details":{"reasoning_tokens":false}}`, NormalizedUsage{}},
		{`[]`, NormalizedUsage{}},
	} {
		got, err := executeFixture(
			t,
			Invocation{Spec: testSpec(ProtocolOpenAICompatible, "")},
			200,
			nil,
			answer+tc.usage+"}",
		)
		if err != nil || got.Content != "paid answer" || got.RawUsage != tc.usage ||
			!reflect.DeepEqual(got.Usage, tc.want) {
			t.Errorf("%s: got %+v, err %v", tc.usage, got, err)
		}
	}
	for _, tc := range []struct {
		p         Protocol
		body, raw string
		want      NormalizedUsage
	}{
		{ProtocolOpenAICompatible, `{"id":42,"choices":[{"message":{"content":"paid answer"}}]}`, "", NormalizedUsage{}},
		{ProtocolOpenAICompatible, `{"model":[],"choices":[{"message":{"content":"paid answer","reasoning_content":{},"reasoning":7}}]}`, "", NormalizedUsage{}},
		{ProtocolAnthropic, `{"content":[{"type":"text","text":"paid answer"}],"usage":{"input_tokens":1.0}}`,
			`{"input_tokens":1.0}`, NormalizedUsage{InputTokens: new(int64(1))}},
		{ProtocolAnthropic, `{"id":12,"model":false,"content":[{"type":"thinking","thinking":[]},{"type":"text","text":"paid answer"}]}`, "", NormalizedUsage{}},
		{ProtocolOllama, `{"message":{"content":"paid answer"},"eval_count":3.0}`, `{"eval_count":3.0}`, NormalizedUsage{OutputTokens: new(int64(3))}},
		{ProtocolOllama, `{"id":1,"model":{},"message":{"content":"paid answer","thinking":7},"prompt_eval_count":-1,"eval_count":"3"}`,
			`{"prompt_eval_count":-1,"eval_count":"3"}`, NormalizedUsage{}},
	} {
		got, err := executeFixture(t, Invocation{Spec: testSpec(tc.p, "")}, 200, nil, tc.body)
		if err != nil || got.Content != "paid answer" || got.RawUsage != tc.raw ||
			!reflect.DeepEqual(got.Usage, tc.want) ||
			got.ProviderRequestID != "" ||
			got.Model != "" ||
			got.Reasoning != "" {
			t.Errorf("%s: got %+v, err %v", tc.body, got, err)
		}
	}
}
