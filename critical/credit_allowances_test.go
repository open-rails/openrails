//go:build integration

package critical_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/merchant"
)

// A credit allowance ("100 CREDITS of API usage a week while holding Pro")
// issues each window a customer uses one free wallet grant in its unit:
// expiring at the window's end, holding the most the customer's levels gave
// it in the window, plus what the window before carried over. A read or
// spend of the wallet issues the current window; usage priced in the unit
// issues the window it fell in when it posts, which falls due as the window
// ends. Views and gates count the credit still owed and write nothing; a
// customer that never uses its wallet has no rows.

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

// rolloverCredits is apiCredits keeping at most 50 and at least 10 credits
// of what a week leaves.
var rolloverCredits = strings.Replace(apiCredits, `amount: "0 CREDITS",`, `amount: "0 CREDITS", max_rollover_amount: "50 CREDITS", min_rollover_amount: "10 CREDITS",`, 1)

// growingRollover is apiCredits keeping up to 150 credits of what a week
// leaves: more than a week's amount, so unspent weeks add up.
var growingRollover = strings.Replace(apiCredits, `amount: "0 CREDITS",`, `amount: "0 CREDITS", max_rollover_amount: "150 CREDITS",`, 1)

// credit is one credit in CREDITS' native units.
var credit = amount("1 CREDITS")

// creditsWorld is a world on calendar months at a Monday 09:00 whose week
// ends in its month, declaring doc; week is that Monday's midnight, where
// the allowance's week starts.
func creditsWorld(t *testing.T, doc string) (*world, time.Time) {
	t.Helper()
	w := newWorld(t, calendarMonths)
	monday := overageMonday(w)
	w.clock.advanceTo(monday)
	applyAllowances(t, w.alpha, doc)
	return w, monday.Truncate(24 * time.Hour)
}

// callUse is n API calls of a customer's, priced in credits.
func callUse(customer billing.CustomerID, id string, n int64) billing.UsageEvent {
	return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: walletUnit, EventType: "api",
		Properties: billing.UsageProperties{"calls": n}, Source: "critical", ID: id}
}

// creditsLineOf is the customer's CREDITS balance line as a gate's view of
// its API calls reads it.
func creditsLineOf(t *testing.T, w *world, customer billing.CustomerID) billing.ViewAllowance {
	t.Helper()
	return balanceLineOf(t, w, newStream(), billing.ViewParams{CustomerID: customer, Invoker: customer.String(), Currency: walletUnit, EventType: ptr("api")})
}

// issuedCredit is a grant a credit allowance issued, as the books hold it.
type issuedCredit struct {
	sourceID          string
	amount, carried   int64
	remaining         int64
	startsAt          time.Time
	endsAt            *time.Time
	spent, expired    int64
	priority, funding string
}

// issuedCredits are the grants the customer's credit allowances issued,
// oldest window first, read from the books without the read that issues.
func issuedCredits(t *testing.T, w *world, customer billing.CustomerID) []issuedCredit {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT g.source_id, g.amount, g.carried_amount, g.remaining, g.effective_at, g.expires_at, g.priority::text, g.funding_source,"+
		" COALESCE((SELECT -sum(x.amount) FROM "+booksTable(w, "wallet_transactions")+" x WHERE x.merchant_id = g.merchant_id AND x.grant_id = g.id AND x.type = 'spend'), 0),"+
		" COALESCE((SELECT -sum(x.amount) FROM "+booksTable(w, "wallet_transactions")+" x WHERE x.merchant_id = g.merchant_id AND x.grant_id = g.id AND x.type = 'expire'), 0)"+
		" FROM "+booksTable(w, "wallet_grants")+" g WHERE g.merchant_id = $1 AND g.customer_id = $2 AND g.source = 'allowance' ORDER BY g.effective_at, g.created_at",
		w.alpha.MerchantID().UUID(), customer.UUID())
	require.NoError(t, err)
	defer rows.Close()
	var out []issuedCredit
	for rows.Next() {
		var g issuedCredit
		var carried *int64
		require.NoError(t, rows.Scan(&g.sourceID, &g.amount, &carried, &g.remaining, &g.startsAt, &g.endsAt, &g.priority, &g.funding, &g.spent, &g.expired))
		require.NotNil(t, carried, "an allowance's grant records what it carried over")
		g.carried, g.startsAt = *carried, g.startsAt.UTC()
		out = append(out, g)
	}
	require.NoError(t, rows.Err())
	return out
}

// walletRows counts the customer's wallet grants and wallets.
func walletRows(t *testing.T, w *world, customer billing.CustomerID) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT (SELECT count(*) FROM "+booksTable(w, "wallet_grants")+" WHERE merchant_id = $1 AND customer_id = $2)"+
		" + (SELECT count(*) FROM "+booksTable(w, "wallets")+" WHERE merchant_id = $1 AND customer_id = $2)", w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&n))
	return n
}

