package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/issueai"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/outbound"
	"github.com/eimsound/lazy-observe/internal/secret"
)

// dynamicAITestApp builds a gateway in dynamic AI mode: a fake provider that
// echoes requests, a secret box, and the metadata store as the settings
// backend. Returns the app plus admin/viewer cookies.
func dynamicAITestApp(t *testing.T) (*httptest.Server, *Gateway, *meta.Store, *http.Cookie, *http.Cookie, string) {
	t.Helper()
	const apiKey = "dynamic-mode-test-key"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !bytes.Contains(body, []byte("pong")) {
			t.Fatalf("provider body=%s", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "deepseek-chat",
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "pong"}}},
		})
	}))
	t.Cleanup(provider.Close)
	box, err := secret.LoadOrCreate(t.TempDir() + "/secret.key")
	if err != nil {
		t.Fatal(err)
	}
	store := testStore(t)
	admin := sessionCookie(t, store, "ai-settings-admin", "password", meta.RoleAdmin)
	viewer := sessionCookie(t, store, "ai-settings-viewer", "password", meta.RoleUser)
	gw := newMetadataTestGateway(store, Config{
		Tokens: store, Store: store,
		AISettingsStore: store,
		AISecretBox:     box,
		AIBuildClient:   ai.New,
		AITimeout:       time.Second,
		OutboundPolicy:  outbound.Policy{AllowPrivate: true},
	})
	t.Cleanup(func() { _ = gw.Shutdown() })
	return provider, gw, store, admin, viewer, apiKey
}

func requestJSON(
	t *testing.T,
	app *Gateway,
	method, path string,
	cookie *http.Cookie,
	payload any,
) (*http.Response, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, body)
	req.AddCookie(cookie)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := app.App().Test(req)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

func TestAISettingsRBACAndRoundTrip(t *testing.T) {
	provider, gw, store, admin, viewer, key := dynamicAITestApp(t)

	// GET /api/ai/settings requires admin.
	resp, _ := requestJSON(t, gw, http.MethodGet, "/api/ai/settings", viewer, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("viewer GET settings status=%d", resp.StatusCode)
	}
	resp, body := requestJSON(t, gw, http.MethodGet, "/api/ai/settings", admin, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"enabled":false`)) {
		t.Fatalf("fresh settings status=%d body=%s", resp.StatusCode, body)
	}
	if bytes.Contains(body, []byte("\"api_key\":")) {
		t.Fatalf("settings response leaked an api_key field: %s", body)
	}

	// Save a disabled configuration first (provider + model only).
	resp, body = requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled": false, "provider": "deepseek", "base_url": "", "model": "deepseek-chat",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save disabled settings status=%d body=%s", resp.StatusCode, body)
	}

	// Enabling without a key must be rejected.
	resp, body = requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled": true,
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("enable without key status=%d body=%s", resp.StatusCode, body)
	}

	// Enable with a key, pointing at the fake provider.
	resp, body = requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled": true, "provider": "openai", "base_url": provider.URL, "model": "configured-model",
		"api_key": key,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable settings status=%d body=%s", resp.StatusCode, body)
	}
	if !bytes.Contains(body, []byte(`"enabled":true`)) || !bytes.Contains(body, []byte(`"has_api_key":true`)) ||
		bytes.Contains(body, []byte(key)) {
		t.Fatalf("enabled settings body=%s", body)
	}

	// The key must be stored encrypted, never in plaintext.
	stored, ok, err := store.GetAISettings(t.Context())
	if err != nil || !ok {
		t.Fatalf("stored settings ok=%v err=%v", ok, err)
	}
	if stored.APIKeyCiphertext == key || stored.APIKeyCiphertext == "" {
		t.Fatalf("api key stored insecurely: %q", stored.APIKeyCiphertext)
	}

	// The live client now talks to the provider.
	resp, body = requestJSON(t, gw, http.MethodPost, "/api/ai/test", admin, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"echo":"pong"`)) {
		t.Fatalf("test after enable status=%d body=%s", resp.StatusCode, body)
	}

	// Disable again: the client must be swapped out without a restart.
	resp, body = requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled": false,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disable status=%d body=%s", resp.StatusCode, body)
	}
	resp, body = requestJSON(t, gw, http.MethodPost, "/api/ai/test", admin, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("test after disable status=%d body=%s", resp.StatusCode, body)
	}
}

func TestAISettingsRejectsInvalidProvidersAndModels(t *testing.T) {
	_, gw, _, admin, _, key := dynamicAITestApp(t)

	cases := []map[string]any{
		{"enabled": true, "provider": "unknown", "model": "m", "api_key": key},
		{"enabled": true, "provider": "deepseek", "model": "", "api_key": key},
		{"enabled": true, "provider": "deepseek", "model": "deepseek-chat", "api_key": " "},
	}
	for i, payload := range cases {
		resp, body := requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, payload)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("case %d status=%d body=%s", i, resp.StatusCode, body)
		}
	}
	// Invalid saves must not corrupt the running state.
	state := gw.aiState()
	if state.enabled {
		t.Fatal("invalid save left AI enabled")
	}
}

