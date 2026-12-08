//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/service"
)

// A credit allowance ("100 CREDITS of API usage a week while holding Pro")
// issues each of a customer's own windows it uses one free wallet grant in
// its unit, holding the most the customer's levels gave it in the window and
// lapsing a few minutes after the window ends. The customer's own read or a
// spend of the wallet issues the current window; usage priced in the unit
// issues the window it fell in when it posts, which falls due as the window
// ends. Views, gates and staff or host reads count the credit still owed,
// and an ended window's only for its usage, and write nothing; a customer
// that never uses its wallet has no rows.

// apiCredits is 100 credits of API calls a week with Pro, 300 with Max; a
// call costs a credit.
const apiCredits = `schema_version: 1
meters:
  calls: {event_type: api, value_property: calls, aggregation: sum}
allowances:
  api-credits: {usage_period: {interval: "1 week"}, amount: "0 CREDITS", levels: [{entitlement: pro, amount: "100 CREDITS"}, {entitlement: max, amount: "300 CREDITS"}]}
products:
  pro: {display_name: Pro, entitlements: [pro]}
  max: {display_name: Max, entitlements: [max]}
  api:
    display_name: API
    prices:
      calls: {kind: metered, currency: CREDITS, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: '1 CREDITS'}}}}
`

// dollarCredits is apiCredits in dollars: Pro's week holds $25 and a call
// costs $1.
const dollarCredits = `schema_version: 1
meters:
  calls: {event_type: api, value_property: calls, aggregation: sum}
allowances:
  api-credits: {usage_period: {interval: "1 week"}, amount: "0 USD", levels: [{entitlement: pro, amount: "25 USD"}]}
products:
  pro: {display_name: Pro, entitlements: [pro]}
  api:
    display_name: API
    prices:
      calls: {kind: metered, currency: USD, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: '1 USD'}}}}
`

// credit is one credit in CREDITS' native units.
var credit = amount("1 CREDITS")

// creditsWorld is a world on calendar months declaring doc, its clock nine
// hours into a week of sundayMorning's (from Sunday 04:00) that ends in its
// month; week is that week's start. Its customers (creditCustomer) have
// sundayMorning's windows, so the week is each one's own.
func creditsWorld(t *testing.T, doc string) (*world, time.Time) {
	t.Helper()
	w := newWorld(t, calendarMonths)
	week := weekInMonth(t, w, sundayMorning)
	w.clock.advanceTo(week.Add(9 * time.Hour))
	applyAllowances(t, w.alpha, doc)
	return w, week
}

// creditCustomer is a new customer with sundayMorning's windows: weeks from
// Sunday 04:00, days from 04:00.
func creditCustomer() billing.CustomerID { return phaseTwin(sundayMorning) }

// twinPeriods is what every phase the suite places repeats within: a week's
// 168 hours, a month's 672, 60 and 90 days' 1,440 and 2,160, and five
// hours' 300 minutes.
const twinPeriods = 151200

// phaseTwin is a new customer whose windows are as's: its phase agrees
// with as's in every period from a minute to 90 days.
func phaseTwin(as billing.CustomerID) billing.CustomerID {
	want := allowances.PhaseOf(as.UUID()) % twinPeriods
	for {
		if c := uuid.New(); allowances.PhaseOf(c)%twinPeriods == want {
			return billing.CustomerID(c)
		}
	}
}

// weekInMonth is the start of the customer's first week after the clock
// that ends in the month it starts in.
func weekInMonth(t *testing.T, w *world, customer billing.CustomerID) time.Time {
	t.Helper()
	week := nextReset(t, w, customer, "1 week")
	for week.AddDate(0, 0, 7).Month() != week.Month() {
		week = week.AddDate(0, 0, 7)
	}
	return week
}

// callUse is n API calls of a customer's, priced in credits.
func callUse(customer billing.CustomerID, id string, n int64) billing.UsageEvent {
	return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: walletUnit, EventType: "api",
		Properties: billing.UsageProperties{"calls": n}, Source: "critical", ID: id}
}

// creditsLineOf is the customer's CREDITS balance line as a gate's view of
// its API calls reads it, on a stream the gate mints at the world's clock:
// a scenario months ahead of the wall still mints a current one.
func creditsLineOf(t *testing.T, w *world, customer billing.CustomerID) billing.ViewAllowance {
	t.Helper()
	return balanceLineOf(t, w, streamMintedAt(w.clock.Now()), billing.ViewParams{CustomerID: customer, Invoker: customer.String(), Currency: walletUnit, EventType: ptr("api")})
}

// ownRead is the customer's own read of its account, as GET /v1/me runs it:
// it issues what the customer's credit allowances owe, as no staff or host
// read does.
func ownRead(t *testing.T, w *world, customer billing.CustomerID) {
	t.Helper()
	require.NoError(t, ownReadIn(t.Context(), w, customer, false))
}

// ownReadIn is ownRead under ctx; with allowances, the customer's own read
// of its allowances (GET /v1/me/allowances).
func ownReadIn(ctx context.Context, w *world, customer billing.CustomerID, allowances bool) error {
	g := internalengine.Graph(w.engine)
	svc, err := service.New(g.Runtime.Log, g.Runtime)
	if err != nil {
		return err
	}
	return g.Runtime.DB.RunInMerchantConn(merchant.WithID(ctx, w.alpha.MerchantID()), func(ctx context.Context) error {
		if allowances {
			_, err := svc.ListMyAllowances(ctx, customer)
			return err
		}
		_, err := svc.GetCustomerAccount(ctx, customer)
		return err
	})
}

// issuedCredit is a grant a credit allowance issued, as the books hold it.
type issuedCredit struct {
	sourceID          string
	amount, remaining int64
	startsAt          time.Time
	endsAt            *time.Time
	spent, expired    int64
	priority, funding string
}

// issuedCredits are the grants the customer's credit allowances issued,
// oldest window first, read from the books without a read that issues.
func issuedCredits(t *testing.T, w *world, customer billing.CustomerID) []issuedCredit {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT g.source_id, g.amount, g.remaining, g.effective_at, g.expires_at, g.priority::text, g.funding_source,"+
		" COALESCE((SELECT -sum(x.amount) FROM "+booksTable(w, "credit_transactions")+" x WHERE x.merchant_id = g.merchant_id AND x.grant_id = g.id AND x.type = 'spend'), 0),"+
		" COALESCE((SELECT -sum(x.amount) FROM "+booksTable(w, "credit_transactions")+" x WHERE x.merchant_id = g.merchant_id AND x.grant_id = g.id AND x.type = 'expire'), 0)"+
		" FROM "+booksTable(w, "credit_grants")+" g WHERE g.merchant_id = $1 AND g.customer_id = $2 AND g.source = 'allowance' ORDER BY g.effective_at, g.created_at",
		w.alpha.MerchantID().UUID(), customer.UUID())
	require.NoError(t, err)
	defer rows.Close()
	var out []issuedCredit
	for rows.Next() {
		var g issuedCredit
		require.NoError(t, rows.Scan(&g.sourceID, &g.amount, &g.remaining, &g.startsAt, &g.endsAt, &g.priority, &g.funding, &g.spent, &g.expired))
		g.startsAt = g.startsAt.UTC()
		out = append(out, g)
	}
	require.NoError(t, rows.Err())
	return out
}

// walletRows counts the customer's wallet grants and wallets.
func walletRows(t *testing.T, w *world, customer billing.CustomerID) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT (SELECT count(*) FROM "+booksTable(w, "credit_grants")+" WHERE merchant_id = $1 AND customer_id = $2)"+
		" + (SELECT count(*) FROM "+booksTable(w, "credit_balances")+" WHERE merchant_id = $1 AND customer_id = $2)", w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&n))
	return n
}

// requireWeek checks a grant is a free week's credit from start: its source
// names the allowance and the week, it is spent before paid grants, and it
// lapses at the week's end.
func requireWeek(t *testing.T, g issuedCredit, start time.Time, amount int64) {
	t.Helper()
	require.Equal(t, "allowance:api-credits:"+start.UTC().Format(time.RFC3339), g.sourceID)
	require.True(t, g.startsAt.Equal(start), "effective at the week's start: %s", g.startsAt)
	require.NotNil(t, g.endsAt)
	require.True(t, g.endsAt.Equal(start.AddDate(0, 0, 7)), "expiring at the week's end: %s", g.endsAt)
	require.EqualValues(t, amount, g.amount)
	require.Equal(t, "1", g.priority, "a free grant's priority")
	require.Equal(t, "grant", g.funding)
}

