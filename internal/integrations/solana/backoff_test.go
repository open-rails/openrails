package solana

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/gatewaybackoff"
)

func TestBulkBackoffKeyHashesSecrets(t *testing.T) {
	key1 := chainKey{network: "mainnet", url: "https://rpc.example.com/?api-key=super-secret-token", public: PublicEndpoint("mainnet")}
	key2 := chainKey{network: "mainnet", url: "https://rpc.example.com/?api-key=other-secret-token", public: PublicEndpoint("mainnet")}

	got1 := bulkBackoffKey(key1)
	got2 := bulkBackoffKey(key2)
	require.Equal(t, got1, bulkBackoffKey(key1))
	require.NotEqual(t, got1, got2)
	require.NotContains(t, got1, "super-secret-token")
	require.NotContains(t, got1, "rpc.example.com")
	require.Contains(t, got1, "solana:bulk_backoff:mainnet:")
}

func TestSharedBulkBackoffPropagatesAcrossPodsAndIsolatesLive(t *testing.T) {
	var (
		bulk429      atomic.Bool
		primaryHits  atomic.Int32
		fallbackHits atomic.Int32
	)
	bulk429.Store(true)

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		if bulk429.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":429,"message":"Too many requests"}}`))
			return
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": req.ID,
			"result": map[string]any{"context": map[string]any{"slot": 1}, "value": uint64(555)},
		})
	}))
	t.Cleanup(primary.Close)

	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": req.ID,
			"result": map[string]any{"context": map[string]any{"slot": 1}, "value": uint64(999)},
		})
	}))
	t.Cleanup(fallback.Close)

	sharedBacking := gatewaybackoff.NewSlotStore(abusestate.New(slog.New(slog.DiscardHandler), nil))

	// Construct two independent rpcChain instances (Pod A and Pod B) for the
	// exact same RPC chain key, each with its own local Cached wrapper over the
	// shared backing store.
	key := chainKey{network: "devnet", url: primary.URL + "/?api-key=pod-shared", public: fallback.URL}
	chainA := newRPCChain(key)
	chainA.bulk.store = gatewaybackoff.NewCached(sharedBacking, 10*time.Millisecond)
	chainA.bulk.spacing = 1 * time.Millisecond
	chainA.bulk.throttledSpacing = 2 * time.Millisecond
	chainA.bulk.backoffBase = 2 * time.Second
	chainA.bulk.backoffMax = 2 * time.Second

	chainB := newRPCChain(key)
	chainB.bulk.store = gatewaybackoff.NewCached(sharedBacking, 10*time.Millisecond)
	chainB.bulk.spacing = 1 * time.Millisecond
	chainB.bulk.throttledSpacing = 2 * time.Millisecond
	chainB.bulk.backoffBase = 2 * time.Second
	chainB.bulk.backoffMax = 2 * time.Second

	podA := &RPCClient{rpcChain: chainA, readOnly: true, Log: slog.New(slog.DiscardHandler)}
	podB := &RPCClient{rpcChain: chainB, readOnly: true, Log: slog.New(slog.DiscardHandler)}
	addr := testPubkey(501)

	// Pod A issues one bulk call and hits HTTP 429; cancel before attempt 2 so
	// Pod A publishes its ~1-2s backoff into the shared store cleanly.
	ctxA, cancelA := context.WithTimeout(Bulk(t.Context()), 150*time.Millisecond)
	defer cancelA()
	_, err := podA.GetBalance(ctxA, addr)
	require.Error(t, err)
	hitsAfterPodA := primaryHits.Load()
	require.Equal(t, int32(1), hitsAfterPodA, "Pod A should have issued only the single 429 request before backing off")

	// Pod B issues a bulk call with a short deadline (100ms, well below Pod A's
	// >=1s backoff): Pod B must see Pod A's shared backoff and wait/abort
	// WITHOUT sending any doomed RPC request to primary or fallback!
	ctxB, cancelB := context.WithTimeout(Bulk(t.Context()), 100*time.Millisecond)
	defer cancelB()
	_, err = podB.GetBalance(ctxB, addr)
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, hitsAfterPodA, primaryHits.Load(), "Pod B bulk call must not send a doomed request during Pod A's shared backoff")
	require.Equal(t, int32(0), fallbackHits.Load(), "bulk backoff must not spill onto fallback")

	// Meanwhile, Pod B's LIVE traffic remains completely unaffected by the
	// shared bulk backoff: primary endpoint is NOT cooled and succeeds immediately!
	bulk429.Store(false)
	liveStart := time.Now()
	bal, err := podB.GetBalance(t.Context(), addr)
	require.NoError(t, err)
	require.Equal(t, uint64(555), bal, "Pod B live traffic must still hit primary immediately")
	require.Less(t, time.Since(liveStart), 250*time.Millisecond, "live traffic must never wait on shared bulk backoff")
	require.Equal(t, int32(0), fallbackHits.Load(), "live traffic must not fall back after bulk 429")
	require.Equal(t, []int{0, 1}, podB.getActiveEndpoints(), "live endpoint health must remain untouched by shared bulk backoff")
}

