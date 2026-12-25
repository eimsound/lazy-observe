package meta

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"

	"entgo.io/ent/dialect"

	"github.com/eimsound/lazy-observe/internal/ai"
)

// aiSettingsRowID is the fixed id of the single AI settings row. The CHECK
// constraint in the migration enforces the single-row invariant at the schema
// level; the store upserts onto this id.
const aiSettingsRowID = 1

const (
	MinIssueAnalysisRetryCount                      = 0
	MaxIssueAnalysisRetryCount                      = 5
	DefaultIssueAnalysisRetryCount                  = 1
	MinIssueAnalysisContextBudgetBytes              = 4096
	MaxIssueAnalysisContextBudgetBytes              = 1048576
	DefaultIssueAnalysisContextBudgetBytes          = 24576
	MinIssueAnalysisHistoryRetentionDays            = 1
	MaxIssueAnalysisHistoryRetentionDays            = 365
	MinIssueAnalysisMaxOutputTokens           int64 = 1024
	MaxIssueAnalysisMaxOutputTokens           int64 = 1000000
	MinIssueAnalysisConnectTimeoutSeconds           = 1
	MaxIssueAnalysisConnectTimeoutSeconds           = 60
	DefaultIssueAnalysisConnectTimeoutSeconds       = 3
	MinIssueAnalysisTotalTimeoutSeconds             = 30
	MaxIssueAnalysisTotalTimeoutSeconds             = 3600
	DefaultIssueAnalysisTotalTimeoutSeconds         = 300
)

// AISettings is the runtime AI configuration row. APIKeyCiphertext holds the
// encrypted BYO key; the plaintext key never reaches the metadata database.
type AISettings struct {
	Enabled                            bool
	Provider                           string
	BaseURL                            string
	Model                              string
	APIKeyCiphertext                   string
	MaxTokens                          int
	IssueAnalysisRetryCount            int
	IssueAnalysisContextBudgetBytes    int
	IssueAnalysisHistoryRetentionDays  *int
	IssueAnalysisMaxOutputTokens       *int64
	IssueAnalysisConnectTimeoutSeconds int
	IssueAnalysisTotalTimeoutSeconds   int
	ProviderSettings                   map[string]any
	UpdatedAt                          time.Time
	UpdatedBy                          string
}

func DefaultAISettings() AISettings {
	return AISettings{
		IssueAnalysisRetryCount:            DefaultIssueAnalysisRetryCount,
		IssueAnalysisContextBudgetBytes:    DefaultIssueAnalysisContextBudgetBytes,
		IssueAnalysisConnectTimeoutSeconds: DefaultIssueAnalysisConnectTimeoutSeconds,
		IssueAnalysisTotalTimeoutSeconds:   DefaultIssueAnalysisTotalTimeoutSeconds,
		ProviderSettings:                   map[string]any{},
	}
}

// ValidateIssueAnalysis checks the explicit limits, including when AI is disabled.
func (a AISettings) ValidateIssueAnalysis() error {
	if v := a.IssueAnalysisRetryCount; v < MinIssueAnalysisRetryCount || v > MaxIssueAnalysisRetryCount {
		return errors.New("issue_analysis_retry_count must be between 0 and 5")
	}
	if v := a.IssueAnalysisContextBudgetBytes; v < MinIssueAnalysisContextBudgetBytes ||
		v > MaxIssueAnalysisContextBudgetBytes {
		return errors.New("issue_analysis_context_budget_bytes must be between 4096 and 1048576")
	}
	if v := a.IssueAnalysisHistoryRetentionDays; v != nil &&
		(*v < MinIssueAnalysisHistoryRetentionDays || *v > MaxIssueAnalysisHistoryRetentionDays) {
		return errors.New("issue_analysis_history_retention_days must be between 1 and 365")
	}
	if v := a.IssueAnalysisMaxOutputTokens; v != nil &&
		(*v < MinIssueAnalysisMaxOutputTokens || *v > MaxIssueAnalysisMaxOutputTokens) {
		return errors.New("issue_analysis_max_output_tokens must be between 1024 and 1000000")
	}
	if v := a.IssueAnalysisConnectTimeoutSeconds; v < MinIssueAnalysisConnectTimeoutSeconds ||
		v > MaxIssueAnalysisConnectTimeoutSeconds {
		return errors.New("issue_analysis_connect_timeout_seconds must be between 1 and 60")
	}
	if v := a.IssueAnalysisTotalTimeoutSeconds; v < MinIssueAnalysisTotalTimeoutSeconds ||
		v > MaxIssueAnalysisTotalTimeoutSeconds {
		return errors.New("issue_analysis_total_timeout_seconds must be between 30 and 3600")
	}
	return nil
}

