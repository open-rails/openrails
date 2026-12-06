//go:build integration

package critical_test

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/stretchr/testify/require"
)

// balanceHold is a usage hold of amount on the customer's USD balance.
func balanceHold(customer billing.CustomerID, amount int64) []billing.UsageHold {
	return []billing.UsageHold{{CustomerID: customer, Allowance: catalog.BalanceAllowance, Unit: "USD", Amount: decUSD(amount)}}
}

// balanceView is the customer's CREDITS balance as the observer stream's view
// reads it: what other streams hold, never the observer's own.
func balanceView(t *testing.T, w *world, observer billing.GateSessionID, customer billing.CustomerID) billing.ViewAllowance {
	t.Helper()
	return balanceLineOf(t, w, observer, walletView(customer))
}

// balanceLineOf is the balance line of view's customer in its currency, as
// the observer's view reads it.
func balanceLineOf(t *testing.T, w *world, observer billing.GateSessionID, view billing.ViewParams) billing.ViewAllowance {
	t.Helper()
	out := syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: observer, Views: []billing.ViewParams{view}})
	line := lineOf(t, viewOf(t, out, view.CustomerID), catalog.BalanceAllowance)
	scale := decScale(t, w.alpha, line.Unit)
	require.Equal(t, parseDec(t, line.Capacity, scale)-parseDec(t, line.Used, scale)-parseDec(t, line.Held, scale), parseDec(t, line.Remaining, scale))
	return line
}

