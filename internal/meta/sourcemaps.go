package meta

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	"github.com/eimsound/lazy-observe/internal/db/ent/sourcemapartifact"
)

const (
	sourceMapAdvisoryLockNamespace = 7301
	candidateLookupChunkSize       = 500
)

var (
	ErrSourceMapQuotaExceeded    = errors.New("source map release archive limit exceeded")
	ErrSourceMapUploadPinExpired = errors.New("source map upload pin expired")
	ErrSourceMapSweepInProgress  = errors.New("source map orphan sweep in progress")
)

// SourceMapSweepInProgressError wraps ErrSourceMapSweepInProgress with the
// specific SHA-256 revision digests fenced by active orphan sweep claims
// (never including any claim token).
type SourceMapSweepInProgressError struct {
	Digests []string
}

func (e *SourceMapSweepInProgressError) Error() string {
	return ErrSourceMapSweepInProgress.Error()
}

func (e *SourceMapSweepInProgressError) Unwrap() error {
	return ErrSourceMapSweepInProgress
}

type SourceMapRelease struct {
	Release   string    `json:"release"`
	Files     int       `json:"files"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"created_at"`
}

type SourceMapArtifactInput struct {
	Filename string
	Size     int64
	SHA256   string
}

func (s *Store) UpsertSourceMapArtifact(
	ctx context.Context,
	projectID int,
	release, filename string,
	size int64,
	sha256 string,
	createdAt time.Time,
) error {
	return s.UpsertSourceMapArtifacts(
		ctx,
		projectID,
		release,
		[]SourceMapArtifactInput{{Filename: filename, Size: size, SHA256: sha256}},
		0,
		0,
		createdAt,
	)
}