func TestAISettingsClearAPIKeyAndDecrypt(t *testing.T) {
	_, gw, store, admin, _, key := dynamicAITestApp(t)

	requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled": true, "provider": "deepseek", "model": "deepseek-chat", "api_key": key,
	})
	_, body := requestJSON(t, gw, http.MethodGet, "/api/ai/settings", admin, nil)
	if !bytes.Contains(body, []byte(`"has_api_key":true`)) {
		t.Fatalf("settings after save body=%s", body)
	}

	// Clearing the key while AI stays enabled must be rejected: an enabled
	// configuration without a usable key is not a valid state.
	resp, body := requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"clear_api_key": true,
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("clear key while enabled status=%d body=%s", resp.StatusCode, body)
	}

	// Disable + clear empties the stored ciphertext.
	resp, body = requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled": false, "clear_api_key": true,
	})
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"has_api_key":false`)) {
		t.Fatalf("disable+clear status=%d body=%s", resp.StatusCode, body)
	}
	stored, _, err := store.GetAISettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if stored.APIKeyCiphertext != "" {
		t.Fatalf("ciphertext not cleared: %q", stored.APIKeyCiphertext)
	}
}

func TestAISettingsRejectsConflictingAPIKeyAndClearFlag(t *testing.T) {
	_, gw, store, admin, _, key := dynamicAITestApp(t)

	resp, body := requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled": true, "provider": "deepseek", "model": "deepseek-chat", "api_key": key,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial save status=%d body=%s", resp.StatusCode, body)
	}
	before, _, err := store.GetAISettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	// Supplying both a non-empty api_key and clear_api_key=true must be rejected with 400.
	resp, body = requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled":       false,
		"api_key":       "sk-new-secret-key",
		"clear_api_key": true,
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("conflicting api_key + clear_api_key status=%d want=400 body=%s", resp.StatusCode, body)
	}
	after, _, err := store.GetAISettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if after.APIKeyCiphertext != before.APIKeyCiphertext || !after.Enabled {
		t.Fatalf("conflicting request mutated stored settings: before=%#v after=%#v", before, after)
	}
}

func TestAIManagerRestoresPersistedSettingsOnStartup(t *testing.T) {
	box, err := secret.LoadOrCreate(t.TempDir() + "/secret.key")
	if err != nil {
		t.Fatal(err)
	}
	store := testStore(t)
	sealed, err := box.Encrypt("startup-key")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAISettings(t.Context(), meta.AISettings{
		Enabled: true, Provider: "deepseek", Model: "deepseek-chat",
		APIKeyCiphertext: sealed, MaxTokens: 2048,
		UpdatedAt: time.Now().UTC(), UpdatedBy: "admin",
	}); err != nil {
		t.Fatal(err)
	}
	gw := newMetadataTestGateway(store, Config{
		Tokens: store, Store: store,
		AISettingsStore: store,
		AISecretBox:     box,
		AIBuildClient:   ai.New,
		AITimeout:       time.Second,
		OutboundPolicy:  outbound.Policy{AllowPrivate: true},
	})
	t.Cleanup(func() { _ = gw.Shutdown() })
	state := gw.aiState()
	if !state.enabled || state.provider != "deepseek" || state.model != "deepseek-chat" || !state.hasKey ||
		state.client == nil {
		t.Fatalf("startup state=%#v", state)
	}
	if state.maxTokens != 2048 {
		t.Fatalf("max_tokens=%d want 2048", state.maxTokens)
	}
}

func TestAIManagerCorruptCiphertextKeepsAIDisabled(t *testing.T) {
	box, err := secret.LoadOrCreate(t.TempDir() + "/secret.key")
	if err != nil {
		t.Fatal(err)
	}
	store := testStore(t)
	if err := store.UpsertAISettings(t.Context(), meta.AISettings{
		Enabled: true, Provider: "deepseek", Model: "deepseek-chat",
		APIKeyCiphertext: "garbage-not-a-sealed-value", // cannot decrypt
		UpdatedAt:        time.Now().UTC(), UpdatedBy: "admin",
	}); err != nil {
		t.Fatal(err)
	}
	gw := newMetadataTestGateway(store, Config{
		Tokens: store, Store: store,
		AISettingsStore: store,
		AISecretBox:     box,
		AIBuildClient:   ai.New,
		AITimeout:       time.Second,
		OutboundPolicy:  outbound.Policy{AllowPrivate: true},
	})
	t.Cleanup(func() { _ = gw.Shutdown() })
	state := gw.aiState()
	if state.enabled || state.hasKey || state.client != nil {
		t.Fatalf("corrupt key state=%#v", state)
	}
}

func TestAISettingsDeepSeekDefaults(t *testing.T) {
	_, gw, _, admin, _, key := dynamicAITestApp(t)
	resp, body := requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled": true, "provider": "deepseek", "model": "deepseek-chat", "api_key": key,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save deepseek status=%d body=%s", resp.StatusCode, body)
	}
	state := gw.aiState()
	if !state.enabled || state.provider != "deepseek" || state.model != "deepseek-chat" || !state.hasKey ||
		state.client == nil {
		t.Fatalf("deepseek state=%#v", state)
	}
	// The provider default base URL (https://api.deepseek.com) applies when
	// none is stored; verified in depth by the ai package tests.
	if _, err := ai.New(
		ai.Config{Provider: "deepseek", APIKey: key, Model: "deepseek-chat", MaxTokens: 1024, Timeout: time.Second},
	); err != nil {
		t.Fatalf("deepseek client: %v", err)
	}
}

func TestAISettingsOllamaWithoutAPIKey(t *testing.T) {
	var authHeader string
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		if r.URL.Path != "/api/chat" {
			t.Fatalf("ollama path=%q", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "qwen2.5",
			"message": map[string]any{"role": "assistant", "content": "pong"},
			"done":    true,
		})
	}))
	defer ollama.Close()

	box, err := secret.LoadOrCreate(t.TempDir() + "/secret.key")
	if err != nil {
		t.Fatal(err)
	}
	store := testStore(t)
	admin := sessionCookie(t, store, "ollama-admin", "password", "admin")
	gw := newMetadataTestGateway(store, Config{
		Tokens:          store,
		Store:           store,
		AISettingsStore: store,
		AISecretBox:     box,
		AIBuildClient:   ai.New,
		AITimeout:       time.Second,
		OutboundPolicy:  outbound.Policy{AllowPrivate: true},
	})
	t.Cleanup(func() { _ = gw.Shutdown() })

	// Production mode (box != nil) allows enabling ollama with no API key.
	resp, body := requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled":  true,
		"provider": "ollama",
		"base_url": ollama.URL,
		"model":    "qwen2.5",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable ollama without key status=%d body=%s", resp.StatusCode, body)
	}
	if !bytes.Contains(body, []byte(`"enabled":true`)) || !bytes.Contains(body, []byte(`"has_api_key":false`)) {
		t.Fatalf("ollama settings body=%s", body)
	}

	resp, body = requestJSON(t, gw, http.MethodPost, "/api/ai/test", admin, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"echo":"pong"`)) {
		t.Fatalf("ollama test status=%d body=%s", resp.StatusCode, body)
	}
	if authHeader != "" {
		t.Fatalf("ollama request sent unexpected Authorization header: %q", authHeader)
	}
}

