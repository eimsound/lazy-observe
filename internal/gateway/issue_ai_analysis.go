package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/issueai"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/gofiber/fiber/v3"
)

func (g *Gateway) HandleIssueChange(ctx context.Context, change errortrack.IssueChange) error {
	if g.alerts != nil {
		if err := g.alerts.HandleIssueChange(ctx, change); err != nil {
			return err
		}
	}
	if g.issueAIIntake != nil {
		return g.issueAIIntake.HandleIssueChange(ctx, change)
	}
	return nil
}

// HandleErrorEvents records one completed error Inbox batch into the durable
// error_rate_spike window with a single metadata write transaction.
func (g *Gateway) HandleErrorEvents(ctx context.Context, occurrences []errortrack.ErrorOccurrence) error {
	if g.alerts == nil {
		return nil
	}
	return g.alerts.RecordErrorEvents(ctx, occurrences)
}

type projectAIConfigWire struct {
	NotifyOnAutomaticAnalysis     optionalValue[bool]  `json:"notify_on_automatic_analysis"`
	AutomaticIssueAnalysisEnabled optionalValue[bool]  `json:"automatic_issue_analysis_enabled"`
	AutomaticDailyLimit           optionalValue[int64] `json:"automatic_daily_limit"`
}

type projectAIConfigResponse struct {
	NotifyOnAutomaticAnalysis     bool      `json:"notify_on_automatic_analysis"`
	ProjectID                     int       `json:"project_id"`
	AutomaticIssueAnalysisEnabled bool      `json:"automatic_issue_analysis_enabled"`
	AutomaticDailyLimit           int64     `json:"automatic_daily_limit"`
	UpdatedAt                     time.Time `json:"updated_at,omitzero"`
	UpdatedBy                     string    `json:"updated_by,omitempty"`
}

func sendProjectAIConfig(c fiber.Ctx, cfg meta.ProjectAIConfig) error {
	return c.JSON(projectAIConfigResponse{
		NotifyOnAutomaticAnalysis:     cfg.NotifyOnAutomaticAnalysis,
		ProjectID:                     cfg.ProjectID,
		AutomaticIssueAnalysisEnabled: cfg.AutomaticIssueAnalysisEnabled,
		AutomaticDailyLimit:           cfg.AutomaticDailyLimit,
		UpdatedAt:                     cfg.UpdatedAt,
		UpdatedBy:                     cfg.UpdatedBy,
	})
}

func projectAIConfigError(c fiber.Ctx, err error) error {
	if meta.IsNotFound(err) {
		return apiError(c, err)
	}
	return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "project AI configuration unavailable"})
}

func (g *Gateway) getProjectAIConfig(c fiber.Ctx) error {
	if g.projectAIConfigs == nil {
		return projectAIConfigError(c, nil)
	}
	cfg, err := g.projectAIConfigs.GetProjectAIConfig(c.Context(), currentProject(c).ID)
	if err != nil {
		return projectAIConfigError(c, err)
	}
	return sendProjectAIConfig(c, cfg)
}

func (g *Gateway) putProjectAIConfig(c fiber.Ctx) error {
	project := currentProject(c)
	audit := auditEvent{
		Action:      "project_ai_config.update",
		TargetType:  "project_ai_config",
		TargetID:    project.ID,
		ProjectID:   project.ID,
		ProjectSlug: project.Slug,
	}
	defer func() { g.auditManagement(c, audit) }()
	storeError := func(err error) error {
		audit.FailureReason = "unavailable"
		if meta.IsNotFound(err) {
			audit.FailureReason = "not_found"
		}
		return projectAIConfigError(c, err)
	}
	if g.projectAIConfigs == nil {
		return storeError(nil)
	}
	var body *projectAIConfigWire
	dec := json.NewDecoder(bytes.NewReader(requestBody(c)))
	dec.DisallowUnknownFields()
	if dec.Decode(&body) != nil || body == nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		audit.FailureReason = "invalid_input"
		return badRequest(c)
	}
	if limit := body.AutomaticDailyLimit; limit.Set &&
		(limit.Value < meta.MinProjectAIAutomaticDailyLimit || limit.Value > meta.MaxProjectAIAutomaticDailyLimit) {
		audit.FailureReason = "invalid_input"
		return badRequestMessage(c, "automatic_daily_limit must be between 1 and 10000")
	}
	cfg := meta.ProjectAIConfigPatch{ProjectID: project.ID}
	if body.NotifyOnAutomaticAnalysis.Set {
		cfg.NotifyOnAutomaticAnalysis = &body.NotifyOnAutomaticAnalysis.Value
		audit.ChangedFields = append(audit.ChangedFields, "notify_on_automatic_analysis")
	}
	if body.AutomaticIssueAnalysisEnabled.Set {
		cfg.AutomaticIssueAnalysisEnabled = &body.AutomaticIssueAnalysisEnabled.Value
		audit.ChangedFields = append(audit.ChangedFields, "automatic_issue_analysis_enabled")
	}
	if body.AutomaticDailyLimit.Set {
		cfg.AutomaticDailyLimit = &body.AutomaticDailyLimit.Value
		audit.ChangedFields = append(audit.ChangedFields, "automatic_daily_limit")
	}
	user, _ := c.Locals(userLocal).(meta.UserInfo)
	cfg.UpdatedBy = user.Username
	if cfg.UpdatedBy == "" {
		cfg.UpdatedBy = strconv.Itoa(user.ID)
	}
	cfg.UpdatedAt = g.now().UTC()
	saved, err := g.projectAIConfigs.PatchProjectAIConfig(c.Context(), cfg)
	if err != nil {
		return storeError(err)
	}
	audit.Success = true
	return sendProjectAIConfig(c, saved)
}

