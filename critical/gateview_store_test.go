//go:build integration

package critical_test

import (
	"context"
	"io"
	"net"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/gateview"
)

// viewStores are n streams' parts of one app's shared view in the
// disposable Redis, under a prefix of the scenario's own whose keys it
// deletes; address, when given, is where the first reaches it.
func viewStores(t *testing.T, n int, address string) ([]*gateview.Store, string, string) {
	t.Helper()
	prefix := "critical-view:" + uuid.NewString() + ":"
	scope := uuid.NewString()
	var out []*gateview.Store
	for i := range n {
		options, err := redis.ParseURL(os.Getenv("OPENRAILS_CRITICAL_REDIS_URL"))
		require.NoError(t, err, "OPENRAILS_CRITICAL_REDIS_URL must name a disposable Redis")
		if i == 0 && address != "" {
			options.Addr = address
		}
		client := redis.NewClient(options)
		t.Cleanup(func() { _ = client.Close() })
		out = append(out, gateview.New(client, prefix, scope, uuid.NewString()))
	}
	cleanup := criticalRedis(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for keys := cleanup.Scan(ctx, 0, prefix+"*", 1000).Iterator(); keys.Next(ctx); {
			cleanup.Del(ctx, keys.Val())
		}
	})
	return out, out[0].Key(uuid.NewString(), "balance", "USD", "", nil), prefix
}

// claim is cost of a line, as a gate answered standing at asOf.
func claim(key string, cost, standing int64, asOf time.Time) []gateview.Claim {
	return []gateview.Claim{{Key: key, Cost: cost, Answer: gateview.Answer{Standing: standing, AsOf: asOf}}}
}

func versionedClaim(key string, cost int64, ans gateview.Answer) []gateview.Claim {
	return []gateview.Claim{{Key: key, Cost: cost, Answer: ans}}
}

// admits counts the claims of one unit a store admits, of up to n.
func admits(t *testing.T, s *gateview.Store, key string, n int, standing int64, asOf time.Time) int {
	t.Helper()
	got := 0
	for range n {
		refused, err := s.Admit(t.Context(), claim(key, 1, standing, asOf))
		require.NoError(t, err)
		if refused < 0 {
			got++
		}
	}
	return got
}

func admitsVersioned(t *testing.T, s *gateview.Store, key string, n int, ans gateview.Answer) int {
	t.Helper()
	got := 0
	for range n {
		refused, err := s.Admit(t.Context(), versionedClaim(key, 1, ans))
		require.NoError(t, err)
		if refused < 0 {
			got++
		}
	}
	return got
}

func startRun(t *testing.T, stores ...*gateview.Store) {
	t.Helper()
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	for _, s := range stores {
		go s.Run(stop)
	}
	// Give Pub/Sub subscribers a moment to attach.
	time.Sleep(50 * time.Millisecond)
}