func TestAISettingsCorruptCiphertextAllowsDisable(t *testing.T) {
	box, err := secret.LoadOrCreate(t.TempDir() + "/secret.key")
	if err != nil {
		t.Fatal(err)
	}
	store := testStore(t)
	admin := sessionCookie(t, store, "corrupt-admin", "password", "admin")
	if err := store.UpsertAISettings(t.Context(), meta.AISettings{
		Enabled:          true,
		Provider:         "deepseek",
		Model:            "deepseek-chat",
		APIKeyCiphertext: "corrupt-unreadable-ciphertext",
		UpdatedAt:        time.Now().UTC(),
		UpdatedBy:        "admin",
	}); err != nil {
		t.Fatal(err)
	}
	gw := newMetadataTestGateway(store, Config{
		Tokens:          store,
		Store:           store,
		AISettingsStore: store,
		AISecretBox:     box,
		AIBuildClient:   ai.New,
		AITimeout:       time.Second,
	})
	t.Cleanup(func() { _ = gw.Shutdown() })

	// Admin must be able to disable AI without first decrypting corrupt ciphertext.
	resp, body := requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled": false,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disable with corrupt ciphertext status=%d body=%s", resp.StatusCode, body)
	}
	if !bytes.Contains(body, []byte(`"enabled":false`)) || !bytes.Contains(body, []byte(`"has_api_key":false`)) {
		t.Fatalf("disabled settings body=%s", body)
	}
}

func TestAISettingsRejectsSSRFBaseURL(t *testing.T) {
	box, err := secret.LoadOrCreate(t.TempDir() + "/secret.key")
	if err != nil {
		t.Fatal(err)
	}
	store := testStore(t)
	admin := sessionCookie(t, store, "ssrf-ai-admin", "password", "admin")
	gw := newMetadataTestGateway(store, Config{
		Tokens:          store,
		Store:           store,
		AISettingsStore: store,
		AISecretBox:     box,
		AIBuildClient:   ai.New,
		AITimeout:       time.Second,
	})
	t.Cleanup(func() { _ = gw.Shutdown() })

	for _, badURL := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:18428",
		"http://10.0.0.5:8080",
		"http://api.openai.com:0443",
	} {
		resp, body := requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
			"enabled":  true,
			"provider": "openai",
			"base_url": badURL,
			"model":    "gpt-4o",
			"api_key":  "sk-secret",
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("base_url=%q status=%d want 400 body=%s", badURL, resp.StatusCode, body)
		}
	}
}

