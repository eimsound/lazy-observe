package gateway

import (
	"context"
	"errors"
	"net/http"

	"github.com/eimsound/lazy-observe/internal/issueai/agentapi"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/gofiber/fiber/v3"
)

const agentPortBase = "/api/ai/agent-port/"

// AttachIssueAIAgentPort installs the platform port built with the gateway's querier.
func (g *Gateway) AttachIssueAIAgentPort(port agentapi.Port) {
	g.issueRuntimeMu.Lock()
	defer g.issueRuntimeMu.Unlock()
	g.issueAIAgentPort = port
}

func (g *Gateway) registerAgentPortRoutes() {
	registerAgentOperation(g, "register", agentapi.Port.Register)
	registerAgentOperation(g, "claim", agentapi.Port.Claim)
	registerAgentOperation(g, "start-attempt", agentapi.Port.StartAttempt)
	registerAgentOperation(g, "renew-lease", agentapi.Port.RenewLease)
	registerAgentOperation(g, "complete-attempt", agentapi.Port.CompleteAttempt)
	registerAgentOperation(g, "release", agentapi.Port.Release)
}

func registerAgentOperation[Req, Resp any](
	g *Gateway,
	name string,
	call func(agentapi.Port, context.Context, Req) (Resp, error),
) {
	g.route(http.MethodPost, agentPortBase+name, routePolicy{auth: authAgentToken}, func(c fiber.Ctx) error {
		var req Req
		body := requestBody(c)
		if len(body) > agentapi.MaxHTTPBodyBytes || decodeStrictJSON(body, &req) != nil {
			return agentPortFailure(
				c,
				&agentapi.PortError{Code: agentapi.PortErrorInvalidRequest, Message: "invalid agent request"},
			)
		}
		if registration, ok := any(&req).(*agentapi.RegisterRequest); ok {
			token, ok := currentAgentToken(c)
			if !ok {
				return agentPortFailure(
					c,
					&agentapi.PortError{Code: agentapi.PortErrorUnauthorized, Message: "missing agent token"},
				)
			}
			registration.TokenID = &token.ID
			registration.Mode = meta.AIAgentModeExternal
		}
		g.issueRuntimeMu.Lock()
		port := g.issueAIAgentPort
		g.issueRuntimeMu.Unlock()
		if port == nil {
			return agentPortFailure(c, nil)
		}
		resp, err := call(port, c.Context(), req)
		if err != nil {
			return agentPortFailure(c, err)
		}
		return c.JSON(resp)
	})
}

func agentPortFailure(c fiber.Ctx, err error) error {
	if pe, ok := errors.AsType[*agentapi.PortError](err); ok {
		e := *pe
		e.Retryable = false
		switch e.Code {
		case agentapi.PortErrorProtocolMismatch:
			e.Retryable = true
			if e.ExpectedProtocolVersion == "" {
				e.ExpectedProtocolVersion = agentapi.ProtocolVersion
			}
			return c.Status(http.StatusConflict).JSON(e)
		case agentapi.PortErrorTransient:
			e.Retryable = true
			return c.Status(http.StatusServiceUnavailable).JSON(e)
		case agentapi.PortErrorInvalidRequest:
			return c.Status(http.StatusBadRequest).JSON(e)
		case agentapi.PortErrorRejected:
			return c.Status(http.StatusUnprocessableEntity).JSON(e)
		case agentapi.PortErrorUnauthorized:
			return c.Status(http.StatusUnauthorized).JSON(e)
		case agentapi.PortErrorForbidden:
			return c.Status(http.StatusForbidden).JSON(e)
		}
	}
	return c.Status(http.StatusServiceUnavailable).
		JSON(agentapi.PortError{Code: agentapi.PortErrorTransient, Retryable: true, Message: "agent port unavailable"})
}