// requireWeek checks a grant is a free week's credit from start: its source
// names the allowance and the week, it is spent before paid grants, and it
// lapses at the week's end.
func requireWeek(t *testing.T, g issuedCredit, start time.Time, amount, carried int64) {
	t.Helper()
	require.Equal(t, "allowance:api-credits:"+start.UTC().Format(time.RFC3339), g.sourceID)
	require.True(t, g.startsAt.Equal(start), "effective at the week's start: %s", g.startsAt)
	require.NotNil(t, g.endsAt)
	require.True(t, g.endsAt.Equal(start.AddDate(0, 0, 7)), "expiring at the week's end: %s", g.endsAt)
	require.EqualValues(t, amount, g.amount)
	require.EqualValues(t, carried, g.carried)
	require.Equal(t, "1", g.priority, "a free grant's priority")
	require.Equal(t, "grant", g.funding)
}

// requireCarry checks a grant is the carry of the week from start: a grant
// of its own, all of it carried over, lapsing with the week.
func requireCarry(t *testing.T, g issuedCredit, start time.Time, amount int64) {
	t.Helper()
	require.Equal(t, "allowance:api-credits:"+start.UTC().Format(time.RFC3339)+":carry", g.sourceID)
	require.True(t, g.startsAt.Equal(start), "effective at the window's start: %s", g.startsAt)
	require.NotNil(t, g.endsAt)
	require.EqualValues(t, amount, g.amount)
	require.EqualValues(t, amount, g.carried, "all of it carried over")
	require.Equal(t, "1", g.priority, "a free grant's priority")
	require.Equal(t, "grant", g.funding)
}

