package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/outbound"
	"github.com/eimsound/lazy-observe/internal/secret"
	"go.opentelemetry.io/otel/metric"
)

// AISettingsStore persists the single-row AI configuration. The metadata
// store implements it; the gateway never decrypts keys it does not need.
type AISettingsStore interface {
	GetAISettings(context.Context) (meta.AISettings, bool, error)
	UpsertAISettings(context.Context, meta.AISettings) error
}

type aiSettingsCASDisableStore interface {
	CompareAndSwapAISettingsAndCancelIssueAIJobs(
		context.Context,
		*meta.AISettings,
		meta.AISettings,
		string,
	) (bool, meta.CancelAllIssueAIJobsResult, error)
}

// aiSettingsCASStore is an optional atomic compare-and-swap extension
// implemented by *meta.Store so concurrent writers across replicas cannot
// silently lose updates.
type aiSettingsCASStore interface {
	CompareAndSwapAISettings(ctx context.Context, expected *meta.AISettings, next meta.AISettings) (bool, error)
}

// aiDefaultMaxTokens applies when the stored max_tokens is unset.
const aiDefaultMaxTokens = 1024

// aiDefaultTimeout applies when the gateway has no explicit timeout override.
const aiDefaultTimeout = 60 * time.Second

// aiDefaultRefreshInterval controls how frequently dynamic-mode replicas poll
// the metadata store for out-of-band AI setting rotations or revocations.
const aiDefaultRefreshInterval = 5 * time.Second

const aiSettingsCASRetries = 8

// aiSnapshot is an immutable view of the current runtime AI configuration.
type aiSnapshot struct {
	issueAnalysisRetryCount            int
	issueAnalysisContextBudgetBytes    int
	issueAnalysisHistoryRetentionDays  *int
	issueAnalysisMaxOutputTokens       *int64
	issueAnalysisConnectTimeoutSeconds int
	issueAnalysisTotalTimeoutSeconds   int
	providerSettings                   map[string]any

	enabled   bool
	provider  string
	baseURL   string
	model     string
	maxTokens int
	hasKey    bool
	updatedBy string
	updatedAt time.Time
	revision  uint64
	client    ai.Client
}

// aiManager owns the runtime AI configuration. In dynamic mode (store != nil)
// the admin API persists changes and hot-swaps the client; in static mode it
// mirrors the constructor Config for tests and embedders.
type aiManager struct {
	mu                      sync.RWMutex
	current                 aiSnapshot
	hasStored               bool
	stored                  meta.AISettings
	lastSync                time.Time
	writeMu                 sync.Mutex
	store                   AISettingsStore
	box                     *secret.Box
	build                   func(ai.Config) (ai.Client, error)
	timeout                 time.Duration
	refreshInterval         time.Duration
	defaultHistoryRetention time.Duration
	outbound                outbound.Policy
	now                     func() time.Time
	logger                  *slog.Logger
	meterProvider           metric.MeterProvider

	startOnce sync.Once
	stopOnce  sync.Once
	stopCh    chan struct{}
	doneCh    chan struct{}
}

func newAIManager(
	store AISettingsStore,
	box *secret.Box,
	build func(ai.Config) (ai.Client, error),
	timeout time.Duration,
	refreshInterval time.Duration,
	defaultHistoryRetention time.Duration,
	outboundPolicy outbound.Policy,
	now func() time.Time,
	logger *slog.Logger,
	meterProvider metric.MeterProvider,
) *aiManager {
	if build == nil {
		build = ai.New
	}
	if timeout <= 0 {
		timeout = aiDefaultTimeout
	}
	if defaultHistoryRetention <= 0 {
		defaultHistoryRetention = 14 * 24 * time.Hour
	}
	if refreshInterval <= 0 {
		refreshInterval = aiDefaultRefreshInterval
	}
	if now == nil {
		now = time.Now
	}
	doneCh := make(chan struct{})
	close(doneCh)
	return &aiManager{
		store:                   store,
		box:                     box,
		build:                   build,
		timeout:                 timeout,
		refreshInterval:         refreshInterval,
		defaultHistoryRetention: defaultHistoryRetention,
		outbound:                outboundPolicy,
		now:                     now,
		logger:                  logger,
		meterProvider:           meterProvider,
		doneCh:                  doneCh,
	}
}