// balanceHeldReaches waits until other gates hold held of the customer's
// balance, as the observer's view reads it: an open ticket is a usage hold
// once a sync has passed it.
func balanceHeldReaches(t *testing.T, w *world, observer billing.GateSessionID, customer billing.CustomerID, held int64) billing.ViewAllowance {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		line := balanceView(t, w, observer, customer)
		if parseCredits(t, line.Held) == held {
			return line
		}
		if time.Now().After(deadline) {
			t.Fatalf("other gates hold %s of the balance, want %s", line.Held, decCredits(held))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func computeUnits(n int64) billing.CaptureUsage {
	return billing.CaptureUsage{EventType: "compute", Properties: billing.UsageProperties{"units": n}}
}

// withRedis gives a world the Redis its holds and rate allowances are kept in.
func withRedis(t *testing.T) func(*world) {
	return func(w *world) { w.deps.Redis = criticalRedis(t) }
}

// Usage holds are kept in the admission store, here in Redis.
func TestBalanceHolds(t *testing.T) {
	t.Run("OR-J23-S69/a-long-jobs-balance-hold-reduces-another-gates-available-balance", func(t *testing.T) {
		w := newWorld(t, withRedis(t))
		walletMeter(t, w.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 1000)
		// One unit settled is spent for sure.
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "done", 1))
		// A gate starts a long job estimated at six units and keeps it open.
		g := newGate(t, w.alpha, openrails.GateDeps{})
		long := gateAdmit(t, g, walletWork(customer, "long", 6))
		// Another gate's view states the balance, what is spent, what the
		// first gate holds and what is left for it.
		line := balanceHeldReaches(t, w, newStream(), customer, 600)
		require.Equal(t, decCredits(1000), line.Capacity)
		require.Equal(t, decCredits(100), line.Used, "pending usage is spent for sure")
		require.Equal(t, decCredits(300), line.Remaining, "available is the balance less what is spent and held")
		same(t, billing.CustomerAllowance{CustomerID: customer, Allowance: catalog.BalanceAllowance, Unit: walletUnit, Capacity: decCredits(1000), Used: decCredits(100), Held: decCredits(600), Remaining: decCredits(300)},
			customerAllowance(t, w.alpha, customer, catalog.BalanceAllowance), "the customer's limits read the same")
		// A hold is not money: the balance moves only as usage settles.
		walletBalance(t, w.alpha, customer, 900, 100, 1000)
		require.NoError(t, long.Release(t.Context()))
	})

	t.Run("OR-J23-S70/a-request-past-the-remainder-is-refused-at-the-second-gate", func(t *testing.T) {
		w := newWorld(t, withRedis(t))
		walletMeter(t, w.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 1000)
		first := newGate(t, w.alpha, openrails.GateDeps{})
		long := gateAdmit(t, first, walletWork(customer, "long", 6))
		balanceHeldReaches(t, w, newStream(), customer, 600)
		// The second gate decides on a view less the first gate's hold: 400
		// is left, and a request of 500 is refused there.
		second := newGate(t, w.alpha, openrails.GateDeps{})
		past, err := second.Admit(t.Context(), walletWork(customer, "past", 5))
		require.NoError(t, err)
		require.False(t, past.Allowed(), "600 of the 1000 is held by the first gate")
		require.Equal(t, billing.DenyInsufficientBalance, past.Refusal().DenyCode)
		rest := gateAdmit(t, second, walletWork(customer, "rest", 4))
		require.NoError(t, rest.Release(t.Context()))
		require.NoError(t, long.Release(t.Context()))
	})

	t.Run("OR-J23-S71/a-hold-that-settles-lower-returns-the-difference", func(t *testing.T) {
		w := newWorld(t, withRedis(t))
		walletMeter(t, w.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 1000)
		observer := newStream()
		g := newGate(t, w.alpha, openrails.GateDeps{})
		long := gateAdmit(t, g, walletWork(customer, "long", 6))
		require.Equal(t, decCredits(400), balanceHeldReaches(t, w, observer, customer, 600).Remaining)
		// The job ends at two units: the sync that settles its usage drops its
		// hold, and the 400 it did not use is available again.
		require.NoError(t, long.Capture(t.Context(), new(computeUnits(2))))
		gateFlush(t, g)
		line := balanceView(t, w, observer, customer)
		require.Equal(t, [3]catalog.Decimal{decCredits(200), decCredits(0), decCredits(800)}, [3]catalog.Decimal{line.Used, line.Held, line.Remaining})
		// A job released unused resolves to nothing.
		abandoned := gateAdmit(t, g, walletWork(customer, "abandoned", 3))
		require.Equal(t, decCredits(500), balanceHeldReaches(t, w, observer, customer, 300).Remaining)
		require.NoError(t, abandoned.Release(t.Context()))
		require.Equal(t, decCredits(800), balanceHeldReaches(t, w, observer, customer, 0).Remaining)
		// Another gate admits exactly what is left.
		other := newGate(t, w.alpha, openrails.GateDeps{})
		require.NoError(t, gateAdmit(t, other, walletWork(customer, "difference", 8)).Release(t.Context()))
		walletBalance(t, w.alpha, customer, 800, 200, 1000)
	})

	t.Run("OR-J23-S72/a-lapsed-usage-stream-releases-its-balance-holds", func(t *testing.T) {
		w := newWorld(t, withRedis(t))
		walletMeter(t, w.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 1000)
		syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: newStream(), Holds: walletHold(customer, 600)})
		require.Equal(t, decCredits(400), balanceView(t, w, newStream(), customer).Remaining)
		require.Equal(t, decCredits(600), customerAllowance(t, w.alpha, customer, catalog.BalanceAllowance).Held)
		// Its gate stops syncing: once the stream lapses its hold counts
		// nowhere, though no sync cleared it.
		w.clock.Advance(allowances.StreamLifetime + time.Second)
		line := balanceView(t, w, newStream(), customer)
		require.Equal(t, [3]catalog.Decimal{decCredits(0), decCredits(0), decCredits(1000)}, [3]catalog.Decimal{line.Used, line.Held, line.Remaining})
		require.Equal(t, decCredits(0), customerAllowance(t, w.alpha, customer, catalog.BalanceAllowance).Held)
		walletBalance(t, w.alpha, customer, 1000, 0, 1000)
	})

	t.Run("OR-J23-S73/two-gates-racing-long-jobs-on-a-small-prepaid-balance-overshoot-at-most-the-bound", func(t *testing.T) {
		w := newWorld(t, withRedis(t))
		walletMeter(t, w.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		const funded = 20_000
		fund(t, w.alpha, customer, "funded", funded)
		gates := []*openrails.Gate{newGate(t, w.alpha, openrails.GateDeps{}), newGate(t, w.alpha, openrails.GateDeps{})}
		// Each gate starts a long job of one unit every 100 ms and keeps it
		// running until the balance refuses: the other gate learns of it only
		// through its usage hold.
		var admitted atomic.Int64
		var mu sync.Mutex
		var running []*openrails.Ticket
		var wg sync.WaitGroup
		for i, g := range gates {
			wg.Go(func() {
				refusals := 0
				for n := 0; n < 400 && refusals < 3; n++ {
					time.Sleep(100 * time.Millisecond)
					ticket, err := g.Admit(t.Context(), walletWork(customer, fmt.Sprintf("job-%d-%d", i, n), 1))
					if err != nil {
						t.Errorf("admit: %v", err)
						return
					}
					if !ticket.Allowed() {
						refusals++
						continue
					}
					admitted.Add(100)
					mu.Lock()
					running = append(running, ticket)
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		// The jobs end at their estimates and settle once.
		for _, ticket := range running {
			require.NoError(t, ticket.Capture(t.Context(), new(computeUnits(1))))
		}
		for _, g := range gates {
			gateFlush(t, g)
		}
		line := customerAllowance(t, w.alpha, customer, catalog.BalanceAllowance)
		require.Equal(t, decCredits(0), line.Held, "settled usage took every hold's place")
		require.Equal(t, admitted.Load(), parseCredits(t, line.Used), "every admitted job settled once")
		// The bound: what the other gate admits before its holds reach this
		// gate's view (two of its syncs and one of this gate's, about four
		// intervals with their latency allowed for, here five), plus one
		// request a gate. Without balance holds each gate would spend all of it.
		bound := int64(len(gates)-1)*10*5*100 + int64(len(gates))*100
		require.GreaterOrEqual(t, parseCredits(t, line.Remaining), -bound, "long jobs overshoot at most the bound, whatever they run for")
	})
}

// walletHold is balanceHold in walletUnit.
func walletHold(customer billing.CustomerID, amount int64) []billing.UsageHold {
	return []billing.UsageHold{{CustomerID: customer, Allowance: catalog.BalanceAllowance, Unit: walletUnit, Amount: decCredits(amount)}}
}
