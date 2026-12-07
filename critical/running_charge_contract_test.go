//go:build integration

package critical_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/stretchr/testify/require"
)

// runningChargeWorld prices by calendar month, from noon on the first of the
// next month.
func runningChargeWorld(t *testing.T) *world {
	t.Helper()
	return newWorld(t, calendarMonths, func(w *world) { w.clock.advanceTo(w.clock.nextMonthStart(time.UTC).Add(12 * time.Hour)) })
}

func TestRunningChargeContracts(t *testing.T) {
	t.Run("OR-J25-S03", func(t *testing.T) {
		for _, profile := range []string{"before-stop", "after-commit"} {
			t.Run(profile, func(t *testing.T) {
				// Ten minutes before a month's end.
				w := newWorld(t, calendarMonths, func(w *world) {
					end := w.clock.nextMonthStart(time.UTC)
					if end.Sub(w.clock.Now()) < time.Hour {
						end = end.AddDate(0, 1, 0)
					}
					w.clock.advanceTo(end.Add(-10 * time.Minute))
				})
				midnight := w.clock.Now().Add(10 * time.Minute)
				customer, _ := fundedCustomer(t, w)
				provider := newProviderLedger(t, w)
				input := billing.StartUsageSessionParams{Reference: "crashed-stop", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(3600)}
				started, err := w.alpha.UsageSessions().Start(t.Context(), input)
				require.NoError(t, err)
				w.clock.Advance(900 * time.Second)
				stopAt := w.clock.Now()
				child := startWorkerProcess(t, w, provider, func(c *workerProcessConfig) {
					c.StopReference, c.BeforeStop = input.Reference, profile == "before-stop"
				})
				state, err := w.alpha.UsageSessions().Get(t.Context(), input.Reference)
				require.NoError(t, err)
				if profile == "before-stop" {
					require.Equal(t, billing.UsageSessionRunning, state.Status)
					require.Equal(t, decCredits(0), state.PostedAmount)
				} else {
					require.Equal(t, billing.UsageSessionStopped, state.Status)
					require.Equal(t, decCredits(0), state.PostedAmount, "a stop posts nothing")
				}
				child.kill(t)
				// A replacement process receives the host's same durable stop time.
				// No application row or financial result is repaired by the fixture.
				w.clock.Advance(time.Hour)
				restarted := startWorkerProcess(t, w, provider, func(c *workerProcessConfig) { c.StopReference, c.At = input.Reference, stopAt })
				final, err := w.alpha.UsageSessions().Get(t.Context(), input.Reference)
				require.NoError(t, err)
				require.Equal(t, started.ID, final.ID)
				require.Equal(t, billing.UsageSessionStopped, final.Status)
				require.Equal(t, decCredits(0), final.PostedAmount)
				require.Equal(t, decCredits(900), final.ChargedAmount)
				require.WithinDuration(t, stopAt, *final.StoppedAt, time.Microsecond)
				walletBalance(t, w.alpha, customer, 100, 0, 1000)
				restarted.kill(t)
				// Each period's end posts the charge through it: 23:50-00:05
				// is ten minutes on the ending month's invoice and five on the
				// next's, each once.
				fleet := quietFleet(t, w)
				postDays(t, fleet)
				require.Equal(t, []int64{-600, 1000}, ledgerAmounts(t, w.alpha, customer))
				walletBalance(t, w.alpha, customer, 100, 0, 400)
				nextMonth(w)
				postDays(t, fleet)
				postDays(t, fleet)
				require.Equal(t, []int64{-300, -600, 1000}, ledgerAmounts(t, w.alpha, customer))
				walletBalance(t, w.alpha, customer, 100, 0, 100)
				final, err = w.alpha.UsageSessions().Get(t.Context(), input.Reference)
				require.NoError(t, err)
				require.Equal(t, decCredits(900), final.PostedAmount)
				invoices := periodUsageInvoices(t, w.alpha, customer)
				require.Len(t, invoices, 2)
				for i, want := range [][3]any{{decCredits(600), started.StartedAt, midnight}, {decCredits(300), midnight, stopAt}} {
					lines := chargeLines(invoices[i])
					require.Len(t, lines, 1)
					require.Equal(t, started.ID, *lines[0].Usage.UsageSessionID)
					require.Equal(t, want[0].(catalog.Decimal), lines[0].Amount)
					require.True(t, lines[0].Usage.PeriodStartsAt.Equal(want[1].(time.Time)) && lines[0].Usage.PeriodEndsAt.Equal(want[2].(time.Time)),
						"invoice %d's line: %s to %s", i, lines[0].Usage.PeriodStartsAt, lines[0].Usage.PeriodEndsAt)
				}
			})
		}
	})
	t.Run("OR-J25-S01/whole-seconds-post-once-at-explicit-stop", func(t *testing.T) {
		w := runningChargeWorld(t)
		customer, _ := fundedCustomer(t, w)
		input := billing.StartUsageSessionParams{Reference: "compute/session-1", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(3600), MinimumAmount: decCredits(1000), Resource: "gpu"}
		started, err := w.alpha.UsageSessions().Start(t.Context(), input)
		require.NoError(t, err)
		require.Equal(t, billing.UsageSessionRunning, started.Status)
		require.Equal(t, decCredits(0), started.ChargedAmount)
		w.clock.Advance(900*time.Second + 500*time.Millisecond)
		accruing, err := w.alpha.UsageSessions().Get(t.Context(), input.Reference)
		require.NoError(t, err)
		require.Equal(t, decCredits(900), accruing.ChargedAmount)
		require.Equal(t, decCredits(0), accruing.PostedAmount)
		b, err := invoke[*billing.CreditBalance](t.Context(), w.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: walletUnit})
		require.NoError(t, err)
		require.Equal(t, decCredits(1000), b.Balance)
		require.Equal(t, decCredits(900), b.AccruedAmount)
		require.Equal(t, decCredits(100), b.AvailableAmount)
		startedAt := accruing.StartedAt
		stopped, err := w.alpha.UsageSessions().Stop(t.Context(), input.Reference, billing.StopUsageSessionParams{StoppedAt: ptr(w.clock.Now())})
		require.NoError(t, err)
		require.Equal(t, billing.UsageSessionStopped, stopped.Status)
		require.Equal(t, decCredits(900), stopped.ChargedAmount)
		require.Equal(t, decCredits(0), stopped.PostedAmount)
		walletBalance(t, w.alpha, customer, 100, 0, 1000)
		w.clock.Advance(2 * time.Hour)
		final, err := w.alpha.UsageSessions().Get(t.Context(), input.Reference)
		require.NoError(t, err)
		require.Equal(t, decCredits(900), final.ChargedAmount)
		same(t, stopped.StoppedAt, final.StoppedAt)
		// The period's end posts the exact segment once, as a charge line of
		// the period's invoice naming the charge.
		fleet := quietFleet(t, w)
		nextDay(w)
		postDays(t, fleet)
		require.Empty(t, usageDeductions(t, w.alpha, customer), "a day's end posts nothing")
		nextMonth(w)
		postDays(t, fleet)
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 100, 0, 100)
		ledger, err := invoke[*billing.ListPage[billing.CreditTransaction]](t.Context(), w.alpha, "ListCreditTransactions", customer, billing.CreditTransactionListParams{Currency: walletUnit})
		require.NoError(t, err)
		require.Len(t, ledger.Items, 2)
		require.ElementsMatch(t, []int64{1000, -900}, []int64{parseCredits(t, ledger.Items[0].Amount), parseCredits(t, ledger.Items[1].Amount)})
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 1)
		invoice := postedOn(t, w.alpha, deductions[0])
		require.Empty(t, meteredLines(t, *invoice))
		lines := chargeLines(*invoice)
		require.Len(t, lines, 1)
		require.Equal(t, [2]any{started.ID, decCredits(900)}, [2]any{*lines[0].Usage.UsageSessionID, lines[0].Amount})
		require.True(t, lines[0].Usage.PeriodStartsAt.Equal(startedAt) && lines[0].Usage.PeriodEndsAt.Equal(*stopped.StoppedAt), "%+v", lines[0].Usage)
		final, err = w.alpha.UsageSessions().Get(t.Context(), input.Reference)
		require.NoError(t, err)
		require.Equal(t, decCredits(900), final.PostedAmount)
		require.Equal(t, ptr("gpu"), final.Resource, "the charge the line names keeps its resource")
		_, err = w.beta.UsageSessions().Get(t.Context(), input.Reference)
		require.ErrorIs(t, err, billing.ErrNotFound)
	})
	t.Run("OR-J25-S02/concurrent-stops-retain-one-final-segment", func(t *testing.T) {
		w := runningChargeWorld(t)
		customer, _ := fundedCustomer(t, w)
		input := billing.StartUsageSessionParams{Reference: "concurrent-stop", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(3600)}
		started, err := w.alpha.UsageSessions().Start(t.Context(), input)
		require.NoError(t, err)
		w.clock.Advance(300 * time.Second)
		stop := billing.StopUsageSessionParams{StoppedAt: ptr(w.clock.Now())}
		type outcome struct {
			charge *billing.UsageSession
			err    error
		}
		begin := make(chan struct{})
		result := make(chan outcome, 6)
		for range 6 {
			go func() {
				<-begin
				charge, err := w.alpha.UsageSessions().Stop(t.Context(), input.Reference, stop)
				result <- outcome{charge, err}
			}()
		}
		close(begin)
		for range 6 {
			done := <-result
			require.NoError(t, done.err)
			require.Equal(t, started.ID, done.charge.ID)
			require.Equal(t, decCredits(300), done.charge.ChargedAmount)
			require.Equal(t, decCredits(0), done.charge.PostedAmount)
		}
		walletBalance(t, w.alpha, customer, 700, 0, 1000)
		late := billing.StopUsageSessionParams{StoppedAt: ptr(w.clock.Now().Add(time.Second))}
		_, err = w.alpha.UsageSessions().Stop(t.Context(), input.Reference, late)
		require.ErrorIs(t, err, billing.ErrIdempotencyKeyReused)
		code, ok := billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeIdempotencyKeyReused, code)
		// The in-process refusal names the same code.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		_, err = withTx(t, w.alpha, tx).UsageSessions().Stop(t.Context(), input.Reference, late)
		require.NoError(t, tx.Rollback(t.Context()))
		require.ErrorIs(t, err, billing.ErrIdempotencyKeyReused)
		code, ok = billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeIdempotencyKeyReused, code)
		replay, err := w.alpha.UsageSessions().Start(t.Context(), input)
		require.NoError(t, err)
		require.Equal(t, billing.UsageSessionStopped, replay.Status)
		require.Equal(t, decCredits(300), replay.ChargedAmount)
		input.RatePerHour = decCredits(7200)
		_, err = w.alpha.UsageSessions().Start(t.Context(), input)
		require.ErrorIs(t, err, billing.ErrIdempotencyKeyReused)
		walletBalance(t, w.alpha, customer, 700, 0, 1000)
		fleet := quietFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		postDays(t, fleet)
		require.Equal(t, []int64{-300, 1000}, ledgerAmounts(t, w.alpha, customer), "one segment, posted once")
		walletBalance(t, w.alpha, customer, 700, 0, 700)
	})
	t.Run("OR-J25-S04/depletion-notifies-host-and-explicit-stop-never-reopens", func(t *testing.T) {
		w := newWorld(t, futureNoon)
		customer, _ := fundedCustomer(t, w)
		input := billing.StartUsageSessionParams{Reference: "host-work", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(3600), MinimumAmount: decCredits(1001)}
		_, err := w.alpha.UsageSessions().Start(t.Context(), input)
		require.ErrorIs(t, err, billing.ErrInsufficientCredits)
		list, err := invoke[*billing.ListPage[billing.UsageSession]](t.Context(), w.alpha, "ListUsageSessions", billing.UsageSessionListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, list.Items)
		input.MinimumAmount = decCredits(1000)
		_, err = w.alpha.UsageSessions().Start(t.Context(), input)
		require.NoError(t, err)
		w.clock.Advance(1000 * time.Second)
		b, err := invoke[*billing.CreditBalance](t.Context(), w.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: walletUnit})
		require.NoError(t, err)
		require.Equal(t, decCredits(0), b.AvailableAmount)
		list, err = invoke[*billing.ListPage[billing.UsageSession]](t.Context(), w.alpha, "ListUsageSessions", billing.UsageSessionListParams{CustomerID: customer, Depleted: true})
		require.NoError(t, err)
		require.Len(t, list.Items, 1)
		require.Equal(t, input.Reference, list.Items[0].Reference)
		fleet := quietFleet(t, w)
		runBalanceDeadline(t, fleet, balanceDeadline(t, fleet, customer, b.AsOf))
		events, err := invoke[*billing.EventPage](t.Context(), w.alpha, "ListEvents", billing.EventListParams{Types: []string{"balance.depleted"}, Limit: 100})
		require.NoError(t, err)
		require.Len(t, events.Data, 1)
		// The host owns stopping the resource. OpenRails reports depletion and
		// continues accounting actual elapsed work until this explicit stop.
		stopped, err := w.alpha.UsageSessions().Stop(t.Context(), input.Reference, billing.StopUsageSessionParams{})
		require.NoError(t, err)
		require.Equal(t, decCredits(1000), stopped.ChargedAmount)
		w.clock.Advance(time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		final, err := w.alpha.UsageSessions().Get(t.Context(), input.Reference)
		require.NoError(t, err)
		require.Equal(t, billing.UsageSessionStopped, final.Status)
		require.Equal(t, decCredits(1000), final.ChargedAmount)
		// Its accrual is pending until its period's end posts it.
		walletBalance(t, w.alpha, customer, 0, 0, 1000)
		events, err = invoke[*billing.EventPage](t.Context(), w.alpha, "ListEvents", billing.EventListParams{Types: []string{"balance.depleted"}, Limit: 100})
		require.NoError(t, err)
		require.Len(t, events.Data, 1)
	})
	t.Run("depleted-pagination-skips-newer-active-charges-with-capacity", func(t *testing.T) {
		w := newWorld(t, futureNoon)
		start := func(reference string, rate int64) *billing.UsageSession {
			customer, _ := fundedCustomer(t, w)
			charge, err := w.alpha.UsageSessions().Start(t.Context(), billing.StartUsageSessionParams{Reference: reference, CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(rate)})
			require.NoError(t, err)
			return charge
		}
		oldest := start("depleted-oldest", 3600)
		newer := start("depleted-newer", 3600)
		// A full candidate batch can precede the two depleted balances.
		active, _ := fundedCustomer(t, w)
		for i := range 201 {
			_, err := w.alpha.UsageSessions().Start(t.Context(), billing.StartUsageSessionParams{Reference: fmt.Sprintf("active-%d", i), CustomerID: active, Currency: walletUnit, RatePerHour: decCredits(1)})
			require.NoError(t, err)
		}
		w.clock.Advance(time.Hour)
		params := billing.UsageSessionListParams{PageRequest: billing.PageRequest{Limit: 1}, Depleted: true}
		first, err := invoke[*billing.ListPage[billing.UsageSession]](t.Context(), w.alpha, "ListUsageSessions", params)
		require.NoError(t, err)
		require.Len(t, first.Items, 1)
		require.Equal(t, newer.ID, first.Items[0].ID)
		require.NotEmpty(t, first.Next)
		params.Cursor = first.Next
		last, err := invoke[*billing.ListPage[billing.UsageSession]](t.Context(), w.alpha, "ListUsageSessions", params)
		require.NoError(t, err)
		require.Len(t, last.Items, 1)
		require.Equal(t, oldest.ID, last.Items[0].ID)
		require.Empty(t, last.Next)
	})
}