func (m *aiManager) wrapClient(client ai.Client, provider, model string) ai.Client {
	if client == nil || m == nil || m.meterProvider == nil {
		return client
	}
	return ai.WithUsageMetrics(client, ai.UsageMetricsOptions{
		Provider:      provider,
		Model:         model,
		MeterProvider: m.meterProvider,
	})
}

// startSyncLoop periodically reconciles the in-memory AI snapshot with the
// metadata store so key rotations, model changes, and disablements performed on
// another replica take effect without a restart.
func (m *aiManager) startSyncLoop() {
	if m == nil || m.store == nil || m.refreshInterval <= 0 {
		return
	}
	m.startOnce.Do(func() {
		stopCh := make(chan struct{})
		doneCh := make(chan struct{})
		m.mu.Lock()
		m.stopCh = stopCh
		m.doneCh = doneCh
		m.mu.Unlock()
		go func() {
			defer close(doneCh)
			ticker := time.NewTicker(m.refreshInterval)
			defer ticker.Stop()
			for {
				select {
				case <-stopCh:
					return
				case <-ticker.C:
					m.runSyncTick()
				}
			}
		}()
	})
}

func (m *aiManager) runSyncTick() {
	defer func() {
		if r := recover(); r != nil && m.logger != nil {
			m.logger.Error("AI settings sync loop recovered from panic", "panic", r, "stack", string(debug.Stack()))
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, _ = m.refreshFromStore(ctx)
}

// Close stops the background HA sync loop and waits for it to exit.
func (m *aiManager) Close(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	stopCh := m.stopCh
	doneCh := m.doneCh
	m.mu.RUnlock()
	if stopCh == nil {
		return nil
	}
	m.stopOnce.Do(func() { close(stopCh) })
	select {
	case <-doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// snapshot returns an immutable copy of the current runtime configuration.
func (m *aiManager) snapshot() aiSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.current
}

// loadFromStore (re)builds the runtime state from the persisted row. Called at
// startup (dynamic mode) and by the HA refresh loop. Never returns an error:
// an unreadable AI config must not block a monitoring platform.
func (m *aiManager) loadFromStore(ctx context.Context) {
	_, _, _ = m.refreshFromStore(ctx)
}

// Return the saved row and its active snapshot under the same writer lock.
// Connectivity checks must never mix credentials and endpoints across revisions.
func (m *aiManager) refreshFromStore(ctx context.Context) (meta.AISettings, aiSnapshot, error) {
	if m == nil || m.store == nil {
		return meta.AISettings{}, aiSnapshot{}, nil
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	stored, ok, err := m.store.GetAISettings(ctx)
	if err != nil {
		if m.logger != nil {
			m.logger.Error("read AI settings failed; keeping last AI snapshot", "error", err)
		}
		return meta.AISettings{}, aiSnapshot{}, err
	}
	m.applyStoredLocked(stored, ok)
	return stored, m.snapshot(), nil
}

func (m *aiManager) applyStoredLocked(stored meta.AISettings, ok bool) {
	m.mu.RLock()
	unchanged := m.hasStored == ok && (!ok || m.stored.Equal(stored)) && !m.lastSync.IsZero()
	m.mu.RUnlock()
	if unchanged {
		m.mu.Lock()
		m.lastSync = m.now()
		m.mu.Unlock()
		return
	}
	snap, err := m.buildFromStored(stored, ok)
	if err != nil && m.logger != nil {
		m.logger.Error("build AI client failed; AI features stay disabled", "error", err)
	}
	m.mu.Lock()
	snap.revision = m.current.revision + 1
	m.current = snap
	m.hasStored = ok
	m.stored = stored
	m.lastSync = m.now()
	m.mu.Unlock()
}

func (m *aiManager) buildFromStored(stored meta.AISettings, ok bool) (aiSnapshot, error) {
	if !ok {
		stored = meta.DefaultAISettings()
	}
	maxTokens := stored.MaxTokens
	if maxTokens <= 0 {
		maxTokens = aiDefaultMaxTokens
	}
	snap := aiSnapshot{
		issueAnalysisRetryCount:            stored.IssueAnalysisRetryCount,
		issueAnalysisContextBudgetBytes:    stored.IssueAnalysisContextBudgetBytes,
		issueAnalysisHistoryRetentionDays:  stored.IssueAnalysisHistoryRetentionDays,
		issueAnalysisMaxOutputTokens:       stored.IssueAnalysisMaxOutputTokens,
		issueAnalysisConnectTimeoutSeconds: stored.IssueAnalysisConnectTimeoutSeconds,
		issueAnalysisTotalTimeoutSeconds:   stored.IssueAnalysisTotalTimeoutSeconds,
		providerSettings:                   map[string]any{},

		enabled:   stored.Enabled,
		provider:  stored.Provider,
		baseURL:   stored.BaseURL,
		model:     stored.Model,
		maxTokens: maxTokens,
		updatedBy: stored.UpdatedBy,
		updatedAt: stored.UpdatedAt.UTC(),
	}
	if err := stored.ValidateIssueAnalysis(); err != nil {
		snap.enabled = false
		return snap, err
	}
	if stored.Provider != "" || len(stored.ProviderSettings) > 0 {
		fields, err := ai.ValidateAndNormalizeProviderSettings(stored.Provider, stored.ProviderSettings)
		if err != nil {
			snap.enabled = false
			return snap, err
		}
		snap.providerSettings = fields
	}
	if !snap.enabled {
		if stored.APIKeyCiphertext != "" {
			if m.box == nil {
				snap.hasKey = true
			} else if decrypted, err := m.box.Decrypt(stored.APIKeyCiphertext); err == nil {
				snap.hasKey = decrypted != ""
			}
		}
		return snap, nil
	}
	apiKey, err := m.decryptAPIKey(stored.APIKeyCiphertext)
	if err != nil {
		snap.enabled = false
		return snap, err
	}
	snap.hasKey = apiKey != ""
	client, err := m.build(ai.Config{
		Provider:  stored.Provider,
		BaseURL:   stored.BaseURL,
		APIKey:    apiKey,
		Model:     stored.Model,
		MaxTokens: maxTokens,
		Timeout:   m.timeout,
		Outbound:  m.outbound,
	})
	if err != nil {
		snap.enabled = false
		return snap, err
	}
	snap.client = m.wrapClient(client, stored.Provider, stored.Model)
	return snap, nil
}

func (m *aiManager) decryptAPIKey(ciphertext string) (string, error) {
	if ciphertext == "" {
		return "", nil
	}
	if m.box == nil {
		return "", errors.New("encryption is unavailable")
	}
	key, err := m.box.Decrypt(ciphertext)
	if err != nil {
		return "", errors.New("decrypt AI API key failed")
	}
	return key, nil
}

// ---- Gateway accessors ----------------------------------------------------

func (g *Gateway) aiState() aiSnapshot {
	if g.ai == nil {
		return aiSnapshot{}
	}
	return g.ai.snapshot()
}

// ---- Admin settings API ---------------------------------------------------

// A pointer alone cannot distinguish a missing JSON field from an explicit null.
type optionalNullable[T any] struct {
	Set   bool
	Value *T
}

func (v *optionalNullable[T]) UnmarshalJSON(data []byte) error {
	v.Set = true
	return json.Unmarshal(data, &v.Value)
}

// Fields with a required value may be omitted in a partial update.
type optionalValue[T any] struct {
	Set   bool
	Value T
}

func (v *optionalValue[T]) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return errors.New("field cannot be null")
	}
	v.Set = true
	return json.Unmarshal(data, &v.Value)
}

type aiSettingsWire struct {
	IssueAnalysisRetryCount            optionalValue[int]            `json:"issue_analysis_retry_count"`
	IssueAnalysisContextBudgetBytes    optionalValue[int]            `json:"issue_analysis_context_budget_bytes"`
	IssueAnalysisHistoryRetentionDays  optionalNullable[int]         `json:"issue_analysis_history_retention_days"`
	IssueAnalysisMaxOutputTokens       optionalNullable[int64]       `json:"issue_analysis_max_output_tokens"`
	IssueAnalysisConnectTimeoutSeconds optionalValue[int]            `json:"issue_analysis_connect_timeout_seconds"`
	IssueAnalysisTotalTimeoutSeconds   optionalValue[int]            `json:"issue_analysis_total_timeout_seconds"`
	ProviderSettings                   optionalValue[map[string]any] `json:"provider_settings"`

	Enabled          *bool   `json:"enabled"`
	Provider         *string `json:"provider"`
	BaseURL          *string `json:"base_url"`
	Model            *string `json:"model"`
	APIKey           *string `json:"api_key"`
	MaxTokens        *int    `json:"max_tokens"`
	ClearAPIKey      bool    `json:"clear_api_key"`
	ExpectedRevision *uint64 `json:"expected_revision"`
}

func (m *aiManager) aiSettingsResponse(snap aiSnapshot) fiber.Map {
	return fiber.Map{
		"issue_analysis_retry_count":                         snap.issueAnalysisRetryCount,
		"issue_analysis_context_budget_bytes":                snap.issueAnalysisContextBudgetBytes,
		"issue_analysis_inherited_history_retention_seconds": int64(m.defaultHistoryRetention / time.Second),
		"issue_analysis_history_retention_days":              snap.issueAnalysisHistoryRetentionDays,
		"issue_analysis_max_output_tokens":                   snap.issueAnalysisMaxOutputTokens,
		"issue_analysis_connect_timeout_seconds":             snap.issueAnalysisConnectTimeoutSeconds,
		"issue_analysis_total_timeout_seconds":               snap.issueAnalysisTotalTimeoutSeconds,
		"provider_settings":                                  snap.providerSettings,
		"provider_field_specs":                               ai.AllProviderFieldSpecs(),
		"enabled":                                            snap.enabled,
		"provider":                                           snap.provider,
		"base_url":                                           snap.baseURL,
		"model":                                              snap.model,
		"max_tokens":                                         snap.maxTokens,
		"has_api_key":                                        snap.hasKey,
		"source":                                             "database",
		"updated_by":                                         snap.updatedBy,
		"revision":                                           snap.revision,
	}
}

func (g *Gateway) aiSettingsGet(c fiber.Ctx) error {
	m := g.ai
	if m == nil || m.store == nil {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{
			"error": "AI settings are managed by the server configuration",
		})
	}
	_, _, _ = m.refreshFromStore(c.Context())
	return c.JSON(m.aiSettingsResponse(m.snapshot()))
}

func (g *Gateway) aiSettingsPut(c fiber.Ctx) error {
	m := g.ai
	if m == nil || m.store == nil {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{
			"error": "AI settings are managed by the server configuration",
		})
	}
	var body aiSettingsWire
	audit := auditEvent{
		Action:     "ai_settings.update",
		TargetType: "ai_settings",
	}
	defer func() {
		if !audit.Success && audit.FailureReason == "" {
			audit.FailureReason = "update_failed"
		}
		g.auditManagement(c, audit)
	}()
	if err := c.Bind().Body(&body); err != nil {
		audit.FailureReason = "invalid_request"
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid request body"})
	}
	if body.APIKey != nil && strings.IndexFunc(*body.APIKey, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		audit.FailureReason = "invalid_api_key"
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid API key"})
	}
	if body.ClearAPIKey && body.APIKey != nil && strings.TrimSpace(*body.APIKey) != "" {
		audit.FailureReason = "conflicting_api_key_params"
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "api_key and clear_api_key cannot both be set",
		})
	}
	audit.ChangedFields = aiSettingsChangedFields(body)
	actor := ""
	if user, ok := c.Locals(userLocal).(meta.UserInfo); ok {
		actor = strings.Clone(user.Username)
	}

	var sealedKey string
	var hasNewKey bool
	if !body.ClearAPIKey && body.APIKey != nil && strings.TrimSpace(*body.APIKey) != "" {
		if m.box == nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "encryption is unavailable"})
		}
		var sealErr error
		sealedKey, sealErr = m.box.Encrypt(strings.TrimSpace(*body.APIKey))
		if sealErr != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "encrypt API key failed"})
		}
		hasNewKey = true
	}

	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	casStore, hasCAS := m.store.(aiSettingsCASStore)
	disableStore, hasDisable := m.store.(aiSettingsCASDisableStore)
	for attempt := 0; attempt < aiSettingsCASRetries; attempt++ {
		// Merge with the persisted row: absent fields keep their stored values.
		// The merged values outlive this request in the running snapshot and AI
		// client, so copy them: BodyParser fills form-encoded fields with strings
		// that borrow Fiber's reusable request buffer.
		stored, ok, err := m.store.GetAISettings(c.Context())
		if err != nil {
			return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "read AI settings failed"})
		}
		m.applyStoredLocked(stored, ok)
		currentSnap := m.snapshot()
		if body.ExpectedRevision != nil && *body.ExpectedRevision != currentSnap.revision {
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{
				"error":    "AI settings were modified concurrently",
				"revision": currentSnap.revision,
			})
		}

		next := stored
		if !ok {
			next = meta.DefaultAISettings()
		}
		if body.Enabled != nil {
			next.Enabled = *body.Enabled
		}
		if body.Provider != nil {
			next.Provider = strings.ToLower(strings.Clone(strings.TrimSpace(*body.Provider)))
		}
		if body.BaseURL != nil {
			next.BaseURL = strings.Clone(strings.TrimSpace(*body.BaseURL))
		}
		if body.Model != nil {
			next.Model = strings.Clone(strings.TrimSpace(*body.Model))
		}
		if body.MaxTokens != nil {
			next.MaxTokens = *body.MaxTokens
		}

		if body.IssueAnalysisRetryCount.Set {
			next.IssueAnalysisRetryCount = body.IssueAnalysisRetryCount.Value
		}
		if body.IssueAnalysisContextBudgetBytes.Set {
			next.IssueAnalysisContextBudgetBytes = body.IssueAnalysisContextBudgetBytes.Value
		}
		if body.IssueAnalysisHistoryRetentionDays.Set {
			next.IssueAnalysisHistoryRetentionDays = body.IssueAnalysisHistoryRetentionDays.Value
		}
		if body.IssueAnalysisMaxOutputTokens.Set {
			next.IssueAnalysisMaxOutputTokens = body.IssueAnalysisMaxOutputTokens.Value
		}
		if body.IssueAnalysisConnectTimeoutSeconds.Set {
			next.IssueAnalysisConnectTimeoutSeconds = body.IssueAnalysisConnectTimeoutSeconds.Value
		}
		if body.IssueAnalysisTotalTimeoutSeconds.Set {
			next.IssueAnalysisTotalTimeoutSeconds = body.IssueAnalysisTotalTimeoutSeconds.Value
		}
		if body.ProviderSettings.Set {
			next.ProviderSettings = body.ProviderSettings.Value
		} else if !strings.EqualFold(strings.TrimSpace(stored.Provider), next.Provider) {
			next.ProviderSettings = ai.DefaultProviderSettings(next.Provider)
		}

		// Key lifecycle: explicit new key replaces; clear_api_key empties;
		// otherwise the stored ciphertext is kept only when the target provider
		// and effective base URL are unchanged.
		if body.ClearAPIKey {
			next.APIKeyCiphertext = ""
		} else if hasNewKey {
			next.APIKeyCiphertext = sealedKey
		} else if ok && stored.APIKeyCiphertext != "" && aiTargetEndpointChanged(stored, next) {
			audit.FailureReason = "api_key_required_for_endpoint_change"
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
				"error": "API key must be re-entered or cleared when changing AI provider or base_url",
			})
		}

		if err := validateAISettings(next, m, body.BaseURL != nil); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": outbound.SanitizeError(err)})
		}

		next.UpdatedAt = m.now().UTC().Truncate(time.Microsecond)
		if ok {
			prevAt := stored.UpdatedAt.UTC().Truncate(time.Microsecond)
			if !next.UpdatedAt.After(prevAt) {
				next.UpdatedAt = prevAt.Add(time.Microsecond)
			}
		}
		next.UpdatedBy = actor

		// Build the client before persisting: invalid configurations must not be
		// saved, so the running state can never be worse than the stored state.
		snap, err := m.buildFromStored(next, true)
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": outbound.SanitizeError(err)})
		}

		next.ProviderSettings = snap.providerSettings
		if hasCAS || (!next.Enabled && hasDisable) {
			var expected *meta.AISettings
			if ok {
				cp := stored
				expected = &cp
			}
			var swapped bool
			var casErr error
			if !next.Enabled && hasDisable {
				swapped, _, casErr = disableStore.CompareAndSwapAISettingsAndCancelIssueAIJobs(
					c.Context(),
					expected,
					next,
					meta.IssueAITerminalReasonAIDisabled,
				)
				if errors.Is(casErr, meta.ErrIssueAIRetryableDeadlock) && attempt+1 < aiSettingsCASRetries {
					continue
				}
			} else {
				swapped, casErr = casStore.CompareAndSwapAISettings(c.Context(), expected, next)
			}
			if casErr != nil {
				return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "save AI settings failed"})
			}
			if !swapped {
				if body.ExpectedRevision != nil {
					m.refreshLocked(c.Context())
					return c.Status(fiber.StatusConflict).JSON(fiber.Map{
						"error":    "AI settings were modified concurrently",
						"revision": m.snapshot().revision,
					})
				}
				continue
			}
		} else if err := m.store.UpsertAISettings(c.Context(), next); err != nil {
			return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "save AI settings failed"})
		}

		if !next.Enabled {
			g.notifyGlobalAIDisabled()
		}
		m.mu.Lock()
		snap.revision = m.current.revision + 1
		m.current = snap
		m.hasStored = true
		m.stored = next
		m.lastSync = m.now()
		m.mu.Unlock()
		audit.TargetName = snap.provider
		audit.Success = true
		if m.logger != nil {
			m.logger.Info("AI settings updated",
				"enabled", snap.enabled,
				"provider", snap.provider,
				"model", snap.model,
				"revision", snap.revision,
				"by", snap.updatedBy)
		}
		return c.JSON(m.aiSettingsResponse(snap))
	}
	return c.Status(fiber.StatusConflict).JSON(fiber.Map{
		"error":    "AI settings were modified concurrently; retry",
		"revision": m.snapshot().revision,
	})
}

