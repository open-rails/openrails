//go:build integration

package invariants

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/sqlschema"
)

type testFixture struct {
	t       *testing.T
	db      *db.DB
	schema  string
	now     time.Time
	mid     uuid.UUID
	pspLive uuid.UUID
	pspTest uuid.UUID
	prodID  uuid.UUID
	priceID uuid.UUID
	freeID  uuid.UUID
	custID  uuid.UUID
	invSeq  int64
}

func newTestFixture(t *testing.T) *testFixture {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "invariants_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	now := time.Date(2026, time.December, 12, 12, 0, 0, 0, time.UTC)
	f := &testFixture{
		t:       t,
		db:      database,
		schema:  schema,
		now:     now,
		mid:     uuid.New(),
		pspLive: uuid.New(),
		pspTest: uuid.New(),
		prodID:  uuid.New(),
		priceID: uuid.New(),
		freeID:  uuid.New(),
		custID:  uuid.New(),
	}

	f.exec(`INSERT INTO `+schema+`.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', false)`,
		f.mid, "inv-test-"+f.mid.String()[:8])
	f.exec(`INSERT INTO `+schema+`.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-live', 'nmi', 'live', $3)`,
		f.pspLive, f.mid, "live-"+f.pspLive.String()[:8])
	f.exec(`INSERT INTO `+schema+`.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-test', 'nmi', 'test', $3)`,
		f.pspTest, f.mid, "test-"+f.pspTest.String()[:8])
	f.exec(`INSERT INTO `+schema+`.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		f.prodID, f.mid)
	f.exec(`INSERT INTO `+schema+`.prices (id, merchant_id, product_id, key, public_id, kind, amount, currency, billing_interval_hours, access_duration_hours, archived, revision, edits)
		VALUES ($1, $2, $3, 'monthly', 'pro:monthly', 'fixed', 10000000, 'USD', 720, 720, false, 1, 0)`,
		f.priceID, f.mid, f.prodID)
	f.exec(`INSERT INTO `+schema+`.prices (id, merchant_id, product_id, key, public_id, kind, amount, currency, billing_interval_hours, access_duration_hours, archived, revision, edits)
		VALUES ($1, $2, $3, 'free', 'pro:free', 'fixed', 0, 'USD', 720, 720, false, 1, 0)`,
		f.freeID, f.mid, f.prodID)
	f.exec(`INSERT INTO `+schema+`.customers (id, merchant_id, key) VALUES ($1, $2, 'cust-1')`,
		f.custID, f.mid)
	return f
}

func (f *testFixture) exec(sql string, args ...any) {
	f.t.Helper()
	_, err := f.db.DataPool().Exec(f.t.Context(), sql, args...)
	require.NoError(f.t, err)
}

func (f *testFixture) nextInvNumber() int64 {
	f.invSeq++
	return f.invSeq
}

func (f *testFixture) newCustomer(key string) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO `+f.schema+`.customers (id, merchant_id, key) VALUES ($1, $2, $3)`, id, f.mid, key)
	return id
}

func (f *testFixture) resultsByName(now time.Time) map[string]Result {
	f.t.Helper()
	results, err := NewAuditor(f.db).AuditMerchant(f.t.Context(), f.mid, now)
	require.NoError(f.t, err)
	out := make(map[string]Result, len(results))
	for _, r := range results {
		out[r.Name] = r
	}
	return out
}

