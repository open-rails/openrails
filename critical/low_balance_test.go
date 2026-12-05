//go:build integration

package critical_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// balanceFacts is the data of the customer's host facts of eventType in the
// event log, in the order they were recorded.
func balanceFacts(t *testing.T, w *world, customer billing.CustomerID, eventType string) []map[string]any {
	t.Helper()
	balancesChecked(t, w)
	rows, err := w.pool.Query(t.Context(), "SELECT data FROM "+pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()+
		" WHERE source = 'host' AND subject_type = 'customer' AND subject_id = $1 AND event_type = $2 ORDER BY position", customer.UUID().String(), eventType)
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		require.NoError(t, rows.Scan(&raw))
		var data map[string]any
		require.NoError(t, json.Unmarshal(raw, &data))
		out = append(out, data)
	}
	require.NoError(t, rows.Err())
	return out
}

const balanceDeadlineKind = "openrails.balance_deadline"

func balanceDeadline(t *testing.T, fleet *river.Client[pgx.Tx], customer billing.CustomerID, at time.Time) *rivertype.JobRow {
	t.Helper()
	job, err := findBalanceDeadline(t, fleet, customer, at)
	require.NoError(t, err)
	require.NotNil(t, job, "balance deadline for %s at %s", customer, at)
	return job
}

func findBalanceDeadline(t *testing.T, fleet *river.Client[pgx.Tx], customer billing.CustomerID, at time.Time) (*rivertype.JobRow, error) {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(balanceDeadlineKind).First(100))
	if err != nil {
		return nil, err
	}
	for _, job := range jobs.Jobs {
		var args struct {
			CustomerID uuid.UUID `json:"customer_id"`
			At         time.Time `json:"at"`
		}
		if err := json.Unmarshal(job.EncodedArgs, &args); err != nil {
			return nil, err
		}
		if args.CustomerID == customer.UUID() && args.At.Equal(at) {
			return job, nil
		}
	}
	return nil, nil
}

// runBalanceDeadline runs the persisted job now and waits for it; its worker
// reads the business clock.
func runBalanceDeadline(t *testing.T, fleet *river.Client[pgx.Tx], job *rivertype.JobRow) {
	t.Helper()
	finished := finishJobs(t, fleet, func() []int64 {
		_, err := fleet.JobRetry(t.Context(), job.ID)
		require.NoError(t, err)
		return []int64{job.ID}
	})
	require.Len(t, finished, 1)
	require.Equal(t, river.EventKindJobCompleted, finished[0].Kind, "%+v", finished[0].Job.Errors)
}

// futureNoon starts the world's clock at tomorrow's noon (UTC), hours from
// either midnight.
func futureNoon(w *world) { w.clock.advanceTo(w.clock.nextLocalMidnight(time.UTC).Add(12 * time.Hour)) }

