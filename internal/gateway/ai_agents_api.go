package gateway

import (
	"context"
	"errors"
	"strconv"
	"unicode/utf8"

	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/gofiber/fiber/v3"
)

type AIAgentAdminStore interface {
	CreateAIAgentToken(context.Context, string, string) (meta.AIAgentTokenInfo, string, error)
	ListAIAgentTokens(context.Context) ([]meta.AIAgentTokenInfo, error)
	RevokeAIAgentTokenByID(context.Context, int) error
	ListAIAgents(context.Context) ([]meta.AIAgentInfo, error)
}

func (g *Gateway) requireAIAgentAdminStore(c fiber.Ctx) error {
	c.Set("Cache-Control", "no-store")
	if g.aiAgentAdmin == nil {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "AI agent management is unavailable"})
	}
	return c.Next()
}

func (g *Gateway) listAIAgentTokens(c fiber.Ctx) error {
	tokens, err := g.aiAgentAdmin.ListAIAgentTokens(c.Context())
	if err != nil {
		return apiError(c, err)
	}
	return c.JSON(tokens)
}

func (g *Gateway) createAIAgentToken(c fiber.Ctx) error {
	audit := auditEvent{Action: "ai_agent_token.create", TargetType: "ai_agent_token"}
	defer func() { g.auditManagement(c, audit) }()

	var body struct {
		Name string `json:"name"`
	}
	raw := requestBody(c)
	if !utf8.Valid(raw) || decodeStrictJSON(raw, &body) != nil {
		audit.FailureReason = "invalid_input"
		return badRequest(c)
	}
	user, _ := c.Locals(userLocal).(meta.UserInfo)
	actor := user.Username
	if actor == "" {
		actor = strconv.Itoa(user.ID)
	}
	info, value, err := g.aiAgentAdmin.CreateAIAgentToken(c.Context(), body.Name, actor)
	if errors.Is(err, meta.ErrIssueAIInvalidInput) {
		audit.FailureReason = "invalid_input"
		return badRequest(c)
	}
	if err != nil {
		audit.FailureReason = "internal_error"
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
	}
	audit.TargetID = info.ID
	audit.Success = true
	return c.Status(fiber.StatusCreated).JSON(struct {
		meta.AIAgentTokenInfo
		Value string `json:"value"`
	}{info, value})
}

func (g *Gateway) revokeAIAgentToken(c fiber.Ctx) error {
	audit := auditEvent{Action: "ai_agent_token.revoke", TargetType: "ai_agent_token"}
	defer func() { g.auditManagement(c, audit) }()

	id, ok := parsePositiveInt(c.Params("tokenID"))
	if !ok {
		// A caller may have pasted the secret instead of its ID. Audit the route template.
		c.Path(c.Route().Path)
		audit.FailureReason = "invalid_target_id"
		return badRequest(c)
	}
	audit.TargetID = id
	err := g.aiAgentAdmin.RevokeAIAgentTokenByID(c.Context(), id)
	if meta.IsNotFound(err) {
		audit.FailureReason = "not_found"
		return apiError(c, err)
	}
	if err != nil {
		audit.FailureReason = "internal_error"
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
	}
	g.notifyAuthInvalidation(c.Context())
	audit.Success = true
	return c.SendStatus(fiber.StatusNoContent)
}

func (g *Gateway) listAIAgents(c fiber.Ctx) error {
	agents, err := g.aiAgentAdmin.ListAIAgents(c.Context())
	if err != nil {
		return apiError(c, err)
	}
	return c.JSON(agents)
}