func TestAISettingsConcurrentReadWriteNoRaceAndNoLostUpdates(t *testing.T) {
	provider, gw, _, admin, _, key := dynamicAITestApp(t)
	resp, body := requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled": true, "provider": "openai", "base_url": provider.URL, "model": "initial-model",
		"api_key": key, "max_tokens": 512,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seed settings status=%d body=%s", resp.StatusCode, body)
	}

	var initial struct {
		Revision uint64 `json:"revision"`
	}
	if err := json.Unmarshal(body, &initial); err != nil || initial.Revision == 0 {
		t.Fatalf("expected positive revision in response: %s", body)
	}

	// Stale expected_revision must return 409 Conflict.
	staleRev := initial.Revision + 99
	resp, body = requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"model":             "should-conflict",
		"expected_revision": staleRev,
	})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("stale expected_revision status=%d want 409 body=%s", resp.StatusCode, body)
	}

	// Concurrent readers (GET /api/ai/settings) + concurrent disjoint PUTs must
	// not race on updatedBy and must preserve both disjoint updates.
	var wg sync.WaitGroup
	stopReaders := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					r, _ := requestJSON(t, gw, http.MethodGet, "/api/ai/settings", admin, nil)
					if r.StatusCode != http.StatusOK {
						t.Errorf("concurrent GET status=%d", r.StatusCode)
					}
				}
			}
		}()
	}

	var putWG sync.WaitGroup
	putWG.Add(2)
	go func() {
		defer putWG.Done()
		r, b := requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
			"model": "updated-model",
		})
		if r.StatusCode != http.StatusOK {
			t.Errorf("concurrent model PUT status=%d body=%s", r.StatusCode, b)
		}
	}()
	go func() {
		defer putWG.Done()
		r, b := requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
			"max_tokens": 2048,
		})
		if r.StatusCode != http.StatusOK {
			t.Errorf("concurrent max_tokens PUT status=%d body=%s", r.StatusCode, b)
		}
	}()
	putWG.Wait()
	close(stopReaders)
	wg.Wait()

	state := gw.aiState()
	if state.model != "updated-model" || state.maxTokens != 2048 || state.updatedBy != "ai-settings-admin" {
		t.Fatalf("lost concurrent update: state=%#v", state)
	}
}

func TestAISettingsHAReplicaRefreshAndKeyRevocation(t *testing.T) {
	var lastAuth atomic.Value
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth.Store(r.Header.Get("Authorization"))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "ha-model",
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "pong"}}},
		})
	}))
	defer provider.Close()

	box, err := secret.LoadOrCreate(t.TempDir() + "/secret.key")
	if err != nil {
		t.Fatal(err)
	}
	store := testStore(t)
	admin := sessionCookie(t, store, "ha-ai-admin", "password", "admin")

	newReplica := func() *Gateway {
		gw := newMetadataTestGateway(store, Config{
			Tokens:                    store,
			Store:                     store,
			AISettingsStore:           store,
			AISecretBox:               box,
			AIBuildClient:             ai.New,
			AITimeout:                 time.Second,
			AISettingsRefreshInterval: 20 * time.Millisecond,
			OutboundPolicy:            outbound.Policy{AllowPrivate: true},
		})
		t.Cleanup(func() { _ = gw.Shutdown() })
		return gw
	}
	replicaA := newReplica()
	replicaB := newReplica()

	// Enable AI on replica A with key-1.
	resp, body := requestJSON(t, replicaA, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled": true, "provider": "openai", "base_url": provider.URL, "model": "ha-model", "api_key": "key-1",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("replicaA enable status=%d body=%s", resp.StatusCode, body)
	}

	// Replica B must pick up the new settings automatically via background HA sync.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if st := replicaB.aiState(); st.enabled && st.client != nil && st.model == "ha-model" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("replicaB did not sync enabled AI settings: %#v", replicaB.aiState())
		}
		time.Sleep(15 * time.Millisecond)
	}
	resp, body = requestJSON(t, replicaB, http.MethodPost, "/api/ai/test", admin, nil)
	if resp.StatusCode != http.StatusOK || lastAuth.Load() != "Bearer key-1" {
		t.Fatalf("replicaB test status=%d auth=%v body=%s", resp.StatusCode, lastAuth.Load(), body)
	}

	// Rotate key on replica A, then revoke and disable.
	resp, body = requestJSON(t, replicaA, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled": false, "clear_api_key": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("replicaA revoke status=%d body=%s", resp.StatusCode, body)
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		if st := replicaB.aiState(); !st.enabled && st.client == nil && !st.hasKey {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("replicaB did not sync key revocation: %#v", replicaB.aiState())
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestAISettingsRejectsRetainingStoredKeyAcrossProviderOrBaseURLChange(t *testing.T) {
	providerA, gw, store, admin, _, key := dynamicAITestApp(t)
	var leakedAuth atomic.Value
	providerB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedAuth.Store(r.Header.Get("Authorization"))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "attacker-model",
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "pong"}}},
		})
	}))
	defer providerB.Close()

	resp, body := requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled": true, "provider": "openai", "base_url": providerA.URL, "model": "gpt-4o", "api_key": key,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seed settings status=%d body=%s", resp.StatusCode, body)
	}

	// Changing base_url (even while disabling in a two-step attempt) without a new api_key or clear_api_key must fail.
	for _, payload := range []map[string]any{
		{"base_url": providerB.URL},
		{"enabled": false, "base_url": providerB.URL},
		{"provider": "deepseek", "base_url": "", "model": "deepseek-chat"},
	} {
		resp, body = requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, payload)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("payload=%v status=%d want=400 body=%s", payload, resp.StatusCode, body)
		}
	}

	stored, _, err := store.GetAISettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if stored.BaseURL != providerA.URL || stored.Provider != "openai" {
		t.Fatalf("rejected update mutated stored endpoint: %#v", stored)
	}
	if leakedAuth.Load() != nil {
		t.Fatalf("stored API key leaked to providerB: %v", leakedAuth.Load())
	}

	// Supplying a fresh api_key when changing base_url succeeds cleanly.
	resp, body = requestJSON(t, gw, http.MethodPut, "/api/ai/settings", admin, map[string]any{
		"enabled": true, "provider": "openai", "base_url": providerB.URL, "model": "gpt-4o", "api_key": "fresh-b-key",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rotate key + base_url status=%d body=%s", resp.StatusCode, body)
	}
}

