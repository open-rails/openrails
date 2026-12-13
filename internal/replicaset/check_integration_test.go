//go:build integration

package replicaset

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestCheckSkipsHealthyMerchantsAndSettlesDisagreements(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("OPENRAILS_E2E_DSN"))
	}
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN / OPENRAILS_E2E_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:14]
	schema := "rset_skip_" + suffix
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	merchantIDs := make(map[string]uuid.UUID, 5)
	for _, slug := range []string{"m-one", "m-two", "m-three", "m-four", "m-five"} {
		id := uuid.New()
		merchantIDs[slug] = id
		_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("merchants")+` (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
			id, slug)
		require.NoError(t, err)
	}

	r1, r2 := uuid.New(), uuid.New()
	agreeJSON := `{"m-one":"fp1","m-two":"fp2","m-three":"fp3","m-four":"fp4","m-five":"fp5"}`
	differJSON := `{"m-one":"fp1","m-two":"fp2","m-three":"fp3-DIFF","m-four":"fp4","m-five":"fp5"}`

	// 1. Single healthy replica: 0 per-merchant transactions opened.
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("replicas")+`
		(id, version, redis, redis_since, event_store, merchant_configs, merchant_config_default, started_at, seen_at)
		VALUES ($1, 'v0.296.0', 'redis-1', now() - interval '10 minutes', 'ch-1', $2::jsonb, 'undeclared', now() - interval '10 minutes', now())`,
		r1, agreeJSON)
	require.NoError(t, err)

	var txMerchants []uuid.UUID
	_, err = check(ctx, database, func(mid uuid.UUID) { txMerchants = append(txMerchants, mid) })
	require.NoError(t, err)
	require.Empty(t, txMerchants, "single healthy replica must open 0 per-merchant transactions")

	// 2. Two agreeing live replicas: still 0 per-merchant transactions opened.
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("replicas")+`
		(id, version, redis, redis_since, event_store, merchant_configs, merchant_config_default, started_at, seen_at)
		VALUES ($1, 'v0.296.0', 'redis-1', now() - interval '10 minutes', 'ch-1', $2::jsonb, 'undeclared', now() - interval '10 minutes', now())`,
		r2, agreeJSON)
	require.NoError(t, err)

	txMerchants = nil
	_, err = check(ctx, database, func(mid uuid.UUID) { txMerchants = append(txMerchants, mid) })
	require.NoError(t, err)
	require.Empty(t, txMerchants, "agreeing replicas must open 0 per-merchant transactions")

	// 3. Replicas disagree on m-three only: ONLY m-three opens a MerchantTx and raises an incident.
	_, err = rawPool.Exec(ctx, `UPDATE `+tbl("replicas")+` SET merchant_configs = $2::jsonb, seen_at = now() WHERE id = $1`,
		r2, differJSON)
	require.NoError(t, err)

	txMerchants = nil
	_, err = check(ctx, database, func(mid uuid.UUID) { txMerchants = append(txMerchants, mid) })
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{merchantIDs["m-three"]}, txMerchants, "only the disagreeing merchant must open a MerchantTx")

	var openCount int
	require.NoError(t, rawPool.QueryRow(ctx,
		`SELECT count(*) FROM `+tbl("incidents")+` WHERE merchant_id = $1 AND type = $2 AND state = 'open'`,
		merchantIDs["m-three"], IncidentType).Scan(&openCount))
	require.Equal(t, 1, openCount)

	// 4. Replicas agree again: ONLY m-three (which has the open incident) opens a MerchantTx to resolve it.
	_, err = rawPool.Exec(ctx, `UPDATE `+tbl("replicas")+` SET merchant_configs = $2::jsonb, seen_at = now() WHERE id = $1`,
		r2, agreeJSON)
	require.NoError(t, err)

	txMerchants = nil
	_, err = check(ctx, database, func(mid uuid.UUID) { txMerchants = append(txMerchants, mid) })
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{merchantIDs["m-three"]}, txMerchants, "merchant with open incident must open a MerchantTx to resolve")

	require.NoError(t, rawPool.QueryRow(ctx,
		`SELECT count(*) FROM `+tbl("incidents")+` WHERE merchant_id = $1 AND type = $2 AND state = 'open'`,
		merchantIDs["m-three"], IncidentType).Scan(&openCount))
	require.Zero(t, openCount)

	// 5. Back to healthy steady state: 0 per-merchant transactions again.
	txMerchants = nil
	_, err = check(ctx, database, func(mid uuid.UUID) { txMerchants = append(txMerchants, mid) })
	require.NoError(t, err)
	require.Empty(t, txMerchants, "resolved healthy steady state must return to 0 per-merchant transactions")
}
