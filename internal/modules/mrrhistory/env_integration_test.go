//go:build integration

package mrrhistory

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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

type projEnv struct {
	pool    *pgxpool.Pool
	db      *db.DB
	schema  string
	mid     billing.MerchantID
	mctx    context.Context
	pspA    uuid.UUID
	pspB    uuid.UUID
	prodA   uuid.UUID
	prodB   uuid.UUID
	priceA  uuid.UUID
	priceB  uuid.UUID
	priceB2 uuid.UUID
	priceC  uuid.UUID
}

func newProjEnv(t *testing.T) *projEnv {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "mrr_proj_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	env := &projEnv{
		pool:    rawPool,
		db:      database,
		schema:  schema,
		mid:     billing.MerchantID(uuid.New()),
		pspA:    uuid.New(),
		pspB:    uuid.New(),
		prodA:   uuid.New(),
		prodB:   uuid.New(),
		priceA:  uuid.New(),
		priceB:  uuid.New(),
		priceB2: uuid.New(),
		priceC:  uuid.New(),
	}
	env.mctx = merchant.WithID(ctx, env.mid)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		env.mid.UUID(), "mproj-"+uuid.NewString()[:8])
	require.NoError(t, err)

	err = database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id)
			VALUES ($1, $2, 'stripe-a', 'stripe', 'test', 'acct_a'),
			       ($1, $3, 'nmi-b', 'nmi', 'test', 'acct_b')`, env.mid.UUID(), env.pspA, env.pspB)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived)
			VALUES ($1, $2, 'prod-a', 'Prod A', 'core', 1, false),
			       ($1, $3, 'prod-b', 'Prod B', NULL, 0, false)`, env.mid.UUID(), env.prodA, env.prodB)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits)
			VALUES ($1, $2, $3, 'p-a', 'prod-a:p-a', 'fixed', 2000, 'USD', 1, false, 1, 0),
			       ($1, $4, $3, 'p-b', 'prod-a:p-b', 'fixed', 3500, 'USD', 1, false, 1, 0),
			       ($1, $5, $6, 'p-b2', 'prod-b:p-b2', 'fixed', 1000, 'USD', 1, false, 1, 0),
			       ($1, $7, $6, 'p-c', 'prod-b:p-c', 'fixed', 1500, 'EUR', 1, false, 1, 0)`,
			env.mid.UUID(), env.priceA, env.prodA, env.priceB, env.priceB2, env.prodB, env.priceC)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)
	return env
}

func (e *projEnv) addCustomer(t *testing.T) uuid.UUID {
	t.Helper()
	cid := uuid.New()
	err := e.db.MerchantTx(e.mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, e.mid.UUID(), cid)
		return err
	})
	require.NoError(t, err)
	return cid
}

func (e *projEnv) addSub(t *testing.T, custID, pspID, prodID, priceID uuid.UUID, status string, startedAt time.Time) (uuid.UUID, uuid.UUID) {
	t.Helper()
	subID := uuid.New()
	itemID := uuid.New()
	var endReason *string
	var endedAt *time.Time
	if status == "canceled" || status == "ended" {
		status = "ended"
		er := "user"
		endReason = &er
		ea := startedAt.Add(time.Hour)
		endedAt = &ea
	}
	rail := "stripe"
	if pspID == e.pspB {
		rail = "nmi"
	}
	err := e.db.MerchantTx(e.mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, psp_id, product_id, price_id, status, end_reason, rail, collection_policy, card_subscription, started_at, ended_at, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'engine', true, $10, $11, $10, $10)`,
			e.mid.UUID(), subID, custID, pspID, prodID, priceID, status, endReason, rail, startedAt, endedAt)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO billing.subscription_items (
			merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, true, 1, $7, $7)`,
			e.mid.UUID(), itemID, subID, custID, prodID, priceID, startedAt)
		return err
	})
	require.NoError(t, err)
	return subID, itemID
}
