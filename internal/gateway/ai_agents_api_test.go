package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/gofiber/fiber/v3"
)

func testAgentPort(auth *AgentAuthenticator) *fiber.App {
	// Use a separate app so the test route precedes the production SPA fallback.
	g := &Gateway{app: fiber.New()}
	g.agentAuth = auth
	g.route(fiber.MethodGet, "/agent", routePolicy{auth: authAgentToken}, func(c fiber.Ctx) error {
		info, ok := currentAgentToken(c)
		if !ok {
			return c.SendStatus(500)
		}
		return c.JSON(info.ID)
	})
	return g.app
}

func TestAIAgentManagementAndRevocation(t *testing.T) {
	store := testStore(t)
	admin := sessionCookie(t, store, "agent-admin", "password", meta.RoleAdmin)
	var logs bytes.Buffer
	g := newMetadataTestGateway(
		store,
		Config{Store: store, Tokens: store, Logger: slog.New(slog.NewJSONHandler(&logs, nil))},
	)
	t.Cleanup(func() { _ = g.Shutdown() })
	port := testAgentPort(g.agentAuth)
	const base = "/api/ai/agent-tokens"
	do := func(app *fiber.App, method, path, body, bearer string, want int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		} else {
			req.AddCookie(admin)
		}
		resp := mustTestRequest(t, app, req)
		raw := readBody(resp)
		if resp.StatusCode != want || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf(
				"%s status=%d cache=%q want %d no-store",
				method,
				resp.StatusCode,
				resp.Header.Get("Cache-Control"),
				want,
			)
		}
		return raw
	}
	for _, bad := range []string{
		`{`,
		`{"name":"ok","extra":1}`,
		`{"name":" "}`,
		`{"name":"a\nb"}`,
		`{"name":"` + strings.Repeat("名", 129) + `"}`,
		"{\"name\":\"\xff\"}",
	} {
		do(g.App(), "POST", base, bad, "", 400)
	}
	raw := do(g.App(), "POST", base, `{"name":"runner"}`, "", 201)
	var issued struct {
		meta.AIAgentTokenInfo
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &issued); err != nil {
		t.Fatal(err)
	}
	if issued.ID <= 0 || issued.Name != "runner" || issued.CreatedBy != "agent-admin" ||
		!strings.HasPrefix(issued.Value, "loa_") || !strings.HasPrefix(issued.Value, issued.Prefix) ||
		bytes.Contains(raw, []byte("token_hash")) {
		t.Fatal("invalid issued credential")
	}
	id := strconv.Itoa(issued.ID)
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(issued.Value)))
	checkList := func(revoked bool) {
		t.Helper()
		raw := do(g.App(), "GET", base, "", "", 200)
		var list []meta.AIAgentTokenInfo
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 || list[0].ID != issued.ID || list[0].Revoked != revoked ||
			list[0].Prefix != issued.Prefix {
			t.Fatal("incorrect token metadata")
		}
		for _, secret := range []string{issued.Value, hash, "token_hash", `"value"`} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatal("listing leaked credential material")
			}
		}
	}
	checkList(false)
	agent, err := store.RegisterOrHeartbeatAIAgent(t.Context(), meta.RegisterAIAgentInput{
		InstanceID:      "ext",
		TokenID:         &issued.ID,
		Mode:            meta.AIAgentModeExternal,
		Name:            "agent",
		Version:         "1",
		ProtocolVersion: "1",
		Concurrency:     1,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw = do(g.App(), "GET", "/api/ai/agents", "", "", 200)
	var agents []meta.AIAgentInfo
	if err := json.Unmarshal(raw, &agents); err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 || agents[0].ID != agent.ID || !agents[0].Alive || agents[0].TokenID == nil ||
		*agents[0].TokenID != issued.ID {
		t.Fatal("incorrect agent registry")
	}
	do(g.App(), "DELETE", base+"/"+issued.Value, "", "", 400)
	do(g.App(), "DELETE", base+"/99999", "", "", 404)
	do(port, "GET", "/agent", "", "", 401)
	if string(do(port, "GET", "/agent", "", issued.Value, 200)) != id {
		t.Fatal("wrong authenticated token")
	}
	do(g.App(), "DELETE", base+"/"+id, "", "", 204)
	do(port, "GET", "/agent", "", issued.Value, 401)
	checkList(true)

	records, err := store.ListAudit(t.Context(), meta.AuditListOptions{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{logs.Bytes(), persisted} {
		if bytes.Contains(data, []byte(issued.Value)) || bytes.Contains(data, []byte(hash)) {
			t.Fatal("audit leaked credential material")
		}
		for _, action := range []string{"ai_agent_token.create", "ai_agent_token.revoke"} {
			if !bytes.Contains(data, []byte(action)) {
				t.Fatalf("missing audit %s", action)
			}
		}
	}
	seen := map[string]bool{}
	for _, r := range records {
		if r.TargetType != "ai_agent_token" {
			continue
		}
		if r.Success && r.TargetID != issued.ID {
			t.Fatal("wrong audit target")
		}
		if !r.Success && r.FailureReason == "" {
			t.Fatal("missing failure reason")
		}
		seen[r.Action+"/"+r.FailureReason] = true
	}
	logged := map[string]bool{}
	for line := range bytes.Lines(logs.Bytes()) {
		var event struct {
			Action  string `json:"action"`
			Success bool   `json:"success"`
			Failure string `json:"failure_reason"`
		}
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatal(err)
		}
		if event.Success == (event.Failure == "") {
			logged[event.Action+"/"+event.Failure] = true
		}
	}
	for _, key := range []string{
		"ai_agent_token.create/",
		"ai_agent_token.create/invalid_input",
		"ai_agent_token.revoke/",
		"ai_agent_token.revoke/invalid_target_id",
		"ai_agent_token.revoke/not_found",
	} {
		if !seen[key] || !logged[key] {
			t.Errorf("missing audit %s", key)
		}
	}
}

type unavailableAgentTokens struct{}

func (unavailableAgentTokens) AuthenticateAIAgentToken(
	ctx context.Context,
	token string,
) (meta.AIAgentTokenInfo, error) {
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > defaultAuthLookupTimeout {
		panic("missing lookup deadline")
	}
	if token == "loa_unknown" {
		return meta.AIAgentTokenInfo{}, &meta.NotFoundError{Label: "agent"}
	}
	return meta.AIAgentTokenInfo{}, errors.New("private DB failure")
}

func TestAIAgentPortCredentialIsolation(t *testing.T) {
	port := testAgentPort(newAgentAuthenticator(unavailableAgentTokens{}))
	for _, tc := range []struct {
		token   string
		status  int
		message string
	}{
		{"", 401, "unauthorized"}, {"other", 401, "unauthorized"}, {"loa_unknown", 401, "unauthorized"},
		{"lo_test", 403, "agent_token_required"},
		{"los_test", 403, "agent_token_required"},
		{"lou_test", 403, "agent_token_required"},
		{"loa_error", 503, "authentication temporarily unavailable"},
	} {
		req := httptest.NewRequest("GET", "/agent", nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		resp := mustTestRequest(t, port, req)
		raw := readBody(resp)
		if resp.StatusCode != tc.status || resp.Header.Get("Cache-Control") != "no-store" ||
			!bytes.Contains(raw, []byte(tc.message)) ||
			bytes.Contains(raw, []byte("private")) {
			t.Errorf("%s: %d %s", tc.token, resp.StatusCode, raw)
		}
	}
}
