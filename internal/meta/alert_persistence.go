package meta

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	dbent "github.com/eimsound/lazy-observe/internal/db/ent"
	"github.com/eimsound/lazy-observe/internal/db/ent/alertevent"
	"github.com/eimsound/lazy-observe/internal/db/ent/alertrule"
	"github.com/eimsound/lazy-observe/internal/db/ent/inhibitionrule"
	"github.com/eimsound/lazy-observe/internal/db/ent/project"
	"github.com/eimsound/lazy-observe/internal/db/ent/silence"
)

// AlertRuleView is the metadata-owned rule representation used by callers.
// Ent edges and generated enums stay inside this package.
type AlertRuleView struct {
	ID                 int
	Project            ProjectInfo
	Name               string
	Signal             string
	EvaluationEngine   string
	Expression         string
	For                string
	EvaluationInterval string
	RepeatInterval     string
	Severity           string
	Labels             map[string]string
	Annotations        map[string]string
	Enabled            bool
	ChannelIDs         []int
	EnabledChannelIDs  []int
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

type AlertRuleCreate struct {
	ProjectSlug        string
	Name               string
	Signal             string
	Expression         string
	For                string
	EvaluationInterval string
	RepeatInterval     string
	Severity           string
	Labels             map[string]string
	Annotations        map[string]string
	Enabled            *bool
	ChannelIDs         []int
}

type AlertRuleUpdate struct {
	Name                      *string
	Signal                    *string
	EvaluationEngine          *string
	Expression                *string
	For                       *string
	EvaluationInterval        *string
	RepeatInterval            *string
	Severity                  *string
	Labels                    map[string]string
	Annotations               map[string]string
	Enabled                   *bool
	ChannelIDs                *[]int
	ActivateEvaluation        bool
	ResolveFiring             bool
	BuildResolveNotifications func(
		resolved []AlertRuleState,
		enabledChannelIDs []int,
		now time.Time,
	) ([]NotificationOutboxEnqueue, error)
}

type AlertInhibitionView struct {
	SourceMatchers []map[string]string
	TargetMatchers []map[string]string
	EqualLabels    []string
}

type AlertEventSourceView struct {
	ID          int
	Fingerprint string
	Labels      map[string]string
	Annotations map[string]string
	StartsAt    time.Time
	Inhibited   bool
}

type AlertPolicySnapshot struct {
	Silences        [][]map[string]string
	InhibitionRules []AlertInhibitionView
	FiringEvents    []AlertEventSourceView
}

func (s *Store) ListAlertRules(ctx context.Context, projectSlug string) ([]AlertRuleView, error) {
	rows, err := s.client.AlertRule.Query().
		Where(alertrule.HasProjectWith(project.SlugEQ(projectSlug))).
		WithProject().
		WithChannels().
		Order(orderAsc(alertrule.FieldID)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	views := make([]AlertRuleView, 0, len(rows))
	for _, row := range rows {
		view, err := alertRuleView(row)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	return views, nil
}

func (s *Store) AlertEvaluationRules(ctx context.Context) ([]AlertRuleView, error) {
	rows, err := s.client.AlertRule.Query().
		Where(alertrule.EnabledEQ(true)).
		WithProject().
		WithChannels().
		Order(orderAsc(alertrule.FieldID)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	views := make([]AlertRuleView, 0, len(rows))
	for _, row := range rows {
		view, err := alertRuleView(row)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	return views, nil
}

func (s *Store) AlertPolicySnapshot(
	ctx context.Context,
	projectID int,
	now time.Time,
) (AlertPolicySnapshot, error) {
	now = now.UTC()
	silenceRows, err := s.client.Silence.Query().
		Where(silence.ProjectIDEQ(projectID), silence.StartsAtLTE(now), silence.EndsAtGT(now)).
		All(ctx)
	if err != nil {
		return AlertPolicySnapshot{}, err
	}
	inhibitionRows, err := s.client.InhibitionRule.Query().
		Where(inhibitionrule.ProjectIDEQ(projectID), inhibitionrule.EnabledEQ(true)).
		All(ctx)
	if err != nil {
		return AlertPolicySnapshot{}, err
	}
	eventRows, err := s.client.AlertEvent.Query().
		Where(
			alertevent.StatusEQ(alertevent.StatusFiring),
			alertevent.HasRuleWith(alertrule.HasProjectWith(project.IDEQ(projectID))),
		).
		All(ctx)
	if err != nil {
		return AlertPolicySnapshot{}, err
	}
	snapshot := AlertPolicySnapshot{
		Silences:        make([][]map[string]string, 0, len(silenceRows)),
		InhibitionRules: make([]AlertInhibitionView, 0, len(inhibitionRows)),
		FiringEvents:    make([]AlertEventSourceView, 0, len(eventRows)),
	}
	for _, row := range silenceRows {
		snapshot.Silences = append(snapshot.Silences, row.Matchers)
	}
	for _, row := range inhibitionRows {
		snapshot.InhibitionRules = append(snapshot.InhibitionRules, AlertInhibitionView{
			SourceMatchers: row.SourceMatchers,
			TargetMatchers: row.TargetMatchers,
			EqualLabels:    row.EqualLabels,
		})
	}
	for _, row := range eventRows {
		snapshot.FiringEvents = append(snapshot.FiringEvents, AlertEventSourceView{
			ID:          row.ID,
			Fingerprint: row.Fingerprint,
			Labels:      row.Labels,
			Annotations: row.Annotations,
			StartsAt:    row.StartsAt,
			Inhibited:   row.Inhibited,
		})
	}
	return snapshot, nil
}

func validateProjectNotificationChannelIDsTx(
	ctx context.Context,
	tx *sql.Tx,
	dbDialect string,
	projectID int,
	channelIDs []int,
) ([]int, error) {
	if len(channelIDs) == 0 {
		return nil, nil
	}
	unique := make([]int, 0, len(channelIDs))
	seen := make(map[int]struct{}, len(channelIDs))
	for _, id := range channelIDs {
		if id <= 0 {
			return nil, fmt.Errorf("%w: invalid notification channel id %d", ErrInvalidProjectChannel, id)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	channelProjects := make(map[int]int, len(unique))
	const batchSize = 500
	for start := 0; start < len(unique); start += batchSize {
		end := min(start+batchSize, len(unique))
		if err := loadChannelProjectsBatchTx(ctx, tx, dbDialect, unique[start:end], channelProjects); err != nil {
			return nil, err
		}
	}
	for _, id := range unique {
		ownerProjectID, ok := channelProjects[id]
		if !ok || ownerProjectID != projectID {
			return nil, fmt.Errorf(
				"%w: channel %d does not belong to project %d",
				ErrInvalidProjectChannel,
				id,
				projectID,
			)
		}
	}
	return unique, nil
}

func loadChannelProjectsBatchTx(
	ctx context.Context,
	tx *sql.Tx,
	dbDialect string,
	batch []int,
	dst map[int]int,
) error {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
	args := make([]any, 0, len(batch))
	for _, id := range batch {
		args = append(args, id)
	}
	rows, err := tx.QueryContext(
		ctx,
		bind(dbDialect, `SELECT id, project_id FROM notification_channels WHERE id IN (`+placeholders+`)`),
		args...,
	)
	if err != nil {
		return fmt.Errorf("validate project notification channels: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, ownerProjectID int
		if err := rows.Scan(&id, &ownerProjectID); err != nil {
			return fmt.Errorf("scan project notification channel: %w", err)
		}
		dst[id] = ownerProjectID
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate project notification channels: %w", err)
	}
	return nil
}

func (s *Store) CreateAlertRule(ctx context.Context, input AlertRuleCreate) (AlertRuleView, error) {
	if strings.TrimSpace(input.Name) == "" {
		return AlertRuleView{}, fmt.Errorf("alert rule name is required: %w", errConstraint)
	}
	if strings.TrimSpace(input.Expression) == "" {
		return AlertRuleView{}, fmt.Errorf("alert rule expr is required: %w", errConstraint)
	}
	signal := input.Signal
	if signal == "" {
		signal = string(alertrule.SignalMetrics)
	}
	if signal != string(alertrule.SignalMetrics) && signal != string(alertrule.SignalLogs) {
		return AlertRuleView{}, fmt.Errorf("invalid alert rule signal %q: %w", signal, errConstraint)
	}
	forDur := input.For
	if forDur == "" {
		forDur = alertrule.DefaultFor
	}
	severity := input.Severity
	if severity == "" {
		severity = alertrule.DefaultSeverity
	}
	enabled := alertrule.DefaultEnabled
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	labelsRaw, err := json.Marshal(nonNilStringMap(input.Labels))
	if err != nil {
		return AlertRuleView{}, fmt.Errorf("encode alert rule labels: %w", err)
	}
	annotationsRaw, err := json.Marshal(nonNilStringMap(input.Annotations))
	if err != nil {
		return AlertRuleView{}, fmt.Errorf("encode alert rule annotations: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AlertRuleView{}, fmt.Errorf("begin alert rule create: %w", err)
	}
	defer tx.Rollback()

	var projectID int
	if err := tx.QueryRowContext(
		ctx,
		bind(s.dialect, `SELECT id FROM projects WHERE slug = ?`),
		input.ProjectSlug,
	).Scan(&projectID); errors.Is(err, sql.ErrNoRows) {
		return AlertRuleView{}, &NotFoundError{Label: project.Label}
	} else if err != nil {
		return AlertRuleView{}, fmt.Errorf("lookup project for alert rule create: %w", err)
	}

	channelIDs, err := validateProjectNotificationChannelIDsTx(ctx, tx, s.dialect, projectID, input.ChannelIDs)
	if err != nil {
		return AlertRuleView{}, err
	}

	now := time.Now().UTC()
	var ruleID int
	if err := tx.QueryRowContext(
		ctx,
		bind(
			s.dialect,
			`INSERT INTO alert_rules(
				name, signal, evaluation_engine, expr, "for", evaluation_interval, repeat_interval,
				severity, labels, annotations, enabled, created_at, updated_at, project_id
			) VALUES (?, ?, 'native', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			RETURNING id`,
		),
		input.Name,
		signal,
		input.Expression,
		forDur,
		input.EvaluationInterval,
		input.RepeatInterval,
		severity,
		string(labelsRaw),
		string(annotationsRaw),
		enabled,
		now,
		now,
		projectID,
	).Scan(&ruleID); err != nil {
		return AlertRuleView{}, err
	}

	for _, channelID := range channelIDs {
		if _, err := tx.ExecContext(
			ctx,
			bind(
				s.dialect,
				`INSERT INTO alert_rule_channels(alert_rule_id, notification_channel_id) VALUES (?, ?)`,
			),
			ruleID,
			channelID,
		); err != nil {
			return AlertRuleView{}, fmt.Errorf("link alert rule channel %d: %w", channelID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return AlertRuleView{}, fmt.Errorf("commit alert rule create: %w", err)
	}
	return s.AlertRuleByID(ctx, ruleID)
}

// AlertRuleByID loads the latest persisted alert rule by ID without project
// slug filtering. Internal evaluators use it after acquiring a lease so
// evaluation always runs against the current rule definition.
func (s *Store) AlertRuleByID(ctx context.Context, id int) (AlertRuleView, error) {
	row, err := s.client.AlertRule.Query().
		Where(alertrule.IDEQ(id)).
		WithProject().
		WithChannels().
		Only(ctx)
	if err != nil {
		return AlertRuleView{}, err
	}
	return alertRuleView(row)
}

func (s *Store) AlertRule(ctx context.Context, projectSlug string, id int) (AlertRuleView, error) {
	row, err := s.client.AlertRule.Query().
		Where(alertrule.IDEQ(id), alertrule.HasProjectWith(project.SlugEQ(projectSlug))).
		WithProject().
		WithChannels().
		Only(ctx)
	if err != nil {
		return AlertRuleView{}, err
	}
	return alertRuleView(row)
}

// UpdateAlertRule applies the caller's domain decision as one persistence
// result. Rule fields, evaluation authority, channel edges, rule state reset,
// lease epoch bump, and firing-event resolution either commit together or all
// roll back.
func (s *Store) UpdateAlertRule(
	ctx context.Context,
	projectSlug string,
	id int,
	input AlertRuleUpdate,
) (AlertRuleView, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AlertRuleView{}, fmt.Errorf("begin alert rule update: %w", err)
	}
	defer tx.Rollback()

	selectQuery := `SELECT r.project_id, r.name, r.signal, r.evaluation_engine, r.expr, r."for", r.evaluation_interval, r.repeat_interval,
		r.severity, r.labels, r.annotations, r.enabled
		FROM alert_rules AS r
		JOIN projects AS p ON p.id = r.project_id
		WHERE r.id = ? AND p.slug = ?`
	if s.dialect == dialect.Postgres {
		selectQuery += ` FOR UPDATE OF r`
	}
	var (
		projectID                                                                      int
		name, signal, evalEngine, expr, forDur, evalInterval, repeatInterval, severity string
		labelsRaw, annotationsRaw                                                      []byte
		enabled                                                                        bool
	)
	if err := tx.QueryRowContext(ctx, bind(s.dialect, selectQuery), id, projectSlug).Scan(
		&projectID, &name, &signal, &evalEngine, &expr, &forDur, &evalInterval, &repeatInterval, &severity, &labelsRaw, &annotationsRaw,
		&enabled,
	); errors.Is(err, sql.ErrNoRows) {
		return AlertRuleView{}, &NotFoundError{Label: alertrule.Label}
	} else if err != nil {
		return AlertRuleView{}, fmt.Errorf("load alert rule for update: %w", err)
	}

	var validatedChannelIDs []int
	if input.ChannelIDs != nil {
		validatedChannelIDs, err = validateProjectNotificationChannelIDsTx(
			ctx,
			tx,
			s.dialect,
			projectID,
			*input.ChannelIDs,
		)
		if err != nil {
			return AlertRuleView{}, err
		}
	}

	oldExpr, oldSignal, oldEnabled := expr, signal, enabled
	if input.Name != nil {
		name = *input.Name
	}
	if input.Signal != nil {
		signal = *input.Signal
	}
	if input.Expression != nil {
		expr = *input.Expression
	}
	if input.For != nil {
		forDur = *input.For
	}
	if input.EvaluationInterval != nil {
		evalInterval = *input.EvaluationInterval
	}
	if input.RepeatInterval != nil {
		repeatInterval = *input.RepeatInterval
	}
	if input.Severity != nil {
		severity = *input.Severity
	}
	if input.Labels != nil {
		encoded, marshalErr := json.Marshal(nonNilStringMap(input.Labels))
		if marshalErr != nil {
			return AlertRuleView{}, fmt.Errorf("encode alert rule labels: %w", marshalErr)
		}
		labelsRaw = encoded
	}
	if input.Annotations != nil {
		encoded, marshalErr := json.Marshal(nonNilStringMap(input.Annotations))
		if marshalErr != nil {
			return AlertRuleView{}, fmt.Errorf("encode alert rule annotations: %w", marshalErr)
		}
		annotationsRaw = encoded
	}
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	if input.EvaluationEngine != nil {
		evalEngine = *input.EvaluationEngine
	}
	if input.ActivateEvaluation {
		evalEngine = string(alertrule.EvaluationEngineNative)
	}

	resetState := input.ResolveFiring || expr != oldExpr || signal != oldSignal || enabled != oldEnabled
	if _, err := tx.ExecContext(
		ctx,
		bind(
			s.dialect,
			`UPDATE alert_rules SET name = ?, signal = ?, evaluation_engine = ?, expr = ?, "for" = ?,
				evaluation_interval = ?, repeat_interval = ?, severity = ?, labels = ?, annotations = ?, enabled = ?,
				updated_at = CURRENT_TIMESTAMP
			 WHERE id = ?`,
		),
		name, signal, evalEngine, expr, forDur, evalInterval, repeatInterval, severity,
		string(labelsRaw), string(annotationsRaw), enabled, id,
	); err != nil {
		return AlertRuleView{}, fmt.Errorf("update alert rule: %w", err)
	}
	if input.ChannelIDs != nil {
		if _, err := tx.ExecContext(
			ctx,
			bind(s.dialect, `DELETE FROM alert_rule_channels WHERE alert_rule_id = ?`),
			id,
		); err != nil {
			return AlertRuleView{}, fmt.Errorf("clear alert rule channels: %w", err)
		}
		for _, channelID := range validatedChannelIDs {
			if _, err := tx.ExecContext(
				ctx,
				bind(
					s.dialect,
					`INSERT INTO alert_rule_channels(alert_rule_id, notification_channel_id) VALUES (?, ?)`,
				),
				id,
				channelID,
			); err != nil {
				return AlertRuleView{}, fmt.Errorf("link alert rule channel %d: %w", channelID, err)
			}
		}
	}
	if resetState {
		resolvedAt := time.Now().UTC()
		// Advance the fencing epoch and soft-expire any active lease so an
		// in-flight evaluation of the old expression cannot commit back stale
		// state after this update commits (locked after alert_rules to match
		// CommitNativeAlertEvaluation lock order).
		if _, err := tx.ExecContext(
			ctx,
			s.alertClockSQL(
				`UPDATE alert_rule_leases SET owner_id = '', epoch = epoch + 1, expires_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP WHERE rule_id = ?`,
			),
			id,
		); err != nil {
			return AlertRuleView{}, fmt.Errorf("fence alert rule lease on update: %w", err)
		}
		if input.BuildResolveNotifications != nil {
			firingStates, err := loadFiringAlertStatesTx(ctx, tx, s.dialect, id)
			if err != nil {
				return AlertRuleView{}, err
			}
			if len(firingStates) != 0 {
				enabledChannels, err := loadEnabledAlertRuleChannelsTx(ctx, tx, s.dialect, id)
				if err != nil {
					return AlertRuleView{}, err
				}
				if len(enabledChannels) != 0 {
					notifications, buildErr := input.BuildResolveNotifications(
						firingStates,
						enabledChannels,
						resolvedAt,
					)
					if buildErr != nil {
						return AlertRuleView{}, fmt.Errorf("build rule update resolve notifications: %w", buildErr)
					}
					for _, notification := range notifications {
						if notification.RuleID == nil || *notification.RuleID != id ||
							notification.IdempotencyKey == "" ||
							notification.ProjectID <= 0 ||
							notification.ChannelID <= 0 ||
							!json.Valid(notification.Payload) {
							return AlertRuleView{}, errors.New("rule update resolve notification is invalid")
						}
						if _, err := tx.ExecContext(
							ctx,
							bind(
								s.dialect,
								`INSERT INTO notification_outbox(idempotency_key, project_id, rule_id, channel_id, payload, priority,
									ordering_key, status, available_at, created_at, updated_at)
								 VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
								 ON CONFLICT(idempotency_key) DO NOTHING`,
							),
							notification.IdempotencyKey,
							notification.ProjectID,
							notification.RuleID,
							notification.ChannelID,
							string(notification.Payload),
							notification.Priority,
							nullableOutboxOrderingKey(notification.OrderingKey),
						); err != nil {
							return AlertRuleView{}, fmt.Errorf("enqueue rule update resolve notification: %w", err)
						}
					}
				}
			}
		}
		if _, err := tx.ExecContext(
			ctx,
			bind(s.dialect, `DELETE FROM alert_rule_states WHERE rule_id = ?`),
			id,
		); err != nil {
			return AlertRuleView{}, fmt.Errorf("reset alert rule states: %w", err)
		}
		if _, err := tx.ExecContext(
			ctx,
			bind(
				s.dialect,
				`UPDATE alert_events SET status = 'resolved', inhibited = FALSE, ends_at = ?, updated_at = CURRENT_TIMESTAMP
				 WHERE rule_id = ? AND status = 'firing'`,
			),
			normalizeAlertEventTimestamp(resolvedAt),
			id,
		); err != nil {
			return AlertRuleView{}, fmt.Errorf("resolve alert rule events: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return AlertRuleView{}, fmt.Errorf("commit alert rule update: %w", err)
	}
	return s.AlertRule(ctx, projectSlug, id)
}

func (s *Store) DeleteAlertRule(ctx context.Context, projectSlug string, id int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin alert rule delete: %w", err)
	}
	defer tx.Rollback()
	var found int
	if err := tx.QueryRowContext(
		ctx,
		bind(
			s.dialect,
			`SELECT r.id FROM alert_rules AS r JOIN projects AS p ON p.id = r.project_id WHERE r.id = ? AND p.slug = ?`,
		),
		id,
		projectSlug,
	).Scan(&found); errors.Is(err, sql.ErrNoRows) {
		return &NotFoundError{Label: alertrule.Label}
	} else if err != nil {
		return fmt.Errorf("lookup alert rule for delete: %w", err)
	}
	if _, err := tx.ExecContext(ctx, bind(s.dialect, `DELETE FROM alert_events WHERE rule_id = ?`), id); err != nil {
		return fmt.Errorf("delete alert rule events: %w", err)
	}
	if _, err := tx.ExecContext(ctx, bind(s.dialect, `DELETE FROM alert_rules WHERE id = ?`), id); err != nil {
		return fmt.Errorf("delete alert rule: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit alert rule delete: %w", err)
	}
	return nil
}

func loadFiringAlertStatesTx(
	ctx context.Context,
	tx *sql.Tx,
	dbDialect string,
	ruleID int,
) ([]AlertRuleState, error) {
	rows, err := tx.QueryContext(
		ctx,
		bind(
			dbDialect,
			`SELECT rule_id, fingerprint, status, pending_since, firing_since, last_evaluated_at,
				labels, annotations, value, last_notified_at, lease_epoch
			 FROM alert_rule_states
			 WHERE rule_id = ? AND status = 'firing'
			 ORDER BY fingerprint`,
		),
		ruleID,
	)
	if err != nil {
		return nil, fmt.Errorf("load firing alert states for resolve notification: %w", err)
	}
	defer rows.Close()
	states, err := scanAlertRuleStates(rows)
	if err != nil {
		return nil, fmt.Errorf("scan firing alert states for resolve notification: %w", err)
	}
	return states, nil
}

func loadEnabledAlertRuleChannelsTx(
	ctx context.Context,
	tx *sql.Tx,
	dbDialect string,
	ruleID int,
) ([]int, error) {
	rows, err := tx.QueryContext(
		ctx,
		bind(
			dbDialect,
			`SELECT c.id FROM alert_rule_channels AS rc
			 JOIN notification_channels AS c ON c.id = rc.notification_channel_id
			 WHERE rc.alert_rule_id = ? AND c.enabled = TRUE
			 ORDER BY c.id`,
		),
		ruleID,
	)
	if err != nil {
		return nil, fmt.Errorf("load rule notification channels for resolve: %w", err)
	}
	defer rows.Close()
	var enabledChannels []int
	for rows.Next() {
		var channelID int
		if err := rows.Scan(&channelID); err != nil {
			return nil, fmt.Errorf("scan rule notification channel for resolve: %w", err)
		}
		enabledChannels = append(enabledChannels, channelID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate rule notification channels for resolve: %w", err)
	}
	return enabledChannels, nil
}

func alertRuleView(row *dbent.AlertRule) (AlertRuleView, error) {
	projectRow, err := row.Edges.ProjectOrErr()
	if err != nil {
		return AlertRuleView{}, err
	}
	channelIDs := make([]int, 0, len(row.Edges.Channels))
	enabledChannelIDs := make([]int, 0, len(row.Edges.Channels))
	for _, channel := range row.Edges.Channels {
		channelIDs = append(channelIDs, channel.ID)
		if channel.Enabled {
			enabledChannelIDs = append(enabledChannelIDs, channel.ID)
		}
	}
	return AlertRuleView{
		ID:                 row.ID,
		Project:            ProjectInfo{ID: projectRow.ID, Name: projectRow.Name, Slug: projectRow.Slug},
		Name:               row.Name,
		Signal:             string(row.Signal),
		EvaluationEngine:   string(row.EvaluationEngine),
		Expression:         row.Expr,
		For:                row.For,
		EvaluationInterval: row.EvaluationInterval,
		RepeatInterval:     row.RepeatInterval,
		Severity:           row.Severity,
		Labels:             row.Labels,
		Annotations:        row.Annotations,
		Enabled:            row.Enabled,
		ChannelIDs:         channelIDs,
		EnabledChannelIDs:  enabledChannelIDs,
		CreatedAt:          row.CreatedAt,
		UpdatedAt:          row.UpdatedAt,
	}, nil
}