// Each parent's scenarios build their own worlds: three parents keep each
// under the runner's few minutes.
func TestCreditAllowanceWindows(t *testing.T) {
	t.Run("OR-J23-S128/a-credit-allowance-issues-its-weeks-grant-at-the-first-read-of-the-wallet", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		require.Zero(t, walletRows(t, w, customer), "holding Pro writes nothing")
		w.clock.Advance(48 * time.Hour)

		held := grants(t, w.alpha, customer, walletUnit)
		require.Len(t, held, 1)
		g := held[0]
		require.EqualValues(t, 100*credit, g.Amount)
		require.EqualValues(t, 100*credit, g.RemainingAmount)
		require.Equal(t, 1, g.Priority)
		require.Equal(t, billing.WalletFundingGrant, g.FundingSource)
		require.Zero(t, g.PaidAmount)
		require.Equal(t, billing.WalletGrantActive, g.State)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1)
		requireWeek(t, issued[0], week, 100*credit, 0)

		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		require.Len(t, grants(t, w.alpha, customer, walletUnit), 1, "reading again issues nothing")
		require.EqualValues(t, 100*credit, creditsAllowance(t, w, customer).Capacity)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S129/the-next-week-a-read-issues-a-fresh-weeks-grant", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		w.clock.advanceTo(week.AddDate(0, 0, 8).Add(10 * time.Hour))

		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 2)
		requireWeek(t, issued[0], week, 100*credit, 0)
		requireWeek(t, issued[1], week.AddDate(0, 0, 7), 100*credit, 0)
		require.EqualValues(t, 100*credit, issued[0].expired, "last week's lapsed")
		booksAudited(t, w)
	})

	t.Run("OR-J23-S130/without-rollover-what-a-week-leaves-lapses-at-its-end", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s130-calls", 30))
		walletBalance(t, w.alpha, customer, 70*credit, 30*credit, 100*credit)
		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(time.Hour))

		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 2)
		require.EqualValues(t, 30*credit, issued[0].spent, "the week's calls drew its grant")
		require.EqualValues(t, 70*credit, issued[0].expired, "the rest lapsed at its end")
		requireWeek(t, issued[1], week.AddDate(0, 0, 7), 100*credit, 0)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S131/with-rollover-a-week-carries-what-the-last-left-within-its-rollover-amounts", func(t *testing.T) {
		w, week := creditsWorld(t, rolloverCredits)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s131-week-1", 30))

		// 70 left: 50 carries, the most.
		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(time.Hour))
		walletBalance(t, w.alpha, customer, 150*credit, 0, 150*credit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 3)
		require.EqualValues(t, 70*credit, issued[0].expired)
		requireWeek(t, issued[1], week.AddDate(0, 0, 7), 100*credit, 0)
		requireCarry(t, issued[2], week.AddDate(0, 0, 7), 50*credit)

		// 5 left: 10 carries, the least.
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s131-week-2", 145))
		w.clock.advanceTo(week.AddDate(0, 0, 14).Add(time.Hour))
		walletBalance(t, w.alpha, customer, 110*credit, 0, 110*credit)
		issued = issuedCredits(t, w, customer)
		require.Len(t, issued, 5)
		require.EqualValues(t, 145*credit, issued[1].spent+issued[2].spent)
		require.EqualValues(t, 5*credit, issued[1].expired+issued[2].expired)
		requireWeek(t, issued[3], week.AddDate(0, 0, 14), 100*credit, 0)
		requireCarry(t, issued[4], week.AddDate(0, 0, 14), 10*credit)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S152/a-spend-in-the-first-minute-of-a-week-draws-its-free-credit-and-the-carry-follows-the-lapse", func(t *testing.T) {
		w, week := creditsWorld(t, rolloverCredits)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		pack := paidPack(t, w, customer, "s152-pack")
		walletBalance(t, w.alpha, customer, 150*credit, 0, 150*credit)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s152-week-1", 30))

		// A minute into the second week the first's grant has not lapsed
		// (its late usage may still draw it), so what it carries is not
		// known yet. A spend then draws the second week's free 100, not the
		// pack.
		second := week.AddDate(0, 0, 7)
		w.clock.advanceTo(second.Add(time.Minute))
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s152-week-2", 20))
		billNow(t, w, customer, walletUnit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 2, "the week's own amount at once, its carry not yet")
		require.EqualValues(t, 30*credit, issued[0].spent)
		requireWeek(t, issued[1], second, 100*credit, 0)
		require.EqualValues(t, 20*credit, issued[1].spent)
		require.EqualValues(t, 50*credit, packLeft(t, w, customer, pack))

		// Once the first week lapses with 70 left, the second carries 50,
		// the most, as a grant of its own.
		w.clock.advanceTo(second.Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		issued = issuedCredits(t, w, customer)
		require.Len(t, issued, 3)
		require.EqualValues(t, 70*credit, issued[0].expired)
		requireCarry(t, issued[2], second, 50*credit)
		require.EqualValues(t, 180*credit, creditsLineOf(t, w, customer).Remaining)
		walletBalance(t, w.alpha, customer, 180*credit, 0, 180*credit)
		require.Len(t, issuedCredits(t, w, customer), 3, "the carry is written once")
		booksAudited(t, w)
	})

	t.Run("OR-J23-S143/an-idle-week-between-two-used-weeks-still-carries-its-rollover", func(t *testing.T) {
		w, week := creditsWorld(t, growingRollover)
		fleet := quietFleet(t, w)
		held, lapsed := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, held, "pro", 24*60)
		// Pro until the first week ends: none in the second.
		grantAllowanceProduct(t, w.alpha, lapsed, "pro", int(week.AddDate(0, 0, 7).Sub(w.clock.Now())/time.Hour))
		for _, c := range []billing.CustomerID{held, lapsed} {
			walletBalance(t, w.alpha, c, 100*credit, 0, 100*credit)
			settleUsage(t, w.alpha, newStream(), callUse(c, "s143-"+c.String(), 20))
		}
		// The first week posts as it ends, 80 left of each; the second passes
		// unused.
		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		w.clock.advanceTo(week.AddDate(0, 0, 14).Add(time.Hour))
		require.False(t, runPass(t, fleet))
		grantAllowanceProduct(t, w.alpha, lapsed, "pro", 24*30)

		// Held throughout: the idle week carried 80 and held 180, so the third
		// carries 150, the most; a view counts it before a read issues it.
		require.EqualValues(t, 250*credit, creditsLineOf(t, w, held).Remaining)
		walletBalance(t, w.alpha, held, 250*credit, 0, 250*credit)
		issued := issuedCredits(t, w, held)
		require.Len(t, issued, 3, "the idle week issued nothing")
		require.EqualValues(t, 80*credit, issued[0].expired)
		requireWeek(t, issued[1], week.AddDate(0, 0, 14), 100*credit, 0)
		requireCarry(t, issued[2], week.AddDate(0, 0, 14), 150*credit)

		// Without Pro the idle week ended with nothing: the third starts at its
		// amount.
		require.EqualValues(t, 100*credit, creditsLineOf(t, w, lapsed).Remaining)
		walletBalance(t, w.alpha, lapsed, 100*credit, 0, 100*credit)
		issued = issuedCredits(t, w, lapsed)
		require.Len(t, issued, 2, "nothing carried, no carry grant")
		requireWeek(t, issued[1], week.AddDate(0, 0, 14), 100*credit, 0)
		booksAudited(t, w)
	})
}

