package meta

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	dbent "github.com/eimsound/lazy-observe/internal/db/ent"
	"github.com/eimsound/lazy-observe/internal/db/ent/aiagenttoken"
)

const AIAgentTokenPrefix = "loa_"
const aiAgentTokenPrefixLength = 12

var ErrInvalidAIAgentToken = errors.New("invalid AI agent token")

type AIAgentTokenInfo struct {
	ID         int        `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedBy  string     `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	Revoked    bool       `json:"revoked"`
	RevokedAt  *time.Time `json:"revoked_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

func validAIAgentText(value string) bool {
	return utf8.ValidString(value) && strings.TrimSpace(value) != "" &&
		strings.IndexFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) < 0
}

func (s *Store) CreateAIAgentToken(ctx context.Context, name, createdBy string) (AIAgentTokenInfo, string, error) {
	if !validAIAgentText(name) || utf8.RuneCountInString(strings.TrimSpace(name)) > 128 {
		return AIAgentTokenInfo{}, "", fmt.Errorf("%w: invalid agent token name", ErrIssueAIInvalidInput)
	}
	if !validAIAgentText(createdBy) || len(strings.TrimSpace(createdBy)) > IssueAIMaxActorBytes {
		return AIAgentTokenInfo{}, "", fmt.Errorf("%w: invalid agent token creator", ErrIssueAIInvalidInput)
	}
	token, err := randomOpaqueToken(AIAgentTokenPrefix, 24)
	if err != nil {
		return AIAgentTokenInfo{}, "", err
	}
	tx, client, err := s.beginAuthTx(ctx)
	if err != nil {
		return AIAgentTokenInfo{}, "", err
	}
	defer func() { _ = tx.Rollback() }()

	created, err := client.AIAgentToken.Create().
		SetName(strings.TrimSpace(name)).
		SetCreatedBy(strings.TrimSpace(createdBy)).
		SetTokenHash(storedCredential(token)).
		SetPrefix(token[:aiAgentTokenPrefixLength]).
		Save(ctx)
	if err != nil {
		return AIAgentTokenInfo{}, "", err
	}
	if err := s.bumpAuthRevisionTx(ctx, tx); err != nil {
		return AIAgentTokenInfo{}, "", err
	}
	if err := s.commitAuthTx(tx); err != nil {
		return AIAgentTokenInfo{}, "", err
	}
	return aiAgentTokenInfo(created), token, nil
}

func aiAgentTokenInfo(t *dbent.AIAgentToken) AIAgentTokenInfo {
	return AIAgentTokenInfo{
		ID: t.ID, Name: t.Name, Prefix: t.Prefix, CreatedBy: t.CreatedBy, CreatedAt: t.CreatedAt,
		Revoked: t.RevokedAt != nil, RevokedAt: t.RevokedAt, LastUsedAt: t.LastUsedAt,
	}
}

func (s *Store) ListAIAgentTokens(ctx context.Context) ([]AIAgentTokenInfo, error) {
	tokens, err := s.client.AIAgentToken.Query().Order(orderAsc(aiagenttoken.FieldID)).All(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]AIAgentTokenInfo, 0, len(tokens))
	for _, token := range tokens {
		result = append(result, aiAgentTokenInfo(token))
	}
	return result, nil
}

func (s *Store) RevokeAIAgentTokenByID(ctx context.Context, tokenID int) error {
	if tokenID <= 0 {
		return &NotFoundError{aiagenttoken.Label}
	}
	tx, _, err := s.beginAuthTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		bind(s.dialect, `UPDATE ai_agent_tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?`),
		time.Now().UTC(),
		tokenID,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return &NotFoundError{aiagenttoken.Label}
	}
	if err := s.bumpAuthRevisionTx(ctx, tx); err != nil {
		return err
	}
	return s.commitAuthTx(tx)
}

func (s *Store) AuthenticateAIAgentToken(ctx context.Context, token string) (AIAgentTokenInfo, error) {
	if !strings.HasPrefix(token, AIAgentTokenPrefix) {
		return AIAgentTokenInfo{}, ErrInvalidAIAgentToken
	}
	t, err := s.client.AIAgentToken.Query().
		Where(aiagenttoken.TokenHashEQ(storedCredential(token)), aiagenttoken.RevokedAtIsNil()).Only(ctx)
	if IsNotFound(err) {
		return AIAgentTokenInfo{}, ErrInvalidAIAgentToken
	}
	if err != nil {
		return AIAgentTokenInfo{}, err
	}

	now := time.Now().UTC()
	cutoff := now.Add(-apiTokenLastUsedInterval)
	if t.LastUsedAt == nil || t.LastUsedAt.Before(cutoff) {
		// Usage reporting is best effort. Recheck the cutoff in case another replica just wrote it.
		_, _ = s.client.AIAgentToken.Update().Where(
			aiagenttoken.IDEQ(t.ID),
			aiagenttoken.Or(aiagenttoken.LastUsedAtIsNil(), aiagenttoken.LastUsedAtLT(cutoff)),
		).SetLastUsedAt(now).Save(ctx)
	}
	return aiAgentTokenInfo(t), nil
}