// Each parent's scenarios build their own worlds: several parents keep each
// under the runner's few minutes.
func TestCreditAllowanceWindows(t *testing.T) {
	t.Run("OR-J23-S128/a-credit-allowance-issues-its-weeks-grant-at-the-customers-own-first-read", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		require.Zero(t, walletRows(t, w, customer), "holding Pro writes nothing")
		w.clock.Advance(48 * time.Hour)

		ownRead(t, w, customer)
		held := grants(t, w.alpha, customer, walletUnit)
		require.Len(t, held, 1)
		g := held[0]
		require.Equal(t, decCredits(100*credit), g.Amount)
		require.Equal(t, decCredits(100*credit), g.RemainingAmount)
		require.Equal(t, 1, g.Priority)
		require.Equal(t, billing.CreditFundingGrant, g.FundingSource)
		require.Equal(t, catalog.Decimal("0"), g.PaidAmount)
		require.Equal(t, billing.CreditGrantActive, g.Status)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1)
		requireWeek(t, issued[0], week, 100*credit)

		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		require.Len(t, grants(t, w.alpha, customer, walletUnit), 1, "reading again issues nothing")
		require.Equal(t, decCredits(100*credit), creditsAllowance(t, w, customer).Capacity)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S129/the-next-week-the-customers-own-read-issues-a-fresh-weeks-grant", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		w.clock.advanceTo(week.AddDate(0, 0, 8).Add(10 * time.Hour))

		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 2)
		requireWeek(t, issued[0], week, 100*credit)
		requireWeek(t, issued[1], week.AddDate(0, 0, 7), 100*credit)
		require.EqualValues(t, 100*credit, issued[0].expired, "last week's lapsed")
		booksAudited(t, w)
	})

	t.Run("OR-J23-S130/what-a-week-leaves-lapses-at-its-end", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		ownRead(t, w, customer)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s130-calls", 30))
		walletBalance(t, w.alpha, customer, 70*credit, 30*credit, 100*credit)
		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(time.Hour))

		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 2)
		require.EqualValues(t, 30*credit, issued[0].spent, "the week's calls drew its grant")
		require.EqualValues(t, 70*credit, issued[0].expired, "the rest lapsed at its end")
		requireWeek(t, issued[1], week.AddDate(0, 0, 7), 100*credit)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S184/a-read-after-a-week-ends-never-counts-its-leftover-credit-beside-the-next-weeks", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		unread, early := creditCustomer(), creditCustomer()
		for _, c := range []billing.CustomerID{unread, early} {
			grantAllowanceProduct(t, w.alpha, c, "pro", 24*60)
			ownRead(t, w, c)
			settleUsage(t, w.alpha, newStream(), callUse(c, "s184-"+c.String(), 30))
		}

		// A minute into the next week early's own read issues it and posts
		// the first week's calls against the first week's grant, which keeps
		// its 70 until its fold delay passes.
		second := week.AddDate(0, 0, 7)
		w.clock.advanceTo(second.Add(time.Minute))
		ownRead(t, w, early)
		require.Len(t, issuedCredits(t, w, early), 2)

		// An hour in no pass has run. Staff and gate reads count the first
		// week only for the calls it still pays (unread's 30, early's none)
		// beside the new week's 100.
		w.clock.advanceTo(second.Add(time.Hour))
		walletBalance(t, w.alpha, unread, 100*credit, 30*credit, 130*credit)
		walletBalance(t, w.alpha, early, 100*credit, 0, 100*credit)
		for _, c := range []billing.CustomerID{unread, early} {
			require.Equal(t, decCredits(100*credit), creditsLineOf(t, w, c).Remaining, "a view counts the same")
			require.Zero(t, issuedCredits(t, w, c)[0].expired, "the reads wrote nothing")
		}

		// Each one's own read lapses the 70, though early owes nothing.
		for _, c := range []billing.CustomerID{unread, early} {
			ownRead(t, w, c)
			walletBalance(t, w.alpha, c, 100*credit, 0, 100*credit)
			issued := issuedCredits(t, w, c)
			require.Len(t, issued, 2)
			require.EqualValues(t, 30*credit, issued[0].spent)
			require.EqualValues(t, 70*credit, issued[0].expired)
		}
		booksAudited(t, w)
	})

	t.Run("OR-J23-S185/ended-credit-windows-two-or-more-windows-old-and-customer-lists-match-wallet-reads", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		stale, idle, lost, gateOnly, unopened := creditCustomer(), creditCustomer(), creditCustomer(), creditCustomer(), creditCustomer()

		// Week 1 setup: stale has an issued grant plus 30 unposted calls;
		// idle has an issued grant with no calls; lost has an issued grant
		// whose Pro access lasts only one week; gateOnly has 30 unposted calls
		// and never opened its wallet.
		for _, c := range []billing.CustomerID{stale, idle, gateOnly} {
			grantAllowanceProduct(t, w.alpha, c, "pro", 24*60)
		}
		grantAllowanceProduct(t, w.alpha, lost, "pro", 24*7)
		for _, c := range []billing.CustomerID{stale, idle, lost} {
			ownRead(t, w, c)
		}
		settleUsage(t, w.alpha, newStream(), callUse(stale, "s185-stale", 30))
		settleUsage(t, w.alpha, newStream(), callUse(gateOnly, "s185-gate", 30))

		// Advance two full weeks into week 3 with no billing pass run.
		// Week 1's grants are now two windows old and still unswept in Postgres.
		third := week.AddDate(0, 0, 14)
		w.clock.advanceTo(third.Add(time.Hour))
		grantAllowanceProduct(t, w.alpha, unopened, "pro", 24*30)

		listed := listedCreditsWallets(t, w)
		creditReadsAgree(t, w, listed, stale, 100*credit, 30*credit, 130*credit, "two-window-old grant counted only for its 30 pending calls beside week 3")
		creditReadsAgree(t, w, listed, idle, 100*credit, 0, 100*credit, "two-window-old unused grant excluded beside week 3")
		creditReadsAgree(t, w, listed, lost, 0, 0, 0, "two-window-old grant with no current entitlement excluded")
		creditReadsAgree(t, w, listed, gateOnly, 100*credit, 30*credit, 130*credit, "two-window-old unissued stamped window covers its own 30 calls")
		creditReadsAgree(t, w, listed, unopened, 100*credit, 0, 100*credit, "unopened customer counts current-window allowance")
		for _, c := range []billing.CustomerID{stale, idle, lost} {
			require.Zero(t, issuedCredits(t, w, c)[0].expired, "staff and view reads wrote nothing")
		}
		require.Empty(t, issuedCredits(t, w, gateOnly), "reads wrote nothing for gateOnly")
		require.Empty(t, issuedCredits(t, w, unopened), "reads wrote nothing for unopened")

		// Each customer's own read lapses its two-window-old grant, even lost
		// which owes nothing in week 3.
		ownRead(t, w, idle)
		issuedIdle := issuedCredits(t, w, idle)
		require.Len(t, issuedIdle, 2)
		require.EqualValues(t, 100*credit, issuedIdle[0].expired)
		requireWeek(t, issuedIdle[1], third, 100*credit)

		ownRead(t, w, lost)
		issuedLost := issuedCredits(t, w, lost)
		require.Len(t, issuedLost, 1)
		require.EqualValues(t, 100*credit, issuedLost[0].expired)
		walletBalance(t, w.alpha, lost, 0, 0, 0)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S186/three-ended-weeks-each-pay-only-their-own-pending-calls-in-every-read", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		spread, single, steady := creditCustomer(), creditCustomer(), creditCustomer()
		for _, c := range []billing.CustomerID{spread, single, steady} {
			grantAllowanceProduct(t, w.alpha, c, "pro", 24*60)
			ownRead(t, w, c)
		}
		settleUsage(t, w.alpha, newStream(), callUse(single, "s186-single", 30))

		// spread's and steady's second weeks issue a minute in, before the
		// first's lapse; spread's third week never issues. steady issues each
		// week and lapses the one before.
		second, third, fourth := week.AddDate(0, 0, 7), week.AddDate(0, 0, 14), week.AddDate(0, 0, 21)
		w.clock.advanceTo(second.Add(time.Minute))
		ownRead(t, w, spread)
		ownRead(t, w, steady)
		w.clock.advanceTo(third.Add(time.Minute))
		ownRead(t, w, steady)

		// In the third week spread's calls of each week sync, the first two
		// weeks' late: 10, 40 and 70 calls.
		w.clock.advanceTo(third.Add(time.Hour))
		for i, n := range []int64{10, 40, 70} {
			e := callUse(spread, fmt.Sprintf("s186-week-%d", i+1), n)
			if at := week.AddDate(0, 0, 7*i).Add(10 * time.Hour); at.Before(third) {
				e.Timestamp, e.AdmittedAt = at, ptr(at)
			}
			settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), e)
		}
		w.clock.advanceTo(fourth.Add(time.Minute))
		ownRead(t, w, steady)
		w.clock.advanceTo(fourth.Add(30 * time.Minute))
		settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), callUse(steady, "s186-steady", 25))

		// An hour into the fourth week no pass has run. spread's first two
		// weeks' grants pay only their own 10 and 40 calls, and its third
		// week's unissued credit its own 70: no week pays another's.
		w.clock.advanceTo(fourth.Add(time.Hour))
		listed := listedCreditsWallets(t, w)
		creditReadsAgree(t, w, listed, spread, 100*credit, 120*credit, 220*credit, "three ended weeks each pay their own calls beside week 4")
		creditReadsAgree(t, w, listed, single, 100*credit, 30*credit, 130*credit, "a three-week-old grant pays its own 30 calls")
		creditReadsAgree(t, w, listed, steady, 75*credit, 25*credit, 100*credit, "a week that issued in full pays nothing of the next's calls")
		require.Len(t, issuedCredits(t, w, spread), 2, "the reads issued nothing")
		booksAudited(t, w)
	})

	t.Run("OR-J23-S152/a-spend-in-the-first-minute-of-a-week-draws-its-free-credit-not-a-paid-pack", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		pack := paidPack(t, w, customer, "s152-pack")
		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 150*credit, 0, 150*credit)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s152-week-1", 30))

		// A minute into the second week the first's grant has not lapsed (its
		// late usage may still draw it); a spend then draws the second week's
		// free 100, not the pack.
		second := week.AddDate(0, 0, 7)
		w.clock.advanceTo(second.Add(time.Minute))
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s152-week-2", 20))
		billNow(t, w, customer, walletUnit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 2)
		require.EqualValues(t, 30*credit, issued[0].spent)
		requireWeek(t, issued[1], second, 100*credit)
		require.EqualValues(t, 20*credit, issued[1].spent)
		require.EqualValues(t, 50*credit, packLeft(t, w, customer, pack))

		// The first week lapses minutes later with 70 left; nothing carries.
		w.clock.advanceTo(second.Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		issued = issuedCredits(t, w, customer)
		require.Len(t, issued, 2)
		require.EqualValues(t, 70*credit, issued[0].expired)
		walletBalance(t, w.alpha, customer, 130*credit, 0, 130*credit)
		booksAudited(t, w)
	})
}

