package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails/internal/pgsession"
)

// SessionConfig is the direct configuration sessions are dialed from when
// the query pool is a transaction pooler; nil when the pool is direct.
func (d *DB) SessionConfig() *pgxpool.Config {
	if d == nil || d.direct == nil {
		return nil
	}
	return pgsession.InUTC(d.direct.Copy())
}

// ConnectSession dials a dedicated connection for a session-scoped operation
// (a LISTEN, a session advisory lock): from the direct configuration when the
// query pool is a transaction pooler, else from the pool's. The caller closes
// it when the operation ends.
func (d *DB) ConnectSession(ctx context.Context) (*pgx.Conn, error) {
	if d == nil || d.pool == nil {
		return nil, errors.New("db: opening a session requires a pool-backed DB")
	}
	return pgsession.Dial(ctx, d.SessionDialConfig())
}

// SessionDialConfig is what ConnectSession dials: the direct configuration
// when the pool is a transaction pooler, else the pool's.
func (d *DB) SessionDialConfig() *pgxpool.Config {
	if d.direct != nil {
		return pgsession.InUTC(d.direct.Copy())
	}
	return pgsession.InUTC(d.pool.Config())
}

// MigrationPool supplies direct sessions to the migrator without changing
// ownership of the application pool. release closes only the temporary pool.
func (d *DB) MigrationPool(ctx context.Context) (*pgxpool.Pool, func(), error) {
	if d.direct == nil {
		return d.pool, func() {}, nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, pgsession.InUTC(d.direct.Copy())) //openrails:connection the migrator's direct sessions, from the host's settings
	if err != nil {
		return nil, nil, err
	}
	if err := RequireSameDatabase(ctx, d.pool, pool); err != nil {
		pool.Close()
		return nil, nil, fmt.Errorf("direct Postgres session database: %w", err)
	}
	return pool, pool.Close, nil
}

// WarnUnlessUTC warns when the pool's sessions are not in UTC. OpenRails' SQL
// computes its days in UTC whatever the zone, so billing runs on; the zone is
// a host's misconfiguration to fix. A zone at a zero offset in January and
// July (UTC, Etc/UTC, GMT) is UTC.
func (d *DB) WarnUnlessUTC(ctx context.Context, log *slog.Logger) {
	if d == nil || d.pool == nil {
		return
	}
	warnPoolUnlessUTC(ctx, log, d.pool, "database")
	if d.readPool != nil && d.readPool != d.pool {
		warnPoolUnlessUTC(ctx, log, d.readPool, "read-replica database")
	}
}

func warnPoolUnlessUTC(ctx context.Context, log *slog.Logger, pool *pgxpool.Pool, name string) {
	var zone string
	var utc bool
	err := pool.QueryRow(ctx, `SELECT current_setting('TimeZone'),
		extract(timezone FROM timestamptz '2026-01-15 12:00Z') = 0 AND extract(timezone FROM timestamptz '2026-07-15 12:00Z') = 0`).Scan(&zone, &utc)
	switch {
	case err != nil:
		log.WarnContext(ctx, "could not read the "+name+" pool's time zone; OpenRails expects UTC", "error", err)
	case !utc:
		log.WarnContext(ctx, "the "+name+" pool's sessions are not in UTC: set timezone=UTC in its connection string or as the database's default", "time_zone", zone)
	}
}
