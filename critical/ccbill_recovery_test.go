//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/disputes"
	ccbillrail "github.com/open-rails/openrails/internal/rails/ccbill"
	"github.com/open-rails/openrails/internal/reconcile"
	riverjobs "github.com/open-rails/openrails/internal/river"
)

// What a book did not know of a CCBill subscription, CCBill's own records
// state: a charge or a signup names its price, DataLink's history, read back
// a day at a time, its signup and why it ended. Nothing is guessed, nothing
// recorded is overwritten, and nothing is written to CCBill.

const ccbillDay = 24 * time.Hour

// ccbillOption is one CCBill billing option of a product: amount in micros
// every days.
type ccbillOption struct {
	key, option string
	amount      int64
	days        int
}

// ccbillOptions declares a product and its CCBill billing options as
// provider prices on the ccbill PSP.
func ccbillOptions(t *testing.T, client *openrails.Client, options ...ccbillOption) (billing.ProductID, map[string]billing.PriceID) {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: "ccbill-member", DisplayName: "CCBill member", Entitlements: []string{"ccbill:member"}})
	require.NoError(t, err)
	prices := map[string]billing.PriceID{}
	for _, o := range options {
		price, err := invoke[*billing.Price](t.Context(), client, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: o.key, PSP: "ccbill", RecurringBillingOptionID: o.option,
			Currency: "USD", UnitAmount: ptr(decUSD(o.amount)), BillingIntervalHours: ptr(o.days * 24)})
		require.NoError(t, err)
		prices[o.key] = price.ID
	}
	return product.ID, prices
}

// recoveryCount counts alpha's rows of table where holds.
func recoveryCount(t *testing.T, w *world, table, where string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, table}.Sanitize()+" WHERE merchant_id = $1 AND "+where,
		append([]any{w.alpha.MerchantID().UUID()}, args...)...).Scan(&n))
	return n
}

// ccbillRecovered is what alpha's subscription of the CCBill id holds of
// what its source may not have recorded.
type ccbillRecovered struct {
	id         uuid.UUID
	price      *string
	endReason  string
	canceledAt *time.Time
	startedAt  *time.Time
}

func ccbillSubscription(t *testing.T, w *world, ref string) ccbillRecovered {
	t.Helper()
	var r ccbillRecovered
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT s.id, p.public_id, COALESCE(s.end_reason, ''), s.canceled_at, s.started_at FROM "+pgx.Identifier{w.schema, "subscriptions"}.Sanitize()+
		" s LEFT JOIN "+pgx.Identifier{w.schema, "prices"}.Sanitize()+" p ON p.merchant_id = s.merchant_id AND p.id = s.price_id"+
		" WHERE s.merchant_id = $1 AND s.rail = 'ccbill' AND s.rail_subscription_key = ltrim($2, '0')", w.alpha.MerchantID().UUID(), ref).
		Scan(&r.id, &r.price, &r.endReason, &r.canceledAt, &r.startedAt))
	return r
}

// priceRow is the stored id of alpha's price.
func priceRow(t *testing.T, w *world, price billing.PriceID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{w.schema, "prices"}.Sanitize()+" WHERE merchant_id = $1 AND public_id = $2",
		w.alpha.MerchantID().UUID(), price.String()).Scan(&id))
	return id
}

// ccbillRenewal posts CCBill's RenewalSuccess of ref, charged on at for
// amount USD, renewing every cycle days.
func ccbillRenewal(t *testing.T, a *authorityWorld, ref, transaction, amount string, at time.Time, cycle int) {
	t.Helper()
	status, body := ccbillNotice(t, a, "RenewalSuccess", map[string]any{"subscriptionId": ref, "transactionId": transaction, "billedAmount": amount, "billedCurrencyCode": "840",
		"timestamp": at.UTC().Format(time.DateTime), "renewalDate": at.UTC().Format(time.DateOnly), "nextRenewalDate": at.UTC().Add(time.Duration(cycle) * ccbillDay).Format(time.DateOnly),
		"cardType": "VISA", "last4": "1111"})
	require.Equal(t, http.StatusOK, status, body)
}

// importCCBillBook lands CCBill members as a host's book, awaiting CCBill.
func importCCBillBook(t *testing.T, client *openrails.Client, asOf time.Time, subs ...billing.DeclaredSubscription) {
	t.Helper()
	book := billing.DeclaredBilling{AsOf: asOf, DefaultPSP: billing.PSPRef{Key: "ccbill"}, Subscriptions: subs}
	var want []string
	for _, s := range subs {
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: s.Customer})
		want = append(want, s.SourceID)
	}
	res, err := client.Merchant().Import(t.Context(), book)
	require.NoError(t, err)
	require.ElementsMatch(t, want, res.Imported, "%v", res.Reasons)
}

// recoveryFleet runs the import's DataLink history read and no other job:
// nothing else reads the CCBill fixture.
func recoveryFleet(t *testing.T, w *world) *river.Client[pgx.Tx] {
	t.Helper()
	fleet := hostFleet(t, w, 2)
	fleet.PeriodicJobs().Clear()
	// others cancels every queued job but the history reads and counts those.
	others := func() int {
		queued, err := fleet.JobList(t.Context(), river.NewJobListParams().States(rivertype.JobStateAvailable, rivertype.JobStateScheduled, rivertype.JobStatePending, rivertype.JobStateRetryable).First(1000))
		require.NoError(t, err)
		history := 0
		for _, job := range queued.Jobs {
			if job.Kind == "openrails.ccbill_history" {
				history++
				continue
			}
			_, err := fleet.JobCancel(t.Context(), job.ID)
			require.NoError(t, err)
		}
		return history
	}
	// Counted before the engine's own workers can take it.
	require.Equal(t, 1, others(), "the import queued its history read")
	require.NoError(t, w.engine.Start(t.Context()))
	others()
	require.NoError(t, fleet.Start(t.Context()))
	return fleet
}

