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
	"github.com/stretchr/testify/require"
)

// throttlePlan rate-limits calls (four a minute, refilled continuously) and
// pings (three in a rolling two minutes); neither is priced.
const throttlePlan = `schema_version: 1
meters:
  calls: {event_type: call, value_property: units, aggregation: sum}
  pings: {event_type: ping, value_property: units, aggregation: sum}
allowances:
  burst: {meter: calls, amount: "0", levels: [{entitlement: plan, amount: "4"}], usage_period: {interval: "1 minute", kind: rate}}
  recent: {meter: pings, amount: "0", levels: [{entitlement: plan, amount: "3"}], usage_period: {interval: "2 minutes", kind: rolling}}
products:
  plan: {display_name: Plan, entitlements: [plan]}
`

func throttled(customer billing.CustomerID, id, event string) billing.AdmitParams {
	return billing.AdmitParams{RequestID: id, CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD",
		Usage: &billing.UsageEstimate{EventType: event, Dimensions: map[string]int64{"units": 1}}}
}

func throttledUsage(customer billing.CustomerID, id, event string, units int64) billing.UsageItem {
	return billing.UsageItem{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD",
		EventType: event, Dimensions: map[string]int64{"units": units}, Source: "critical", SourceID: id}
}

// replicaClients are alpha's handles on each of a replica set's engines.
func replicaClients(t *testing.T, set *replicaSet) []*openrails.Client {
	t.Helper()
	var out []*openrails.Client
	for _, r := range set.replicas {
		client, err := declaredMerchant(r.engine, "alpha")
		require.NoError(t, err)
		out = append(out, client)
	}
	return out
}

func TestRedisAdmission(t *testing.T) {
	t.Run("OR-J23-S76/gates-on-two-replicas-racing-long-jobs-share-their-holds-through-redis-and-overspend-at-most-the-bound", func(t *testing.T) {
		w := newWorld(t, withRedis(t))
		usageMeter(t, w.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		const funded = 20_000
		fund(t, w.alpha, customer, "funded", funded)
		var gates []*openrails.Gate
		for _, client := range replicaClients(t, newReplicaSet(t, w, 2, nil)) {
			gates = append(gates, newGate(t, client, openrails.GateDeps{}))
		}
		// Each gate, on its own replica, starts a long job of one unit every
		// 100 ms until the balance refuses: the other learns of it only
		// through its usage hold, which the replicas share in Redis.
		var admitted atomic.Int64
		var mu sync.Mutex
		var running []*openrails.Ticket
		var wg sync.WaitGroup
		for i, g := range gates {
			wg.Go(func() {
				refusals := 0
				for n := 0; n < 400 && refusals < 3; n++ {
					time.Sleep(100 * time.Millisecond)
					ticket, err := g.Admit(t.Context(), computeWork(customer, fmt.Sprintf("job-%d-%d", i, n), 1))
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
		for _, ticket := range running {
			require.NoError(t, ticket.Capture(t.Context(), new(computeUnits(1))))
		}
		for _, g := range gates {
			gateFlush(t, g)
		}
		line := customerAllowance(t, w.alpha, customer, catalog.BalanceAllowance)
		require.Zero(t, line.Held, "settled usage took every hold's place")
		require.Equal(t, admitted.Load(), line.Used, "every admitted job settled once")
		// Overspend is bounded by the sync lag: what the other gate admits
		// before its holds reach this gate's view, plus one request a gate.
		bound := int64(len(gates)-1)*10*5*100 + int64(len(gates))*100
		require.GreaterOrEqual(t, line.Remaining, -bound, "gates on two replicas overspend at most the bound, whatever the jobs run for")
		require.Less(t, line.Remaining, int64(funded), "they spent the balance")
	})

	t.Run("OR-J23-S79/rate-allowances-count-across-two-replicas-through-redis-and-reset-as-their-windows-pass", func(t *testing.T) {
		w := newWorld(t, withRedis(t))
		applyAllowances(t, w.alpha, throttlePlan)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
		clients := replicaClients(t, newReplicaSet(t, w, 2, nil))
		// Usage reported on either replica counts in one counter.
		settleUsage(t, clients[0], newStream(), numbered(1, throttledUsage(customer, "ping-a", "ping", 2))...)
		settleUsage(t, clients[1], newStream(), numbered(1, throttledUsage(customer, "ping-b", "ping", 1))...)
		for _, client := range clients {
			require.EqualValues(t, 3, customerAllowance(t, client, customer, "recent").Used)
		}
		refused, err := newGate(t, clients[1], openrails.GateDeps{}).Admit(t.Context(), throttled(customer, "ping-past", "ping"))
		require.NoError(t, err)
		require.False(t, refused.Allowed())
		require.Equal(t, billing.DenyAllowanceExhausted, refused.Refusal().DenyCode)
		require.NotNil(t, refused.Refusal().ResetsAt)
		settleUsage(t, clients[0], newStream(), numbered(1, throttledUsage(customer, "calls", "call", 4))...)
		require.EqualValues(t, 4, customerAllowance(t, clients[1], customer, "burst").Used)
		// The rate allowance drains four a minute; the rolling window lets its
		// buckets go once they pass.
		w.clock.Advance(15 * time.Second)
		require.EqualValues(t, 3, customerAllowance(t, clients[1], customer, "burst").Used)
		w.clock.Advance(2*time.Minute + 5*time.Second)
		require.Zero(t, customerAllowance(t, clients[0], customer, "recent").Used)
		require.True(t, gateAdmit(t, newGate(t, clients[0], openrails.GateDeps{}), throttled(customer, "ping-again", "ping")).Allowed())
	})
}
