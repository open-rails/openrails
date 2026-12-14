//go:build integration

package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func newTestLifecycle(d *db.DB, now time.Time) *subscriptions.SubscriptionLifecycleService {
	clk := clockwork.NewFakeClockAt(now)
	return subscriptions.NewSubscriptionLifecycleService(
		d,
		catalog.NewProductService(d),
		catalog.NewPriceService(d),
		entitlements.NewEntitlementService(d, clk),
		payments.NewPaymentService(d, clk),
		clk,
	)
}

type orderTestEnv struct {
	database *db.DB
	schema   string
	mid      billing.MerchantID
	mctx     context.Context
	pspID    uuid.UUID
	prodID   uuid.UUID
	priceID  uuid.UUID
	now      time.Time
}

func setupOrderTestEnv(t *testing.T, prefix string, now time.Time) *orderTestEnv {
	t.Helper()
	database, schema := testReconcilePostgresWithRiver(t, prefix)
	ctx := t.Context()
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	_, err := database.DataPool().Exec(ctx,
		`INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), prefix+"-"+uuid.NewString()[:8])
	require.NoError(t, err)
	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "gw-" + prefix,
		}); err != nil {
			return err
		}
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, read_at) VALUES ($1, $2, $3)`,
			mid.UUID(), pspID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`,
			mid.UUID(), prodID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, access_duration_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_v1', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 10000000, 'USD', 720, 720, false, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID)
		return err
	}))
	return &orderTestEnv{database: database, schema: schema, mid: mid, mctx: mctx, pspID: pspID, prodID: prodID, priceID: priceID, now: now}
}

func (e *orderTestEnv) seedSub(t *testing.T, railSubID, status string, started, periodStart, periodEnd time.Time) (uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	custID := uuid.New()
	pmID := uuid.New()
	subID := uuid.New()
	require.NoError(t, e.database.MerchantTx(e.mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := tx.Exec(ctx, `INSERT INTO `+e.schema+`.customers (merchant_id, id) VALUES ($1, $2)`, e.mid.UUID(), custID); err != nil {
			return err
		}
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmID, MerchantID: e.mid.UUID(), CustomerID: custID, Rail: "nmi",
			RailCustomerRef: "vault-" + railSubID, RailMethodRef: "1", PspID: &e.pspID, CreatedAt: started, UpdatedAt: started,
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+e.schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, payment_method_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, access_duration_hours_snapshot, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi_schedule', true, $8, $9, 720, $10, $11, $12, $13)`,
			e.mid.UUID(), subID, custID, e.prodID, e.priceID, pmID, e.pspID, railSubID, status, started, periodStart, periodEnd, e.now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO `+e.schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id, access_duration_hours_snapshot, provider_access_default_snapshot)
			 VALUES ($1, $2, $3, $4, 0, true, $5, $6, 720, false)`,
			e.mid.UUID(), uuid.New(), subID, custID, e.prodID, e.priceID)
		return err
	}))
	return custID, pmID, subID
}