func TestCreditAllowanceDeclarations(t *testing.T) {
	t.Run("OR-J23-S131/a-credit-allowance-that-would-roll-over-is-refused", func(t *testing.T) {
		w, _ := creditsWorld(t, apiCredits)
		// A credit allowance's credit lapses with its window: rollover
		// amounts, at the base or a level, and an overspend kept are refused,
		// by a document and by SetAllowance alike.
		for _, declared := range []string{
			`{amount: "10 CREDITS", usage_period: {interval: "1 week"}, max_rollover_amount: "5 CREDITS"}`,
			`{amount: "10 CREDITS", usage_period: {interval: "1 week"}, levels: [{entitlement: pro, amount: "20 CREDITS", min_rollover_amount: "5 CREDITS"}]}`,
			`{amount: "10 CREDITS", usage_period: {interval: "1 week"}, preserve_overage_at_reset: true}`,
		} {
			document, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nallowances:\n  rolling-credits: " + declared + "\n"))
			require.NoError(t, err, declared)
			receipt, err := declare(t, w.alpha, document)
			requireCode(t, err, billing.CodeCatalogApplyFailed)
			require.Len(t, receipt.Failed, 1, declared)
			require.Equal(t, "rolling-credits", receipt.Failed[0].Key)
			require.Contains(t, receipt.Failed[0].Message, "carries nothing over", declared)
		}
		_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "rolling-credits", billing.SetAllowanceParams{Amount: "10 CREDITS",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 week"}, MaxRolloverAmount: "5 CREDITS"})
		failure := requireCode(t, err, billing.CodeInvalidParam)
		require.NotNil(t, failure.Param)
		require.Equal(t, "max_rollover_amount", *failure.Param)
		require.Contains(t, failure.Message, "carries nothing over")
		_, err = invoke[*billing.Allowance](t.Context(), w.alpha, "GetAllowance", "rolling-credits")
		requireCode(t, err, billing.CodeResourceNotFound)
	})

	t.Run("OR-J23-S145/a-credit-allowance-whose-windows-roll-or-follow-the-pricing-period-is-refused", func(t *testing.T) {
		w, _ := creditsWorld(t, apiCredits)
		// A rolling or rate window, or one that follows the customer's
		// pricing period (which moves, so a window would issue again), is
		// refused: credit issues once per fixed window, by a document and by
		// SetAllowance alike.
		for _, period := range []string{`{interval: "1 week", kind: rolling}`, `{interval: billing_period}`, `{interval: "5 hours", kind: rate}`} {
			document, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nallowances:\n  moving-credits: {amount: \"10 CREDITS\", usage_period: " + period + "}\n"))
			require.NoError(t, err)
			receipt, err := declare(t, w.alpha, document)
			requireCode(t, err, billing.CodeCatalogApplyFailed)
			require.Len(t, receipt.Failed, 1, period)
			require.Equal(t, "moving-credits", receipt.Failed[0].Key)
			require.Contains(t, receipt.Failed[0].Message, "once per fixed window", period)
		}
		for _, period := range []catalog.UsagePeriod{{Interval: "1 week", Kind: catalog.PeriodRolling}, {Interval: catalog.BillingPeriodInterval},
			{Interval: "5 hours", Kind: catalog.PeriodRate}} {
			_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "moving-credits", billing.SetAllowanceParams{Amount: "10 CREDITS", UsagePeriod: &period})
			failure := requireCode(t, err, billing.CodeInvalidParam)
			require.NotNil(t, failure.Param)
			require.Equal(t, "usage_period", *failure.Param)
			require.Contains(t, failure.Message, "once per fixed window")
		}
		_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "GetAllowance", "moving-credits")
		requireCode(t, err, billing.CodeResourceNotFound)

		// A calendar window is accepted; each its own allowance, as a credit
		// allowance keeps its period.
		for key, period := range map[string]catalog.UsagePeriod{"monthly-credits": {Interval: "1 month"}, "daily-credits": {Interval: "1 day"}} {
			_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", key, billing.SetAllowanceParams{Amount: "10 CREDITS", UsagePeriod: &period})
			require.NoError(t, err, "%+v", period)
		}
	})
}

func TestCreditAllowanceLevels(t *testing.T) {
	t.Run("OR-J23-S132/a-weeks-amount-is-the-last-level-the-customer-qualifies-for-else-the-base", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		pro, maxed, both := creditCustomer(), creditCustomer(), creditCustomer()
		grantAllowanceProduct(t, w.alpha, pro, "pro", 24*60)
		grantAllowanceProduct(t, w.alpha, maxed, "max", 24*60)
		grantAllowanceProduct(t, w.alpha, both, "pro", 24*60)
		grantAllowanceProduct(t, w.alpha, both, "max", 24*60)
		for customer, amount := range map[billing.CustomerID]int64{pro: 100 * credit, maxed: 300 * credit, both: 300 * credit} {
			ownRead(t, w, customer)
			walletBalance(t, w.alpha, customer, amount, 0, amount)
			issued := issuedCredits(t, w, customer)
			require.Len(t, issued, 1, "levels never add up")
			requireWeek(t, issued[0], week, amount)
		}
	})

	t.Run("OR-J23-S133/a-customer-without-a-qualifying-entitlement-is-issued-nothing", func(t *testing.T) {
		w, _ := creditsWorld(t, apiCredits)
		pro, none := creditCustomer(), creditCustomer()
		grantAllowanceProduct(t, w.alpha, pro, "pro", 24*60)
		fund(t, w.alpha, none, "s133-gift", 5*credit)
		ownRead(t, w, pro)
		walletBalance(t, w.alpha, pro, 100*credit, 0, 100*credit)

		// The base is 0: the customer's own read, a view and a listing issue
		// none.
		ownRead(t, w, none)
		walletBalance(t, w.alpha, none, 5*credit, 0, 5*credit)
		require.Len(t, grants(t, w.alpha, none, walletUnit), 1, "the gift alone")
		require.Empty(t, issuedCredits(t, w, none))
		require.Equal(t, decCredits(5*credit), creditsLineOf(t, w, none).Capacity)
	})

	t.Run("OR-J23-S134/a-higher-level-gained-mid-week-issues-the-difference-and-the-week-keeps-the-most-it-held", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer, gate := creditCustomer(), creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		grantAllowanceProduct(t, w.alpha, gate, "pro", 24*60)
		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)

		// Max for a day from the week's second day: the week's 300, the 200
		// more as a second grant of the same week.
		w.clock.Advance(24 * time.Hour)
		grantAllowanceProduct(t, w.alpha, customer, "max", 24)
		grantAllowanceProduct(t, w.alpha, gate, "max", 24)
		require.Equal(t, decCredits(300*credit), creditsLineOf(t, w, gate).Remaining, "a view counts the week's 300 before any read")
		require.Zero(t, walletRows(t, w, gate))
		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 300*credit, 0, 300*credit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 2)
		requireWeek(t, issued[0], week, 100*credit)
		require.Equal(t, "allowance:api-credits:"+week.Format(time.RFC3339)+":30000", issued[1].sourceID)
		require.EqualValues(t, 200*credit, issued[1].amount)

		// Max lapsed a day later: the week keeps its 300; the next is Pro's.
		w.clock.Advance(48 * time.Hour)
		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 300*credit, 0, 300*credit)
		require.Len(t, issuedCredits(t, w, customer), 2)
		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(time.Hour))
		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		issued = issuedCredits(t, w, customer)
		require.Len(t, issued, 3)
		requireWeek(t, issued[2], week.AddDate(0, 0, 7), 100*credit)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S135/losing-the-entitlement-keeps-the-weeks-credit-and-issues-none-the-next-week", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		fleet := quietFleet(t, w)
		// Pro for two days.
		grantAllowanceProduct(t, w.alpha, customer, "pro", 48)
		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		w.clock.Advance(72 * time.Hour)
		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		require.Len(t, issuedCredits(t, w, customer), 1)

		// The week's credit lapses at its end; without Pro no week follows.
		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(time.Hour))
		require.False(t, runPass(t, fleet))
		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 0, 0, 0)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1, "no week without Pro")
		require.EqualValues(t, 100*credit, issued[0].expired)
		require.Equal(t, catalog.Decimal("0"), creditsLineOf(t, w, customer).Capacity)
	})
}

// longWindow is apiCredits in windows of 90 days.
var longWindow = strings.Replace(apiCredits, `usage_period: {interval: "1 week"}`, `usage_period: {interval: "90 days"}`, 1)

// sixtyDays is apiCredits in windows of 60 days.
var sixtyDays = strings.Replace(apiCredits, `usage_period: {interval: "1 week"}`, `usage_period: {interval: "60 days"}`, 1)

