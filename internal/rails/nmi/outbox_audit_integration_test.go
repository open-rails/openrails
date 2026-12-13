//go:build integration

package nmi

import (
	"context"
	"encoding/json"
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
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestNMIOutboxAuditRelevanceFixes(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "nmi_audit_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, time.December, 12, 12, 0, 0, 0, time.UTC)
	mid, pspID, vaultID, prodID, priceID, custID, pmID, subID, dispID :=
		uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()

	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'readonly', false)`, mid, "nmi-aud-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'test', '579145')`, pspID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.card_vaults (id, merchant_id, psp_id, kind) VALUES ($1, $2, $3, 'nmi')`, vaultID, mid, pspID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`, prodID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.prices (id, merchant_id, product_id, key, public_id, kind, amount, currency, billing_interval_hours, access_duration_hours, archived, revision, edits) VALUES ($1, $2, $3, 'm', 'pro:m', 'fixed', 10000000, 'USD', 720, 720, false, 1, 0)`, priceID, mid, prodID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.customers (id, merchant_id, key) VALUES ($1, $2, 'c1')`, custID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.payment_methods (id, merchant_id, customer_id, rail, psp_id, custodian, card_vault_id, rail_customer_ref, rail_method_ref, card_brand, card_last4, card_exp_month, card_exp_year, charge_via, status) VALUES ($1, $2, $3, 'nmi', $4, 'nmi', $5, 'v-1', '1', 'visa', '4242', 12, 2030, 'pan_proxy', 'removed')`, pmID, mid, custID, pspID, vaultID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, payment_method_id, rail, rail_subscription_id, collection_policy, card_subscription, status, started_at, current_period_starts_at, current_period_ends_at) VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi-sub-1', 'nmi_schedule', true, 'active', $8, $8, $9)`, subID, mid, custID, prodID, priceID, pspID, pmID, now, now.Add(30*24*time.Hour))
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.disputes (id, merchant_id, psp_id, rail, kind, provider_ref, customer_id, network, reason, status, amount, currency, disputed_at, chargeback_at, observed_via) VALUES ($1, $2, $3, 'nmi', 'chargeback', 'cb-1', $4, 'visa', 'fraud', 'open', 10000000, 'USD', $5, $5, 'notice')`, dispID, mid, pspID, custID, now)
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, billing.MerchantID(mid))
	clk := clockwork.NewFakeClockAt(now)

	// U1: dispute-staged NMI provider_cancel stays relevant while sub is still active
	// and deletion_scheduled_at is NULL; supersedes once dispute is won.
	cancelAdapter := NewNMICancelAdapter(database, nil, clk)
	cbPayload, _ := json.Marshal(intents.NMIDeletePayload{
		UserID:             custID.String(),
		RailSubscriptionID: "nmi-sub-1",
		DisputeID:          billing.DisputeID(dispID).String(),
	})
	cancelAction := gen.BillingAction{
		ID:             uuid.New(),
		MerchantID:     mid,
		Rail:           "nmi",
		IntentType:     intents.TypeProviderCancel,
		SubscriptionID: &subID,
		PspID:          &pspID,
		Payload:        cbPayload,
	}
	rel, err := cancelAdapter.CheckRelevance(mctx, cancelAction)
	require.NoError(t, err)
	require.True(t, rel.Applicable, "dispute-staged provider_cancel must remain relevant while chargeback is active")

	_, err = database.DataPool().Exec(ctx, `UPDATE `+schema+`.disputes SET status = 'won', closed_at = now() WHERE merchant_id = $1 AND id = $2`, mid, dispID)
	require.NoError(t, err)
	rel, err = cancelAdapter.CheckRelevance(mctx, cancelAction)
	require.NoError(t, err)
	require.False(t, rel.Applicable, "dispute-staged provider_cancel must supersede once chargeback is won")

	// U3: NMISchedulePauseHandler.CheckRelevance supersedes when provider_schedules already matches.
	pauseHandler := NewNMISchedulePauseHandler(database, nil, clk)
	_, err = database.DataPool().Exec(ctx, `UPDATE `+schema+`.subscriptions SET status = 'past_due' WHERE merchant_id = $1 AND id = $2`, mid, subID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO `+schema+`.invoices (
			merchant_id, customer_id, subscription_id, number, origin, subscription_bill_kind,
			collection_owner, status, payment_status, collection_method, currency, subtotal, total,
			period_starts_at, period_ends_at, due_at, dunning_declines, dunning_transient_declines,
			dunning_wait, dunning_ends_at, finalized_at, created_at, updated_at
		) SELECT
			s.merchant_id, s.customer_id, s.id, 7701, 'subscription', 'renewal',
			'nmi_schedule', 'open', 'requires_payment_method', 'charge_automatically', 'USD', 10000000, 10000000,
			s.current_period_ends_at, s.current_period_ends_at + interval '30 days', s.current_period_ends_at,
			1, 0, 'payment_method', $3, $4, $4, $4
		FROM `+schema+`.subscriptions s
		WHERE s.merchant_id = $1 AND s.id = $2`, mid, subID, now.Add(15*24*time.Hour), now)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.provider_schedules (merchant_id, psp_id, rail, rail_subscription_id, status, observed_at, observation_source) VALUES ($1, $2, 'nmi', 'nmi-sub-1', 'paused', $3, 'probe')`, mid, pspID, now)
	require.NoError(t, err)
	pausePayload, _ := json.Marshal(intents.NMISchedulePausePayload{RailSubscriptionID: "nmi-sub-1", Paused: true})
	rel, err = pauseHandler.CheckRelevance(mctx, gen.BillingAction{
		ID: uuid.New(), MerchantID: mid, Rail: "nmi", IntentType: intents.TypeNMISchedulePause,
		SubscriptionID: &subID, PspID: &pspID, Payload: pausePayload,
	})
	require.NoError(t, err)
	require.False(t, rel.Applicable, "already-paused schedule must supersede paused=true action")

	// U6: MethodDeleteAdapter.CheckRelevance returns SupersededBy (err == nil) on missing/changed card.
	mdAdapter := NewMethodDeleteAdapter(database, nil, clk)
	missingPayload, _ := json.Marshal(intents.NMIPaymentMethodDeletePayload{
		UserID:          custID.String(),
		PaymentMethodID: uuid.New(), // does not exist
		RailCustomerRef: "v-1",
		RailMethodRef:   "1",
	})
	rel, err = mdAdapter.CheckRelevance(mctx, gen.BillingAction{
		ID: uuid.New(), MerchantID: mid, Rail: "nmi", IntentType: intents.TypeMethodDelete,
		PspID: &pspID, IdempotencyKey: intents.MethodDeleteKey(pmID), Payload: missingPayload,
	})
	require.NoError(t, err, "missing card must supersede cleanly instead of returning a retryable error")
	require.False(t, rel.Applicable)
}
