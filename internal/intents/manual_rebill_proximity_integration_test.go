//go:build integration

package intents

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
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/collection"
)

type stubProximityMerchantConfig struct{}

func (stubProximityMerchantConfig) MerchantSettings(context.Context, billing.MerchantID) (string, billing.MerchantSettings, error) {
	return "Test Shop", billing.MerchantSettings{}, nil
}
func (stubProximityMerchantConfig) MerchantMessages(context.Context, billing.MerchantID) (billing.MessageSettings, error) {
	return billing.MessageSettings{}, nil
}
func (stubProximityMerchantConfig) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.PricingUnit, error) {
	return nil, nil
}
func (stubProximityMerchantConfig) MerchantNotifications(context.Context, billing.MerchantID) (*billing.NotificationsConfig, error) {
	return nil, nil
}
func (stubProximityMerchantConfig) MerchantEventNotices(context.Context, billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return nil, nil
}
func (stubProximityMerchantConfig) LoadMerchantConfig(context.Context, billing.MerchantID) error {
	return nil
}

func TestEnqueueScheduledManualRebillThreeDayProximityAndSupersede(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "intents_nmi_prox_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	database.SetMerchantConfig(stubProximityMerchantConfig{})
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	now := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
	mid := uuid.New()
	pspID := uuid.New()
	vaultID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'limited', false)`,
		mid, "int-prox-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-main', 'nmi', 'test', '579145')`,
		pspID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.card_vaults (id, merchant_id, psp_id, kind) VALUES ($1, $2, $3, 'nmi')`,
		vaultID, mid, pspID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		prodID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.prices (
			id, merchant_id, product_id, key, public_id, kind, amount, currency,
			billing_interval_hours, access_duration_hours, archived, revision, edits
		) VALUES ($1, $2, $3, 'monthly', 'pro:monthly', 'fixed', 10000000, 'USD', 720, 720, false, 1, 0)
	`, priceID, mid, prodID)
	require.NoError(t, err)

	invNum := 0
	seedSub := func(key string, nextBill time.Time, withMandate bool) uuid.UUID {
		t.Helper()
		invNum++
		custID := uuid.New()
		pmID := uuid.New()
		subID := uuid.New()
		periodA := nextBill.Add(-30 * 24 * time.Hour)
		prior := periodA.Add(-30 * 24 * time.Hour)
		resumedAt := now.Add(-24 * time.Hour)

		_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, $3)`, custID, mid, key)
		require.NoError(t, err)
		_, err = database.DataPool().Exec(ctx, `
			INSERT INTO billing.payment_methods (
				id, merchant_id, customer_id, rail, psp_id, custodian, card_vault_id,
				rail_customer_ref, rail_method_ref, card_brand, card_last4, card_exp_month, card_exp_year,
				charge_via, status
			) VALUES ($1, $2, $3, 'nmi', $4, 'nmi', $5, $6, '1', 'visa', '4242', 12, 2030, 'pan_proxy', 'active')
		`, pmID, mid, custID, pspID, vaultID, "vault-"+key)
		require.NoError(t, err)
		_, err = database.DataPool().Exec(ctx, `
			INSERT INTO billing.subscriptions (
				id, merchant_id, customer_id, product_id, price_id, payment_method_id, psp_id,
				status, dunning_state, rail, collection_policy, card_subscription, rail_subscription_id,
				access_duration_hours_snapshot, started_at, current_period_starts_at, current_period_ends_at, provider_read_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, 'past_due', 'resumed_backlog', 'nmi', 'nmi_schedule', true, $8, 720, $9, $9, $10, $11)
		`, subID, mid, custID, prodID, priceID, pmID, pspID, "nmi-"+key, prior, periodA, now)
		require.NoError(t, err)
		if withMandate {
			_, err = database.DataPool().Exec(ctx, `
				INSERT INTO billing.mandates (
					id, merchant_id, customer_id, payment_method_id, psp_id, rail, kind, subscription_id,
					status, card_brand, initial_transaction_id, accepted_at
				) VALUES ($1, $2, $3, $4, $5, 'nmi', 'recurring', $6, 'active', 'visa', $7, $8)
			`, uuid.New(), mid, custID, pmID, pspID, subID, "init-"+key, prior)
			require.NoError(t, err)
		}
		_, err = database.DataPool().Exec(ctx, `
			INSERT INTO billing.invoices (
				id, merchant_id, customer_id, subscription_id, origin, subscription_bill_kind,
				collection_owner, status, payment_status, currency, subtotal, discount_amount,
				shipping_amount, shipping_provider, tax_amount, tax_inclusive_amount, tax_provider,
				tax_exempt, total, number, finalized_at, collection_method,
				period_starts_at, period_ends_at, due_at, next_collection_attempt_at,
				dunning_declines, dunning_transient_declines, dunning_resumed_at
			) VALUES (
				$1, $2, $3, $4, 'subscription', 'renewal',
				'nmi_schedule', 'open', 'requires_payment_method', 'USD', 10000000, 0,
				0, 'none', 0, 0, 'none',
				'none', 10000000, $5, $6, 'charge_automatically',
				$6, $7, $6, $8,
				0, 0, $9
			)
		`, uuid.New(), mid, custID, subID, invNum, periodA, nextBill, now.Add(-time.Minute), resumedAt)
		require.NoError(t, err)
		return subID
	}

	mctx := merchant.WithID(ctx, billing.MerchantID(mid))
	clk := clockwork.NewFakeClockAt(now)

	// 1. Sub 5 days before next bill admits normally with ExpiresAt capped at nextBill - 72h.
	farNext := now.Add(5 * 24 * time.Hour)
	subFar := seedSub("far", farNext, true)
	act, err := EnqueueScheduledManualRebill(mctx, database, clk, subFar)
	require.NoError(t, err)
	require.Equal(t, StatusPending, act.Status)
	require.NotNil(t, act.ExpiresAt)
	wantCutoff := farNext.Add(-collection.NMIDunningCutoffBeforeNextBill)
	require.True(t, act.ExpiresAt.Equal(wantCutoff), "ExpiresAt=%v want %v", act.ExpiresAt, wantCutoff)

	// 2. When the parked action ages into < 3d before next bill, re-enqueuing supersedes it
	// and returns ErrRebillNearNextBill.
	clk.Advance(3 * 24 * time.Hour) // now 2 days before farNext
	_, err = EnqueueScheduledManualRebill(mctx, database, clk, subFar)
	require.ErrorIs(t, err, ErrRebillNearNextBill)
	var actStatus string
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT status FROM billing.actions WHERE merchant_id = $1 AND id = $2`, mid, act.ID).Scan(&actStatus))
	require.Equal(t, StatusSuperseded, actStatus, "parked unsubmitted manual_rebill inside 72h cutoff must be superseded")

	// 3. Sub 2 days before next bill (even without a mandate) returns ErrRebillNearNextBill,
	// not ErrAgreementRequired, and creates zero actions.
	subNearNoMandate := seedSub("near-no-mandate", clk.Now().Add(48*time.Hour), false)
	_, err = EnqueueScheduledManualRebill(mctx, database, clk, subNearNoMandate)
	require.ErrorIs(t, err, ErrRebillNearNextBill)
	var count int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM billing.actions WHERE merchant_id = $1 AND subscription_id = $2`,
		mid, subNearNoMandate).Scan(&count))
	require.Zero(t, count)
}