// TestOrderPermutationScheduleVsPayment verifies that an approved live NMI
// renewal for a past_due subscription with an open provider_cycle invoice
// converges to the exact same DB state whether NMI's schedule read advances
// terms_due_at before or after the payment arrives.
func TestOrderPermutationScheduleVsPayment(t *testing.T) {
	now := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	started := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	priorStart := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	due := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	nextDue := due.Add(720 * time.Hour) // 2027-01-10

	type outcome struct {
		status              string
		periodStart         time.Time
		periodEnd           time.Time
		cycleInvoices       int
		paidCycleInvoices   int
		preScheduleInvoices int
		paymentInvoiceMatch bool
	}

	runOrder := func(scheduleFirst bool) outcome {
		env := setupOrderTestEnv(t, "perm_pay", now)
		_, _, subID := env.seedSub(t, "nmi_s_pay", "past_due", started, priorStart, due)

		// Open the dunning cycle invoice for Dec 11 under initial terms due at nextDue
		// (when scheduleFirst) or due (when paymentFirst).
		acceptTerms := func(from time.Time, source string) {
			require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), source, observed.Terms{
					SubscriptionID: subID, PriceID: env.priceID, Amount: 10_000_000, Currency: "USD",
					FromDue: from, Hours: 720,
				}, now)
			}))
		}
		openCycleInvoice := func() {
			require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				txdb := env.database.NewWithPgxTx(tx)
				sub, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subID)
				if err != nil {
					return err
				}
				_, err = observed.CycleInvoice(ctx, txdb, sub, due, now)
				return err
			}))
		}
		applyPayment := func() {
			lc := newTestLifecycle(env.database, now)
			require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
				sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
				if err != nil {
					return err
				}
				txns := []RemoteTransaction{{
					TransactionID:  "txn_dec11_ok",
					SubscriptionID: "nmi_s_pay",
					Type:           TransactionTypeSale,
					Success:        true,
					AmountCents:    1000,
					Currency:       "USD",
					OccurredAt:     due.Add(3 * time.Hour),
				}}
				_, err = BackfillSubscriptionPayments(ctx, env.database, sub, txns, now, HistoryLookback)
				if err != nil {
					return err
				}
				if err := RecordScheduleAttempts(payments.ObservedVia(ctx, "pull"), env.database.Gen(ctx), sub, txns); err != nil {
					return err
				}
				_, err = lc.ReprojectAndSync(ctx, env.database, sub.ID, now, subscriptions.ReprojectOptions{})
				return err
			}))
		}

		if scheduleFirst {
			// NMI schedule read ran first and already advanced terms_due_at to 2027-01-10.
			acceptTerms(nextDue, "nmi_subscription:nmi_s_pay")
			openCycleInvoice()
			applyPayment()
		} else {
			// Terms started at Dec 11, open cycle invoice exists, payment arrives first,
			// then NMI schedule read sees next_billing_at = 2027-01-10.
			acceptTerms(due, "nmi_subscription:nmi_s_pay")
			openCycleInvoice()
			applyPayment()
			acceptTerms(nextDue, "nmi_subscription:nmi_s_pay#2")
		}

		var out outcome
		var pStart, pEnd *time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT status, current_period_starts_at, current_period_ends_at FROM `+env.schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			env.mid.UUID(), subID).Scan(&out.status, &pStart, &pEnd))
		require.NotNil(t, pStart)
		require.NotNil(t, pEnd)
		out.periodStart, out.periodEnd = pStart.UTC(), pEnd.UTC()

		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*), count(*) FILTER (WHERE status = 'paid') FROM `+env.schema+`.invoices
			 WHERE merchant_id = $1 AND subscription_id = $2 AND source_kind = 'provider_cycle'`,
			env.mid.UUID(), subID).Scan(&out.cycleInvoices, &out.paidCycleInvoices))
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.invoices
			 WHERE merchant_id = $1 AND subscription_id = $2 AND source_kind = 'provider_pre_schedule'`,
			env.mid.UUID(), subID).Scan(&out.preScheduleInvoices))

		var cycleInvID, payInvID uuid.UUID
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT id FROM `+env.schema+`.invoices WHERE merchant_id = $1 AND subscription_id = $2 AND source_kind = 'provider_cycle'`,
			env.mid.UUID(), subID).Scan(&cycleInvID))
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT invoice_id FROM `+env.schema+`.payments WHERE merchant_id = $1 AND transaction_id = 'txn_dec11_ok'`,
			env.mid.UUID()).Scan(&payInvID))
		out.paymentInvoiceMatch = cycleInvID == payInvID
		return out
	}

	payFirst := runOrder(false)
	schedFirst := runOrder(true)

	for name, res := range map[string]outcome{"payment->schedule": payFirst, "schedule->payment": schedFirst} {
		require.Equal(t, "active", res.status, name)
		require.True(t, res.periodStart.Equal(due), "%s periodStart=%s want %s", name, res.periodStart, due)
		require.True(t, res.periodEnd.Equal(nextDue), "%s periodEnd=%s want %s", name, res.periodEnd, nextDue)
		require.Equal(t, 1, res.cycleInvoices, name)
		require.Equal(t, 1, res.paidCycleInvoices, name)
		require.Equal(t, 0, res.preScheduleInvoices, "%s must not book duplicate provider_pre_schedule invoice", name)
		require.True(t, res.paymentInvoiceMatch, name)
	}
	require.Equal(t, payFirst.status, schedFirst.status)
	require.True(t, payFirst.periodStart.Equal(schedFirst.periodStart))
	require.True(t, payFirst.periodEnd.Equal(schedFirst.periodEnd))
	require.Equal(t, payFirst.cycleInvoices, schedFirst.cycleInvoices)
	require.Equal(t, payFirst.paidCycleInvoices, schedFirst.paidCycleInvoices)
	require.Equal(t, payFirst.preScheduleInvoices, schedFirst.preScheduleInvoices)
}

// TestOrderPermutationScheduleVsDecline verifies that a declined live NMI
// renewal transitions active -> past_due and opens the provider_cycle invoice
// identically whether NMI's schedule read advances next_billing_at on the
// decline before or after the decline transaction arrives.
func TestOrderPermutationScheduleVsDecline(t *testing.T) {
	now := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	started := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	priorStart := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	due := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	nextDue := due.Add(720 * time.Hour)

	type outcome struct {
		status            string
		periodEnd         time.Time
		openCycleInvoices int
		attemptLinked     bool
		dunningDeclines   int
	}

	runCase := func(name string, scheduleFirst, prematureFutureEnd bool) outcome {
		env := setupOrderTestEnv(t, "perm_decl", now)
		initialEnd := due
		if prematureFutureEnd {
			initialEnd = nextDue
		}
		_, _, subID := env.seedSub(t, "nmi_s_decl", "active", started, priorStart, initialEnd)
		acceptTerms := func(from time.Time, source string) {
			require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), source, observed.Terms{
					SubscriptionID: subID, PriceID: env.priceID, Amount: 10_000_000, Currency: "USD",
					FromDue: from, Hours: 720,
				}, now)
			}))
		}
		applyDecline := func() {
			lc := newTestLifecycle(env.database, now)
			require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
				sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
				if err != nil {
					return err
				}
				txns := []RemoteTransaction{{
					TransactionID:  "txn_dec11_decl",
					SubscriptionID: "nmi_s_decl",
					Type:           TransactionTypeSale,
					Success:        false,
					AmountCents:    1000,
					Currency:       "USD",
					OccurredAt:     due.Add(2 * time.Hour),
					DeclineCode:    "200",
					DeclineReason:  "Insufficient Funds",
					Answer:         decline.Evidence{Rail: "nmi", Code: "200", Text: "Insufficient Funds"},
				}}
				_, err = BackfillSubscriptionPayments(ctx, env.database, sub, txns, now, HistoryLookback)
				if err != nil {
					return err
				}
				if err := RecordScheduleAttempts(payments.ObservedVia(ctx, "pull"), env.database.Gen(ctx), sub, txns); err != nil {
					return err
				}
				_, err = lc.ReprojectAndSync(ctx, env.database, sub.ID, now, subscriptions.ReprojectOptions{})
				return err
			}))
		}

		if scheduleFirst {
			// NMI quirk: advances next_billing_at to nextDue even on decline.
			acceptTerms(nextDue, "nmi_subscription:nmi_s_decl")
			applyDecline()
		} else {
			acceptTerms(due, "nmi_subscription:nmi_s_decl")
			applyDecline()
			acceptTerms(nextDue, "nmi_subscription:nmi_s_decl#2")
		}

		var out outcome
		var pEnd *time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT status, current_period_ends_at FROM `+env.schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			env.mid.UUID(), subID).Scan(&out.status, &pEnd))
		require.NotNil(t, pEnd, name)
		out.periodEnd = pEnd.UTC()

		var invID uuid.UUID
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.invoices
			 WHERE merchant_id = $1 AND subscription_id = $2 AND source_kind = 'provider_cycle' AND status = 'open'`,
			env.mid.UUID(), subID).Scan(&out.openCycleInvoices))
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT id, COALESCE(dunning_declines, 0) FROM `+env.schema+`.invoices
			 WHERE merchant_id = $1 AND subscription_id = $2 AND source_kind = 'provider_cycle'`,
			env.mid.UUID(), subID).Scan(&invID, &out.dunningDeclines))

		var attInvID *uuid.UUID
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT invoice_id FROM `+env.schema+`.payment_attempts
			 WHERE merchant_id = $1 AND transaction_id = 'txn_dec11_decl'`,
			env.mid.UUID()).Scan(&attInvID))
		out.attemptLinked = attInvID != nil && *attInvID == invID
		return out
	}

	declFirst := runCase("decline->schedule", false, false)
	schedFirst := runCase("schedule->decline", true, false)
	schedFirstFuture := runCase("schedule(future_end)->decline", true, true)

	for name, res := range map[string]outcome{
		"decline->schedule":             declFirst,
		"schedule->decline":             schedFirst,
		"schedule(future_end)->decline": schedFirstFuture,
	} {
		require.Equal(t, "past_due", res.status, name)
		require.True(t, res.periodEnd.Equal(due), "%s periodEnd=%s want %s", name, res.periodEnd, due)
		require.Equal(t, 1, res.openCycleInvoices, name)
		require.True(t, res.attemptLinked, "%s decline attempt must link to provider_cycle invoice", name)
		require.GreaterOrEqual(t, res.dunningDeclines, 1, name)
	}
}

// TestOrderPermutationApprovalVsDeclineLinksInvoiceID verifies that a decline
// arriving after an already-paid cycle resolves CyclePaidError.Due to the paid
// invoice so payment_attempts.invoice_id is populated regardless of order.
func TestOrderPermutationApprovalVsDeclineLinksInvoiceID(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	started := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	priorStart := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	due := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)

	run := func(approveFirst bool) (declInvID, okInvID uuid.UUID) {
		env := setupOrderTestEnv(t, "perm_app_decl", now)
		_, _, subID := env.seedSub(t, "nmi_app_decl", "active", started, priorStart, due)
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), "nmi_subscription:nmi_app_decl", observed.Terms{
				SubscriptionID: subID, PriceID: env.priceID, Amount: 10_000_000, Currency: "USD",
				FromDue: due, Hours: 720,
			}, now)
		}))
		decl := RemoteTransaction{
			TransactionID: "txn_decl_1", SubscriptionID: "nmi_app_decl",
			Type: TransactionTypeSale, Success: false, AmountCents: 1000, Currency: "USD",
			OccurredAt: due.Add(time.Hour), DeclineCode: "200", DeclineReason: "Declined",
		}
		okTxn := RemoteTransaction{
			TransactionID: "txn_ok_1", SubscriptionID: "nmi_app_decl",
			Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD",
			OccurredAt: due.Add(4 * time.Hour),
		}
		deliver := func(txns []RemoteTransaction) {
			require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
				sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
				if err != nil {
					return err
				}
				if _, err := BackfillSubscriptionPayments(ctx, env.database, sub, txns, now, HistoryLookback); err != nil {
					return err
				}
				return RecordScheduleAttempts(payments.ObservedVia(ctx, "pull"), env.database.Gen(ctx), sub, txns)
			}))
		}
		if approveFirst {
			deliver([]RemoteTransaction{okTxn})
			deliver([]RemoteTransaction{decl})
		} else {
			deliver([]RemoteTransaction{decl})
			deliver([]RemoteTransaction{okTxn})
		}
		var dID, oID *uuid.UUID
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT invoice_id FROM `+env.schema+`.payment_attempts WHERE merchant_id = $1 AND transaction_id = 'txn_decl_1'`,
			env.mid.UUID()).Scan(&dID))
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT invoice_id FROM `+env.schema+`.payment_attempts WHERE merchant_id = $1 AND transaction_id = 'txn_ok_1'`,
			env.mid.UUID()).Scan(&oID))
		require.NotNil(t, dID)
		require.NotNil(t, oID)
		return *dID, *oID
	}

	d1, o1 := run(false)
	d2, o2 := run(true)
	require.Equal(t, o1, d1, "decline->approval must share one invoice_id")
	require.Equal(t, o2, d2, "approval->decline must share one invoice_id")
}

// TestOrderPermutationRefundVsSaleCommutativeAndReservationPending verifies:
//  1. refund -> sale and sale -> refund produce identical billing.payments and
//     zero open pull.reversal.unlinked incidents.
//  2. While unlinked, pull.reversal.unlinked carries rail, psp_id, and structured evidence.
//  3. ErrRefundReservationPending is not swallowed or cleared.
func TestOrderPermutationRefundVsSaleCommutativeAndReservationPending(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	started := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	priorStart := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	due := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)

	type revState struct {
		chargeCount    int
		refundCount    int
		refundAmount   int64
		openUnlinked   int
		linkedToCharge bool
	}

	run := func(refundFirst bool) revState {
		env := setupOrderTestEnv(t, "perm_rev", now)
		_, _, subID := env.seedSub(t, "nmi_rev_sub", "active", started, priorStart, due)
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), "nmi_subscription:nmi_rev_sub", observed.Terms{
				SubscriptionID: subID, PriceID: env.priceID, Amount: 10_000_000, Currency: "USD",
				FromDue: due, Hours: 720,
			}, now)
		}))
		sale := RemoteTransaction{
			TransactionID: "sale_100", SubscriptionID: "nmi_rev_sub",
			Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD",
			OccurredAt: due.Add(time.Hour),
		}
		refund := RemoteTransaction{
			TransactionID: "ref_100", OriginalTransactionID: "sale_100", SubscriptionID: "nmi_rev_sub",
			Type: TransactionTypeRefund, Success: true, AmountCents: -1000, Currency: "USD",
			OccurredAt: due.Add(12 * time.Hour),
		}
		backfill := func(txns []RemoteTransaction) {
			require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
				sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
				if err != nil {
					return err
				}
				_, err = BackfillSubscriptionPayments(ctx, env.database, sub, txns, now, HistoryLookback)
				return err
			}))
		}

		if refundFirst {
			backfill([]RemoteTransaction{refund})
			// Verify Rail, PSP, and structured Evidence are populated while unlinked.
			var rail *string
			var psp *uuid.UUID
			var rawEv []byte
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT rail, psp_id, evidence FROM `+env.schema+`.incidents
				 WHERE merchant_id = $1 AND type = $2 AND state = 'open' AND subject = 'nmi:ref_100'`,
				env.mid.UUID(), string(FindingReversalUnlinked)).Scan(&rail, &psp, &rawEv))
			require.Equal(t, "nmi", models.DerefStr(rail))
			require.NotNil(t, psp)
			require.Equal(t, env.pspID, *psp)
			var ev map[string]any
			require.NoError(t, json.Unmarshal(rawEv, &ev))
			require.Equal(t, "nmi", ev["rail"])
			require.Equal(t, billing.PSPID(env.pspID).String(), ev["psp_id"])
			require.Equal(t, "ref_100", ev["transaction_id"])
			require.Equal(t, "sale_100", ev["original_transaction_id"])
			require.Equal(t, "original_sale_not_found", ev["reason"])

			// Now original sale lands in a later batch -> must auto-link reversal and resolve incident.
			backfill([]RemoteTransaction{sale})
		} else {
			backfill([]RemoteTransaction{sale})
			backfill([]RemoteTransaction{refund})
		}

		var st revState
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FILTER (WHERE reversal_kind IS NULL),
			        count(*) FILTER (WHERE reversal_kind = 'refund' AND status = 'succeeded')
			 FROM `+env.schema+`.payments WHERE merchant_id = $1`,
			env.mid.UUID()).Scan(&st.chargeCount, &st.refundCount))
		var saleID, refTargetID uuid.UUID
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT id FROM `+env.schema+`.payments WHERE merchant_id = $1 AND transaction_id = 'sale_100'`,
			env.mid.UUID()).Scan(&saleID))
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT amount, refunded_payment_id FROM `+env.schema+`.payments WHERE merchant_id = $1 AND transaction_id = 'ref_100'`,
			env.mid.UUID()).Scan(&st.refundAmount, &refTargetID))
		st.linkedToCharge = saleID == refTargetID
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.incidents WHERE merchant_id = $1 AND type = $2 AND state = 'open'`,
			env.mid.UUID(), string(FindingReversalUnlinked)).Scan(&st.openUnlinked))
		return st
	}

	saleFirst := run(false)
	refundFirst := run(true)
	require.Equal(t, revState{chargeCount: 1, refundCount: 1, refundAmount: -10_000_000, openUnlinked: 0, linkedToCharge: true}, saleFirst)
	require.Equal(t, saleFirst, refundFirst, "refund->sale and sale->refund must produce identical final state")

	// Verify ErrRefundReservationPending is not swallowed and keeps pull.reversal.unlinked open.
	t.Run("ErrRefundReservationPending_keeps_finding_open", func(t *testing.T) {
		env := setupOrderTestEnv(t, "rev_res_pend", now)
		custID, _, subID := env.seedSub(t, "nmi_rev_res", "active", started, priorStart, due)
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), "nmi_subscription:nmi_rev_res", observed.Terms{
				SubscriptionID: subID, PriceID: env.priceID, Amount: 10_000_000, Currency: "USD",
				FromDue: due, Hours: 720,
			}, now)
		}))
		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
			if err != nil {
				return err
			}
			_, err = BackfillSubscriptionPayments(ctx, env.database, sub, []RemoteTransaction{{
				TransactionID: "sale_res_1", SubscriptionID: "nmi_rev_res",
				Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: due.Add(time.Hour),
			}}, now, HistoryLookback)
			return err
		}))
		var saleID, saleInvID uuid.UUID
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT id, invoice_id FROM `+env.schema+`.payments WHERE merchant_id = $1 AND transaction_id = 'sale_res_1'`,
			env.mid.UUID()).Scan(&saleID, &saleInvID))
		// Insert a pending refund reservation on sale_res_1.
		_, err := env.database.DataPool().Exec(t.Context(),
			`INSERT INTO `+env.schema+`.payments (merchant_id, id, customer_id, subscription_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, reversal_kind, refund_reason, status, refunded_payment_id, occurred_at, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', 'pending_res_1', -10000000, 'USD', 'refund', 'requested_by_customer', 'pending', $7, $8, $8)`,
			env.mid.UUID(), uuid.New(), custID, subID, saleInvID, env.pspID, saleID, now)
		require.NoError(t, err)

		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
			if err != nil {
				return err
			}
			_, err = BackfillSubscriptionPayments(ctx, env.database, sub, []RemoteTransaction{{
				TransactionID: "ext_ref_blocked", OriginalTransactionID: "sale_res_1", SubscriptionID: "nmi_rev_res",
				Type: TransactionTypeRefund, Success: true, AmountCents: -1000, Currency: "USD", OccurredAt: due.Add(6 * time.Hour),
			}}, now, HistoryLookback)
			return err
		}))
		var rawEv []byte
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT evidence FROM `+env.schema+`.incidents WHERE merchant_id = $1 AND type = $2 AND state = 'open' AND subject = 'nmi:ext_ref_blocked'`,
			env.mid.UUID(), string(FindingReversalUnlinked)).Scan(&rawEv))
		var ev map[string]any
		require.NoError(t, json.Unmarshal(rawEv, &ev))
		require.Equal(t, "refund_reservation_pending", ev["reason"])
	})
}

// TestBackfillContinuesPastUnresolvedReceipt verifies that one unresolved
// receipt does not abort processing of remaining receipts in the same batch.
func TestBackfillContinuesPastUnresolvedReceipt(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	started := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	priorStart := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	due := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)

	env := setupOrderTestEnv(t, "batch_unres", now)
	_, _, subID := env.seedSub(t, "nmi_unres", "active", started, priorStart, due)
	require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
		return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), "nmi_subscription:nmi_unres", observed.Terms{
			SubscriptionID: subID, PriceID: env.priceID, Amount: 10_000_000, Currency: "USD",
			FromDue: due, Hours: 720,
		}, now)
	}))

	var inserted int
	var backfillErr error
	err := env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
		sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
		require.NoError(t, err)
		txns := []RemoteTransaction{
			// Earlier receipt with wrong amount -> fails ScheduleBill with UnresolvedReceiptError.
			{TransactionID: "bad_amt_1", SubscriptionID: "nmi_unres", Type: TransactionTypeSale, Success: true, AmountCents: 9999, Currency: "USD", OccurredAt: due.Add(time.Hour)},
			// Later valid receipt -> must still be processed and recorded!
			{TransactionID: "good_amt_2", SubscriptionID: "nmi_unres", Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: due.Add(2 * time.Hour)},
		}
		inserted, backfillErr = BackfillSubscriptionPayments(ctx, env.database, sub, txns, now, HistoryLookback)
		return nil
	})
	require.NoError(t, err)
	var unres *UnresolvedReceiptError
	require.True(t, errors.As(backfillErr, &unres), "must still surface UnresolvedReceiptError")
	require.Equal(t, 1, inserted, "valid receipt after unresolved receipt must still be recorded")

	var goodCount int
	require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
		`SELECT count(*) FROM `+env.schema+`.payments WHERE merchant_id = $1 AND transaction_id = 'good_amt_2'`,
		env.mid.UUID()).Scan(&goodCount))
	require.Equal(t, 1, goodCount)
}

// TestConvergeStaleRetryPreservesObservedBillAndLateTerminalCancelRaisesRefund
// verifies:
//  1. A stale retry in ConvergeSubscriptionFromSnapshot re-runs mirror() so
//     ObservedBill is populated and TransitionRenew is applied (not dropped).
//  2. A late terminal cancel with backdated canceled_at after an already-recorded
//     payment raises pull.charge_after_cancel.
func TestConvergeStaleRetryAndLateTerminalCancel(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	started := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	priorStart := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	due := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	nextDue := due.Add(720 * time.Hour)

	t.Run("stale_retry_preserves_ObservedBill_for_TransitionRenew", func(t *testing.T) {
		env := setupOrderTestEnv(t, "stale_retry", now)
		_, _, subID := env.seedSub(t, "nmi_stale_1", "active", started, priorStart, due)
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), "nmi_subscription:nmi_stale_1", observed.Terms{
				SubscriptionID: subID, PriceID: env.priceID, Amount: 10_000_000, Currency: "USD",
				FromDue: due, Hours: 720,
			}, now)
		}))

		// Load a stale in-memory copy of sub (status=active), then simulate a
		// concurrent writer moving the DB row to past_due before Converge runs.
		var staleSub *models.Subscription
		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			var err error
			staleSub, err = subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
			return err
		}))
		_, err := env.database.DataPool().Exec(t.Context(),
			`UPDATE `+env.schema+`.subscriptions SET status = 'past_due' WHERE merchant_id = $1 AND id = $2`,
			env.mid.UUID(), subID)
		require.NoError(t, err)

		snap := &RemoteSnapshot{
			Provider:  ProviderNMI,
			FetchedAt: now,
			Subscriptions: []RemoteSubscription{{
				RailSubscriptionID: "nmi_stale_1",
				Status:             SubscriptionStatusActive,
				NextBillingAt:      &nextDue,
			}},
			Transactions: []RemoteTransaction{{
				TransactionID:  "txn_stale_ren",
				SubscriptionID: "nmi_stale_1",
				Type:           TransactionTypeSale,
				Success:        true,
				AmountCents:    1000,
				Currency:       "USD",
				OccurredAt:     due.Add(time.Hour),
				NextBillingAt:  &nextDue,
			}},
		}
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		lc := newTestLifecycle(env.database, now)
		var conv SubscriptionConvergence
		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			var cerr error
			conv, cerr = ConvergeSubscriptionFromSnapshot(ctx, logger, env.database, lc, staleSub, snap, now, DefaultDunningWindow)
			return cerr
		}))
		require.True(t, conv.Applied, "stale retry must apply TransitionRenew instead of silently dropping it")
		var gotStatus string
		var gotEnd *time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT status, current_period_ends_at FROM `+env.schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			env.mid.UUID(), subID).Scan(&gotStatus, &gotEnd))
		require.Equal(t, "active", gotStatus)
		require.NotNil(t, gotEnd)
		require.True(t, gotEnd.UTC().Equal(nextDue))
	})

	t.Run("late_terminal_cancel_after_payment_raises_charge_after_cancel", func(t *testing.T) {
		env := setupOrderTestEnv(t, "late_cancel", now)
		_, _, subID := env.seedSub(t, "nmi_late_cancel", "active", started, priorStart, due)
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), "nmi_subscription:nmi_late_cancel", observed.Terms{
				SubscriptionID: subID, PriceID: env.priceID, Amount: 10_000_000, Currency: "USD",
				FromDue: due, Hours: 720,
			}, now)
		}))
		// 1. Charge at Dec 11 10:00 arrives FIRST while sub is still active.
		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
			if err != nil {
				return err
			}
			_, err = BackfillSubscriptionPayments(ctx, env.database, sub, []RemoteTransaction{{
				TransactionID: "txn_post_cancel_1", SubscriptionID: "nmi_late_cancel",
				Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD",
				OccurredAt: due.Add(10 * time.Hour),
			}}, now, HistoryLookback)
			return err
		}))
		// 2. Later, a terminal cancel with backdated CanceledAt = Dec 11 02:00 arrives
		// (without re-carrying the transaction in snap.Transactions).
		canceledAt := due.Add(2 * time.Hour)
		snap := &RemoteSnapshot{
			Provider:  ProviderNMI,
			FetchedAt: now,
			Subscriptions: []RemoteSubscription{{
				RailSubscriptionID: "nmi_late_cancel",
				Status:             SubscriptionStatusCanceled,
				EndReason:          string(lifecycle.EndUser),
				CanceledAt:         &canceledAt,
			}},
		}
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		lc := newTestLifecycle(env.database, now)
		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
			if err != nil {
				return err
			}
			_, err = convergeSubscriptionFromSnapshotLookback(ctx, logger, env.database, lc, sub, snap, now, DefaultDunningWindow, defaultBackfillLookback, started)
			return err
		}))

		var cancelIncidents int
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.incidents WHERE merchant_id = $1 AND type = $2 AND state = 'open'`,
			env.mid.UUID(), string(FindingChargeAfterCancel)).Scan(&cancelIncidents))
		require.Equal(t, 1, cancelIncidents, "late terminal cancel after post-cancel payment must raise pull.charge_after_cancel")
	})
}

// TestReadRecurringAgreementMonotonicConvergence verifies that partial or
// newest-to-oldest transaction batches converge mandate.initial_transaction_id
// monotonically to the earliest approved sale without ErrAgreementConflict.
func TestReadRecurringAgreementMonotonicConvergence(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	started := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	sale1At := time.Date(2026, 10, 12, 1, 0, 0, 0, time.UTC)
	sale2At := time.Date(2026, 11, 11, 1, 0, 0, 0, time.UTC)
	due := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)

	runOrder := func(newestFirst bool) string {
		env := setupOrderTestEnv(t, "mandate_mono", now)
		_, _, subID := env.seedSub(t, "nmi_mand_1", "active", started, sale2At, due)
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), "nmi_subscription:nmi_mand_1", observed.Terms{
				SubscriptionID: subID, PriceID: env.priceID, Amount: 10_000_000, Currency: "USD",
				FromDue: due, Hours: 720,
			}, now)
		}))
		txn1 := RemoteTransaction{TransactionID: "init_sale_oct", SubscriptionID: "nmi_mand_1", Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: sale1At}
		txn2 := RemoteTransaction{TransactionID: "ren_sale_nov", SubscriptionID: "nmi_mand_1", Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: sale2At}

		feed := func(tBatch RemoteTransaction) {
			require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
				sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
				if err != nil {
					return err
				}
				// Record payment so approvedSaleOccurredAt can compare across partial batches.
				if _, err := BackfillSubscriptionPayments(ctx, env.database, sub, []RemoteTransaction{tBatch}, now, HistoryLookback); err != nil {
					return err
				}
				return env.database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					return ReadRecurringAgreement(ctx, env.database.NewWithPgxTx(tx), subID, []RemoteTransaction{tBatch}, now)
				})
			}))
		}
		if newestFirst {
			feed(txn2)
			feed(txn1)
		} else {
			feed(txn1)
			feed(txn2)
		}
		var initTxn string
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT initial_transaction_id FROM `+env.schema+`.mandates
			 WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'active'`,
			env.mid.UUID(), subID).Scan(&initTxn))
		return initTxn
	}

	require.Equal(t, "init_sale_oct", runOrder(false), "oldest->newest must keep earliest approved sale")
	require.Equal(t, "init_sale_oct", runOrder(true), "newest->oldest must converge monotonically to earliest approved sale")
}