func aiSettingsChangedFields(body aiSettingsWire) []string {
	changed := make([]string, 0, 13)
	if body.IssueAnalysisRetryCount.Set {
		changed = append(changed, "issue_analysis_retry_count")
	}
	if body.IssueAnalysisContextBudgetBytes.Set {
		changed = append(changed, "issue_analysis_context_budget_bytes")
	}
	if body.IssueAnalysisHistoryRetentionDays.Set {
		changed = append(changed, "issue_analysis_history_retention_days")
	}
	if body.IssueAnalysisMaxOutputTokens.Set {
		changed = append(changed, "issue_analysis_max_output_tokens")
	}
	if body.IssueAnalysisConnectTimeoutSeconds.Set {
		changed = append(changed, "issue_analysis_connect_timeout_seconds")
	}
	if body.IssueAnalysisTotalTimeoutSeconds.Set {
		changed = append(changed, "issue_analysis_total_timeout_seconds")
	}
	if body.ProviderSettings.Set {
		changed = append(changed, "provider_settings")
	}

	if body.Enabled != nil {
		changed = append(changed, "enabled")
	}
	if body.Provider != nil {
		changed = append(changed, "provider")
	}
	if body.BaseURL != nil {
		changed = append(changed, "base_url")
	}
	if body.Model != nil {
		changed = append(changed, "model")
	}
	if body.MaxTokens != nil {
		changed = append(changed, "max_tokens")
	}
	if body.ClearAPIKey || (body.APIKey != nil && strings.TrimSpace(*body.APIKey) != "") {
		changed = append(changed, "api_key")
	}
	return changed
}

