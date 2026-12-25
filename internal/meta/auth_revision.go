package meta

import (
	"context"
	"database/sql"
	"errors"

	dbent "github.com/eimsound/lazy-observe/internal/db/ent"
)

// AuthRevision returns the persistent monotonic authentication revision from
// the metadata database. Every auth-affecting metadata write increments this
// counter in the same transaction as the mutation so separate processes (such
// as the admin CLI without Redis) immediately invalidate cached credentials.
func (s *Store) AuthRevision(ctx context.Context) (uint64, error) {
	var rev int64
	if err := s.db.QueryRowContext(ctx, `SELECT revision FROM auth_cache_state WHERE id = 1`).Scan(&rev); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	if rev < 0 {
		return 0, nil
	}
	return uint64(rev), nil
}

// beginAuthTx starts a metadata transaction and binds an Ent client to it so
// auth-affecting Ent writes and the auth_cache_state revision bump commit
// atomically in one transaction.
func (s *Store) beginAuthTx(ctx context.Context) (*sql.Tx, *dbent.Client, error) {
	return s.beginAdminRoleTx(ctx, false)
}

// bumpAuthRevisionTx increments the singleton auth_cache_state counter inside
// an open transaction. Callers MUST invoke this as the final statement right
// before Commit so acquiring the singleton row lock last cannot introduce a
// deadlock cycle with any other table locks.
func (s *Store) bumpAuthRevisionTx(ctx context.Context, tx *sql.Tx) error {
	res, err := tx.ExecContext(ctx, `UPDATE auth_cache_state SET revision = revision + 1 WHERE id = 1`)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO auth_cache_state(id, revision) VALUES (1, 1)
			 ON CONFLICT(id) DO UPDATE SET revision = auth_cache_state.revision + 1`,
		); err != nil {
			return err
		}
	}
	return nil
}

// commitAuthTx commits an auth-affecting transaction and advances the process-
// local revision counter. Even if Commit returns an error, the transaction may
// have committed on the database server before the driver received the reply,
// so the local revision still advances to fail closed against stale cache hits.
func (s *Store) commitAuthTx(tx *sql.Tx) error {
	err := tx.Commit()
	s.revision.Add(1)
	return err
}
