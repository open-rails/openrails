//go:build integration

package checkout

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
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

type stubB1MerchantConfig struct{}

func (stubB1MerchantConfig) MerchantSettings(context.Context, billing.MerchantID) (string, billing.MerchantSettings, error) {
	return "Test Shop", billing.MerchantSettings{}, nil
}
func (stubB1MerchantConfig) MerchantMessages(context.Context, billing.MerchantID) (billing.MessageSettings, error) {
	return billing.MessageSettings{}, nil
}
func (stubB1MerchantConfig) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.PricingUnit, error) {
	return nil, nil
}
func (stubB1MerchantConfig) MerchantNotifications(context.Context, billing.MerchantID) (*billing.NotificationsConfig, error) {
	return nil, nil
}
func (stubB1MerchantConfig) MerchantEventNotices(context.Context, billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return nil, nil
}
func (stubB1MerchantConfig) LoadMerchantConfig(context.Context, billing.MerchantID) error {
	return nil
}

func TestAuditB1EngineSubscriptionCollectionSuppressedByActiveSibling(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "auditb_eng_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	database.SetMerchantConfig(stubB1MerchantConfig{})
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	clk := clockwork.NewFakeClockAt(now)
	mid := uuid.New()
	pspID := uuid.New()
	custID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	pmID := uuid.New()
	engSubID := uuid.New()

	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', false)`, mid, "eng-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'test', 'gw-1')`, mid, pspID)
	require.NoError(t, err)
	require.NoError(t, database.Gen(ctx).EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{
		MerchantID: mid,
		PspID:      pspID,
	}))
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid, custID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 'plans', 1, false)`, mid, prodID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, amount, currency, billing_interval_hours, access_duration_hours, provider_access_default, created_at, updated_at)
		VALUES ($1, $2, 'monthly', 1, 0, 'pro_m', $3, 'fixed', false, false, 10000000, 'USD', 720, 720, false, $4, $4)
	`, mid, priceID, prodID, now)
	require.NoError(t, err)
	_, err = database.Gen(ctx).CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
		ID: pmID, MerchantID: mid, CustomerID: custID, Rail: "nmi",
		RailCustomerRef: "vault-1", RailMethodRef: "bill-1", PspID: &pspID, CreatedAt: now.Add(-30 * 24 * time.Hour), UpdatedAt: now.Add(-30 * 24 * time.Hour),
	})
	require.NoError(t, err)
	pmRow, err := database.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid, ID: pmID})
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscriptions (
			id, merchant_id, customer_id, product_id, price_id, payment_method_id, psp_id,
			rail, collection_policy, card_subscription, tier_group, status,
			started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			'nmi', 'engine', true, 'plans', 'active',
			$8, $8, $9, $8, $8
		)
	`, engSubID, mid, custID, prodID, priceID, pmID, pspID, now.Add(-30*24*time.Hour), now.Add(-time.Hour))
	require.NoError(t, err)
	hours := 720
	initInv, err := invoices.OpenRenewal(ctx, database.Gen(ctx), mid, invoices.Renewal{
		SubscriptionID: engSubID, CustomerID: custID, PriceID: priceID, ProductID: prodID,
		Description: "Pro", Subtotal: 10000000, Amount: 10000000, Currency: "USD",
		PeriodStart: now.Add(-30 * 24 * time.Hour), PeriodEnd: now.Add(-time.Hour),
		BillingIntervalHours: &hours, AccessDurationHours: &hours,
	}, now.Add(-30*24*time.Hour))
	require.NoError(t, err)
	initPayID := uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.payments (id, merchant_id, customer_id, subscription_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', 'init-txn-b1', 10000000, 'USD', $7, $7)
	`, initPayID, mid, custID, engSubID, initInv.ID, pspID, now.Add(-30*24*time.Hour))
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		UPDATE `+schema+`.invoices SET status = 'paid', payment_status = 'succeeded', payment_id = $3, completed_at = $4
		WHERE merchant_id = $1 AND id = $2
	`, mid, initInv.ID, initPayID, now.Add(-30*24*time.Hour))
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.mandates (
			id, merchant_id, customer_id, payment_method_id, psp_id, rail, kind, subscription_id,
			status, card_brand, initial_transaction_id, accepted_at
		) VALUES ($1, $2, $3, $4, $5, 'nmi', 'recurring', $6, 'active', 'visa', 'init-1', $7)
	`, uuid.New(), mid, custID, pmID, pspID, engSubID, now.Add(-30*24*time.Hour))
	require.NoError(t, err)

	cfg := billing.DefaultConfig()
	collector := NewCollector(Deps{DB: database, Config: &cfg, Clock: clk})
	mctx := merchant.WithID(ctx, billing.MerchantID(mid))

	// Stage a pending unsubmitted subscription_collection action as if admitted before the duplicate existed.
	prevEnd := now.Add(-time.Hour)
	amount := int64(10000000)
	inst := payments.FreezeInstrument(pmRow, pspID)
	inst.Mandate, err = payments.MandateForSubscription(ctx, database.Gen(ctx), mid, custID, engSubID, pmID, pspID)
	require.NoError(t, err)
	var staged gen.BillingAction
	var stagedPayload subscriptions.SubscriptionCollectionPayload
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		d := database.NewWithPgxTx(tx)
		subModel, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, engSubID)
		if err != nil {
			return err
		}
		terms, err := subscriptions.PrepareRenewalTerms(ctx, d, subModel, now)
		if err != nil {
			return err
		}
		terms, err = subscriptions.SelectEngineRenewalPeriod(terms, subModel.Status, now)
		if err != nil {
			return err
		}
		stagedPayload = subscriptions.SubscriptionCollectionPayload{
			Initiator:         charge.InitiatorMerchant,
			Attempt:           0,
			FailureCount:      0,
			PreviousPeriodEnd: prevEnd,
			AcceptedAt:        now,
			PaymentMethodID:   pmID,
			Instrument:        inst,
			AmountMinor:       1000,
			OrderReference:    subscriptions.ObligationOrderReference(engSubID, prevEnd),
			Renewal:           terms,
		}
		staged, err = intents.NewStore(d).Enqueue(ctx, intents.EnqueueParams{
			MerchantID: mid, Provider: "nmi", IntentType: subscriptions.TypeSubscriptionCollection,
			SubscriptionID: &engSubID, PriceID: &priceID, PaymentMethodID: &pmID, CustomerID: &custID,
			Amount: &amount, Currency: "USD", PspID: pspID, Payload: stagedPayload,
			IdempotencyKey: subscriptions.SubscriptionCollectionKey(engSubID, prevEnd, 0),
			NextAttemptAt:  now, Origin: intents.OriginSystem, OriginReason: "accepted engine renewal",
		})
		return err
	}))
	require.Equal(t, intents.StatusPending, staged.Status)

	t.Run("stale-renewal-snapshot-keeps-the-existing-fence-at-the-budget-limit", func(t *testing.T) {
		tx, err := rawPool.Begin(mctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(mctx) }()
		d := database.NewWithPgxTx(tx)
		store := intents.NewStore(d)
		claimed, ok, err := store.ClaimNowByID(mctx, staged.ID, now, time.Minute)
		require.NoError(t, err)
		require.True(t, ok)
		handler := NewSubscriptionCollectionHandler(d, nil, &cfg, clk)

		_, _, first, err := handler.validateAndFence(mctx, claimed, stagedPayload, handler.firstSubmission(claimed))
		require.NoError(t, err)
		require.True(t, first)
		fenced, err := store.Get(mctx, claimed.ID)
		require.NoError(t, err)
		require.NotNil(t, fenced.InvoiceID)
		marker := intents.EvidenceString(fenced, "submitted_at")
		require.NotEmpty(t, marker)
		_, err = tx.Exec(mctx, `INSERT INTO `+schema+`.actions
			(merchant_id, invoice_id, payment_method_id, psp_id, rail, intent_type, idempotency_key, status, origin, next_attempt_at, result_evidence)
			SELECT $1, $2, $3, $4, 'nmi', 'subscription_collection', 'prior-send-' || n, 'failed_terminal', 'system', $5,
			       jsonb_build_object('submitted_at', $6::text)
			FROM generate_series(1, 10) AS n`, mid, *fenced.InvoiceID, pmID, pspID, now, now.Add(-time.Minute).Format(time.RFC3339Nano))
		require.NoError(t, err)
		_, _, first, err = handler.validateAndFence(mctx, claimed, stagedPayload, handler.firstSubmission(claimed))
		require.NoError(t, err, "an existing fence must lead to verification even at the budget limit")
		require.False(t, first)
		current, err := store.Get(mctx, claimed.ID)
		require.NoError(t, err)
		require.Equal(t, marker, intents.EvidenceString(current, "submitted_at"))
	})

	// Now an active provider-managed sibling exists for the same customer & product/tier_group.
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscriptions (
			id, merchant_id, customer_id, product_id, price_id, psp_id,
			rail, collection_policy, card_subscription, rail_subscription_id, tier_group, status,
			started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			'nmi', 'nmi_schedule', true, 'sched-active-sib', 'plans', 'active',
			$7, $7, $8, $7, $7
		)
	`, uuid.New(), mid, custID, prodID, priceID, pspID, now.Add(-10*24*time.Hour), now.Add(20*24*time.Hour))
	require.NoError(t, err)

	// 1. SubscriptionCollectionHandler.CheckRelevance supersedes the unsubmitted staged collection.
	handler := NewSubscriptionCollectionHandler(database, nil, &cfg, clk)
	rel, err := handler.CheckRelevance(mctx, staged)
	require.NoError(t, err)
	require.False(t, rel.Applicable, "B1: CheckRelevance must supersede unsubmitted subscription_collection when active sibling exists")
	require.Contains(t, rel.Reason, "active sibling")

	// 2. validateAndFence also refuses under the customer + subscription lock.
	_, _, _, err = handler.validateAndFence(mctx, staged, stagedPayload, nil)
	require.ErrorIs(t, err, errEngineObligationChanged)
	require.ErrorIs(t, err, intents.ErrDuplicateSiblingActive)

	// 3. Re-admitting supersedes the unsubmitted collection and returns ErrEngineCollectionDuplicateSibling.
	_, err = collector.AdmitDueSubscriptionCollection(mctx, engSubID, now)
	require.ErrorIs(t, err, ErrEngineCollectionDuplicateSibling)
	require.ErrorIs(t, err, intents.ErrDuplicateSiblingActive)
	require.ErrorIs(t, err, ErrEngineCollectionNotDue)

	var stagedRow gen.BillingAction
	stagedRow, err = intents.NewStore(database).Get(mctx, staged.ID)
	require.NoError(t, err)
	require.Equal(t, intents.StatusSuperseded, stagedRow.Status)

	// 4. Subsequent admission refuses immediately without creating a new action.
	_, err = collector.AdmitDueSubscriptionCollection(mctx, engSubID, now)
	require.ErrorIs(t, err, ErrEngineCollectionDuplicateSibling)
}