func TestAuditorAllEightInvariants(t *testing.T) {
	t.Run("clean_merchant_passes_all_checks", func(t *testing.T) {
		f := newTestFixture(t)
		byName := f.resultsByName(f.now)
		require.Len(t, byName, 8)
		for name, r := range byName {
			require.Equal(t, int64(0), r.ViolationCount, "clean merchant should have 0 violations for %s", name)
			require.Empty(t, r.SampleIDs, "clean merchant should have no samples for %s", name)
		}
	})

	t.Run("1_subscription_perpetual_access", func(t *testing.T) {
		f := newTestFixture(t)
		subID := uuid.New()
		paID := uuid.New()

		f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, current_period_starts_at, current_period_ends_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'active', 'engine', true, $7, $7, $8)`,
			subID, f.mid, f.custID, f.prodID, f.priceID, f.pspTest, f.now.Add(-24*time.Hour), f.now.Add(29*24*time.Hour))

		// Drop the table CHECK in this disposable schema so we can seed a legacy perpetual row.
		f.exec(`ALTER TABLE ` + f.schema + `.product_access DROP CONSTRAINT product_access_subscription_finite_check`)
		f.exec(`INSERT INTO `+f.schema+`.product_access (id, merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at)
			VALUES ($1, $2, $3, $4, 'subscription', $5, $6, NULL)`,
			paID, f.mid, f.custID, f.prodID, subID.String(), f.now.Add(-24*time.Hour))

		r := f.resultsByName(f.now)[CheckSubscriptionPerpetualAccess]
		require.Equal(t, int64(1), r.ViolationCount)
		require.Equal(t, []string{paID.String()}, r.SampleIDs)

		// Setting finite ends_at clears the violation.
		f.exec(`UPDATE `+f.schema+`.product_access SET ends_at = $1 WHERE merchant_id = $2 AND id = $3`,
			f.now.Add(29*24*time.Hour), f.mid, paID)
		r = f.resultsByName(f.now)[CheckSubscriptionPerpetualAccess]
		require.Equal(t, int64(0), r.ViolationCount)
	})

	t.Run("2_ended_sub_live_access", func(t *testing.T) {
		f := newTestFixture(t)
		subID := uuid.New()
		paID := uuid.New()
		endedAt := f.now.Add(-2 * time.Hour)

		f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, canceled_at, end_reason, ended_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'ended', 'engine', true, $7, $8, 'user', $8)`,
			subID, f.mid, f.custID, f.prodID, f.priceID, f.pspTest, f.now.Add(-30*24*time.Hour), endedAt)
		f.exec(`INSERT INTO `+f.schema+`.product_access (id, merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at)
			VALUES ($1, $2, $3, $4, 'subscription', $5, $6, $7)`,
			paID, f.mid, f.custID, f.prodID, subID.String(), f.now.Add(-30*24*time.Hour), f.now.Add(10*24*time.Hour))

		r := f.resultsByName(f.now)[CheckEndedSubLiveAccess]
		require.Equal(t, int64(1), r.ViolationCount)
		require.Equal(t, []string{subID.String()}, r.SampleIDs)

		// Revoking the access window clears the violation.
		f.exec(`UPDATE `+f.schema+`.product_access SET revoked_at = $1, revoke_reason = 'cancel' WHERE merchant_id = $2 AND id = $3`,
			endedAt, f.mid, paID)
		r = f.resultsByName(f.now)[CheckEndedSubLiveAccess]
		require.Equal(t, int64(0), r.ViolationCount)
	})

	t.Run("3_paid_target_open_manual_rebill", func(t *testing.T) {
		f := newTestFixture(t)
		custA := f.newCustomer("cust-mr-a")
		custB := f.newCustomer("cust-mr-b")
		custC := f.newCustomer("cust-mr-c")

		// Case A: open manual_rebill whose payload invoice_id is already paid.
		subA := uuid.New()
		invA := uuid.New()
		actA := uuid.New()
		f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, current_period_starts_at, current_period_ends_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'past_due', 'nmi_schedule', true, $7, $7, $8)`,
			subA, f.mid, custA, f.prodID, f.priceID, f.pspTest, f.now.Add(-35*24*time.Hour), f.now.Add(-5*24*time.Hour))
		f.exec(`INSERT INTO `+f.schema+`.invoices (id, merchant_id, customer_id, subscription_id, psp_id, origin, status, payment_status, collection_method, collection_owner, subscription_bill_kind, currency, subtotal, total, number, period_starts_at, period_ends_at, due_at, finalized_at, completed_at, dunning_declines, dunning_transient_declines)
			VALUES ($1, $2, $3, $4, $5, 'subscription', 'paid', 'succeeded', 'charge_automatically', 'nmi_schedule', 'renewal', 'USD', 10000000, 10000000, $6, $7, $8, $7, $7, $9, 0, 0)`,
			invA, f.mid, custA, subA, f.pspTest, f.nextInvNumber(), f.now.Add(-5*24*time.Hour), f.now.Add(25*24*time.Hour), f.now.Add(-4*24*time.Hour))
		f.exec(`INSERT INTO `+f.schema+`.actions (id, merchant_id, rail, psp_id, intent_type, subscription_id, customer_id, payload, idempotency_key, status, next_attempt_at, origin)
			VALUES ($1, $2, 'nmi', $3, 'manual_rebill', $4, $5, $6::jsonb, $7, 'pending', $8, 'system')`,
			actA, f.mid, f.pspTest, subA, custA, fmt.Sprintf(`{"invoice_id":%q,"order_reference":"ord-a"}`, invA.String()), "mr-a", f.now)

		// Case B: open manual_rebill whose subscription is already active with future period end.
		subB := uuid.New()
		actB := uuid.New()
		f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, current_period_starts_at, current_period_ends_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'active', 'nmi_schedule', true, $7, $7, $8)`,
			subB, f.mid, custB, f.prodID, f.priceID, f.pspTest, f.now.Add(-2*24*time.Hour), f.now.Add(28*24*time.Hour))
		f.exec(`INSERT INTO `+f.schema+`.actions (id, merchant_id, rail, psp_id, intent_type, subscription_id, customer_id, payload, idempotency_key, status, next_attempt_at, origin)
			VALUES ($1, $2, 'nmi', $3, 'manual_rebill', $4, $5, '{"order_reference":"ord-b"}'::jsonb, $6, 'failed_retryable', $7, 'system')`,
			actB, f.mid, f.pspTest, subB, custB, "mr-b", f.now)

		// Case C (valid): open manual_rebill on past_due sub with open invoice -> must NOT violate.
		subC := uuid.New()
		invC := uuid.New()
		actC := uuid.New()
		f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, current_period_starts_at, current_period_ends_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'past_due', 'nmi_schedule', true, $7, $7, $8)`,
			subC, f.mid, custC, f.prodID, f.priceID, f.pspTest, f.now.Add(-35*24*time.Hour), f.now.Add(-5*24*time.Hour))
		f.exec(`INSERT INTO `+f.schema+`.invoices (id, merchant_id, customer_id, subscription_id, psp_id, origin, status, payment_status, collection_method, collection_owner, subscription_bill_kind, currency, subtotal, total, number, period_starts_at, period_ends_at, due_at, finalized_at, dunning_declines, dunning_transient_declines)
			VALUES ($1, $2, $3, $4, $5, 'subscription', 'open', 'requires_payment_method', 'charge_automatically', 'nmi_schedule', 'renewal', 'USD', 10000000, 10000000, $6, $7, $8, $7, $7, 1, 0)`,
			invC, f.mid, custC, subC, f.pspTest, f.nextInvNumber(), f.now.Add(-5*24*time.Hour), f.now.Add(25*24*time.Hour))
		f.exec(`INSERT INTO `+f.schema+`.actions (id, merchant_id, rail, psp_id, intent_type, subscription_id, invoice_id, customer_id, payload, idempotency_key, status, next_attempt_at, origin)
			VALUES ($1, $2, 'nmi', $3, 'manual_rebill', $4, $5, $6, $7::jsonb, $8, 'pending', $9, 'system')`,
			actC, f.mid, f.pspTest, subC, invC, custC, fmt.Sprintf(`{"invoice_id":%q,"order_reference":"ord-c"}`, invC.String()), "mr-c", f.now)

		r := f.resultsByName(f.now)[CheckPaidTargetOpenManualRebill]
		require.Equal(t, int64(2), r.ViolationCount)
		require.ElementsMatch(t, []string{actA.String(), actB.String()}, r.SampleIDs)

		// Superseding both offending actions clears the violation.
		f.exec(`UPDATE `+f.schema+`.actions SET status = 'superseded' WHERE merchant_id = $1 AND id IN ($2, $3)`, f.mid, actA, actB)
		r = f.resultsByName(f.now)[CheckPaidTargetOpenManualRebill]
		require.Equal(t, int64(0), r.ViolationCount)
	})

	t.Run("4_declined_active_subscription", func(t *testing.T) {
		f := newTestFixture(t)
		subID := uuid.New()
		invInit := uuid.New()
		payInit := uuid.New()
		cycleStart := f.now.Add(-15 * 24 * time.Hour)
		cycleEnd := f.now.Add(15 * 24 * time.Hour)

		f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, current_period_starts_at, current_period_ends_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'active', 'engine', true, $7, $7, $8)`,
			subID, f.mid, f.custID, f.prodID, f.priceID, f.pspTest, cycleStart, cycleEnd)
		f.exec(`INSERT INTO `+f.schema+`.invoices (id, merchant_id, customer_id, subscription_id, psp_id, origin, status, payment_status, collection_method, collection_owner, subscription_bill_kind, currency, subtotal, total, number, period_starts_at, period_ends_at, due_at, finalized_at, completed_at)
			VALUES ($1, $2, $3, $4, $5, 'subscription', 'paid', 'succeeded', 'charge_automatically', 'provider', 'initial', 'USD', 10000000, 10000000, $6, $7, $8, $7, $7, $7)`,
			invInit, f.mid, f.custID, subID, f.pspTest, f.nextInvNumber(), cycleStart, cycleEnd)
		f.exec(`INSERT INTO `+f.schema+`.payments (id, merchant_id, customer_id, subscription_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', 'tx-init-4', 10000000, 'USD', $7)`,
			payInit, f.mid, f.custID, subID, invInit, f.pspTest, cycleStart)

		// A verify decline must NOT trigger the invariant.
		f.exec(`INSERT INTO `+f.schema+`.payment_attempts (id, merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via, outcome, decline_cause, reason, action, amount, currency, attempted_at, subscription_id, step)
			VALUES ($1, $2, $3, $4, 'nmi', 'verify', 'engine', 'saved', 'openrails', 'response', 'declined', 'issuer', 'do_not_honor', 'retry', 0, 'USD', $5, $6, '')`,
			uuid.New(), f.mid, f.custID, f.pspTest, f.now.Add(-2*time.Hour), subID)
		require.Equal(t, int64(0), f.resultsByName(f.now)[CheckDeclinedActiveSubscription].ViolationCount)

		// A non-verify rebill decline after the latest payment and within the cycle without an open renewal invoice triggers it.
		f.exec(`INSERT INTO `+f.schema+`.payment_attempts (id, merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via, outcome, decline_cause, reason, action, amount, currency, attempted_at, subscription_id, renewal_due_at, step)
			VALUES ($1, $2, $3, $4, 'nmi', 'rebill', 'engine', 'saved', 'openrails', 'response', 'declined', 'issuer', 'insufficient_funds', 'retry', 10000000, 'USD', $5, $6, $7, '')`,
			uuid.New(), f.mid, f.custID, f.pspTest, f.now.Add(-1*time.Hour), subID, cycleEnd)
		r := f.resultsByName(f.now)[CheckDeclinedActiveSubscription]
		require.Equal(t, int64(1), r.ViolationCount)
		require.Equal(t, []string{subID.String()}, r.SampleIDs)

		// Adding an open renewal invoice clears it.
		f.exec(`INSERT INTO `+f.schema+`.invoices (id, merchant_id, customer_id, subscription_id, psp_id, origin, status, payment_status, collection_method, collection_owner, subscription_bill_kind, currency, subtotal, total, number, period_starts_at, period_ends_at, due_at, finalized_at, dunning_declines, dunning_transient_declines)
			VALUES ($1, $2, $3, $4, $5, 'subscription', 'open', 'requires_payment_method', 'charge_automatically', 'engine', 'renewal', 'USD', 10000000, 10000000, $6, $7, $8, $7, $7, 1, 0)`,
			uuid.New(), f.mid, f.custID, subID, f.pspTest, f.nextInvNumber(), cycleEnd, cycleEnd.Add(30*24*time.Hour))
		require.Equal(t, int64(0), f.resultsByName(f.now)[CheckDeclinedActiveSubscription].ViolationCount)

		// A paused NMI provider schedule with an in-cycle declined rebill must NOT trip the invariant.
		pausedCust := f.newCustomer("cust-paused-nmi")
		pausedSub := uuid.New()
		f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, rail_subscription_id, status, collection_policy, card_subscription, started_at, current_period_starts_at, current_period_ends_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi-paused-1', 'active', 'nmi_schedule', true, $7, $7, $8)`,
			pausedSub, f.mid, pausedCust, f.prodID, f.priceID, f.pspTest, cycleStart, cycleEnd)
		f.exec(`INSERT INTO `+f.schema+`.provider_schedules (merchant_id, psp_id, rail, rail_subscription_id, status, observed_at, observation_source)
			VALUES ($1, $2, 'nmi', 'nmi-paused-1', 'paused', $3, 'roster')`,
			f.mid, f.pspTest, f.now)
		f.exec(`INSERT INTO `+f.schema+`.payment_attempts (id, merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via, outcome, decline_cause, reason, action, amount, currency, attempted_at, subscription_id, renewal_due_at, step)
			VALUES ($1, $2, $3, $4, 'nmi', 'rebill', 'nmi_schedule', 'saved', 'provider_schedule', 'pull', 'declined', 'issuer', 'insufficient_funds', 'retry', 10000000, 'USD', $5, $6, $7, '')`,
			uuid.New(), f.mid, pausedCust, f.pspTest, f.now.Add(-1*time.Hour), pausedSub, cycleEnd)
		require.Equal(t, int64(0), f.resultsByName(f.now)[CheckDeclinedActiveSubscription].ViolationCount, "paused provider schedule must be excluded")

		// Unpausing the schedule makes the violation surface immediately.
		f.exec(`UPDATE `+f.schema+`.provider_schedules SET status = 'active' WHERE merchant_id = $1 AND psp_id = $2 AND rail_subscription_id = 'nmi-paused-1'`,
			f.mid, f.pspTest)
		r = f.resultsByName(f.now)[CheckDeclinedActiveSubscription]
		require.Equal(t, int64(1), r.ViolationCount)
		require.Equal(t, []string{pausedSub.String()}, r.SampleIDs)

		// An NMI schedule intentionally passed over inside 72h of next_billing_at
		// (current_period_ends_at advanced to next_billing_at, missed period's renewal
		// invoice voided) must NOT trigger a false-positive violation for the voided
		// prior-cycle decline, while a new decline for the current cycle MUST trip it.
		passCust := f.newCustomer("cust-passed-over-nmi")
		passSub := uuid.New()
		missedDue := f.now.Add(-28 * 24 * time.Hour)
		nextBill := f.now.Add(2 * 24 * time.Hour)
		voidInv := uuid.New()
		f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, rail_subscription_id, status, collection_policy, card_subscription, started_at, current_period_starts_at, current_period_ends_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi-passover-1', 'active', 'nmi_schedule', true, $7, $7, $8)`,
			passSub, f.mid, passCust, f.prodID, f.priceID, f.pspTest, missedDue, nextBill)
		f.exec(`INSERT INTO `+f.schema+`.invoices (id, merchant_id, customer_id, subscription_id, psp_id, origin, status, payment_status, collection_method, collection_owner, subscription_bill_kind, currency, subtotal, total, number, period_starts_at, period_ends_at, due_at, finalized_at, voided_at, dunning_declines, dunning_transient_declines)
			VALUES ($1, $2, $3, $4, $5, 'subscription', 'void', 'requires_payment_method', 'charge_automatically', 'nmi_schedule', 'renewal', 'USD', 10000000, 10000000, $6, $7, $8, $7, $7, $9, 1, 0)`,
			voidInv, f.mid, passCust, passSub, f.pspTest, f.nextInvNumber(), missedDue, nextBill, f.now.Add(-30*time.Minute))
		f.exec(`INSERT INTO `+f.schema+`.payment_attempts (id, merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via, outcome, decline_cause, reason, action, amount, currency, attempted_at, subscription_id, invoice_id, renewal_due_at, step)
			VALUES ($1, $2, $3, $4, 'nmi', 'rebill', 'nmi_schedule', 'saved', 'provider_schedule', 'pull', 'declined', 'issuer', 'insufficient_funds', 'retry', 10000000, 'USD', $5, $6, $7, $8, '')`,
			uuid.New(), f.mid, passCust, f.pspTest, missedDue.Add(time.Hour), passSub, voidInv, missedDue)
		r = f.resultsByName(f.now)[CheckDeclinedActiveSubscription]
		require.Equal(t, int64(1), r.ViolationCount, "passed-over NMI schedule with voided prior-cycle invoice must not be flagged")
		require.Equal(t, []string{pausedSub.String()}, r.SampleIDs)

		// A fresh decline for the current cycle (not matching the voided prior invoice) MUST flag it.
		f.exec(`INSERT INTO `+f.schema+`.payment_attempts (id, merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via, outcome, decline_cause, reason, action, amount, currency, attempted_at, subscription_id, renewal_due_at, step)
			VALUES ($1, $2, $3, $4, 'nmi', 'rebill', 'nmi_schedule', 'saved', 'provider_schedule', 'pull', 'declined', 'issuer', 'insufficient_funds', 'retry', 10000000, 'USD', $5, $6, $7, '')`,
			uuid.New(), f.mid, passCust, f.pspTest, f.now.Add(-10*time.Minute), passSub, nextBill)
		r = f.resultsByName(f.now)[CheckDeclinedActiveSubscription]
		require.Equal(t, int64(2), r.ViolationCount, "fresh decline on current cycle must still flag")
	})

	t.Run("5_ended_missing_ended_at", func(t *testing.T) {
		f := newTestFixture(t)
		subEngine := uuid.New()
		subUnreadProvider := uuid.New()

		// Drop the DB CHECK in this isolated schema so we can test the SQL detector directly.
		f.exec(`ALTER TABLE ` + f.schema + `.subscriptions DROP CONSTRAINT subscriptions_ended_requires_ended_at_check`)
		f.exec(`ALTER TABLE ` + f.schema + `.subscriptions DROP CONSTRAINT subscriptions_canceled_ended_check`)

		// Engine-owned ended subscription missing ended_at -> violation.
		f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, end_reason, ended_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'ended', 'engine', true, $7, 'user', NULL)`,
			subEngine, f.mid, f.custID, f.prodID, f.priceID, f.pspTest, f.now.Add(-10*24*time.Hour))

		// Unread provider-owned ended subscription missing ended_at -> allowed (must NOT flag).
		f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, rail_subscription_id, end_reason, ended_at, provider_read_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'ended', 'nmi_schedule', true, 'nmi-sub-unread', 'provider_ended', NULL, NULL)`,
			subUnreadProvider, f.mid, f.custID, f.prodID, f.priceID, f.pspTest)

		r := f.resultsByName(f.now)[CheckEndedMissingEndedAt]
		require.Equal(t, int64(1), r.ViolationCount)
		require.Equal(t, []string{subEngine.String()}, r.SampleIDs)

		// Backfilling ended_at clears it.
		f.exec(`UPDATE `+f.schema+`.subscriptions SET ended_at = $1 WHERE merchant_id = $2 AND id = $3`,
			f.now.Add(-1*time.Hour), f.mid, subEngine)
		require.Equal(t, int64(0), f.resultsByName(f.now)[CheckEndedMissingEndedAt].ViolationCount)
	})

	t.Run("6_future_ended_split_brain", func(t *testing.T) {
		f := newTestFixture(t)
		subID := uuid.New()

		f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, canceled_at, end_reason, ended_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'ended', 'engine', true, $7, $8, 'user', $9)`,
			subID, f.mid, f.custID, f.prodID, f.priceID, f.pspTest, f.now.Add(-10*24*time.Hour), f.now.Add(-1*time.Hour), f.now.Add(5*24*time.Hour))

		r := f.resultsByName(f.now)[CheckFutureEndedSplitBrain]
		require.Equal(t, int64(1), r.ViolationCount)
		require.Equal(t, []string{subID.String()}, r.SampleIDs)

		f.exec(`UPDATE `+f.schema+`.subscriptions SET ended_at = $1 WHERE merchant_id = $2 AND id = $3`,
			f.now.Add(-30*time.Minute), f.mid, subID)
		require.Equal(t, int64(0), f.resultsByName(f.now)[CheckFutureEndedSplitBrain].ViolationCount)
	})

	t.Run("7_historical_invoice_completed_after_payment", func(t *testing.T) {
		f := newTestFixture(t)
		invBad := uuid.New()
		payBad := uuid.New()
		invGood := uuid.New()
		payGood := uuid.New()
		paidAt := f.now.Add(-10 * 24 * time.Hour)

		// Violating invoice: completed 48h after payment occurred_at.
		f.exec(`INSERT INTO `+f.schema+`.invoices (id, merchant_id, customer_id, psp_id, origin, status, payment_status, collection_method, collection_owner, currency, subtotal, total, number, finalized_at, completed_at)
			VALUES ($1, $2, $3, $4, 'checkout', 'paid', 'succeeded', 'charge_automatically', 'provider', 'USD', 10000000, 10000000, $5, $6, $7)`,
			invBad, f.mid, f.custID, f.pspTest, f.nextInvNumber(), paidAt, paidAt.Add(48*time.Hour))
		f.exec(`INSERT INTO `+f.schema+`.payments (id, merchant_id, customer_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at)
			VALUES ($1, $2, $3, $4, $5, 'rail', 'nmi', 'tx-bad-7', 10000000, 'USD', $6)`,
			payBad, f.mid, f.custID, invBad, f.pspTest, paidAt)
		f.exec(`ALTER TABLE ` + f.schema + `.invoices DISABLE TRIGGER guard_finalized_invoice_facts`)
		f.exec(`UPDATE `+f.schema+`.invoices SET payment_id = $1 WHERE merchant_id = $2 AND id = $3`, payBad, f.mid, invBad)

		// Valid invoice: completed 1h after payment occurred_at.
		f.exec(`INSERT INTO `+f.schema+`.invoices (id, merchant_id, customer_id, psp_id, origin, status, payment_status, collection_method, collection_owner, currency, subtotal, total, number, finalized_at, completed_at)
			VALUES ($1, $2, $3, $4, 'checkout', 'paid', 'succeeded', 'charge_automatically', 'provider', 'USD', 10000000, 10000000, $5, $6, $7)`,
			invGood, f.mid, f.custID, f.pspTest, f.nextInvNumber(), paidAt, paidAt.Add(1*time.Hour))
		f.exec(`INSERT INTO `+f.schema+`.payments (id, merchant_id, customer_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at)
			VALUES ($1, $2, $3, $4, $5, 'rail', 'nmi', 'tx-good-7', 10000000, 'USD', $6)`,
			payGood, f.mid, f.custID, invGood, f.pspTest, paidAt)
		f.exec(`UPDATE `+f.schema+`.invoices SET payment_id = $1 WHERE merchant_id = $2 AND id = $3`, payGood, f.mid, invGood)
		f.exec(`ALTER TABLE ` + f.schema + `.invoices ENABLE TRIGGER guard_finalized_invoice_facts`)

		r := f.resultsByName(f.now)[CheckHistoricalInvoiceCompletedAfterPay]
		require.Equal(t, int64(1), r.ViolationCount)
		require.Equal(t, []string{invBad.String()}, r.SampleIDs)

		// Fixing completed_at clears the violation.
		f.exec(`ALTER TABLE ` + f.schema + `.invoices DISABLE TRIGGER guard_finalized_invoice_facts`)
		f.exec(`UPDATE `+f.schema+`.invoices SET completed_at = $1 WHERE merchant_id = $2 AND id = $3`, paidAt, f.mid, invBad)
		f.exec(`ALTER TABLE ` + f.schema + `.invoices ENABLE TRIGGER guard_finalized_invoice_facts`)
		require.Equal(t, int64(0), f.resultsByName(f.now)[CheckHistoricalInvoiceCompletedAfterPay].ViolationCount)
	})

	t.Run("8_provider_history_zero_payments", func(t *testing.T) {
		f := newTestFixture(t)
		subID := uuid.New()

		// Watermark moved past 24h ago on live PSP, priced active subscription, 0 payments -> violation.
		f.exec(`INSERT INTO `+f.schema+`.psp_sync_state (merchant_id, psp_id, history_rows_watermark_at)
			VALUES ($1, $2, $3)`,
			f.mid, f.pspLive, f.now.Add(-48*time.Hour))
		// Same setup on test PSP must NOT violate.
		f.exec(`INSERT INTO `+f.schema+`.psp_sync_state (merchant_id, psp_id, history_rows_watermark_at)
			VALUES ($1, $2, $3)`,
			f.mid, f.pspTest, f.now.Add(-48*time.Hour))
		f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, current_period_starts_at, current_period_ends_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'active', 'nmi_schedule', true, $7, $7, $8)`,
			uuid.New(), f.mid, f.custID, f.prodID, f.priceID, f.pspTest, f.now.Add(-5*24*time.Hour), f.now.Add(25*24*time.Hour))

		// Free ($0) active sub on live PSP must NOT violate yet.
		freeSub := uuid.New()
		f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, current_period_starts_at, current_period_ends_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'active', 'nmi_schedule', true, $7, $7, $8)`,
			freeSub, f.mid, f.custID, f.prodID, f.freeID, f.pspLive, f.now.Add(-5*24*time.Hour), f.now.Add(25*24*time.Hour))
		require.Equal(t, int64(0), f.resultsByName(f.now)[CheckProviderHistoryZeroPayments].ViolationCount)

		// Add priced active subscription on live PSP -> violation!
		f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, current_period_starts_at, current_period_ends_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'active', 'nmi_schedule', true, $7, $7, $8)`,
			subID, f.mid, f.custID, f.prodID, f.priceID, f.pspLive, f.now.Add(-5*24*time.Hour), f.now.Add(25*24*time.Hour))

		r := f.resultsByName(f.now)[CheckProviderHistoryZeroPayments]
		require.Equal(t, int64(1), r.ViolationCount)
		require.Equal(t, []string{f.pspLive.String()}, r.SampleIDs)

		// Recording a payment on live PSP clears it.
		invID := uuid.New()
		f.exec(`INSERT INTO `+f.schema+`.invoices (id, merchant_id, customer_id, subscription_id, psp_id, origin, status, payment_status, collection_method, collection_owner, subscription_bill_kind, currency, subtotal, total, number, period_starts_at, period_ends_at, due_at, finalized_at, completed_at)
			VALUES ($1, $2, $3, $4, $5, 'subscription', 'paid', 'succeeded', 'charge_automatically', 'nmi_schedule', 'initial', 'USD', 10000000, 10000000, $6, $7, $8, $7, $7, $7)`,
			invID, f.mid, f.custID, subID, f.pspLive, f.nextInvNumber(), f.now.Add(-5*24*time.Hour), f.now.Add(25*24*time.Hour))
		f.exec(`INSERT INTO `+f.schema+`.payments (id, merchant_id, customer_id, subscription_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', 'tx-live-8', 10000000, 'USD', $7)`,
			uuid.New(), f.mid, f.custID, subID, invID, f.pspLive, f.now.Add(-5*24*time.Hour))
		require.Equal(t, int64(0), f.resultsByName(f.now)[CheckProviderHistoryZeroPayments].ViolationCount)
	})
}

