//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	ccbillrail "github.com/open-rails/openrails/internal/rails/ccbill"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

// Movements have no route: the scenarios read them as the reports derive
// them from the MRR log (mrrDerived).

type mrrMove struct {
	Currency, Kind, Cause string
	Delta, Before, After  int64
	Logo, CustomerLogo    int
	Voluntary             *bool
	OccurredAt            time.Time
	Scheduled             bool
	Lines                 int
}

// mrrMoves are the customer's MRR movements, oldest first, the scheduled
// ones still ahead included.
func mrrMoves(t *testing.T, w *world, client *openrails.Client, customer billing.CustomerID) []mrrMove {
	t.Helper()
	rows := mrrDerived(t, w, client.MerchantID().UUID(), settledBy(t, w), `SELECT m.currency, m.kind, m.cause, m.delta, m.mrr_before, m.mrr_after, m.logo_delta,
		m.customer_logo_delta, m.voluntary, m.occurred_at, m.scheduled, (SELECT count(*) FROM mrr_ln l WHERE l.movement_id = m.id)
		FROM mrr_mv m WHERE m.customer_id = $2 ORDER BY m.occurred_at, m.id`, customer.UUID())
	defer rows.Close()
	var out []mrrMove
	for rows.Next() {
		var m mrrMove
		require.NoError(t, rows.Scan(&m.Currency, &m.Kind, &m.Cause, &m.Delta, &m.Before, &m.After, &m.Logo, &m.CustomerLogo, &m.Voluntary, &m.OccurredAt, &m.Scheduled, &m.Lines))
		out = append(out, m)
	}
	require.NoError(t, rows.Err())
	return out
}

// mrrMovesBy are the customer's movements dated at or before at.
func mrrMovesBy(t *testing.T, w *world, client *openrails.Client, customer billing.CustomerID, at time.Time) []mrrMove {
	t.Helper()
	var out []mrrMove
	for _, m := range mrrMoves(t, w, client, customer) {
		if !m.OccurredAt.After(at) {
			out = append(out, m)
		}
	}
	return out
}

// mrrKinds is each movement's currency, kind and change.
func mrrKinds(moves []mrrMove) []string {
	out := make([]string, len(moves))
	for i, m := range moves {
		out[i] = mrrKind(m.Currency, m.Kind, m.Delta)
	}
	return out
}

func mrrKind(currency, kind string, delta int64) string {
	return currency + " " + kind + " " + strconv.FormatInt(delta, 10)
}

// settledBy is an instant every write so far is dated by: the world's clock,
// or the database's (read here) for an import or a raw write that dates itself.
func settledBy(t *testing.T, w *world) time.Time {
	t.Helper()
	var at time.Time
	require.NoError(t, w.pool.QueryRow(t.Context(), `SELECT clock_timestamp()`).Scan(&at))
	if now := time.Now(); now.After(at) {
		at = now
	}
	if now := w.clock.Now(); now.After(at) {
		at = now
	}
	return at
}

// mrrKindCounts counts the merchant's movements in currency dated by at, by
// kind, and the voluntary and chargeback churn apart: each movement once.
func mrrKindCounts(t *testing.T, w *world, client *openrails.Client, currency string, at time.Time) map[string]int64 {
	t.Helper()
	rows := mrrDerived(t, w, client.MerchantID().UUID(), settledBy(t, w), `SELECT x.k, count(*) FROM mrr_mv m
		CROSS JOIN LATERAL (SELECT m.kind UNION ALL SELECT 'churn_voluntary' WHERE m.voluntary
		                    UNION ALL SELECT 'churn_chargeback' WHERE m.kind = 'churn' AND m.cause = 'chargeback') x(k)
		WHERE m.currency = $2 AND m.occurred_at <= $3 GROUP BY x.k`, currency, at)
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var kind string
		var n int64
		require.NoError(t, rows.Scan(&kind, &n))
		out[kind] = n
	}
	require.NoError(t, rows.Err())
	return out
}

// mrrTotals is the merchant's MRR in currency at at, its customers with any
// and the subscriptions adding it, from the movements and their lines.
func mrrTotals(t *testing.T, w *world, client *openrails.Client, currency string, at time.Time) [3]int64 {
	t.Helper()
	var out [3]int64
	rows := mrrDerived(t, w, client.MerchantID().UUID(), settledBy(t, w), `SELECT COALESCE(sum(m.delta), 0)::bigint, COALESCE(sum(m.logo_delta), 0)::bigint,
		(SELECT COALESCE(sum(l.subscriber_delta), 0)::bigint FROM mrr_ln l WHERE l.currency = $2 AND l.occurred_at <= $3)
		FROM mrr_mv m WHERE m.currency = $2 AND m.occurred_at <= $3`, currency, at)
	defer rows.Close()
	require.True(t, rows.Next())
	require.NoError(t, rows.Scan(&out[0], &out[1], &out[2]))
	return out
}

// mrrOf is the subscription's MRR as the merchant routes serve it.
func mrrOf(t *testing.T, client *openrails.Client, id billing.SubscriptionID) billing.SubscriptionMRR {
	t.Helper()
	sub, err := client.Subscriptions().Get(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, sub.MRR, "a subscription with a price has MRR state")
	return *sub.MRR
}

