//go:build integration

package critical_test

import (
	"context"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db"
)

// withTaggedSessions gives the engine a direct session configuration whose
// sessions carry the world's schema as their application name, so a scenario
// sees every session the engine dials. Its pool is the world's, in the
// pooler-safe mode a session configuration requires.
func withTaggedSessions(w *world) {
	cfg := w.pool.Config()
	cfg.ConnConfig.RuntimeParams["application_name"] = w.schema
	w.deps.PostgresSession = cfg
	pooled := w.pool.Config()
	pooled.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheDescribe
	pool, err := pgxpool.NewWithConfig(context.Background(), pooled)
	if err != nil {
		panic(err)
	}
	w.deps.Postgres = pool
}

// heldSessions counts the world's direct sessions that are not listening:
// those a lock would hold.
func heldSessions(t *testing.T, w *world) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
WHERE application_name = $1 AND query <> '' AND query NOT LIKE 'LISTEN %'`, w.schema).Scan(&n))
	return n
}

// worldDB is the world's database as a host's one-off process opens it,
// sessions tagged as the engine's when it has a session configuration.
func worldDB(t *testing.T, w *world) *db.DB {
	t.Helper()
	database, err := db.NewWithPGXPoolAndSessions(slog.Default(), w.deps.Postgres, w.schema, w.deps.PostgresSession)
	require.NoError(t, err)
	return database
}
