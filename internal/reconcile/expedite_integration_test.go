//go:build integration

package reconcile

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestExpeditePSPReadsLeavesHeldReadsBlocked(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "reconcile_exp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	custID := uuid.New()
	prodID := uuid.New()
	pspHeld := uuid.New()
	pspFree := uuid.New()
	subHeld := uuid.New()
	subFree := uuid.New()
	holdIncident := uuid.New()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	later := now.Add(time.Hour)

	pool := database.DataPool()
	_, err = pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "exp-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspHeld, MerchantID: mid.UUID(), Key: "stripe-held", Rail: "stripe", Environment: "test", AccountID: "acct_held"})
		require.NoError(t, err)
		_, err = q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspFree, MerchantID: mid.UUID(), Key: "stripe-free", Rail: "stripe", Environment: "test", AccountID: "acct_free"})
		require.NoError(t, err)

		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		for _, sub := range []struct {
			id  uuid.UUID
			psp uuid.UUID
			ref string
		}{
			{subHeld, pspHeld, "sub_held"},
			{subFree, pspFree, "sub_free"},
		} {
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id)
				VALUES ($1, $2, $3, 'active', 'stripe', 'provider', true, $4, $5, $6)`,
				mid.UUID(), sub.id, prodID, sub.ref, custID, sub.psp)
			require.NoError(t, err)
		}

		_, err = q.QueuePSPReads(ctx, gen.QueuePSPReadsParams{MerchantID: mid.UUID(), Ids: []uuid.UUID{subHeld, subFree}, Reason: "requested", DueAt: later})
		require.NoError(t, err)

		n, err := q.BlockPSPReads(ctx, gen.BlockPSPReadsParams{MerchantID: mid.UUID(), PspID: pspHeld, IncidentID: holdIncident})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)

		psps, err := q.ExpeditePSPReads(ctx, gen.ExpeditePSPReadsParams{MerchantID: mid.UUID(), Now: now})
		require.NoError(t, err)
		require.Equal(t, []uuid.UUID{pspFree}, psps, "only unblocked PSP reads must be expedited")

		var heldBlocked *uuid.UUID
		var heldDue time.Time
		require.NoError(t, tx.QueryRow(ctx, `SELECT blocked_by, due_at FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND subscription_id = $2`,
			mid.UUID(), subHeld).Scan(&heldBlocked, &heldDue))
		require.NotNil(t, heldBlocked, "blocked read must retain its holding incident")
		require.Equal(t, holdIncident, *heldBlocked)
		require.True(t, heldDue.Equal(later), "blocked read due_at must not be modified")

		var freeBlocked *uuid.UUID
		var freeDue time.Time
		require.NoError(t, tx.QueryRow(ctx, `SELECT blocked_by, due_at FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND subscription_id = $2`,
			mid.UUID(), subFree).Scan(&freeBlocked, &freeDue))
		require.Nil(t, freeBlocked)
		require.True(t, freeDue.Equal(now), "unblocked read must be expedited to now")
		return nil
	})
	require.NoError(t, err)
}