// mrrPlan is a product of its own, sold at price.
func mrrPlan(t *testing.T, client *openrails.Client, key string, price billing.CreatePriceParams) billing.PriceID {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{key + ":paid"}})
	require.NoError(t, err)
	price.ProductID, price.Key = product.ID, key
	created, err := invoke[*billing.Price](t.Context(), client, "CreatePrice", price)
	require.NoError(t, err)
	return created.ID
}

// buyMRRPlan is alice buying price with a new card; it answers her
// subscription.
func buyMRRPlan(t *testing.T, a *authorityWorld, provider *providerLedger, price billing.PriceID, total int64, key string) *billing.Subscription {
	t.Helper()
	token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(decUSD(total)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: token}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status, string(raw))
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	return sub
}

// customerCancel is alice canceling sub at the end of its period.
func customerCancel(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.String()+"/cancel", a.aliceToken, map[string]any{})
	require.Equal(t, http.StatusOK, status, string(raw))
}

// ccbillBook is n CCBill members on price, one customer each, as a host's
// book: each awaits CCBill's read. from keeps their ids apart from another
// book's.
func ccbillBook(price billing.PriceID, asOf time.Time, from, n int) billing.DeclaredBilling {
	book := billing.DeclaredBilling{AsOf: asOf, DefaultPSP: billing.PSPRef{Key: "ccbill"}}
	for i := from; i < from+n; i++ {
		customer := billing.CustomerID(uuid.New())
		// No issuer's range starts with 9: no id reads as a card number.
		ref := fmt.Sprintf("9%017d", i)
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: customer})
		book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "ccbill-" + ref, Customer: customer, Price: price, Rail: "ccbill", RailSubscriptionID: ref})
	}
	return book
}

// ghostCCBillMembership writes the customer a CCBill membership, its MRR
// history written as a read of its provider writes it, that a legacy book left behind
// without its access: no grant came of it, so a prune may remove it (a
// subscription that granted access is surfaced, never pruned). It is
// canceled at its paid end.
func ghostCCBillMembership(t *testing.T, w *world, customer billing.CustomerID, psp uuid.UUID, ref string, start, paid, canceled time.Time) {
	t.Helper()
	var product, price uuid.UUID
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT product_id, id FROM "+pgx.Identifier{w.schema, "prices"}.Sanitize()+" WHERE merchant_id = $1",
		w.alpha.MerchantID().UUID()).Scan(&product, &price))
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)
	require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), w.alpha.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2) ON CONFLICT DO NOTHING", w.alpha.MerchantID().UUID(), customer.UUID()); err != nil {
			return err
		}
		var id uuid.UUID
		if err := tx.QueryRow(ctx, "INSERT INTO billing.subscriptions (merchant_id, customer_id, product_id, price_id, status, rail, collection_policy, card_subscription, rail_subscription_id, psp_id,"+
			" started_at, current_period_starts_at, current_period_ends_at, canceled_at, ended_at, end_reason, created_at, updated_at)"+
			" VALUES ($1, $2, $3, $4, 'ended', 'ccbill', 'provider', false, $5, $6, $7, $7, $8, $9, $8, 'user', $10, $10) RETURNING id",
			w.alpha.MerchantID().UUID(), customer.UUID(), product, price, ref, psp, start, paid, canceled, w.clock.Now()).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO billing.subscription_items (merchant_id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at)"+
			" VALUES ($1, $2, $3, $4, $5, true, NULL, $6, $6)",
			w.alpha.MerchantID().UUID(), id, customer.UUID(), product, price, start); err != nil {
			return err
		}
		q := gen.New(tx)
		return mrrhistory.RebuildSubscriptionsMRR(ctx, q, w.alpha.MerchantID().UUID(), []uuid.UUID{id}, w.clock.Now())
	}))
}

// Monthly MRR of the fixture prices. A named cadence divides exactly (720
// hours by one, 8760 by twelve), a week counts 52 over 12, and any other
// window 730.485 hours a month: 10.00 a day is 304.36875.
const (
	dailyTenMRR    = 304_368_750
	dailyFiveMRR   = 152_184_375
	dailyTwentyMRR = 608_737_500
	// 7.00 a week, rounded once.
	weeklyMRR = 30_333_333
	// The CCBill fixtures bill 10.00 and 20.00 every 720 hours, monthly.
	ccbillMemberMRR = 10_000_000
	ccbillPlusMRR   = 20_000_000
)