func TestEvaluateAndTripLifecycleAndHold(t *testing.T) {
	f := newTestFixture(t)
	ctx := t.Context()

	fullControls := controls.Controls{Writes: controls.Full, DestructiveArmed: true, BookArmed: true}
	writeWork := holds.Work{Merchant: f.mid, Write: true, System: true}

	checkHold := func() holds.Hold {
		t.Helper()
		var h holds.Hold
		err := f.db.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(f.mid)), func(ctx context.Context) error {
			var herr error
			h, herr = holds.Check(ctx, f.db.Gen(ctx), fullControls, writeWork, f.now)
			return herr
		})
		require.NoError(t, err)
		return h
	}

	// 1. Healthy merchant: no incidents, no hold.
	results, err := EvaluateAndTrip(ctx, f.db, f.mid, f.now)
	require.NoError(t, err)
	require.Len(t, results, 8)
	require.False(t, checkHold().Held())

	// 2. Seed one TripHold violation (ended_sub_live_access) and one non-TripHold violation (future_ended_split_brain).
	subEnded := uuid.New()
	paEnded := uuid.New()
	subFuture := uuid.New()
	f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, canceled_at, end_reason, ended_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'ended', 'engine', true, $7, $8, 'user', $8)`,
		subEnded, f.mid, f.custID, f.prodID, f.priceID, f.pspTest, f.now.Add(-20*24*time.Hour), f.now.Add(-2*time.Hour))
	f.exec(`INSERT INTO `+f.schema+`.product_access (id, merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at)
		VALUES ($1, $2, $3, $4, 'subscription', $5, $6, $7)`,
		paEnded, f.mid, f.custID, f.prodID, subEnded.String(), f.now.Add(-20*24*time.Hour), f.now.Add(10*24*time.Hour))

	f.exec(`INSERT INTO `+f.schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, canceled_at, end_reason, ended_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'ended', 'engine', true, $7, $8, 'user', $9)`,
		subFuture, f.mid, f.custID, f.prodID, f.priceID, f.pspTest, f.now.Add(-10*24*time.Hour), f.now.Add(-1*time.Hour), f.now.Add(3*24*time.Hour))

	results, err = EvaluateAndTrip(ctx, f.db, f.mid, f.now)
	require.NoError(t, err)
	require.True(t, ShouldFail(results, false))

	// Verify only the TripHold check opened an invariant.violation incident.
	var openRows []gen.BillingIncident
	err = f.db.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(f.mid)), func(ctx context.Context) error {
		var lerr error
		openRows, lerr = f.db.Gen(ctx).ListOpenHolds(ctx, gen.ListOpenHoldsParams{
			MerchantID:    f.mid,
			MerchantTypes: []string{incidents.InvariantViolation},
		})
		return lerr
	})
	require.NoError(t, err)
	require.Len(t, openRows, 1)
	require.Equal(t, CheckEndedSubLiveAccess, openRows[0].Subject)
	require.Equal(t, string(incidents.Critical), openRows[0].Severity)

	var ev struct {
		Invariant      string   `json:"invariant"`
		ViolationCount int64    `json:"violation_count"`
		SampleIDs      []string `json:"sample_ids"`
	}
	require.NoError(t, json.Unmarshal(openRows[0].Evidence, &ev))
	require.Equal(t, CheckEndedSubLiveAccess, ev.Invariant)
	require.Equal(t, int64(1), ev.ViolationCount)
	require.Equal(t, []string{subEnded.String()}, ev.SampleIDs)

	// Verify holds.Check blocks automated provider writes.
	h := checkHold()
	require.True(t, h.Held(), "TripHold violation must engage HoldsWrites via holds.Check")
	require.Equal(t, incidents.InvariantViolation, h.Type)
	require.Equal(t, CheckEndedSubLiveAccess, h.Subject)

	// Verify holds.Truth.Recheck does NOT prematurely resolve the open hold.
	resolved, err := (holds.Truth{}).Recheck(ctx, f.db, f.now)
	require.NoError(t, err)
	require.Equal(t, 0, resolved)
	require.True(t, checkHold().Held(), "holds.Recheck must leave active invariant hold open")

	// 3. Repair the TripHold violation and re-run EvaluateAndTrip: incident auto-resolves & hold lifts!
	f.exec(`UPDATE `+f.schema+`.product_access SET revoked_at = $1, revoke_reason = 'repair' WHERE merchant_id = $2 AND id = $3`,
		f.now, f.mid, paEnded)

	_, err = EvaluateAndTrip(ctx, f.db, f.mid, f.now.Add(time.Minute))
	require.NoError(t, err)
	require.False(t, checkHold().Held(), "resolving TripHold violation must lift HoldsWrites")

	// Verify the incident transitioned to resolved in the DB.
	var state string
	err = f.db.DataPool().QueryRow(ctx,
		`SELECT state FROM `+f.schema+`.incidents WHERE id = $1`, openRows[0].ID).Scan(&state)
	require.NoError(t, err)
	require.Equal(t, incidents.StateResolved, state)
}

