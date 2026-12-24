package gateway

import (
	"context"
	"errors"

	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/gofiber/fiber/v3"
)

type AIAgentTokenAuthStore interface {
	AuthenticateAIAgentToken(context.Context, string) (meta.AIAgentTokenInfo, error)
}

// AgentAuthenticator checks the database on every request so revocation is
// immediate across replicas, even when no invalidation bus is configured.
type AgentAuthenticator struct {
	store AIAgentTokenAuthStore
}

func newAgentAuthenticator(store AIAgentTokenAuthStore) *AgentAuthenticator {
	return &AgentAuthenticator{store: store}
}

const agentTokenLocal = "ai_agent_token"

func currentAgentToken(c fiber.Ctx) (meta.AIAgentTokenInfo, bool) {
	info, ok := c.Locals(agentTokenLocal).(meta.AIAgentTokenInfo)
	return info, ok
}

func (a *AgentAuthenticator) Middleware(c fiber.Ctx) error {
	c.Set("Cache-Control", "no-store")
	cred := classifyBearer(c)
	switch cred.kind {
	case bearerProjectToken, bearerUploadToken, bearerUserToken:
		return agentTokenRequired(c)
	case bearerAgentToken:
		if a.store != nil {
			ctx, cancel := context.WithTimeout(c.Context(), defaultAuthLookupTimeout)
			info, err := a.store.AuthenticateAIAgentToken(ctx, cred.token)
			cancel()
			if err == nil {
				c.Locals(agentTokenLocal, info)
				return c.Next()
			}
			if !errors.Is(err, meta.ErrInvalidAIAgentToken) && !meta.IsNotFound(err) {
				return c.Status(fiber.StatusServiceUnavailable).
					JSON(fiber.Map{"error": "authentication temporarily unavailable"})
			}
		}
	}
	return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
}
