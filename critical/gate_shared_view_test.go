//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// appRedis is a host app's own Redis for its gates to share a view in: the
// disposable Redis under a prefix of the scenario's own, whose keys it
// deletes, one GateDeps a gate, reached at its address ("" directly).
func appRedis(t *testing.T, addresses ...string) []openrails.GateDeps {
	t.Helper()
	prefix := "critical-app:" + uuid.NewString() + ":"
	var out []openrails.GateDeps
	for _, address := range addresses {
		options, err := redis.ParseURL(os.Getenv("OPENRAILS_CRITICAL_REDIS_URL"))
		require.NoError(t, err, "OPENRAILS_CRITICAL_REDIS_URL must name a disposable Redis")
		if address != "" {
			options.Addr = address
		}
		client := redis.NewClient(options)
		t.Cleanup(func() { _ = client.Close() })
		out = append(out, openrails.GateDeps{Redis: client, RedisPrefix: prefix})
	}
	cleanup := criticalRedis(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for keys := cleanup.Scan(ctx, 0, prefix+"*", 1000).Iterator(); keys.Next(ctx); {
			cleanup.Del(ctx, keys.Val())
		}
	})
	return out
}

// raceAdmits admits n requests on each gate at once and answers the
// admitted tickets, released when the scenario ends.
func raceAdmits(t *testing.T, gates []*openrails.Gate, n int, request func(gate, i int) billing.AdmitParams) []*openrails.Ticket {
	t.Helper()
	var mu sync.Mutex
	var admitted []*openrails.Ticket
	var wg sync.WaitGroup
	for g, gate := range gates {
		for i := range n {
			wg.Go(func() {
				ticket, err := gate.Admit(t.Context(), request(g, i))
				if err != nil {
					t.Errorf("admit: %v", err)
					return
				}
				if ticket.Allowed() {
					mu.Lock()
					admitted = append(admitted, ticket)
					mu.Unlock()
				}
			})
		}
	}
	wg.Wait()
	t.Cleanup(func() {
		for _, ticket := range admitted {
			_ = ticket.Release(context.Background())
		}
	})
	return admitted
}

// warmGates gives each gate the customer's view.
func warmGates(t *testing.T, gates []*openrails.Gate, request func(id string) billing.AdmitParams) {
	t.Helper()
	for i, g := range gates {
		require.NoError(t, gateAdmit(t, g, request(fmt.Sprintf("warm-%d", i))).Release(t.Context()))
	}
}