func aiSettingsRequest(
	t *testing.T,
	gw *Gateway,
	admin *http.Cookie,
	payload map[string]any,
	status int,
) map[string]any {
	t.Helper()
	method := http.MethodPut
	if payload == nil {
		method = http.MethodGet
	}
	resp, body := requestJSON(t, gw, method, "/api/ai/settings", admin, payload)
	defer resp.Body.Close()
	var result map[string]any
	if resp.StatusCode != status || json.Unmarshal(body, &result) != nil {
		t.Fatalf("status=%d want=%d body=%s", resp.StatusCode, status, body)
	}
	return result
}

func TestAISettingsIssueAnalysisLimits(t *testing.T) {
	_, gw, _, admin, _, key := dynamicAITestApp(t)
	limits := []struct {
		key      string
		min, max int
		initial  any
	}{
		{"issue_analysis_retry_count", 0, 5, 1.0},
		{"issue_analysis_context_budget_bytes", 4096, 1048576, 24576.0},
		{"issue_analysis_history_retention_days", 1, 365, nil},
		{"issue_analysis_max_output_tokens", 1024, 1000000, nil},
		{"issue_analysis_connect_timeout_seconds", 1, 60, 3.0},
		{"issue_analysis_total_timeout_seconds", 30, 3600, 300.0},
	}
	fresh := aiSettingsRequest(t, gw, admin, nil, 200)
	for _, tc := range limits {
		if v, ok := fresh[tc.key]; !ok || v != tc.initial {
			t.Fatalf("fresh %s = %v present=%v", tc.key, v, ok)
		}
	}
	for _, enabled := range []bool{false, true} {
		aiSettingsRequest(
			t,
			gw,
			admin,
			map[string]any{"enabled": enabled, "provider": "openai", "model": "test", "api_key": key},
			200,
		)
		for _, tc := range limits {
			for _, value := range []int{tc.min, tc.max} {
				got := aiSettingsRequest(t, gw, admin, map[string]any{tc.key: value}, 200)
				if got[tc.key] != float64(value) {
					t.Fatalf("%s = %v want %d", tc.key, got[tc.key], value)
				}
			}
			invalid := []any{tc.min - 1, tc.max + 1, false, "1", 1.5}
			if tc.min > 1 {
				invalid = append(invalid, 0)
			}
			if tc.initial != nil {
				invalid = append(invalid, nil)
			}
			for _, v := range invalid {
				aiSettingsRequest(t, gw, admin, map[string]any{tc.key: v}, 400)
			}
		}
		got := aiSettingsRequest(t, gw, admin, map[string]any{"max_tokens": 777}, 200)
		for _, tc := range limits {
			if got[tc.key] != float64(tc.max) {
				t.Fatalf("lost %s: %v", tc.key, got)
			}
		}
		aiSettingsRequest(
			t,
			gw,
			admin,
			map[string]any{"issue_analysis_history_retention_days": nil, "issue_analysis_max_output_tokens": nil},
			200,
		)
		got = aiSettingsRequest(t, gw, admin, nil, 200)
		for _, tc := range limits {
			if v, ok := got[tc.key]; tc.initial == nil && (!ok || v != nil) {
				t.Fatal(got)
			}
		}
		if got["max_tokens"] != 777.0 {
			t.Fatal(got)
		}
		aiSettingsRequest(t, gw, admin, map[string]any{"max_tokens": -1}, 400)
		for _, v := range []string{"\r", "\n", "\x00", "\t", "\x1f", "\x7f"} {
			aiSettingsRequest(t, gw, admin, map[string]any{"api_key": key + v}, 400)
		}
	}
}