type issueAIJobDTO struct {
	ID                 int                    `json:"id"`
	ProjectID          int                    `json:"project_id"`
	IssueID            int                    `json:"issue_id"`
	Trigger            meta.IssueAIJobTrigger `json:"trigger"`
	RequestedBy        *string                `json:"requested_by,omitempty"`
	Status             meta.IssueAIJobStatus  `json:"status"`
	WaitingForAgent    bool                   `json:"waiting_for_agent"`
	TerminalReason     *string                `json:"terminal_reason,omitempty"`
	ContextCutoffAt    time.Time              `json:"context_cutoff_at"`
	MaxAttempts        int                    `json:"max_attempts"`
	ContextBudgetBytes int                    `json:"context_budget_bytes"`
	AttemptsUsed       int                    `json:"attempts_used"`
	PrepareFailures    int                    `json:"prepare_failures"`
	EligibleAt         time.Time              `json:"eligible_at"`
	CreatedAt          time.Time              `json:"created_at"`
	StartedAt          *time.Time             `json:"started_at,omitempty"`
	FinishedAt         *time.Time             `json:"finished_at,omitempty"`
	UpdatedAt          time.Time              `json:"updated_at"`
}

func (g *Gateway) issueAIJobJSON(ctx context.Context, job meta.IssueAIJob) (*issueAIJobDTO, error) {
	dto := &issueAIJobDTO{
		ID: job.ID, ProjectID: job.ProjectID, IssueID: job.IssueID,
		Trigger: job.Trigger, RequestedBy: job.RequestedBy, Status: job.Status, TerminalReason: job.TerminalReason,
		ContextCutoffAt: job.ContextCutoffAt, MaxAttempts: job.MaxAttempts, ContextBudgetBytes: job.ContextBudgetBytes,
		AttemptsUsed: job.AttemptsUsed, PrepareFailures: job.PrepareFailures, EligibleAt: job.EligibleAt,
		CreatedAt: job.CreatedAt, StartedAt: job.StartedAt, FinishedAt: job.FinishedAt, UpdatedAt: job.UpdatedAt,
	}
	if job.Status == meta.IssueAIJobStatusPending {
		waiting, err := g.issueAIJobs.IsIssueAIJobWaitingForAgent(ctx, job.ID)
		if err != nil {
			g.logger.Warn("read issue AI agent availability failed", "job_id", job.ID, "error", err)
			return dto, err
		}
		dto.WaitingForAgent = waiting
	}
	return dto, nil
}

func issueAIUnavailable(c fiber.Ctx) error {
	return c.Status(http.StatusServiceUnavailable).
		JSON(fiber.Map{"code": "service_unavailable", "error": "issue AI analysis unavailable"})
}