func TestGateViewStore(t *testing.T) {
	t.Run("OR-J23-S91/a-standing-counts-every-other-streams-hold-once", func(t *testing.T) {
		stores, key, _ := viewStores(t, 2, "")
		a, b := stores[0], stores[1]
		asOf := time.Now().Add(-time.Second)
		// A's answer: ten left, its peers' holds left out.
		a.Publish(t.Context(), map[string]gateview.Answer{key: {Standing: 10, AsOf: asOf, Version: 10, CoveredSeq: 10}}, nil, 0)
		require.Equal(t, 10, admitsVersioned(t, b, key, 12, gateview.Answer{Standing: 10, AsOf: asOf, Version: 10, CoveredSeq: 10}), "B's long jobs take the ten")
		// B's syncs name no answer of the line; its holds count once.
		b.Publish(t.Context(), nil, nil, 0)
		require.Zero(t, admitsVersioned(t, a, key, 1, gateview.Answer{Standing: 10, AsOf: asOf, Version: 10, CoveredSeq: 10}), "nothing is left for A")
	})

	t.Run("OR-J23-S92/a-hold-outside-the-app-is-the-answers-alone", func(t *testing.T) {
		stores, key, _ := viewStores(t, 2, "")
		a, b := stores[0], stores[1]
		asOf := time.Now().Add(-time.Second)
		ans := gateview.Answer{Standing: 20, AsOf: asOf, Version: 10, CoveredSeq: 10}
		// Thirty, less ten another app holds: the answer is twenty.
		a.Publish(t.Context(), map[string]gateview.Answer{key: ans}, nil, 0)
		require.Equal(t, 10, admitsVersioned(t, b, key, 10, ans))
		require.Equal(t, 10, admitsVersioned(t, a, key, 12, ans), "the app shares what the other app left")
	})

	t.Run("OR-J23-S93/usage-settled-while-redis-was-out-of-reach-leaves-the-hold-once-its-answer-lands", func(t *testing.T) {
		options, err := redis.ParseURL(os.Getenv("OPENRAILS_CRITICAL_REDIS_URL"))
		require.NoError(t, err)
		link := newStorageLink(t, options.Addr)
		address := link.listener.Addr().String()
		stores, key, _ := viewStores(t, 2, address)
		a, b := stores[0], stores[1]
		t0 := time.Now().Add(-2 * time.Second)
		ans0 := gateview.Answer{Standing: 100, AsOf: t0, Version: 10, CoveredSeq: 10}
		require.Equal(t, 100, admitsVersioned(t, a, key, 100, ans0))
		// A's sync settles the hundred while its Redis is gone: the answer
		// (nothing left) and the settlement do not land.
		link.cut()
		t1 := t0.Add(time.Second)
		ans1 := gateview.Answer{Standing: 0, AsOf: t1, Version: 21, CoveredSeq: 21, OwnSeq: 20}
		a.Publish(t.Context(), map[string]gateview.Answer{key: ans1}, map[string]int64{key: 100}, 20)
		require.EqualValues(t, 100, a.Held(key), "the usage stays held until its answer lands")
		require.Zero(t, admitsVersioned(t, b, key, 1, ans0), "B finds the hundred held")
		// Back, A rewrites what it holds, then its next sync lands both.
		newStorageLink(t, options.Addr, address)
		time.Sleep(1100 * time.Millisecond) // past the sync interval it waits out
		a.Publish(t.Context(), map[string]gateview.Answer{key: ans1}, nil, 0)
		require.Zero(t, a.Held(key))
		recorded, err := a.Recorded(t.Context(), key)
		require.NoError(t, err)
		require.Zero(t, recorded)
		require.Zero(t, admitsVersioned(t, b, key, 1, ans0), "the newer answer counts the hundred: nothing is left")
	})

	t.Run("OR-J23-S94/a-rewrite-never-races-a-write-of-its-stream", func(t *testing.T) {
		// A slow link widens every call, as a busy Redis would.
		options, err := redis.ParseURL(os.Getenv("OPENRAILS_CRITICAL_REDIS_URL"))
		require.NoError(t, err)
		stores, key, _ := viewStores(t, 1, slowLink(t, options.Addr))
		s := stores[0]
		asOf := time.Now().Add(-time.Second)
		admit := func() {
			refused, err := s.Admit(t.Context(), claim(key, 1, 1_000_000, asOf))
			require.NoError(t, err)
			require.Negative(t, refused)
		}
		// Each round releases and admits while the stream rewrites its holds
		// once: what Redis records for it is what it holds.
		for round := range 10 {
			for range 20 {
				admit()
			}
			var wg sync.WaitGroup
			wg.Go(func() {
				for range 20 {
					s.Move(key, -1)
					_ = s.Flush(t.Context())
				}
			})
			wg.Go(func() {
				for range 10 {
					admit()
				}
			})
			wg.Go(func() {
				time.Sleep(time.Duration(round) * time.Millisecond)
				_ = s.Rewrite(t.Context(), false)
			})
			wg.Wait()
			require.NoError(t, s.Flush(t.Context()))
			recorded, err := s.Recorded(t.Context(), key)
			require.NoError(t, err)
			require.Equal(t, s.Held(key), recorded, "round %d", round)
		}
	})

	t.Run("OR-J23-S95/an-older-answer-takes-its-settled-usage-out-of-the-hold-and-leaves-the-newer-standing", func(t *testing.T) {
		stores, key, _ := viewStores(t, 2, "")
		a, b := stores[0], stores[1]
		t0 := time.Now().Add(-3 * time.Second)
		ans0 := gateview.Answer{Standing: 100, AsOf: t0, Version: 10, CoveredSeq: 10}
		require.Equal(t, 30, admitsVersioned(t, a, key, 30, ans0))
		// B's answer read after A's usage committed (commitSeq=20): seventy left.
		b.Publish(t.Context(), map[string]gateview.Answer{key: {Standing: 70, AsOf: t0.Add(2 * time.Second), Version: 25, CoveredSeq: 25}}, nil, 0)
		// A's own answer was read before B's: it does not replace it, and
		// its thirty leave A's hold.
		a.Publish(t.Context(), map[string]gateview.Answer{key: {Standing: 70, AsOf: t0.Add(time.Second), Version: 21, CoveredSeq: 21, OwnSeq: 20}}, map[string]int64{key: 30}, 20)
		require.Zero(t, a.Held(key))
		require.Equal(t, 70, admitsVersioned(t, b, key, 80, gateview.Answer{Standing: 70, AsOf: t0, Version: 25, CoveredSeq: 25}), "seventy left, counted once")
	})

	t.Run("OR-J23-S96/a-streams-peers-are-the-apps-other-live-streams", func(t *testing.T) {
		stores, _, _ := viewStores(t, 3, "")
		for _, s := range stores {
			require.NoError(t, s.Rewrite(t.Context(), false))
		}
		for _, s := range stores {
			s.Publish(t.Context(), nil, nil, 0)
		}
		for i, s := range stores {
			require.Len(t, s.Peers(), 2, "stream %d", i)
		}
		require.NoError(t, stores[2].Rewrite(t.Context(), true))
		stores[0].Publish(t.Context(), nil, nil, 0)
		require.Len(t, stores[0].Peers(), 1, "a closed stream leaves")
		require.False(t, slices.Contains(stores[0].Peers(), ""))
	})

	t.Run("settled-usage-without-answer-never-erased-by-pre-commit-snapshot-or-clock-skew", func(t *testing.T) {
		stores, key, _ := viewStores(t, 2, "")
		a, b := stores[0], stores[1]
		// Skew clocks wildly in opposite directions: B's clock is 10 minutes
		// ahead of A's, yet server transaction versions order everything.
		tPast := time.Now().Add(-10 * time.Minute)
		tFuture := time.Now().Add(10 * time.Minute)
		ans0 := gateview.Answer{Standing: 100, AsOf: tPast, Version: 10, CoveredSeq: 10}
		a.Publish(t.Context(), map[string]gateview.Answer{key: ans0}, nil, 0)
		require.Equal(t, 30, admitsVersioned(t, a, key, 30, ans0))

		// A settles 30 at commitSeq=20 with NO answer for key.
		a.Publish(t.Context(), nil, map[string]int64{key: 30}, 20)
		require.Zero(t, a.Held(key))

		// B concurrently publishes an older server snapshot (taken BEFORE A's
		// commitSeq=20, Version=15, CoveredSeq=15) showing Standing=100, with
		// a wall clock 10 minutes in the future.
		preCommit := gateview.Answer{Standing: 100, AsOf: tFuture, Version: 15, CoveredSeq: 15}
		b.Publish(t.Context(), map[string]gateview.Answer{key: preCommit}, nil, 0)

		// B MUST NEVER admit > 70!
		require.Equal(t, 70, admitsVersioned(t, b, key, 100, preCommit), "settled 30 stays subtracted against pre-commit snapshot")

		// Even a snapshot with higher Version=30 but stale CoveredSeq=18 (e.g.
		// another server replica's cached viewPending) still cannot erase A's 30.
		stalePending := gateview.Answer{Standing: 100, AsOf: tFuture.Add(time.Minute), Version: 30, CoveredSeq: 18}
		b.Publish(t.Context(), map[string]gateview.Answer{key: stalePending}, nil, 0)
		require.Zero(t, admitsVersioned(t, b, key, 1, stalePending), "stale CoveredSeq cannot erase settled 30")

		// Once a snapshot with CoveredSeq=35 > 20 arrives showing Standing=70,
		// A's settled debit is pruned without double-counting: B still holds 70
		// so 0 remain.
		postCommit := gateview.Answer{Standing: 70, AsOf: tPast, Version: 35, CoveredSeq: 35}
		b.Publish(t.Context(), map[string]gateview.Answer{key: postCommit}, nil, 0)
		require.Zero(t, admitsVersioned(t, b, key, 1, postCommit))
		// Release 10 of B's hold: exactly 10 become available again.
		b.Move(key, -10)
		require.NoError(t, b.Flush(t.Context()))
		require.Equal(t, 10, admitsVersioned(t, a, key, 20, postCommit), "exactly 10 available once debit pruned")
	})

	t.Run("multiple-settlements-partially-covered-by-intermediate-snapshot", func(t *testing.T) {
		stores, key, _ := viewStores(t, 2, "")
		a, b := stores[0], stores[1]
		t0 := time.Now().Add(-time.Second)
		ans0 := gateview.Answer{Standing: 100, AsOf: t0, Version: 10, CoveredSeq: 10}
		a.Publish(t.Context(), map[string]gateview.Answer{key: ans0}, nil, 0)
		require.Equal(t, 30, admitsVersioned(t, a, key, 30, ans0))

		// A settles 20 at seq=20, then 10 at seq=30, both without line answers.
		a.Publish(t.Context(), nil, map[string]int64{key: 20}, 20)
		a.Publish(t.Context(), nil, map[string]int64{key: 10}, 30)

		// B publishes an intermediate snapshot covering seq=20 (Standing=80,
		// CoveredSeq=25), which does NOT yet include seq=30 (10).
		mid := gateview.Answer{Standing: 80, AsOf: t0, Version: 25, CoveredSeq: 25}
		b.Publish(t.Context(), map[string]gateview.Answer{key: mid}, nil, 0)
		// 20@20 is pruned, 10@30 stays subtracted: exactly 70 available!
		require.Equal(t, 70, admitsVersioned(t, b, key, 80, mid), "exact remaining after partial coverage")
	})

	t.Run("peer-lease-expires-before-holds-and-sync-peers-drops-immediately-on-disconnect", func(t *testing.T) {
		options, err := redis.ParseURL(os.Getenv("OPENRAILS_CRITICAL_REDIS_URL"))
		require.NoError(t, err)
		link := newStorageLink(t, options.Addr)
		address := link.listener.Addr().String()
		stores, key, _ := viewStores(t, 2, address)
		a, b := stores[0], stores[1]
		t0 := time.Now().Add(-time.Second)
		ans := gateview.Answer{Standing: 10, AsOf: t0, Version: 10, CoveredSeq: 10}
		a.Publish(t.Context(), map[string]gateview.Answer{key: ans}, nil, 0)
		b.Publish(t.Context(), map[string]gateview.Answer{key: ans}, nil, 0)
		require.Equal(t, 6, admitsVersioned(t, a, key, 6, ans))

		peers, epoch := a.SyncPeers(t.Context())
		require.Len(t, peers, 1)
		require.NotEmpty(t, epoch)

		// Cut A's Redis link: A's SyncPeers immediately returns (nil, "") so A
		// stops claiming peer exclusion on OpenRails with zero blind window.
		link.cut()
		peers, epoch = a.SyncPeers(t.Context())
		require.Empty(t, peers)
		require.Empty(t, epoch)

		// Meanwhile on B, A's peer lease expires within ~2s (not 10s), while
		// A's 6-unit hold in Redis stays alive past peerLease (~4s).
		time.Sleep(2200 * time.Millisecond)
		bPeers, bEpoch := b.SyncPeers(t.Context())
		require.Empty(t, bPeers, "disconnected peer drops out of Peers within peerLease (~2s)")
		require.NotEmpty(t, bEpoch)
		// A's 6-unit hold is still live in Redis during the handoff window.
		require.Equal(t, 4, admitsVersioned(t, b, key, 10, ans), "A's hold stays live in Redis past peerLease expiry")
	})

	t.Run("window-rollover-next-window-shared-across-replicas", func(t *testing.T) {
		stores, _, _ := viewStores(t, 2, "")
		a, b := stores[0], stores[1]
		customer := uuid.NewString()
		w1 := time.Now().Truncate(time.Minute)
		w2 := w1.Add(time.Minute)
		k1 := a.Key(customer, "monthly", "requests", "reqs", &w1)
		k2 := a.Key(customer, "monthly", "requests", "reqs", &w2)
		require.NotEqual(t, k1, k2)

		t0 := time.Now().Add(-time.Second)
		// Both replicas warm window 1 and exhaust it.
		ansW1 := gateview.Answer{Standing: 5, AsOf: t0, Version: 10, CoveredSeq: 10}
		a.Publish(t.Context(), map[string]gateview.Answer{k1: ansW1}, nil, 0)
		b.Publish(t.Context(), map[string]gateview.Answer{k1: ansW1}, nil, 0)
		require.Equal(t, 5, admitsVersioned(t, a, k1, 6, ansW1))
		require.Zero(t, admitsVersioned(t, b, k1, 2, ansW1))

		// Clock crosses into window 2 before either replica syncs: both use k2
		// keyed by w2's start, sharing Next.Remaining=10 atomically.
		ansW2 := gateview.Answer{Standing: 10, AsOf: t0, Version: 10, CoveredSeq: 10}
		require.Equal(t, 6, admitsVersioned(t, a, k2, 6, ansW2))
		require.Equal(t, 4, admitsVersioned(t, b, k2, 10, ansW2), "replicas share next window atomically across rollover")
	})

	t.Run("redis-wipe-and-single-key-eviction-zero-over-admission", func(t *testing.T) {
		rdb := criticalRedis(t)

		t.Run("full-wipe-with-live-peers-reseeds-immediately", func(t *testing.T) {
			stores, key, prefix := viewStores(t, 2, "")
			a, b := stores[0], stores[1]
			startRun(t, a, b)
			t0 := time.Now().Add(-time.Second)
			ans := gateview.Answer{Standing: 10, AsOf: t0, Version: 10, CoveredSeq: 10}
			a.Publish(t.Context(), map[string]gateview.Answer{key: ans}, nil, 0)
			b.Publish(t.Context(), map[string]gateview.Answer{key: ans}, nil, 0)
			// Refresh peer lists so both know each other.
			_, _ = a.SyncPeers(t.Context())
			_, _ = b.SyncPeers(t.Context())
			require.Equal(t, 10, admitsVersioned(t, a, key, 10, ans))

			// Wipe EVERY key under prefix (simulating FLUSHDB / restart). Zero sleep!
			for keys := rdb.Scan(t.Context(), 0, prefix+"*", 1000).Iterator(); keys.Next(t.Context()); {
				require.NoError(t, rdb.Del(t.Context(), keys.Val()).Err())
			}

			// Immediately attempt admit on B: B detects wipe, wakes A via
			// Pub/Sub, A rewrites h:a=10, and B refuses with ZERO over-admission!
			refused, err := b.Admit(t.Context(), versionedClaim(key, 1, ans))
			require.NoError(t, err)
			require.Equal(t, 0, refused, "zero over-admission immediately after Redis wipe")
		})

		t.Run("single-key-eviction-with-sentinel-intact-reseeds-immediately", func(t *testing.T) {
			stores, key, _ := viewStores(t, 2, "")
			a, b := stores[0], stores[1]
			startRun(t, a, b)
			t0 := time.Now().Add(-time.Second)
			ans := gateview.Answer{Standing: 10, AsOf: t0, Version: 10, CoveredSeq: 10}
			a.Publish(t.Context(), map[string]gateview.Answer{key: ans}, nil, 0)
			b.Publish(t.Context(), map[string]gateview.Answer{key: ans}, nil, 0)
			_, _ = a.SyncPeers(t.Context())
			_, _ = b.SyncPeers(t.Context())
			require.Equal(t, 10, admitsVersioned(t, a, key, 10, ans))

			// Evict ONLY the line key (simulating volatile-lru while sentinel & epoch remain).
			require.NoError(t, rdb.Del(t.Context(), key).Err())

			// Immediately attempt admit on B: detects single-key eviction,
			// CAS-bumps epoch, wakes A, refuses with ZERO over-admission!
			refused, err := b.Admit(t.Context(), versionedClaim(key, 1, ans))
			require.NoError(t, err)
			require.Equal(t, 0, refused, "zero over-admission immediately after volatile key eviction")
		})

		t.Run("wipe-with-unresponsive-peer-returns-err-wiped-never-admits-blindly", func(t *testing.T) {
			stores, key, prefix := viewStores(t, 2, "")
			a, b := stores[0], stores[1]
			// Deliberately do NOT start Run() on A so A cannot reseed on wipe.
			t0 := time.Now().Add(-time.Second)
			ans := gateview.Answer{Standing: 10, AsOf: t0, Version: 10, CoveredSeq: 10}
			a.Publish(t.Context(), map[string]gateview.Answer{key: ans}, nil, 0)
			b.Publish(t.Context(), map[string]gateview.Answer{key: ans}, nil, 0)
			_, _ = b.SyncPeers(t.Context())
			require.Equal(t, 10, admitsVersioned(t, a, key, 10, ans))

			for keys := rdb.Scan(t.Context(), 0, prefix+"*", 1000).Iterator(); keys.Next(t.Context()); {
				require.NoError(t, rdb.Del(t.Context(), keys.Val()).Err())
			}

			// Call 1 AND Call 2 (and Call 3) MUST all return ErrWiped while A
			// remains unreseeded and B only has its pre-wipe E1 answer!
			for attempt := 1; attempt <= 3; attempt++ {
				_, err := b.Admit(t.Context(), versionedClaim(key, 1, ans))
				require.ErrorIs(t, err, gateview.ErrWiped, "attempt %d must fail with ErrWiped instead of admitting against wiped state", attempt)
			}

			// Recovery path A: once A rewrites its hold into the new epoch, B
			// immediately sees h:a=10 and refuses cleanly (err == nil, refused == 0).
			require.NoError(t, a.Rewrite(t.Context(), false))
			refused, err := b.Admit(t.Context(), versionedClaim(key, 1, ans))
			require.NoError(t, err)
			require.Equal(t, 0, refused, "once peer reseeds into new epoch, B sees A's hold and refuses")
		})

		t.Run("wipe-with-permanently-dead-peer-recovers-via-fresh-new-epoch-sync", func(t *testing.T) {
			stores, key, prefix := viewStores(t, 2, "")
			a, b := stores[0], stores[1]
			t0 := time.Now().Add(-time.Second)
			ansE1 := gateview.Answer{Standing: 10, AsOf: t0, Version: 10, CoveredSeq: 10}
			a.Publish(t.Context(), map[string]gateview.Answer{key: ansE1}, nil, 0)
			b.Publish(t.Context(), map[string]gateview.Answer{key: ansE1}, nil, 0)
			_, _ = b.SyncPeers(t.Context())
			require.Equal(t, 10, admitsVersioned(t, a, key, 10, ansE1))

			for keys := rdb.Scan(t.Context(), 0, prefix+"*", 1000).Iterator(); keys.Next(t.Context()); {
				require.NoError(t, rdb.Del(t.Context(), keys.Val()).Err())
			}

			// A is permanently dead: pre-wipe E1 claims keep failing with ErrWiped.
			_, err := b.Admit(t.Context(), versionedClaim(key, 1, ansE1))
			require.ErrorIs(t, err, gateview.ErrWiped)
			_, err = b.Admit(t.Context(), versionedClaim(key, 1, ansE1))
			require.ErrorIs(t, err, gateview.ErrWiped)

			// B performs a fresh OpenRails sync under its new epoch E2 (OpenRails
			// counts dead A's hold of 10, returning Standing=0 under Epoch=E2).
			e2 := b.Epoch()
			require.NotEmpty(t, e2)
			ansE2 := gateview.Answer{Standing: 0, AsOf: time.Now(), Version: 20, CoveredSeq: 20, Epoch: e2}
			b.Publish(t.Context(), map[string]gateview.Answer{key: ansE2}, nil, 0)
			refused, err := b.Admit(t.Context(), versionedClaim(key, 1, ansE2))
			require.NoError(t, err)
			require.Equal(t, 0, refused, "fresh E2 view from OpenRails unblocks B and refuses without over-admission")
		})
	})

	t.Run("covered-seq-never-regresses-even-with-higher-version", func(t *testing.T) {
		stores, key, _ := viewStores(t, 2, "")
		a, b := stores[0], stores[1]
		t0 := time.Now().Add(-time.Second)
		ans0 := gateview.Answer{Standing: 100, AsOf: t0, Version: 10, CoveredSeq: 10}
		a.Publish(t.Context(), map[string]gateview.Answer{key: ans0}, nil, 0)
		require.Equal(t, 50, admitsVersioned(t, a, key, 50, ans0))
		// A settles 50 at commitSeq=110.
		a.Publish(t.Context(), nil, map[string]int64{key: 50}, 110)

		// Snapshot 1 from OR1 (ver=200, cov=150 > 110, Standing=50) lands and
		// prunes d:A=50@110.
		fresh := gateview.Answer{Standing: 50, AsOf: t0, Version: 200, CoveredSeq: 150}
		b.Publish(t.Context(), map[string]gateview.Answer{key: fresh}, nil, 0)
		// Trigger room() once so d:A is pruned while cov=150.
		require.Equal(t, 1, admitsVersioned(t, b, key, 1, fresh))
		b.Move(key, -1)
		require.NoError(t, b.Flush(t.Context()))

		// Lagging OR2 publishes higher ver=210 but LOWER cov=100 (< 150) with
		// stale Standing=100! Must be rejected so cov never regresses!
		lagging := gateview.Answer{Standing: 100, AsOf: time.Now().Add(time.Minute), Version: 210, CoveredSeq: 100}
		b.Publish(t.Context(), map[string]gateview.Answer{key: lagging}, nil, 0)
		require.Equal(t, 50, admitsVersioned(t, b, key, 100, lagging), "higher ver with lower cov must never overwrite standing")
	})

	t.Run("own-seq-requires-exact-match-sync2-on-lagging-server-never-skips-sync1-debit", func(t *testing.T) {
		stores, key, _ := viewStores(t, 2, "")
		a, b := stores[0], stores[1]
		t0 := time.Now().Add(-time.Second)
		ans0 := gateview.Answer{Standing: 100, AsOf: t0, Version: 10, CoveredSeq: 10}
		a.Publish(t.Context(), map[string]gateview.Answer{key: ans0}, nil, 0)
		require.Equal(t, 50, admitsVersioned(t, a, key, 50, ans0))

		// Sync 1 on OR1 settles 50 at commitSeq=110 and returns OR1's view
		// (Standing=50, ver=115, cov=100, OwnSeq=110).
		sync1 := gateview.Answer{Standing: 50, AsOf: t0, Version: 115, CoveredSeq: 100, OwnSeq: 110}
		a.Publish(t.Context(), map[string]gateview.Answer{key: sync1}, map[string]int64{key: 50}, 110)

		// Sync 2 of A carries NO events (OwnSeq=0) and hits lagging OR2
		// (viewPending at xmin=100, Standing=100, ver=125, cov=100).
		sync2 := gateview.Answer{Standing: 100, AsOf: t0, Version: 125, CoveredSeq: 100, OwnSeq: 0}
		a.Publish(t.Context(), map[string]gateview.Answer{key: sync2}, nil, 0)
		// Sync 1's debit 50@110 MUST still be subtracted -> only 50 left!
		require.Equal(t, 50, admitsVersioned(t, b, key, 100, sync2), "Sync 2 on lagging server must not skip Sync 1 debit")

		// Release B's 50, then have A settle 10 MORE in Sync 3 on lagging OR2
		// (commitSeq=130, OwnSeq=130, Standing=90, ver=135, cov=100): Sync 3's
		// own 10@130 is not double-counted, while Sync 1's 50@110 IS still
		// subtracted -> exactly 40 left!
		b.Move(key, -50)
		require.NoError(t, b.Flush(t.Context()))
		require.Equal(t, 10, admitsVersioned(t, a, key, 10, sync2))
		sync3 := gateview.Answer{Standing: 90, AsOf: t0, Version: 135, CoveredSeq: 100, OwnSeq: 130}
		a.Publish(t.Context(), map[string]gateview.Answer{key: sync3}, map[string]int64{key: 10}, 130)
		require.Equal(t, 40, admitsVersioned(t, b, key, 80, sync3), "exact match skips only Sync 3 debit, retains Sync 1 debit")
	})

	t.Run("stale-epoch-rewrite-never-wipes-newer-epoch-sibling-holds", func(t *testing.T) {
		stores, key, _ := viewStores(t, 2, "")
		a, b := stores[0], stores[1]
		t0 := time.Now().Add(-time.Second)
		ans := gateview.Answer{Standing: 100, AsOf: t0, Version: 10, CoveredSeq: 10}
		a.Publish(t.Context(), map[string]gateview.Answer{key: ans}, nil, 0)
		b.Publish(t.Context(), map[string]gateview.Answer{key: ans}, nil, 0)
		_, _ = a.SyncPeers(t.Context())
		_, _ = b.SyncPeers(t.Context())
		e1 := b.Epoch()
		require.NotEmpty(t, e1)

		// Evict key while B has NOT yet seen the epoch bump; A detects eviction,
		// advances to E2 (wait — start Run on B? No, keep B stale on E1 so B's
		// Rewrite runs AFTER A already bumped to E2 and wrote h:A=80!).
		rdb := criticalRedis(t)
		require.NoError(t, rdb.Del(t.Context(), key).Err())
		// A triggers eviction recovery -> advances epoch to E2 (B didn't reseed yet,
		// so A gets ErrWiped on its E1 claim, then A gets a fresh E2 view and holds 80!).
		_, err := a.Admit(t.Context(), versionedClaim(key, 1, ans))
		require.ErrorIs(t, err, gateview.ErrWiped)
		e2 := a.Epoch()
		require.NotEqual(t, e1, e2)
		ansE2 := gateview.Answer{Standing: 100, AsOf: t0, Version: 10, CoveredSeq: 10, Epoch: e2}
		a.Publish(t.Context(), map[string]gateview.Answer{key: ansE2}, nil, 0)
		require.Equal(t, 80, admitsVersioned(t, a, key, 80, ansE2))

		// Now stale B (still on E1) runs Rewrite: must refresh to E2 and NEVER
		// delete A's 80 hold!
		require.NoError(t, b.Rewrite(t.Context(), false))
		recA, err := a.Recorded(t.Context(), key)
		require.NoError(t, err)
		require.EqualValues(t, 80, recA, "A's hold under E2 must survive B's rewrite")
		require.Equal(t, 20, admitsVersioned(t, b, key, 50, ansE2), "only 20 remain after A's 80 hold")
	})

	t.Run("run-exits-cleanly-on-stop-without-pubsub-leak", func(t *testing.T) {
		stores, _, _ := viewStores(t, 1, "")
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			stores[0].Run(stop)
			close(done)
		}()
		time.Sleep(50 * time.Millisecond)
		close(stop)
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("Store.Run did not exit promptly when stop closed")
		}
	})
}

// slowLink is a TCP proxy to target that delays each read by a millisecond;
// it answers its address.
func slowLink(t *testing.T, target string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				server, err := net.DialTimeout("tcp", target, 2*time.Second)
				if err != nil {
					_ = client.Close()
					return
				}
				t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
				go func() { _, _ = io.Copy(server, slowReader{client}); _ = server.Close() }()
				_, _ = io.Copy(client, slowReader{server})
				_ = client.Close()
			}()
		}
	}()
	return listener.Addr().String()
}

type slowReader struct{ r io.Reader }

func (s slowReader) Read(p []byte) (int, error) {
	time.Sleep(time.Millisecond)
	return s.r.Read(p)
}