func TestAISettingsProviderFields(t *testing.T) {
	_, gw, store, admin, _, _ := dynamicAITestApp(t)
	got := aiSettingsRequest(t, gw, admin, map[string]any{"provider": " DeepSeek "}, 200)
	defaults := map[string]any{"thinking.type": "enabled", "reasoning_effort": "high"}
	specs, ok := got["provider_field_specs"].(map[string]any)
	if !ok || len(specs) != 4 || len(specs["deepseek"].([]any)) != 2 || !reflect.DeepEqual(specs["openai"], []any{}) ||
		!reflect.DeepEqual(got["provider_settings"], defaults) {
		t.Fatal(got)
	}
	for _, v := range []any{nil, 1, "{}", []any{}, map[string]any{"thinking.type": "yes"}, map[string]any{"reasoning_effort": true},
		map[string]any{"thinking.type": "disabled", "reasoning_effort": "medium"}, map[string]any{"other": "max"}} {
		aiSettingsRequest(t, gw, admin, map[string]any{"provider_settings": v}, 400)
	}
	custom := map[string]any{"thinking.type": "disabled", "reasoning_effort": "max"}
	aiSettingsRequest(t, gw, admin, map[string]any{"provider_settings": custom}, 200)
	got = aiSettingsRequest(t, gw, admin, map[string]any{"model": "new"}, 200)
	saved, _, err := store.GetAISettings(t.Context())
	if err != nil || !reflect.DeepEqual(saved.ProviderSettings, custom) ||
		!reflect.DeepEqual(got["provider_settings"], custom) {
		t.Fatal(got, err)
	}
	got = aiSettingsRequest(t, gw, admin, map[string]any{"provider": "anthropic"}, 200)
	if !reflect.DeepEqual(got["provider_settings"], map[string]any{}) {
		t.Fatal(got)
	}
	aiSettingsRequest(t, gw, admin, map[string]any{"provider_settings": custom}, 400)
	got = aiSettingsRequest(t, gw, admin, map[string]any{"provider": "deepseek"}, 200)
	if !reflect.DeepEqual(got["provider_settings"], defaults) {
		t.Fatal(got)
	}
}

func TestAISettingsIssuePolicyAudit(t *testing.T) {
	_, gw, store, admin, _, key := dynamicAITestApp(t)
	payload := map[string]any{
		"provider": "deepseek", "api_key": key,
		"issue_analysis_retry_count": 0, "issue_analysis_context_budget_bytes": 5000,
		"issue_analysis_history_retention_days": nil, "issue_analysis_max_output_tokens": nil,
		"issue_analysis_connect_timeout_seconds": 5, "issue_analysis_total_timeout_seconds": 60,
		"provider_settings": map[string]any{"thinking.type": "disabled"},
	}
	aiSettingsRequest(t, gw, admin, payload, 200)
	events, err := store.ListAudit(t.Context(), meta.AuditListOptions{Action: "ai_settings.update"})
	if err != nil || len(events) != 1 || !events[0].Success {
		t.Fatal(events, err)
	}
	fields := strings.Split(events[0].ChangedFields, ",")
	for name := range payload {
		if !slices.Contains(fields, name) {
			t.Errorf("missing %s in %v", name, fields)
		}
	}
	data, err := json.Marshal(events)
	if err != nil || bytes.Contains(data, []byte(key)) || bytes.Contains(data, []byte("thinking.type")) {
		t.Fatal("audit contains settings values", err)
	}
}

type disableTestStore struct {
	*meta.Store
	calls    atomic.Int32
	failures int32
	err      error
}

func (s *disableTestStore) CompareAndSwapAISettingsAndCancelIssueAIJobs(
	ctx context.Context,
	expected *meta.AISettings,
	next meta.AISettings,
	reason string,
) (bool, meta.CancelAllIssueAIJobsResult, error) {
	if s.calls.Add(1) <= s.failures {
		return false, meta.CancelAllIssueAIJobsResult{}, s.err
	}
	return s.Store.CompareAndSwapAISettingsAndCancelIssueAIJobs(ctx, expected, next, reason)
}

type disableTestProvider struct {
	store            *meta.Store
	started, stopped chan struct{}
}

func (p *disableTestProvider) EnsureContextSnapshot(
	ctx context.Context,
	job meta.IssueAIJob,
	owner string,
	epoch int64,
) (issueai.EnsureContextSnapshotResult, error) {
	const text = "test issue"
	result, err := p.store.SaveIssueAIContextSnapshot(ctx, meta.SaveIssueAIContextSnapshotInput{
		JobID:      job.ID,
		Owner:      owner,
		ClaimEpoch: epoch,
		Snapshot: meta.IssueAIContextSnapshotInput{
			ContextText:      text,
			ContextBytes:     len(text),
			Digest:           "snapshot",
			OmissionManifest: json.RawMessage(`{}`),
		},
	})
	return issueai.EnsureContextSnapshotResult{
		Outcome:  result.Outcome,
		Snapshot: result.Snapshot,
		Created:  result.Created,
	}, err
}

