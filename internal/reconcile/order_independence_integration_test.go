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
		_, err := tx.Exec(ctx,
			`INSERT INTO `+e.schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, payment_method_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, access_duration_hours_snapshot, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi_schedule', true, $8, $9, 720, $10, $11, $12, $13)`,
			e.mid.UUID(), subID, custID, e.prodID, e.priceID, pmID, e.pspID, railSubID, status, started, periodStart, periodEnd, e.now)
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
				return RenewFromRecordedCharges(ctx, env.database, lc, sub.ID, txns, now)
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
				return RenewFromRecordedCharges(ctx, env.database, lc, sub.ID, txns, now)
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
				CancelKind:         string(lifecycle.CancelUser),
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