// Older callers omit the positive limits. A zero retry count is intentional.
func (a AISettings) withDefaults() AISettings {
	if a.IssueAnalysisContextBudgetBytes == 0 {
		a.IssueAnalysisContextBudgetBytes = DefaultIssueAnalysisContextBudgetBytes
	}
	if a.IssueAnalysisConnectTimeoutSeconds == 0 {
		a.IssueAnalysisConnectTimeoutSeconds = DefaultIssueAnalysisConnectTimeoutSeconds
	}
	if a.IssueAnalysisTotalTimeoutSeconds == 0 {
		a.IssueAnalysisTotalTimeoutSeconds = DefaultIssueAnalysisTotalTimeoutSeconds
	}
	if a.ProviderSettings == nil {
		a.ProviderSettings = map[string]any{}
	}
	return a
}

// nextMonotonicAISettingsUpdatedAt normalizes candidate to UTC microsecond
// precision (defaulting to the current UTC clock when zero) and ensures it
// advances strictly past previous when previous is non-nil.
func nextMonotonicAISettingsUpdatedAt(previous *time.Time, candidate time.Time) time.Time {
	if candidate.IsZero() {
		candidate = time.Now().UTC()
	}
	next := candidate.UTC().Truncate(time.Microsecond)
	if previous != nil {
		curAt := previous.UTC().Truncate(time.Microsecond)
		if !next.After(curAt) {
			return curAt.Add(time.Microsecond)
		}
	}
	return next
}

const aiSettingsColumns = `enabled, provider, base_url, model, api_key_ciphertext, max_tokens,
 issue_analysis_retry_count, issue_analysis_context_budget_bytes, issue_analysis_history_retention_days,
 issue_analysis_max_output_tokens, issue_analysis_connect_timeout_seconds, issue_analysis_total_timeout_seconds,
 provider_settings, updated_at, updated_by`

const selectAISettings = "SELECT " + aiSettingsColumns + " FROM ai_settings WHERE id = ?"
const insertAISettings = "INSERT INTO ai_settings (id, " + aiSettingsColumns + `)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (id) `

const replaceAISettings = insertAISettings + `DO UPDATE SET
 enabled=excluded.enabled, provider=excluded.provider, base_url=excluded.base_url, model=excluded.model,
 api_key_ciphertext=excluded.api_key_ciphertext, max_tokens=excluded.max_tokens,
 issue_analysis_retry_count=excluded.issue_analysis_retry_count,
 issue_analysis_context_budget_bytes=excluded.issue_analysis_context_budget_bytes,
 issue_analysis_history_retention_days=excluded.issue_analysis_history_retention_days,
 issue_analysis_max_output_tokens=excluded.issue_analysis_max_output_tokens,
 issue_analysis_connect_timeout_seconds=excluded.issue_analysis_connect_timeout_seconds,
 issue_analysis_total_timeout_seconds=excluded.issue_analysis_total_timeout_seconds,
 provider_settings=excluded.provider_settings, updated_at=excluded.updated_at, updated_by=excluded.updated_by`

// Scan into fresh pointers and decode a new map for each read on both dialects.
func scanAISettings(row *sql.Row) (AISettings, bool, error) {
	var a AISettings
	var raw []byte
	err := row.Scan(&a.Enabled, &a.Provider, &a.BaseURL, &a.Model, &a.APIKeyCiphertext, &a.MaxTokens,
		&a.IssueAnalysisRetryCount, &a.IssueAnalysisContextBudgetBytes, &a.IssueAnalysisHistoryRetentionDays,
		&a.IssueAnalysisMaxOutputTokens, &a.IssueAnalysisConnectTimeoutSeconds, &a.IssueAnalysisTotalTimeoutSeconds,
		&raw, &a.UpdatedAt, &a.UpdatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return AISettings{}, false, nil
	}
	if err != nil {
		return AISettings{}, false, err
	}
	if err := json.Unmarshal(raw, &a.ProviderSettings); err != nil {
		return AISettings{}, false, err
	}
	a.UpdatedAt = a.UpdatedAt.UTC()
	return a, true, nil
}

func (s *Store) GetAISettings(ctx context.Context) (AISettings, bool, error) {
	return scanAISettings(s.db.QueryRowContext(ctx, bind(s.dialect, selectAISettings), aiSettingsRowID))
}

func (a AISettings) encodeProviderSettings() (string, error) {
	if err := a.ValidateIssueAnalysis(); err != nil {
		return "", err
	}
	if len(a.ProviderSettings) > 0 {
		if _, err := ai.ValidateAndNormalizeProviderSettings(a.Provider, a.ProviderSettings); err != nil {
			return "", err
		}
	}
	data, err := json.Marshal(a.ProviderSettings)
	return string(data), err
}

