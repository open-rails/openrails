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
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/db/gen"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/reconcile"
	riverjobs "github.com/open-rails/openrails/internal/river"
)

// What an import did not know of a CCBill subscription, CCBill's own records
// state: a charge or a signup names its price, a status read its signup and
// why it ended, DataLink's history read back a day at a time. Nothing is
// guessed, nothing recorded is overwritten, and nothing is written to CCBill.

const ccbillDay = 24 * time.Hour

// ccbillOption is one CCBill billing option of a product: amount in micros
// every days.
type ccbillOption struct {
	key, option  string
	amount       int64
	days         int
	initial      *int64
	initialHours *int
}

// ccbillOptions declares a product and its CCBill billing options as
// provider prices on the ccbill PSP.
func ccbillOptions(t *testing.T, client *openrails.Client, options ...ccbillOption) (billing.ProductID, map[string]billing.PriceID) {
	t.Helper()
	product, err := client.CreateProduct(t.Context(), billing.CreateProductParams{Key: "ccbill-member", DisplayName: "CCBill member", Entitlements: []string{"ccbill:member"}})
	require.NoError(t, err)
	prices := map[string]billing.PriceID{}
	for _, o := range options {
		price, err := client.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: product.ID, Key: o.key, PSP: "ccbill", RecurringBillingOptionID: o.option,
			Currency: "USD", UnitAmount: ptr(o.amount), BillingIntervalHours: ptr(o.days * 24), TrialUnitAmount: o.initial, TrialDurationHours: o.initialHours})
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
	cancelType string
	canceledAt *time.Time
	startKnown bool
	startedAt  time.Time
}

func ccbillSubscription(t *testing.T, w *world, ref string) ccbillRecovered {
	t.Helper()
	var r ccbillRecovered
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT s.id, p.public_id, COALESCE(s.cancel_type, ''), s.canceled_at, s.started_at IS NOT NULL, COALESCE(s.started_at, s.first_seen_at) FROM "+pgx.Identifier{w.schema, "subscriptions"}.Sanitize()+
		" s LEFT JOIN "+pgx.Identifier{w.schema, "prices"}.Sanitize()+" p ON p.merchant_id = s.merchant_id AND p.id = s.price_id"+
		" WHERE s.merchant_id = $1 AND s.rail = 'ccbill' AND s.rail_subscription_key = ltrim($2, '0')", w.alpha.MerchantID().UUID(), ref).
		Scan(&r.id, &r.price, &r.cancelType, &r.canceledAt, &r.startKnown, &r.startedAt))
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

// importCCBillBook imports CCBill members as a host's legacy book.
func importCCBillBook(t *testing.T, client *openrails.Client, asOf time.Time, subs ...billing.DeclaredSubscription) {
	t.Helper()
	book := billing.DeclaredBilling{AsOf: asOf, DefaultPSP: billing.PSPRef{Key: "ccbill"}, Subscriptions: subs}
	var want []string
	for _, s := range subs {
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: s.Customer})
		want = append(want, s.SourceID)
	}
	res, err := client.ImportBilling(t.Context(), book)
	require.NoError(t, err)
	require.ElementsMatch(t, want, res.Imported, "%v", res.Reasons)
}