func (g *Gateway) projectIssueAIJob(c fiber.Ctx) (meta.IssueAIJob, bool) {
	id, ok := pathID(c, "job_id")
	if !ok {
		return meta.IssueAIJob{}, false
	}
	if g.issueAIJobs == nil {
		_ = issueAIUnavailable(c)
		return meta.IssueAIJob{}, false
	}
	job, err := g.issueAIJobs.GetIssueAIJob(c.Context(), id)
	if err != nil {
		if meta.IsNotFound(err) {
			_ = apiError(c, err)
		} else {
			g.logger.Warn("read issue AI job failed", "job_id", id, "error", err)
			_ = issueAIUnavailable(c)
		}
		return meta.IssueAIJob{}, false
	}
	if job.ProjectID != currentProject(c).ID {
		_ = apiError(c, &meta.NotFoundError{Label: "issue_ai_job"})
		return meta.IssueAIJob{}, false
	}
	return job, true
}

func (g *Gateway) getIssueAIJob(c fiber.Ctx) error {
	job, ok := g.projectIssueAIJob(c)
	if !ok {
		return nil
	}
	dto, err := g.issueAIJobJSON(c.Context(), job)
	if err != nil {
		return issueAIUnavailable(c)
	}
	return c.JSON(dto)
}

// Issue detail can still show the active job if the liveness query failed.
func (g *Gateway) activeIssueAIJob(c fiber.Ctx, id int) (*issueAIJobDTO, error) {
	dto, err := g.readActiveIssueAIJob(c, id)
	if dto != nil {
		return dto, nil
	}
	return nil, err
}

func (g *Gateway) readActiveIssueAIJob(c fiber.Ctx, id int) (*issueAIJobDTO, error) {
	projectID := currentProject(c).ID
	job, found, err := g.issueAIJobs.GetActiveIssueAIJob(c.Context(), projectID, id)
	if err != nil {
		g.logger.Warn("read active issue AI job failed", "project_id", projectID, "issue_id", id, "error", err)
		return nil, err
	}
	if !found {
		return nil, nil
	}
	return g.issueAIJobJSON(c.Context(), job)
}

type issueAIAnalysisPayload struct {
	issueai.Analysis
	AIAnalysisAt time.Time `json:"ai_analysis_at"`
	Stale        bool      `json:"stale"`
	JobID        *int      `json:"job_id,omitempty"`
}

func (g *Gateway) getIssueAIAnalysis(c fiber.Ctx) error {
	if !g.ensureIssues(c) {
		return nil
	}
	id, ok := pathID(c, "id")
	if !ok {
		return nil
	}
	projectID := currentProject(c).ID
	row, err := g.issues.GetIssue(c.Context(), projectID, id)
	if err != nil {
		if meta.IsNotFound(err) {
			return apiError(c, err)
		}
		g.logger.Warn("read issue for AI analysis failed", "project_id", projectID, "issue_id", id, "error", err)
		return issueAIUnavailable(c)
	}
	if g.issueAIJobs == nil {
		return issueAIUnavailable(c)
	}
	active, err := g.readActiveIssueAIJob(c, id)
	if err != nil {
		return issueAIUnavailable(c)
	}
	var analysis *issueAIAnalysisPayload
	if row.AIAnalysisAt != nil && row.AIAnalysis != nil {
		analysis = &issueAIAnalysisPayload{
			AIAnalysisAt: *row.AIAnalysisAt,
			Stale:        row.LastSeen.After(*row.AIAnalysisAt),
			JobID:        row.AIAnalysisJobID,
		}
		data, err := json.Marshal(row.AIAnalysis)
		if err != nil || json.Unmarshal(data, &analysis.Analysis) != nil {
			g.logger.Warn("invalid stored issue AI analysis", "issue_id", id)
			return issueAIUnavailable(c)
		}
		if analysis.ProbableCauses == nil {
			analysis.ProbableCauses = []issueai.Cause{}
		}
		if analysis.SuggestedActions == nil {
			analysis.SuggestedActions = []string{}
		}
	}
	return c.JSON(fiber.Map{"analysis": analysis, "active_job": active})
}