// historyReads are DataLink's history exports (the ones asking for
// signups), in the order CCBill received them.
func historyReads(dataLink *ccbillmock.Mock) []ccbillmock.Request {
	var out []ccbillmock.Request
	for _, r := range dataLink.Requests() {
		if strings.Contains(r.Types, "NEW") && !r.Refused {
			out = append(out, r)
		}
	}
	return out
}

// requireReadBack requires the exports to read [floor, now) back from now a
// day each, each day once.
func requireReadBack(t *testing.T, reads []ccbillmock.Request, now, floor time.Time) {
	t.Helper()
	require.NotEmpty(t, reads)
	require.True(t, reads[0].End.Equal(now.Add(-time.Second)), "the first read ends at now: %s", reads[0].End)
	for i, r := range reads {
		require.LessOrEqual(t, r.End.Sub(r.Start), ccbillDay-time.Second)
		if i > 0 {
			require.True(t, r.End.Equal(reads[i-1].Start.Add(-time.Second)), "read %d ends where read %d began: %s, %s", i, i-1, r.End, reads[i-1].Start)
		}
	}
	require.True(t, reads[len(reads)-1].Start.Equal(floor), "the last read begins at %s, not %s", reads[len(reads)-1].Start, floor)
}

func TestCCBillRecovery(t *testing.T) {
	t.Run("OR-J56-S01/a-ccbill-renewal-names-the-one-price-billing-its-amount-currency-and-cycle", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		product, prices := ccbillOptions(t, a.alpha, ccbillOption{key: "option-1495", option: "0000000101", amount: 14_950_000, days: 30},
			ccbillOption{key: "option-19", option: "0000000102", amount: 19_000_000, days: 30}, ccbillOption{key: "option-19-quarterly", option: "0000000103", amount: 19_000_000, days: 90})
		alice := customerOf(a.alice)
		// The import, and CCBill's first renewal after it, a cycle ago.
		now := a.clock.Now().UTC().Truncate(time.Second)
		first := now.Add(-30 * ccbillDay)
		// Legacy stored the product, never the price.
		importCCBillBook(t, a.alpha, first.Add(-time.Hour), billing.DeclaredSubscription{SourceID: "legacy-ccbill", Customer: alice, Product: product, Rail: "ccbill",
			RailSubscriptionID: "223344556600000101"})
		require.Nil(t, onlySubscription(t, a.alpha, alice).PriceID)

		ccbillRenewal(t, a, "0223344556600000101", "0912233445500000101", "19.00", first, 30)
		sub := onlySubscription(t, a.alpha, alice)
		require.NotNil(t, sub.PriceID, "CCBill's renewal names the price")
		require.Equal(t, prices["option-19"], *sub.PriceID, "19.00 USD every 30 days is one option; the quarterly one bills the amount every 90")
		require.EqualValues(t, 19_000_000, ccbillPayments(t, a.world, alice)["912233445500000101"])
		id, price := sub.ID.UUID(), priceRow(t, a.world, prices["option-19"])
		require.Equal(t, 1, recoveryCount(t, a.world, "invoice_lines", "price_id = $2 AND amount = 19000000", price), "the renewal bills the price")
		same(t, billing.SubscriptionMRR{Amount: "0", Currency: "USD"}, mrrOf(t, a.alpha, sub.ID),
			"its MRR takes the price, and adds nothing while no source has recorded its start")
		require.Zero(t, recoveryCount(t, a.world, "mrr_movement_lines", "subscription_id = $2", id), "no level until DataLink's history states its start")
		require.Zero(t, mrrCount(t, a.world, a.alpha.MerchantID().UUID(), "mrr_ln", "subscription_id = $2", id), "in no movement until then")
		require.Equal(t, 1, recoveryCount(t, a.world, "subscriptions", "id = $2 AND terms_source = 'ccbill_renewal:912233445500000101' AND terms_cadence_hours = 720", id),
			"the renewal states the schedule")

		// CCBill's next renewal bills the schedule the first one stated.
		next := now
		ccbillRenewal(t, a, "0223344556600000101", "0912233445500000102", "19.00", next, 30)
		require.EqualValues(t, 19_000_000, ccbillPayments(t, a.world, alice)["912233445500000102"])
		require.Equal(t, 2, recoveryCount(t, a.world, "invoice_lines", "price_id = $2 AND amount = 19000000", price))
		sub = onlySubscription(t, a.alpha, alice)
		require.NotNil(t, sub.CurrentPeriodEndsAt)
		require.True(t, sub.CurrentPeriodEndsAt.After(next.Add(29*ccbillDay)), "paid through %s", sub.CurrentPeriodEndsAt)
		require.True(t, entitledTo(t, a.alpha, alice, "ccbill:member"))
	})

	t.Run("OR-J56-S02/a-ccbill-renewal-two-prices-bill-or-none-does-names-no-price", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		product, _ := ccbillOptions(t, a.alpha, ccbillOption{key: "option-a", option: "0000000111", amount: 19_000_000, days: 30},
			ccbillOption{key: "option-b", option: "0000000112", amount: 19_000_000, days: 30})
		alice, bob := customerOf(a.alice), customerOf(a.bob)
		now := a.clock.Now().UTC().Truncate(time.Second)
		importCCBillBook(t, a.alpha, now,
			billing.DeclaredSubscription{SourceID: "shared", Customer: alice, Product: product, Rail: "ccbill", RailSubscriptionID: "223344556600000111"},
			billing.DeclaredSubscription{SourceID: "unlisted", Customer: bob, Product: product, Rail: "ccbill", RailSubscriptionID: "223344556600000112"})

		ccbillRenewal(t, a, "0223344556600000111", "0912233445500000111", "19.00", now, 30)
		ccbillRenewal(t, a, "0223344556600000112", "0912233445500000112", "21.00", now, 30)
		for customer, amount := range map[billing.CustomerID]int64{alice: 19_000_000, bob: 21_000_000} {
			sub := onlySubscription(t, a.alpha, customer)
			require.Nil(t, sub.PriceID, "no single price bills it: the price stays unknown")
			require.Equal(t, 1, recoveryCount(t, a.world, "invoice_lines", "price_id IS NULL AND product_id = $2 AND amount = $3", product.UUID(), amount),
				"the renewal is the customer's payment at CCBill's amount on the product")
			require.NotNil(t, sub.CurrentPeriodEndsAt)
			require.True(t, sub.CurrentPeriodEndsAt.After(now), "and grants access")
			require.Equal(t, 1, recoveryCount(t, a.world, "incident_items", "type = 'import.review' AND cleared_at IS NULL AND key = $2",
				"subscription:"+sub.ID.UUID().String()), "an operator is told to pick the price, once for the terms")
		}
		require.Zero(t, recoveryCount(t, a.world, "subscriptions", "terms_source IS NOT NULL"), "no schedule is inferred")
	})

	t.Run("OR-J56-S04/ccbill-datalink-history-names-prices-and-reasons-read-back-to-the-earliest-start-waiting", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		w := newWorld(t, func(w *world) { declareCCBill(w, dataLink.URL()); dataLink.SetClock(w.clock.Now) })
		product, prices := ccbillOptions(t, w.alpha, ccbillOption{key: "option-1495", option: "0000000401", amount: 14_950_000, days: 30},
			ccbillOption{key: "option-19", option: "0000000402", amount: 19_000_000, days: 30}, ccbillOption{key: "option-19-quarterly", option: "0000000403", amount: 19_000_000, days: 90},
			ccbillOption{key: "option-23", option: "0000000404", amount: 23_000_000, days: 30})
		now := w.clock.Now().UTC().Truncate(time.Second)
		// The source recorded when each ended, not why, nor its price.
		member := func(ref string, ended time.Time) billing.DeclaredSubscription {
			return billing.DeclaredSubscription{SourceID: ref, Customer: billing.CustomerID(uuid.New()), Product: product, Rail: "ccbill", RailSubscriptionID: ref,
				End: &billing.DeclaredEnd{At: ended}}
		}
		importCCBillBook(t, w.alpha, now,
			member("0223344556600000401", now.Add(-5*ccbillDay)),
			member("0223344556600000402", now.Add(-2*ccbillDay)),
			member("0223344556600000403", now.Add(-5*ccbillDay)),
			member("0223344556600000404", now.Add(-2*ccbillDay)),
			member("0223344556600000405", now.Add(-8*ccbillDay)),
			member("0223344556600000407", now.Add(-2*ccbillDay)))
		// CCBill's history: a rebill of 23.00, a signup at 19.00 every 30
		// days, a rebill of 19.00 (two options bill it), a chargeback and the
		// member's cancel twelve days before the paid time ran out.
		dataLink.AddRebill(ccbillmock.Rebill{SubscriptionID: "0223344556600000401", TransactionID: "0912233445500000401", At: now.Add(-10*ccbillDay - 3*time.Hour), Amount: "23.00"})
		dataLink.AddSignup(ccbillmock.Signup{SubscriptionID: "0223344556600000402", Username: "member402", Email: "member402@critical.invalid", At: now.Add(-6 * ccbillDay),
			Initial: "19.00", InitialDays: 30, Recurring: "19.00", RecurringDays: 30})
		dataLink.AddRebill(ccbillmock.Rebill{SubscriptionID: "0223344556600000403", TransactionID: "0912233445500000403", At: now.Add(-12 * ccbillDay), Amount: "19.00"})
		dataLink.AddChargeback(ccbillmock.Chargeback{SubscriptionID: "0223344556600000404", At: now.Add(-2*ccbillDay - 2*time.Hour), Amount: "19.00"})
		// A chargeback of a period the member renewed after ended nothing.
		dataLink.AddChargeback(ccbillmock.Chargeback{SubscriptionID: "0223344556600000407", At: now.Add(-30 * ccbillDay), Amount: "19.00"})
		dataLink.AddCancellation(ccbillmock.Cancellation{SubscriptionID: "0223344556600000405", At: now.Add(-20 * ccbillDay), Expires: now.Add(-8 * ccbillDay)})

		fleet := recoveryFleet(t, w)
		eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.ccbill_history").States(rivertype.JobStateCompleted))
			require.NoError(t, err)
			return len(jobs.Jobs) == 1
		}, 3*time.Minute, 100*time.Millisecond, "DataLink's history is read back")

		priced := func(ref string) *string { return ccbillSubscription(t, w, ref).price }
		require.NotNil(t, priced("0223344556600000401"))
		require.Equal(t, prices["option-23"].String(), *priced("0223344556600000401"), "one option bills 23.00")
		require.NotNil(t, priced("0223344556600000402"))
		require.Equal(t, prices["option-19"].String(), *priced("0223344556600000402"), "the signup's 30 days name the monthly option")
		require.Nil(t, priced("0223344556600000403"), "a rebill's 19.00 two options bill names neither")
		charged := ccbillSubscription(t, w, "0223344556600000404")
		require.Equal(t, "chargeback", charged.endReason)
		require.NotNil(t, charged.canceledAt)
		require.True(t, charged.canceledAt.Equal(now.Add(-2*ccbillDay-2*time.Hour)), "dated by the chargeback: %s", charged.canceledAt)
		require.Equal(t, "unknown", ccbillSubscription(t, w, "0223344556600000407").endReason, "a chargeback dated before its last paid period is not why it ended")
		canceled := ccbillSubscription(t, w, "0223344556600000405")
		require.Equal(t, "user", canceled.endReason, "a cancel before the paid time ran out is the member's")
		require.True(t, canceled.canceledAt.Equal(now.Add(-20*ccbillDay).Truncate(ccbillDay)), "on its cancel date: %s", canceled.canceledAt)
		require.Empty(t, dataLink.Mutations(), "nothing is written to CCBill")
		require.Empty(t, dataLink.Unexpected())
	})

	t.Run("OR-J56-S05/a-live-ccbill-accounts-history-is-read-a-day-an-hour-after-current-state-and-resumes", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		// Its own account: DataLink's hour is the account's.
		account := fmt.Sprintf("%06d", 100000+rand.IntN(900000))
		w := newWorld(t, func(w *world) { declareCCBillAccount(w, account, dataLink.URL()); dataLink.SetClock(w.clock.Now) })
		product, prices := ccbillOptions(t, w.alpha, ccbillOption{key: "option-1495", option: "0000000501", amount: 14_950_000, days: 30},
			ccbillOption{key: "option-23", option: "0000000502", amount: 23_000_000, days: 30})
		now := w.clock.Now().UTC().Truncate(time.Second)
		member := func(ref string) billing.DeclaredSubscription {
			return billing.DeclaredSubscription{SourceID: ref, Customer: billing.CustomerID(uuid.New()), Product: product, Rail: "ccbill", RailSubscriptionID: ref,
				End: &billing.DeclaredEnd{At: now.Add(-time.Hour)}}
		}
		importCCBillBook(t, w.alpha, now, member("0223344556600000501"), member("0223344556600000502"))
		// DataLink states each member's signup, two and four days back, and a
		// rebill since.
		signup := func(ref string, at time.Time, amount string) {
			dataLink.AddSignup(ccbillmock.Signup{SubscriptionID: ref, Username: "member" + ref[len(ref)-3:], Email: "member" + ref[len(ref)-3:] + "@critical.invalid", At: at,
				Initial: amount, InitialDays: 30, Recurring: amount, RecurringDays: 30})
		}
		signup("0223344556600000501", now.Add(-2*ccbillDay+time.Hour), "23.00")
		signup("0223344556600000502", now.Add(-4*ccbillDay+time.Hour), "14.95")
		dataLink.AddRebill(ccbillmock.Rebill{SubscriptionID: "0223344556600000501", TransactionID: "0912233445500000501", At: now.Add(-30 * time.Hour), Amount: "23.00"})
		dataLink.AddRebill(ccbillmock.Rebill{SubscriptionID: "0223344556600000502", TransactionID: "0912233445500000502", At: now.Add(-3*ccbillDay - 5*time.Hour), Amount: "14.95"})

		rt := internalengine.Graph(w.engine).Runtime
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), w.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		mid, psp := w.alpha.MerchantID().UUID(), psps.Items[0].ID.UUID()
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		refreshed := func(at time.Time) {
			t.Helper()
			require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), w.alpha.MerchantID()), func(ctx context.Context) error {
				return database.Gen(ctx).UpsertPSPRefreshWatermark(ctx, gen.UpsertPSPRefreshWatermarkParams{MerchantID: mid, PspID: psp, WatermarkAt: at})
			}))
		}
		history := func() *riverjobs.CCBillHistoryWorker {
			return &riverjobs.CCBillHistoryWorker{DB: rt.DB, Clock: w.clock, Pulls: reconcile.MerchantFetcherBuilder{Rails: rt.Rails, Config: rt.Config, Merchants: rt.Merchants,
				DB: rt.DB, WireClient: liveDataLink, Log: slog.Default()}}
		}
		step := func(worker *riverjobs.CCBillHistoryWorker) time.Duration {
			t.Helper()
			err := worker.Work(t.Context(), &river.Job[reconcile.CCBillHistoryArgs]{JobRow: &rivertype.JobRow{}, Args: reconcile.CCBillHistoryArgs{MerchantID: mid, PSPID: psp}})
			if err == nil {
				return 0
			}
			var snooze *rivertype.JobSnoozeError
			require.ErrorAs(t, err, &snooze)
			return snooze.Duration
		}

		// Current state first: while the refresh is days behind, the history
		// waits for the hour and reads nothing.
		refreshed(now.Add(-2 * ccbillDay))
		require.Equal(t, ccbill.DataLinkInterval, step(history()))
		require.Empty(t, dataLink.Requests())
		refreshed(now)

		worker := history()
		for i := 0; ; i++ {
			require.Less(t, i, 20, "the history ends")
			if i == 2 {
				worker = history() // a restarted worker resumes at its cursor
			}
			wait := step(worker)
			if wait == 0 {
				break
			}
			require.Equal(t, ccbill.DataLinkInterval, wait, "a request an hour")
			w.clock.Advance(wait)
		}
		require.NotNil(t, ccbillSubscription(t, w, "0223344556600000501").price)
		require.Equal(t, prices["option-23"].String(), *ccbillSubscription(t, w, "0223344556600000501").price)
		require.NotNil(t, ccbillSubscription(t, w, "0223344556600000502").price)
		require.Equal(t, prices["option-1495"].String(), *ccbillSubscription(t, w, "0223344556600000502").price)
		// Four days: once each member's signup and price are read, nothing
		// waits and the read ends.
		reads := historyReads(dataLink)
		require.Len(t, reads, 4, "each day read once")
		requireReadBack(t, reads, now, now.Add(-4*ccbillDay))
		require.Len(t, liveRequestsAnHourApart(t, dataLink), 4)
		require.Empty(t, dataLink.Mutations(), "nothing is written to CCBill")
		require.Empty(t, dataLink.Unexpected())
	})

	t.Run("OR-J56-S06/a-ccbill-refreshs-rebill-names-the-price-of-a-subscription-waiting-for-it", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		account := fmt.Sprintf("%06d", 100000+rand.IntN(900000))
		w := newWorld(t, func(w *world) { declareCCBillAccount(w, account, dataLink.URL()); dataLink.SetClock(w.clock.Now) })
		product, prices := ccbillOptions(t, w.alpha, ccbillOption{key: "option-1495", option: "0000000601", amount: 14_950_000, days: 30},
			ccbillOption{key: "option-23", option: "0000000602", amount: 23_000_000, days: 30})
		now := w.clock.Now().UTC().Truncate(time.Second)
		start := now.Add(-40 * ccbillDay)
		const ref, rebill = "0223344556600000601", "0912233445500000601"
		importCCBillBook(t, w.alpha, now, billing.DeclaredSubscription{SourceID: "live", Customer: billing.CustomerID(uuid.New()), Product: product, Rail: "ccbill",
			RailSubscriptionID: ref})
		// CCBill rebilled the member three hours ago; its webhook never came.
		next := now.Add(27 * ccbillDay)
		dataLink.AddMember(ccbillmock.Member{SubscriptionID: ref, Username: "member601", Email: "member601@critical.invalid", Signup: start, Rebill: &next})
		dataLink.AddRebill(ccbillmock.Rebill{SubscriptionID: ref, TransactionID: rebill, At: now.Add(-3 * time.Hour), Amount: "23.00"})
		psp, _, run := liveCCBillRefresh(t, w)
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), w.alpha.MerchantID()), func(ctx context.Context) error {
			return database.Gen(ctx).UpsertPSPRefreshWatermark(ctx, gen.UpsertPSPRefreshWatermarkParams{MerchantID: w.alpha.MerchantID().UUID(), PspID: psp, WatermarkAt: now.Add(-30 * time.Hour)})
		}))

		require.Positive(t, drainPaced(t, w, run))
		sub := ccbillSubscription(t, w, ref)
		require.NotNil(t, sub.price, "the refresh's rebill names the price")
		require.Equal(t, prices["option-23"].String(), *sub.price)
		require.Empty(t, dataLink.Mutations(), "nothing is written to CCBill")
	})

	t.Run("OR-J56-S07/a-ccbill-cancel-callback-is-the-members-only-where-ccbill-dates-it-inside-the-paid-period", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		now := a.clock.Now().UTC().Truncate(time.Second)
		paid, lapsed := now.Add(5*ccbillDay), now.Add(-25*time.Hour)
		inside, after, failed, expired := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		land := importLegacyCCBill(t, a, now)
		land(legacyCCBillMember(inside, price, "223344556600000701", "0812233445500000701", paid))
		land(legacyCCBillMember(after, price, "223344556600000702", "0812233445500000702", lapsed))
		land(legacyCCBillMember(failed, price, "223344556600000703", "0812233445500000703", paid))
		land(legacyCCBillMember(expired, price, "223344556600000704", "0812233445500000704", lapsed))
		notice := func(event, ref string, fields map[string]any) {
			t.Helper()
			fields["subscriptionId"] = ref
			status, body := ccbillNotice(t, a, event, fields)
			require.Equal(t, http.StatusOK, status, body)
		}
		kind := func(customer billing.CustomerID, periodEnd bool) string {
			t.Helper()
			sub := onlySubscription(t, a.alpha, customer)
			if periodEnd {
				require.Equal(t, billing.SubscriptionActive, sub.Status)
				require.True(t, sub.CancelAtPeriodEnd)
			} else {
				require.Equal(t, billing.SubscriptionEnded, sub.Status)
				require.False(t, sub.CancelAtPeriodEnd)
			}
			require.NotNil(t, sub.EndReason)
			return string(*sub.EndReason)
		}
		// CCBill names no member's reason: only its dates say whose a cancel was.
		notice("Cancellation", "0223344556600000701", map[string]any{"reason": "user", "source": "webAdmin", "timestamp": now.Format(time.DateTime)})
		notice("Cancellation", "0223344556600000702", map[string]any{"reason": "user", "source": "webAdmin", "timestamp": now.Format(time.DateTime)})
		notice("Cancellation", "0223344556600000703", map[string]any{"reason": "Failed Rebill", "source": "webAdmin", "timestamp": now.Format(time.DateTime)})
		notice("Expiration", "0223344556600000704", map[string]any{"timestamp": now.Format(time.DateTime)})
		require.Equal(t, "user", kind(inside, true), "CCBill dates it before the paid time ran out: no rebill was due")
		require.True(t, entitledTo(t, a.alpha, inside, "ccbill:member"), "the member keeps the paid period")
		require.Equal(t, "unknown", kind(after, false), "dated after the paid time ran out, it may be CCBill's failed-rebill cancel")
		require.Equal(t, "dunning_exhausted", kind(failed, false), "CCBill states a failed rebill")
		require.False(t, entitledTo(t, a.alpha, failed, "ccbill:member"))
		require.Equal(t, "unknown", kind(expired, false), "an expiry names no cause")

		// An end of unknown reason is no member's: CCBill's rebill restores it.
		status, body := ccbillNotice(t, a, "RenewalSuccess", map[string]any{"subscriptionId": "0223344556600000702", "transactionId": "0912233445500000702",
			"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": now.Format(time.DateTime), "nextRenewalDate": lapsed.Add(720 * time.Hour).Format(time.DateOnly),
			"cardType": "VISA", "last4": "1111"})
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, billing.SubscriptionActive, onlySubscription(t, a.alpha, after).Status)
		require.True(t, entitledTo(t, a.alpha, after, "ccbill:member"))
	})

	t.Run("OR-J56-S08/a-ccbill-refresh-reads-a-cancel-as-the-members-only-where-ccbill-dates-it-before-the-expiry", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		a := ccbillWebhookWorld(t, func(w *world) {
			declareCCBill(w, dataLink.URL())
			dataLink.SetClock(w.clock.Now)
			w.deps.ProviderEndpoints.CCBillWebhookSources = []string{"127.0.0.1/32"}
			// Lifecycle repairs need full writes: the merchant's refresh then
			// reads its unverified rows too.
			w.posture = "full"
		})
		w := a.world
		armWorldDestructive(t, w, true)
		price := ccbillMemberPrice(t, w.alpha)
		now := w.clock.Now().UTC().Truncate(time.Second)
		lapsed, paid := now.Add(-48*time.Hour), now.Add(10*ccbillDay)
		late, gone, member := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		land := importLegacyCCBill(t, a, now)
		land(legacyCCBillMember(late, price, "0223344556600000801", "0812233445500000801", lapsed))
		land(legacyCCBillMember(gone, price, "0223344556600000802", "0812233445500000802", lapsed))
		land(legacyCCBillMember(member, price, "0223344556600000803", "0812233445500000803", paid))
		// None of their webhooks came. CCBill's rows: a cancel after the paid
		// time ran out, an expiry with no cancel, and a cancel inside it.
		dataLink.AddCancellation(ccbillmock.Cancellation{SubscriptionID: "0223344556600000801", At: now.Add(-30 * time.Minute), Expires: lapsed})
		dataLink.AddExpiry(ccbillmock.Expiry{SubscriptionID: "0223344556600000802", Expires: lapsed})
		dataLink.AddCancellation(ccbillmock.Cancellation{SubscriptionID: "0223344556600000803", At: now.Add(-2 * time.Hour), Expires: paid})
		fleet := quietFleet(t, w)
		refreshMerchant(t, fleet, w.alpha.MerchantID().UUID())

		kind := func(customer billing.CustomerID) string {
			t.Helper()
			sub := onlySubscription(t, w.alpha, customer)
			require.Equal(t, billing.SubscriptionEnded, sub.Status, "the pull lands the end")
			require.NotNil(t, sub.EndReason)
			return string(*sub.EndReason)
		}
		require.Equal(t, "unknown", kind(late), "a cancel CCBill dates after the paid time ran out names no member")
		require.Equal(t, "unknown", kind(gone), "an expiry with no cancel names no failed payment")
		require.Equal(t, "user", kind(member), "a cancel CCBill dates before the expiry is the member's")
		require.True(t, entitledTo(t, w.alpha, member, "ccbill:member"), "the member keeps the time paid for")
		require.Empty(t, dataLink.Mutations(), "nothing is written to CCBill")
		require.Empty(t, dataLink.Unexpected())
	})

	t.Run("OR-J56-S09/an-unknown-start-bounds-no-history-read-which-goes-back-until-datalinks-history-ends", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		w := newWorld(t, func(w *world) { declareCCBill(w, dataLink.URL()); dataLink.SetClock(w.clock.Now) })
		product, prices := ccbillOptions(t, w.alpha, ccbillOption{key: "option-19", option: "0000000901", amount: 19_000_000, days: 30},
			ccbillOption{key: "option-23", option: "0000000902", amount: 23_000_000, days: 30})
		now := w.clock.Now().UTC().Truncate(time.Second)
		member := func(ref string, ended time.Time) billing.DeclaredSubscription {
			return billing.DeclaredSubscription{SourceID: ref, Customer: billing.CustomerID(uuid.New()), Product: product, Rail: "ccbill", RailSubscriptionID: ref,
				End: &billing.DeclaredEnd{At: ended}}
		}
		// Their source recorded neither start nor price.
		importCCBillBook(t, w.alpha, now, member("0223344556600000901", now.Add(-10*ccbillDay)), member("0223344556600000902", now.Add(-5*ccbillDay)))
		require.Nil(t, ccbillSubscription(t, w, "0223344556600000901").startedAt)
		// CCBill's signup of one lies long before its end; DataLink holds
		// nothing of the other.
		signed := now.Add(-60 * ccbillDay)
		dataLink.AddSignup(ccbillmock.Signup{SubscriptionID: "0223344556600000901", Username: "member901", Email: "member901@critical.invalid", At: signed,
			Initial: "19.00", InitialDays: 30, Recurring: "19.00", RecurringDays: 30})

		fleet := recoveryFleet(t, w)
		eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.ccbill_history").States(rivertype.JobStateCompleted))
			require.NoError(t, err)
			return len(jobs.Jobs) == 1
		}, 3*time.Minute, 100*time.Millisecond, "DataLink's history is read back")

		found := ccbillSubscription(t, w, "0223344556600000901")
		require.NotNil(t, found.startedAt, "its signup is found")
		require.True(t, found.startedAt.Equal(signed), "started %s", found.startedAt)
		require.NotNil(t, found.price)
		require.Equal(t, prices["option-19"].String(), *found.price)
		lost := ccbillSubscription(t, w, "0223344556600000902")
		require.Nil(t, lost.startedAt, "DataLink holds no signup of it: its start stays unknown")
		require.Nil(t, lost.price)
		// The read ends where DataLink's history does: 400 days with no row
		// before the earliest day it answered with one.
		requireReadBack(t, historyReads(dataLink), now, signed.Add(-400*ccbillDay))
		require.Empty(t, dataLink.Mutations(), "nothing is written to CCBill")
		require.Empty(t, dataLink.Unexpected())
	})
	t.Run("OR-J56-S11/a-ccbill-signup-whose-first-charge-differs-is-priced-by-its-recurring-terms", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		w := newWorld(t, func(w *world) { declareCCBill(w, dataLink.URL()) })
		// One option bills the first charge's amount, the other the recurring.
		product, prices := ccbillOptions(t, w.alpha, ccbillOption{key: "option-1495", option: "0000001101", amount: 14_950_000, days: 30},
			ccbillOption{key: "option-1995", option: "0000001102", amount: 19_950_000, days: 30})
		now := w.clock.Now().UTC().Truncate(time.Second)
		customer := billing.CustomerID(uuid.New())
		// The source recorded the member's end, not its price: it left inside
		// its first 30 days, never rebilling.
		importCCBillBook(t, w.alpha, now, billing.DeclaredSubscription{SourceID: "0223344556600001101", Customer: customer, Product: product, Rail: "ccbill",
			RailSubscriptionID: "0223344556600001101", End: &billing.DeclaredEnd{At: now.Add(-2 * ccbillDay)}})
		// CCBill's signup: 19.95 for the first 30 days, then 14.95 every 30.
		dataLink.AddSignup(ccbillmock.Signup{SubscriptionID: "0223344556600001101", Username: "member1101", Email: "member1101@critical.invalid", At: now.Add(-6 * ccbillDay),
			Initial: "19.95", InitialDays: 30, Recurring: "14.95", RecurringDays: 30})

		fleet := recoveryFleet(t, w)
		eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.ccbill_history").States(rivertype.JobStateCompleted))
			require.NoError(t, err)
			return len(jobs.Jobs) == 1
		}, 3*time.Minute, 100*time.Millisecond, "DataLink's history is read back")

		sub := ccbillSubscription(t, w, "0223344556600001101")
		require.NotNil(t, sub.price, "its recurring terms name a price")
		require.Equal(t, prices["option-1495"].String(), *sub.price, "the recurring 14.95 every 30 days, not the first charge's 19.95")
		require.Zero(t, recoveryCount(t, w, "incident_items", "type = 'import.review' AND cleared_at IS NULL AND key = $2",
			"subscription:"+sub.id.String()), "no operator is asked to pick its price")
		// DataLink's signup records the actual $19.95 initial cash collected
		// under a deterministic synthetic key without changing the recurring
		// price assignment ($14.95 every 30 days).
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), w.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1)
		require.Equal(t, decUSD(19_950_000), payments.Items[0].Amount)
		require.Equal(t, billing.PaymentSucceeded, payments.Items[0].Status)
		require.Empty(t, dataLink.Mutations(), "nothing is written to CCBill")
		require.Empty(t, dataLink.Unexpected())
	})
}