func TestCreditAllowanceLevels(t *testing.T) {
	t.Run("OR-J23-S132/a-weeks-amount-is-the-last-level-the-customer-qualifies-for-else-the-base", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		pro, maxed, both := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, pro, "pro", 24*60)
		grantAllowanceProduct(t, w.alpha, maxed, "max", 24*60)
		grantAllowanceProduct(t, w.alpha, both, "pro", 24*60)
		grantAllowanceProduct(t, w.alpha, both, "max", 24*60)
		for customer, amount := range map[billing.CustomerID]int64{pro: 100 * credit, maxed: 300 * credit, both: 300 * credit} {
			walletBalance(t, w.alpha, customer, amount, 0, amount)
			issued := issuedCredits(t, w, customer)
			require.Len(t, issued, 1, "levels never add up")
			requireWeek(t, issued[0], week, amount, 0)
		}
	})

	t.Run("OR-J23-S133/a-customer-without-a-qualifying-entitlement-is-issued-nothing", func(t *testing.T) {
		w, _ := creditsWorld(t, apiCredits)
		pro, none := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, pro, "pro", 24*60)
		fund(t, w.alpha, none, "s133-gift", 5*credit)
		walletBalance(t, w.alpha, pro, 100*credit, 0, 100*credit)

		// The base is 0: a read, a view and its listing issue none.
		walletBalance(t, w.alpha, none, 5*credit, 0, 5*credit)
		require.Len(t, grants(t, w.alpha, none, walletUnit), 1, "the gift alone")
		require.Empty(t, issuedCredits(t, w, none))
		require.EqualValues(t, 5*credit, creditsLineOf(t, w, none).Capacity)
	})

	t.Run("OR-J23-S134/a-higher-level-gained-mid-week-issues-the-difference-and-the-week-keeps-the-most-it-held", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer, gate := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		grantAllowanceProduct(t, w.alpha, gate, "pro", 24*60)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)

		// Max for a day from Tuesday: the week's 300, the 200 more as a
		// second grant of the same week.
		w.clock.Advance(24 * time.Hour)
		grantAllowanceProduct(t, w.alpha, customer, "max", 24)
		grantAllowanceProduct(t, w.alpha, gate, "max", 24)
		require.EqualValues(t, 300*credit, creditsLineOf(t, w, gate).Remaining, "a view counts the week's 300 before any read")
		require.Zero(t, walletRows(t, w, gate))
		walletBalance(t, w.alpha, customer, 300*credit, 0, 300*credit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 2)
		requireWeek(t, issued[0], week, 100*credit, 0)
		require.Equal(t, "allowance:api-credits:"+week.Format(time.RFC3339)+":30000", issued[1].sourceID)
		require.EqualValues(t, 200*credit, issued[1].amount)

		// Max lapsed on Wednesday: the week keeps its 300; the next is Pro's.
		w.clock.Advance(48 * time.Hour)
		walletBalance(t, w.alpha, customer, 300*credit, 0, 300*credit)
		require.Len(t, issuedCredits(t, w, customer), 2)
		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(time.Hour))
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		issued = issuedCredits(t, w, customer)
		require.Len(t, issued, 3)
		requireWeek(t, issued[2], week.AddDate(0, 0, 7), 100*credit, 0)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S135/losing-the-entitlement-keeps-the-weeks-credit-and-issues-none-the-next-week", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := billing.CustomerID(uuid.New())
		fleet := quietFleet(t, w)
		// Pro until Wednesday 09:00.
		grantAllowanceProduct(t, w.alpha, customer, "pro", 48)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		w.clock.Advance(72 * time.Hour)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		require.Len(t, issuedCredits(t, w, customer), 1)

		// The week's credit lapses at its end; without Pro no week follows.
		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(time.Hour))
		require.False(t, runPass(t, fleet))
		walletBalance(t, w.alpha, customer, 0, 0, 0)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1, "no week without Pro")
		require.EqualValues(t, 100*credit, issued[0].expired)
		require.Zero(t, creditsLineOf(t, w, customer).Capacity)
	})

}

// firstUseCredits is apiCredits in 90 days a first use opens.
var firstUseCredits = strings.Replace(apiCredits, `usage_period: {interval: "1 week"}`, `usage_period: {interval: "90 days", anchor: first_use}`, 1)

// monthlyRollover is apiCredits by the calendar month, keeping up to 500
// credits of what a month leaves: idle months add up.
var monthlyRollover = strings.Replace(apiCredits, `usage_period: {interval: "1 week"}, amount: "0 CREDITS",`,
	`usage_period: {interval: "1 month"}, amount: "0 CREDITS", max_rollover_amount: "500 CREDITS",`, 1)

// sixtyDays is apiCredits in calendar windows of 60 days.
var sixtyDays = strings.Replace(apiCredits, `usage_period: {interval: "1 week"}`, `usage_period: {interval: "60 days"}`, 1)

