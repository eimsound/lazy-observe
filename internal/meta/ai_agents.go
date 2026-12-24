package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"entgo.io/ent/dialect/sql/sqlgraph"
)

const AIAgentLivenessWindow = 90 * time.Second

type RegisterAIAgentInput struct {
	InstanceID      string
	TokenID         *int
	Name            string
	Mode            AIAgentMode
	Version         string
	ProtocolVersion string
	Concurrency     int
}

type AIAgentInfo struct {
	ID              int         `json:"id"`
	InstanceID      string      `json:"instance_id"`
	TokenID         *int        `json:"token_id"`
	Name            string      `json:"name"`
	Mode            AIAgentMode `json:"mode"`
	Version         string      `json:"version"`
	ProtocolVersion string      `json:"protocol_version"`
	Concurrency     int         `json:"concurrency"`
	RegisteredAt    time.Time   `json:"registered_at"`
	LastHeartbeatAt time.Time   `json:"last_heartbeat_at"`
	Alive           bool        `json:"alive"`
}

func (s *Store) RegisterOrHeartbeatAIAgent(ctx context.Context, input RegisterAIAgentInput) (AIAgentInfo, error) {
	if !validAIAgentText(input.InstanceID) || len(input.InstanceID) > 255 ||
		!validAIAgentText(input.Name) || len(input.Name) > 255 ||
		!validAIAgentText(input.Version) || len(input.Version) > 128 ||
		!validAIAgentText(input.ProtocolVersion) || len(input.ProtocolVersion) > 64 ||
		input.Concurrency < 1 ||
		(input.Mode != AIAgentModeEmbedded && input.Mode != AIAgentModeExternal) ||
		(input.TokenID != nil && (input.Mode == AIAgentModeEmbedded || *input.TokenID <= 0)) {
		return AIAgentInfo{}, fmt.Errorf("%w: invalid agent registration", ErrIssueAIInvalidInput)
	}

	// An INSERT with conflict handling would consume a PostgreSQL identity on every heartbeat.
	update := func() (AIAgentInfo, error) {
		return scanAIAgent(s.db.QueryRowContext(
			ctx,
			s.alertClockSQL(`
				UPDATE ai_agents SET token_id = ?, name = ?, mode = ?, version = ?, protocol_version = ?,
				concurrency = ?, last_heartbeat_at = CURRENT_TIMESTAMP WHERE instance_id = ?
				RETURNING id, instance_id, token_id, name, mode, version, protocol_version, concurrency,
				registered_at, last_heartbeat_at`),
			input.TokenID,
			input.Name,
			input.Mode,
			input.Version,
			input.ProtocolVersion,
			input.Concurrency,
			input.InstanceID,
		), false)
	}
	agent, err := update()
	if !errors.Is(err, sql.ErrNoRows) {
		return agent, err
	}

	agent, err = scanAIAgent(s.db.QueryRowContext(
		ctx,
		s.alertClockSQL(`
			INSERT INTO ai_agents(instance_id, token_id, name, mode, version, protocol_version,
			concurrency, registered_at, last_heartbeat_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
			RETURNING id, instance_id, token_id, name, mode, version, protocol_version, concurrency,
			registered_at, last_heartbeat_at`),
		input.InstanceID,
		input.TokenID,
		input.Name,
		input.Mode,
		input.Version,
		input.ProtocolVersion,
		input.Concurrency,
	), false)
	if sqlgraph.IsUniqueConstraintError(err) {
		// Another replica registered this instance between our UPDATE and INSERT.
		return update()
	}
	return agent, err
}

func scanAIAgent(row rowScanner, withLiveness bool) (AIAgentInfo, error) {
	a := AIAgentInfo{Alive: true}
	fields := []any{
		&a.ID,
		&a.InstanceID,
		&a.TokenID,
		&a.Name,
		&a.Mode,
		&a.Version,
		&a.ProtocolVersion,
		&a.Concurrency,
		&a.RegisteredAt,
		&a.LastHeartbeatAt,
	}
	if withLiveness {
		fields = append(fields, &a.Alive)
	}
	if err := row.Scan(fields...); err != nil {
		return AIAgentInfo{}, err
	}
	a.RegisteredAt = a.RegisteredAt.UTC()
	a.LastHeartbeatAt = a.LastHeartbeatAt.UTC()
	return a, nil
}

func (s *Store) ListAIAgents(ctx context.Context) ([]AIAgentInfo, error) {
	cutoffExpr, cutoffArg := s.alertLeaseExpiry(-AIAgentLivenessWindow)
	rows, err := s.db.QueryContext(ctx, s.alertClockSQL(`
		SELECT id, instance_id, token_id, name, mode, version, protocol_version, concurrency,
		registered_at, last_heartbeat_at, last_heartbeat_at >= `+cutoffExpr+`
		FROM ai_agents ORDER BY last_heartbeat_at DESC, id ASC`), cutoffArg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	agents := make([]AIAgentInfo, 0)
	for rows.Next() {
		a, err := scanAIAgent(rows, true)
		if err != nil {
			return nil, err
		}
		agents = append(agents, a)
	}
	return agents, rows.Err()
}

func (s *Store) HasLiveAIAgent(ctx context.Context) (bool, error) {
	cutoffExpr, cutoffArg := s.alertLeaseExpiry(-AIAgentLivenessWindow)
	var live bool
	err := s.db.QueryRowContext(ctx, s.alertClockSQL(`
		SELECT EXISTS(SELECT 1 FROM ai_agents WHERE last_heartbeat_at >= `+cutoffExpr+`)`), cutoffArg).Scan(&live)
	return live, err
}