func TestCCBillHistoryChargebackCase(t *testing.T) {
	t.Run("OR-J56-S14/ccbill-books-a-full-debit-beside-a-partial-refund-once", ccbillOverlappingChargeback)
	t.Run("OR-J56-S12/a-ccbill-notice-links-the-exact-datalink-reversal-once", func(t *testing.T) {
		ccbillHistoryChargebackCase(t, false)
	})
	t.Run("OR-J56-S13/datalink-books-and-links-a-chargeback-with-a-known-case", func(t *testing.T) {
		ccbillHistoryChargebackCase(t, true)
	})
}

func ccbillHistoryChargebackCase(t *testing.T, known bool) {
	t.Helper()
	a := ccbillWebhookWorld(t)
	price := ccbillMemberPrice(t, a.alpha)
	customer := customerOf(a.alice)
	const subscription = "0334455667788990011"
	const transaction = "0812233445566778803"
	now := a.clock.Now().UTC().Truncate(time.Second)
	at := now.Add(-time.Hour)
	importLegacyCCBill(t, a, now)(legacyCCBillMember(customer, price, subscription, transaction, now.Add(5*ccbillDay)))
	charges, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Len(t, charges.Items, 1)
	charge := charges.Items[0]
	require.NotNil(t, charge.PSPID)

	rt := internalengine.Graph(a.engine).Runtime
	mid := a.alpha.MerchantID()
	ctx := merchant.WithID(t.Context(), mid)
	readHistory := func() {
		t.Helper()
		require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
			return ccbillrail.ApplyHistory(ctx, rt.DB, mid.UUID(), charge.PSPID.UUID(), []ccbill.DataLinkExportRow{
				{TransactionType: ccbill.DataLinkTxnChargeback, Fields: []string{"CHARGEBACK", "999999", "0000", subscription, at.Format(time.DateTime), "4.00"}},
			}, now)
		}))
	}
	reversal := func() billing.Payment {
		t.Helper()
		payment, err := a.alpha.Payments().Get(t.Context(), charge.ID)
		require.NoError(t, err)
		require.Len(t, payment.Refunds, 1)
		require.Equal(t, billing.PaymentChargeback, payment.Refunds[0].Kind)
		return payment.Refunds[0]
	}
	cases := func() []billing.Dispute {
		t.Helper()
		page, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{CustomerID: customer})
		require.NoError(t, err)
		return page.Items
	}

	if known {
		require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
			original, err := rt.DB.Gen(ctx).GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid.UUID(), ID: charge.ID.UUID()})
			if err != nil {
				return err
			}
			_, err = disputes.New(rt.DB, clockwork.NewFakeClockAt(now)).Record(ctx, rt.DB, disputes.Report{
				PSPID: charge.PSPID.UUID(), Rail: models.RailCCBill, ProviderRef: ccbill.TransactionID(transaction), Payment: &original,
				Kind: billing.DisputeChargeback, Status: billing.DisputeUnreported, DisputedAt: at, Amount: 4_000_000, Currency: "USD",
			})
			return err
		}))
	}
	readHistory()
	var receipt billing.Payment
	beforeNotice := cases()
	if known {
		receipt = reversal()
		require.Len(t, beforeNotice, 1)
		require.Equal(t, &receipt.ID, beforeNotice[0].ReversalPaymentID, "the export books and links the known case together")
	} else {
		require.Empty(t, beforeNotice, "the export has no case transaction ID")
		payment, err := a.alpha.Payments().Get(t.Context(), charge.ID)
		require.NoError(t, err)
		require.Empty(t, payment.Refunds, "an anonymous export cannot identify the original charge")
	}
	for range 2 {
		status, body := ccbillNotice(t, a, "Chargeback", map[string]any{
			"subscriptionId": subscription, "transactionId": transaction, "timestamp": at.Format(time.DateTime),
			"amount": "4.00", "currencyCode": "840", "reason": "Fraudulent transaction", "cardType": "VISA",
		})
		require.Equal(t, http.StatusOK, status, body)
		booked := reversal()
		if receipt.ID.IsZero() {
			receipt = booked
		}
		require.Equal(t, receipt.ID, booked.ID)
		readHistory()
		require.Equal(t, receipt.ID, reversal().ID)
	}
	disputes := cases()
	require.Len(t, disputes, 1)
	require.Equal(t, &charge.ID, disputes[0].PaymentID)
	require.Equal(t, &receipt.ID, disputes[0].ReversalPaymentID)
}