// Windows longer than the 40 days a credit stamp is kept: their grants are
// read back from the books whatever their age.
func TestCreditAllowanceLongWindows(t *testing.T) {
	t.Run("OR-J23-S144/a-90-day-window-issues-once-across-its-90-days-of-reads", func(t *testing.T) {
		w, _ := creditsWorld(t, longWindow)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*200)
		ownRead(t, w, customer)
		first := issuedCredits(t, w, customer)[0]
		require.NotNil(t, first.endsAt)
		require.True(t, first.endsAt.Equal(first.startsAt.AddDate(0, 0, 90)), "a 90-day window: %s to %s", first.startsAt, first.endsAt)

		// The next window, first read an hour in, then long after.
		start := *first.endsAt
		for _, day := range []int{0, 41, 60, 85} {
			w.clock.advanceTo(start.AddDate(0, 0, day).Add(time.Hour))
			ownRead(t, w, customer)
			walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
			require.Len(t, issuedCredits(t, w, customer), 2, "day %d issues nothing more", day)
			require.Equal(t, decCredits(100*credit), creditsLineOf(t, w, customer).Remaining, "day %d's view", day)
		}
		booksAudited(t, w)
	})

	t.Run("OR-J23-S147/a-level-raised-45-days-into-a-60-day-window-issues-the-difference", func(t *testing.T) {
		w, _ := creditsWorld(t, sixtyDays)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*150)
		ownRead(t, w, customer)
		first := issuedCredits(t, w, customer)[0]
		require.NotNil(t, first.endsAt)
		require.True(t, first.endsAt.Equal(first.startsAt.AddDate(0, 0, 60)), "a 60-day window: %s to %s", first.startsAt, first.endsAt)

		// The next window, first read an hour in.
		w.clock.advanceTo(first.endsAt.Add(time.Hour))
		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		start := *first.endsAt

		// Max for a day from its 45th: the window's 300, the 200 more as a
		// second grant of the same window.
		w.clock.advanceTo(start.AddDate(0, 0, 45))
		grantAllowanceProduct(t, w.alpha, customer, "max", 24)
		require.Equal(t, decCredits(300*credit), creditsLineOf(t, w, customer).Remaining)
		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 300*credit, 0, 300*credit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 3)
		require.Equal(t, "allowance:api-credits:"+start.Format(time.RFC3339), issued[1].sourceID)
		require.Equal(t, "allowance:api-credits:"+start.Format(time.RFC3339)+":30000", issued[2].sourceID)
		require.EqualValues(t, 200*credit, issued[2].amount)
		booksAudited(t, w)
	})
}

func TestCreditAllowanceUse(t *testing.T) {
	t.Run("OR-J23-S136/concurrent-own-reads-and-spends-issue-one-grant-for-the-week", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s136-calls", 10))
		var wg sync.WaitGroup
		errs := make(chan error, 12)
		for i := range 12 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var err error
				switch i % 3 {
				case 0:
					err = ownReadIn(t.Context(), w, customer, false)
				case 1:
					err = ownReadIn(t.Context(), w, customer, true)
				default:
					_, err = internalengine.Graph(w.engine).Runtime.LedgerService.BillUsageNow(merchant.WithID(t.Context(), w.alpha.MerchantID()), customer.UUID(), walletUnit, w.clock.Now())
				}
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1, "one grant for the week")
		requireWeek(t, issued[0], week, 100*credit)
		require.EqualValues(t, 10*credit, issued[0].spent)
		walletBalance(t, w.alpha, customer, 90*credit, 0, 90*credit)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S137/an-idle-customer-has-no-rows-and-its-first-own-read-issues-only-the-week-it-falls-in", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		for i := range 2 {
			require.Equal(t, decCredits(100*credit), creditsLineOf(t, w, customer).Remaining, "week %d's view", i)
			walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
			w.clock.advanceTo(week.AddDate(0, 0, 7*(i+1)).Add(time.Hour))
			require.False(t, runPass(t, fleet))
		}
		require.Zero(t, walletRows(t, w, customer), "views, staff reads and passes write nothing")

		ownRead(t, w, customer)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1, "weeks nobody used issue nothing after the fact")
		requireWeek(t, issued[0], week.AddDate(0, 0, 14), 100*credit)
	})

	t.Run("OR-J23-S138/usage-priced-in-the-unit-draws-the-weeks-grant-before-a-pack-at-the-paid-priority", func(t *testing.T) {
		w, _ := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		// A pack spent after free grants that lapses sooner than the week.
		soon := w.clock.Now().Add(24 * time.Hour)
		_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(50 * credit),
			Source: "critical", SourceID: "s138-pack", Priority: ptr(2), ExpiresAt: &soon}})
		require.NoError(t, err)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s138-calls", 30))
		billNow(t, w, customer, walletUnit)

		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1)
		require.EqualValues(t, 30*credit, issued[0].spent, "the week's grant pays first")
		require.EqualValues(t, 50*credit, packLeft(t, w, customer, "s138-pack"), "the pack is untouched")
		walletBalance(t, w.alpha, customer, 120*credit, 0, 120*credit)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S139/a-view-counts-the-weeks-credit-still-owed-and-writes-nothing", func(t *testing.T) {
		w, _ := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		line := creditsLineOf(t, w, customer)
		require.Equal(t, decCredits(100*credit), line.Capacity)
		require.Equal(t, decCredits(100*credit), line.Remaining)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s139-calls", 20))
		line = creditsLineOf(t, w, customer)
		require.Equal(t, decCredits(20*credit), line.Used)
		require.Equal(t, decCredits(80*credit), line.Remaining)
		require.Empty(t, issuedCredits(t, w, customer), "a view issues nothing")
	})

	t.Run("OR-J23-S140/a-gate-only-customers-week-of-calls-is-free-on-its-bill-as-its-view-showed", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		pack := paidPack(t, w, customer, "s140-pack")
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s140-calls", 40))
		require.Equal(t, decCredits(110*credit), creditsLineOf(t, w, customer).Remaining)
		require.Empty(t, issuedCredits(t, w, customer))

		// Minutes after the week ends its calls post against its grant.
		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1)
		requireWeek(t, issued[0], week, 100*credit)
		require.EqualValues(t, 40*credit, issued[0].spent)
		require.EqualValues(t, 60*credit, issued[0].expired)

		// The month's bill: the 40 calls cost 40 credits, all paid by the
		// week's grant, nothing overdrawn.
		nextMonth(w)
		require.False(t, runPass(t, fleet))
		require.Equal(t, []lineAmount{{"calls", 40 * credit}}, creditInvoiceLines(t, w, customer))
		require.Equal(t, catalog.Decimal("0"), overdraftIn(t, w.alpha, customer, walletUnit))
		require.EqualValues(t, 50*credit, packLeft(t, w, customer, pack), "the week's grant paid, not the pack")
		booksAudited(t, w)
	})

	t.Run("OR-J23-S173/a-dollar-credit-allowance-pays-dollar-calls-and-the-rest-is-owed", func(t *testing.T) {
		w, week := creditsWorld(t, dollarCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		use := callUse(customer, "s173-calls", 40)
		use.Currency = "USD"
		settleUsage(t, w.alpha, newStream(), use)
		line := balanceLineOf(t, w, newStream(), billing.ViewParams{CustomerID: customer, Invoker: customer.String(), Currency: "USD", EventType: ptr("api")})
		require.Equal(t, decUSD(-amount("15 USD")), line.Remaining, "the week's $25, unissued, less the $40 pending")

		// Minutes after the week ends its calls post: the week's grant pays
		// $25 and the $15 left is owed.
		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1)
		requireWeek(t, issued[0], week, amount("25 USD"))
		require.EqualValues(t, amount("25 USD"), issued[0].spent)
		require.EqualValues(t, amount("15 USD"), owed(t, w.alpha, customer))
		booksAudited(t, w)
	})

	t.Run("OR-J23-S141/a-gate-only-customers-next-week-view-is-not-reduced-by-last-weeks-calls", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		pack := paidPack(t, w, customer, "s141-pack")
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s141-calls", 90))
		require.Equal(t, decCredits(60*credit), creditsLineOf(t, w, customer).Remaining)

		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		line := creditsLineOf(t, w, customer)
		require.Equal(t, catalog.Decimal("0"), line.Used, "last week's calls posted against last week's grant")
		require.Equal(t, decCredits(150*credit), line.Remaining, "this week's 100 whole, and the pack")
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1, "this week's grant waits for a use")
		require.EqualValues(t, 90*credit, issued[0].spent)
		require.EqualValues(t, 50*credit, packLeft(t, w, customer, pack))
	})

	t.Run("OR-J23-S153/a-gate-only-customers-view-shows-the-new-weeks-whole-amount-before-last-week-posts", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s153-calls", 90))

		// A minute after the week ends, before its posting issues its grant,
		// the week's 90 calls are still pending: its own credit counts for
		// them, so the new week reads its whole 100, not 10.
		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(time.Minute))
		require.Equal(t, decCredits(100*credit), creditsLineOf(t, w, customer).Remaining)
		require.Equal(t, decCredits(100*credit), creditsAllowance(t, w, customer).Remaining, "a staff read counts it too")
		require.Empty(t, issuedCredits(t, w, customer), "views and staff reads issue nothing")
	})

	t.Run("OR-J23-S154/a-call-admitted-before-the-level-ended-and-synced-after-it-is-paid-by-the-weeks-grant", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		// Pro for three hours, from nine hours into the week.
		grantAllowanceProduct(t, w.alpha, customer, "pro", 3)
		fleet := quietFleet(t, w)
		pack := paidPack(t, w, customer, "s154-pack")

		// A call admitted two minutes before Pro ended syncs a minute after:
		// it still uses the week, which issues at the most Pro gave it.
		w.clock.advanceTo(week.Add(12*time.Hour + time.Minute))
		late := callUse(customer, "s154-late", 10)
		late.Timestamp, late.AdmittedAt = week.Add(11*time.Hour+58*time.Minute), ptr(week.Add(11*time.Hour+58*time.Minute))
		settleUsage(t, w.alpha, newStream(), late)

		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1)
		requireWeek(t, issued[0], week, 100*credit)
		require.EqualValues(t, 10*credit, issued[0].spent)
		require.EqualValues(t, 50*credit, packLeft(t, w, customer, pack))
		booksAudited(t, w)
	})

	t.Run("OR-J23-S155/late-usage-of-a-spent-week-draws-only-what-was-live-in-it-never-the-next-weeks-grant", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		pack := paidPack(t, w, customer, "s155-pack")
		ownRead(t, w, customer)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s155-week", 100))
		second := week.AddDate(0, 0, 7)
		w.clock.advanceTo(second.Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		ownRead(t, w, customer)

		// A call admitted an hour before the first week ended syncs now: the
		// week's grant is spent, so the pack live then pays, never the second
		// week's grant.
		late := callUse(customer, "s155-late", 10)
		late.Timestamp, late.AdmittedAt = second.Add(-time.Hour), ptr(second.Add(-time.Hour))
		settleUsage(t, w.alpha, newStream(), late)
		require.False(t, runPass(t, fleet))
		billNow(t, w, customer, walletUnit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 2)
		require.EqualValues(t, 100*credit, issued[0].spent)
		requireWeek(t, issued[1], second, 100*credit)
		require.Zero(t, issued[1].spent, "the second week's credit pays none of the first's usage")
		require.EqualValues(t, 40*credit, packLeft(t, w, customer, pack))
		booksAudited(t, w)
	})

	t.Run("OR-J23-S148/a-call-admitted-before-the-week-ends-and-synced-after-it-draws-that-weeks-grant", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		pack := paidPack(t, w, customer, "s148-pack")
		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 150*credit, 0, 150*credit)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s148-week", 30))

		// A call admitted thirty seconds before the week ends syncs forty
		// seconds after, an expiry pass running between.
		end := week.AddDate(0, 0, 7)
		w.clock.advanceTo(end.Add(5 * time.Second))
		require.False(t, runPass(t, fleet))
		w.clock.advanceTo(end.Add(40 * time.Second))
		late := callUse(customer, "s148-late", 10)
		late.Timestamp, late.AdmittedAt = end.Add(-30*time.Second), ptr(end.Add(-30*time.Second))
		settleUsage(t, w.alpha, newStream(), late)

		// The week's grant lapses minutes after it ends, once its late
		// usage drew it: not next week's grant, not the pack.
		w.clock.advanceTo(end.Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1, "next week's grant waits for a use")
		require.EqualValues(t, 40*credit, issued[0].spent)
		require.EqualValues(t, 60*credit, issued[0].expired)
		require.EqualValues(t, 50*credit, packLeft(t, w, customer, pack))
		booksAudited(t, w)
	})

	t.Run("OR-J23-S149/an-own-read-with-nothing-owed-and-staff-reads-write-nothing-and-wait-on-no-spend-lock", func(t *testing.T) {
		w, _ := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		ownRead(t, w, customer)
		rows := walletRows(t, w, customer)

		// Another transaction holds the customer's spend lock until it
		// commits, as a posting does. The week is issued, so its own read
		// owes nothing, and staff reads never issue: they answer without
		// waiting and write nothing.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(t.Context(), "SELECT id FROM "+booksTable(w, "customers")+" WHERE merchant_id = $1 AND id = $2 FOR NO KEY UPDATE",
			w.alpha.MerchantID().UUID(), customer.UUID())
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		started := time.Now()
		require.NoError(t, ownReadIn(ctx, w, customer, false), "its own read")
		require.NoError(t, ownReadIn(ctx, w, customer, true), "its own allowances")
		_, err = invoke[*billing.CreditBalance](ctx, w.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: walletUnit})
		require.NoError(t, err, "GetCreditBalance")
		_, err = invoke[*billing.ListPage[billing.CreditGrant]](ctx, w.alpha, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer, Currency: walletUnit})
		require.NoError(t, err, "ListCreditGrants")
		_, err = invoke[*billing.ListPage[billing.CustomerAllowance]](ctx, w.alpha, "ListCustomerAllowances", customer)
		require.NoError(t, err, "ListCustomerAllowances")
		require.Less(t, time.Since(started), 2*time.Second, "the reads waited on no lock")
		require.NoError(t, tx.Rollback(t.Context()))
		require.Equal(t, rows, walletRows(t, w, customer), "the reads wrote nothing")
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
	})

	t.Run("OR-J23-S142/a-staff-grant-naming-the-allowance-source-is-refused-and-the-week-still-issues", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		// The source and the key a credit allowance writes are the system's:
		// a caller's grant naming either is refused, naming the field.
		for field, item := range map[string]billing.CreateCreditGrantParams{
			"source":    {CustomerID: customer, Currency: walletUnit, Amount: decCredits(credit), Source: "allowance", SourceID: "s142-source"},
			"source_id": {CustomerID: customer, Currency: walletUnit, Amount: decCredits(credit), Source: "critical", SourceID: "allowance:api-credits:" + week.Format(time.RFC3339)},
		} {
			_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{item})
			failure := requireCode(t, err, billing.CodeInvalidParam)
			require.NotNil(t, failure.Param, field)
			require.Equal(t, "items[0]."+field, *failure.Param)
		}
		require.Zero(t, walletRows(t, w, customer), "nothing was granted")

		ownRead(t, w, customer)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1)
		requireWeek(t, issued[0], week, 100*credit)
	})
}