// Windows longer than the 40 days a credit stamp is kept: their grants are
// read back from the books whatever their age.
func TestCreditAllowanceLongWindows(t *testing.T) {
	t.Run("OR-J23-S144/a-90-day-first-use-allowance-issues-once-across-its-90-days-of-reads", func(t *testing.T) {
		w, _ := creditsWorld(t, firstUseCredits)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*120)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1)
		opened := issued[0]
		require.NotNil(t, opened.endsAt)
		require.True(t, opened.endsAt.Equal(opened.startsAt.AddDate(0, 0, 90)), "a 90-day window: %s to %s", opened.startsAt, opened.endsAt)

		// Reads long after it opened find it open still.
		for _, day := range []int{41, 60, 85} {
			w.clock.advanceTo(opened.startsAt.AddDate(0, 0, day))
			walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
			require.Len(t, issuedCredits(t, w, customer), 1, "day %d issues nothing", day)
			require.EqualValues(t, 100*credit, creditsLineOf(t, w, customer).Remaining, "day %d's view", day)
		}

		// Once it ends, the next read opens the next.
		w.clock.advanceTo(opened.endsAt.Add(time.Hour))
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		issued = issuedCredits(t, w, customer)
		require.Len(t, issued, 2)
		require.EqualValues(t, 100*credit, issued[0].expired)
		require.True(t, issued[1].startsAt.Equal(*opened.endsAt), "the next window opens at the bucket of its first use: %s", issued[1].startsAt)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S146/a-monthly-allowances-rollover-survives-two-idle-months", func(t *testing.T) {
		w, _ := creditsWorld(t, monthlyRollover)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*150)
		fleet := quietFleet(t, w)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s146-calls", 20))
		month := issuedCredits(t, w, customer)[0].startsAt
		require.Equal(t, 1, month.Day(), "a calendar month")

		// The month posts as it ends, 80 left; the next two pass unused.
		for i := 1; i <= 3; i++ {
			w.clock.advanceTo(month.AddDate(0, i, 0).Add(10 * time.Minute))
			require.False(t, runPass(t, fleet))
		}
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1, "idle months issue nothing")
		require.EqualValues(t, 20*credit, issued[0].spent)
		require.EqualValues(t, 80*credit, issued[0].expired)

		// Each idle month kept its 100 and what the one before left: 180,
		// then 280, all of it carried into the fourth. A view counts it
		// before a read issues it.
		fourth := month.AddDate(0, 3, 0)
		w.clock.advanceTo(fourth.Add(9 * time.Hour))
		require.EqualValues(t, 380*credit, creditsLineOf(t, w, customer).Remaining)
		walletBalance(t, w.alpha, customer, 380*credit, 0, 380*credit)
		issued = issuedCredits(t, w, customer)
		require.Len(t, issued, 3)
		require.Equal(t, "allowance:api-credits:"+fourth.Format(time.RFC3339), issued[1].sourceID)
		require.EqualValues(t, 100*credit, issued[1].amount)
		require.Zero(t, issued[1].carried)
		requireCarry(t, issued[2], fourth, 280*credit)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S147/a-level-raised-45-days-into-a-60-day-window-issues-the-difference", func(t *testing.T) {
		w, _ := creditsWorld(t, sixtyDays)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*150)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		first := issuedCredits(t, w, customer)[0]
		require.NotNil(t, first.endsAt)
		require.True(t, first.endsAt.Equal(first.startsAt.AddDate(0, 0, 60)), "a 60-day window: %s to %s", first.startsAt, first.endsAt)

		// The next window, first read an hour in.
		w.clock.advanceTo(first.endsAt.Add(time.Hour))
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		start := *first.endsAt

		// Max for a day from its 45th: the window's 300, the 200 more as a
		// second grant of the same window.
		w.clock.advanceTo(start.AddDate(0, 0, 45))
		grantAllowanceProduct(t, w.alpha, customer, "max", 24)
		require.EqualValues(t, 300*credit, creditsLineOf(t, w, customer).Remaining)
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
	t.Run("OR-J23-S136/concurrent-reads-and-spends-issue-one-grant-for-the-week", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s136-calls", 10))
		var wg sync.WaitGroup
		errs := make(chan error, 12)
		for i := range 12 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var err error
				switch i % 4 {
				case 0:
					_, err = invoke[*billing.Wallet](t.Context(), w.alpha, "GetWallet", customer, billing.GetWalletParams{Currency: walletUnit})
				case 1:
					_, err = invoke[*billing.ListPage[billing.WalletGrant]](t.Context(), w.alpha, "ListWalletGrants", billing.WalletGrantListParams{CustomerID: customer, Currency: walletUnit})
				case 2:
					_, err = invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), w.alpha, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
				default:
					_, err = embedded.Graph(w.engine).Runtime.LedgerService.BillUsageNow(merchant.WithID(t.Context(), w.alpha.MerchantID()), customer.UUID(), walletUnit, w.clock.Now())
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
		requireWeek(t, issued[0], week, 100*credit, 0)
		require.EqualValues(t, 10*credit, issued[0].spent)
		walletBalance(t, w.alpha, customer, 90*credit, 0, 90*credit)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S137/an-idle-customer-has-no-rows-and-its-first-read-issues-only-the-week-it-falls-in", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		for i := range 2 {
			require.EqualValues(t, 100*credit, creditsLineOf(t, w, customer).Remaining, "week %d's view", i)
			w.clock.advanceTo(week.AddDate(0, 0, 7*(i+1)).Add(time.Hour))
			require.False(t, runPass(t, fleet))
		}
		require.Zero(t, walletRows(t, w, customer), "views and passes write nothing")

		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1, "weeks nobody used issue nothing after the fact")
		requireWeek(t, issued[0], week.AddDate(0, 0, 14), 100*credit, 0)
	})

	t.Run("OR-J23-S138/usage-priced-in-the-unit-draws-the-weeks-grant-before-a-pack-at-the-paid-priority", func(t *testing.T) {
		w, _ := creditsWorld(t, apiCredits)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		// A pack spent after free grants that lapses sooner than the week.
		soon := w.clock.Now().Add(24 * time.Hour)
		_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: 50 * credit,
			Source: "critical", SourceID: "s138-pack", Priority: ptr(2), ExpiresAt: &soon}})
		require.NoError(t, err)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s138-calls", 30))
		billNow(t, w, customer, walletUnit)

		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1)
		require.EqualValues(t, 30*credit, issued[0].spent, "the week's grant pays first")
		for _, g := range grants(t, w.alpha, customer, walletUnit) {
			if g.SourceID != nil && *g.SourceID == "s138-pack" {
				require.EqualValues(t, 50*credit, g.RemainingAmount, "the pack is untouched")
			}
		}
		walletBalance(t, w.alpha, customer, 120*credit, 0, 120*credit)
		booksAudited(t, w)
	})

	t.Run("OR-J23-S139/a-view-counts-the-weeks-credit-still-owed-and-writes-nothing", func(t *testing.T) {
		w, _ := creditsWorld(t, apiCredits)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		line := creditsLineOf(t, w, customer)
		require.EqualValues(t, 100*credit, line.Capacity)
		require.EqualValues(t, 100*credit, line.Remaining)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s139-calls", 20))
		line = creditsLineOf(t, w, customer)
		require.EqualValues(t, 20*credit, line.Used)
		require.EqualValues(t, 80*credit, line.Remaining)
		require.Empty(t, issuedCredits(t, w, customer), "a view issues nothing")
	})

	t.Run("OR-J23-S140/a-gate-only-customers-week-of-calls-is-free-on-its-bill-as-its-view-showed", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		pack := paidPack(t, w, customer, "s140-pack")
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s140-calls", 40))
		require.EqualValues(t, 110*credit, creditsLineOf(t, w, customer).Remaining)
		require.Empty(t, issuedCredits(t, w, customer))

		// Minutes after the week ends its calls post against its grant.
		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1)
		requireWeek(t, issued[0], week, 100*credit, 0)
		require.EqualValues(t, 40*credit, issued[0].spent)
		require.EqualValues(t, 60*credit, issued[0].expired)

		// The month's bill: the 40 calls cost 40 credits, all paid, none
		// forgiven or bought on account.
		nextMonth(w)
		require.False(t, runPass(t, fleet))
		require.Equal(t, []lineForgiveness{{"calls", 40 * credit, 0}}, creditForgiveness(t, w, customer))
		for _, g := range grants(t, w.alpha, customer, walletUnit) {
			require.NotEqual(t, billing.WalletFundingPurchase, g.FundingSource, "nothing bought on account")
		}
		require.EqualValues(t, 50*credit, packLeft(t, w, customer, pack), "the week's grant paid, not the pack")
		booksAudited(t, w)
	})

	t.Run("OR-J23-S141/a-gate-only-customers-next-week-view-is-not-reduced-by-last-weeks-calls", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		pack := paidPack(t, w, customer, "s141-pack")
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s141-calls", 90))
		require.EqualValues(t, 60*credit, creditsLineOf(t, w, customer).Remaining)

		w.clock.advanceTo(week.AddDate(0, 0, 7).Add(10 * time.Minute))
		require.False(t, runPass(t, fleet))
		line := creditsLineOf(t, w, customer)
		require.Zero(t, line.Used, "last week's calls posted against last week's grant")
		require.EqualValues(t, 150*credit, line.Remaining, "this week's 100 whole, and the pack")
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1, "this week's grant waits for a use")
		require.EqualValues(t, 90*credit, issued[0].spent)
		require.EqualValues(t, 50*credit, packLeft(t, w, customer, pack))
	})

	t.Run("OR-J23-S148/a-call-admitted-before-the-week-ends-and-synced-after-it-draws-that-weeks-grant", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		fleet := quietFleet(t, w)
		pack := paidPack(t, w, customer, "s148-pack")
		walletBalance(t, w.alpha, customer, 150*credit, 0, 150*credit)
		settleUsage(t, w.alpha, newStream(), callUse(customer, "s148-week", 30))

		// A call admitted at 23:59:30 on Sunday syncs at 00:00:40, an expiry
		// pass running between.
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

	t.Run("OR-J23-S149/a-wallet-read-with-nothing-owed-writes-nothing-and-waits-on-no-spend-lock", func(t *testing.T) {
		w, _ := creditsWorld(t, apiCredits)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		rows := walletRows(t, w, customer)

		// Another transaction holds the customer's spend lock until it
		// commits, as a posting does. The week is issued, so its reads owe
		// nothing: they answer without waiting and write nothing.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(t.Context(), "SELECT id FROM "+booksTable(w, "customers")+" WHERE merchant_id = $1 AND id = $2 FOR NO KEY UPDATE",
			w.alpha.MerchantID().UUID(), customer.UUID())
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		started := time.Now()
		_, err = invoke[*billing.Wallet](ctx, w.alpha, "GetWallet", customer, billing.GetWalletParams{Currency: walletUnit})
		require.NoError(t, err, "GetWallet")
		_, err = invoke[*billing.ListPage[billing.WalletGrant]](ctx, w.alpha, "ListWalletGrants", billing.WalletGrantListParams{CustomerID: customer, Currency: walletUnit})
		require.NoError(t, err, "ListWalletGrants")
		_, err = invoke[*billing.ListPage[billing.CustomerAllowance]](ctx, w.alpha, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
		require.NoError(t, err, "ListCustomerAllowances")
		require.Less(t, time.Since(started), 2*time.Second, "the reads waited on no lock")
		require.NoError(t, tx.Rollback(t.Context()))
		require.Equal(t, rows, walletRows(t, w, customer), "the reads wrote nothing")
		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
	})

	t.Run("OR-J23-S142/a-staff-grant-naming-the-allowance-source-is-refused-and-the-week-still-issues", func(t *testing.T) {
		w, week := creditsWorld(t, apiCredits)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		// The source and the key a credit allowance writes are the system's:
		// a caller's grant naming either is refused, naming the field.
		for field, item := range map[string]billing.CreateWalletGrantParams{
			"source":    {CustomerID: customer, Currency: walletUnit, Amount: credit, Source: "allowance", SourceID: "s142-source"},
			"source_id": {CustomerID: customer, Currency: walletUnit, Amount: credit, Source: "critical", SourceID: "allowance:api-credits:" + week.Format(time.RFC3339)},
		} {
			_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{item})
			failure := requireCode(t, err, billing.CodeInvalidParam)
			require.NotNil(t, failure.Param, field)
			require.Equal(t, "items[0]."+field, *failure.Param)
		}
		require.Zero(t, walletRows(t, w, customer), "nothing was granted")

		walletBalance(t, w.alpha, customer, 100*credit, 0, 100*credit)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1)
		requireWeek(t, issued[0], week, 100*credit, 0)
	})

	t.Run("OR-J23-S145/a-credit-allowance-whose-windows-follow-a-subscription-or-pricing-period-is-refused", func(t *testing.T) {
		w, _ := creditsWorld(t, apiCredits)
		// Such a window moves with the customer's anchors, and a moved
		// window would issue again: credit follows the calendar or a first
		// use, by a document and by SetAllowance alike.
		for _, period := range []string{`{interval: "1 month", anchor: subscription}`, `{interval: billing_period}`} {
			document, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nallowances:\n  moving-credits: {amount: \"10 CREDITS\", usage_period: " + period + "}\n"))
			require.NoError(t, err)
			receipt, err := declare(t, w.alpha, document)
			requireCode(t, err, billing.CodeCatalogApplyFailed)
			require.Len(t, receipt.Failed, 1, period)
			require.Equal(t, "moving-credits", receipt.Failed[0].Key)
			require.Contains(t, receipt.Failed[0].Message, "calendar or first_use", period)
		}
		for _, period := range []catalog.UsagePeriod{{Interval: "1 month", Anchor: catalog.AnchorSubscription}, {Interval: catalog.BillingPeriodInterval}} {
			_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "moving-credits", billing.SetAllowanceParams{Amount: "10 CREDITS", UsagePeriod: &period})
			failure := requireCode(t, err, billing.CodeInvalidParam)
			require.NotNil(t, failure.Param)
			require.Equal(t, "usage_period", *failure.Param)
			require.Contains(t, failure.Message, "calendar or first_use")
		}
		_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "GetAllowance", "moving-credits")
		requireCode(t, err, billing.CodeAllowanceNotFound)

		for _, period := range []catalog.UsagePeriod{{Interval: "1 month"}, {Interval: "5 hours", Anchor: catalog.AnchorFirstUse}} {
			_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "moving-credits", billing.SetAllowanceParams{Amount: "10 CREDITS", UsagePeriod: &period})
			require.NoError(t, err, "%+v", period)
		}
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