func (g *Gateway) postIssueAIAnalysis(c fiber.Ctx) error {
	project := currentProject(c)
	audit := auditEvent{
		Action:      "issue_ai_analysis.request",
		TargetType:  "issue",
		ProjectID:   project.ID,
		ProjectSlug: project.Slug,
	}
	defer func() { g.auditManagement(c, audit) }()
	id, ok := pathID(c, "id")
	if !ok {
		audit.FailureReason = "invalid_input"
		return nil
	}
	audit.TargetID = id
	raw := c.Get("Idempotency-Key")
	key := strings.TrimSpace(raw)
	if key == "" {
		audit.FailureReason = "missing_idempotency_key"
		return c.Status(http.StatusBadRequest).
			JSON(fiber.Map{"code": "idempotency_key_required", "error": "Idempotency-Key header is required"})
	}
	if len(key) > meta.IssueAIMaxIdempotencyKeyBytes || !utf8.ValidString(key) ||
		strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		audit.FailureReason = "invalid_idempotency_key"
		return c.Status(http.StatusBadRequest).
			JSON(fiber.Map{"code": "invalid_idempotency_key", "error": "invalid Idempotency-Key header"})
	}
	if g.issueAIJobs == nil {
		audit.FailureReason = "unavailable"
		return issueAIUnavailable(c)
	}
	user, _ := c.Locals(userLocal).(meta.UserInfo)
	actor := user.Username
	if actor == "" {
		actor = strconv.Itoa(user.ID)
	}
	actorKey := "actor:" + actor
	if user.ID > 0 {
		actorKey = "user:" + strconv.Itoa(user.ID)
	}
	decision := g.issueAIManualActorLimit.Allow(actorKey)
	if decision.Allowed {
		decision = g.issueAIManualProjectLimit.Allow("project:" + strconv.Itoa(project.ID))
	}
	if !decision.Allowed {
		audit.FailureReason = "rate_limited"
		c.Set("Retry-After", strconv.Itoa(int(decision.RetryAfter/time.Second)))
		return c.Status(http.StatusTooManyRequests).
			JSON(fiber.Map{"code": "rate_limited", "error": "Issue AI analysis rate limit exceeded"})
	}
	input := meta.CreateManualIssueAIJobInput{ProjectID: project.ID, IssueID: id, Actor: actor, IdempotencyKey: key}
	res, err := g.createManualIssueAIJob(c.Context(), input)
	switch {
	case errors.Is(err, meta.ErrIssueAIIdempotencyKeyConflict):
		audit.FailureReason = "idempotency_key_conflict"
		return c.Status(http.StatusConflict).
			JSON(fiber.Map{"code": "idempotency_key_conflict", "error": "Idempotency-Key was already used for a different issue"})
	case errors.Is(err, meta.ErrIssueAIInvalidInput), errors.Is(err, meta.ErrIssueAIInvalidText):
		audit.FailureReason = "invalid_input"
		return badRequest(c)
	case meta.IsNotFound(err):
		audit.FailureReason = "not_found"
		return apiError(c, err)
	case err != nil:
		audit.FailureReason = "unavailable"
		g.logger.Warn("create manual issue AI job failed", "project_id", project.ID, "issue_id", id, "error", err)
		return issueAIUnavailable(c)
	}
	switch res.Outcome {
	case meta.IssueAICreateOutcomeDisabled:
		audit.FailureReason = "ai_disabled"
		return c.Status(http.StatusConflict).
			JSON(fiber.Map{"code": "ai_disabled", "error": "AI integration is disabled"})
	case meta.IssueAICreateOutcomeCreated:
		g.wakeIssueAIRuntime()
	case meta.IssueAICreateOutcomeCoalesced, meta.IssueAICreateOutcomeIdempotentReplay:
	default:
		audit.FailureReason = "unavailable"
		g.logger.Warn("unexpected manual issue AI outcome", "outcome", res.Outcome)
		return issueAIUnavailable(c)
	}
	c.Set("Location", "/api/issue-ai/jobs/"+strconv.Itoa(res.Job.ID))
	audit.Success = true
	return c.Status(http.StatusAccepted).
		JSON(fiber.Map{"job_id": res.Job.ID, "status": res.Job.Status, "coalesced": res.Coalesced})
}

func (g *Gateway) createManualIssueAIJob(
	ctx context.Context,
	input meta.CreateManualIssueAIJobInput,
) (meta.CreateIssueAIJobResult, error) {
	for retries := 0; ; retries++ {
		if err := ctx.Err(); err != nil {
			return meta.CreateIssueAIJobResult{}, err
		}
		res, err := g.issueAIJobs.CreateManualIssueAIJob(ctx, input)
		if retries >= 3 || !errors.Is(err, meta.ErrIssueAIRetryableDeadlock) {
			return res, err
		}
		select {
		case <-ctx.Done():
			return meta.CreateIssueAIJobResult{}, ctx.Err()
		case <-time.After(10 * time.Millisecond << retries):
		}
	}
}