// Staff reads count credit owed; the customer's own read, over HTTP, issues
// it.
func TestCreditAllowanceReaders(t *testing.T) {
	t.Run("OR-J23-S157/a-staff-read-counts-the-weeks-credit-and-issues-nothing-and-the-customers-own-read-issues-it", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, apiCredits)
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		grantAllowanceProduct(t, a.alphaRemote, alice, "pro", 24*60)

		status, raw := a.request(t, http.MethodGet, "/v1/customers/"+alice.String()+"/credit-balance?currency="+walletUnit, a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var wallet billing.CreditBalance
		require.NoError(t, json.Unmarshal(raw, &wallet))
		require.Equal(t, decCredits(100*credit), wallet.AvailableAmount, "the week's credit, owed")
		require.Empty(t, issuedCredits(t, a.world, alice), "a staff read issues nothing")

		status, raw = a.request(t, http.MethodGet, "/v1/me", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		issued := issuedCredits(t, a.world, alice)
		require.Len(t, issued, 1, "the customer's own read issues the week")
		require.EqualValues(t, 100*credit, issued[0].amount)
		status, raw = a.request(t, http.MethodGet, "/v1/me/allowances", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, issuedCredits(t, a.world, alice), 1, "and once")
	})
}

// volumeCredits is apiCredits with compute priced by volume in credits: 10
// a unit, 5 each once a month counts more than 10.
var volumeCredits = strings.Replace(apiCredits, "meters:\n", "meters:\n  compute: {event_type: compute, value_property: units, aggregation: sum}\n", 1) + `  compute:
    display_name: Compute
    prices:
      units: {kind: metered, currency: CREDITS, metered: {meter: compute, pricing: {model: tiered, tiered: {mode: volume, tiers: [{up_to: '10', unit_amount: '10 CREDITS'}, {unit_amount: '5 CREDITS'}]}}}}
`

// computeUse is n units of a customer's compute, priced in credits.
func computeUse(customer billing.CustomerID, id string, n int64) billing.UsageEvent {
	return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: walletUnit, EventType: "compute",
		Properties: billing.UsageProperties{"units": n}, Source: "critical", ID: id}
}

// givenBack is a grant of usage given back, as the books hold it: what came
// back of a lapsed grant is recorded already expired, nothing remaining.
type givenBack struct {
	amount, remaining int64
	expiresAt         *time.Time
}

// givenBackTo are the customer's grants of usage given back, oldest first.
func givenBackTo(t *testing.T, w *world, customer billing.CustomerID) []givenBack {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT amount, remaining, expires_at FROM "+booksTable(w, "credit_grants")+
		" WHERE merchant_id = $1 AND customer_id = $2 AND source = 'usage_reversal' ORDER BY created_at, id", w.alpha.MerchantID().UUID(), customer.UUID())
	require.NoError(t, err)
	defer rows.Close()
	var out []givenBack
	for rows.Next() {
		var g givenBack
		require.NoError(t, rows.Scan(&g.amount, &g.remaining, &g.expiresAt))
		out = append(out, g)
	}
	require.NoError(t, rows.Err())
	return out
}

// lapsedBack asserts the customer's usage given back is one record of amount
// taken of a grant that lapsed at expired: nothing of it came back.
func lapsedBack(t *testing.T, w *world, customer billing.CustomerID, amount int64, expired time.Time) {
	t.Helper()
	back := givenBackTo(t, w, customer)
	require.Len(t, back, 1)
	require.Equal(t, [2]int64{amount, 0}, [2]int64{back[0].amount, back[0].remaining}, "recorded, none remaining")
	require.NotNil(t, back[0].expiresAt)
	require.True(t, back[0].expiresAt.Equal(expired), "lapsed with its grant: %s", back[0].expiresAt)
}