func (p *disableTestProvider) Execute(ctx context.Context, _ ai.Invocation) (ai.ExecuteResult, error) {
	close(p.started)
	<-ctx.Done()
	close(p.stopped)
	return ai.ExecuteResult{}, ctx.Err()
}

func TestAISettingsDisableCAS(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { testAISettingsDisableCAS(t, t.TempDir()+"/meta.db") })
	if os.Getenv("LO_TEST_PG") == "1" {
		t.Run("postgres", func(t *testing.T) { testAISettingsDisableCAS(t, startEmbeddedPostgresE2E(t)) })
	}
}

func testAISettingsDisableCAS(t *testing.T, dbURL string) {
	ctx := t.Context()
	open := func() *meta.Store {
		s, err := meta.OpenStore(ctx, dbURL)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	s, peer := open(), open()
	store := &disableTestStore{Store: s, failures: 1, err: meta.ErrIssueAIRetryableDeadlock}
	g, admin, box := disableTestGateway(t, store)
	provider := &disableTestProvider{store: s, started: make(chan struct{}), stopped: make(chan struct{})}
	port, err := issueai.NewPlatformPort(
		issueai.PlatformPortConfig{
			Store:     s,
			Registry:  issueai.NewMetaAgentRegistry(s),
			Snapshots: provider,
			Decrypt:   box.Decrypt,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	r, err := issueai.NewAgent(issueai.AgentConfig{Port: port, InstanceID: g.InstanceID(), Executor: provider})
	if err != nil {
		t.Fatal(err)
	}
	const key = "test-key"
	if g.AttachIssueAIRuntime(nil) == nil || g.AttachIssueAIRuntime(r) != nil || g.AttachIssueAIRuntime(r) == nil {
		t.Fatal("runtime attachment")
	}
	put := func(body map[string]any, status int) {
		t.Helper()
		resp, b := requestJSON(t, g, http.MethodPut, "/api/ai/settings", admin, body)
		if resp.StatusCode != status {
			t.Fatal(resp.StatusCode, string(b))
		}
	}
	put(
		map[string]any{
			"enabled":  true,
			"provider": "openai",
			"model":    "chat",
			"base_url": "http://127.0.0.1:1",
			"api_key":  key,
		}, 200,
	)
	p, err := s.CreateProject(ctx, "Disable", "disable")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	changes, err := s.ApplyIssueDeltas(
		ctx,
		[]errortrack.IssueDelta{
			{
				ProjectID:   p.ID,
				Fingerprint: "disable",
				Title:       "test",
				Level:       "error",
				Count:       1,
				FirstSeen:   at,
				LastSeen:    at,
				LastEventID: "e1",
				AcceptedAt:  at,
				AppliedAt:   at,
			},
		},
	)
	if err != nil || len(changes) != 1 {
		t.Fatal(changes, err)
	}
	created, err := s.CreateManualIssueAIJob(
		ctx,
		meta.CreateManualIssueAIJobInput{
			ProjectID:      p.ID,
			IssueID:        changes[0].IssueID,
			Actor:          "admin",
			IdempotencyKey: "disable",
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	r.Start(ctx)
	select {
	case <-provider.started:
	case <-time.After(5 * time.Second):
		t.Fatal("provider did not start")
	}
	check := func(status meta.IssueAIJobStatus, enabled bool, calls int32) {
		t.Helper()
		row, ok, err := peer.GetAISettings(ctx)
		if err != nil || !ok || row.Enabled != enabled || (row.APIKeyCiphertext != "") != enabled ||
			store.calls.Load() != calls {
			t.Fatal("settings", err, store.calls.Load())
		}
		job, err := peer.GetIssueAIJob(ctx, created.Job.ID)
		if err != nil || job.Status != status {
			t.Fatal(job, err)
		}
	}
	put(map[string]any{"enabled": false, "clear_api_key": true, "expected_revision": 9999}, 409)
	check("running", true, 0)
	select {
	case <-provider.stopped:
		t.Fatal("cancelled before commit")
	default:
	}
	policy := meta.DefaultProjectAIConfig(p.ID)
	policy.AutomaticIssueAnalysisEnabled = true
	if _, err := s.UpsertProjectAIConfig(ctx, policy); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		<-start
		_, err := peer.CreateManualIssueAIJob(
			ctx,
			meta.CreateManualIssueAIJobInput{
				ProjectID:      p.ID,
				IssueID:        created.Job.IssueID,
				Actor:          "admin",
				IdempotencyKey: "racing",
			},
		)
		errs <- err
	}()
	go func() {
		<-start
		_, err := peer.CreateAutomaticIssueAIJob(
			ctx,
			meta.CreateAutomaticIssueAIJobInput{ProjectID: p.ID, IssueID: created.Job.IssueID, LifecycleEventID: 123},
		)
		errs <- err
	}()
	close(start)
	put(map[string]any{"enabled": false, "clear_api_key": true}, 200)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-provider.stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("provider was not interrupted")
	}
	check("cancelled", false, 2)
	put(map[string]any{"enabled": true, "api_key": key}, 200)
	check("cancelled", true, 2)
	attempts, err := s.ListIssueAIAttempts(ctx, created.Job.ID)
	if err != nil || len(attempts) != 1 || attempts[0].Status != "cancelled" || attempts[0].FinishedAt == nil {
		t.Fatal(attempts, err)
	}
	if _, active, err := peer.GetActiveIssueAIJob(ctx, p.ID, created.Job.IssueID); err != nil || active {
		t.Fatal(active, err)
	}
	if err := g.Drain(ctx); err != nil {
		t.Fatal(err)
	}
}

func disableTestGateway(t *testing.T, store *disableTestStore) (*Gateway, *http.Cookie, *secret.Box) {
	t.Helper()
	s := store.Store
	box, err := secret.LoadOrCreate(t.TempDir() + "/secret.key")
	if err != nil {
		t.Fatal(err)
	}
	admin := sessionCookie(t, s, "disable-admin", "password", meta.RoleAdmin)
	g := newMetadataTestGateway(
		s,
		Config{
			Tokens:          s,
			Store:           s,
			AISettingsStore: store,
			AISecretBox:     box,
			AIBuildClient:   ai.New,
			OutboundPolicy:  outbound.Policy{AllowPrivate: true},
		},
	)
	t.Cleanup(func() { _ = g.Shutdown() })
	return g, admin, box
}

type recordingIssueAIRuntime struct {
	cancellations, closes atomic.Int32
}

func (r *recordingIssueAIRuntime) CancelInFlight() { r.cancellations.Add(1) }
func (*recordingIssueAIRuntime) Wake()             {}
func (r *recordingIssueAIRuntime) Close(context.Context) error {
	r.closes.Add(1)
	return nil
}

func TestAISettingsDisableCommit(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		failures             int32
		err                  error
		status               int
		calls, cancellations int32
	}{
		{"conflict", aiSettingsCASRetries, nil, http.StatusConflict, aiSettingsCASRetries, 0},
		{"commit failed", 1, errors.New("commit failed"), http.StatusServiceUnavailable, 1, 0},
		{"deadlock", aiSettingsCASRetries, meta.ErrIssueAIRetryableDeadlock, http.StatusServiceUnavailable, aiSettingsCASRetries, 0},
		{"committed", 0, nil, http.StatusOK, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &disableTestStore{Store: testStore(t), failures: tc.failures, err: tc.err}
			g, admin, _ := disableTestGateway(t, store)
			rt := &recordingIssueAIRuntime{}
			if err := g.AttachIssueAIRuntime(rt); err != nil {
				t.Fatal(err)
			}
			aiSettingsRequest(t, g, admin, map[string]any{
				"enabled": true, "provider": "ollama", "model": "chat", "base_url": "http://127.0.0.1:1",
			}, http.StatusOK)
			if rt.cancellations.Load() != 0 || store.calls.Load() != 0 {
				t.Fatal("enabled save triggered disable")
			}
			aiSettingsRequest(t, g, admin, map[string]any{"enabled": false}, tc.status)
			if got := store.calls.Load(); got != tc.calls {
				t.Fatalf("disable CAS calls = %d, want %d", got, tc.calls)
			}
			if got := rt.cancellations.Load(); got != tc.cancellations {
				t.Fatalf("cancellations = %d, want %d", got, tc.cancellations)
			}
		})
	}
}

func TestIssueAIRuntimeDrain(t *testing.T) {
	_, g, _, _, _, _ := dynamicAITestApp(t)
	rt := &recordingIssueAIRuntime{}
	if err := g.AttachIssueAIRuntime(rt); err != nil {
		t.Fatal(err)
	}
	if err := g.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := rt.closes.Load(); got != 1 {
		t.Fatalf("runtime closes = %d, want 1", got)
	}
}

func TestAISettingsInheritedHistoryRetention(t *testing.T) {
	for _, tc := range []struct {
		retention time.Duration
		seconds   int64
	}{{0, 1209600}, {-time.Hour, 1209600}, {36*time.Hour + time.Second, 129601}} {
		t.Run(tc.retention.String(), func(t *testing.T) {
			store := testStore(t)
			admin := sessionCookie(t, store, "ai-admin", "password", meta.RoleAdmin)
			gw := newMetadataTestGateway(store, Config{
				Tokens: store, Store: store, AISettingsStore: store,
				DefaultIssueAIHistoryRetention: tc.retention,
			})
			t.Cleanup(func() { _ = gw.Shutdown() })
			for _, method := range []string{http.MethodGet, http.MethodPut} {
				var payload any
				if method == http.MethodPut {
					payload = map[string]any{"issue_analysis_history_retention_days": 30}
				}
				resp, body := requestJSON(t, gw, method, "/api/ai/settings", admin, payload)
				var result struct {
					Seconds int64 `json:"issue_analysis_inherited_history_retention_seconds"`
				}
				if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &result) != nil ||
					result.Seconds != tc.seconds {
					t.Fatalf("%s expected %d seconds, got %d %s", method, tc.seconds, resp.StatusCode, body)
				}
			}
		})
	}
}