// TestReadRecurringAgreementFallsBackToBillingPayments verifies A1: when txns
// is nil (Phase-1 deferred vault hydration or on-demand dunning recovery),
// ReadRecurringAgreement synthesizes the billing.mandates row idempotently
// from the earliest settled approved charge in billing.payments.
func TestReadRecurringAgreementFallsBackToBillingPayments(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	started := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	sale1At := time.Date(2026, 10, 12, 1, 0, 0, 0, time.UTC)
	sale2At := time.Date(2026, 11, 11, 1, 0, 0, 0, time.UTC)
	due := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)

	env := setupOrderTestEnv(t, "mandate_db_fb", now)
	_, _, subID := env.seedSub(t, "nmi_mand_db_1", "active", started, sale2At, due)
	require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
		return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), "nmi_subscription:nmi_mand_db_1", observed.Terms{
			SubscriptionID: subID, PriceID: env.priceID, Amount: 10_000_000, Currency: "USD",
			FromDue: due, Hours: 720,
		}, now)
	}))
	require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
		sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
		if err != nil {
			return err
		}
		_, err = BackfillSubscriptionPayments(ctx, env.database, sub, []RemoteTransaction{
			{TransactionID: "sale_nov_2", SubscriptionID: "nmi_mand_db_1", Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: sale2At},
			{TransactionID: "sale_oct_1", SubscriptionID: "nmi_mand_db_1", Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: sale1At},
		}, now, HistoryLookback)
		if err != nil {
			return err
		}
		// Call ReadRecurringAgreement with nil txns twice to prove DB fallback + idempotency.
		for range 2 {
			if err := env.database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return ReadRecurringAgreement(ctx, env.database.NewWithPgxTx(tx), subID, nil, now)
			}); err != nil {
				return err
			}
		}
		return nil
	}))

	var initTxn string
	var count int
	require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
		`SELECT count(*), COALESCE(max(initial_transaction_id), '') FROM `+env.schema+`.mandates
		 WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'active'`,
		env.mid.UUID(), subID).Scan(&count, &initTxn))
	require.Equal(t, 1, count, "must create exactly one active recurring mandate")
	require.Equal(t, "sale_oct_1", initTxn, "must cite earliest approved charge from billing.payments")
}

