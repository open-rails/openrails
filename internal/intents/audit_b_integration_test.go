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
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/ownership"
)

func setupAuditBIntentsPG(t *testing.T, prefix string) (*db.DB, string, uuid.UUID, uuid.UUID) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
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

	mid := uuid.New()
	pspID := uuid.New()
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', false)`,
		mid, prefix+"-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-main', 'nmi', 'test', '579145')`,
		pspID, mid)
	require.NoError(t, err)
	require.NoError(t, database.Gen(ctx).EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{
		MerchantID: mid,
		PspID:      pspID,
	}))
	return database, schema, mid, pspID
}

func TestAuditB1AndB5ManualRebillAdmission(t *testing.T) {
	database, _, mid, pspID := setupAuditBIntentsPG(t, "auditb_b1b5")
	ctx := t.Context()
	mctx := merchant.WithID(ctx, billing.MerchantID(mid))
	now := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)

	prodA := uuid.New()
	prodB := uuid.New()
	priceA := uuid.New()
	priceB := uuid.New()
	_, err := database.DataPool().Exec(ctx, `
		INSERT INTO billing.products (id, merchant_id, key, display_name, tier_group, tier_rank, archived)
		VALUES
		  ($1, $2, 'tier-a', 'Tier A', 'members', 1, false),
		  ($3, $2, 'tier-b', 'Tier B', 'members', 2, false)
	`, prodA, mid, prodB)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.prices (
			id, merchant_id, product_id, key, revision, edits, public_id, kind, archived,
			provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, access_duration_hours,
			created_at, updated_at
		) VALUES
		  ($1, $2, $3, 'monthly', 1, 0, 'ta_m', 'fixed', false, true, $4::uuid, jsonb_build_object('psp_id', ($4::uuid)::text), 10000000, 'USD', 720, 720, $5, $5),
		  ($6, $2, $7, 'monthly', 1, 0, 'tb_m', 'fixed', false, true, $4::uuid, jsonb_build_object('psp_id', ($4::uuid)::text), 20000000, 'USD', 720, 720, $5, $5)
	`, priceA, mid, prodA, pspID, now, priceB, prodB)
	require.NoError(t, err)

	invNum := int64(100)
	seedPastDue := func(custID uuid.UUID, key string, prod, price uuid.UUID, nextBill time.Time) uuid.UUID {
		invNum++
		pmID := uuid.New()
		subID := uuid.New()
		periodA := nextBill.Add(-30 * 24 * time.Hour)
		prior := periodA.Add(-30 * 24 * time.Hour)
		_, err := database.Gen(ctx).CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmID, MerchantID: mid, CustomerID: custID, Rail: "nmi",
			RailCustomerRef: "vault-" + key, RailMethodRef: "bill-" + key, PspID: &pspID, CreatedAt: prior, UpdatedAt: prior,
		})
		require.NoError(t, err)
		_, err = database.DataPool().Exec(ctx, `
			INSERT INTO billing.subscriptions (
				id, merchant_id, customer_id, product_id, price_id, payment_method_id, psp_id,
				rail, collection_policy, card_subscription, rail_subscription_id, tier_group, status,
				started_at, current_period_starts_at, current_period_ends_at,
				terms_source, terms_price_id, terms_amount, terms_currency, terms_cadence_hours, terms_cadence_months, terms_anchor_at, terms_due_at,
				created_at, updated_at
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7,
				'nmi', 'nmi_schedule', true, $8, 'members', 'past_due',
				$9, $9, $10,
				'nmi_subscription:' || $8, $5, 10000000, 'USD', 720, 0, $11, $11,
				$9, $9
			)
		`, subID, mid, custID, prod, price, pmID, pspID, "sched-"+key, prior, periodA, nextBill)
		require.NoError(t, err)
		_, err = database.DataPool().Exec(ctx, `
			INSERT INTO billing.mandates (
				id, merchant_id, customer_id, payment_method_id, psp_id, rail, kind, subscription_id,
				status, card_brand, initial_transaction_id, accepted_at
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'recurring', $6, 'active', 'visa', $7, $8)
		`, uuid.New(), mid, custID, pmID, pspID, subID, "init-"+key, prior)
		require.NoError(t, err)
		_, err = database.DataPool().Exec(ctx, `
			INSERT INTO billing.invoices (
				id, merchant_id, customer_id, subscription_id, origin, subscription_bill_kind,
				collection_owner, status, payment_status, currency, subtotal, discount_amount,
				shipping_amount, shipping_provider, tax_amount, tax_inclusive_amount, tax_provider,
				tax_exempt, total, number, finalized_at, collection_method,
				period_starts_at, period_ends_at, due_at, next_collection_attempt_at,
				dunning_declines, dunning_transient_declines
			) VALUES (
				$1, $2, $3, $4, 'subscription', 'renewal',
				'nmi_schedule', 'open', 'requires_payment_method', 'USD', 10000000, 0,
				0, 'none', 0, 0, 'none',
				'none', 10000000, $5, $6, 'charge_automatically',
				$6, $7, $6, $8,
				0, 0
			)
		`, uuid.New(), mid, custID, subID, invNum, periodA, nextBill, now.Add(-time.Minute))
		require.NoError(t, err)
		return subID
	}

	clk := clockwork.NewFakeClockAt(now)

	// B5: Customer-initiated retry inside 72h of NMI's next scheduled rebill is blocked.
	custB5 := uuid.New()
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.customers (id, merchant_id) VALUES ($1, $2)`, custB5, mid)
	require.NoError(t, err)
	subNear := seedPastDue(custB5, "cust-near", prodA, priceA, now.Add(48*time.Hour))
	_, _, err = EnqueueCustomerManualRebill(mctx, database, clk, subNear, custB5, "cust-near-key", nil)
	require.ErrorIs(t, err, ErrRebillNearNextBill, "B5: customer retry inside 72h NMI cutoff must return ErrRebillNearNextBill")

	// B5: Customer-initiated retry outside 72h succeeds and caps ExpiresAt at nextBill - 72h.
	subFar := seedPastDue(custB5, "cust-far", prodA, priceA, now.Add(5*24*time.Hour))
	actFar, replayed, err := EnqueueCustomerManualRebill(mctx, database, clk, subFar, custB5, "cust-far-key", nil)
	require.NoError(t, err)
	require.False(t, replayed)
	require.NotNil(t, actFar.ExpiresAt)
	wantCap := now.Add(5 * 24 * time.Hour).Add(-collection.NMIDunningCutoffBeforeNextBill)
	require.True(t, actFar.ExpiresAt.Equal(wantCap), "B5: customer manual_rebill ExpiresAt must cap at nextBill-72h")

	// B1: Suppress scheduled and customer manual_rebill when customer has an active sibling in same tier_group.
	custB1 := uuid.New()
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.customers (id, merchant_id) VALUES ($1, $2)`, custB1, mid)
	require.NoError(t, err)
	loserID := seedPastDue(custB1, "b1-loser", prodA, priceA, now.Add(10*24*time.Hour))

	// Stage a scheduled rebill before the active sibling exists.
	staged, err := EnqueueScheduledManualRebill(mctx, database, clk, loserID)
	require.NoError(t, err)
	require.Equal(t, StatusPending, staged.Status)

	// Now customer has an active sibling in the same tier_group ('members', prodB).
	activeSiblingID := uuid.New()
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.subscriptions (
			id, merchant_id, customer_id, product_id, price_id, psp_id,
			rail, collection_policy, card_subscription, rail_subscription_id, tier_group, status,
			started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			'nmi', 'nmi_schedule', true, 'sched-b1-winner', 'members', 'active',
			$7, $7, $8, $7, $7
		)
	`, activeSiblingID, mid, custB1, prodB, priceB, pspID, now.Add(-24*time.Hour), now.Add(29*24*time.Hour))
	require.NoError(t, err)

	// Re-running scheduled admission supersedes the unsubmitted staged rebill and returns ErrDuplicateSiblingActive.
	_, err = EnqueueScheduledManualRebill(mctx, database, clk, loserID)
	require.ErrorIs(t, err, ErrDuplicateSiblingActive)
	var stagedStatus string
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT status FROM billing.actions WHERE merchant_id = $1 AND id = $2`, mid, staged.ID).Scan(&stagedStatus))
	require.Equal(t, StatusSuperseded, stagedStatus)

	// Subsequent scheduled and customer retries are refused immediately with ErrDuplicateSiblingActive.
	_, err = EnqueueScheduledManualRebill(mctx, database, clk, loserID)
	require.ErrorIs(t, err, ErrDuplicateSiblingActive)
	_, _, err = EnqueueCustomerManualRebill(mctx, database, clk, loserID, custB1, "b1-cust-retry", nil)
	require.ErrorIs(t, err, ErrDuplicateSiblingActive)
}

func TestAuditB3AndB7MultiItemAndOwnershipHolders(t *testing.T) {
	database, _, mid, pspID := setupAuditBIntentsPG(t, "auditb_b3b7")
	ctx := t.Context()
	now := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)

	custID := uuid.New()
	prodPrimary := uuid.New()
	prodAddon := uuid.New()
	prodAddonSibling := uuid.New()
	pricePrimary := uuid.New()
	priceAddon := uuid.New()

	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.customers (id, merchant_id) VALUES ($1, $2)`, custID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.products (id, merchant_id, key, display_name, tier_group, tier_rank, archived)
		VALUES
		  ($1, $2, 'base', 'Base', 'base-group', 1, false),
		  ($3, $2, 'addon-1', 'Addon 1', 'addon-group', 1, false),
		  ($4, $2, 'addon-2', 'Addon 2', 'addon-group', 2, false)
	`, prodPrimary, mid, prodAddon, prodAddonSibling)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.prices (
			id, merchant_id, product_id, key, revision, edits, public_id, kind, archived,
			provider_owned, amount, currency, billing_interval_hours, access_duration_hours, created_at, updated_at
		) VALUES
		  ($1, $2, $3, 'm', 1, 0, 'base_m', 'fixed', false, false, 10000000, 'USD', 720, 720, $4, $4),
		  ($5, $2, $6, 'm', 1, 0, 'addon_m', 'fixed', false, false, 5000000, 'USD', 720, 720, $4, $4)
	`, pricePrimary, mid, prodPrimary, now, priceAddon, prodAddon)
	require.NoError(t, err)

	// Create an active engine subscription with primary prodPrimary + live add-on item prodAddon (tier_group='addon-group').
	subID := uuid.New()
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.subscriptions (
			id, merchant_id, customer_id, product_id, price_id, psp_id,
			rail, collection_policy, card_subscription, tier_group, status,
			started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			'nmi', 'engine', true, 'base-group', 'active',
			$7, $7, $8, $7, $7
		)
	`, subID, mid, custID, prodPrimary, pricePrimary, pspID, now.Add(-24*time.Hour), now.Add(29*24*time.Hour))
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.subscription_items (
			merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id,
			tier_group, subscription_live_engine, created_at, updated_at
		) VALUES ($1, $2, $3, $4, 1, false, $5, $6, 'addon-group', true, $7, $7)
	`, mid, uuid.New(), subID, custID, prodAddon, priceAddon, now)
	require.NoError(t, err)

	q := database.Gen(ctx)

	// B3.1: ListOwnershipHolders sees add-on product and add-on tier_group.
	addonGroup := "addon-group"
	holders, err := ownership.Holders(ctx, q, mid, custID, []ownership.Line{
		{Product: prodAddon, TierGroup: &addonGroup, Key: ownership.Key(prodAddon, &addonGroup)},
	}, uuid.Nil, now)
	require.NoError(t, err)
	require.Len(t, holders, 1)
	require.Equal(t, "subscription", holders[0].HolderType)
	require.Equal(t, subID, holders[0].HolderID)

	// B3.2: GetConflictingInitialEnrollmentSubscription sees add-on product and tier_group sibling.
	conf, err := q.GetConflictingInitialEnrollmentSubscription(ctx, gen.GetConflictingInitialEnrollmentSubscriptionParams{
		MerchantID: mid, CustomerID: custID, ProductID: prodAddonSibling,
	})
	require.NoError(t, err)
	require.Equal(t, subID, conf.ID)

	// B3.3: GetLifecycleSubscriptionByCustomerAndProduct sees add-on product and tier_group sibling.
	lc, err := q.GetLifecycleSubscriptionByCustomerAndProduct(ctx, gen.GetLifecycleSubscriptionByCustomerAndProductParams{
		MerchantID: mid, CustomerID: custID, ProductID: prodAddonSibling,
	})
	require.NoError(t, err)
	require.Equal(t, subID, lc.ID)

	// B3.4: MembershipSlot.Refuse refuses enrolling add-on product and sibling.
	slot := MembershipSlot{MerchantID: mid, CustomerID: custID, ProductID: prodAddonSibling, At: now}
	require.Error(t, slot.Refuse(ctx, q))

	// B3.5: GetPaidRunwaySubscription sees add-on item when subscription is ended with future period_end.
	_, err = database.DataPool().Exec(ctx, `
		UPDATE billing.subscriptions SET status = 'ended', end_reason = 'user', canceled_at = $3, ended_at = $3
		WHERE merchant_id = $1 AND id = $2
	`, mid, subID, now)
	require.NoError(t, err)
	runway, err := q.GetPaidRunwaySubscription(ctx, gen.GetPaidRunwaySubscriptionParams{
		MerchantID: mid, CustomerID: custID, ProductID: prodAddon, Now: now,
	})
	require.NoError(t, err)
	require.Equal(t, subID, runway.ID)

	// B7: ListOwnershipHolders keeps holding processing unconditionally past 15m,
	// and holds requires_action only while both within ownership.InProgress (15m)
	// and unexpired (expires_at > now).
	prodOther := uuid.New()
	priceOther := uuid.New()
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived)
		VALUES ($1, $2, 'other', 'Other', 0, false)
	`, prodOther, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.prices (
			id, merchant_id, product_id, key, revision, edits, public_id, kind, archived,
			provider_owned, amount, currency, created_at, updated_at
		) VALUES ($1, $2, $3, 'once', 1, 0, 'other_once', 'fixed', false, false, 10000000, 'USD', $4, $4)
	`, priceOther, mid, prodOther, now)
	require.NoError(t, err)
	claimKey := ownership.Key(prodOther, nil)

	csProc := uuid.New()
	csHosted := uuid.New()
	csHostedStale := uuid.New()
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.checkout_sessions (
			merchant_id, id, customer_id, origin, status, currency,
			subtotal, discount_amount, shipping_amount, shipping_provider,
			tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total,
			payment_status, expires_at, created_at, updated_at
		) VALUES
		  ($1, $2, $3, 'customer', 'open', 'USD', 10000000, 0, 0, 'none', 0, 0, 'none', 'none', 10000000, 'processing', $4, $5, $5),
		  ($1, $6, $3, 'customer', 'open', 'USD', 10000000, 0, 0, 'none', 0, 0, 'none', 'none', 10000000, 'requires_action', $7, $5, $5),
		  ($1, $8, $3, 'customer', 'open', 'USD', 10000000, 0, 0, 'none', 0, 0, 'none', 'none', 10000000, 'requires_action', $7, $5, $5)
	`, mid, csProc, custID, now.Add(-time.Hour), now.Add(-2*time.Hour), csHosted, now.Add(time.Hour), csHostedStale)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.checkout_session_lines (merchant_id, checkout_session_id, position, product_id, price_id, description, unit_amount, amount, ownership, claim_key)
		VALUES
		  ($1, $2, 0, $3, $4, 'Other', 10000000, 10000000, 'unique', $5),
		  ($1, $6, 0, $3, $4, 'Other', 10000000, 10000000, 'unique', $5),
		  ($1, $7, 0, $3, $4, 'Other', 10000000, 10000000, 'unique', $5)
	`, mid, csProc, prodOther, priceOther, claimKey, csHosted, csHostedStale)
	require.NoError(t, err)
	stripePSPID := uuid.New()
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'stripe-main', 'stripe', 'test', 'acct_test123')`,
		stripePSPID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.actions (merchant_id, id, rail, intent_type, psp_id, customer_id, checkout_session_id, amount, currency, idempotency_key, status, next_attempt_at, origin, collection_bound_at, created_at, updated_at)
		VALUES ($1, $2, 'nmi', 'card_sale', $3, $4, $5, 10000000, 'USD', 'audit-b7-proc', 'in_flight', $6, 'user', $6, $6, $6)
	`, mid, uuid.New(), pspID, custID, csProc, now.Add(-2*time.Hour))
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.payment_collections (merchant_id, id, rail, collection_type, psp_id, customer_id, checkout_session_id, amount, currency, status, bound_at, expires_at, created_at, updated_at)
		VALUES
		  ($1, $2, 'stripe', 'stripe_checkout', $3, $4, $5, 10000000, 'USD', 'requires_action', $6, $7, $6, $6),
		  ($1, $8, 'stripe', 'stripe_checkout', $3, $4, $9, 10000000, 'USD', 'requires_action', $10, $11, $10, $10)
	`, mid, uuid.New(), stripePSPID, custID, csHosted, now.Add(-10*time.Minute), now.Add(2*time.Minute),
		uuid.New(), csHostedStale, now.Add(-30*time.Minute), now.Add(30*time.Minute))
	require.NoError(t, err)

	// At now: processing (bound 2h ago) holds unconditionally, fresh unexpired requires_action (bound 10m ago) holds,
	// while stale requires_action (bound 30m ago > 15m InProgress) stops holding.
	b7Holders, err := ownership.Holders(ctx, q, mid, custID, []ownership.Line{{Product: prodOther, Key: claimKey}}, uuid.Nil, now)
	require.NoError(t, err)
	heldIDs := map[uuid.UUID]bool{}
	for _, h := range b7Holders {
		if h.HolderType == "checkout_session" {
			heldIDs[h.HolderID] = true
		}
	}
	require.True(t, heldIDs[csProc], "B7: processing collection bound 2h ago must still hold slot")
	require.True(t, heldIDs[csHosted], "B7: unexpired requires_action collection bound 10m ago must hold slot")
	require.False(t, heldIDs[csHostedStale], "B7: stale requires_action collection bound 30m ago must stop holding after InProgress")

	// At now + 3m (still within 15m of csHosted's binding, but past its expires_at): csHosted stops holding, while csProc STILL holds!
	b7Later, err := ownership.Holders(ctx, q, mid, custID, []ownership.Line{{Product: prodOther, Key: claimKey}}, uuid.Nil, now.Add(3*time.Minute))
	require.NoError(t, err)
	heldLater := map[uuid.UUID]bool{}
	for _, h := range b7Later {
		if h.HolderType == "checkout_session" {
			heldLater[h.HolderID] = true
		}
	}
	require.True(t, heldLater[csProc], "B7: processing collection must keep holding unconditionally")
	require.False(t, heldLater[csHosted], "B7: expired requires_action collection must stop holding after expires_at")
}
