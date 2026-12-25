package issueai

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/issueai/agentapi"
	"github.com/eimsound/lazy-observe/internal/meta"
)

func TestPortClassification(t *testing.T) {
	for _, tc := range []struct {
		kind   ai.ExecuteErrorKind
		status int
		detail string
		class  string
		retry  bool
	}{
		{"network", 0, "", "network_error", true},
		{"connect_timeout", 0, "", "connect_timeout", true},
		{"total_timeout", 0, "", "total_timeout", true},
		{"malformed_response", 200, "", "malformed_response", true},
		{"canceled", 0, "", "canceled", true},
		{"response_too_large", 200, "", "response_too_large", false},
		{"outbound_blocked", 0, "", "outbound_blocked", false},
		{"invalid_invocation", 0, "", "configuration_error", false},
		{"http_error", 408, "", "http_timeout", true},
		{"http_error", 429, "", "rate_limited", true},
		{"http_error", 500, "", "provider_server_error", true},
		{"http_error", 599, "", "provider_server_error", true},
		{"http_error", 400, "INSUFFICIENT_SYSTEM_RESOURCE", "insufficient_system_resource", true},
		{"http_error", 401, "", "authentication_failed", false},
		{"http_error", 403, "", "authorization_failed", false},
		{"http_error", 404, "", "model_not_found", false},
		{"http_error", 400, "model_not_found", "model_not_found", false},
		{"http_error", 400, "context_length_exceeded", "context_too_large", false},
		{"http_error", 413, "Maximum Context Length", "context_too_large", false},
		{"http_error", 422, "prompt is too long", "context_too_large", false},
		{"http_error", 400, "too many tokens", "context_too_large", false},
		{"http_error", 400, "context window", "context_too_large", false},
		{"http_error", 400, "bad input", "configuration_error", false},
		{"http_error", 418, "", "configuration_error", false},
		{"http_error", 302, "", "provider_error", false},
	} {
		e := agentapi.ProviderError{Kind: tc.kind, HTTPStatus: tc.status, ProviderCode: tc.detail}
		got := classifyError(e, 1)
		if got.ErrorClass != tc.class || got.TerminalReason != tc.class {
			t.Fatalf("%+v: %+v", tc, got)
		}
		checkRetry(t, got, tc.retry)
	}
	for _, detail := range []string{"", "Insufficient_System_Resource"} {
		for _, ms := range []int64{-1, 0, 42, 300001, math.MaxInt64} {
			e := agentapi.ProviderError{Kind: "http_error", HTTPStatus: 429, BodyExcerpt: detail, RetryAfterMS: &ms}
			got := classifyError(e, 1)
			if detail != "" && got.ErrorClass != "insufficient_system_resource" {
				t.Fatal(got)
			}
			if ms > 0 {
				if got.RetryDelay != time.Duration(min(ms, 300000))*time.Millisecond {
					t.Fatal(got)
				}
			} else {
				checkRetry(t, got, true)
			}
		}
	}
	for _, tc := range []struct{ category, content, class string }{
		{"length", "", "output_truncated"}, {"content_filter", "", "content_filtered"},
		{"tool_calls", "", "unexpected_tool_call"}, {"stop", "bad", "output_contract_error"},
		{"stop", strings.Repeat("x", 8<<20+1), "response_too_large"},
	} {
		got := classifyResult(
			agentapi.ProviderResult{FinishReason: ai.FinishReason{Category: tc.category}, Content: tc.content},
			1,
		)
		if got.ErrorClass != tc.class {
			t.Fatalf("%s: %s", tc.class, got.ErrorClass)
		}
		checkRetry(t, got, tc.class == "output_contract_error")
	}
	for i, ceiling := range []time.Duration{
		5 * time.Second, 10 * time.Second, 20 * time.Second, 30 * time.Second, 30 * time.Second,
	} {
		got := classifyError(agentapi.ProviderError{Kind: "network"}, i+1)
		if got.RetryDelay < ceiling/2 || got.RetryDelay > ceiling {
			t.Fatal(i, got)
		}
	}
}

func checkRetry(t *testing.T, in meta.CompleteIssueAIAttemptInput, retry bool) {
	t.Helper()
	if retry {
		if in.Kind != meta.IssueAICompleteRetryableFailure || in.RetryDelay < 2500*time.Millisecond ||
			in.RetryDelay > 5*time.Second {
			t.Fatal(in)
		}
	} else if in.Kind != meta.IssueAICompleteTerminalFailure || in.RetryDelay != 0 {
		t.Fatal(in)
	}
}