// recoveryFleet runs the import's recovery read and what it queues, and no
// other job: nothing else reads the CCBill fixture.
func recoveryFleet(t *testing.T, w *world) *river.Client[pgx.Tx] {
	t.Helper()
	fleet := hostFleet(t, w, 2)
	fleet.PeriodicJobs().Clear()
	require.NoError(t, w.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
	queued, err := fleet.JobList(t.Context(), river.NewJobListParams().States(rivertype.JobStateAvailable, rivertype.JobStateScheduled, rivertype.JobStatePending, rivertype.JobStateRetryable).First(1000))
	require.NoError(t, err)
	recovery := 0
	for _, job := range queued.Jobs {
		if job.Kind == "openrails.import_recovery" {
			recovery++
			continue
		}
		_, err := fleet.JobCancel(t.Context(), job.ID)
		require.NoError(t, err)
	}
	require.Equal(t, 1, recovery, "the import queued its recovery read")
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
		// The import, and CCBill's first renewal after it, a cycle ago: a
		// payment is never dated ahead of the database's clock.
		now := a.clock.Now().UTC().Truncate(time.Second)
		first := now.Add(-30 * ccbillDay)
		paid := first.Add(time.Hour)
		// Legacy stored the product and the rebill date, never the price.
		importCCBillBook(t, a.alpha, first.Add(-time.Hour), billing.DeclaredSubscription{SourceID: "legacy-ccbill", Customer: alice, Product: product, Rail: "ccbill",
			RailSubscriptionID: "223344556600000101", StartedAt: first.Add(-20 * ccbillDay), PaidThrough: &paid})
		require.Nil(t, onlySubscription(t, a.alpha, alice).PriceID)

		ccbillRenewal(t, a, "0223344556600000101", "0912233445500000101", "19.00", first, 30)
		sub := onlySubscription(t, a.alpha, alice)
		require.NotNil(t, sub.PriceID, "CCBill's renewal names the price")
		require.Equal(t, prices["option-19"], *sub.PriceID, "19.00 USD every 30 days is one option; the quarterly one bills the amount every 90")
		require.EqualValues(t, 19_000_000, ccbillPayments(t, a.world, alice)["0912233445500000101"])
		id, price := sub.ID.UUID(), priceRow(t, a.world, prices["option-19"])
		require.Equal(t, 1, recoveryCount(t, a.world, "invoice_lines", "price_id = $2 AND amount = 19000000", price), "the renewal bills the price")
		require.Equal(t, 1, recoveryCount(t, a.world, "subscription_mrr", "subscription_id = $2 AND price_id = $3 AND mrr > 0", id, price), "its MRR is written")
		require.Equal(t, 1, recoveryCount(t, a.world, "reconciliation_findings", "finding_type = 'life.import.price_unknown' AND subject_key = $2 AND status = 'auto_fixed' AND resolved_at IS NOT NULL"+
			" AND evidence->>'price_id' = $3 AND evidence->'record'->>'transaction_id' = $4 AND evidence->'record'->>'source' = 'ccbill_renewal'",
			"subscription:"+id.String(), prices["option-19"].String(), "0912233445500000101"), "the renewal is the price's evidence")
		require.Equal(t, 1, recoveryCount(t, a.world, "provider_schedules", "subscription_id = $2 AND source_reference = 'ccbill_renewal:0912233445500000101' AND cadence_hours = 720", id),
			"the renewal states the schedule")

		// CCBill's next renewal bills the schedule the first one stated.
		next := now
		ccbillRenewal(t, a, "0223344556600000101", "0912233445500000102", "19.00", next, 30)
		require.EqualValues(t, 19_000_000, ccbillPayments(t, a.world, alice)["0912233445500000102"])
		require.Equal(t, 2, recoveryCount(t, a.world, "invoice_lines", "price_id = $2 AND amount = 19000000", price))
		sub = onlySubscription(t, a.alpha, alice)
		require.NotNil(t, sub.CurrentPeriodEndsAt)
		require.True(t, sub.CurrentPeriodEndsAt.After(next.Add(29*ccbillDay)), "paid through %s", sub.CurrentPeriodEndsAt)
		require.True(t, entitledTo(t, a.alpha, alice, "ccbill:member"))
	})

	t.Run("OR-J56-S02/a-ccbill-renewal-two-prices-bill-or-none-does-names-no-price", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		product, prices := ccbillOptions(t, a.alpha, ccbillOption{key: "option-a", option: "0000000111", amount: 19_000_000, days: 30},
			ccbillOption{key: "option-b", option: "0000000112", amount: 19_000_000, days: 30})
		alice, bob := customerOf(a.alice), customerOf(a.bob)
		now := a.clock.Now().UTC().Truncate(time.Second)
		paid := now.Add(time.Hour)
		importCCBillBook(t, a.alpha, now,
			billing.DeclaredSubscription{SourceID: "shared", Customer: alice, Product: product, Rail: "ccbill", RailSubscriptionID: "223344556600000111", StartedAt: now.Add(-20 * ccbillDay), PaidThrough: &paid},
			billing.DeclaredSubscription{SourceID: "unlisted", Customer: bob, Product: product, Rail: "ccbill", RailSubscriptionID: "223344556600000112", StartedAt: now.Add(-20 * ccbillDay), PaidThrough: &paid})

		ccbillRenewal(t, a, "0223344556600000111", "0912233445500000111", "19.00", now, 30)
		ccbillRenewal(t, a, "0223344556600000112", "0912233445500000112", "21.00", now, 30)
		for customer, amount := range map[billing.CustomerID]int64{alice: 19_000_000, bob: 21_000_000} {
			sub := onlySubscription(t, a.alpha, customer)
			require.Nil(t, sub.PriceID, "no single price bills it: the price stays unknown")
			require.Equal(t, 1, recoveryCount(t, a.world, "invoice_lines", "price_id IS NULL AND product_id = $2 AND amount = $3", product.UUID(), amount),
				"the renewal is the customer's payment at CCBill's amount on the product")
			require.NotNil(t, sub.CurrentPeriodEndsAt)
			require.True(t, sub.CurrentPeriodEndsAt.After(paid), "and extends access")
		}
		open := func(customer billing.CustomerID, like string) int {
			return recoveryCount(t, a.world, "reconciliation_findings", "finding_type = 'life.import.price_unknown' AND subject_key = $2 AND resolved_at IS NULL AND evidence->>'provider' LIKE $3",
				"subscription:"+onlySubscription(t, a.alpha, customer).ID.UUID().String(), like)
		}
		require.Equal(t, 1, open(alice, "%"+prices["option-a"].String()+"%"+prices["option-b"].String()+"%"), "the finding names the prices both billing it")
		require.Equal(t, 1, open(bob, "CCBill bills 21.00 USD every 30 days, and no price of the product on this PSP does%"))
		require.Zero(t, recoveryCount(t, a.world, "provider_schedules", "true"), "no schedule is inferred")
	})

	t.Run("OR-J56-S03/a-ccbill-status-read-states-the-start-and-why-it-ended-only-where-ccbill-says", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		w := newWorld(t, func(w *world) { declareCCBill(w, dataLink.URL()) })
		price := ccbillMemberPrice(t, w.alpha)
		now := w.clock.Now().UTC().Truncate(time.Second)
		ended, start := now.Add(-10*ccbillDay), now.Add(-100*ccbillDay)
		day := func(t time.Time) time.Time { return t.UTC().Truncate(ccbillDay) }
		member := func(ref string, started time.Time, end billing.DeclaredEnd) billing.DeclaredSubscription {
			return billing.DeclaredSubscription{SourceID: ref, Customer: billing.CustomerID(uuid.New()), Price: price, Rail: "ccbill", RailSubscriptionID: ref, StartedAt: started, End: &end}
		}
		unknown := billing.DeclaredEnd{At: ended, Reason: billing.EndUnknown}
		recordedCancel := now.Add(-30 * ccbillDay)
		runway := member("0223344556600000302", start, billing.DeclaredEnd{At: now.Add(-time.Hour), Reason: billing.EndUnknown})
		subs := []billing.DeclaredSubscription{
			member("0223344556600000301", start, unknown), runway, member("0223344556600000303", start, unknown), member("0223344556600000304", start, unknown),
			member("0223344556600000305", start, unknown), member("0223344556600000306", start, unknown), member("0223344556600000307", time.Time{}, unknown),
			member("0223344556600000308", time.Time{}, billing.DeclaredEnd{At: ended, Reason: billing.EndUserCanceled, CanceledAt: &recordedCancel}),
		}
		// CCBill's records, as its API guide documents a status read.
		for _, s := range []ccbillmock.Status{
			{SubscriptionID: "0223344556600000301", Status: 0, Recurring: true, Signup: start, Expires: ended, Rebills: 2, Chargebacks: 1},
			{SubscriptionID: "0223344556600000302", Status: 1, Recurring: true, Signup: start, Cancel: now.Add(-5 * ccbillDay), Expires: now.Add(10 * ccbillDay)},
			{SubscriptionID: "0223344556600000303", Status: 0, Recurring: true, Signup: start, Cancel: now.Add(-20 * ccbillDay), Expires: ended},
			{SubscriptionID: "0223344556600000304", Status: 0, Recurring: true, Signup: start, Cancel: ended, Expires: ended},
			{SubscriptionID: "0223344556600000305", Status: 0, Recurring: true, Signup: start, Expires: ended},
			{SubscriptionID: "0223344556600000306", Status: 0, Recurring: true, Signup: start, Cancel: now.Add(-20 * ccbillDay), Expires: ended, Refunds: 1},
			{SubscriptionID: "0223344556600000307", Status: 0, Recurring: true, Signup: now.Add(-200 * ccbillDay), Cancel: now.Add(-20 * ccbillDay), Expires: ended},
			{SubscriptionID: "0223344556600000308", Status: 0, Recurring: true, Signup: now.Add(-150 * ccbillDay), Expires: ended, Chargebacks: 2},
		} {
			dataLink.SetStatus(s)
		}
		importCCBillBook(t, w.alpha, now, subs...)
		accessBefore := entitledTo(t, w.alpha, runway.Customer, "ccbill:member")

		fleet := recoveryFleet(t, w)
		require.Eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.import_recovery").States(rivertype.JobStateCompleted))
			require.NoError(t, err)
			return len(jobs.Jobs) == 1
		}, 30*time.Second, 20*time.Millisecond, "the import's recovery reads CCBill's status")

		chargeback := ccbillSubscription(t, w, "0223344556600000301")
		require.Equal(t, "unknown", chargeback.cancelType, "the status read counts a chargeback but dates none: it may be an earlier period's")
		require.Nil(t, chargeback.canceledAt)
		for ref, canceled := range map[string]time.Time{"0223344556600000302": now.Add(-5 * ccbillDay), "0223344556600000303": now.Add(-20 * ccbillDay), "0223344556600000307": now.Add(-20 * ccbillDay)} {
			s := ccbillSubscription(t, w, ref)
			require.Equal(t, "user", s.cancelType, "%s: the member canceled", ref)
			require.NotNil(t, s.canceledAt, ref)
			require.True(t, s.canceledAt.Equal(day(canceled)), "%s: decided on CCBill's cancel date, %s", ref, s.canceledAt)
		}
		for _, ref := range []string{"0223344556600000304", "0223344556600000305", "0223344556600000306"} {
			s := ccbillSubscription(t, w, ref)
			require.Equal(t, "unknown", s.cancelType, "%s: a cancel on its expiry day, no cancel, or one beside a refund says only that it ended", ref)
			require.Nil(t, s.canceledAt, ref)
		}
		started := ccbillSubscription(t, w, "0223344556600000307")
		require.True(t, started.startedAt.Equal(now.Add(-200*ccbillDay)), "CCBill's signup is its start: %s", started.startedAt)
		recorded := ccbillSubscription(t, w, "0223344556600000308")
		require.True(t, recorded.startKnown)
		require.Equal(t, "user", recorded.cancelType, "a reason its source recorded is kept")
		require.NotNil(t, recorded.canceledAt)
		require.True(t, recorded.canceledAt.Equal(recordedCancel), "and its decision: %s", recorded.canceledAt)
		causes := map[string]string{"0223344556600000301": "unknown", "0223344556600000303": "canceled", "0223344556600000305": "unknown"}
		for ref, cause := range causes {
			require.Equal(t, 1, recoveryCount(t, w, "subscription_mrr", "subscription_id = $2 AND cause = $3", ccbillSubscription(t, w, ref).id, cause), "%s: its churn is %s", ref, cause)
		}
		require.Equal(t, accessBefore, entitledTo(t, w.alpha, runway.Customer, "ccbill:member"), "a recovered reason changes no access")
		require.Empty(t, dataLink.Mutations(), "nothing is written to CCBill")
		require.Empty(t, historyReads(dataLink), "no price or start waits: DataLink's history is not read")
	})

	t.Run("OR-J56-S04/ccbill-datalink-history-names-prices-and-reasons-read-back-to-the-earliest-start-waiting", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		w := newWorld(t, func(w *world) { declareCCBill(w, dataLink.URL()) })
		product, prices := ccbillOptions(t, w.alpha, ccbillOption{key: "option-1495", option: "0000000401", amount: 14_950_000, days: 30},
			ccbillOption{key: "option-19", option: "0000000402", amount: 19_000_000, days: 30}, ccbillOption{key: "option-19-quarterly", option: "0000000403", amount: 19_000_000, days: 90},
			ccbillOption{key: "option-23", option: "0000000404", amount: 23_000_000, days: 30})
		now := w.clock.Now().UTC().Truncate(time.Second)
		member := func(ref string, started, ended time.Time) billing.DeclaredSubscription {
			return billing.DeclaredSubscription{SourceID: ref, Customer: billing.CustomerID(uuid.New()), Product: product, Rail: "ccbill", RailSubscriptionID: ref, StartedAt: started,
				End: &billing.DeclaredEnd{At: ended, Reason: billing.EndUnknown}}
		}
		deep := now.Add(-50 * ccbillDay)
		importCCBillBook(t, w.alpha, now,
			member("0223344556600000401", now.Add(-40*ccbillDay), now.Add(-5*ccbillDay)),
			member("0223344556600000402", now.Add(-6*ccbillDay), now.Add(-2*ccbillDay)),
			member("0223344556600000403", now.Add(-30*ccbillDay), now.Add(-5*ccbillDay)),
			member("0223344556600000404", now.Add(-20*ccbillDay), now.Add(-2*ccbillDay)),
			member("0223344556600000405", now.Add(-35*ccbillDay), now.Add(-8*ccbillDay)),
			member("0223344556600000406", deep, now.Add(-45*ccbillDay)),
			member("0223344556600000407", now.Add(-40*ccbillDay), now.Add(-2*ccbillDay)))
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
		require.Eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.ccbill_history").States(rivertype.JobStateCompleted))
			require.NoError(t, err)
			return len(jobs.Jobs) == 1
		}, 60*time.Second, 50*time.Millisecond, "DataLink's history is read back")

		priced := func(ref string) *string { return ccbillSubscription(t, w, ref).price }
		require.NotNil(t, priced("0223344556600000401"))
		require.Equal(t, prices["option-23"].String(), *priced("0223344556600000401"), "one option bills 23.00")
		require.NotNil(t, priced("0223344556600000402"))
		require.Equal(t, prices["option-19"].String(), *priced("0223344556600000402"), "the signup's 30 days name the monthly option")
		require.Nil(t, priced("0223344556600000403"), "a rebill's 19.00 two options bill names neither")
		shared := ccbillSubscription(t, w, "0223344556600000403")
		require.Equal(t, 1, recoveryCount(t, w, "reconciliation_findings", "finding_type = 'life.import.price_unknown' AND subject_key = $2 AND resolved_at IS NULL AND evidence->>'provider' LIKE $3",
			"subscription:"+shared.id.String(), "%"+prices["option-19"].String()+"%"+prices["option-19-quarterly"].String()+"%"))
		charged := ccbillSubscription(t, w, "0223344556600000404")
		require.Equal(t, "chargeback", charged.cancelType)
		require.NotNil(t, charged.canceledAt)
		require.True(t, charged.canceledAt.Equal(now.Add(-2*ccbillDay-2*time.Hour)), "dated by the chargeback: %s", charged.canceledAt)
		require.Equal(t, "unknown", ccbillSubscription(t, w, "0223344556600000407").cancelType, "a chargeback dated before its last paid period is not why it ended")
		canceled := ccbillSubscription(t, w, "0223344556600000405")
		require.Equal(t, "user", canceled.cancelType, "a cancel before the paid time ran out is the member's")
		require.True(t, canceled.canceledAt.Equal(now.Add(-20*ccbillDay).Truncate(ccbillDay)), "on its cancel date: %s", canceled.canceledAt)
		require.Nil(t, priced("0223344556600000406"))
		requireReadBack(t, historyReads(dataLink), now, deep.Add(-ccbillDay))
		require.Empty(t, dataLink.Mutations(), "nothing is written to CCBill")
		require.Empty(t, dataLink.Unexpected())
	})

	t.Run("OR-J56-S05/a-live-ccbill-accounts-history-is-read-a-day-an-hour-after-current-state-and-resumes", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		// Its own account: DataLink's hour is the account's.
		account := fmt.Sprintf("%06d", 100000+rand.IntN(900000))
		w := newWorld(t, func(w *world) { declareCCBillAccount(w, account, dataLink.URL()) })
		dataLink.SetClock(w.clock.Now)
		product, prices := ccbillOptions(t, w.alpha, ccbillOption{key: "option-1495", option: "0000000501", amount: 14_950_000, days: 30},
			ccbillOption{key: "option-23", option: "0000000502", amount: 23_000_000, days: 30})
		now := w.clock.Now().UTC().Truncate(time.Second)
		member := func(ref string, started time.Time) billing.DeclaredSubscription {
			return billing.DeclaredSubscription{SourceID: ref, Customer: billing.CustomerID(uuid.New()), Product: product, Rail: "ccbill", RailSubscriptionID: ref, StartedAt: started,
				End: &billing.DeclaredEnd{At: now.Add(-time.Hour), Reason: billing.EndUnknown}}
		}
		importCCBillBook(t, w.alpha, now, member("0223344556600000501", now.Add(-2*ccbillDay)), member("0223344556600000502", now.Add(-4*ccbillDay)),
			member("0223344556600000503", now.Add(-2*ccbillDay)))
		dataLink.AddRebill(ccbillmock.Rebill{SubscriptionID: "0223344556600000501", TransactionID: "0912233445500000501", At: now.Add(-30 * time.Hour), Amount: "23.00"})
		dataLink.AddRebill(ccbillmock.Rebill{SubscriptionID: "0223344556600000502", TransactionID: "0912233445500000502", At: now.Add(-3*ccbillDay - 5*time.Hour), Amount: "14.95"})

		rt := embedded.Graph(w.engine).Runtime
		psps, err := w.alpha.ListPSPs(t.Context(), billing.PSPListParams{})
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
			return &riverjobs.CCBillHistoryWorker{DB: rt.DB, Clock: w.clock, Pulls: reconcile.MerchantFetcherBuilder{Config: rt.Config, Endpoints: rt.ProviderEndpoints, Merchants: rt.Merchants,
				DB: rt.DB, NMIClients: rt.NMIClients, DataLinkPacing: rt.DataLinkPacing(), WireDataLink: liveDataLink, Log: slog.Default()}}
		}
		step := func(worker *riverjobs.CCBillHistoryWorker) time.Duration {
			t.Helper()
			err := worker.Work(t.Context(), &river.Job[riverjobs.CCBillHistoryArgs]{JobRow: &rivertype.JobRow{}, Args: riverjobs.CCBillHistoryArgs{MerchantID: mid, PSPID: psp}})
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
		require.Nil(t, ccbillSubscription(t, w, "0223344556600000503").price)
		// Four days: the one before the earliest start still waiting is never
		// read once the member who started then is priced.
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
		w := newWorld(t, func(w *world) { declareCCBillAccount(w, account, dataLink.URL()) })
		dataLink.SetClock(w.clock.Now)
		product, prices := ccbillOptions(t, w.alpha, ccbillOption{key: "option-1495", option: "0000000601", amount: 14_950_000, days: 30},
			ccbillOption{key: "option-23", option: "0000000602", amount: 23_000_000, days: 30})
		now := w.clock.Now().UTC().Truncate(time.Second)
		start, paid := now.Add(-40*ccbillDay), now.Add(2*ccbillDay)
		const ref, rebill = "0223344556600000601", "0912233445500000601"
		importCCBillBook(t, w.alpha, now, billing.DeclaredSubscription{SourceID: "live", Customer: billing.CustomerID(uuid.New()), Product: product, Rail: "ccbill",
			RailSubscriptionID: ref, StartedAt: start, PaidThrough: &paid})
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
		require.Equal(t, 1, recoveryCount(t, w, "reconciliation_findings", "finding_type = 'life.import.price_unknown' AND subject_key = $2 AND status = 'auto_fixed'"+
			" AND evidence->'record'->>'source' = 'ccbill_datalink_rebill' AND evidence->'record'->>'transaction_id' = $3", "subscription:"+sub.id.String(), rebill))
		require.Empty(t, dataLink.Mutations(), "nothing is written to CCBill")
	})

	t.Run("OR-J56-S07/a-ccbill-cancel-callback-is-the-members-only-where-ccbill-dates-it-inside-the-paid-period", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		now := a.clock.Now().UTC().Truncate(time.Second)
		paid, lapsed := now.Add(5*ccbillDay), now.Add(-time.Hour)
		inside, after, failed, expired := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		land := importLegacyCCBill(t, a.alpha, now)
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
		kind := func(customer billing.CustomerID) string {
			t.Helper()
			sub := onlySubscription(t, a.alpha, customer)
			require.Equal(t, billing.SubscriptionCanceled, sub.Status)
			require.NotNil(t, sub.CancelType)
			return *sub.CancelType
		}
		// CCBill names no member's reason: only its dates say whose a cancel was.
		notice("Cancellation", "0223344556600000701", map[string]any{"reason": "user", "source": "webAdmin", "timestamp": now.Format(time.DateTime)})
		notice("Cancellation", "0223344556600000702", map[string]any{"reason": "user", "source": "webAdmin", "timestamp": now.Format(time.DateTime)})
		notice("Cancellation", "0223344556600000703", map[string]any{"reason": "Failed Rebill", "source": "webAdmin", "timestamp": now.Format(time.DateTime)})
		notice("Expiration", "0223344556600000704", map[string]any{"timestamp": now.Format(time.DateTime)})
		require.Equal(t, "user", kind(inside), "CCBill dates it before the paid time ran out: no rebill was due")
		require.True(t, entitledTo(t, a.alpha, inside, "ccbill:member"), "the member keeps the paid period")
		require.Equal(t, "unknown", kind(after), "dated after the paid time ran out, it may be CCBill's failed-rebill cancel")
		require.Equal(t, "expired", kind(failed), "CCBill states a failed rebill")
		require.False(t, entitledTo(t, a.alpha, failed, "ccbill:member"))
		require.Equal(t, "unknown", kind(expired), "an expiry names no cause")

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
		w := newWorld(t, func(w *world) {
			declareCCBill(w, dataLink.URL())
			// Lifecycle repairs need full writes: the merchant's refresh then
			// reads its unverified rows too.
			w.posture = "full"
		})
		armWorldDestructive(t, w, true)
		price := ccbillMemberPrice(t, w.alpha)
		now := w.clock.Now().UTC().Truncate(time.Second)
		lapsed, paid := now.Add(-48*time.Hour), now.Add(10*ccbillDay)
		late, gone, member := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		land := importLegacyCCBill(t, w.alpha, now)
		land(legacyCCBillMember(late, price, "0223344556600000801", "0812233445500000801", lapsed))
		land(legacyCCBillMember(gone, price, "0223344556600000802", "0812233445500000802", lapsed))
		land(legacyCCBillMember(member, price, "0223344556600000803", "0812233445500000803", paid))
		// None of their webhooks came. CCBill's rows: a cancel after the paid
		// time ran out, an expiry with no cancel, and a cancel inside it.
		dataLink.AddCancellation(ccbillmock.Cancellation{SubscriptionID: "0223344556600000801", At: now.Add(-30 * time.Minute), Expires: lapsed})
		dataLink.AddExpiry(ccbillmock.Expiry{SubscriptionID: "0223344556600000802", Expires: lapsed})
		dataLink.AddCancellation(ccbillmock.Cancellation{SubscriptionID: "0223344556600000803", At: now.Add(-2 * time.Hour), Expires: paid})
		fleet := hostFleet(t, w)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, w.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
		require.NoError(t, fleet.Start(t.Context()))
		refreshMerchant(t, fleet, w.alpha.MerchantID().UUID())

		kind := func(customer billing.CustomerID) string {
			t.Helper()
			sub := onlySubscription(t, w.alpha, customer)
			require.Equal(t, billing.SubscriptionCanceled, sub.Status, "the pull lands the end")
			require.NotNil(t, sub.CancelType)
			return *sub.CancelType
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
		w := newWorld(t, func(w *world) { declareCCBill(w, dataLink.URL()) })
		product, prices := ccbillOptions(t, w.alpha, ccbillOption{key: "option-19", option: "0000000901", amount: 19_000_000, days: 30},
			ccbillOption{key: "option-23", option: "0000000902", amount: 23_000_000, days: 30})
		now := w.clock.Now().UTC().Truncate(time.Second)
		member := func(ref string, ended time.Time) billing.DeclaredSubscription {
			return billing.DeclaredSubscription{SourceID: ref, Customer: billing.CustomerID(uuid.New()), Product: product, Rail: "ccbill", RailSubscriptionID: ref,
				End: &billing.DeclaredEnd{At: ended, Reason: billing.EndUnknown}}
		}
		// Their source recorded neither start nor price: the import counts
		// each from the latest evidence it holds, its end.
		importCCBillBook(t, w.alpha, now, member("0223344556600000901", now.Add(-10*ccbillDay)), member("0223344556600000902", now.Add(-5*ccbillDay)))
		require.False(t, ccbillSubscription(t, w, "0223344556600000901").startKnown)
		// CCBill's signup of one lies long before that placeholder; DataLink
		// holds nothing of the other.
		signed := now.Add(-60 * ccbillDay)
		dataLink.AddSignup(ccbillmock.Signup{SubscriptionID: "0223344556600000901", Username: "member901", Email: "member901@critical.invalid", At: signed,
			Initial: "19.00", InitialDays: 30, Recurring: "19.00", RecurringDays: 30})

		fleet := recoveryFleet(t, w)
		require.Eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.ccbill_history").States(rivertype.JobStateCompleted))
			require.NoError(t, err)
			return len(jobs.Jobs) == 1
		}, 3*time.Minute, 100*time.Millisecond, "DataLink's history is read back")

		found := ccbillSubscription(t, w, "0223344556600000901")
		require.True(t, found.startKnown, "its signup, before the import's evidence, is found")
		require.True(t, found.startedAt.Equal(signed), "started %s", found.startedAt)
		require.NotNil(t, found.price)
		require.Equal(t, prices["option-19"].String(), *found.price)
		lost := ccbillSubscription(t, w, "0223344556600000902")
		require.False(t, lost.startKnown, "DataLink holds no signup of it: its start stays unknown")
		require.Nil(t, lost.price)
		// The read ends where DataLink's history does: 400 days with no row
		// before the earliest day it answered with one.
		requireReadBack(t, historyReads(dataLink), now, signed.Add(-400*ccbillDay))
		require.Empty(t, dataLink.Mutations(), "nothing is written to CCBill")
		require.Empty(t, dataLink.Unexpected())
	})
}
