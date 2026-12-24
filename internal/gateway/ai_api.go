package gateway

import (
	"errors"
	"time"

	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/gofiber/fiber/v3"
)

func (g *Gateway) aiStatus(c fiber.Ctx) error {
	state := g.aiState()
	return c.JSON(fiber.Map{
		"enabled":  state.enabled,
		"provider": state.provider,
		"model":    state.model,
	})
}

func (g *Gateway) aiTest(c fiber.Ctx) error {
	dynamic := g.ai != nil && g.ai.store != nil
	var state aiSnapshot
	var stored meta.AISettings
	if dynamic {
		var err error
		stored, state, err = g.ai.refreshFromStore(c.Context())
		if err != nil {
			return c.Status(fiber.StatusServiceUnavailable).
				JSON(fiber.Map{"error": "read AI settings failed", "executed_from": "gateway"})
		}
	} else {
		state = g.aiState()
	}
	if dynamic && stored.Enabled && !state.enabled {
		return aiConnectivityFailure(c, string(ai.ExecuteErrorInvalidInvocation))
	}
	if !state.enabled || state.client == nil {
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{
			"error":         "AI integration is disabled",
			"message":       "Enable and configure an AI provider in the admin AI settings.",
			"executed_from": "gateway",
		})
	}

	prompt := ai.ChatRequest{
		System:   "You are a connectivity check for lazy-observe.",
		Messages: []ai.Message{{Role: "user", Content: "Reply with exactly: pong"}},
	}
	started := time.Now()
	result := fiber.Map{"executed_from": "gateway"}
	var model, content string
	if dynamic {
		inv, err := g.ai.connectivityInvocation(stored, prompt)
		if err != nil {
			return aiConnectivityFailure(c, string(ai.ExecuteErrorInvalidInvocation))
		}
		executor := ai.NewExecutor(ai.ExecutorConfig{Outbound: g.ai.outbound})
		res, err := executor.Execute(c.Context(), inv)
		if err != nil {
			var typed *ai.ExecuteError
			if errors.As(err, &typed) {
				return aiConnectivityFailure(c, string(typed.Kind))
			}
			return aiConnectivityFailure(c, string(ai.ErrorProvider))
		}
		model, content = res.Model, res.Content
		result["finish_reason"] = res.FinishReason.Category
		if res.ProviderRequestID != "" {
			result["provider_request_id"] = res.ProviderRequestID
		}
	} else {
		response, err := state.client.Chat(ai.WithOperation(c.Context(), "connectivity_test"), prompt)
		if err != nil {
			kind := ai.ErrorProvider
			var typed *ai.Error
			if errors.As(err, &typed) {
				kind = typed.Kind
			}
			return aiConnectivityFailure(c, string(kind))
		}
		model, content = response.Model, response.Content
	}
	if model == "" {
		model = state.model
	}
	result["latency_ms"] = time.Since(started).Milliseconds()
	result["model"] = model
	result["echo"] = firstRunes(content, 100)
	return c.JSON(result)
}

// Never return provider error text or headers, which may echo credentials.
func aiConnectivityFailure(c fiber.Ctx, kind string) error {
	return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{
		"error": "AI connectivity test failed", "kind": kind, "executed_from": "gateway",
	})
}

func (m *aiManager) connectivityInvocation(stored meta.AISettings, prompt ai.ChatRequest) (ai.Invocation, error) {
	protocol, ok := ai.ProviderProtocol(stored.Provider)
	if !ok {
		return ai.Invocation{}, errors.New("unsupported AI provider")
	}
	fields, err := ai.ResolveProviderRequestFields(stored.Provider, stored.ProviderSettings)
	if err != nil {
		return ai.Invocation{}, err
	}
	key, err := m.decryptAPIKey(stored.APIKeyCiphertext)
	if err != nil {
		return ai.Invocation{}, err
	}
	var limit *int
	if stored.IssueAnalysisMaxOutputTokens != nil {
		limit = new(int(*stored.IssueAnalysisMaxOutputTokens))
	}
	return ai.Invocation{
		APIKey: ai.NewSecret(key),
		Spec: ai.InvocationSpec{
			Protocol:         protocol,
			BaseURL:          canonicalAIBaseURL(stored.Provider, stored.BaseURL),
			Model:            stored.Model,
			System:           prompt.System,
			Messages:         prompt.Messages,
			Temperature:      new(0.0),
			MaxOutputTokens:  ai.ResolveMaxOutputTokens(protocol, limit),
			ConnectTimeout:   time.Duration(stored.IssueAnalysisConnectTimeoutSeconds) * time.Second,
			TotalTimeout:     time.Duration(stored.IssueAnalysisTotalTimeoutSeconds) * time.Second,
			MaxResponseBytes: 8 << 20,
			ProviderFields:   fields,
		},
	}, nil
}

func firstRunes(value string, limit int) string {
	return ai.FirstRunes(value, limit)
}
