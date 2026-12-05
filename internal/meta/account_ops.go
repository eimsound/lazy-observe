package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/eimsound/lazy-observe/internal/db/ent"
	"github.com/eimsound/lazy-observe/internal/db/ent/user"
)

const adminRoleAdvisoryLockNamespace = 7304

// ErrLastAdminProtected is returned when an update or deletion would leave the
// platform without any admin account.
var ErrLastAdminProtected = errors.New("cannot remove or demote the last admin")

// IsLastAdminProtected reports whether an error was caused by last-admin
// protection.
func IsLastAdminProtected(err error) bool {
	return errors.Is(err, ErrLastAdminProtected)
}

func userRoleRank(role string) int {
	switch role {
	case string(user.RoleAdmin):
		return 2
	case string(user.RoleUser):
		return 1
	default:
		return 0
	}
}

func isUserRoleDowngrade(current user.Role, next string) bool {
	if next == "" {
		return false
	}
	return userRoleRank(next) < userRoleRank(string(current))
}

type sqlTxDriver struct {
	entsql.Conn
	dialect string
}

func (d *sqlTxDriver) Dialect() string                        { return d.dialect }
func (d *sqlTxDriver) Tx(context.Context) (dialect.Tx, error) { return dialect.NopTx(d), nil }
func (d *sqlTxDriver) Close() error                           { return nil }

func (s *Store) beginAdminRoleTx(ctx context.Context, lock bool) (*sql.Tx, *dbent.Client, error) {
	sqlTx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	if lock && s.dialect == dialect.Postgres {
		lockCtx := ctx
		if s.startupLockTimeout > 0 {
			var cancel context.CancelFunc
			lockCtx, cancel = context.WithTimeout(ctx, s.startupLockTimeout)
			defer cancel()
		}
		if _, err := sqlTx.ExecContext(
			lockCtx,
			`SELECT pg_advisory_xact_lock($1, $2)`,
			adminRoleAdvisoryLockNamespace,
			0,
		); err != nil {
			_ = sqlTx.Rollback()
			if ctx.Err() != nil {
				return nil, nil, fmt.Errorf("acquire PostgreSQL admin role mutation lock: %w", ctx.Err())
			}
			if lockCtx.Err() != nil && s.startupLockTimeout > 0 {
				return nil, nil, fmt.Errorf(
					"timed out acquiring PostgreSQL admin role mutation lock after %s: %w",
					s.startupLockTimeout,
					lockCtx.Err(),
				)
			}
			return nil, nil, fmt.Errorf("acquire PostgreSQL admin role mutation lock: %w", err)
		}
	}
	txClient := dbent.NewClient(dbent.Driver(&sqlTxDriver{
		Conn:    entsql.Conn{ExecQuerier: sqlTx},
		dialect: s.dialect,
	}))
	return sqlTx, txClient, nil
}

func ensureNotLastAdminTx(ctx context.Context, txClient *dbent.Client) error {
	count, err := txClient.User.Query().Where(user.RoleEQ(user.RoleAdmin)).Count(ctx)
	if err != nil {
		return err
	}
	if count <= 1 {
		return ErrLastAdminProtected
	}
	return nil
}