// PinSourceMapUploads records in-flight revision digests for a project using
// the database clock (ADR 0010) before blob writes begin so concurrent janitor
// sweeps cannot reclaim existing or newly written revision blobs before
// metadata commit.
func (s *Store) PinSourceMapUploads(
	ctx context.Context,
	projectID int,
	digests []string,
	ttl time.Duration,
) (string, error) {
	if ttl <= 0 {
		return "", errors.New("source map upload pin TTL must be positive")
	}
	uniqueDigests := deduplicateNonEmptyStrings(digests)
	if len(uniqueDigests) == 0 {
		return "", nil
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate source map upload pin token: %w", err)
	}
	token := hex.EncodeToString(raw[:])
	expiry, expiryArg := s.alertLeaseExpiry(ttl)
	if s.dialect != dialect.Postgres {
		s.sourceMapMu.Lock()
		defer s.sourceMapMu.Unlock()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin source map upload pin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.lockSourceMapProjectTx(ctx, tx, projectID); err != nil {
		return "", err
	}
	if err := s.rejectIfSourceMapSweepClaimedTx(ctx, tx, projectID, uniqueDigests); err != nil {
		return "", err
	}
	insertQuery := s.alertClockSQL(`INSERT INTO source_map_upload_pins(
		token, project_id, sha256, expires_at
	) VALUES (?, ?, ?, ` + expiry + `)`)
	for _, digest := range uniqueDigests {
		if _, err := tx.ExecContext(ctx, insertQuery, token, projectID, digest, expiryArg); err != nil {
			return "", fmt.Errorf("pin source map digest %q: %w", digest, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit source map upload pin: %w", err)
	}
	return token, nil
}

// ReleaseSourceMapUploadPins removes an uncommitted upload's pins immediately
// on failure or cancellation instead of waiting for pin expiry.
func (s *Store) ReleaseSourceMapUploadPins(ctx context.Context, projectID int, token string) error {
	if token == "" {
		return nil
	}
	if s.dialect != dialect.Postgres {
		s.sourceMapMu.Lock()
		defer s.sourceMapMu.Unlock()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin source map upload pin release: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.lockSourceMapProjectTx(ctx, tx, projectID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		bind(s.dialect, `DELETE FROM source_map_upload_pins WHERE project_id = ? AND token = ?`),
		projectID,
		token,
	); err != nil {
		return fmt.Errorf("release source map upload pins: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit source map upload pin release: %w", err)
	}
	return nil
}

// UpsertSourceMapArtifacts atomically validates per-release file count and byte
// quotas and upserts all artifacts in one transaction, eliminating quota TOCTOU
// races and concurrent duplicate-key 500s.
func (s *Store) UpsertSourceMapArtifacts(
	ctx context.Context,
	projectID int,
	release string,
	items []SourceMapArtifactInput,
	maxFiles int,
	maxBytes int64,
	createdAt time.Time,
) error {
	return s.commitSourceMapArtifacts(ctx, projectID, release, "", items, maxFiles, maxBytes, createdAt)
}

// CommitPinnedSourceMapArtifacts atomically verifies and consumes the caller's
// upload pins while upserting the release's source map artifacts under the
// project's source map lock. If the pins were already reclaimed by a janitor
// sweep after expiry, the transaction rolls back with ErrSourceMapUploadPinExpired
// so metadata can never point to a deleted blob.
func (s *Store) CommitPinnedSourceMapArtifacts(
	ctx context.Context,
	projectID int,
	release, pinToken string,
	items []SourceMapArtifactInput,
	maxFiles int,
	maxBytes int64,
	createdAt time.Time,
) error {
	return s.commitSourceMapArtifacts(ctx, projectID, release, pinToken, items, maxFiles, maxBytes, createdAt)
}

func (s *Store) commitSourceMapArtifacts(
	ctx context.Context,
	projectID int,
	release, pinToken string,
	items []SourceMapArtifactInput,
	maxFiles int,
	maxBytes int64,
	createdAt time.Time,
) error {
	if len(items) == 0 {
		return s.ReleaseSourceMapUploadPins(ctx, projectID, pinToken)
	}
	if s.dialect != dialect.Postgres {
		s.sourceMapMu.Lock()
		defer s.sourceMapMu.Unlock()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin source map upsert: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.lockSourceMapProjectTx(ctx, tx, projectID); err != nil {
		return err
	}
	itemDigests := make([]string, 0, len(items))
	for _, item := range items {
		itemDigests = append(itemDigests, item.SHA256)
	}
	if err := s.rejectIfSourceMapSweepClaimedTx(ctx, tx, projectID, itemDigests); err != nil {
		return err
	}
	if pinToken != "" {
		pinned, err := s.consumeSourceMapUploadPinsTx(ctx, tx, projectID, pinToken)
		if err != nil {
			return err
		}
		for _, item := range items {
			if !pinned[item.SHA256] {
				return ErrSourceMapUploadPinExpired
			}
		}
	}
	incoming := make(map[string]SourceMapArtifactInput, len(items))
	var incomingBytes int64
	for _, item := range items {
		if prev, dup := incoming[item.Filename]; dup {
			incomingBytes -= prev.Size
		}
		incoming[item.Filename] = item
		incomingBytes += item.Size
	}
	existingCount, existingBytes, err := readExistingSourceMapReleaseQuotaTx(
		ctx,
		tx,
		s.dialect,
		projectID,
		release,
		incoming,
	)
	if err != nil {
		return err
	}
	if (maxFiles > 0 && existingCount+len(incoming) > maxFiles) ||
		(maxBytes > 0 && existingBytes+incomingBytes > maxBytes) {
		return ErrSourceMapQuotaExceeded
	}
	now := createdAt.UTC().Round(0)
	upsertQuery := bind(s.dialect, `INSERT INTO source_map_artifacts(
		release, filename, size, sha256, created_at, project_id
	) VALUES (?, ?, ?, ?, ?, ?)
	ON CONFLICT(project_id, release, filename) DO UPDATE SET
		size = excluded.size,
		sha256 = excluded.sha256,
		created_at = excluded.created_at`)
	for _, item := range items {
		if _, err := tx.ExecContext(
			ctx,
			upsertQuery,
			release,
			item.Filename,
			item.Size,
			item.SHA256,
			now,
			projectID,
		); err != nil {
			return fmt.Errorf("upsert source map artifact %q: %w", item.Filename, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit source map upsert: %w", err)
	}
	return nil
}

func (s *Store) lockSourceMapProjectTx(ctx context.Context, tx *sql.Tx, projectID int) error {
	if s.dialect != dialect.Postgres {
		return nil
	}
	if _, err := tx.ExecContext(
		ctx,
		`SELECT pg_advisory_xact_lock($1, $2)`,
		sourceMapAdvisoryLockNamespace,
		projectID,
	); err != nil {
		return fmt.Errorf("lock source map project: %w", err)
	}
	return nil
}

func (s *Store) consumeSourceMapUploadPinsTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int,
	token string,
) (map[string]bool, error) {
	rows, err := tx.QueryContext(
		ctx,
		s.alertClockSQL(`DELETE FROM source_map_upload_pins
			WHERE project_id = ? AND token = ? AND expires_at > CURRENT_TIMESTAMP
			RETURNING sha256`),
		projectID,
		token,
	)
	if err != nil {
		return nil, fmt.Errorf("consume source map upload pins: %w", err)
	}
	defer rows.Close()
	pinned := make(map[string]bool)
	for rows.Next() {
		var digest string
		if err := rows.Scan(&digest); err != nil {
			return nil, fmt.Errorf("scan source map upload pin: %w", err)
		}
		pinned[digest] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate source map upload pins: %w", err)
	}
	return pinned, nil
}

type sqlRowQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func queryStringSetChunk(
	ctx context.Context,
	q sqlRowQuerier,
	query string,
	projectID int,
	chunk []string,
	dest map[string]bool,
) error {
	args := make([]any, 0, len(chunk)+1)
	args = append(args, projectID)
	for _, value := range chunk {
		args = append(args, value)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return err
		}
		dest[value] = true
	}
	return rows.Err()
}

func inPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimRight(strings.Repeat("?,", n), ",")
}

func unreferencedDigests(candidates []string, referenced map[string]bool) []string {
	remaining := make([]string, 0, len(candidates))
	for _, digest := range candidates {
		if !referenced[digest] {
			remaining = append(remaining, digest)
		}
	}
	return remaining
}

func deduplicateNonEmptyStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, dup := seen[value]; dup {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func (s *Store) SourceMapArtifacts(ctx context.Context, projectID int, release string) ([]*SourceMapArtifact, error) {
	rows, err := s.client.SourceMapArtifact.Query().Where(
		sourcemapartifact.ProjectIDEQ(projectID), sourcemapartifact.ReleaseEQ(release),
	).Order(orderAsc(sourcemapartifact.FieldFilename)).All(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]*SourceMapArtifact, 0, len(rows))
	for _, row := range rows {
		result = append(result, sourceMapArtifactFromEnt(row))
	}
	return result, nil
}

func (s *Store) ListSourceMapReleases(ctx context.Context, projectID, limit int) ([]SourceMapRelease, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.db.QueryContext(
		ctx,
		bind(
			s.dialect,
			`SELECT release, COUNT(*) AS files, COALESCE(SUM(size), 0) AS total_size, MAX(created_at) AS created_at
			FROM source_map_artifacts
			WHERE project_id = ?
			GROUP BY release
			ORDER BY MAX(created_at) DESC, release ASC
			LIMIT ?`,
		),
		projectID,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]SourceMapRelease, 0, limit)
	for rows.Next() {
		var item SourceMapRelease
		var rawCreatedAt any
		if err := rows.Scan(&item.Release, &item.Files, &item.Size, &rawCreatedAt); err != nil {
			return nil, fmt.Errorf("scan source map release: %w", err)
		}
		createdAt, err := parseAggregateTime(rawCreatedAt)
		if err != nil {
			return nil, fmt.Errorf("parse source map release created_at for %q: %w", item.Release, err)
		}
		item.CreatedAt = createdAt
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func parseAggregateTime(raw any) (time.Time, error) {
	switch value := raw.(type) {
	case time.Time:
		return value.UTC(), nil
	case string:
		return parseAggregateTimeString(value)
	case []byte:
		return parseAggregateTimeString(string(value))
	default:
		return time.Time{}, fmt.Errorf("unsupported timestamp value type %T", raw)
	}
}

func parseAggregateTimeString(text string) (time.Time, error) {
	trimmed := strings.TrimSpace(text)
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999 +0000 UTC",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05 +0000 UTC",
		"2006-01-02 15:04:05",
	} {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized timestamp %q", text)
}

func (s *Store) DeleteSourceMapArtifacts(ctx context.Context, projectID int, release string) error {
	if s.dialect != dialect.Postgres {
		s.sourceMapMu.Lock()
		defer s.sourceMapMu.Unlock()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin source map delete: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.lockSourceMapProjectTx(ctx, tx, projectID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		bind(s.dialect, `DELETE FROM source_map_artifacts WHERE project_id = ? AND release = ?`),
		projectID,
		release,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteExpiredSourceMapRelease removes a release's metadata rows only if no
// artifact in that release has been created or refreshed at or after cutoff.
func (s *Store) DeleteExpiredSourceMapRelease(
	ctx context.Context,
	projectID int,
	release string,
	cutoff time.Time,
) (bool, error) {
	cutoff = cutoff.UTC().Round(0)
	if s.dialect != dialect.Postgres {
		s.sourceMapMu.Lock()
		defer s.sourceMapMu.Unlock()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin expired source map delete: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.lockSourceMapProjectTx(ctx, tx, projectID); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(
		ctx,
		bind(s.dialect, `DELETE FROM source_map_artifacts
			WHERE project_id = ? AND release = ?
			  AND NOT EXISTS (
				SELECT 1 FROM source_map_artifacts
				WHERE project_id = ? AND release = ? AND created_at >= ?
			  )`),
		projectID,
		release,
		projectID,
		release,
		cutoff,
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return affected > 0, nil
}

// ReferencedSourceMapDigests returns the subset of candidate revision digests
// for a project that are still needed: referenced by a stored artifact, pinned
// by an active in-flight upload (evaluated against the database clock per ADR
// 0010), or captured in the snapshot of Inbox work that may still be symbolicated
// (ADR 0006). All reads share one repeatable-read snapshot transaction so
// retention sees a single consistent view without scanning the entire project
// per page.
func (s *Store) ReferencedSourceMapDigests(
	ctx context.Context,
	projectID int,
	candidates []string,
) (map[string]bool, error) {
	unique := deduplicateNonEmptyStrings(candidates)
	if len(unique) == 0 {
		return map[string]bool{}, nil
	}
	txOpts := &sql.TxOptions{ReadOnly: true}
	if s.dialect == dialect.Postgres {
		txOpts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.db.BeginTx(ctx, txOpts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	referenced, err := s.readReferencedSourceMapDigestsTx(ctx, tx, projectID, unique)
	if err != nil {
		return nil, err
	}
	return referenced, tx.Commit()
}

// ClaimSourceMapOrphans atomically decides which candidate digests for a
// project are unreferenced (neither referenced by stored artifacts, captured by
// pending Inbox snapshots, nor actively pinned by an in-flight upload) and
// records bounded DB-clocked (ADR 0010) reclaim claims for those digests.
//
// The project lock is held ONLY for this metadata transaction and released
// before returning, so slow object-store deletions execute completely outside
// any database lock or reserved connection. Concurrent uploads of unrelated
// digests proceed without blocking, while uploads targeting a claimed digest
// observe ErrSourceMapSweepInProgress until the deletion finishes and releases
// its claim (or until the claim TTL expires after a crash).
func (s *Store) ClaimSourceMapOrphans(
	ctx context.Context,
	projectID int,
	digests []string,
	ttl time.Duration,
) (string, []string, error) {
	if ttl <= 0 {
		return "", nil, errors.New("source map sweep claim TTL must be positive")
	}
	uniqueDigests := deduplicateNonEmptyStrings(digests)
	if len(uniqueDigests) == 0 {
		return "", nil, nil
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", nil, fmt.Errorf("generate source map sweep claim token: %w", err)
	}
	token := hex.EncodeToString(raw[:])
	expiry, expiryArg := s.alertLeaseExpiry(ttl)
	if s.dialect != dialect.Postgres {
		s.sourceMapMu.Lock()
		defer s.sourceMapMu.Unlock()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, fmt.Errorf("begin source map sweep claim: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.lockSourceMapProjectTx(ctx, tx, projectID); err != nil {
		return "", nil, err
	}
	if _, err := tx.ExecContext(
		ctx,
		s.alertClockSQL(
			`DELETE FROM source_map_upload_pins WHERE project_id = ? AND expires_at <= CURRENT_TIMESTAMP`,
		),
		projectID,
	); err != nil {
		return "", nil, fmt.Errorf("prune expired source map upload pins: %w", err)
	}
	if err := s.pruneExpiredSourceMapSweepClaimsForCandidatesTx(ctx, tx, projectID, uniqueDigests); err != nil {
		return "", nil, err
	}
	referenced, err := s.readReferencedSourceMapDigestsTx(ctx, tx, projectID, uniqueDigests)
	if err != nil {
		return "", nil, err
	}
	unreferenced := unreferencedDigests(uniqueDigests, referenced)
	if len(unreferenced) == 0 {
		if err := tx.Commit(); err != nil {
			return "", nil, fmt.Errorf("commit source map sweep claim: %w", err)
		}
		return "", nil, nil
	}
	activeClaims, err := s.readActiveSourceMapSweepClaimsTx(ctx, tx, projectID, unreferenced)
	if err != nil {
		return "", nil, err
	}
	claimed := make([]string, 0, len(unreferenced))
	insertQuery := s.alertClockSQL(`INSERT INTO source_map_sweep_claims(
		token, project_id, sha256, expires_at
	) VALUES (?, ?, ?, ` + expiry + `)`)
	for _, digest := range unreferenced {
		if activeClaims[digest] {
			continue
		}
		if _, err := tx.ExecContext(ctx, insertQuery, token, projectID, digest, expiryArg); err != nil {
			return "", nil, fmt.Errorf("claim source map orphan %q: %w", digest, err)
		}
		claimed = append(claimed, digest)
	}
	if err := tx.Commit(); err != nil {
		return "", nil, fmt.Errorf("commit source map sweep claim: %w", err)
	}
	if len(claimed) == 0 {
		return "", nil, nil
	}
	return token, claimed, nil
}

// ReleaseSourceMapSweepClaims releases specific claimed digests owned by token
// after their object-store deletions finish (or were never started). It returns
// the subset of requested digests whose claim rows were no longer owned by
// token (for example because the fence expired before release).
func (s *Store) ReleaseSourceMapSweepClaims(
	ctx context.Context,
	projectID int,
	token string,
	digests []string,
) ([]string, error) {
	if token == "" {
		return nil, nil
	}
	uniqueDigests := deduplicateNonEmptyStrings(digests)
	if len(uniqueDigests) == 0 {
		return nil, nil
	}
	if s.dialect != dialect.Postgres {
		s.sourceMapMu.Lock()
		defer s.sourceMapMu.Unlock()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin source map sweep claim release: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.lockSourceMapProjectTx(ctx, tx, projectID); err != nil {
		return nil, err
	}
	deleteQuery := bind(
		s.dialect,
		`DELETE FROM source_map_sweep_claims WHERE project_id = ? AND token = ? AND sha256 = ?`,
	)
	var missing []string
	for _, digest := range uniqueDigests {
		res, err := tx.ExecContext(ctx, deleteQuery, projectID, token, digest)
		if err != nil {
			return nil, fmt.Errorf("release source map sweep claim %q: %w", digest, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("count released source map sweep claim %q: %w", digest, err)
		}
		if affected == 0 {
			missing = append(missing, digest)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit source map sweep claim release: %w", err)
	}
	return missing, nil
}

// PruneExpiredSourceMapSweepClaims removes leftover expired sweep claims in
// bounded batches using the database clock (ADR 0010).
func (s *Store) PruneExpiredSourceMapSweepClaims(ctx context.Context) (int, error) {
	stmt := s.alertClockSQL(`DELETE FROM source_map_sweep_claims WHERE (project_id, sha256) IN (
		SELECT project_id, sha256 FROM source_map_sweep_claims
		WHERE expires_at <= CURRENT_TIMESTAMP
		ORDER BY expires_at, project_id, sha256
		LIMIT ?
	)`)
	total := 0
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		result, err := s.db.ExecContext(ctx, stmt, retentionDeleteBatchSize)
		if err != nil {
			return total, fmt.Errorf("delete expired source map sweep claims: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("count deleted expired source map sweep claims: %w", err)
		}
		total += int(affected)
		if affected < retentionDeleteBatchSize {
			return total, nil
		}
	}
}

func (s *Store) rejectIfSourceMapSweepClaimedTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int,
	digests []string,
) error {
	unique := deduplicateNonEmptyStrings(digests)
	if len(unique) == 0 {
		return nil
	}
	activeClaims, err := s.readActiveSourceMapSweepClaimsTx(ctx, tx, projectID, unique)
	if err != nil {
		return err
	}
	if len(activeClaims) > 0 {
		fenced := make([]string, 0, len(activeClaims))
		for _, digest := range unique {
			if activeClaims[digest] {
				fenced = append(fenced, digest)
			}
		}
		return &SourceMapSweepInProgressError{Digests: fenced}
	}
	return nil
}

func (s *Store) pruneExpiredSourceMapSweepClaimsForCandidatesTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int,
	digests []string,
) error {
	for start := 0; start < len(digests); start += candidateLookupChunkSize {
		chunk := digests[start:min(start+candidateLookupChunkSize, len(digests))]
		args := make([]any, 0, len(chunk)+1)
		args = append(args, projectID)
		for _, digest := range chunk {
			args = append(args, digest)
		}
		query := s.alertClockSQL(
			`DELETE FROM source_map_sweep_claims WHERE project_id = ? AND expires_at <= CURRENT_TIMESTAMP AND sha256 IN (` +
				inPlaceholders(
					len(chunk),
				) + `)`,
		)
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("prune expired source map sweep claims: %w", err)
		}
	}
	return nil
}

func (s *Store) readActiveSourceMapSweepClaimsTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int,
	digests []string,
) (map[string]bool, error) {
	claimed := make(map[string]bool)
	for start := 0; start < len(digests); start += candidateLookupChunkSize {
		chunk := digests[start:min(start+candidateLookupChunkSize, len(digests))]
		query := s.alertClockSQL(
			`SELECT sha256 FROM source_map_sweep_claims WHERE project_id = ? AND expires_at > CURRENT_TIMESTAMP AND sha256 IN (` +
				inPlaceholders(
					len(chunk),
				) + `)`,
		)
		if err := queryStringSetChunk(ctx, tx, query, projectID, chunk, claimed); err != nil {
			return nil, err
		}
	}
	return claimed, nil
}

// PruneExpiredSourceMapUploadPins removes any leftover expired upload pins in
// bounded batches using the database clock (ADR 0010) so crashed uploads that
// failed before blob write do not grow the pin table unboundedly.
func (s *Store) PruneExpiredSourceMapUploadPins(ctx context.Context) (int, error) {
	stmt := s.alertClockSQL(`DELETE FROM source_map_upload_pins WHERE (token, sha256) IN (
		SELECT token, sha256 FROM source_map_upload_pins
		WHERE expires_at <= CURRENT_TIMESTAMP
		ORDER BY expires_at, token, sha256
		LIMIT ?
	)`)
	total := 0
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		result, err := s.db.ExecContext(ctx, stmt, retentionDeleteBatchSize)
		if err != nil {
			return total, fmt.Errorf("delete expired source map upload pins: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("count deleted expired source map upload pins: %w", err)
		}
		total += int(affected)
		if affected < retentionDeleteBatchSize {
			return total, nil
		}
	}
}

func (s *Store) readReferencedSourceMapDigestsTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int,
	candidates []string,
) (map[string]bool, error) {
	referenced := make(map[string]bool, len(candidates))
	if len(candidates) == 0 {
		return referenced, nil
	}
	if err := readReferencedSourceMapArtifactDigestsTx(
		ctx,
		tx,
		s.dialect,
		projectID,
		candidates,
		referenced,
	); err != nil {
		return nil, err
	}
	remaining := unreferencedDigests(candidates, referenced)
	if len(remaining) == 0 {
		return referenced, nil
	}
	if err := s.readPinnedSourceMapDigestsTx(ctx, tx, projectID, remaining, referenced); err != nil {
		return nil, err
	}
	remaining = unreferencedDigests(remaining, referenced)
	if len(remaining) == 0 {
		return referenced, nil
	}
	if err := readPendingSnapshotDigestsTx(ctx, tx, s.dialect, projectID, remaining, referenced); err != nil {
		return nil, err
	}
	return referenced, nil
}

func (s *Store) readPinnedSourceMapDigestsTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int,
	candidates []string,
	referenced map[string]bool,
) error {
	for start := 0; start < len(candidates); start += candidateLookupChunkSize {
		chunk := candidates[start:min(start+candidateLookupChunkSize, len(candidates))]
		query := s.alertClockSQL(
			`SELECT DISTINCT sha256 FROM source_map_upload_pins WHERE project_id = ? AND expires_at > CURRENT_TIMESTAMP AND sha256 IN (` +
				inPlaceholders(
					len(chunk),
				) + `)`,
		)
		if err := queryStringSetChunk(ctx, tx, query, projectID, chunk, referenced); err != nil {
			return err
		}
	}
	return nil
}

func readExistingSourceMapReleaseQuotaTx(
	ctx context.Context,
	tx *sql.Tx,
	dbDialect string,
	projectID int,
	release string,
	incoming map[string]SourceMapArtifactInput,
) (int, int64, error) {
	rows, err := tx.QueryContext(ctx, bind(dbDialect, `SELECT filename, size FROM source_map_artifacts
		WHERE project_id = ? AND release = ?`), projectID, release)
	if err != nil {
		return 0, 0, fmt.Errorf("read existing source map release quota: %w", err)
	}
	defer rows.Close()
	existingCount := 0
	var existingBytes int64
	for rows.Next() {
		var filename string
		var size int64
		if err := rows.Scan(&filename, &size); err != nil {
			return 0, 0, fmt.Errorf("scan source map release quota: %w", err)
		}
		if _, replaced := incoming[filename]; replaced {
			continue
		}
		existingCount++
		existingBytes += size
	}
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("iterate source map release quota: %w", err)
	}
	return existingCount, existingBytes, nil
}

func readReferencedSourceMapArtifactDigestsTx(
	ctx context.Context,
	tx *sql.Tx,
	dbDialect string,
	projectID int,
	candidates []string,
	referenced map[string]bool,
) error {
	for start := 0; start < len(candidates); start += candidateLookupChunkSize {
		chunk := candidates[start:min(start+candidateLookupChunkSize, len(candidates))]
		query := bind(
			dbDialect,
			`SELECT DISTINCT sha256 FROM source_map_artifacts WHERE project_id = ? AND sha256 IN (`+
				inPlaceholders(len(chunk))+`)`,
		)
		if err := queryStringSetChunk(ctx, tx, query, projectID, chunk, referenced); err != nil {
			return err
		}
	}
	return nil
}

// readPendingSnapshotDigestsTx checks whether any candidate digest is captured
// in an unfinished Inbox snapshot for projectID. Queries use
// telemetry_inbox_project_status(project_id, status), skip completed/terminal
// receipts, deduplicate identical release snapshots via SELECT DISTINCT, and
// retain only digests present in candidates.
func readPendingSnapshotDigestsTx(
	ctx context.Context,
	tx *sql.Tx,
	d string,
	projectID int,
	candidates []string,
	referenced map[string]bool,
) error {
	remaining := make(map[string]struct{}, len(candidates))
	for _, digest := range candidates {
		remaining[digest] = struct{}{}
	}
	rows, err := tx.QueryContext(ctx, bind(d, `SELECT DISTINCT source_map_snapshot FROM telemetry_inbox
		WHERE project_id = ? AND status IN ('pending', 'processing')`), projectID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		var snapshot map[string]string
		if err := json.Unmarshal(raw, &snapshot); err != nil {
			return fmt.Errorf("decode pending source map snapshot: %w", err)
		}
		for key, digest := range snapshot {
			if !strings.HasPrefix(key, "file:") {
				continue
			}
			if _, wanted := remaining[digest]; wanted {
				referenced[digest] = true
				delete(remaining, digest)
			}
		}
		if len(remaining) == 0 {
			break
		}
	}
	return rows.Err()
}