func TestMRR(t *testing.T) {
	t.Run("OR-J42-S01/new-expansion-contraction-churn-reactivation-once-normalised-per-currency", func(t *testing.T) {
		a, provider := newPaymentWorld(t)
		alice := customerOf(a.alice)
		daily := mrrPlan(t, a.alpha, "mrr-daily", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		annual := mrrPlan(t, a.alpha, "mrr-annual", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(120_000_000), BillingIntervalHours: ptr(8760), AccessDurationHours: ptr(8760)}})
		quarterly := mrrPlan(t, a.alpha, "mrr-quarterly", billing.CreatePriceParams{Currency: "EUR", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decIn(30_000_000, "EUR"), BillingIntervalMonths: ptr(3)}})
		weekly := mrrPlan(t, a.alpha, "mrr-weekly", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(7_000_000), BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})

		// A day's price counts 730.485 hours a month.
		first := buyMRRPlan(t, a, provider, daily, 10_000_000, "mrr-daily")
		same(t, billing.SubscriptionMRR{Amount: decUSD(dailyTenMRR), Currency: "USD"}, mrrOf(t, a.alpha, first.ID))
		// A yearly price, 8760 hours, counts a twelfth.
		yearly := buyMRRPlan(t, a, provider, annual, 120_000_000, "mrr-annual")
		same(t, billing.SubscriptionMRR{Amount: decUSD(10_000_000), Currency: "USD"}, mrrOf(t, a.alpha, yearly.ID))
		// The merchant ends the year now: the customer keeps MRR, less.
		_, err := a.alpha.Subscriptions().Cancel(t.Context(), yearly.ID, billing.CancelSubscriptionParams{Reason: "Merchant ends the yearly plan", RevokeAccess: true})
		require.NoError(t, err)
		same(t, billing.SubscriptionMRR{Amount: decUSD(0), Currency: "USD"}, mrrOf(t, a.alpha, yearly.ID))
		// And then the day plan: none left.
		_, err = a.alpha.Subscriptions().Cancel(t.Context(), first.ID, billing.CancelSubscriptionParams{Reason: "Merchant ends the day plan", RevokeAccess: true})
		require.NoError(t, err)
		// Buying again is coming back.
		again := buyMRRPlan(t, a, provider, daily, 10_000_000, "mrr-daily-again")
		require.NotEqual(t, first.ID, again.ID)
		// A quarter of calendar months counts a third, in its own currency.
		euro := buyMRRPlan(t, a, provider, quarterly, 30_000_000, "mrr-quarterly")
		same(t, billing.SubscriptionMRR{Amount: decIn(10_000_000, "EUR"), Currency: "EUR"}, mrrOf(t, a.alpha, euro.ID))
		// A week counts 52 of them over 12 months.
		week := buyMRRPlan(t, a, provider, weekly, 7_000_000, "mrr-weekly")
		same(t, billing.SubscriptionMRR{Amount: decUSD(weeklyMRR), Currency: "USD"}, mrrOf(t, a.alpha, week.ID))

		moves := mrrMoves(t, a.world, a.alpha, alice)
		require.Equal(t, []string{
			mrrKind("USD", "new", dailyTenMRR),
			mrrKind("USD", "expansion", 10_000_000),
			mrrKind("USD", "contraction", -10_000_000),
			mrrKind("USD", "churn", -dailyTenMRR),
			mrrKind("USD", "reactivation", dailyTenMRR),
			mrrKind("EUR", "new", 10_000_000),
			mrrKind("USD", "expansion", weeklyMRR),
		}, mrrKinds(moves))
		for i, logo := range []int{1, 0, 0, -1, 1, 1, 0} {
			require.Equal(t, logo, moves[i].Logo, "%s", moves[i].Kind)
			require.Equal(t, 1, moves[i].Lines, "%s: one subscription moved", moves[i].Kind)
		}
		// Customers count once across currencies: the euro plan finds her
		// already counted.
		for i, logo := range []int{1, 0, 0, -1, 1, 0, 0} {
			require.Equal(t, logo, moves[i].CustomerLogo, "%s %s", moves[i].Currency, moves[i].Kind)
		}
		require.Equal(t, []string{"subscribed", "subscribed", "merchant_canceled", "merchant_canceled", "subscribed", "subscribed", "subscribed"},
			[]string{moves[0].Cause, moves[1].Cause, moves[2].Cause, moves[3].Cause, moves[4].Cause, moves[5].Cause, moves[6].Cause})
		require.Equal(t, int64(dailyTenMRR+10_000_000), moves[1].After)
		require.NotNil(t, moves[3].Voluntary)
		require.True(t, *moves[3].Voluntary, "a merchant's cancel is voluntary churn")
		for _, m := range []mrrMove{moves[0], moves[1], moves[2], moves[4], moves[5], moves[6]} {
			require.Nil(t, m.Voluntary, "%s", m.Kind)
		}

		now := a.clock.Now()
		require.Equal(t, [3]int64{dailyTenMRR + weeklyMRR, 1, 2}, mrrTotals(t, a.world, a.alpha, "USD", now))
		require.Equal(t, [3]int64{10_000_000, 1, 1}, mrrTotals(t, a.world, a.alpha, "EUR", now))
		require.Equal(t, map[string]int64{"new": 1, "expansion": 2, "contraction": 1, "churn": 1, "churn_voluntary": 1, "reactivation": 1},
			mrrKindCounts(t, a.world, a.alpha, "USD", now), "each movement is counted once")
		require.Equal(t, map[string]int64{"new": 1}, mrrKindCounts(t, a.world, a.alpha, "EUR", now))
	})

	t.Run("OR-J42-S02/cancel-at-period-end-shows-its-scheduled-churn-a-resume-clears-it", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		end := *sub.CurrentPeriodEndsAt
		customerCancel(t, a, sub.ID)

		mrr := mrrOf(t, a.alpha, sub.ID)
		require.Equal(t, decUSD(dailyTenMRR), mrr.Amount, "a canceled subscription adds its MRR until its end")
		require.NotNil(t, mrr.Scheduled)
		require.Equal(t, billing.ScheduledMRRChurn, mrr.Scheduled.Kind)
		require.Equal(t, decUSD(-dailyTenMRR), mrr.Scheduled.Amount)
		require.True(t, mrr.Scheduled.EffectiveAt.Equal(end), "effective at %s", mrr.Scheduled.EffectiveAt)
		// The scheduled-churn list is the subscriptions scheduled by a date.
		listed, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{ScheduledChangeBefore: end})
		require.NoError(t, err)
		require.Len(t, listed.Items, 1)
		require.Equal(t, sub.ID, listed.Items[0].ID)
		require.NotNil(t, listed.Items[0].MRR)
		require.NotNil(t, listed.Items[0].MRR.Scheduled)
		earlier, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{ScheduledChangeBefore: end.Add(-time.Microsecond)})
		require.NoError(t, err)
		require.Empty(t, earlier.Items)

		resumed, err := invoke[*billing.Subscription](t.Context(), a.alpha, "ResumeSubscription", sub.ID)
		require.NoError(t, err)
		require.NotNil(t, resumed.MRR)
		same(t, billing.SubscriptionMRR{Amount: decUSD(dailyTenMRR), Currency: "USD"}, *resumed.MRR, "a resume clears the scheduled churn")
		cleared, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{ScheduledChangeBefore: end})
		require.NoError(t, err)
		require.Empty(t, cleared.Items)
	})

	t.Run("OR-J42-S03/scheduled-downgrade-is-scheduled-contraction-applied-at-renewal-a-canceled-change-reverses-it", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		alice := customerOf(a.alice)
		_, err := invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", sub.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("membership-level"), TierRank: catalog.Value(2)})
		require.NoError(t, err)
		lower, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "lower-membership", DisplayName: "Lower membership", TierGroup: ptr("membership-level"), TierRank: 1, Entitlements: []string{"membership:lower"}})
		require.NoError(t, err)
		smaller, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: lower.ID, Key: "lower-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)
		due := *sub.CurrentPeriodEndsAt
		downgrade := billing.ChangeSubscriptionParams{PriceID: &smaller.ID, Reason: "Customer asked for the smaller plan"}
		changed, err := invoke[*billing.SubscriptionChange](t.Context(), a.alpha, "ChangeSubscription", "mrr-downgrade", sub.ID, downgrade)
		require.NoError(t, err)
		require.Equal(t, "period_end", changed.Effective)
		mrr := mrrOf(t, a.alpha, sub.ID)
		require.Equal(t, decUSD(dailyTenMRR), mrr.Amount, "a scheduled downgrade moves nothing yet")
		require.NotNil(t, mrr.Scheduled)
		require.Equal(t, billing.ScheduledMRRContraction, mrr.Scheduled.Kind)
		require.Equal(t, decUSD(dailyFiveMRR-dailyTenMRR), mrr.Scheduled.Amount)
		require.True(t, mrr.Scheduled.EffectiveAt.Equal(due), "the renewal it applies at, %s", mrr.Scheduled.EffectiveAt)

		// Changing back to the current plan cancels the change.
		_, err = invoke[*billing.SubscriptionChange](t.Context(), a.alpha, "ChangeSubscription", "mrr-keep", sub.ID, billing.ChangeSubscriptionParams{PriceID: sub.PriceID, Reason: "Customer kept the plan"})
		require.NoError(t, err)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Nil(t, current.ScheduledChange)
		require.NotNil(t, current.MRR)
		require.Nil(t, current.MRR.Scheduled, "a canceled change reverses its contraction")

		_, err = invoke[*billing.SubscriptionChange](t.Context(), a.alpha, "ChangeSubscription", "mrr-downgrade-again", sub.ID, downgrade)
		require.NoError(t, err)
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && *current.PriceID == smaller.ID && current.CurrentPeriodStartsAt.Equal(due)
		}, 20*time.Second, 20*time.Millisecond, "the renewal bills the smaller plan")
		applied := mrrOf(t, a.alpha, sub.ID)
		same(t, billing.SubscriptionMRR{Amount: decUSD(dailyFiveMRR), Currency: "USD"}, applied, "the change applied schedules nothing more")
		moves := mrrMoves(t, a.world, a.alpha, alice)
		require.Equal(t, []string{mrrKind("USD", "new", dailyTenMRR), mrrKind("USD", "contraction", dailyFiveMRR-dailyTenMRR)}, mrrKinds(moves))
		require.Equal(t, "price_change", moves[1].Cause)
		require.Equal(t, 2, moves[1].Lines, "the subscription leaves one product and enters the other")
	})

	t.Run("OR-J42-S04/stripe-cancel-at-period-end-is-scheduled-churn-a-portal-resume-reverses-it", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_basic", "basic")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_basic", Product: "prod_basic", Amount: 900, Interval: "month"})
		tw.mapStripe(t, tw.stripeProduct(t, "basic", "member:basic"), "stripe-basic", "price_basic")
		start := tw.clock.Now().Add(-24 * time.Hour)
		customer := tw.stripe.AddCustomer(tw.alice.Email, "Alice", nil)
		remote := tw.stripe.AddSubscription(customer, "pm_alice", "price_basic", 900, start, start.AddDate(0, 1, 0))
		tw.stripe.TagSubscription(remote, "user_id", tw.alice.ID, start)
		tw.invoicePaid(t, remote)
		completedOnce(t, tw.fleet, kindConverge)
		alice := customerOf(tw.alice)
		held := tw.subscriptions(t, alice)
		require.Len(t, held, 1)
		sub := held[0]
		same(t, billing.SubscriptionMRR{Amount: decUSD(9_000_000), Currency: "USD"}, mrrOf(t, tw.alpha, sub.ID))

		tw.send(t, "customer.subscription.updated", tw.stripe.PortalCancelAtPeriodEnd(remote, true))
		completedOnce(t, tw.fleet, kindConverge)
		canceled, err := tw.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, canceled.Status, "the portal cancel is the customer's period-end cancel")
		require.True(t, canceled.CancelAtPeriodEnd, "the portal cancel schedules period-end cancellation")
		require.NotNil(t, canceled.MRR)
		require.Equal(t, decUSD(9_000_000), canceled.MRR.Amount)
		require.NotNil(t, canceled.MRR.Scheduled)
		require.Equal(t, billing.ScheduledMRRChurn, canceled.MRR.Scheduled.Kind)
		require.Equal(t, decUSD(-9_000_000), canceled.MRR.Scheduled.Amount)
		require.True(t, canceled.MRR.Scheduled.EffectiveAt.Equal(*sub.CurrentPeriodEndsAt))
		moves := mrrMoves(t, tw.world, tw.alpha, alice)
		require.Equal(t, []string{mrrKind("USD", "new", 9_000_000), mrrKind("USD", "churn", -9_000_000)}, mrrKinds(moves), "the churn is written dated at the end")
		require.True(t, moves[1].Scheduled)
		require.True(t, moves[1].OccurredAt.Equal(*sub.CurrentPeriodEndsAt))

		tw.send(t, "customer.subscription.updated", tw.stripe.PortalCancelAtPeriodEnd(remote, false))
		completedOnce(t, tw.fleet, kindConverge)
		resumed, err := tw.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, resumed.Status)
		require.False(t, resumed.CancelAtPeriodEnd)
		require.NotNil(t, resumed.MRR)
		same(t, billing.SubscriptionMRR{Amount: decUSD(9_000_000), Currency: "USD"}, *resumed.MRR)
		require.Equal(t, []string{mrrKind("USD", "new", 9_000_000)}, mrrKinds(mrrMoves(t, tw.world, tw.alpha, alice)), "the resume removes the churn")
	})

	t.Run("OR-J42-S05/ccbill-upgrade-replacing-a-subscription-is-one-expansion", func(t *testing.T) {
		// Bob buys on CCBill's FlexForm: the merchant takes payments.
		a := ccbillWebhookWorld(t, fullWrites)
		price := ccbillMemberPrice(t, a.alpha)
		upper, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "ccbill-plus", DisplayName: "CCBill plus", Entitlements: []string{"ccbill:plus"}})
		require.NoError(t, err)
		plus, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: upper.ID, Key: "ccbill-plus-monthly", PSP: "ccbill", FlexID: "critical-plus-flex",
			Currency: "USD", UnitAmount: ptr(decUSD(20_000_000)), BillingIntervalHours: ptr(720)})
		require.NoError(t, err)
		bob := customerOf(a.bob)
		// Bob buys the membership on CCBill's FlexForm.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}},
			ExpectedTotal: ptr(decUSD(10_000_000)), Payment: &billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "ccbill-bob-member"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.Nil(t, session.InvoiceID)
		require.NotNil(t, session.Payment.NextAction, string(raw))
		form, err := url.Parse(*session.Payment.NextAction.URL)
		require.NoError(t, err)
		status, body := ccbillNotice(t, a, "NewSaleSuccess", map[string]any{"subscriptionId": "0223344556677889900", "transactionId": "0812233445566778802",
			"reservationId": form.Query().Get("reservationId"), "flexId": "critical-flex", "username": a.bob.Username, "billedInitialPrice": "10.00", "billedRecurringPrice": "10.00",
			"billedCurrencyCode": "840", "nextRenewalDate": a.clock.Now().UTC().Add(720 * time.Hour).Format(time.DateOnly), "cardType": "VISA", "last4": "1111"})
		require.Equal(t, http.StatusOK, status, body)
		invoice := waitForCheckoutInvoice(t, a, session.ID)
		require.Len(t, invoice.Lines, 1)
		sub := onlySubscription(t, a.alpha, bob)
		require.Equal(t, &sub.ID, invoice.Lines[0].SubscriptionID)
		same(t, billing.SubscriptionMRR{Amount: decUSD(ccbillMemberMRR), Currency: "USD"}, mrrOf(t, a.alpha, sub.ID))
		moves := mrrMoves(t, a.world, a.alpha, bob)
		require.Equal(t, []string{mrrKind("USD", "new", ccbillMemberMRR)}, mrrKinds(moves))
		require.Equal(t, "subscribed", moves[0].Cause)
		require.Equal(t, 1, moves[0].Logo)
		require.NotNil(t, sub.StartedAt)
		started := sub.StartedAt.UTC()
		require.True(t, moves[0].OccurredAt.Equal(started), "dated at its start, %s", moves[0].OccurredAt)
		cohort, err := pgx.CollectExactlyOneRow(mrrDerived(t, a.world, a.alpha.MerchantID().UUID(), settledBy(t, a.world),
			"SELECT cohort_at FROM mrr_mv WHERE customer_id = $2 AND currency = 'USD' ORDER BY occurred_at LIMIT 1", bob.UUID()), pgx.RowTo[time.Time])
		require.NoError(t, err)
		require.True(t, cohort.Equal(started), "its cohort is when it started, %s", cohort)

		// A minute later CCBill replaces its subscription with the upgrade's;
		// OpenRails keeps the row and moves it onto the new price in one
		// transaction.
		a.clock.Advance(time.Minute)
		next := a.clock.Now().UTC().Add(720 * time.Hour)
		status, body = ccbillNotice(t, a, "UpgradeSuccess", map[string]any{"originalSubscriptionId": "0223344556677889900", "subscriptionId": "0667788990011223344",
			"transactionId": "0812233445566778810", "flexId": "critical-plus-flex", "billedInitialPrice": "20.00", "billedRecurringPrice": "20.00", "recurringPeriod": "30",
			"billedCurrencyCode": "840", "nextRenewalDate": next.Format(time.DateOnly), "cardType": "AMEX", "last4": "0005"})
		require.Equal(t, http.StatusOK, status, body)
		upgraded := onlySubscription(t, a.alpha, bob)
		require.Equal(t, plus.ID, *upgraded.PriceID)
		same(t, billing.SubscriptionMRR{Amount: decUSD(ccbillPlusMRR), Currency: "USD"}, mrrOf(t, a.alpha, upgraded.ID))
		moves = mrrMoves(t, a.world, a.alpha, bob)
		require.Equal(t, []string{mrrKind("USD", "new", ccbillMemberMRR), mrrKind("USD", "expansion", ccbillPlusMRR-ccbillMemberMRR)}, mrrKinds(moves), "one expansion: no churn, no new")
		require.Equal(t, "price_change", moves[1].Cause)
		require.Equal(t, 0, moves[1].Logo)
		require.Equal(t, 2, moves[1].Lines, "the subscription leaves its product and enters the upgrade's")
	})

	t.Run("OR-J42-S06/mrr-as-a-past-local-day-ends-equals-the-movements-before-it", func(t *testing.T) {
		zone, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		// New York leaves daylight time at 2:00 on a Sunday: that day has 25
		// hours, 04:00 to 05:00 UTC the next day.
		var fallBack time.Time
		a, provider := newPaymentWorld(t, func(w *world) {
			fallBack = w.clock.nextZoneShift(zone, -time.Hour)
			if fallBack.Sub(w.clock.Now()) < 24*time.Hour {
				w.clock.advanceTo(fallBack)
				fallBack = w.clock.nextZoneShift(zone, -time.Hour)
			}
			sunday := fallBack.In(zone)
			w.clock.advanceTo(time.Date(sunday.Year(), sunday.Month(), sunday.Day()-1, 18, 0, 0, 0, zone))
			m := cfgMerchant(w.cfg, "alpha")
			m.Accounting = &billing.AccountingSettings{Timezone: "America/New_York"}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		settings, err := a.alphaRemote.Merchant().Get(t.Context())
		require.NoError(t, err)
		require.NotNil(t, settings.Accounting)
		require.Equal(t, "America/New_York", settings.Accounting.Timezone)
		alice := customerOf(a.alice)
		small := mrrPlan(t, a.alpha, "mrr-year-small", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(120_000_000), BillingIntervalHours: ptr(8760), AccessDurationHours: ptr(8760)}})
		large := mrrPlan(t, a.alpha, "mrr-year-large", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(240_000_000), BillingIntervalHours: ptr(8760), AccessDurationHours: ptr(8760)}})

		// Saturday 18:00 EDT, Sunday 23:30 EST and Monday 00:15 EST: UTC
		// days would put the second and third on one day.
		y, m, d := fallBack.In(zone).Date()
		localDay := func(offset int) time.Time { return time.Date(y, m, d+offset, 0, 0, 0, 0, zone) }
		date := func(offset int) string { return localDay(offset).Format(time.DateOnly) }
		first := buyMRRPlan(t, a, provider, small, 120_000_000, "mrr-year-small")
		a.clock.advanceTo(time.Date(y, m, d, 23, 30, 0, 0, zone))
		buyMRRPlan(t, a, provider, large, 240_000_000, "mrr-year-large")
		a.clock.Advance(45 * time.Minute)
		_, err = a.alpha.Subscriptions().Cancel(t.Context(), first.ID, billing.CancelSubscriptionParams{Reason: "Merchant ends the small plan", RevokeAccess: true})
		require.NoError(t, err)
		require.Equal(t, []string{mrrKind("USD", "new", 10_000_000), mrrKind("USD", "expansion", 20_000_000), mrrKind("USD", "contraction", -10_000_000)},
			mrrKinds(mrrMoves(t, a.world, a.alpha, alice)))
		a.clock.Advance(24 * time.Hour)

		// Each local day's movements, as the metrics read them in the
		// merchant's zone, the 25-hour day included.
		days := map[string]int64{}
		for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr_movements"}, By: []string{"time"}, Grain: "day",
			Range: &billing.MetricsRange{From: date(-1), To: date(2)}}) {
			if n := whole(t, row["mrr_movements"]); n != 0 {
				day, err := time.Parse(time.RFC3339, fmt.Sprint(row["time"]))
				require.NoError(t, err)
				days[day.In(zone).Format(time.DateOnly)] = n
			}
		}
		require.Equal(t, map[string]int64{date(-1): 10_000_000, date(0): 20_000_000, date(1): -10_000_000}, days, "New York days")

		// MRR as each local day ends (the read's instant, for the day in
		// progress) is the movements before it, the day named by its start.
		ends := map[string]int64{}
		for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr"}, By: []string{"time"}, Grain: "day",
			Range: &billing.MetricsRange{From: date(-1), To: date(2)}}) {
			ends[fmt.Sprint(row["time"])] = whole(t, row["mrr"])
		}
		for _, sample := range []struct {
			day  int
			want int64
		}{{-1, 10_000_000}, {0, 30_000_000}, {1, 20_000_000}, {2, 20_000_000}} {
			start, end := localDay(sample.day), localDay(sample.day+1)
			if now := a.clock.Now(); end.After(now) {
				end = now
			}
			fromMovements, err := pgx.CollectExactlyOneRow(mrrDerived(t, a.world, a.alpha.MerchantID().UUID(), settledBy(t, a.world),
				"SELECT COALESCE(sum(delta), 0)::bigint FROM mrr_mv WHERE currency = $2 AND occurred_at < $3", "USD", end), pgx.RowTo[int64])
			require.NoError(t, err)
			require.Equal(t, sample.want, fromMovements, "MRR as New York's %s ended", date(sample.day))
			read, ok := ends[start.UTC().Format(time.RFC3339)]
			require.True(t, ok, "New York's %s is named by its start", date(sample.day))
			require.Equal(t, sample.want, read, "the metrics read of New York's %s", date(sample.day))
		}
		require.Len(t, ends, 4)
	})

	t.Run("OR-J42-S07/an-engine-upgrade-replacing-a-subscription-is-one-expansion", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		alice := customerOf(a.alice)
		price := upgradePrice(t, a, sub)
		a.clock.Advance(12 * time.Hour)
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": price.ID},
			map[string]string{"Idempotency-Key": "mrr-upgrade"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, string(raw))
		require.NotNil(t, changed.SubscriptionID)
		require.Equal(t, sub.ID, *changed.SubscriptionID, "the engine mutates the subscription in place")

		same(t, billing.SubscriptionMRR{Amount: decUSD(dailyTwentyMRR), Currency: "USD"}, mrrOf(t, a.alpha, sub.ID), "the subscription carries the upgraded MRR")
		moves := mrrMoves(t, a.world, a.alpha, alice)
		require.Equal(t, []string{mrrKind("USD", "new", dailyTenMRR), mrrKind("USD", "expansion", dailyTwentyMRR-dailyTenMRR)}, mrrKinds(moves),
			"one expansion: no churn, no new")
		require.Equal(t, "price_change", moves[1].Cause, "the in-place price change explains the movement")
		require.Equal(t, 0, moves[1].Logo)
		require.Equal(t, 2, moves[1].Lines, "the subscription leaves its old product and enters the upgrade's")
		require.Equal(t, [3]int64{dailyTwentyMRR, 1, 1}, mrrTotals(t, a.world, a.alpha, "USD", a.clock.Now()))
		require.Equal(t, map[string]int64{"new": 1, "expansion": 1}, mrrKindCounts(t, a.world, a.alpha, "USD", a.clock.Now()))
	})

	t.Run("OR-J42-S08/a-prune-records-a-correction-and-removes-scheduled-churn", func(t *testing.T) {
		var feed *httptest.Server
		var rebill time.Time
		w := newWorld(t, func(w *world) {
			rebill = w.clock.Now().Truncate(time.Second).Add(-10 * 24 * time.Hour)
			feed = dataLinkFeedFor(t, ccbillProvider, "0912233445566778801", rebill)
			declareCCBill(w, feed.URL)
		})
		price := ccbillMemberPrice(t, w.alpha)
		kept, gone := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		start, paid := rebill.Add(-720*time.Hour), rebill.Add(720*time.Hour)
		// The member CCBill's roster lists lands through the host's book,
		// awaiting CCBill's read: it adds no MRR yet.
		res, err := w.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: w.clock.Now(), DefaultPSP: billing.PSPRef{Key: "ccbill"},
			Customers:     []billing.DeclaredCustomer{{Customer: kept}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "kept", Customer: kept, Price: price, Rail: "ccbill", RailSubscriptionID: ccbillStored}}})
		require.NoError(t, err)
		require.Equal(t, []string{"kept"}, res.Imported, "%v", res.Reasons)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), w.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		// Canceled at the end of its paid period, which is ahead.
		ghostCCBillMembership(t, w, gone, psps.Items[0].ID.UUID(), "223344556677889900", start, paid, rebill.Add(24*time.Hour))
		pruned := onlySubscription(t, w.alpha, gone)
		require.Equal(t, billing.SubscriptionEnded, pruned.Status)
		scheduledChurn := func() []string {
			var out []string
			for _, m := range mrrMoves(t, w, w.alpha, gone) {
				if m.Scheduled {
					out = append(out, mrrKind(m.Currency, m.Kind, m.Delta)+" "+m.OccurredAt.UTC().Format(time.RFC3339))
				}
			}
			return out
		}
		churnAtEnd := []string{mrrKind("USD", "churn", -ccbillMemberMRR) + " " + paid.UTC().Format(time.RFC3339)}
		require.Equal(t, churnAtEnd, scheduledChurn(), "its churn is written, dated at its end")
		require.Equal(t, [3]int64{ccbillMemberMRR, 1, 1}, mrrTotals(t, w, w.alpha, "USD", settledBy(t, w)))

		// CCBill's roster lists only the kept member: a prune removes the other.
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		dl := ccbill.NewDataLinkClient(slog.Default(), &billing.CCBillPSP{ClientAccnum: "945280", Subaccounts: []string{"0001"}, Environment: billing.EnvironmentSandbox,
			DatalinkUsername: "critical-datalink", DatalinkPassword: "critical-datalink-password"})
		dl.BaseURL = feed.URL
		binding := reconcile.PSPBinding{ID: psps.Items[0].ID.UUID(), Rail: "ccbill", AccountID: "945280"}
		one := 1
		var run reconcile.PruneResult
		// As openrails prune runs it, after the membership landed.
		w.clock.Advance(time.Second)
		require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), w.alpha.MerchantID()), func(ctx context.Context) error {
			run, err = reconcile.PrunePSPExcess(ctx, database, completeRoster{ccbillrail.NewFetcher(dl)}, reconcile.ProviderCCBill, binding,
				reconcile.PruneParams{Since: rebill.Add(-24 * time.Hour), Until: w.clock.Now(), Apply: true, ExpectedRows: &one, Actor: "critical", Clock: w.clock})
			return err
		}))
		require.Equal(t, []uuid.UUID{pruned.ID.UUID()}, run.SubscriptionIDs)
		moves := mrrMoves(t, w, w.alpha, gone)
		require.Equal(t, []string{mrrKind("USD", "new", ccbillMemberMRR), mrrKind("USD", "correction", -ccbillMemberMRR)}, mrrKinds(moves), "a prune is no churn")
		require.Equal(t, "prune", moves[1].Cause)
		require.Equal(t, -1, moves[1].Logo)
		require.Nil(t, moves[1].Voluntary)
		require.Empty(t, scheduledChurn(), "the churn it scheduled never happens")
		require.Equal(t, [3]int64{0, 0, 0}, mrrTotals(t, w, w.alpha, "USD", settledBy(t, w)))

		var snapshots bool
		require.NoError(t, w.pool.QueryRow(t.Context(), `SELECT to_regclass($1) IS NOT NULL`, w.schema+".destructive_run_before_images").Scan(&snapshots))
		require.False(t, snapshots, "maintenance uses the run record")
		require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), w.alpha.MerchantID()), func(ctx context.Context) error {
			kind := reconcile.DestructiveRunKindPrune
			receipts, err := database.Gen(ctx).ListDestructiveRuns(ctx, gen.ListDestructiveRunsParams{MerchantID: w.alpha.MerchantID().UUID(), Kind: &kind, Lim: 1})
			require.NoError(t, err)
			require.Len(t, receipts, 1)
			require.Equal(t, run.RunID, receipts[0].ID)
			require.Equal(t, "completed", receipts[0].Status)
			// The run records the one instant every row it hid carries.
			var affected struct {
				Subscriptions int       `json:"subscriptions"`
				Payments      int       `json:"payments"`
				ProductAccess int       `json:"product_access"`
				DeletedAt     time.Time `json:"deleted_at"`
			}
			require.NoError(t, json.Unmarshal(receipts[0].Affected, &affected))
			require.Equal(t, [3]int{1, 0, 0}, [3]int{affected.Subscriptions, affected.Payments, affected.ProductAccess})
			var deleted time.Time
			require.NoError(t, w.pool.QueryRow(ctx, "SELECT deleted_at FROM "+pgx.Identifier{w.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
				w.alpha.MerchantID().UUID(), pruned.ID.UUID()).Scan(&deleted))
			require.True(t, deleted.Equal(affected.DeletedAt), "the run's instant %s is the row's %s", affected.DeletedAt, deleted)
			return nil
		}))
	})

}
