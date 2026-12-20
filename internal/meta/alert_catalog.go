package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	dbent "github.com/eimsound/lazy-observe/internal/db/ent"
	"github.com/eimsound/lazy-observe/internal/db/ent/alertevent"
	"github.com/eimsound/lazy-observe/internal/db/ent/alertrule"
	"github.com/eimsound/lazy-observe/internal/db/ent/inhibitionrule"
	"github.com/eimsound/lazy-observe/internal/db/ent/notificationchannel"
	"github.com/eimsound/lazy-observe/internal/db/ent/project"
	"github.com/eimsound/lazy-observe/internal/db/ent/projectalertconfig"
	"github.com/eimsound/lazy-observe/internal/db/ent/silence"
	"github.com/eimsound/lazy-observe/internal/outbound"
	"github.com/eimsound/lazy-observe/internal/secret"
)

// ErrInvalidProjectChannel reports a missing or cross-project notification
// channel ID referenced by an alert rule or project alert config.
var ErrInvalidProjectChannel = errors.New("notification channel does not belong to project")

type NotificationChannelView struct {
	ID          int
	ProjectID   int
	ProjectSlug string
	Type        string
	Name        string
	Config      map[string]any
	Enabled     bool
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type NotificationChannelCreate struct {
	ProjectSlug string
	Type        string
	Name        string
	Config      map[string]any
	Enabled     *bool
}

type NotificationChannelUpdate struct {
	Type    *string
	Name    *string
	Config  map[string]any
	Enabled *bool
}

type ProjectAlertConfigView struct {
	ProjectID                   int   `json:"project_id"`
	NewIssue                    bool  `json:"new_issue"`
	Regression                  bool  `json:"regression"`
	ErrorRateThresholdPerMinute int   `json:"error_rate_threshold_per_min"`
	ChannelIDs                  []int `json:"channel_ids"`
	Channels                    []NotificationChannelView
}

type ProjectAlertConfigUpdate struct {
	NewIssue                    bool
	Regression                  bool
	ErrorRateThresholdPerMinute int
	ChannelIDs                  []int
}

type SilenceView struct {
	ID          int
	ProjectID   int
	ProjectSlug string
	Matchers    []map[string]string
	StartsAt    time.Time
	EndsAt      time.Time
	Comment     string
	Creator     string
	CreatedAt   time.Time
}

type SilenceCreate struct {
	ProjectSlug string
	Matchers    []map[string]string
	StartsAt    time.Time
	EndsAt      time.Time
	Comment     string
	Creator     string
}

type SilenceUpdate struct {
	Matchers []map[string]string
	StartsAt *time.Time
	EndsAt   *time.Time
	Comment  *string
}

type InhibitionRuleView struct {
	ID             int                 `json:"id,omitempty"`
	ProjectID      int                 `json:"project_id,omitempty"`
	ProjectSlug    string              `json:"-"`
	SourceMatchers []map[string]string `json:"source_matchers,omitempty"`
	TargetMatchers []map[string]string `json:"target_matchers,omitempty"`
	EqualLabels    []string            `json:"equal_labels,omitempty"`
	Enabled        bool                `json:"enabled,omitempty"`
	Comment        string              `json:"comment,omitempty"`
	CreatedAt      time.Time           `json:"created_at,omitempty"`
	UpdatedAt      time.Time           `json:"updated_at,omitempty"`
}

type InhibitionRuleCreate struct {
	ProjectSlug    string
	SourceMatchers []map[string]string
	TargetMatchers []map[string]string
	EqualLabels    []string
	Enabled        *bool
	Comment        string
}

type InhibitionRuleUpdate struct {
	SourceMatchers []map[string]string
	TargetMatchers []map[string]string
	EqualLabels    []string
	Enabled        *bool
	Comment        *string
}

type AlertEventView struct {
	ID             int
	RuleID         int
	RuleName       string
	Fingerprint    string
	Status         string
	Labels         map[string]string
	Annotations    map[string]string
	StartsAt       time.Time
	EndsAt         *time.Time
	LastNotifiedAt *time.Time
	Inhibited      bool
	UpdatedAt      time.Time
}

type AlertEventCreate struct {
	RuleID      int
	Fingerprint string
	Status      string
	Labels      map[string]string
	Annotations map[string]string
	StartsAt    time.Time
	EndsAt      *time.Time
	Inhibited   bool
	UpdatedAt   *time.Time
}

type AlertEventInhibition struct {
	EventID   int
	Inhibited bool
}

const channelConfigCipherPrefix = "enc:v1:"

func (s *Store) ListNotificationChannels(
	ctx context.Context,
	projectSlug string,
) ([]NotificationChannelView, error) {
	rows, err := s.client.NotificationChannel.Query().
		Where(notificationchannel.HasProjectWith(project.SlugEQ(projectSlug))).
		WithProject().
		Order(orderAsc(notificationchannel.FieldID)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	views := make([]NotificationChannelView, 0, len(rows))
	for _, row := range rows {
		view, err := s.notificationChannelView(row, false)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	return views, nil
}

// NotificationChannel loads a notification channel by ID without project slug
// filtering for internal outbox delivery.
func (s *Store) NotificationChannel(ctx context.Context, id int) (NotificationChannelView, error) {
	row, err := s.client.NotificationChannel.Query().
		Where(notificationchannel.IDEQ(id)).
		WithProject().
		Only(ctx)
	if err != nil {
		return NotificationChannelView{}, err
	}
	return s.notificationChannelView(row, true)
}

func (s *Store) NotificationChannelForProject(
	ctx context.Context,
	projectSlug string,
	id int,
) (NotificationChannelView, error) {
	row, err := s.client.NotificationChannel.Query().
		Where(notificationchannel.IDEQ(id), notificationchannel.HasProjectWith(project.SlugEQ(projectSlug))).
		WithProject().
		Only(ctx)
	if err != nil {
		return NotificationChannelView{}, err
	}
	return s.notificationChannelView(row, true)
}

func (s *Store) CreateNotificationChannel(
	ctx context.Context,
	input NotificationChannelCreate,
) (NotificationChannelView, error) {
	projectRow, err := s.client.Project.Query().Where(project.SlugEQ(input.ProjectSlug)).Only(ctx)
	if err != nil {
		return NotificationChannelView{}, err
	}
	sealed, err := sealChannelConfig(s.secretBox.Load(), input.Config)
	if err != nil {
		return NotificationChannelView{}, err
	}
	create := s.client.NotificationChannel.Create().
		SetProjectID(projectRow.ID).
		SetType(notificationchannel.Type(input.Type)).
		SetName(input.Name).
		SetConfig(sealed)
	if input.Enabled != nil {
		create.SetEnabled(*input.Enabled)
	}
	row, err := create.Save(ctx)
	if err != nil {
		return NotificationChannelView{}, err
	}
	row.Edges.Project = projectRow
	return s.notificationChannelView(row, false)
}

func (s *Store) UpdateNotificationChannel(
	ctx context.Context,
	projectSlug string,
	id int,
	input NotificationChannelUpdate,
) (NotificationChannelView, error) {
	projectRow, err := s.client.Project.Query().Where(project.SlugEQ(projectSlug)).Only(ctx)
	if err != nil {
		return NotificationChannelView{}, err
	}
	update := s.client.NotificationChannel.Update().
		Where(notificationchannel.IDEQ(id), notificationchannel.ProjectIDEQ(projectRow.ID))
	if input.Type != nil {
		update.SetType(notificationchannel.Type(*input.Type))
	}
	if input.Name != nil {
		update.SetName(*input.Name)
	}
	if input.Config != nil {
		sealed, err := sealChannelConfig(s.secretBox.Load(), input.Config)
		if err != nil {
			return NotificationChannelView{}, err
		}
		update.SetConfig(sealed)
	}
	if input.Enabled != nil {
		update.SetEnabled(*input.Enabled)
	}
	affected, err := update.Save(ctx)
	if err != nil {
		return NotificationChannelView{}, err
	}
	if affected == 0 {
		return NotificationChannelView{}, &NotFoundError{Label: notificationchannel.Label}
	}
	row, err := s.client.NotificationChannel.Query().
		Where(notificationchannel.IDEQ(id), notificationchannel.ProjectIDEQ(projectRow.ID)).
		WithProject().
		Only(ctx)
	if err != nil {
		return NotificationChannelView{}, err
	}
	return s.notificationChannelView(row, false)
}

func (s *Store) DeleteNotificationChannel(ctx context.Context, projectSlug string, id int) error {
	projectRow, err := s.client.Project.Query().Where(project.SlugEQ(projectSlug)).Only(ctx)
	if err != nil {
		return err
	}
	affected, err := s.client.NotificationChannel.Delete().
		Where(notificationchannel.IDEQ(id), notificationchannel.ProjectIDEQ(projectRow.ID)).
		Exec(ctx)
	if err != nil {
		return err
	}
	if affected == 0 {
		return &NotFoundError{Label: notificationchannel.Label}
	}
	return nil
}

func (s *Store) notificationChannelView(row *dbent.NotificationChannel, strict bool) (NotificationChannelView, error) {
	cfg, err := openChannelConfig(s.secretBox.Load(), row.Config, strict, row.ID)
	if err != nil {
		return NotificationChannelView{}, err
	}
	var projectSlug string
	if row.Edges.Project != nil {
		projectSlug = row.Edges.Project.Slug
	}
	return NotificationChannelView{
		ID:          row.ID,
		ProjectID:   row.ProjectID,
		ProjectSlug: projectSlug,
		Type:        string(row.Type),
		Name:        row.Name,
		Config:      cfg,
		Enabled:     row.Enabled,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}, nil
}

func isSensitiveChannelKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "url" {
		return true
	}
	for _, marker := range []string{"secret", "password", "passwd", "token", "key", "auth", "credential", "cookie"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func sealChannelConfig(box *secret.Box, cfg map[string]any) (map[string]any, error) {
	if cfg == nil {
		return nil, nil
	}
	out := make(map[string]any, len(cfg))
	for k, v := range cfg {
		if k == "headers" {
			if headers, ok := v.(map[string]any); ok {
				sealedHeaders := make(map[string]any, len(headers))
				for hk, hv := range headers {
					sealedVal, err := sealChannelStringValue(box, hv)
					if err != nil {
						return nil, fmt.Errorf("encrypt notification channel header %q: %w", hk, err)
					}
					sealedHeaders[hk] = sealedVal
				}
				out[k] = sealedHeaders
				continue
			}
		}
		if isSensitiveChannelKey(k) {
			sealedVal, err := sealChannelStringValue(box, v)
			if err != nil {
				return nil, fmt.Errorf("encrypt notification channel field %q: %w", k, err)
			}
			out[k] = sealedVal
			continue
		}
		out[k] = v
	}
	return out, nil
}

func sealChannelStringValue(box *secret.Box, value any) (any, error) {
	if box == nil {
		return value, nil
	}
	str, ok := value.(string)
	if !ok || str == "" || strings.HasPrefix(str, channelConfigCipherPrefix) {
		return value, nil
	}
	sealed, err := box.Encrypt(str)
	if err != nil {
		return nil, err
	}
	return channelConfigCipherPrefix + sealed, nil
}

func openChannelConfig(box *secret.Box, cfg map[string]any, strict bool, channelID int) (map[string]any, error) {
	if cfg == nil {
		return nil, nil
	}
	out := make(map[string]any, len(cfg))
	for k, v := range cfg {
		if k == "headers" {
			if headers, ok := v.(map[string]any); ok {
				openedHeaders := make(map[string]any, len(headers))
				for hk, hv := range headers {
					openedVal, err := openChannelStringValue(box, hv, strict, channelID, "headers."+hk)
					if err != nil {
						return nil, err
					}
					openedHeaders[hk] = openedVal
				}
				out[k] = openedHeaders
				continue
			}
		}
		openedVal, err := openChannelStringValue(box, v, strict, channelID, k)
		if err != nil {
			return nil, err
		}
		out[k] = openedVal
	}
	return out, nil
}

func openChannelStringValue(box *secret.Box, value any, strict bool, channelID int, field string) (any, error) {
	str, ok := value.(string)
	if !ok || !strings.HasPrefix(str, channelConfigCipherPrefix) {
		return value, nil
	}
	if box == nil {
		if strict {
			return nil, errors.New("notification channel encryption key is unavailable")
		}
		return outbound.RedactedValue, nil
	}
	plaintext, err := box.Decrypt(strings.TrimPrefix(str, channelConfigCipherPrefix))
	if err != nil {
		if strict {
			return nil, fmt.Errorf("decrypt notification channel %d field %q: %w", channelID, field, err)
		}
		slog.Warn("decrypt notification channel field failed", "channel_id", channelID, "field", field, "error", err)
		return outbound.RedactedValue, nil
	}
	return plaintext, nil
}

func (s *Store) ProjectAlertConfig(ctx context.Context, projectID int) (ProjectAlertConfigView, error) {
	if _, err := s.client.Project.Get(ctx, projectID); err != nil {
		return ProjectAlertConfigView{}, err
	}
	row, err := s.client.ProjectAlertConfig.Query().
		Where(projectalertconfig.ProjectIDEQ(projectID)).
		WithChannels(func(q *dbent.NotificationChannelQuery) {
			q.Where(notificationchannel.ProjectIDEQ(projectID)).WithProject()
		}).
		Only(ctx)
	if IsNotFound(err) {
		return ProjectAlertConfigView{
			ProjectID:  projectID,
			NewIssue:   true,
			Regression: true,
			ChannelIDs: []int{},
			Channels:   []NotificationChannelView{},
		}, nil
	}
	if err != nil {
		return ProjectAlertConfigView{}, err
	}
	return s.projectAlertConfigView(row)
}

func (s *Store) PutProjectAlertConfig(
	ctx context.Context,
	projectID int,
	input ProjectAlertConfigUpdate,
) (ProjectAlertConfigView, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ProjectAlertConfigView{}, fmt.Errorf("begin project alert config update: %w", err)
	}
	defer tx.Rollback()

	var existingProject int
	if err := tx.QueryRowContext(
		ctx,
		bind(s.dialect, `SELECT id FROM projects WHERE id = ?`),
		projectID,
	).Scan(&existingProject); errors.Is(err, sql.ErrNoRows) {
		return ProjectAlertConfigView{}, &NotFoundError{Label: project.Label}
	} else if err != nil {
		return ProjectAlertConfigView{}, fmt.Errorf("verify project for alert config: %w", err)
	}

	channelIDs, err := validateProjectNotificationChannelIDsTx(ctx, tx, s.dialect, projectID, input.ChannelIDs)
	if err != nil {
		return ProjectAlertConfigView{}, err
	}

	var configID int
	upsertQuery := `INSERT INTO project_alert_configs(
			new_issue, regression, error_rate_threshold_per_min, created_at, updated_at, project_id
		) VALUES (?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, ?)
		ON CONFLICT(project_id) DO UPDATE SET
			new_issue = excluded.new_issue,
			regression = excluded.regression,
			error_rate_threshold_per_min = excluded.error_rate_threshold_per_min,
			updated_at = CURRENT_TIMESTAMP
		RETURNING id`
	if err := tx.QueryRowContext(
		ctx,
		bind(s.dialect, upsertQuery),
		input.NewIssue,
		input.Regression,
		input.ErrorRateThresholdPerMinute,
		projectID,
	).Scan(&configID); err != nil {
		return ProjectAlertConfigView{}, fmt.Errorf("upsert project alert config: %w", err)
	}

	if _, err := tx.ExecContext(
		ctx,
		bind(s.dialect, `DELETE FROM project_alert_config_channels WHERE project_alert_config_id = ?`),
		configID,
	); err != nil {
		return ProjectAlertConfigView{}, fmt.Errorf("clear project alert config channels: %w", err)
	}
	for _, channelID := range channelIDs {
		if _, err := tx.ExecContext(
			ctx,
			bind(
				s.dialect,
				`INSERT INTO project_alert_config_channels(project_alert_config_id, notification_channel_id) VALUES (?, ?)`,
			),
			configID,
			channelID,
		); err != nil {
			return ProjectAlertConfigView{}, fmt.Errorf("link project alert config channel %d: %w", channelID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return ProjectAlertConfigView{}, fmt.Errorf("commit project alert config: %w", err)
	}
	return s.ProjectAlertConfig(ctx, projectID)
}

func (s *Store) projectAlertConfigView(row *dbent.ProjectAlertConfig) (ProjectAlertConfigView, error) {
	view := ProjectAlertConfigView{
		ProjectID:                   row.ProjectID,
		NewIssue:                    row.NewIssue,
		Regression:                  row.Regression,
		ErrorRateThresholdPerMinute: row.ErrorRateThresholdPerMin,
		ChannelIDs:                  make([]int, 0, len(row.Edges.Channels)),
		Channels:                    make([]NotificationChannelView, 0, len(row.Edges.Channels)),
	}
	for _, channel := range row.Edges.Channels {
		channelView, err := s.notificationChannelView(channel, false)
		if err != nil {
			return ProjectAlertConfigView{}, err
		}
		view.ChannelIDs = append(view.ChannelIDs, channel.ID)
		view.Channels = append(view.Channels, channelView)
	}
	return view, nil
}

func (s *Store) ProjectAlertPolicy(
	ctx context.Context,
	projectID int,
) (ProjectAlertConfigView, ProjectInfo, error) {
	row, err := s.client.Project.Get(ctx, projectID)
	if err != nil {
		return ProjectAlertConfigView{}, ProjectInfo{}, err
	}
	return s.projectAlertPolicy(ctx, row)
}

func (s *Store) ProjectAlertPolicyBySlug(
	ctx context.Context,
	projectSlug string,
) (ProjectAlertConfigView, ProjectInfo, error) {
	row, err := s.client.Project.Query().Where(project.SlugEQ(projectSlug)).Only(ctx)
	if err != nil {
		return ProjectAlertConfigView{}, ProjectInfo{}, err
	}
	return s.projectAlertPolicy(ctx, row)
}

func (s *Store) projectAlertPolicy(
	ctx context.Context,
	row *dbent.Project,
) (ProjectAlertConfigView, ProjectInfo, error) {
	config, err := s.ProjectAlertConfig(ctx, row.ID)
	if err != nil {
		return ProjectAlertConfigView{}, ProjectInfo{}, err
	}
	return config, ProjectInfo{ID: row.ID, Name: row.Name, Slug: row.Slug}, nil
}

func (s *Store) StormNotificationChannels(
	ctx context.Context,
	projectSlug string,
) ([]NotificationChannelView, ProjectInfo, error) {
	projectRow, err := s.client.Project.Query().Where(project.SlugEQ(projectSlug)).Only(ctx)
	if err != nil {
		return nil, ProjectInfo{}, err
	}
	rules, err := s.client.AlertRule.Query().
		Where(alertrule.EnabledEQ(true), alertrule.ProjectIDEQ(projectRow.ID)).
		WithChannels(func(q *dbent.NotificationChannelQuery) {
			q.Where(notificationchannel.ProjectIDEQ(projectRow.ID)).WithProject()
		}).
		All(ctx)
	if err != nil {
		return nil, ProjectInfo{}, err
	}
	channels := make(map[int]NotificationChannelView)
	for _, rule := range rules {
		for _, channel := range rule.Edges.Channels {
			if channel.ProjectID != projectRow.ID {
				continue
			}
			if channel.Enabled {
				channelView, viewErr := s.notificationChannelView(channel, false)
				if viewErr != nil {
					return nil, ProjectInfo{}, viewErr
				}
				channels[channel.ID] = channelView
			}
		}
	}
	config, err := s.ProjectAlertConfig(ctx, projectRow.ID)
	if err != nil {
		return nil, ProjectInfo{}, err
	}
	for _, channel := range config.Channels {
		if channel.ProjectID != projectRow.ID {
			continue
		}
		if channel.Enabled {
			channels[channel.ID] = channel
		}
	}
	views := make([]NotificationChannelView, 0, len(channels))
	for _, channel := range channels {
		views = append(views, channel)
	}
	return views, ProjectInfo{ID: projectRow.ID, Name: projectRow.Name, Slug: projectRow.Slug}, nil
}

func (s *Store) ListSilences(ctx context.Context, projectSlug string) ([]SilenceView, error) {
	rows, err := s.client.Silence.Query().
		Where(silence.HasProjectWith(project.SlugEQ(projectSlug))).
		WithProject().
		Order(orderAsc(silence.FieldID)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	views := make([]SilenceView, 0, len(rows))
	for _, row := range rows {
		view, err := silenceView(row)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	return views, nil
}

func (s *Store) CreateSilence(ctx context.Context, input SilenceCreate) (SilenceView, error) {
	projectRow, err := s.client.Project.Query().Where(project.SlugEQ(input.ProjectSlug)).Only(ctx)
	if err != nil {
		return SilenceView{}, err
	}
	row, err := s.client.Silence.Create().
		SetProjectID(projectRow.ID).
		SetMatchers(input.Matchers).
		SetStartsAt(input.StartsAt.UTC()).
		SetEndsAt(input.EndsAt.UTC()).
		SetComment(input.Comment).
		SetCreator(input.Creator).
		Save(ctx)
	if err != nil {
		return SilenceView{}, err
	}
	row.Edges.Project = projectRow
	return silenceView(row)
}

func (s *Store) SilenceByID(ctx context.Context, projectSlug string, id int) (SilenceView, error) {
	row, err := s.client.Silence.Query().
		Where(silence.IDEQ(id), silence.HasProjectWith(project.SlugEQ(projectSlug))).
		WithProject().
		Only(ctx)
	if err != nil {
		return SilenceView{}, err
	}
	return silenceView(row)
}

func (s *Store) UpdateSilence(
	ctx context.Context,
	projectSlug string,
	id int,
	input SilenceUpdate,
) (SilenceView, error) {
	row, err := s.client.Silence.Query().
		Where(silence.IDEQ(id), silence.HasProjectWith(project.SlugEQ(projectSlug))).
		WithProject().
		Only(ctx)
	if err != nil {
		return SilenceView{}, err
	}
	update := row.Update()
	if input.Matchers != nil {
		update.SetMatchers(input.Matchers)
	}
	if input.StartsAt != nil {
		update.SetStartsAt(input.StartsAt.UTC())
	}
	if input.EndsAt != nil {
		update.SetEndsAt(input.EndsAt.UTC())
	}
	if input.Comment != nil {
		update.SetComment(*input.Comment)
	}
	if _, err := update.Save(ctx); err != nil {
		return SilenceView{}, err
	}
	row, err = s.client.Silence.Query().
		Where(silence.IDEQ(id), silence.HasProjectWith(project.SlugEQ(projectSlug))).
		WithProject().
		Only(ctx)
	if err != nil {
		return SilenceView{}, err
	}
	return silenceView(row)
}

func (s *Store) DeleteSilence(ctx context.Context, projectSlug string, id int) error {
	row, err := s.client.Silence.Query().
		Where(silence.IDEQ(id), silence.HasProjectWith(project.SlugEQ(projectSlug))).
		Only(ctx)
	if err != nil {
		return err
	}
	return s.client.Silence.DeleteOne(row).Exec(ctx)
}

func silenceView(row *dbent.Silence) (SilenceView, error) {
	projectRow, err := row.Edges.ProjectOrErr()
	if err != nil {
		return SilenceView{}, err
	}
	return SilenceView{
		ID:          row.ID,
		ProjectID:   projectRow.ID,
		ProjectSlug: projectRow.Slug,
		Matchers:    row.Matchers,
		StartsAt:    row.StartsAt,
		EndsAt:      row.EndsAt,
		Comment:     row.Comment,
		Creator:     row.Creator,
		CreatedAt:   row.CreatedAt,
	}, nil
}

func (s *Store) ListInhibitionRules(ctx context.Context, projectSlug string) ([]InhibitionRuleView, error) {
	rows, err := s.client.InhibitionRule.Query().
		Where(inhibitionrule.HasProjectWith(project.SlugEQ(projectSlug))).
		WithProject().
		Order(orderAsc(inhibitionrule.FieldID)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	views := make([]InhibitionRuleView, 0, len(rows))
	for _, row := range rows {
		view, err := inhibitionRuleView(row)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	return views, nil
}

func (s *Store) CreateInhibitionRule(
	ctx context.Context,
	input InhibitionRuleCreate,
) (InhibitionRuleView, error) {
	projectRow, err := s.client.Project.Query().Where(project.SlugEQ(input.ProjectSlug)).Only(ctx)
	if err != nil {
		return InhibitionRuleView{}, err
	}
	create := s.client.InhibitionRule.Create().
		SetProjectID(projectRow.ID).
		SetSourceMatchers(input.SourceMatchers).
		SetTargetMatchers(input.TargetMatchers).
		SetEqualLabels(input.EqualLabels).
		SetComment(input.Comment)
	if input.Enabled != nil {
		create.SetEnabled(*input.Enabled)
	}
	row, err := create.Save(ctx)
	if err != nil {
		return InhibitionRuleView{}, err
	}
	row.Edges.Project = projectRow
	return inhibitionRuleView(row)
}

func (s *Store) UpdateInhibitionRule(
	ctx context.Context,
	projectSlug string,
	id int,
	input InhibitionRuleUpdate,
) (InhibitionRuleView, error) {
	row, err := s.client.InhibitionRule.Query().
		Where(inhibitionrule.IDEQ(id), inhibitionrule.HasProjectWith(project.SlugEQ(projectSlug))).
		WithProject().
		Only(ctx)
	if err != nil {
		return InhibitionRuleView{}, err
	}
	update := row.Update()
	if input.SourceMatchers != nil {
		update.SetSourceMatchers(input.SourceMatchers)
	}
	if input.TargetMatchers != nil {
		update.SetTargetMatchers(input.TargetMatchers)
	}
	if input.EqualLabels != nil {
		update.SetEqualLabels(input.EqualLabels)
	}
	if input.Enabled != nil {
		update.SetEnabled(*input.Enabled)
	}
	if input.Comment != nil {
		update.SetComment(*input.Comment)
	}
	if _, err := update.Save(ctx); err != nil {
		return InhibitionRuleView{}, err
	}
	row, err = s.client.InhibitionRule.Query().
		Where(inhibitionrule.IDEQ(id), inhibitionrule.HasProjectWith(project.SlugEQ(projectSlug))).
		WithProject().
		Only(ctx)
	if err != nil {
		return InhibitionRuleView{}, err
	}
	return inhibitionRuleView(row)
}

func (s *Store) DeleteInhibitionRule(ctx context.Context, projectSlug string, id int) (ProjectInfo, error) {
	row, err := s.client.InhibitionRule.Query().
		Where(inhibitionrule.IDEQ(id), inhibitionrule.HasProjectWith(project.SlugEQ(projectSlug))).
		WithProject().
		Only(ctx)
	if err != nil {
		return ProjectInfo{}, err
	}
	projectRow, err := row.Edges.ProjectOrErr()
	if err != nil {
		return ProjectInfo{}, err
	}
	if err := s.client.InhibitionRule.DeleteOne(row).Exec(ctx); err != nil {
		return ProjectInfo{}, err
	}
	return ProjectInfo{ID: projectRow.ID, Name: projectRow.Name, Slug: projectRow.Slug}, nil
}

func inhibitionRuleView(row *dbent.InhibitionRule) (InhibitionRuleView, error) {
	projectRow, err := row.Edges.ProjectOrErr()
	if err != nil {
		return InhibitionRuleView{}, err
	}
	return InhibitionRuleView{
		ID:             row.ID,
		ProjectID:      row.ProjectID,
		ProjectSlug:    projectRow.Slug,
		SourceMatchers: row.SourceMatchers,
		TargetMatchers: row.TargetMatchers,
		EqualLabels:    row.EqualLabels,
		Enabled:        row.Enabled,
		Comment:        row.Comment,
		CreatedAt:      row.CreatedAt,
		UpdatedAt:      row.UpdatedAt,
	}, nil
}

const (
	// DefaultAlertEventListLimit bounds ListAlertEvents when callers omit limit.
	DefaultAlertEventListLimit int = 100
	// MaxAlertEventListLimit caps the largest single page ListAlertEvents will return.
	MaxAlertEventListLimit int = 500
)

// AlertEventCursor identifies the last alert event on the previous page in
// (starts_at DESC, id DESC) order.
type AlertEventCursor struct {
	StartsAt time.Time
	ID       int
}

// AlertEventListOptions filters and paginates ListAlertEvents.
type AlertEventListOptions struct {
	Status      string
	Inhibited   *bool
	Fingerprint *string
	Rule        *string
	Before      *AlertEventCursor
	Limit       int
}

// normalizeAlertEventTimestamp canonicalizes alert event timestamps to UTC at
// microsecond precision with the monotonic clock stripped so SQLite text
// comparisons and PostgreSQL TIMESTAMPTZ (microsecond resolution) round-trip
// cursors identically.
func normalizeAlertEventTimestamp(ts time.Time) time.Time {
	return ts.UTC().Truncate(time.Microsecond).Round(0)
}

func (s *Store) ListAlertEvents(
	ctx context.Context,
	projectSlug string,
	options AlertEventListOptions,
) ([]AlertEventView, error) {
	limit := options.Limit
	if limit <= 0 {
		limit = DefaultAlertEventListLimit
	}
	if limit > MaxAlertEventListLimit {
		limit = MaxAlertEventListLimit
	}
	if options.Rule != nil && strings.TrimSpace(*options.Rule) == "" {
		return nil, errors.New("alert event rule filter must not be empty")
	}
	if options.Fingerprint != nil && strings.TrimSpace(*options.Fingerprint) == "" {
		return nil, errors.New("alert event fingerprint filter must not be empty")
	}
	var beforeAt time.Time
	if options.Before != nil {
		if options.Before.ID <= 0 || options.Before.StartsAt.IsZero() {
			return nil, errors.New("alert event cursor requires positive id and non-zero starts_at")
		}
		beforeAt = options.Before.StartsAt.UTC().Round(0)
	}

	ruleIDs, ruleNames, err := s.listAlertEventRules(ctx, projectSlug, options.Rule)
	if err != nil {
		return nil, err
	}
	if len(ruleIDs) == 0 {
		return []AlertEventView{}, nil
	}

	query := s.client.AlertEvent.Query().
		Order(orderDesc(alertevent.FieldStartsAt), orderDesc(alertevent.FieldID)).
		Limit(limit)
	if len(ruleIDs) == 1 {
		query.Where(alertevent.RuleIDEQ(ruleIDs[0]))
	} else {
		query.Where(alertevent.RuleIDIn(ruleIDs...))
	}
	if options.Status != "" {
		query.Where(alertevent.StatusEQ(alertevent.Status(options.Status)))
	}
	if options.Inhibited != nil {
		query.Where(alertevent.InhibitedEQ(*options.Inhibited))
	}
	if options.Fingerprint != nil {
		query.Where(alertevent.FingerprintEQ(*options.Fingerprint))
	}
	if options.Before != nil {
		query.Where(
			alertevent.StartsAtLTE(beforeAt),
			alertevent.Or(
				alertevent.StartsAtLT(beforeAt),
				alertevent.IDLT(options.Before.ID),
			),
		)
	}
	rows, err := query.All(ctx)
	if err != nil {
		return nil, err
	}
	views := make([]AlertEventView, 0, len(rows))
	for _, row := range rows {
		views = append(views, alertEventViewWithRuleName(row, ruleNames[row.RuleID]))
	}
	return views, nil
}

// listAlertEventRules resolves the project's matching rule IDs and names first
// so ListAlertEvents queries alert_events with concrete `rule_id = ?` /
// `rule_id IN (...)` predicates. That keeps SQLite (without ANALYZE) and
// PostgreSQL (with per-rule_id planner statistics) bounded to the project's
// own events and avoids a second WithRule fetch.
func (s *Store) listAlertEventRules(
	ctx context.Context,
	projectSlug string,
	ruleName *string,
) ([]int, map[int]string, error) {
	ruleSQL := `SELECT r.id, r.name
		FROM alert_rules AS r
		JOIN projects AS p ON p.id = r.project_id
		WHERE p.slug = ?`
	ruleArgs := []any{projectSlug}
	if ruleName != nil {
		ruleSQL += ` AND r.name = ?`
		ruleArgs = append(ruleArgs, *ruleName)
	}
	ruleRows, err := s.db.QueryContext(ctx, bind(s.dialect, ruleSQL), ruleArgs...)
	if err != nil {
		return nil, nil, err
	}
	defer ruleRows.Close()

	var ruleIDs []int
	ruleNames := make(map[int]string)
	for ruleRows.Next() {
		var id int
		var name string
		if scanErr := ruleRows.Scan(&id, &name); scanErr != nil {
			return nil, nil, scanErr
		}
		ruleIDs = append(ruleIDs, id)
		ruleNames[id] = name
	}
	if err := ruleRows.Err(); err != nil {
		return nil, nil, err
	}
	return ruleIDs, ruleNames, nil
}

func (s *Store) CreateAlertEvent(ctx context.Context, input AlertEventCreate) (AlertEventView, error) {
	create := s.client.AlertEvent.Create().
		SetRuleID(input.RuleID).
		SetFingerprint(input.Fingerprint).
		SetStatus(alertevent.Status(input.Status)).
		SetLabels(input.Labels).
		SetAnnotations(input.Annotations).
		SetStartsAt(normalizeAlertEventTimestamp(input.StartsAt)).
		SetInhibited(input.Inhibited)
	if input.EndsAt != nil {
		create.SetEndsAt(normalizeAlertEventTimestamp(*input.EndsAt))
	}
	if input.UpdatedAt != nil {
		create.SetUpdatedAt(input.UpdatedAt.UTC().Round(0))
	}
	row, err := create.Save(ctx)
	if err != nil {
		return AlertEventView{}, err
	}
	row, err = s.client.AlertEvent.Query().Where(alertevent.IDEQ(row.ID)).WithRule().Only(ctx)
	if err != nil {
		return AlertEventView{}, err
	}
	return alertEventView(row)
}

func (s *Store) SetAlertEventInhibition(ctx context.Context, updates []AlertEventInhibition) error {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin alert event inhibition update: %w", err)
	}
	defer tx.Rollback()
	for _, update := range updates {
		if _, err := tx.AlertEvent.UpdateOneID(update.EventID).SetInhibited(update.Inhibited).Save(ctx); err != nil {
			return fmt.Errorf("update alert event inhibition: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit alert event inhibition update: %w", err)
	}
	return nil
}

func alertEventView(row *dbent.AlertEvent) (AlertEventView, error) {
	rule, err := row.Edges.RuleOrErr()
	if err != nil {
		return AlertEventView{}, err
	}
	return alertEventViewWithRuleName(row, rule.Name), nil
}

func alertEventViewWithRuleName(row *dbent.AlertEvent, ruleName string) AlertEventView {
	var endsAt *time.Time
	if row.EndsAt != nil {
		t := row.EndsAt.UTC()
		endsAt = &t
	}
	var lastNotifiedAt *time.Time
	if row.LastNotifiedAt != nil {
		t := row.LastNotifiedAt.UTC()
		lastNotifiedAt = &t
	}
	return AlertEventView{
		ID:             row.ID,
		RuleID:         row.RuleID,
		RuleName:       ruleName,
		Fingerprint:    row.Fingerprint,
		Status:         string(row.Status),
		Labels:         row.Labels,
		Annotations:    row.Annotations,
		StartsAt:       row.StartsAt.UTC(),
		EndsAt:         endsAt,
		LastNotifiedAt: lastNotifiedAt,
		Inhibited:      row.Inhibited,
		UpdatedAt:      row.UpdatedAt.UTC(),
	}
}