func TestAuditAllSkipsDeletedMerchants(t *testing.T) {
	f := newTestFixture(t)
	deletedMid := uuid.New()
	f.exec(`INSERT INTO `+f.schema+`.merchants (id, slug, status, deleted_at, writes, destructive_armed) VALUES ($1, $2, 'deleted', $3, 'readonly', false)`,
		deletedMid, "deleted-merchant", f.now.Add(-time.Hour))

	reports, err := NewAuditor(f.db).AuditAll(t.Context(), f.now)
	require.NoError(t, err)
	require.Len(t, reports, 1)
	require.Equal(t, f.mid, reports[0].MerchantID)
	require.Len(t, reports[0].Results, 8)
}

func TestMigration0013RepairPrePass6AccessAndDeclineReasons(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "mig0013_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Build a pre-0013 migration chain (0001..0012).
	pre0013 := fstest.MapFS{}
	entries, err := fs.ReadDir(postgresmigrations.FS, ".")
	require.NoError(t, err)
	for _, e := range entries {
		if e.IsDir() || e.Name() >= "0013_" {
			continue
		}
		b, rerr := fs.ReadFile(postgresmigrations.FS, e.Name())
		require.NoError(t, rerr)
		pre0013[e.Name()] = &fstest.MapFile{Data: b}
	}
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Chain: pre0013, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, time.December, 12, 12, 0, 0, 0, time.UTC)
	mid := uuid.New()
	pspNMI := uuid.New()
	pspCCBill := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custID := uuid.New()

	exec := func(query string, args ...any) {
		t.Helper()
		_, err := rawPool.Exec(ctx, query, args...)
		require.NoError(t, err)
	}

	exec(`INSERT INTO `+schema+`.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', false)`,
		mid, "mig0013-"+mid.String()[:8])
	exec(`INSERT INTO `+schema+`.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'mobius', 'nmi', 'live', 'acct-nmi')`,
		pspNMI, mid)
	exec(`INSERT INTO `+schema+`.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'ccbill', 'ccbill', 'live', '900001')`,
		pspCCBill, mid)
	exec(`INSERT INTO `+schema+`.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		prodID, mid)
	exec(`INSERT INTO `+schema+`.prices (id, merchant_id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits)
		VALUES ($1, $2, $3, 'monthly', 'pro:monthly', 'fixed', 19990000, 'USD', 1, false, 1, 0)`,
		priceID, mid, prodID)
	exec(`INSERT INTO `+schema+`.customers (id, merchant_id, key) VALUES ($1, $2, 'cust-1')`, custID, mid)

	// 1. Two ended subscriptions with live unrevoked subscription product_access:
	//    (a) straddling ended_at (starts_at < ended_at < ends_at) -> clamped to ended_at
	//    (b) starting at/after ended_at (ended_at <= starts_at < ends_at) -> revoked at ended_at
	endedAt := now.Add(-24 * time.Hour)
	subStraddle, paStraddle := uuid.New(), uuid.New()
	exec(`INSERT INTO `+schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, sub_status, collection_policy, card_subscription, started_at, canceled_at, cancel_type, ended_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'ended', 'user_cancel', 'nmi_schedule', true, $7, $8, 'user', $8)`,
		subStraddle, mid, custID, prodID, priceID, pspNMI, endedAt.Add(-20*24*time.Hour), endedAt)
	exec(`INSERT INTO `+schema+`.product_access (id, merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at, granted_ends_at)
		VALUES ($1, $2, $3, $4, 'subscription', $5, $6, $7, $7)`,
		paStraddle, mid, custID, prodID, subStraddle.String(), endedAt.Add(-20*24*time.Hour), now.Add(10*24*time.Hour))

	subPostStart, paPostStart := uuid.New(), uuid.New()
	exec(`INSERT INTO `+schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, sub_status, collection_policy, card_subscription, started_at, canceled_at, cancel_type, ended_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'ended', 'user_cancel', 'nmi_schedule', true, $7, $8, 'user', $8)`,
		subPostStart, mid, custID, prodID, priceID, pspNMI, endedAt.Add(-20*24*time.Hour), endedAt)
	exec(`INSERT INTO `+schema+`.product_access (id, merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at, granted_ends_at)
		VALUES ($1, $2, $3, $4, 'subscription', $5, $6, $7, $7)`,
		paPostStart, mid, custID, prodID, subPostStart.String(), endedAt.Add(time.Hour), now.Add(10*24*time.Hour))

	// Confirm CheckEndedSubLiveAccess reports 2 violations BEFORE migration 0013
	// (run directly rather than the full post-0015 auditor against a pre-0013 schema).
	var preViolations int64
	require.NoError(t, database.Pool().QueryRow(ctx, `
		SELECT count(*)
		FROM `+schema+`.product_access pa
		JOIN `+schema+`.subscriptions s ON s.merchant_id = pa.merchant_id AND s.id::text = pa.source_id
		WHERE pa.merchant_id = $1
		  AND pa.source_type = 'subscription'
		  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
		  AND s.status = 'ended' AND s.deleted_at IS NULL
		  AND (pa.ends_at IS NULL OR pa.ends_at > $2)
	`, mid, now).Scan(&preViolations))
	require.Equal(t, int64(2), preViolations)

	// 2. Corrupted 1-day CCBill active subscription with a paid renewal invoice extending past it.
	subCCBill := uuid.New()
	shortStart := now.Add(-10 * 24 * time.Hour)
	shortEnd := shortStart.Add(24 * time.Hour)
	renStart := shortEnd
	renEnd := renStart.Add(30 * 24 * time.Hour)
	exec(`INSERT INTO `+schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, current_period_starts_at, current_period_ends_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'active', 'provider', true, $7, $7, $8)`,
		subCCBill, mid, custID, prodID, priceID, pspCCBill, shortStart, shortEnd)
	exec(`INSERT INTO `+schema+`.invoices (id, merchant_id, customer_id, subscription_id, psp_id, origin, status, payment_status, collection_method, collection_owner, subscription_bill_kind, currency, subtotal, total, number, period_starts_at, period_ends_at, due_at, finalized_at, completed_at)
		VALUES ($1, $2, $3, $4, $5, 'subscription', 'paid', 'succeeded', 'charge_automatically', 'provider', 'renewal', 'USD', 19990000, 19990000, 1, $6, $7, $6, $6, $6)`,
		uuid.New(), mid, custID, subCCBill, pspCCBill, renStart, renEnd)

	// 3. Pre-Pass-6 misclassified NMI incorrect_cvc attempts + control rows that must remain unchanged.
	type attemptCase struct {
		id         uuid.UUID
		code       string
		adv        string
		expectKeep bool
	}
	cases := []attemptCase{
		{id: uuid.New(), code: "202"},
		{id: uuid.New(), code: "202", adv: "03"},
		{id: uuid.New(), code: "204"},
		{id: uuid.New(), code: "221"},
		{id: uuid.New(), code: "222"},
		{id: uuid.New(), code: "223"},
		{id: uuid.New(), code: "240"},
		{id: uuid.New(), code: "261"},
		{id: uuid.New(), code: "400"},
		{id: uuid.New(), code: "410"},
		{id: uuid.New(), code: "440"},
		{id: uuid.New(), code: "441"},
		{id: uuid.New(), code: "225", expectKeep: true},
		{id: uuid.New(), code: "200", expectKeep: true},
		{id: uuid.New(), code: "201", expectKeep: true},
		{id: uuid.New(), code: "220", expectKeep: true},
		{id: uuid.New(), code: "299", expectKeep: true},
	}
	for i, tc := range cases {
		var netAdv *string
		if tc.adv != "" {
			v := tc.adv
			netAdv = &v
		}
		exec(`INSERT INTO `+schema+`.payment_attempts (
			id, merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
			outcome, decline_cause, reason, action, response_code, cvv_result, network_advice_code, amount, currency, attempted_at, step
		) VALUES ($1, $2, $3, $4, 'nmi', 'initial', 'engine', 'new', 'openrails', 'response',
			'declined', 'customer', 'incorrect_cvc', 'fix_payment_method', $5, 'N', $6, 19990000, 'USD', $7, '')`,
			tc.id, mid, custID, pspNMI, tc.code, netAdv, now.Add(-time.Duration(i+1)*time.Hour))
	}

	// Apply full chain (runs migration 0013).
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))

	// Verify 1: CheckEndedSubLiveAccess is now 0, straddle clamped, post-start revoked.
	afterResults, err := NewAuditor(database).AuditMerchant(ctx, mid, now)
	require.NoError(t, err)
	for _, r := range afterResults {
		if r.Name == CheckEndedSubLiveAccess {
			require.Equal(t, int64(0), r.ViolationCount)
		}
	}
	var gotEnd time.Time
	var gotRevoked *time.Time
	var gotReason *string
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT ends_at, revoked_at, revoke_reason FROM `+schema+`.product_access WHERE merchant_id = $1 AND id = $2`, mid, paStraddle).Scan(&gotEnd, &gotRevoked, &gotReason))
	require.True(t, gotEnd.Equal(endedAt), "straddling access must be clamped to ended_at")
	require.Nil(t, gotRevoked)

	require.NoError(t, rawPool.QueryRow(ctx, `SELECT ends_at, revoked_at, revoke_reason FROM `+schema+`.product_access WHERE merchant_id = $1 AND id = $2`, mid, paPostStart).Scan(&gotEnd, &gotRevoked, &gotReason))
	require.NotNil(t, gotRevoked)
	require.True(t, gotRevoked.Equal(endedAt))
	require.NotNil(t, gotReason)
	require.Equal(t, "subscription_ended", *gotReason)

	// Verify 2: Corrupted CCBill 1-day period advanced to paid renewal invoice window.
	var gotStart, gotPeriodEnd time.Time
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT current_period_starts_at, current_period_ends_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`, mid, subCCBill).Scan(&gotStart, &gotPeriodEnd))
	require.True(t, gotStart.Equal(renStart))
	require.True(t, gotPeriodEnd.Equal(renEnd))

	// Verify 3: Every payment_attempt matches decline.ClassifyEvidence 100%.
	for _, tc := range cases {
		var reason, cause, action, outcome string
		require.NoError(t, rawPool.QueryRow(ctx,
			`SELECT reason, decline_cause, action, outcome FROM `+schema+`.payment_attempts WHERE merchant_id = $1 AND id = $2`,
			mid, tc.id).Scan(&reason, &cause, &action, &outcome))
		want := decline.ClassifyEvidence(decline.Evidence{
			Rail:          "nmi",
			Code:          tc.code,
			CVV:           "N",
			NetworkAdvice: tc.adv,
		})
		if tc.expectKeep {
			require.Equal(t, "incorrect_cvc", reason, "code %s must stay incorrect_cvc", tc.code)
		}
		require.Equal(t, string(want.Reason), reason, "code %s reason mismatch", tc.code)
		require.Equal(t, string(want.Cause), cause, "code %s cause mismatch", tc.code)
		require.Equal(t, string(want.Action), action, "code %s action mismatch", tc.code)
		require.Equal(t, string(want.Outcome()), outcome, "code %s outcome mismatch", tc.code)
	}

	// Verify idempotency: executing 0013 SQL a second time succeeds cleanly with no errors or drift.
	raw0013, err := fs.ReadFile(postgresmigrations.FS, "0013_repair_pre_pass6_access_and_decline_reasons.up.sql")
	require.NoError(t, err)
	rewritten, err := sqlschema.Rewrite(string(raw0013), schema)
	require.NoError(t, err)
	exec(rewritten)
}