func TestSharedBulkBackoffNeverShortensLocalAndFailsOpenOnRedisError(t *testing.T) {
	// 1. Shorter remote backoff must never shorten a longer local backoff.
	sharedBacking := gatewaybackoff.NewSlotStore(abusestate.New(slog.New(slog.DiscardHandler), nil))
	p := newBulkPacerForKey("solana:bulk_backoff:devnet:monotonic")
	p.store = gatewaybackoff.NewCached(sharedBacking, 5*time.Millisecond)

	longLocal := time.Now().Add(2 * time.Minute)
	p.mu.Lock()
	p.backoffUntil = longLocal
	p.next = longLocal
	p.mu.Unlock()

	sharedBacking.Record(t.Context(), p.backoffKey, time.Now().Add(2*time.Second))
	p.syncSharedBackoff(t.Context())

	p.mu.Lock()
	gotUntil := p.backoffUntil
	p.mu.Unlock()
	require.True(t, gotUntil.Equal(longLocal), "shorter remote backoff must never shorten local backoff")

	// 2. Unreachable Redis fails open cleanly without breaking bulk pacing.
	rdb := redis.NewClient(&redis.Options{
		Addr:         "127.0.0.1:1",
		DialTimeout:  30 * time.Millisecond,
		ReadTimeout:  30 * time.Millisecond,
		WriteTimeout: 30 * time.Millisecond,
		MaxRetries:   -1,
	})
	t.Cleanup(func() { _ = rdb.Close() })

	abuse := abusestate.New(slog.New(slog.DiscardHandler), rdb)
	slotStore := gatewaybackoff.NewSlotStore(abuse)
	slotStore.SetTimeout(time.Second)

	pFail := newBulkPacerForKey("solana:bulk_backoff:devnet:failopen")
	pFail.store = gatewaybackoff.NewCached(slotStore, 10*time.Millisecond)
	pFail.spacing = 1 * time.Millisecond

	release, err := pFail.admit(t.Context(), nil)
	require.NoError(t, err)
	release()
	require.Greater(t, abuse.Fallbacks(), int64(0))

	// 3. Concurrent ShareBackoff + bulkPacer operations under -race.
	restore := ShareBackoff(gatewaybackoff.NewCached(sharedBacking, 10*time.Millisecond))
	t.Cleanup(restore)

	pRace := newBulkPacerForKey("solana:bulk_backoff:devnet:race")
	pRace.spacing = 1 * time.Millisecond
	pRace.throttledSpacing = 2 * time.Millisecond
	pRace.backoffBase = 5 * time.Millisecond
	pRace.backoffMax = 10 * time.Millisecond

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 8 {
				rel, err := pRace.admit(t.Context(), nil)
				if err == nil {
					rel()
					pRace.onSuccess()
				}
			}
		})
	}
	_ = pRace.onRateLimitContext(t.Context())
	wg.Wait()
}
