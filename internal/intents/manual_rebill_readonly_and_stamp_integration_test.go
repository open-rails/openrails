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
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

type countingManualRebillStub struct {
	execCalls int
}

func (*countingManualRebillStub) Type() string                { return subscriptions.TypeManualRebill }
func (*countingManualRebillStub) Backoff(int32) time.Duration { return time.Minute }
func (*countingManualRebillStub) Verify(context.Context, gen.BillingAction) Outcome {
	return Ambiguous("unused")
}
func (*countingManualRebillStub) CheckRelevance(context.Context, gen.BillingAction) (Relevance, error) {
	return StillRelevant(), nil
}
func (s *countingManualRebillStub) Execute(context.Context, gen.BillingAction) Outcome {
	s.execCalls++
	return Succeeded(nil)
}

func TestManualRebillExactInvoiceStampAndReadOnlyStaging(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "intents_nmi_ro_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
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
	custID := uuid.New()
	pmID := uuid.New()
	subID := uuid.New()
	invID := uuid.New()

	nextBill := now.Add(10 * 24 * time.Hour)
	periodA := nextBill.Add(-30 * 24 * time.Hour)
	prior := periodA.Add(-30 * 24 * time.Hour)

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO `+schema+`.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'readonly', false)`,
		mid, "int-ro-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO `+schema+`.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-main', 'nmi', 'test', '579145')`,
		pspID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO `+schema+`.card_vaults (id, merchant_id, psp_id, kind) VALUES ($1, $2, $3, 'nmi')`,
		vaultID, mid, pspID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO `+schema+`.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		prodID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO `+schema+`.prices (
			id, merchant_id, product_id, key, public_id, kind, amount, currency,
			billing_interval_hours, access_duration_hours, archived, revision, edits
		) VALUES ($1, $2, $3, 'monthly', 'pro:monthly', 'fixed', 10000000, 'USD', 720, 720, false, 1, 0)
	`, priceID, mid, prodID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.customers (id, merchant_id, key) VALUES ($1, $2, 'cust-1')`, custID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO `+schema+`.payment_methods (
			id, merchant_id, customer_id, rail, psp_id, custodian, card_vault_id,
			rail_customer_ref, rail_method_ref, card_brand, card_last4, card_exp_month, card_exp_year,
			charge_via, status
		) VALUES ($1, $2, $3, 'nmi', $4, 'nmi', $5, 'vault-ro-1', '1', 'visa', '4242', 12, 2030, 'pan_proxy', 'active')
	`, pmID, mid, custID, pspID, vaultID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO `+schema+`.subscriptions (
			id, merchant_id, customer_id, product_id, price_id, payment_method_id, psp_id,
			status, dunning_state, rail, collection_policy, card_subscription, rail_subscription_id,
			access_duration_hours_snapshot, started_at, current_period_starts_at, current_period_ends_at, provider_read_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, 'past_due', 'resumed_backlog', 'nmi', 'nmi_schedule', true, 'nmi-ro-1', 720, $8, $8, $9, $10)
	`, subID, mid, custID, prodID, priceID, pmID, pspID, prior, periodA, now)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO `+schema+`.mandates (
			id, merchant_id, customer_id, payment_method_id, psp_id, rail, kind, subscription_id,
			status, card_brand, initial_transaction_id, accepted_at
		) VALUES ($1, $2, $3, $4, $5, 'nmi', 'recurring', $6, 'active', 'visa', 'init-ro-1', $7)
	`, uuid.New(), mid, custID, pmID, pspID, subID, prior)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO `+schema+`.invoices (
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
			'none', 10000000, 1, $5, 'charge_automatically',
			$5, $6, $5, $7,
			0, 0, $7
		)
	`, invID, mid, custID, subID, periodA, nextBill, now.Add(-time.Minute))
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, billing.MerchantID(mid))
	clk := clockwork.NewFakeClockAt(now)

	// 1. Pure outbox (#1761): under readonly posture, scheduled manual_rebill
	// IS staged into billing.actions with exact invoice_id stamped onto OrderReference.
	act, err := EnqueueScheduledManualRebill(mctx, database, clk, subID)
	require.NoError(t, err)
	require.NotNil(t, act.InvoiceID)
	require.Equal(t, invID, *act.InvoiceID)

	p, err := subscriptions.DecodeManualRebillPayload(act)
	require.NoError(t, err)
	require.NotNil(t, p.InvoiceID)
	require.Equal(t, invID, *p.InvoiceID)
	require.Equal(t, invID.String(), p.OrderReference, "manual_rebill must stamp exact invoice_id as OrderReference (NMI orderid)")

	// 2. Outbox executor strictly parks the staged manual_rebill on hold.controls
	// under readonly (and limited), making ZERO provider calls.
	stub := &countingManualRebillStub{}
	reg := NewRegistry()
	reg.Register(stub)
	runner := &Runner{
		Store:    NewStore(database),
		Registry: reg,
		Controls: controls.View{DB: database},
		Clock:    clk,
		Log:      logger,
	}
	var parked gen.BillingAction
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var rerr error
		parked, rerr = runner.ExecuteDueByID(ctx, act.ID)
		return rerr
	}))
	require.Zero(t, stub.execCalls, "readonly posture must park manual_rebill at outbox executor with zero provider calls")
	require.Equal(t, StatusPending, parked.Status)
	require.NotNil(t, parked.BlockedBy, "parked manual_rebill must be blocked on hold.controls")

	// Under limited posture, system-origin manual_rebill still parks with zero provider calls.
	_, err = database.DataPool().Exec(ctx, `UPDATE `+schema+`.merchants SET writes = 'limited' WHERE id = $1`, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `UPDATE `+schema+`.actions SET blocked_by = NULL, next_attempt_at = $2 WHERE id = $1`, act.ID, now)
	require.NoError(t, err)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var rerr error
		parked, rerr = runner.ExecuteDueByID(ctx, act.ID)
		return rerr
	}))
	require.Zero(t, stub.execCalls, "limited posture must park system-origin manual_rebill at outbox executor with zero provider calls")
	require.Equal(t, StatusPending, parked.Status)
	require.NotNil(t, parked.BlockedBy, "system manual_rebill under limited must remain blocked on hold.controls")
}
