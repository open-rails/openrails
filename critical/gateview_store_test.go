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
func viewStores(t *testing.T, n int, address string) ([]*gateview.Store, string) {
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
	return out, out[0].Key(uuid.NewString(), "balance", "USD", "", nil)
}

// claim is cost of a line, as a gate answered standing at asOf.
func claim(key string, cost, standing int64, asOf time.Time) []gateview.Claim {
	return []gateview.Claim{{Key: key, Cost: cost, Answer: gateview.Answer{Standing: standing, AsOf: asOf}}}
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

func TestGateViewStore(t *testing.T) {
	t.Run("OR-J23-S91/a-standing-counts-every-other-streams-hold-once", func(t *testing.T) {
		stores, key := viewStores(t, 2, "")
		a, b := stores[0], stores[1]
		asOf := time.Now().Add(-time.Second)
		// A's answer: ten left, its peers' holds left out.
		a.Publish(t.Context(), map[string]gateview.Answer{key: {Standing: 10, AsOf: asOf}}, nil)
		require.Equal(t, 10, admits(t, b, key, 12, 10, asOf), "B's long jobs take the ten")
		// B's syncs name no answer of the line; its holds count once.
		b.Publish(t.Context(), nil, nil)
		require.Zero(t, admits(t, a, key, 1, 10, asOf), "nothing is left for A")
	})

	t.Run("OR-J23-S92/a-hold-outside-the-app-is-the-answers-alone", func(t *testing.T) {
		stores, key := viewStores(t, 2, "")
		a, b := stores[0], stores[1]
		asOf := time.Now().Add(-time.Second)
		// Thirty, less ten another app holds: the answer is twenty.
		a.Publish(t.Context(), map[string]gateview.Answer{key: {Standing: 20, AsOf: asOf}}, nil)
		require.Equal(t, 10, admits(t, b, key, 10, 20, asOf))
		require.Equal(t, 10, admits(t, a, key, 12, 20, asOf), "the app shares what the other app left")
	})

	t.Run("OR-J23-S93/usage-settled-while-redis-was-out-of-reach-leaves-the-hold-once-its-answer-lands", func(t *testing.T) {
		options, err := redis.ParseURL(os.Getenv("OPENRAILS_CRITICAL_REDIS_URL"))
		require.NoError(t, err)
		link := newStorageLink(t, options.Addr)
		address := link.listener.Addr().String()
		stores, key := viewStores(t, 2, address)
		a, b := stores[0], stores[1]
		t0 := time.Now().Add(-2 * time.Second)
		require.Equal(t, 100, admits(t, a, key, 100, 100, t0))
		// A's sync settles the hundred while its Redis is gone: the answer
		// (nothing left) and the settlement do not land.
		link.cut()
		t1 := t0.Add(time.Second)
		a.Publish(t.Context(), map[string]gateview.Answer{key: {Standing: 0, AsOf: t1}}, map[string]int64{key: 100})
		require.EqualValues(t, 100, a.Held(key), "the usage stays held until its answer lands")
		require.Zero(t, admits(t, b, key, 1, 100, t0), "B finds the hundred held")
		// Back, A rewrites what it holds, then its next sync lands both.
		newStorageLink(t, options.Addr, address)
		time.Sleep(1100 * time.Millisecond) // past the sync interval it waits out
		a.Publish(t.Context(), map[string]gateview.Answer{key: {Standing: 0, AsOf: t1}}, nil)
		require.Zero(t, a.Held(key))
		recorded, err := a.Recorded(t.Context(), key)
		require.NoError(t, err)
		require.Zero(t, recorded)
		require.Zero(t, admits(t, b, key, 1, 100, t0), "the newer answer counts the hundred: nothing is left")
	})

	t.Run("OR-J23-S94/a-rewrite-never-races-a-write-of-its-stream", func(t *testing.T) {
		// A slow link widens every call, as a busy Redis would.
		options, err := redis.ParseURL(os.Getenv("OPENRAILS_CRITICAL_REDIS_URL"))
		require.NoError(t, err)
		stores, key := viewStores(t, 1, slowLink(t, options.Addr))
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
		stores, key := viewStores(t, 2, "")
		a, b := stores[0], stores[1]
		t0 := time.Now().Add(-3 * time.Second)
		require.Equal(t, 30, admits(t, a, key, 30, 100, t0))
		// B's answer read after A's usage committed: seventy left.
		b.Publish(t.Context(), map[string]gateview.Answer{key: {Standing: 70, AsOf: t0.Add(2 * time.Second)}}, nil)
		// A's own answer was read before B's: it does not replace it, and
		// its thirty leave A's hold.
		a.Publish(t.Context(), map[string]gateview.Answer{key: {Standing: 70, AsOf: t0.Add(time.Second)}}, map[string]int64{key: 30})
		require.Zero(t, a.Held(key))
		require.Equal(t, 70, admits(t, b, key, 80, 70, t0), "seventy left, counted once")
	})

	t.Run("OR-J23-S96/a-streams-peers-are-the-apps-other-live-streams", func(t *testing.T) {
		stores, _ := viewStores(t, 3, "")
		for _, s := range stores {
			require.NoError(t, s.Rewrite(t.Context(), false))
		}
		for _, s := range stores {
			s.Publish(t.Context(), nil, nil)
		}
		for i, s := range stores {
			require.Len(t, s.Peers(), 2, "stream %d", i)
		}
		require.NoError(t, stores[2].Rewrite(t.Context(), true))
		stores[0].Publish(t.Context(), nil, nil)
		require.Len(t, stores[0].Peers(), 1, "a closed stream leaves")
		require.False(t, slices.Contains(stores[0].Peers(), ""))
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