// TestRenewFromRecordedChargesChecksBillingPaymentsAndDaySkew verifies A5:
//  1. A decline arriving in a separate batch never transitions an active
//     subscription to past_due or rolls back current_period_ends_at when
//     billing.payments already holds a settled approved charge for that cycle.
//  2. A ±1-day UTC vs merchant-local skew between sub.CurrentPeriodEndsAt and
//     ObservedBill.PeriodEnd still matches premature-future-end rollback when
//     the cycle is genuinely unpaid.
func TestRenewFromRecordedChargesChecksBillingPaymentsAndDaySkew(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	started := time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC)
	due := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	nextEnd := time.Date(2027, 1, 9, 0, 0, 0, 0, time.UTC)

	t.Run("recorded_approved_payment_in_db_blocks_stale_decline_batch", func(t *testing.T) {
		env := setupOrderTestEnv(t, "renew_db_paid", now)
		_, _, subID := env.seedSub(t, "nmi_a5_paid", "active", started, due, nextEnd)
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), "nmi_subscription:nmi_a5_paid", observed.Terms{
				SubscriptionID: subID, PriceID: env.priceID, Amount: 10_000_000, Currency: "USD",
				FromDue: due, Hours: 720,
			}, now)
		}))
		lc := newTestLifecycle(env.database, now)
		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
			if err != nil {
				return err
			}
			// Batch 1: approved renewal settles in billing.payments.
			approved := []RemoteTransaction{{
				TransactionID: "tx_a5_ok", SubscriptionID: "nmi_a5_paid",
				Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD",
				OccurredAt: due.Add(2 * time.Hour),
			}}
			if _, err := BackfillSubscriptionPayments(ctx, env.database, sub, approved, now, HistoryLookback); err != nil {
				return err
			}
			// Batch 2: only an earlier decline arrives (empty approved list in memory),
			// carrying an ObservedBill for the same cycle.
			declined := []RemoteTransaction{{
				TransactionID: "tx_a5_dec", SubscriptionID: "nmi_a5_paid",
				Type: TransactionTypeDecline, Success: false, AmountCents: 1000, Currency: "USD",
				OccurredAt: due.Add(time.Hour), DeclineCode: "200", DeclineReason: "Declined",
				ObservedBill: &observed.Bill{
					SourceKind:  observed.SourceCycle,
					PeriodStart: due,
					PeriodEnd:   nextEnd,
				},
			}}
			if _, err := BackfillSubscriptionPayments(ctx, env.database, sub, declined, now, HistoryLookback); err != nil {
				return err
			}
			if err := RecordScheduleAttempts(payments.ObservedVia(ctx, "pull"), env.database.Gen(ctx), sub, declined); err != nil {
				return err
			}
			_, err = lc.ReprojectAndSync(ctx, env.database, subID, now, subscriptions.ReprojectOptions{})
			return err
		}))

		var status string
		var endAt time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT status, current_period_ends_at FROM `+env.schema+`.subscriptions WHERE id = $1`,
			subID).Scan(&status, &endAt))
		require.Equal(t, "active", status, "already-paid cycle in billing.payments must stay active")
		require.True(t, endAt.Equal(nextEnd), "current_period_ends_at must not roll back")
	})

	t.Run("one_day_utc_skew_on_unpaid_premature_end_triggers_past_due", func(t *testing.T) {
		env := setupOrderTestEnv(t, "renew_skew", now)
		// Sub has CurrentPeriodStartsAt = prior period start, CurrentPeriodEndsAt skewed +1 day from ObservedBill.PeriodEnd (nextEnd).
		skewedEnd := nextEnd.Add(24 * time.Hour)
		_, _, subID := env.seedSub(t, "nmi_a5_skew", "active", started, due.Add(-30*24*time.Hour), skewedEnd)
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), "nmi_subscription:nmi_a5_skew", observed.Terms{
				SubscriptionID: subID, PriceID: env.priceID, Amount: 10_000_000, Currency: "USD",
				FromDue: due, Hours: 720,
			}, now)
		}))
		lc := newTestLifecycle(env.database, now)
		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
			if err != nil {
				return err
			}
			declined := []RemoteTransaction{{
				TransactionID: "tx_a5_skew_dec", SubscriptionID: "nmi_a5_skew",
				Type: TransactionTypeDecline, Success: false, AmountCents: 1000, Currency: "USD",
				OccurredAt: due.Add(time.Hour), DeclineCode: "200", DeclineReason: "Declined",
				ObservedBill: &observed.Bill{
					SourceKind:  observed.SourceCycle,
					PeriodStart: due,
					PeriodEnd:   nextEnd,
				},
			}}
			if _, err := BackfillSubscriptionPayments(ctx, env.database, sub, declined, now, HistoryLookback); err != nil {
				return err
			}
			if err := RecordScheduleAttempts(payments.ObservedVia(ctx, "pull"), env.database.Gen(ctx), sub, declined); err != nil {
				return err
			}
			_, err = lc.ReprojectAndSync(ctx, env.database, subID, now, subscriptions.ReprojectOptions{})
			return err
		}))

		var status string
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT status FROM `+env.schema+`.subscriptions WHERE id = $1`,
			subID).Scan(&status))
		require.Equal(t, "past_due", status, "±1-day UTC skew on unpaid premature future end must enter dunning")
	})
}