// givenBack is a grant of usage given back, as the books hold it.
type givenBack struct {
	amount    int64
	expiresAt *time.Time
}

// givenBackTo are the customer's grants of usage given back, oldest first.
func givenBackTo(t *testing.T, w *world, customer billing.CustomerID) []givenBack {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT amount, expires_at FROM "+booksTable(w, "wallet_grants")+
		" WHERE merchant_id = $1 AND customer_id = $2 AND source = 'usage_reversal' ORDER BY created_at, id", w.alpha.MerchantID().UUID(), customer.UUID())
	require.NoError(t, err)
	defer rows.Close()
	var out []givenBack
	for rows.Next() {
		var g givenBack
		require.NoError(t, rows.Scan(&g.amount, &g.expiresAt))
		out = append(out, g)
	}
	require.NoError(t, rows.Err())
	return out
}

// Usage that posts lower than it did (a volume tier crossed late) gives back
// what it drew: credit an allowance issued lives no longer than the grant it
// came from; any other credit comes back as a grant that never lapses.
func TestCreditAllowanceUsageFalls(t *testing.T) {
	t.Run("OR-J23-S150/usage-falling-in-its-week-gives-back-the-weeks-credit-lapsing-with-the-week", func(t *testing.T) {
		w, week := creditsWorld(t, volumeCredits)
		customer := billing.CustomerID(uuid.New())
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
		pro, funded := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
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

		// The week's credit had lapsed: none of it comes back.
		require.Empty(t, givenBackTo(t, w, pro))
		walletBalance(t, w.alpha, pro, 100*credit, 0, 100*credit)
		// A grant that never lapses gives back as before.
		back := givenBackTo(t, w, funded)
		require.Len(t, back, 1)
		require.EqualValues(t, 20*credit, back[0].amount)
		require.Nil(t, back[0].expiresAt)
		walletBalance(t, w.alpha, funded, 40*credit, 0, 40*credit)
		booksAudited(t, w)
	})
}