func (m *aiManager) refreshLocked(ctx context.Context) {
	stored, ok, err := m.store.GetAISettings(ctx)
	if err != nil {
		return
	}
	m.applyStoredLocked(stored, ok)
}

func providerRequiresAPIKey(provider string) bool {
	return provider != "ollama"
}

func canonicalAIBaseURL(provider, rawBaseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(rawBaseURL), "/")
	if trimmed == "" {
		trimmed = ai.DefaultProviderBaseURL(provider)
	}
	return trimmed
}

func aiTargetEndpointChanged(prev, next meta.AISettings) bool {
	prevProvider := strings.ToLower(strings.TrimSpace(prev.Provider))
	nextProvider := strings.ToLower(strings.TrimSpace(next.Provider))
	if prevProvider != nextProvider {
		return true
	}
	return canonicalAIBaseURL(prevProvider, prev.BaseURL) != canonicalAIBaseURL(nextProvider, next.BaseURL)
}

func validateAISettings(s meta.AISettings, m *aiManager, validateBaseURL bool) error {
	if _, ok := ai.ProviderProtocol(s.Provider); !ok && (s.Enabled || s.Provider != "") {
		return errors.New("unsupported AI provider")
	}
	if s.MaxTokens < 0 {
		return errors.New("max_tokens must not be negative")
	}
	if !s.Enabled {
		if validateBaseURL && s.BaseURL != "" {
			if _, err := outbound.ValidateURL(s.BaseURL, m.outbound); err != nil {
				return fmt.Errorf("invalid base_url: %w", err)
			}
		}
		return nil
	}
	if strings.TrimSpace(s.Model) == "" {
		return errors.New("model is required when AI is enabled")
	}
	if providerRequiresAPIKey(s.Provider) && m.box != nil && s.APIKeyCiphertext == "" {
		return errors.New("API key is required when AI is enabled")
	}
	if s.BaseURL != "" {
		if _, err := outbound.ValidateURL(s.BaseURL, m.outbound); err != nil {
			return fmt.Errorf("invalid base_url: %w", err)
		}
	}
	return nil
}