func TestGateSharedView(t *testing.T) {
	t.Run("OR-J23-S86/gates-of-one-app-sharing-its-redis-never-admit-past-a-small-balance-or-a-rate-limit-between-syncs", func(t *testing.T) {
		w := newWorld(t, withRedis(t))
		applyAllowances(t, w.alpha, throttlePlan)
		walletMeter(t, w.alpha, 100)
		clients := replicaClients(t, newReplicaSet(t, w, 2, nil))
		app := appRedis(t, "", "")
		for _, shared := range []bool{true, false} {
			var gates []*openrails.Gate
			for i, client := range clients {
				deps := openrails.GateDeps{}
				if shared {
					deps = app[i]
				}
				gates = append(gates, newGate(t, client, deps))
			}
			// A balance of ten units, and a rate limit of four calls a
			// minute: each replica races for all of either before its next
			// sync.
			customer := billing.CustomerID(uuid.New())
			fund(t, w.alpha, customer, "funded", 1000)
			grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
			warmGates(t, gates, func(id string) billing.AdmitParams { return walletWork(customer, id, 1) })
			warmGates(t, gates, func(id string) billing.AdmitParams { return throttled(customer, id, "call") })
			units := raceAdmits(t, gates, 10, func(g, i int) billing.AdmitParams { return walletWork(customer, fmt.Sprintf("job-%d-%d", g, i), 1) })
			calls := raceAdmits(t, gates, 4, func(g, i int) billing.AdmitParams {
				return throttled(customer, fmt.Sprintf("call-%d-%d", g, i), "call")
			})
			if shared {
				require.Len(t, units, 10, "the replicas share the balance's ten units")
				require.Len(t, calls, 4, "the replicas share the rate limit's four calls")
			} else {
				require.Greater(t, len(units), 10, "without a shared view each replica spends the balance on its own")
				require.Greater(t, len(calls), 4, "without a shared view each replica spends the rate limit on its own")
			}
		}
	})

	t.Run("OR-J23-S87/a-gate-whose-app-redis-is-out-of-reach-decides-on-its-own-view-and-rewrites-its-holds-there-once-it-answers", func(t *testing.T) {
		w := newWorld(t, withRedis(t))
		walletMeter(t, w.alpha, 100)
		clients := replicaClients(t, newReplicaSet(t, w, 2, nil))
		options, err := redis.ParseURL(os.Getenv("OPENRAILS_CRITICAL_REDIS_URL"))
		require.NoError(t, err)
		link := newStorageLink(t, options.Addr)
		address := link.listener.Addr().String()
		app := appRedis(t, address, "")
		one, two := newGate(t, clients[0], app[0]), newGate(t, clients[1], app[1])
		funded := func(id string) billing.CustomerID {
			customer := billing.CustomerID(uuid.New())
			fund(t, w.alpha, customer, id, 1000)
			warmGates(t, []*openrails.Gate{one, two}, func(id string) billing.AdmitParams { return walletWork(customer, id, 1) })
			return customer
		}

		// Its Redis gone, the first gate decides alone: a long job of six
		// units, which OpenRails learns of from its next sync with empty
		// SharedEpoch, so the second gate sees it immediately without any
		// 10s blind window even while Redis stays disconnected.
		customer := funded("taken-while-down")
		link.cut()
		long := gateAdmit(t, one, walletWork(customer, "long", 6))
		t.Cleanup(func() { _ = long.Release(context.Background()) })
		balanceHeldReaches(t, w, newStream(), customer, 600)
		// Wait past viewFresh so two fetches a fresh view from OpenRails while
		// one is STILL cut off from Redis: OpenRails counts one's hold because
		// one reported it with empty SharedEpoch.
		time.Sleep(2500 * time.Millisecond)
		probe := raceAdmits(t, []*openrails.Gate{two}, 10, func(_, i int) billing.AdmitParams { return walletWork(customer, fmt.Sprintf("while-cut-%d", i), 1) })
		require.Len(t, probe, 4, "no blind window while peer is cut off from Redis")
		for _, ticket := range probe {
			require.NoError(t, ticket.Release(t.Context()))
		}

		// Back, it writes what it holds before its syncs report it there:
		// the other gate shares the four units left, not ten.
		link = newStorageLink(t, options.Addr, address)
		time.Sleep(3 * time.Second)
		admitted := raceAdmits(t, []*openrails.Gate{two}, 10, func(_, i int) billing.AdmitParams { return walletWork(customer, fmt.Sprintf("job-%d", i), 1) })
		require.Len(t, admitted, 4, "the shared view counts the hold taken while Redis was out of reach")

		// A hold written before Redis went is let go while it is gone: the
		// write fails once the gate has dequeued it, and the rewrite sets it.
		customer = funded("let-go-while-down")
		job := gateAdmit(t, one, walletWork(customer, "job", 6))
		link.cut()
		require.NoError(t, job.Release(t.Context()))
		time.Sleep(time.Second)
		newStorageLink(t, options.Addr, address)
		time.Sleep(3 * time.Second)
		admitted = raceAdmits(t, []*openrails.Gate{two}, 12, func(_, i int) billing.AdmitParams { return walletWork(customer, fmt.Sprintf("job-%d", i), 1) })
		require.Len(t, admitted, 10, "the shared view no longer holds what the gate let go while Redis was out of reach")
	})

	t.Run("OR-J23-S88/another-replicas-long-jobs-count-once", func(t *testing.T) {
		w := newWorld(t, withRedis(t))
		walletMeter(t, w.alpha, 100)
		clients := replicaClients(t, newReplicaSet(t, w, 2, nil))
		app := appRedis(t, "", "")
		one, two := newGate(t, clients[0], app[0]), newGate(t, clients[1], app[1])
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 1000)
		warmGates(t, []*openrails.Gate{one, two}, func(id string) billing.AdmitParams { return walletWork(customer, id, 1) })
		// The second gate's long jobs hold six units; its syncs report them.
		for i := range 6 {
			job := gateAdmit(t, two, walletWork(customer, fmt.Sprintf("long-%d", i), 1))
			t.Cleanup(func() { _ = job.Release(context.Background()) })
		}
		balanceHeldReaches(t, w, newStream(), customer, 600)
		// The first gate's view is stale: one request goes on it and the rest
		// wait for a fresh answer, which names the second gate as its peer
		// and leaves its holds to the shared view: four left, not none.
		time.Sleep(3 * time.Second)
		admitted := raceAdmits(t, []*openrails.Gate{one}, 10, func(_, i int) billing.AdmitParams { return walletWork(customer, fmt.Sprintf("job-%d", i), 1) })
		require.Len(t, admitted, 4, "the second gate's holds count once")
	})

	t.Run("OR-J23-S89/a-request-whose-context-ends-is-not-admitted-unchecked", func(t *testing.T) {
		w := newWorld(t, withRedis(t))
		walletMeter(t, w.alpha, 100)
		clients := replicaClients(t, newReplicaSet(t, w, 2, nil))
		app := appRedis(t, "", "")
		one, two := newGate(t, clients[0], app[0]), newGate(t, clients[1], app[1])
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 1000)
		warmGates(t, []*openrails.Gate{one, two}, func(id string) billing.AdmitParams { return walletWork(customer, id, 1) })
		for i := range 10 {
			job := gateAdmit(t, two, walletWork(customer, fmt.Sprintf("long-%d", i), 1))
			t.Cleanup(func() { _ = job.Release(context.Background()) })
		}
		// The first gate's own view has room; only the shared view knows
		// there is none, and a request that cannot ask it is not admitted.
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		ticket, err := one.Admit(ended, walletWork(customer, "ended", 1))
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, ticket)
		refused, err := one.Admit(t.Context(), walletWork(customer, "asked", 1))
		require.NoError(t, err)
		require.False(t, refused.Allowed())
	})

	t.Run("OR-J23-S90/a-gate-rewrites-the-holds-its-app-redis-lost-within-seconds", func(t *testing.T) {
		w := newWorld(t, withRedis(t))
		walletMeter(t, w.alpha, 100)
		clients := replicaClients(t, newReplicaSet(t, w, 2, nil))
		app := appRedis(t, "", "")
		one, two := newGate(t, clients[0], app[0]), newGate(t, clients[1], app[1])
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 1000)
		warmGates(t, []*openrails.Gate{one, two}, func(id string) billing.AdmitParams { return walletWork(customer, id, 1) })
		for i := range 10 {
			job := gateAdmit(t, two, walletWork(customer, fmt.Sprintf("long-%d", i), 1))
			t.Cleanup(func() { _ = job.Release(context.Background()) })
		}
		// Redis loses everything the app kept there, as a restart without
		// persistence or a failover would; no call to it fails.
		rdb := criticalRedis(t)
		for keys := rdb.Scan(t.Context(), 0, app[0].RedisPrefix+"*", 1000).Iterator(); keys.Next(t.Context()); {
			require.NoError(t, rdb.Del(t.Context(), keys.Val()).Err())
		}
		// Immediately — without waiting for any periodic rewrite — the first
		// gate detects the wipe, triggers peer reseed, and refuses!
		ticket, err := one.Admit(t.Context(), walletWork(customer, "immediate-past", 1))
		require.NoError(t, err)
		require.False(t, ticket.Allowed(), "zero over-admission immediately after Redis wipe")
	})

	t.Run("settled-usage-never-erased-across-two-server-replicas", func(t *testing.T) {
		w := newWorld(t, withRedis(t))
		walletMeter(t, w.alpha, 100)
		clients := replicaClients(t, newReplicaSet(t, w, 2, nil))
		app := appRedis(t, "", "")
		one, two := newGate(t, clients[0], app[0]), newGate(t, clients[1], app[1])
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 1000)
		warmGates(t, []*openrails.Gate{one, two}, func(id string) billing.AdmitParams { return walletWork(customer, id, 1) })

		// Replica one admits, captures, and flushes 6 units (settling on
		// server replica 1). Server replica 2's viewPending cache may still
		// predate replica one's commit, yet replica two MUST admit at most 4!
		job := gateAdmit(t, one, walletWork(customer, "settled-6", 6))
		require.NoError(t, job.Capture(t.Context(), new(computeUnits(6))))
		require.NoError(t, one.Flush(t.Context()))

		admitted := raceAdmits(t, []*openrails.Gate{two}, 10, func(_, i int) billing.AdmitParams { return walletWork(customer, fmt.Sprintf("after-settle-%d", i), 1) })
		require.Len(t, admitted, 4, "settled 6 units are never counted zero times on the sibling replica")
	})
}