// TestOrderPermutationTermsAndCycleAttribution verifies that:
//  1. AcceptReadSchedule / AcceptTerms with T1 (Apr 1, $10) -> T2 (May 1, $20)
//     and T2 -> T1 converge to identical sorted ListSubscriptionTerms timelines,
//     content-addressed terms_source keys, and billing.invoices rows.
//  2. ScheduleBill attributes R1 (Jan 1) -> R2 (Feb 1) and R2 (Feb 1) -> R1 (Jan 1)
//     (even after CurrentPeriodEndsAt has advanced) to identical cycle invoices.
//  3. unpricedRenewal derives identical period bounds regardless of arrival order
//     and mutable CurrentPeriodEndsAt.
func TestOrderPermutationTermsAndCycleAttribution(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("terms_timeline_and_source_key_order_independent", func(t *testing.T) {
		apr1 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
		may1 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
		jun1 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		started := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

		type termsRow struct {
			source        string
			amount        int64
			currency      string
			cadenceHours  int32
			cadenceMonths int32
			fromDue       string
			toDue         string
		}
		type invRow struct {
			sourceKind string
			sourceKey  string
			total      int64
			start      string
			end        string
			due        string
		}
		type outcome struct {
			subTermsSource string
			subTermsAmount int64
			subTermsDue    string
			versions       []termsRow
			invoices       []invRow
		}

		runOrder := func(newestFirst bool) outcome {
			env := setupOrderTestEnv(t, "perm_terms", now)
			_, _, subID := env.seedSub(t, "nmi_terms_1", "active", started, started, apr1)
			writer := &PGLocalWriter{DB: env.database, Now: func() time.Time { return now }}

			accept := func(from time.Time, amountCents int64) {
				require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
					sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
					if err != nil {
						return err
					}
					due := from
					return writer.AcceptReadSchedule(ctx, sub, &RemoteSubscription{
						RailSubscriptionID: "nmi_terms_1",
						Status:             SubscriptionStatusActive,
						AmountCents:        amountCents,
						Currency:           "USD",
						IntervalMonths:     1,
						NextBillingAt:      &due,
					})
				}))
			}

			billReceipt := func(txnID string, amount int64, at, next time.Time) {
				require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					txdb := env.database.NewWithPgxTx(tx)
					sub, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subID)
					if err != nil {
						return err
					}
					bill, err := observed.ScheduleBill(ctx, txdb, sub, observed.ScheduleReceipt{
						TransactionID: txnID,
						Amount:        amount,
						Currency:      "USD",
						OccurredAt:    at,
						NextBillingAt: next,
						Approved:      true,
					})
					if err != nil {
						return err
					}
					bill.Settled, bill.SettlementSource = true, "cash"
					bill.Payment = &gen.BillingPayment{
						CustomerID: sub.CustomerID, SubscriptionID: &sub.ID, PspID: &sub.PspID,
						Rail: new(string(models.RailNMI)), TransactionID: txnID, Amount: amount,
						Currency: "USD", OccurredAt: at, CreatedAt: now,
					}
					_, err = observed.Record(ctx, txdb, bill, now)
					return err
				}))
			}

			if newestFirst {
				accept(may1, 2000)
				accept(apr1, 1000)
				// Advance CurrentPeriodEndsAt to jun1 before billing earlier apr1 receipt.
				_, err := env.database.DataPool().Exec(t.Context(),
					`UPDATE `+env.schema+`.subscriptions SET current_period_starts_at = $2, current_period_ends_at = $3 WHERE id = $1`,
					subID, may1, jun1)
				require.NoError(t, err)
				billReceipt("txn_may1", 20_000_000, may1.Add(2*time.Hour), jun1)
				billReceipt("txn_apr1", 10_000_000, apr1.Add(2*time.Hour), may1)
			} else {
				accept(apr1, 1000)
				accept(may1, 2000)
				billReceipt("txn_apr1", 10_000_000, apr1.Add(2*time.Hour), may1)
				billReceipt("txn_may1", 20_000_000, may1.Add(2*time.Hour), jun1)
			}

			var out outcome
			var subDue time.Time
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT terms_source, terms_amount, terms_due_at FROM `+env.schema+`.subscriptions WHERE id = $1`,
				subID).Scan(&out.subTermsSource, &out.subTermsAmount, &subDue))
			out.subTermsDue = subDue.UTC().Format(time.RFC3339)

			require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
				vers, err := env.database.Gen(ctx).ListSubscriptionTerms(ctx, gen.ListSubscriptionTermsParams{
					MerchantID: env.mid.UUID(), SubscriptionIds: []uuid.UUID{subID},
				})
				if err != nil {
					return err
				}
				for _, v := range vers {
					toStr := ""
					if v.ToDueAt != nil {
						toStr = v.ToDueAt.UTC().Format(time.RFC3339)
					}
					out.versions = append(out.versions, termsRow{
						source:        v.Source,
						amount:        v.Amount,
						currency:      v.Currency,
						cadenceHours:  v.CadenceHours,
						cadenceMonths: v.CadenceMonths,
						fromDue:       v.FromDueAt.UTC().Format(time.RFC3339),
						toDue:         toStr,
					})
				}
				return nil
			}))

			rows, err := env.database.DataPool().Query(t.Context(),
				`SELECT source_kind, source_key, total, period_starts_at, period_ends_at, due_at
				 FROM `+env.schema+`.invoices
				 WHERE merchant_id = $1 AND subscription_id = $2
				 ORDER BY period_starts_at ASC`,
				env.mid.UUID(), subID)
			require.NoError(t, err)
			defer rows.Close()
			for rows.Next() {
				var r invRow
				var st, en, d time.Time
				require.NoError(t, rows.Scan(&r.sourceKind, &r.sourceKey, &r.total, &st, &en, &d))
				// Strip the per-run random subscription UUID prefix from source_key to compare version hash + due.
				if len(r.sourceKey) > 37 {
					r.sourceKey = r.sourceKey[37:]
				}
				r.start = st.UTC().Format(time.RFC3339)
				r.end = en.UTC().Format(time.RFC3339)
				r.due = d.UTC().Format(time.RFC3339)
				out.invoices = append(out.invoices, r)
			}
			require.NoError(t, rows.Err())
			return out
		}

		orderA := runOrder(false)
		orderB := runOrder(true)
		require.Len(t, orderA.versions, 2, "must retain both T1 and T2 terms versions")
		require.Len(t, orderA.invoices, 2, "must create both Apr 1 and May 1 cycle invoices")
		require.Equal(t, orderA, orderB, "T1->T2 and T2->T1 must converge to identical terms, source keys, and invoices")
	})

	t.Run("single_version_newest_to_oldest_receipts_and_advanced_period", func(t *testing.T) {
		jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		mar1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		apr1 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

		type invSnap struct {
			txn   string
			start string
			end   string
		}

		runOrder := func(newestFirst bool) []invSnap {
			env := setupOrderTestEnv(t, "perm_cycle", now)
			_, _, subID := env.seedSub(t, "nmi_cyc_1", "active", jan1.AddDate(0, -1, 0), jan1.AddDate(0, -1, 0), jan1)
			require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), "nmi_subscription:nmi_cyc_1:2026-01-01", observed.Terms{
					SubscriptionID: subID, PriceID: env.priceID, Amount: 10_000_000, Currency: "USD",
					FromDue: jan1, Months: 1,
				}, now)
			}))

			bill := func(txn string, at time.Time) {
				require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					txdb := env.database.NewWithPgxTx(tx)
					sub, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subID)
					if err != nil {
						return err
					}
					b, err := observed.ScheduleBill(ctx, txdb, sub, observed.ScheduleReceipt{
						TransactionID: txn, Amount: 10_000_000, Currency: "USD",
						OccurredAt: at, Approved: true,
					})
					if err != nil {
						return err
					}
					b.Settled, b.SettlementSource = true, "cash"
					b.Payment = &gen.BillingPayment{
						CustomerID: sub.CustomerID, SubscriptionID: &sub.ID, PspID: &sub.PspID,
						Rail: new(string(models.RailNMI)), TransactionID: txn, Amount: 10_000_000,
						Currency: "USD", OccurredAt: at, CreatedAt: now,
					}
					_, err = observed.Record(ctx, txdb, b, now)
					return err
				}))
			}

			if newestFirst {
				// CurrentPeriodEndsAt already moved past both receipts to Apr 1.
				_, err := env.database.DataPool().Exec(t.Context(),
					`UPDATE `+env.schema+`.subscriptions SET current_period_starts_at = $2, current_period_ends_at = $3 WHERE id = $1`,
					subID, mar1, apr1)
				require.NoError(t, err)
				bill("txn_r2", feb1.Add(time.Hour))
				bill("txn_r1", jan1.Add(time.Hour))
			} else {
				bill("txn_r1", jan1.Add(time.Hour))
				bill("txn_r2", feb1.Add(time.Hour))
			}

			rows, err := env.database.DataPool().Query(t.Context(),
				`SELECT p.transaction_id, i.period_starts_at, i.period_ends_at
				 FROM `+env.schema+`.invoices i
				 JOIN `+env.schema+`.payments p ON p.merchant_id = i.merchant_id AND p.invoice_id = i.id
				 WHERE i.merchant_id = $1 AND i.subscription_id = $2
				 ORDER BY i.period_starts_at ASC`,
				env.mid.UUID(), subID)
			require.NoError(t, err)
			defer rows.Close()
			var out []invSnap
			for rows.Next() {
				var s invSnap
				var st, en time.Time
				require.NoError(t, rows.Scan(&s.txn, &st, &en))
				s.start, s.end = st.UTC().Format(time.RFC3339), en.UTC().Format(time.RFC3339)
				out = append(out, s)
			}
			require.NoError(t, rows.Err())
			return out
		}

		orderA := runOrder(false)
		orderB := runOrder(true)
		require.Equal(t, []invSnap{
			{txn: "txn_r1", start: jan1.Format(time.RFC3339), end: feb1.Format(time.RFC3339)},
			{txn: "txn_r2", start: feb1.Format(time.RFC3339), end: mar1.Format(time.RFC3339)},
		}, orderA)
		require.Equal(t, orderA, orderB, "R1->R2 and R2->R1 must land on identical cycle boundaries")
	})

	t.Run("unpriced_renewal_order_independent", func(t *testing.T) {
		r1At := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
		r1Next := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
		r2At := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
		r2Next := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

		type unpricedSnap struct {
			key   string
			start string
			end   string
		}

		runOrder := func(newestFirst bool) []unpricedSnap {
			env := setupOrderTestEnv(t, "perm_unpriced", now)
			_, _, subID := env.seedSub(t, "nmi_unp_1", "active", r1At.AddDate(0, -1, 0), r1At.AddDate(0, -1, 0), r1At.Truncate(24*time.Hour))
			_, err := env.database.DataPool().Exec(t.Context(),
				`UPDATE `+env.schema+`.subscriptions SET price_id = NULL WHERE id = $1`, subID)
			require.NoError(t, err)

			bill := func(txn string, at, next time.Time) {
				require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					txdb := env.database.NewWithPgxTx(tx)
					sub, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subID)
					if err != nil {
						return err
					}
					b, err := observed.ScheduleBill(ctx, txdb, sub, observed.ScheduleReceipt{
						TransactionID: txn, Amount: 10_000_000, Currency: "USD",
						OccurredAt: at, NextBillingAt: next, Approved: true,
					})
					if err != nil {
						return err
					}
					b.Settled, b.SettlementSource = true, "cash"
					b.Payment = &gen.BillingPayment{
						CustomerID: sub.CustomerID, SubscriptionID: &sub.ID, PspID: &sub.PspID,
						Rail: new(string(models.RailNMI)), TransactionID: txn, Amount: 10_000_000,
						Currency: "USD", OccurredAt: at, CreatedAt: now,
					}
					if _, err := observed.Record(ctx, txdb, b, now); err != nil {
						return err
					}
					_, err = tx.Exec(ctx, `UPDATE `+env.schema+`.subscriptions SET current_period_ends_at = GREATEST(COALESCE(current_period_ends_at, $2), $2) WHERE id = $1`, subID, next)
					return err
				}))
			}

			if newestFirst {
				bill("unp_2", r2At, r2Next)
				bill("unp_1", r1At, r1Next)
			} else {
				bill("unp_1", r1At, r1Next)
				bill("unp_2", r2At, r2Next)
			}

			rows, err := env.database.DataPool().Query(t.Context(),
				`SELECT source_key, period_starts_at, period_ends_at
				 FROM `+env.schema+`.invoices
				 WHERE merchant_id = $1 AND subscription_id = $2
				 ORDER BY source_key ASC`,
				env.mid.UUID(), subID)
			require.NoError(t, err)
			defer rows.Close()
			var out []unpricedSnap
			for rows.Next() {
				var s unpricedSnap
				var st, en time.Time
				require.NoError(t, rows.Scan(&s.key, &st, &en))
				s.start, s.end = st.UTC().Format(time.RFC3339), en.UTC().Format(time.RFC3339)
				out = append(out, s)
			}
			require.NoError(t, rows.Err())
			return out
		}

		orderA := runOrder(false)
		orderB := runOrder(true)
		require.Equal(t, orderA, orderB, "unpricedRenewal must produce identical period bounds in either arrival order")
	})
}

// TestHotWindowHistoryCursorGuards verifies that settleHotWindowSubscriptions:
//  1. Never emits irreversible TransitionCancel (CertaintyResumeCutoff) when
//     approved == nil unless HistoryCursor has actually scanned past
//     now - ResumeCutoff (6 months), keeping a live subscriber whose last
//     payment was 65 days ago in past_due (TransitionResume) instead.
//  2. Never assumes a quarterly/annual subscription is paid (TransitionFirstPeriod)
//     while approved == nil && declined == nil unless HistoryCursor covers cycleStart.
func TestHotWindowHistoryCursorGuards(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	env := setupOrderTestEnv(t, "hotwin_guards", now)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	v := &Verifier{
		DB:    env.database,
		Clock: clockwork.NewFakeClockAt(now),
		Log:   logger,
	}
	v.init()

	// Seed a quarterly price (3 months) alongside the monthly price.
	quarterlyPriceID := uuid.New()
	_, err := env.database.DataPool().Exec(t.Context(),
		`INSERT INTO `+env.schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_months, provider_access_default, created_at, updated_at)
		 VALUES ($1, $2, 'quarterly', 1, 0, 'pro_quarterly_v1', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 30000000, 'USD', 3, true, $4, $4)`,
		env.mid.UUID(), quarterlyPriceID, env.prodID, now, env.pspID)
	require.NoError(t, err)

	seedDeferred := func(railSubID string, priceID uuid.UUID, started time.Time) uuid.UUID {
		custID := uuid.New()
		subID := uuid.New()
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO `+env.schema+`.customers (merchant_id, id) VALUES ($1, $2)`, env.mid.UUID(), custID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx,
				`INSERT INTO `+env.schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
				 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, $7, 'active', $8, $9, true)`,
				env.mid.UUID(), subID, custID, env.prodID, priceID, env.pspID, railSubID, started, now)
			return err
		}))
		return subID
	}

	// Sub A: started 1 year ago, last approved payment was 65 days ago (unseen by
	// 35d/60d hot window), recent decline 2 days ago. Must NOT permanently cancel!
	sub65d := seedDeferred("nmi_65d_live", env.priceID, now.AddDate(-1, 0, 0))
	// Sub B: quarterly cycleStart = now - 75d, nextDue = now + 15d, no charges yet.
	subQuarterly := seedDeferred("nmi_qtr_live", quarterlyPriceID, now.AddDate(-1, 0, 0))
	// Sub C: started 1 year ago, truly zero payments for >6 months, decline 2 days ago;
	// settled only after HistoryCursor passes now - 6 months.
	subOldUnpaid := seedDeferred("nmi_old_unpaid", env.priceID, now.AddDate(-1, 0, 0))

	require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := env.database.NewWithPgxTx(tx)
		if err := observed.AcceptTerms(ctx, txdb, "nmi_subscription:nmi_65d_live", observed.Terms{
			SubscriptionID: sub65d, PriceID: env.priceID, Amount: 10_000_000, Currency: "USD",
			FromDue: now.Add(-2 * 24 * time.Hour), Hours: 720,
		}, now); err != nil {
			return err
		}
		if err := observed.AcceptTerms(ctx, txdb, "nmi_subscription:nmi_qtr_live", observed.Terms{
			SubscriptionID: subQuarterly, PriceID: quarterlyPriceID, Amount: 30_000_000, Currency: "USD",
			FromDue: now.Add(15 * 24 * time.Hour), Months: 3,
		}, now); err != nil {
			return err
		}
		return observed.AcceptTerms(ctx, txdb, "nmi_subscription:nmi_old_unpaid", observed.Terms{
			SubscriptionID: subOldUnpaid, PriceID: env.priceID, Amount: 10_000_000, Currency: "USD",
			FromDue: now.Add(-2 * 24 * time.Hour), Hours: 720,
		}, now)
	}))

	// Record hot-window decline for sub65d (approved payment 65d ago not yet scanned).
	require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
		sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, sub65d)
		if err != nil {
			return err
		}
		return RecordScheduleAttempts(payments.ObservedVia(ctx, "pull"), env.database.Gen(ctx), sub, []RemoteTransaction{{
			TransactionID: "decl_65d_1", SubscriptionID: "nmi_65d_live",
			Type: TransactionTypeSale, Success: false, AmountCents: 1000, Currency: "USD",
			OccurredAt: now.Add(-2 * 24 * time.Hour), DeclineCode: "200", DeclineReason: "Declined",
		}})
	}))

	// Park subOldUnpaid temporarily so Step 1 only settles sub65d and subQuarterly at cursor = now - 60d.
	_, err = env.database.DataPool().Exec(t.Context(),
		`INSERT INTO `+env.schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at, attempts, last_read_at)
		 VALUES ($1, $2, $3, ARRAY['unverified'], $4, 1, $5)`,
		env.mid.UUID(), subOldUnpaid, env.pspID, now.Add(time.Hour), now)
	require.NoError(t, err)

	// Step 1: HistoryCursor only at now - 60d (covers neither 6-month ResumeCutoff nor 75d quarterly cycleStart).
	require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
		if err := env.database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: env.mid.UUID(), PspID: env.pspID, EventDomain: HistoryCursor, WatermarkAt: now.Add(-60 * 24 * time.Hour),
		}); err != nil {
			return err
		}
		_, _, err := v.settleHotWindowSubscriptions(ctx, env.mid, env.pspID, now)
		return err
	}))

	var status65d string
	var endReason65d *string
	require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
		`SELECT status, end_reason FROM `+env.schema+`.subscriptions WHERE id = $1`, sub65d).Scan(&status65d, &endReason65d))
	require.Equal(t, "past_due", status65d, "65-day-old unpaid hot-window subscriber must enter dunning, never permanently cancel")
	require.Nil(t, endReason65d)

	var statusQtr string
	var endQtr *time.Time
	require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
		`SELECT status, current_period_ends_at FROM `+env.schema+`.subscriptions WHERE id = $1`, subQuarterly).Scan(&statusQtr, &endQtr))
	require.Equal(t, "active", statusQtr)
	require.Nil(t, endQtr, "quarterly sub whose cycleStart precedes HistoryCursor must not be assumed paid")

	// Step 2: Advance HistoryCursor past both quarterly cycleStart (~75d) and ResumeCutoff (6 months -> 7 months),
	// unpark subQuarterly and subOldUnpaid, and record decline for subOldUnpaid.
	require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
		sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subOldUnpaid)
		if err != nil {
			return err
		}
		return RecordScheduleAttempts(payments.ObservedVia(ctx, "pull"), env.database.Gen(ctx), sub, []RemoteTransaction{{
			TransactionID: "decl_old_1", SubscriptionID: "nmi_old_unpaid",
			Type: TransactionTypeSale, Success: false, AmountCents: 1000, Currency: "USD",
			OccurredAt: now.Add(-2 * 24 * time.Hour), DeclineCode: "200", DeclineReason: "Declined",
		}})
	}))
	_, err = env.database.DataPool().Exec(t.Context(),
		`DELETE FROM `+env.schema+`.psp_reads WHERE merchant_id = $1 AND subscription_id = ANY($2::uuid[])`,
		env.mid.UUID(), []uuid.UUID{subQuarterly, subOldUnpaid})
	require.NoError(t, err)

	require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
		if err := env.database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: env.mid.UUID(), PspID: env.pspID, EventDomain: HistoryCursor, WatermarkAt: now.AddDate(0, -7, 0),
		}); err != nil {
			return err
		}
		_, _, err := v.settleHotWindowSubscriptions(ctx, env.mid, env.pspID, now)
		return err
	}))

	require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
		`SELECT status, current_period_ends_at FROM `+env.schema+`.subscriptions WHERE id = $1`, subQuarterly).Scan(&statusQtr, &endQtr))
	require.Equal(t, "active", statusQtr)
	require.NotNil(t, endQtr, "quarterly sub settles once HistoryCursor covers its cycleStart")
	require.True(t, endQtr.Equal(now.Add(15*24*time.Hour)))

	var statusOld string
	var endReasonOld *string
	require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
		`SELECT status, end_reason FROM `+env.schema+`.subscriptions WHERE id = $1`, subOldUnpaid).Scan(&statusOld, &endReasonOld))
	require.Equal(t, "ended", statusOld, "unpaid subscriber with HistoryCursor past 6-month ResumeCutoff cancels cleanly")
	require.NotNil(t, endReasonOld)
	require.Equal(t, string(models.EndReasonUnpaidCutoff), *endReasonOld)
}
