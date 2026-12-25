package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/issueai/agentapi"
	"github.com/eimsound/lazy-observe/internal/meta"
)

func TestAIAgentCLIValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	t.Setenv("LO_AI_AGENT_PLATFORM_URL", "https://example.com")
	t.Setenv("LO_AI_AGENT_TOKEN_FILE", "")
	t.Setenv("LO_AI_AGENT_TOKEN", "loa_plaintext")
	check := func(args ...string) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		cmd := newRootCommand()
		cmd.SetArgs(append([]string{"agent"}, args...))
		if err := cmd.ExecuteContext(ctx); err == nil || strings.Contains(err.Error(), "loa_plaintext") {
			t.Fatal("invalid input accepted or token exposed")
		}
	}
	check()
	check("--token", "loa_plaintext")
	for _, value := range []string{"", "   ", "lou_user", "loa_", "loa_plaintext\nnext", "loa_plaintext\n\r\n", "loa_plaintext\n\n", "loa_plaintext\t", "loa_a\x00b"} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		check("--token-file", path)
	}
	if err := os.WriteFile(path, []byte("loa_plaintext\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LO_AI_AGENT_TOKEN_FILE", path)
	for _, arg := range []string{"--concurrency=0", "--concurrency=65", "--platform-url=", "--platform-url=http://example.com", "--poll-interval=0", "--lease-renew-interval=-1s", "--heartbeat-interval=0s", "--outbound-allowed-hosts=http://bad"} {
		check(arg)
	}
	t.Setenv("LO_AI_AGENT_ALLOW_INSECURE_HTTP", "invalid")
	check()
}

func TestAIAgentCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	registered := make(chan agentapi.RegisterRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer loa_test" {
			t.Error("wrong agent bearer")
		}
		if strings.HasSuffix(r.URL.Path, "/register") {
			var req agentapi.RegisterRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			select {
			case registered <- req:
			default:
			}
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer server.Close()
	dir := t.TempDir()
	token, config := filepath.Join(dir, "token"), filepath.Join(dir, "config")
	if err := os.WriteFile(token, []byte("loa_test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		config,
		[]byte(
			"ai:\n  agent:\n    concurrency: 32\n    lease_renew_interval: 2s\noutbound:\n  allowed_hosts: [localhost]\n",
		),
		0600,
	); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LO_AI_AGENT_PLATFORM_URL", server.URL)
	t.Setenv("LO_AI_AGENT_TOKEN_FILE", token)
	t.Setenv("LO_AI_AGENT_NAME", "env")
	cmd := newRootCommand()
	cmd.SetArgs([]string{"agent", "--config", config, "--name", "flag"})
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	select {
	case r := <-registered:
		if r.InstanceID == "" || r.Name != "flag" || r.Mode != meta.AIAgentModeExternal || r.Concurrency != 32 {
			t.Fatal(r)
		}
	case err := <-done:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal("missing registration")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestReadAgentTokenLineEndings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	for _, ending := range []string{"", "\n", "\r\n", "\n\r\n", "\r", " "} {
		if err := os.WriteFile(path, []byte("loa_test"+ending), 0600); err != nil {
			t.Fatal(err)
		}
		token, err := readAgentToken(path)
		if err != nil || (token.Plaintext() == "loa_test") != (ending == "" || ending == "\n" || ending == "\r\n") {
			t.Errorf("unexpected trimming for suffix %q", ending)
		}
	}
}