// paidPack funds the customer 50 credits at the paid priority, never
// lapsing: credit a gate-only customer's week must not draw first.
func paidPack(t *testing.T, w *world, customer billing.CustomerID, id string) string {
	t.Helper()
	_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: 50 * credit,
		Source: "critical", SourceID: id, Priority: ptr(2)}})
	require.NoError(t, err)
	return id
}

// packLeft is what is left of the customer's grant funded at id, read from
// the books without the read that issues.
func packLeft(t *testing.T, w *world, customer billing.CustomerID, id string) int64 {
	t.Helper()
	var left int64
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT remaining FROM "+booksTable(w, "wallet_grants")+" WHERE merchant_id = $1 AND customer_id = $2 AND source_id = $3",
		w.alpha.MerchantID().UUID(), customer.UUID(), id).Scan(&left))
	return left
}

// creditForgiveness are the customer's CREDITS usage invoices' metered
// lines: meter, amount and what was forgiven.
func creditForgiveness(t *testing.T, w *world, customer billing.CustomerID) []lineForgiveness {
	t.Helper()
	var out []lineForgiveness
	for _, invoice := range periodUsageInvoices(t, w.alpha, customer) {
		if invoice.Currency == walletUnit {
			for _, l := range meteredLines(t, invoice) {
				out = append(out, lineForgiveness{l.meter, l.amount, l.forgiven})
			}
		}
	}
	return out
}

// creditsAllowance is the customer's CREDITS balance line as its allowances
// list it.
func creditsAllowance(t *testing.T, w *world, customer billing.CustomerID) billing.CustomerAllowance {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), w.alpha, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
	require.NoError(t, err)
	for _, line := range page.Items {
		if line.Allowance == catalog.BalanceAllowance && line.Unit == walletUnit {
			return line
		}
	}
	t.Fatalf("no CREDITS balance line")
	return billing.CustomerAllowance{}
}
