package gateway

import (
	"fmt"

	"github.com/eimsound/lazy-observe/internal/issueai"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/gofiber/fiber/v3"
)

// Only the public model configuration is common to the attempt and invocation.
// Prompts and messages are fetched separately from the list of outcomes.
func issueAIAttemptConfig(a meta.IssueAIAttempt) fiber.Map {
	return fiber.Map{
		"job_id": a.JobID, "seq": a.Seq, "started_at": a.StartedAt,
		"provider": a.Provider, "model": a.Model, "protocol": a.Protocol, "base_url": a.BaseURL,
		"thinking_config": a.ThinkingConfig, "model_params": a.ModelParams,
		"connect_timeout_seconds": a.ConnectTimeoutSeconds, "total_timeout_seconds": a.TotalTimeoutSeconds,
		"max_response_bytes": a.MaxResponseBytes,
	}
}

func issueAIAttemptJSON(a meta.IssueAIAttempt) fiber.Map {
	dto := issueAIAttemptConfig(a)
	dto["id"] = a.ID
	dto["status"] = a.Status
	dto["error_class"] = a.ErrorClass
	dto["error_message"] = a.ErrorMessage
	dto["http_status"] = a.HTTPStatus
	dto["response_content"] = a.ResponseContent
	dto["response_reasoning"] = a.ResponseReasoning
	dto["tool_calls"] = a.ToolCalls
	dto["raw_usage"] = a.RawUsage
	dto["input_tokens"] = a.InputTokens
	dto["output_tokens"] = a.OutputTokens
	dto["total_tokens"] = a.TotalTokens
	dto["reasoning_tokens"] = a.ReasoningTokens
	dto["cache_read_tokens"] = a.CacheReadTokens
	dto["cache_creation_tokens"] = a.CacheCreationTokens
	dto["provider_request_id"] = a.ProviderRequestID
	dto["finish_reason"] = a.FinishReason
	dto["parse_error"] = a.ParseError
	dto["finished_at"] = a.FinishedAt
	dto["next_retry_at"] = a.NextRetryAt
	return dto
}

func (g *Gateway) getIssueAIAttempts(c fiber.Ctx) error {
	job, ok := g.projectIssueAIJob(c)
	if !ok {
		return nil
	}
	attempts, err := g.issueAIJobs.ListIssueAIAttempts(c.Context(), job.ID)
	if err != nil {
		g.logger.Warn("read issue AI attempts failed", "job_id", job.ID, "error", err)
		return issueAIUnavailable(c)
	}
	items := make([]fiber.Map, len(attempts))
	for i, a := range attempts {
		items[i] = issueAIAttemptJSON(a)
	}
	return c.JSON(fiber.Map{"job_id": job.ID, "attempts": items})
}

func (g *Gateway) getIssueAIInvocation(c fiber.Ctx) error {
	seq, ok := pathID(c, "seq")
	if !ok {
		return nil
	}
	job, ok := g.projectIssueAIJob(c)
	if !ok {
		return nil
	}
	attempts, err := g.issueAIJobs.ListIssueAIAttempts(c.Context(), job.ID)
	if err != nil {
		g.logger.Warn("read issue AI invocation failed", "job_id", job.ID, "seq", seq, "error", err)
		return issueAIUnavailable(c)
	}
	for _, a := range attempts {
		if a.Seq == seq {
			dto := issueAIAttemptConfig(a)
			dto["attempt_id"] = a.ID
			dto["system_prompt"] = a.SystemPrompt
			dto["messages"] = a.Messages
			return c.JSON(dto)
		}
	}
	return apiError(c, &meta.NotFoundError{Label: "issue_ai_attempt"})
}

func (g *Gateway) getIssueAIContext(c fiber.Ctx) error {
	job, ok := g.projectIssueAIJob(c)
	if !ok {
		return nil
	}
	snapshot, found, err := g.issueAIJobs.GetIssueAIContextSnapshot(c.Context(), job.ID)
	if err != nil {
		g.logger.Warn("read issue AI context failed", "job_id", job.ID, "error", err)
		return issueAIUnavailable(c)
	}
	if !found {
		return apiError(c, &meta.NotFoundError{Label: "issue_ai_context_snapshot"})
	}
	manifest, err := issueai.ParseContextOmissionManifest(snapshot.OmissionManifest)
	if err == nil {
		err = issueai.ValidateContextOmissionManifest(manifest)
	}
	if err == nil && manifest.TotalBytes != snapshot.ContextBytes {
		err = fmt.Errorf("manifest total %d differs from snapshot size %d", manifest.TotalBytes, snapshot.ContextBytes)
	}
	if err != nil {
		g.logger.Warn("invalid issue AI omission manifest", "job_id", job.ID, "error", err)
		return issueAIUnavailable(c)
	}
	return c.JSON(fiber.Map{
		"job_id": job.ID, "digest": snapshot.Digest, "context_bytes": snapshot.ContextBytes,
		"context_text": snapshot.ContextText, "omission_manifest": manifest, "created_at": snapshot.CreatedAt,
	})
}