// Usage that posts lower than it did (a volume tier crossed late) gives back
// what it drew, and credit given back lives no longer than the credit that
// paid: it lapses with the grant it came from, or comes back not at all once
// that has lapsed; credit that never lapses comes back never lapsing.
func TestCreditAllowanceUsageFalls(t *testing.T) {
	t.Run("OR-J23-S150/usage-falling-in-its-week-gives-back-the-weeks-credit-lapsing-with-the-week", func(t *testing.T) {
		w, week := creditsWorld(t, volumeCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		pack := paidPack(t, w, customer, "s150-pack")
		settleUsage(t, w.alpha, newStream(), computeUse(customer, "s150-eight", 8))
		billNow(t, w, customer, walletUnit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1)
		require.EqualValues(t, 80*credit, issued[0].spent, "the week's grant paid the 80")

		// Four more bring the month to 12 at 5: 60, 20 less than posted.
		settleUsage(t, w.alpha, newStream(), computeUse(customer, "s150-four", 4))
		billNow(t, w, customer, walletUnit)
		back := givenBackTo(t, w, customer)
		require.Len(t, back, 1)
		require.EqualValues(t, 20*credit, back[0].amount)
		require.NotNil(t, back[0].expiresAt, "the week's credit given back lapses")
		require.True(t, back[0].expiresAt.Equal(week.AddDate(0, 0, 7)), "with the week: %s", back[0].expiresAt)
		require.EqualValues(t, 50*credit, packLeft(t, w, customer, pack))
		walletBalance(t, w.alpha, customer, 90*credit, 0, 90*credit)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S151/usage-falling-after-its-week-gives-back-none-of-the-lapsed-credit-and-a-grant-as-before", func(t *testing.T) {
		w, week := creditsWorld(t, volumeCredits)
		fleet := quietFleet(t, w)
		pro, funded := creditCustomer(), creditCustomer()
		grantAllowanceProduct(t, w.alpha, pro, "pro", 24*60)
		fund(t, w.alpha, funded, "s151-grant", 100*credit)
		for _, c := range []billing.CustomerID{pro, funded} {
			settleUsage(t, w.alpha, newStream(), computeUse(c, "s151-eight", 8))
			billNow(t, w, c, walletUnit)
		}

		// The week ends, its grant lapsing with 20 left; four more units of
		// it arrive late, bringing the month to 12 at 5: 20 less.
		end := week.AddDate(0, 0, 7)
		w.clock.advanceTo(end.Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		require.EqualValues(t, 20*credit, issuedCredits(t, w, pro)[0].expired)
		for _, c := range []billing.CustomerID{pro, funded} {
			late := computeUse(c, "s151-late", 4)
			late.Timestamp = end.Add(-time.Hour)
			settleUsage(t, w.alpha, newStream(), late)
			billNow(t, w, c, walletUnit)
		}

		// The week's credit had lapsed: none of it comes back, and what the
		// fall took of it is recorded lapsed, so no later fall takes it again.
		lapsedBack(t, w, pro, 20*credit, end)
		walletBalance(t, w.alpha, pro, 100*credit, 0, 100*credit)
		// A grant that never lapses gives back as before.
		back := givenBackTo(t, w, funded)
		require.Len(t, back, 1)
		require.EqualValues(t, 20*credit, back[0].amount)
		require.Nil(t, back[0].expiresAt)
		walletBalance(t, w.alpha, funded, 40*credit, 0, 40*credit)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S156/promotional-credit-given-back-lapses-with-it-and-none-comes-back-once-it-has", func(t *testing.T) {
		w, _ := creditsWorld(t, volumeCredits)
		live, gone := creditCustomer(), creditCustomer()
		start := w.clock.Now()
		promo := func(c billing.CustomerID, days int) time.Time {
			t.Helper()
			until := start.AddDate(0, 0, days)
			_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: c, Currency: walletUnit, Amount: decCredits(100 * credit),
				Source: "critical", SourceID: "s156-promo", ExpiresAt: &until}})
			require.NoError(t, err)
			return until
		}
		liveUntil := promo(live, 3)
		promo(gone, 1)
		for _, c := range []billing.CustomerID{live, gone} {
			settleUsage(t, w.alpha, newStream(), computeUse(c, "s156-eight", 8))
			billNow(t, w, c, walletUnit)
		}

		// Four more units bring each month to 12 at 5: 20 less. The live
		// promotion's 20 comes back lapsing with it.
		settleUsage(t, w.alpha, newStream(), computeUse(live, "s156-four", 4))
		billNow(t, w, live, walletUnit)
		back := givenBackTo(t, w, live)
		require.Len(t, back, 1)
		require.EqualValues(t, 20*credit, back[0].amount)
		require.NotNil(t, back[0].expiresAt)
		require.True(t, back[0].expiresAt.Equal(liveUntil), "lapsing with the promotion: %s", back[0].expiresAt)

		// The other promotion lapsed before its fall: none comes back.
		w.clock.advanceTo(start.AddDate(0, 0, 2))
		late := computeUse(gone, "s156-four", 4)
		late.Timestamp = start.Add(time.Hour)
		settleUsage(t, w.alpha, newStream(), late)
		billNow(t, w, gone, walletUnit)
		lapsedBack(t, w, gone, 20*credit, start.AddDate(0, 0, 1))
		booksAudited(t, w)
	})
}

// paidPack funds the customer 50 credits at the paid priority, never
// lapsing: credit a customer's week must not draw first.
func paidPack(t *testing.T, w *world, customer billing.CustomerID, id string) string {
	t.Helper()
	_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(50 * credit),
		Source: "critical", SourceID: id, Priority: ptr(2)}})
	require.NoError(t, err)
	return id
}

// packLeft is what is left of the customer's grant funded at id, read from
// the books without a read that issues.
func packLeft(t *testing.T, w *world, customer billing.CustomerID, id string) int64 {
	t.Helper()
	var left int64
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT remaining FROM "+booksTable(w, "credit_grants")+" WHERE merchant_id = $1 AND customer_id = $2 AND source_id = $3",
		w.alpha.MerchantID().UUID(), customer.UUID(), id).Scan(&left))
	return left
}

// creditInvoiceLines are the customer's CREDITS usage invoices' metered lines:
// meter and amount.
func creditInvoiceLines(t *testing.T, w *world, customer billing.CustomerID) []lineAmount {
	t.Helper()
	var out []lineAmount
	for _, invoice := range periodUsageInvoices(t, w.alpha, customer) {
		if invoice.Currency == walletUnit {
			for _, l := range meteredLines(t, invoice) {
				out = append(out, lineAmount{l.meter, l.amount})
			}
		}
	}
	return out
}

// creditsAllowance is the customer's CREDITS balance line as its allowances
// list it.
// customerCreditsWallet is the customer's CREDITS wallet as GetCustomer
// reads it.
func customerCreditsWallet(t *testing.T, w *world, customer billing.CustomerID) billing.CreditBalance {
	t.Helper()
	got, err := w.alpha.Customers().Get(t.Context(), customer)
	require.NoError(t, err)
	for _, wl := range got.CreditBalances {
		if wl.Currency == walletUnit {
			return wl
		}
	}
	t.Fatalf("customer %s missing %s wallet", customer, walletUnit)
	return billing.CreditBalance{}
}

// listedCreditsWallets are the CREDITS wallets of one ListCustomers page,
// by customer.
func listedCreditsWallets(t *testing.T, w *world) map[billing.CustomerID]billing.CreditBalance {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), w.alpha, "ListCustomers", billing.CustomerListParams{PageRequest: billing.PageRequest{Limit: 50}})
	require.NoError(t, err)
	out := map[billing.CustomerID]billing.CreditBalance{}
	for _, c := range page.Items {
		for _, wl := range c.CreditBalances {
			if wl.Currency == walletUnit {
				out[c.ID] = wl
			}
		}
	}
	return out
}

// creditReadsAgree checks GetWallet, GetCustomer, a ListCustomers page
// (listed), a gate's view and the allowances read count the customer's
// CREDITS alike.
func creditReadsAgree(t *testing.T, w *world, listed map[billing.CustomerID]billing.CreditBalance, customer billing.CustomerID, avail, pending, bal int64, msg string) {
	t.Helper()
	walletBalance(t, w.alpha, customer, avail, pending, bal)
	for label, wl := range map[string]billing.CreditBalance{"GetCustomer": customerCreditsWallet(t, w, customer), "ListCustomers": listed[customer]} {
		require.Equal(t, catalog.Currency(walletUnit), wl.Currency, "%s %s", label, msg)
		require.Equal(t, decCredits(avail), wl.AvailableAmount, "%s available: %s", label, msg)
		require.Equal(t, decCredits(pending), wl.PendingAmount, "%s pending: %s", label, msg)
		require.Equal(t, decCredits(bal), wl.Balance, "%s balance: %s", label, msg)
	}
	require.Equal(t, decCredits(avail), creditsLineOf(t, w, customer).Remaining, "view: %s", msg)
	require.Equal(t, decCredits(avail), creditsAllowance(t, w, customer).Remaining, "allowances: %s", msg)
}

func creditsAllowance(t *testing.T, w *world, customer billing.CustomerID) billing.CustomerAllowance {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), w.alpha, "ListCustomerAllowances", customer)
	require.NoError(t, err)
	for _, line := range page.Items {
		if line.Allowance == catalog.BalanceAllowance && line.Unit == walletUnit {
			return line
		}
	}
	t.Fatalf("no CREDITS balance line")
	return billing.CustomerAllowance{}
}

// twoCredits is two credit allowances in CREDITS a week: 50 for everyone
// and 100 more with Pro; a call costs a credit.
const twoCredits = `schema_version: 1
meters:
  calls: {event_type: api, value_property: calls, aggregation: sum}
allowances:
  base-credits: {usage_period: {interval: "1 week"}, amount: "50 CREDITS"}
  pro-credits: {usage_period: {interval: "1 week"}, amount: "0 CREDITS", levels: [{entitlement: pro, amount: "100 CREDITS"}]}
products:
  pro: {display_name: Pro, entitlements: [pro]}
  api:
    display_name: API
    prices:
      calls: {kind: metered, currency: CREDITS, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: '1 CREDITS'}}}}
`

// dayAndWeek is 10 credits a day and 20 a week, both in CREDITS.
const dayAndWeek = `schema_version: 1
meters:
  calls: {event_type: api, value_property: calls, aggregation: sum}
allowances:
  daily-credits: {usage_period: {interval: "1 day"}, amount: "10 CREDITS"}
  weekly-credits: {usage_period: {interval: "1 week"}, amount: "20 CREDITS"}
products:
  api:
    display_name: API
    prices:
      calls: {kind: metered, currency: CREDITS, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: '1 CREDITS'}}}}
`

// creditSpent is what the grants each credit allowance issued paid, and
// lapsed, by allowance key.
func creditSpent(t *testing.T, w *world, customer billing.CustomerID) (spent, expired map[string]int64) {
	t.Helper()
	spent, expired = map[string]int64{}, map[string]int64{}
	for _, g := range issuedCredits(t, w, customer) {
		key := strings.Split(g.sourceID, ":")[1]
		spent[key] += g.spent
		expired[key] += g.expired
	}
	return spent, expired
}

