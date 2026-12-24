package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/issueai"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/gofiber/fiber/v3"
)

const (
	issueAIContextBudget = issueai.ContextBudget
	issueAIRateLimit     = issueai.ManualRateLimit
)

type (
	issueAIAnalysis = issueai.Analysis
	issueAIEvent    = issueai.Event
	contextSection  = ai.UntrustedSection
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
	AutomaticIssueAnalysisEnabled optionalValue[bool]  `json:"automatic_issue_analysis_enabled"`
	AutomaticDailyLimit           optionalValue[int64] `json:"automatic_daily_limit"`
}

type projectAIConfigResponse struct {
	ProjectID                     int       `json:"project_id"`
	AutomaticIssueAnalysisEnabled bool      `json:"automatic_issue_analysis_enabled"`
	AutomaticDailyLimit           int64     `json:"automatic_daily_limit"`
	UpdatedAt                     time.Time `json:"updated_at,omitzero"`
	UpdatedBy                     string    `json:"updated_by,omitempty"`
}

func sendProjectAIConfig(c fiber.Ctx, cfg meta.ProjectAIConfig) error {
	return c.JSON(projectAIConfigResponse{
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
	cfg, err := g.projectAIConfigs.GetProjectAIConfig(c.Context(), project.ID)
	if err != nil {
		return storeError(err)
	}
	if body.AutomaticIssueAnalysisEnabled.Set {
		cfg.AutomaticIssueAnalysisEnabled = body.AutomaticIssueAnalysisEnabled.Value
		audit.ChangedFields = append(audit.ChangedFields, "automatic_issue_analysis_enabled")
	}
	if body.AutomaticDailyLimit.Set {
		cfg.AutomaticDailyLimit = body.AutomaticDailyLimit.Value
		audit.ChangedFields = append(audit.ChangedFields, "automatic_daily_limit")
	}
	user, _ := c.Locals(userLocal).(meta.UserInfo)
	cfg.UpdatedBy = user.Username
	if cfg.UpdatedBy == "" {
		cfg.UpdatedBy = strconv.Itoa(user.ID)
	}
	cfg.UpdatedAt = g.now().UTC()
	saved, err := g.projectAIConfigs.UpsertProjectAIConfig(c.Context(), cfg)
	if err != nil {
		return storeError(err)
	}
	audit.Success = true
	return sendProjectAIConfig(c, saved)
}

func (g *Gateway) getIssueAIAnalysis(c fiber.Ctx) error {
	if !g.ensureIssues(c) {
		return nil
	}
	id, ok := pathID(c, "id")
	if !ok {
		return nil
	}
	row, err := g.issues.GetIssue(c.Context(), currentProject(c).ID, id)
	if err != nil {
		return apiError(c, err)
	}
	if row.AIAnalysisAt == nil || row.AIAnalysis == nil {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "AI analysis not found"})
	}
	g.auditIssueAI(c, id, true, false)
	return c.JSON(issueAIResponse(row, true))
}

func (g *Gateway) postIssueAIAnalysis(c fiber.Ctx) error {
	state, ok := g.assistantReady(c)
	if !ok || !g.ensureIssues(c) {
		return nil
	}
	id, ok := pathID(c, "id")
	if !ok {
		return nil
	}
	project := currentProject(c)
	refresh := c.Query("refresh") == "1"
	res, err := g.issueAI.AnalyzeManual(
		c.Context(),
		issueai.ClientSnapshot{Enabled: state.enabled, Client: state.client},
		project,
		id,
		refresh,
	)
	if err != nil {
		if errors.Is(err, issueai.ErrRateLimited) {
			return c.Status(http.StatusTooManyRequests).
				JSON(fiber.Map{"error": "Issue AI analysis rate limit exceeded"})
		}
		var contractErr *issueai.ContractError
		if errors.As(err, &contractErr) {
			return c.Status(http.StatusUnprocessableEntity).
				JSON(fiber.Map{"error": "AI output did not match the analysis contract", "raw_output": firstRunes(res.Raw, 500)})
		}
		if errors.Is(err, context.DeadlineExceeded) || ai.IsKind(err, ai.ErrorTimeout) {
			return c.Status(http.StatusGatewayTimeout).JSON(fiber.Map{"error": "AI issue analysis timed out"})
		}
		if errors.Is(err, context.Canceled) {
			return c.Status(http.StatusBadGateway).JSON(fiber.Map{"error": "AI issue analysis cancelled"})
		}
		if meta.IsNotFound(err) {
			return apiError(c, err)
		}
		return c.Status(http.StatusBadGateway).JSON(fiber.Map{"error": "AI issue analysis failed"})
	}
	g.auditIssueAI(c, id, res.Cached, refresh)
	return c.JSON(issueAIResponse(res.Issue, res.Cached))
}

func (g *Gateway) auditIssueAI(c fiber.Ctx, issueID int, cached, refresh bool) {
	user, _ := c.Locals(userLocal).(meta.UserInfo)
	project := currentProject(c)
	g.logger.Info(
		"issue AI analysis accessed",
		"user_id", user.ID,
		"username", user.Username,
		"project_id", project.ID,
		"project", project.Slug,
		"issue_id", issueID,
		"cached", cached,
		"refresh", refresh,
	)
}

func issueAIResponse(row meta.IssueView, cached bool) fiber.Map {
	response := fiber.Map{"cached": cached, "ai_analysis_at": row.AIAnalysisAt}
	for key, value := range row.AIAnalysis {
		response[key] = value
	}
	if row.AIAnalysisAt != nil && row.LastSeen.After(*row.AIAnalysisAt) {
		response["stale"] = true
	}
	return response
}

func parseIssueAIAnalysis(raw string) (issueAIAnalysis, error) {
	return issueai.ParseAnalysis(raw)
}

func fitContextSections(sections []contextSection, budget int) string {
	return issueai.FitContextSections(sections, budget)
}

func issueAIStacks(events []issueAIEvent) string {
	return issueai.FormatStacks(events)
}

func compactMetricResponse(body []byte, maxPoints int) any {
	return issueai.CompactMetricResponse(body, maxPoints)
}

func (g *Gateway) issueAILogs(ctx context.Context, project meta.ProjectInfo, traceID string, at time.Time) string {
	return g.issueAI.TraceLogs(ctx, project, traceID, at)
}

func (g *Gateway) issueAITrace(ctx context.Context, project meta.ProjectInfo, traceID string) string {
	return g.issueAI.TraceSummary(ctx, project, traceID)
}