func ccbillOverlappingChargeback(t *testing.T) {
	for _, noticeFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "datalink-first", true: "webhook-first"}[noticeFirst], func(t *testing.T) {
			a := ccbillWebhookWorld(t)
			price := ccbillMemberPriceAt(t, a.alpha, 100_000_000)
			customer := customerOf(a.alice)
			accnum, subacc := ccbillAccount(t, a.alpha)
			const subscription, transaction = "0334455667788990011", "0812233445566778803"
			now := a.clock.Now().UTC().Truncate(time.Second)
			at := now.Add(-time.Hour)
			importLegacyCCBillVia(t, a, now, func(event string, fields map[string]any) (int, string) {
				fields["billedAmount"] = "100.00"
				return ccbillNoticeTo(t, a, accnum, subacc, event, fields)
			})(legacyCCBillMember(customer, price, subscription, transaction, now.Add(5*ccbillDay)))
			page, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			sale := page.Items[0]
			status, raw := ccbillNoticeTo(t, a, accnum, subacc, "Refund", map[string]any{
				"subscriptionId": subscription, "transactionId": transaction, "timestamp": at.Add(-time.Hour).Format(time.DateTime),
				"amount": "30.00", "currencyCode": "840",
			})
			require.Equal(t, http.StatusOK, status, raw)
			notice := func() {
				t.Helper()
				status, body := ccbillNoticeTo(t, a, accnum, subacc, "Chargeback", map[string]any{
					"subscriptionId": subscription, "transactionId": transaction, "timestamp": at.Format(time.DateTime),
					"amount": "100.00", "currencyCode": "840", "reason": "Fraudulent transaction", "cardType": "VISA",
				})
				require.Equal(t, http.StatusOK, status, body)
			}
			mid := a.alpha.MerchantID()
			ctx := merchant.WithID(t.Context(), mid)
			d := internalengine.Graph(a.engine).Runtime.DB
			read := func() {
				t.Helper()
				require.NoError(t, d.RunInMerchantConn(ctx, func(ctx context.Context) error {
					return ccbillrail.ApplyHistory(ctx, d, mid.UUID(), sale.PSPID.UUID(), []ccbill.DataLinkExportRow{
						{TransactionType: ccbill.DataLinkTxnChargeback, Fields: []string{"CHARGEBACK", accnum, subacc, subscription, at.Format(time.DateTime), "100.00"}},
					}, now)
				}))
			}
			if noticeFirst {
				notice()
				read()
			} else {
				read()
				payment, err := a.alpha.Payments().Get(t.Context(), sale.ID)
				require.NoError(t, err)
				require.Len(t, payment.Refunds, 1)
				require.Equal(t, billing.PaymentRefund, payment.Refunds[0].Kind)
				unbooked := incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", billing.IncidentOpen)
				require.Len(t, unbooked, 1)
				require.EqualValues(t, 1, unbooked[0].OpenItems)
				notice()
			}
			read()
			notice()
			caseRecord := disputeOf(t, a, sale.ID)
			require.Equal(t, billing.DisputeUnreported, caseRecord.Status)
			require.NotNil(t, caseRecord.ReversalPaymentID)
			require.Nil(t, caseRecord.RecoveryPaymentID)
			assertOverlappingDebit(t, a, sale.ID, *caseRecord.ReversalPaymentID)
			require.Empty(t, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", billing.IncidentOpen))
		})
	}
}