// Several credit allowances in one unit pay one window's usage together:
// every window's grant is issued before any usage posts at a window's end.
func TestCreditAllowanceSharedUnits(t *testing.T) {
	t.Run("OR-J23-S165/two-credit-allowances-in-one-unit-both-pay-a-weeks-usage-before-a-paid-pack", func(t *testing.T) {
		w, week := creditsWorld(t, twoCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		pack := paidPack(t, w, customer, "s158-pack")
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s158-calls", 120))

		// Minutes after the week ends its 120 calls post against both of
		// its grants, 150 in all: the pack pays none.
		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 2)
		spent, expired := creditSpent(t, w, customer)
		require.EqualValues(t, 120*credit, spent["base-credits"]+spent["pro-credits"], "the week's two grants paid every call")
		require.EqualValues(t, 30*credit, expired["base-credits"]+expired["pro-credits"])
		require.EqualValues(t, 50*credit, packLeft(t, w, customer, pack), "the pack is untouched")
		booksAudited(t, w)
	})

	t.Run("OR-J23-S166/a-days-and-a-weeks-credit-in-one-unit-pay-the-weeks-last-days-usage-before-a-paid-pack", func(t *testing.T) {
		w, week := creditsWorld(t, dayAndWeek)
		customer := creditCustomer()
		fleet := quietFleet(t, w)
		pack := paidPack(t, w, customer, "s159-pack")
		lastDay := week.AddDate(0, 0, 6)
		w.clock.advanceTo(lastDay.Add(10 * time.Hour))
		settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), callUse(customer, "s159-calls", 30))

		// The week's last day and the week end together: the day's 10 and
		// the week's 20 pay its 30 calls, both issued before the calls post.
		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		spent, expired := creditSpent(t, w, customer)
		require.EqualValues(t, 10*credit, spent["daily-credits"])
		require.EqualValues(t, 20*credit, spent["weekly-credits"])
		require.Zero(t, expired["daily-credits"]+expired["weekly-credits"])
		require.EqualValues(t, 50*credit, packLeft(t, w, customer, pack), "the pack is untouched")
		for _, g := range issuedCredits(t, w, customer) {
			if strings.HasPrefix(g.sourceID, "allowance:daily-credits:") {
				require.True(t, g.startsAt.Equal(lastDay), "the last day's grant alone: %s", g.startsAt)
			}
		}
		booksAudited(t, w)
	})
}

// Usage that reaches an ended window late posts at that window's end,
// whatever posts next: a posting as of now first settles every ended
// window at its own end.
func TestCreditAllowanceLateUsage(t *testing.T) {
	t.Run("OR-J23-S167/a-bill-inside-the-fold-delay-settles-the-ended-weeks-late-call-against-that-weeks-credit", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		pack := paidPack(t, w, customer, "s160-pack")
		ownRead(t, w, customer)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s160-week", 30))

		// A minute into the second week the customer's own read issues it;
		// the first week's 30 calls post against the first week's grant.
		second := week.AddDate(0, 0, 7)
		w.clock.advanceTo(second.Add(time.Minute))
		ownRead(t, w, customer)

		// A call admitted a minute before the first week ended syncs a
		// minute later, and the usage is billed at once inside the first
		// week's fold delay: the call draws the first week's credit, live
		// when it was made, never the second's.
		w.clock.advanceTo(second.Add(2 * time.Minute))
		late := callUse(customer, "s160-late", 10)
		late.Timestamp, late.AdmittedAt = second.Add(-time.Minute), ptr(second.Add(-time.Minute))
		settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), late)
		w.clock.advanceTo(second.Add(3 * time.Minute))
		billNow(t, w, customer, walletUnit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 2)
		require.EqualValues(t, 40*credit, issued[0].spent, "the first week's credit pays its late call")
		requireWeek(t, issued[1], second, 100*credit)
		require.Zero(t, issued[1].spent, "the second week's credit pays none of the first's usage")
		require.EqualValues(t, 50*credit, packLeft(t, w, customer, pack))

		// The first week lapses with what it left.
		w.clock.advanceTo(second.Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		require.EqualValues(t, 60*credit, issuedCredits(t, w, customer)[0].expired)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S168/calls-synced-while-a-bill-waits-on-the-customers-lock-draw-their-weeks-credit", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		pack := paidPack(t, w, customer, "s161-pack")
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s161-first", 10))
		second := week.AddDate(0, 0, 7)
		w.clock.advanceTo(second.Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		w.clock.advanceTo(second.Add(time.Hour))

		// Another transaction holds the customer's spend lock, as a posting
		// does, while the usage is billed at once: the bill waits for it.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(t.Context(), "SELECT id FROM "+booksTable(w, "customers")+" WHERE merchant_id = $1 AND id = $2 FOR NO KEY UPDATE",
			w.alpha.MerchantID().UUID(), customer.UUID())
		require.NoError(t, err)
		billed := make(chan error, 1)
		go func() {
			_, err := internalengine.Graph(w.engine).Runtime.LedgerService.BillUsageNow(merchant.WithID(t.Context(), w.alpha.MerchantID()), customer.UUID(), walletUnit, w.clock.Now())
			billed <- err
		}()
		eventually(t, func() bool {
			var waiting int
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND strpos(query, $1) > 0", w.schema).Scan(&waiting))
			return waiting > 0
		}, 10*time.Second, 20*time.Millisecond, "the bill waits on the customer's lock")

		// The second week's first calls sync meanwhile (intake takes no
		// customer's lock); the bill then issues their week and they draw it.
		settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), callUse(customer, "s161-second", 20))
		require.NoError(t, tx.Rollback(t.Context()))
		require.NoError(t, <-billed)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 2)
		requireWeek(t, issued[1], second, 100*credit)
		require.EqualValues(t, 20*credit, issued[1].spent, "the second week's credit pays its calls")
		require.EqualValues(t, 50*credit, packLeft(t, w, customer, pack), "the pack is untouched")
		booksAudited(t, w)
	})

	t.Run("OR-J23-S181/a-late-call-the-ended-weeks-credit-cannot-pay-is-paid-at-once-by-the-week-issued-before-it-posted", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		ownRead(t, w, customer)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s181-week", 95))

		// The second week is issued a minute in; the first week's 95 calls
		// post against the first week's grant.
		second := week.AddDate(0, 0, 7)
		w.clock.advanceTo(second.Add(time.Minute))
		ownRead(t, w, customer)

		// 25 calls of the first week sync late and post at its end: its
		// grant pays 5, and the 20 beyond are an overdraft the second week's
		// grant, live by then, pays at once. Admission never holds the 20
		// back from it while it lapses unspent.
		w.clock.advanceTo(second.Add(2 * time.Minute))
		late := callUse(customer, "s181-late", 25)
		late.Timestamp, late.AdmittedAt = second.Add(-time.Minute), ptr(second.Add(-time.Minute))
		settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), late)
		w.clock.advanceTo(second.Add(3 * time.Minute))
		billNow(t, w, customer, walletUnit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 2)
		require.EqualValues(t, 100*credit, issued[0].spent)
		requireWeek(t, issued[1], second, 100*credit)
		require.EqualValues(t, 20*credit, issued[1].spent, "the second week pays the overdraft at once")
		require.Equal(t, catalog.Decimal("0"), overdraftIn(t, w.alpha, customer, walletUnit))
		require.Equal(t, decCredits(80*credit), creditsLineOf(t, w, customer).Remaining)

		// The second week lapses with the 80 it left; the third week owes
		// nothing of the first's calls.
		third := second.AddDate(0, 0, 7)
		w.clock.advanceTo(third.Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		ownRead(t, w, customer)
		issued = issuedCredits(t, w, customer)
		require.Len(t, issued, 3)
		require.EqualValues(t, 80*credit, issued[1].expired)
		requireWeek(t, issued[2], third, 100*credit)
		require.Zero(t, issued[2].spent, "nothing is paid twice")
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S180/a-late-call-of-a-week-without-a-level-is-paid-at-that-weeks-end-never-by-the-next-weeks-grant", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		fleet := quietFleet(t, w)
		pack := paidPack(t, w, customer, "s180-pack")

		// No level in the first week. A minute into the second the customer
		// buys Pro and a minute later its own read issues the week; a minute
		// after that, a call admitted an hour before the first week ended
		// syncs. It falls due at the first week's end, past already.
		second := week.AddDate(0, 0, 7)
		w.clock.advanceTo(second.Add(time.Minute))
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		w.clock.advanceTo(second.Add(2 * time.Minute))
		ownRead(t, w, customer)
		w.clock.advanceTo(second.Add(3 * time.Minute))
		late := callUse(customer, "s180-late", 10)
		late.Timestamp, late.AdmittedAt = second.Add(-time.Hour), ptr(second.Add(-time.Hour))
		settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), late)
		sameInstant(t, second.Add(ledger.AllowanceFoldDelay), *creditsDueAt(t, w, customer), "due at the first week's end")
		settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), callUse(customer, "s180-second", 20))

		// The second week's posting: the pack paid the late call at the first
		// week's end; the second week's credit pays only its own calls.
		w.clock.advanceTo(second.AddDate(0, 0, 7).Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1, "the first week, without a level, issued nothing")
		requireWeek(t, issued[0], second, 100*credit)
		require.EqualValues(t, 20*credit, issued[0].spent, "the second week's credit pays none of the first's call")
		require.EqualValues(t, 40*credit, packLeft(t, w, customer, pack))
		booksAudited(t, w)
	})
}

// creditsDueAt is when the customer's CREDITS usage is next posted; nil while
// none is queued.
func creditsDueAt(t *testing.T, w *world, customer billing.CustomerID) *time.Time {
	t.Helper()
	var due *time.Time
	err := w.pool.QueryRow(t.Context(), "SELECT post_due_at FROM "+booksTable(w, "usage_accounts")+" WHERE merchant_id = $1 AND customer_id = $2 AND currency = $3",
		w.alpha.MerchantID().UUID(), customer.UUID(), walletUnit).Scan(&due)
	require.NoError(t, err)
	return due
}