func (a AISettings) values(settings string) []any {
	return []any{aiSettingsRowID, a.Enabled, a.Provider, a.BaseURL, a.Model, a.APIKeyCiphertext, a.MaxTokens,
		a.IssueAnalysisRetryCount, a.IssueAnalysisContextBudgetBytes, a.IssueAnalysisHistoryRetentionDays,
		a.IssueAnalysisMaxOutputTokens, a.IssueAnalysisConnectTimeoutSeconds, a.IssueAnalysisTotalTimeoutSeconds,
		settings, a.UpdatedAt, a.UpdatedBy}
}

func (s *Store) UpsertAISettings(ctx context.Context, settings AISettings) error {
	settings = settings.withDefaults()
	encoded, err := settings.encodeProviderSettings()
	if err != nil {
		return err
	}
	s.aiSettingsMu.Lock()
	defer s.aiSettingsMu.Unlock()
	settings.UpdatedAt = nextMonotonicAISettingsUpdatedAt(nil, settings.UpdatedAt)
	_, err = s.db.ExecContext(ctx, bind(s.dialect, replaceAISettings), settings.values(encoded)...)
	return err
}

// CompareAndSwapAISettings returns false on conflict. A nil expected row
// requires an insert, including when another replica races the first write.
func (s *Store) CompareAndSwapAISettings(ctx context.Context, expected *AISettings, next AISettings) (bool, error) {
	swapped, _, err := s.compareAndSwapAISettings(ctx, expected, next, "")
	return swapped, err
}

// CompareAndSwapAISettingsAndCancelIssueAIJobs commits a disabled settings
// snapshot and cancellation of all outstanding jobs as a single write.
func (s *Store) CompareAndSwapAISettingsAndCancelIssueAIJobs(
	ctx context.Context,
	expected *AISettings,
	next AISettings,
	terminalReason string,
) (swapped bool, cancelled CancelAllIssueAIJobsResult, retErr error) {
	if next.Enabled || strings.TrimSpace(terminalReason) == "" {
		return false, cancelled, ErrIssueAIInvalidInput
	}
	if err := validateIssueAIText(terminalReason); err != nil {
		return false, cancelled, err
	}
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "CompareAndSwapAISettingsAndCancelIssueAIJobs", 0, retErr)
	}()
	return s.compareAndSwapAISettings(ctx, expected, next, terminalReason)
}

func (s *Store) compareAndSwapAISettings(
	ctx context.Context,
	expected *AISettings,
	next AISettings,
	terminalReason string,
) (bool, CancelAllIssueAIJobsResult, error) {
	var cancelled CancelAllIssueAIJobsResult
	next = next.withDefaults()
	encoded, err := next.encodeProviderSettings()
	if err != nil {
		return false, CancelAllIssueAIJobsResult{}, err
	}
	s.aiSettingsMu.Lock()
	defer s.aiSettingsMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, CancelAllIssueAIJobsResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	query := selectAISettings
	if s.dialect == dialect.Postgres {
		query += " FOR UPDATE"
	} else {
		// Reserve the SQLite writer before reading the CAS snapshot. Upgrading
		// a read transaction can fail immediately when a creator holds the lock.
		if _, err := tx.ExecContext(ctx, "UPDATE ai_settings SET updated_at = updated_at WHERE id = 1"); err != nil {
			return false, cancelled, err
		}
	}
	current, exists, err := scanAISettings(tx.QueryRowContext(ctx, bind(s.dialect, query), aiSettingsRowID))
	if err != nil {
		return false, CancelAllIssueAIJobsResult{}, err
	}
	if exists != (expected != nil) || (exists && !sameAISettingsRow(current, *expected)) {
		return false, CancelAllIssueAIJobsResult{}, nil
	}

	write := insertAISettings + "DO NOTHING"
	var previous *time.Time
	if exists {
		write = replaceAISettings
		previous = &current.UpdatedAt
	}
	next.UpdatedAt = nextMonotonicAISettingsUpdatedAt(previous, next.UpdatedAt)
	result, err := tx.ExecContext(ctx, bind(s.dialect, write), next.values(encoded)...)
	if err != nil {
		return false, CancelAllIssueAIJobsResult{}, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return false, CancelAllIssueAIJobsResult{}, err
	}
	if terminalReason != "" {
		cancelled, err = s.CancelAllActiveIssueAIJobsTx(ctx, tx, terminalReason)
		if err != nil {
			return false, CancelAllIssueAIJobsResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, CancelAllIssueAIJobsResult{}, err
	}
	return true, cancelled, nil
}

// Equal compares row values independently of map order, pointer identity
// and the database driver's timestamp location and precision.
func (a AISettings) Equal(b AISettings) bool {
	a.UpdatedAt = a.UpdatedAt.UTC().Truncate(time.Microsecond)
	b.UpdatedAt = b.UpdatedAt.UTC().Truncate(time.Microsecond)
	return reflect.DeepEqual(a, b)
}

func sameAISettingsRow(a, b AISettings) bool {
	return a.withDefaults().Equal(b.withDefaults())
}