func TestLowBalanceAmounts(t *testing.T) {
	t.Run("OR-J25-S47/usage-that-leaves-the-amount-is-low", func(t *testing.T) {
		w := newWorld(t, lowAt600)
		meterForCapture(t, w)
		customer, _ := fundForBalance(t, w, 1000, nil)
		spend(t, w.alpha, customer, "to-the-amount", 400)
		low := balanceFacts(t, w, customer, "balance.low")
		require.Len(t, low, 1, "a balance at its amount is low")
		require.Equal(t, string(decCredits(600)), low[0]["available_amount"])
		require.Equal(t, string(decCredits(600)), low[0]["low_balance_amount"])
	})
	t.Run("OR-J25-S51/a-customers-own-line-is-an-alert-setting-not-an-account", func(t *testing.T) {
		w := newWorld(t, lowAt600)
		meterForCapture(t, w)
		customer, _ := fundForBalance(t, w, 1000, nil)
		set := func(currency catalog.Currency, amount *int64) []billing.LowBalanceLine {
			t.Helper()
			var dec *catalog.Decimal
			if amount != nil {
				dec = ptr(decIn(*amount, currency))
			}
			res, err := w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{LowBalanceLines: []billing.LowBalanceLine{{Currency: currency, Amount: dec}}})
			require.NoError(t, err)
			return res.Settings.LowBalanceLines
		}
		balances := func() map[catalog.Currency]billing.Wallet {
			t.Helper()
			read, err := w.alpha.Customers().Get(t.Context(), customer)
			require.NoError(t, err)
			out := map[catalog.Currency]billing.Wallet{}
			for _, b := range read.Wallets {
				out[b.Currency] = b
			}
			return out
		}
		require.Equal(t, []billing.LowBalanceLine{{Currency: walletUnit, Amount: ptr(decCredits(800))}}, set(walletUnit, ptr(int64(800))))
		spend(t, w.alpha, customer, "above-the-line", 150)
		require.Empty(t, balanceFacts(t, w, customer, "balance.low"), "850 is above the customer's own 800")
		spend(t, w.alpha, customer, "to-the-line", 50)
		low := balanceFacts(t, w, customer, "balance.low")
		require.Len(t, low, 1, "the customer's own line, not the merchant's 600")
		require.Equal(t, string(decCredits(800)), low[0]["low_balance_amount"])

		// Real-currency wallets hold closed-loop billing credits, so low-balance
		// lines accept registry currencies too (while unknown currencies fail).
		_, err := w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{LowBalanceLines: []billing.LowBalanceLine{{Currency: "EUR", Amount: ptr(decIn(5, "EUR"))}}})
		require.NoError(t, err)
		_, err = w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{LowBalanceLines: []billing.LowBalanceLine{{Currency: "UNKNOWN", Amount: ptr(catalog.Decimal("5"))}}})
		requireCode(t, err, billing.CodeInvalidParam)
		// Clear EUR back to inherit so subsequent assertions inspect only CREDITS.
		_, err = w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{LowBalanceLines: []billing.LowBalanceLine{{Currency: "EUR"}}})
		require.NoError(t, err)
		// A credit line opens a real currency's account in arrears.
		_, err = w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{CreditLimits: []billing.CreditLimit{{Currency: "EUR", Amount: decIn(1000, "EUR")}}})
		require.NoError(t, err)
		require.Contains(t, balances(), catalog.Currency("EUR"))
		require.Equal(t, billing.BillingModeArrears, balances()["EUR"].Receivable.BillingMode)

		beforeZero := balanceFacts(t, w, customer, "balance.low")
		require.Equal(t, []billing.LowBalanceLine{{Currency: walletUnit, Amount: ptr(decCredits(0))}}, set(walletUnit, ptr(int64(0))))
		spend(t, w.alpha, customer, "under-the-merchant-line", 250)
		require.Equal(t, beforeZero, balanceFacts(t, w, customer, "balance.low"), "zero disables the merchant's notice")

		// Clearing CREDITS inherits the merchant's amount and re-arms the alert.
		require.Empty(t, set(walletUnit, nil))
		low = balanceFacts(t, w, customer, "balance.low")
		require.Len(t, low, len(beforeZero)+1)
		require.Equal(t, walletUnit, low[len(beforeZero)]["currency"])
		require.Equal(t, string(decCredits(600)), low[len(beforeZero)]["low_balance_amount"])
	})
	t.Run("OR-J25-S48/a-running-charge-is-low-at-the-amount-at-its-exact-instant-not-a-runway-ahead", func(t *testing.T) {
		w := newWorld(t, futureNoon, lowAt600)
		fleet := quietFleet(t, w)
		customer, _ := fundedCustomer(t, w)
		start := w.clock.Now()
		_, err := w.alpha.Charges().Start(t.Context(), billing.StartRunningChargeParams{Reference: "low-at-the-amount", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(100)})
		require.NoError(t, err)
		require.Empty(t, balanceFacts(t, w, customer, "balance.low"), "a day of spend at its rate is no line: 1000 is over 600")
		// 100 an hour takes 1000 to 600 in four hours exactly.
		lowAt := start.Add(4 * time.Hour)
		job := balanceDeadline(t, fleet, customer, lowAt)
		require.True(t, lowAt.Equal(job.ScheduledAt))
		w.clock.advanceTo(lowAt.Add(-time.Second))
		require.Empty(t, balanceFacts(t, w, customer, "balance.low"), "a second before it, nothing")
		w.clock.advanceTo(lowAt)
		runBalanceDeadline(t, fleet, job)
		low := balanceFacts(t, w, customer, "balance.low")
		require.Len(t, low, 1, "at the instant, once")
		require.Equal(t, string(decCredits(600)), low[0]["available_amount"])
		require.Equal(t, string(decCredits(600)), low[0]["low_balance_amount"])
		require.Equal(t, string(decCredits(100)), low[0]["accrual_rate_per_hour"])
	})
	t.Run("OR-J25-S49/with-no-amount-set-a-running-charge-is-told-only-when-depleted-at-its-exact-instant", func(t *testing.T) {
		w := newWorld(t, futureNoon)
		fleet := quietFleet(t, w)
		customer, _ := fundedCustomer(t, w)
		start := w.clock.Now()
		_, err := w.alpha.Charges().Start(t.Context(), billing.StartRunningChargeParams{Reference: "no-amount", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(100)})
		require.NoError(t, err)
		require.Empty(t, balanceFacts(t, w, customer, "balance.low"), "no amount, no low line")
		depletesAt := start.Add(10 * time.Hour)
		job := balanceDeadline(t, fleet, customer, depletesAt)
		require.True(t, depletesAt.Equal(job.ScheduledAt))
		w.clock.advanceTo(depletesAt)
		runBalanceDeadline(t, fleet, job)
		depleted := balanceFacts(t, w, customer, "balance.depleted")
		require.Len(t, depleted, 1)
		require.Equal(t, "0", depleted[0]["available_amount"])
		require.Equal(t, "0", depleted[0]["low_balance_amount"])
		require.Empty(t, balanceFacts(t, w, customer, "balance.low"))
		require.Zero(t, lowNotices(t, w, customer), "the customer has no low notice either")
	})
	t.Run("OR-J25-S37/funding-supersedes-the-earlier-low-balance-deadline", func(t *testing.T) {
		w := newWorld(t, futureNoon, lowAt600)
		fleet := quietFleet(t, w)
		customer, _ := fundedCustomer(t, w)
		start := w.clock.Now()
		_, err := w.alpha.Charges().Start(t.Context(), billing.StartRunningChargeParams{Reference: "funded-before-low", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(100)})
		require.NoError(t, err)
		earlier := balanceDeadline(t, fleet, customer, start.Add(4*time.Hour))
		w.clock.advanceTo(start.Add(time.Hour))
		fund(t, w.alpha, customer, "running-credit", 500)
		later := balanceDeadline(t, fleet, customer, start.Add(9*time.Hour))
		w.clock.advanceTo(start.Add(4 * time.Hour))
		runBalanceDeadline(t, fleet, earlier)
		checkLowActions(t, w, customer, 0)
		w.clock.advanceTo(start.Add(9 * time.Hour))
		runBalanceDeadline(t, fleet, later)
		checkLowActions(t, w, customer, 1)
	})
	t.Run("a-running-deadline-and-lapsing-credit-tell-one-depletion-at-zero", func(t *testing.T) {
		w := newWorld(t, futureNoon)
		fleet := quietFleet(t, w)
		lapse := w.clock.Now().Add(time.Hour)
		customer, grant := fundForBalance(t, w, 1000, &lapse)
		_, err := w.alpha.Charges().Start(t.Context(), billing.StartRunningChargeParams{Reference: "credit-lapses-before-depletion", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(100)})
		require.NoError(t, err)
		job := balanceDeadline(t, fleet, customer, lapse)
		w.clock.advanceTo(lapse)
		runBalanceDeadline(t, fleet, job)
		require.False(t, runPass(t, fleet))

		requireDepletedNotice(t, w, customer, "expired")
		events := balanceFacts(t, w, customer, "balance.depleted")
		require.Equal(t, "0", events[0]["available_amount"])
		require.EqualValues(t, 900, grantExpired(t, w.alpha, grant))
		walletBalance(t, w.alpha, customer, 0, 0, 0)
	})
}