// A window's usage posts at its end only when the window issues a grant: a
// customer holding no level in it posts with its pricing period.
func TestCreditAllowanceDue(t *testing.T) {
	t.Run("OR-J23-S172/a-customer-holding-no-level-in-a-week-falls-due-with-its-pricing-period-not-at-the-weeks-end", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		pro, lapsed, none := creditCustomer(), creditCustomer(), creditCustomer()
		grantAllowanceProduct(t, w.alpha, pro, "pro", 24*60)
		// Pro for three hours, from nine hours into the week.
		grantAllowanceProduct(t, w.alpha, lapsed, "pro", 3)
		fleet := quietFleet(t, w)
		// A promotion of none's lapses on the week's third day.
		thirdDay := week.AddDate(0, 0, 2).Add(9 * time.Hour)
		_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: none, Currency: walletUnit, Amount: decCredits(10 * credit),
			Source: "critical", SourceID: "s172-promotion", ExpiresAt: &thirdDay}})
		require.NoError(t, err)
		for _, c := range []billing.CustomerID{pro, lapsed, none} {
			paidPack(t, w, c, "s172-pack")
		}
		w.clock.advanceTo(week.AddDate(0, 0, 1).Add(9 * time.Hour))
		for _, c := range []billing.CustomerID{pro, lapsed, none} {
			settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), callUse(c, "s172-calls", 5))
		}

		// The week issues Pro's 100 for pro and for lapsed, which held it on
		// its first day: their calls post minutes after it ends. none's week issues
		// nothing, so its calls wait for the month's posting.
		weekDue := week.AddDate(0, 0, 7).Add(ledger.AllowanceFoldDelay)
		_, monthEnd := monthOf(week)
		periodDue := monthEnd.Add(UsageGrace)
		sameInstant(t, weekDue, *creditsDueAt(t, w, pro))
		sameInstant(t, weekDue, *creditsDueAt(t, w, lapsed), "held on its first day")
		sameInstant(t, periodDue, *creditsDueAt(t, w, none), "no level this week")

		// The promotion's lapse posts none's calls first; the posting leaves
		// the account due with its month, not the week.
		w.clock.advanceTo(thirdDay.Add(time.Minute))
		require.False(t, runPass(t, fleet))
		for _, g := range grants(t, w.alpha, none, walletUnit) {
			if g.SourceID != nil && *g.SourceID == "s172-promotion" {
				require.Equal(t, decCredits(5*credit), g.SpentAmount, "the promotion paid the calls before it lapsed")
				require.Equal(t, decCredits(5*credit), g.ExpiredAmount)
			}
		}
		sameInstant(t, periodDue, *creditsDueAt(t, w, none), "rescheduled with its month")
		require.Empty(t, issuedCredits(t, w, none))
	})
}

// What a credit allowance issued and what usage gives back are the system's.
func TestCreditAllowanceGuards(t *testing.T) {
	t.Run("OR-J23-S169/a-credit-allowance-keeps-the-unit-and-usage-period-it-was-declared-with", func(t *testing.T) {
		w := newWorld(t, calendarMonths, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.PricingUnits = []billing.PricingUnit{creditsUnit, goldUnit}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		w.clock.advanceTo(weekInMonth(t, w, sundayMorning).Add(9 * time.Hour))
		applyAllowances(t, w.alpha, apiCredits)
		set := func(key, meter, amount, interval string) error {
			t.Helper()
			_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", key, billing.SetAllowanceParams{Meter: meter, Amount: catalog.AllowanceAmount(amount),
				UsagePeriod: &catalog.UsagePeriod{Interval: interval}})
			return err
		}
		refused := func(err error) {
			t.Helper()
			failure := requireCode(t, err, billing.CodeResourceConflict)
			require.NotNil(t, failure.Param)
			require.Equal(t, "key", *failure.Param)
			require.Contains(t, failure.Message, "keeps the unit and usage period")
		}
		// Its revisions' amounts are in its unit, and a window holds the most
		// any of them gave; its grants are keyed by the allowance and the
		// window's start. Another unit or window length is another
		// allowance, refused before it issued anything as after, and so is
		// an allowance on a meter turned into one.
		require.NoError(t, set("idle-credits", "", "10 CREDITS", "1 week"))
		refused(set("idle-credits", "", "10 GOLD", "1 week"))
		refused(set("idle-credits", "", "10 CREDITS", "1 day"))
		require.NoError(t, set("call-quota", "calls", "100", "1 week"))
		refused(set("call-quota", "", "10 CREDITS", "1 week"))

		// The customer's own read issues each allowance's week in its unit.
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		ownRead(t, w, customer)
		weeks := func() map[string]int64 {
			t.Helper()
			out := map[string]int64{}
			for _, g := range issuedCredits(t, w, customer) {
				out[strings.Split(g.sourceID, ":")[1]] += g.amount
			}
			return out
		}
		require.Equal(t, map[string]int64{"api-credits": 100 * credit, "idle-credits": 10 * credit}, weeks())
		walletBalance(t, w.alpha, customer, 110*credit, 0, 110*credit)

		// Refused by SetAllowance and by a document alike.
		refused(set("api-credits", "", "100 GOLD", "1 week"))
		refused(set("api-credits", "", "100 CREDITS", "1 day"))
		document, err := catalog.ParseApplicationYAML([]byte(strings.Replace(apiCredits, `usage_period: {interval: "1 week"}`, `usage_period: {interval: "1 month"}`, 1)))
		require.NoError(t, err)
		receipt, err := declare(t, w.alpha, document)
		requireCode(t, err, billing.CodeCatalogApplyFailed)
		require.Len(t, receipt.Failed, 1)
		require.Equal(t, "api-credits", receipt.Failed[0].Key)
		require.Contains(t, receipt.Failed[0].Message, "keeps the unit and usage period")

		// Its amounts still change, and a new key takes another unit.
		applyAllowances(t, w.alpha, strings.Replace(apiCredits, `amount: "300 CREDITS"`, `amount: "400 CREDITS"`, 1))
		require.NoError(t, set("api-gold", "", "100 GOLD", "1 week"))
		ownRead(t, w, customer)
		require.Equal(t, map[string]int64{"api-credits": 100 * credit, "idle-credits": 10 * credit, "api-gold": amount("100 GOLD")}, weeks(), "each week issued once")
		walletBalance(t, w.alpha, customer, 110*credit, 0, 110*credit)
	})

	t.Run("OR-J23-S170/a-staff-grant-naming-the-usage-reversal-source-is-refused", func(t *testing.T) {
		w, _ := creditsWorld(t, apiCredits)
		customer := creditCustomer()
		// Usage given back is the system's: a caller's grant naming its
		// source would read as usage given back.
		for _, source := range []string{"usage_reversal", "Usage_Reversal"} {
			_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(credit),
				Source: source, SourceID: "s170-" + source}})
			failure := requireCode(t, err, billing.CodeInvalidParam)
			require.NotNil(t, failure.Param, source)
			require.Equal(t, "items[0].source", *failure.Param)
		}
		require.Zero(t, walletRows(t, w, customer), "nothing was granted")
	})
}

// statementPause holds one request's first statement of a name until it is
// released.
type statementPause struct {
	request         atomic.Pointer[string]
	name            string
	paused, release chan struct{}
	once            sync.Once
}

func (p *statementPause) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if want := p.request.Load(); want != nil && history.RequestIDFrom(ctx) == *want && statementName(data.SQL) == p.name {
		p.once.Do(func() {
			close(p.paused)
			<-p.release
		})
	}
	return ctx
}

func (p *statementPause) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A staff read of a wallet counts the credit owed and the balance in one
// snapshot.
func TestCreditAllowanceWalletReads(t *testing.T) {
	t.Run("OR-J23-S171/a-grant-issued-while-a-staff-wallet-read-runs-is-counted-once", func(t *testing.T) {
		pause := &statementPause{name: "ListAccruingRunningCharges", paused: make(chan struct{}), release: make(chan struct{})}
		w := newWorld(t, calendarMonths, func(w *world) {
			pc := w.pool.Config().Copy()
			pc.ConnConfig.Tracer = pause
			pool, err := pgxpool.NewWithConfig(t.Context(), pc)
			require.NoError(t, err)
			t.Cleanup(pool.Close)
			w.deps.Postgres = pool
		})
		w.clock.advanceTo(weekInMonth(t, w, sundayMorning).Add(9 * time.Hour))
		applyAllowances(t, w.alpha, apiCredits)
		customer := creditCustomer()
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)

		// The staff read stops while it reads the balance; the customer's own
		// read issues the week meanwhile. The staff read counts the week's
		// 100 once: owed, as its snapshot holds no grant.
		id := uuid.NewString()
		pause.request.Store(&id)
		route, path, _ := routeRequest("GetCreditBalance", []any{customer, billing.GetCreditBalanceParams{Currency: walletUnit}})
		read := make(chan billing.CreditBalance, 1)
		failed := make(chan error, 1)
		go func() {
			var out billing.CreditBalance
			err := internalengine.Stream(t.Context(), w.alpha, route.Method, path, bytes.NewReader(nil), http.Header{"X-Request-Id": {id}}, func(resp *http.Response) error {
				return json.NewDecoder(resp.Body).Decode(&out)
			})
			if err != nil {
				failed <- err
				return
			}
			read <- out
		}()
		select {
		case <-pause.paused:
		case err := <-failed:
			t.Fatalf("the staff read failed before it read the balance: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("the staff read never read the balance")
		}
		ownRead(t, w, customer)
		require.Len(t, issuedCredits(t, w, customer), 1)
		close(pause.release)
		select {
		case wallet := <-read:
			require.Equal(t, decCredits(100*credit), wallet.AvailableAmount, "the week's credit, counted once")
			require.Equal(t, decCredits(100*credit), wallet.Balance)
		case err := <-failed:
			t.Fatalf("the staff read failed: %v", err)
		}
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
	})
}
