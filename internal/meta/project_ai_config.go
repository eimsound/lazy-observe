package meta

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const (
	DefaultProjectAIAutomaticDailyLimit int64 = 20
	MinProjectAIAutomaticDailyLimit     int64 = 1
	MaxProjectAIAutomaticDailyLimit     int64 = 10000
)

type ProjectAIConfig struct {
	ProjectID                     int
	AutomaticIssueAnalysisEnabled bool
	AutomaticDailyLimit           int64
	NotifyOnAutomaticAnalysis     bool
	UpdatedAt                     time.Time
	UpdatedBy                     string
}

func DefaultProjectAIConfig(projectID int) ProjectAIConfig {
	return ProjectAIConfig{ProjectID: projectID, AutomaticDailyLimit: DefaultProjectAIAutomaticDailyLimit}
}

func (s *Store) GetProjectAIConfig(ctx context.Context, projectID int) (ProjectAIConfig, error) {
	if projectID <= 0 {
		return ProjectAIConfig{}, errors.New("project ID must be positive")
	}
	// Read project existence and the optional policy in the same snapshot.
	const query = `SELECT COALESCE(c.automatic_issue_analysis_enabled,FALSE), COALESCE(c.automatic_daily_limit,0),
 COALESCE(c.notify_on_automatic_analysis,FALSE), c.updated_at, COALESCE(c.updated_by,'')
 FROM projects p LEFT JOIN project_ai_configs c ON c.project_id=p.id WHERE p.id=?`
	cfg := ProjectAIConfig{ProjectID: projectID}
	var updated sql.NullTime
	err := s.db.QueryRowContext(ctx, bind(s.dialect, query), projectID).Scan(&cfg.AutomaticIssueAnalysisEnabled,
		&cfg.AutomaticDailyLimit, &cfg.NotifyOnAutomaticAnalysis, &updated, &cfg.UpdatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return ProjectAIConfig{}, &NotFoundError{Label: "project"}
	}
	if err != nil {
		return ProjectAIConfig{}, err
	}
	if !updated.Valid {
		return DefaultProjectAIConfig(projectID), nil
	}
	cfg.UpdatedAt = updated.Time.UTC()
	return cfg, nil
}

func (s *Store) UpsertProjectAIConfig(ctx context.Context, cfg ProjectAIConfig) (ProjectAIConfig, error) {
	return s.PatchProjectAIConfig(ctx, ProjectAIConfigPatch{
		ProjectID: cfg.ProjectID, AutomaticIssueAnalysisEnabled: &cfg.AutomaticIssueAnalysisEnabled,
		AutomaticDailyLimit: &cfg.AutomaticDailyLimit, NotifyOnAutomaticAnalysis: &cfg.NotifyOnAutomaticAnalysis,
		UpdatedAt: cfg.UpdatedAt, UpdatedBy: cfg.UpdatedBy,
	})
}

// ProjectAIConfigPatch leaves nil policy fields unchanged, using defaults on first insert.
type ProjectAIConfigPatch struct {
	ProjectID                     int
	AutomaticIssueAnalysisEnabled *bool
	AutomaticDailyLimit           *int64
	NotifyOnAutomaticAnalysis     *bool
	UpdatedAt                     time.Time
	UpdatedBy                     string
}

// PatchProjectAIConfig merges partial writes against the row locked by ON CONFLICT.
func (s *Store) PatchProjectAIConfig(ctx context.Context, cfg ProjectAIConfigPatch) (ProjectAIConfig, error) {
	if cfg.ProjectID <= 0 {
		return ProjectAIConfig{}, errors.New("project ID must be positive")
	}
	if limit := cfg.AutomaticDailyLimit; limit != nil && (*limit < MinProjectAIAutomaticDailyLimit ||
		*limit > MaxProjectAIAutomaticDailyLimit) {
		return ProjectAIConfig{}, errors.New("automatic_daily_limit must be between 1 and 10000")
	}
	if cfg.UpdatedAt.IsZero() {
		cfg.UpdatedAt = time.Now()
	}
	cfg.UpdatedAt = cfg.UpdatedAt.UTC().Truncate(time.Microsecond)
	const query = `INSERT INTO project_ai_configs (project_id, automatic_issue_analysis_enabled, automatic_daily_limit,
 notify_on_automatic_analysis, updated_at, updated_by) VALUES (?, COALESCE(?,FALSE), COALESCE(?,CAST(? AS BIGINT)), COALESCE(?,FALSE), ?, ?)
 ON CONFLICT (project_id) DO UPDATE SET
 automatic_issue_analysis_enabled=COALESCE(?,project_ai_configs.automatic_issue_analysis_enabled),
 automatic_daily_limit=COALESCE(?,project_ai_configs.automatic_daily_limit), notify_on_automatic_analysis=COALESCE(?,project_ai_configs.notify_on_automatic_analysis),
 updated_at=excluded.updated_at, updated_by=excluded.updated_by
 RETURNING project_id, automatic_issue_analysis_enabled, automatic_daily_limit, notify_on_automatic_analysis,
 updated_at, updated_by`
	var saved ProjectAIConfig
	err := s.db.QueryRowContext(ctx, bind(s.dialect, query), cfg.ProjectID, cfg.AutomaticIssueAnalysisEnabled,
		cfg.AutomaticDailyLimit, DefaultProjectAIAutomaticDailyLimit, cfg.NotifyOnAutomaticAnalysis, cfg.UpdatedAt, cfg.UpdatedBy,
		cfg.AutomaticIssueAnalysisEnabled, cfg.AutomaticDailyLimit, cfg.NotifyOnAutomaticAnalysis).
		Scan(
			&saved.ProjectID, &saved.AutomaticIssueAnalysisEnabled, &saved.AutomaticDailyLimit, &saved.NotifyOnAutomaticAnalysis,
			&saved.UpdatedAt, &saved.UpdatedBy)
	if isForeignKeyViolation(err) {
		return ProjectAIConfig{}, &NotFoundError{Label: "project"}
	}
	if err != nil {
		return ProjectAIConfig{}, err
	}
	saved.UpdatedAt = saved.UpdatedAt.UTC()
	return saved, nil
}
