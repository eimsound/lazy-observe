package issueai

import (
	"encoding/json"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/issueai/agentapi"
	"github.com/eimsound/lazy-observe/internal/meta"
)

func equalJitter(initial time.Duration, n int) time.Duration {
	ceiling := initial
	for ; n > 1 && ceiling < 30*time.Second; n-- {
		ceiling = min(2*ceiling, 30*time.Second)
	}
	return ceiling/2 + rand.N(ceiling/2+1)
}

func infrastructureBackoff(n int) time.Duration { return equalJitter(time.Second, n) }

func classifyError(raw agentapi.ProviderError, n int) meta.CompleteIssueAIAttemptInput {
	e := cleanError(raw)
	class, retry := errorClass(e)
	in := meta.CompleteIssueAIAttemptInput{
		Kind: meta.IssueAICompleteTerminalFailure, ErrorClass: class, TerminalReason: class,
		HTTPStatus: httpStatus(e.HTTPStatus), ProviderRequestID: &e.ProviderRequestID,
		ErrorMessage: errorSummary(firstNonempty(e.Message, e.ProviderMessage, e.BodyExcerpt, class)),
	}
	if retry {
		in.Kind = meta.IssueAICompleteRetryableFailure
		in.RetryDelay = equalJitter(5*time.Second, n)
		if e.Kind == ai.ExecuteErrorHTTPError && e.HTTPStatus == 429 && e.RetryAfterMS != nil && *e.RetryAfterMS > 0 {
			in.RetryDelay = time.Duration(min(*e.RetryAfterMS, (5*time.Minute).Milliseconds())) * time.Millisecond
		}
	}
	return in
}

func firstNonempty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func errorClass(e agentapi.ProviderError) (string, bool) {
	switch e.Kind {
	case ai.ExecuteErrorNetwork:
		return "network_error", true
	case ai.ExecuteErrorConnectTimeout,
		ai.ExecuteErrorTotalTimeout,
		ai.ExecuteErrorMalformedResponse,
		ai.ExecuteErrorCanceled:
		return string(e.Kind), true
	case ai.ExecuteErrorResponseTooLarge, ai.ExecuteErrorOutboundBlocked:
		return string(e.Kind), false
	case ai.ExecuteErrorInvalidInvocation:
		return "configuration_error", false
	case ai.ExecuteErrorHTTPError:
		return httpErrorClass(e)
	default:
		return "provider_error", false
	}
}

func httpErrorClass(e agentapi.ProviderError) (string, bool) {
	code := strings.ToLower(e.ProviderCode + "\n" + e.ProviderType)
	details := code + "\n" + strings.ToLower(e.ProviderMessage)
	const insufficient = "insufficient_system_resource"
	if strings.Contains(details, insufficient) || strings.Contains(strings.ToLower(e.BodyExcerpt), insufficient) {
		return insufficient, true
	}
	switch e.HTTPStatus {
	case 408:
		return "http_timeout", true
	case 429:
		return "rate_limited", true
	case 401:
		return "authentication_failed", false
	case 403:
		return "authorization_failed", false
	case 404:
		return "model_not_found", false
	case 400, 413, 422:
		for _, hint := range []string{"context_length_exceeded", "maximum context length", "prompt is too long", "too many tokens", "context window"} {
			if strings.Contains(details, hint) {
				return "context_too_large", false
			}
		}
		if e.HTTPStatus == 400 && strings.Contains(code, "model_not_found") {
			return "model_not_found", false
		}
	}
	if e.HTTPStatus >= 500 && e.HTTPStatus <= 599 {
		return "provider_server_error", true
	}
	if e.HTTPStatus >= 400 && e.HTTPStatus <= 499 {
		return "configuration_error", false
	}
	return "provider_error", false
}

func classifyResult(raw agentapi.ProviderResult, n int) meta.CompleteIssueAIAttemptInput {
	if int64(len(raw.Content)) > agentapi.DefaultMaxResponseBytes {
		return meta.CompleteIssueAIAttemptInput{
			Kind:              meta.IssueAICompleteTerminalFailure,
			ErrorClass:        "response_too_large",
			TerminalReason:    "response_too_large",
			HTTPStatus:        httpStatus(raw.HTTPStatus),
			ProviderRequestID: new(cleanText(raw.ProviderRequestID)),
		}
	}
	r := cleanResult(raw)
	u := r.Usage
	in := meta.CompleteIssueAIAttemptInput{
		Kind:                meta.IssueAICompleteTerminalFailure,
		HTTPStatus:          httpStatus(r.HTTPStatus),
		ResponseContent:     &r.Content,
		ResponseReasoning:   &r.Reasoning,
		RawUsage:            &r.RawUsage,
		InputTokens:         u.InputTokens,
		OutputTokens:        u.OutputTokens,
		TotalTokens:         u.TotalTokens,
		ReasoningTokens:     u.ReasoningTokens,
		CacheReadTokens:     u.CacheReadTokens,
		CacheCreationTokens: u.CacheCreationTokens,
		ProviderRequestID:   &r.ProviderRequestID,
		FinishReason:        new(firstNonempty(r.FinishReason.Raw, r.FinishReason.Category)),
	}
	// Some providers signal an interrupted generation in an HTTP 200 response.
	// Its partial content is not evidence of a schema violation.
	switch reason := strings.ToLower(strings.TrimSpace(r.FinishReason.Raw)); reason {
	case "insufficient_system_resource", "aborted":
		if reason == "aborted" {
			reason = "provider_aborted"
		}
		in.Kind = meta.IssueAICompleteRetryableFailure
		in.ErrorClass, in.TerminalReason = reason, reason
		in.RetryDelay = equalJitter(5*time.Second, n)
		return in
	}
	switch {
	case len(r.ToolCalls) > 0 || r.FinishReason.Category == "tool_calls":
		in.ErrorClass = "unexpected_tool_call"
		if len(r.ToolCalls) > 0 {
			in.ToolCalls, _ = json.Marshal(r.ToolCalls)
		}
	case r.FinishReason.Category == "length":
		in.ErrorClass = "output_truncated"
	case r.FinishReason.Category == "content_filter":
		in.ErrorClass = "content_filtered"
	default:
		analysis, err := ParseAnalysis(r.Content)
		if err == nil {
			// Escaped NULs are decoded only during parsing. Validate the cleaned
			// strings again so an all-NUL required field cannot be published.
			analysis.Summary = cleanText(analysis.Summary)
			for i, c := range analysis.ProbableCauses {
				analysis.ProbableCauses[i].Cause = cleanText(c.Cause)
				analysis.ProbableCauses[i].Evidence = cleanText(c.Evidence)
			}
			for i, a := range analysis.SuggestedActions {
				analysis.SuggestedActions[i] = cleanText(a)
			}
			analysis, err = ValidateAnalysis(analysis)
		}
		if err == nil {
			in.Kind = meta.IssueAICompleteSuccess
			in.Projection, _ = json.Marshal(analysis)
			return in
		}
		in.Kind = meta.IssueAICompleteRetryableFailure
		in.ErrorClass = "output_contract_error"
		in.RetryDelay = equalJitter(5*time.Second, n)
		in.ParseError = new(cleanText(err.Error()))
		in.ErrorMessage = errorSummary(*in.ParseError)
	}
	in.TerminalReason = in.ErrorClass
	return in
}
