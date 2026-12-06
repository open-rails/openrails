package stripeapi_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/integrations/stripeapi"
)

func TestReadBodyEnforcesLimit(t *testing.T) {
	exact := bytes.Repeat([]byte("a"), 64)
	got, err := stripeapi.ReadBody(bytes.NewReader(exact), 64)
	require.NoError(t, err)
	require.Equal(t, exact, got)

	tooBig := bytes.Repeat([]byte("b"), 65)
	_, err = stripeapi.ReadBody(bytes.NewReader(tooBig), 64)
	require.ErrorIs(t, err, stripeapi.ErrResponseTooLarge)
}

func newPacedTestClient(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *http.Client, string) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	factory := stripeapi.NewFactory(stripeapi.HostRewriteTransport(srv.URL), nil)
	key := "sk_test_pace_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	return srv, factory.ReadOnlyClient(10 * time.Second), key
}

func doStripeGet(ctx context.Context, client *http.Client, key, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, stripeapi.APIBase+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	return client.Do(req)
}

func TestBulkPacerYieldsToLiveAndCapsConcurrency(t *testing.T) {
	var (
		bulkInFlight    atomic.Int32
		maxBulkInFlight atomic.Int32
		mu              sync.Mutex
		bulkArrivals    []time.Time
		doneOrder       []string
	)
	_, client, key := newPacedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/bulk" {
			cur := bulkInFlight.Add(1)
			defer bulkInFlight.Add(-1)
			for {
				prev := maxBulkInFlight.Load()
				if cur <= prev || maxBulkInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			mu.Lock()
			bulkArrivals = append(bulkArrivals, time.Now())
			mu.Unlock()
			time.Sleep(80 * time.Millisecond)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	record := func(kind string, err error) {
		require.NoError(t, err)
		mu.Lock()
		doneOrder = append(doneOrder, kind)
		mu.Unlock()
	}

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			resp, err := doStripeGet(stripeapi.Bulk(t.Context()), client, key, "/v1/bulk")
			if resp != nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			record("bulk", err)
		})
	}

	time.Sleep(60 * time.Millisecond)
	liveStart := time.Now()
	resp, err := doStripeGet(t.Context(), client, key, "/v1/live")
	if resp != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	record("live", err)
	liveLatency := time.Since(liveStart)
	require.Less(t, liveLatency, 200*time.Millisecond, "live request must not queue behind bulk reads")

	wg.Wait()

	require.LessOrEqual(t, maxBulkInFlight.Load(), int32(4), "bulk concurrency must be capped at 4")
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bulkArrivals, 10)
	bulkAfterLive := 0
	for i := len(doneOrder) - 1; i >= 0 && doneOrder[i] == "bulk"; i-- {
		bulkAfterLive++
	}
	require.GreaterOrEqual(t, bulkAfterLive, 2, "live request should overtake queued bulk reads: %v", doneOrder)
}

func TestPacerHandles429RetryAfterAndSlowsBulk(t *testing.T) {
	var (
		calls           atomic.Int32
		inFlight        atomic.Int32
		maxPostInFlight atomic.Int32
		mu              sync.Mutex
		retryArrivals   []time.Time
		slowArrivals    []time.Time
	)
	_, client, key := newPacedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/retry" {
			n := calls.Add(1)
			mu.Lock()
			retryArrivals = append(retryArrivals, time.Now())
			mu.Unlock()
			if n == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			prev := maxPostInFlight.Load()
			if cur <= prev || maxPostInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		mu.Lock()
		slowArrivals = append(slowArrivals, time.Now())
		mu.Unlock()
		time.Sleep(60 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	resp, err := doStripeGet(stripeapi.Bulk(t.Context()), client, key, "/v1/retry")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	mu.Lock()
	require.Len(t, retryArrivals, 2)
	gap := retryArrivals[1].Sub(retryArrivals[0])
	mu.Unlock()
	require.GreaterOrEqual(t, gap, 900*time.Millisecond, "retry must wait out Retry-After")

	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			r, err := doStripeGet(stripeapi.Bulk(t.Context()), client, key, "/v1/after")
			require.NoError(t, err)
			_ = r.Body.Close()
		})
	}
	wg.Wait()

	require.Equal(t, int32(1), maxPostInFlight.Load(), "bulk reads must drop to single-flight after a 429")
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, slowArrivals, 3)
	for i := 1; i < len(slowArrivals); i++ {
		require.GreaterOrEqual(t, slowArrivals[i].Sub(slowArrivals[i-1]), 220*time.Millisecond, "throttled bulk reads must use conservative spacing")
	}
}

func TestPacerHonorsContextCancelDuringRetryAfter(t *testing.T) {
	_, client, key := newPacedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
	})

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(60 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	resp, err := doStripeGet(ctx, client, key, "/v1/customers")
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, stripeapi.ErrRateLimited)
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, time.Since(start), 500*time.Millisecond)
}

func TestPacerFailsFastOnLongRetryAfterAndIsolatesAccounts(t *testing.T) {
	var hits atomic.Int32
	keyA := "sk_test_pace_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, client, _ := newPacedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Authorization"), keyA) {
			hits.Add(1)
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	start := time.Now()
	resp, err := doStripeGet(stripeapi.Bulk(t.Context()), client, keyA, "/v1/invoices")
	if resp != nil {
		_ = resp.Body.Close()
	}
	var backoff *stripeapi.Backoff
	require.ErrorAs(t, err, &backoff)
	require.ErrorIs(t, err, stripeapi.ErrRateLimited)
	require.Less(t, time.Since(start), 500*time.Millisecond)
	require.True(t, backoff.BackoffUntil().After(start.Add(9*time.Minute)))
	require.Equal(t, int32(1), hits.Load())

	// A follow-up request on account A fails fast before hitting the wire.
	resp, err = doStripeGet(stripeapi.Bulk(t.Context()), client, keyA, "/v1/invoices")
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorAs(t, err, &backoff)
	require.Equal(t, int32(1), hits.Load())

	// Account B is unaffected by account A's backoff.
	keyB := "sk_test_pace_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	resp, err = doStripeGet(stripeapi.Bulk(t.Context()), client, keyB, "/v1/invoices")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
}

func TestPacerPanicRecoveryReleasesSlots(t *testing.T) {
	var calls atomic.Int32
	wire := wireFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			panic("simulated transport panic")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
			Request:    r,
		}, nil
	})
	factory := stripeapi.NewFactory(wire, nil)
	client := factory.ReadOnlyClient(10 * time.Second)
	key := "sk_test_panic_" + strings.ReplaceAll(uuid.NewString(), "-", "")

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _ = doStripeGet(t.Context(), client, key, "/v1/live-panic")
	}()
	require.True(t, panicked)

	// If liveActive leaked on panic, a bulk read on the same account would spin
	// yielding forever instead of completing immediately.
	start := time.Now()
	resp, err := doStripeGet(stripeapi.Bulk(t.Context()), client, key, "/v1/bulk-after-panic")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	require.Less(t, time.Since(start), 300*time.Millisecond, "bulk read must not be blocked by a panicked live request")
}

func TestPacerFailsFastBeforeClientTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "4")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
	}))
	t.Cleanup(srv.Close)
	factory := stripeapi.NewFactory(stripeapi.HostRewriteTransport(srv.URL), nil)
	// Client timeout of 6s -> waitLimit capped to 6s - 5s = 1s, so Retry-After=4s
	// must fail fast with *Backoff instead of hitting http.Client.Timeout.
	client := factory.ReadOnlyClient(6 * time.Second)
	key := "sk_test_timeout_" + strings.ReplaceAll(uuid.NewString(), "-", "")

	start := time.Now()
	resp, err := doStripeGet(t.Context(), client, key, "/v1/customers")
	if resp != nil {
		_ = resp.Body.Close()
	}
	var backoff *stripeapi.Backoff
	require.ErrorAs(t, err, &backoff)
	require.ErrorIs(t, err, stripeapi.ErrRateLimited)
	require.Less(t, time.Since(start), 500*time.Millisecond)
}

func TestPacerReturnsBackoffOnExhaustedRead429s(t *testing.T) {
	var hits atomic.Int32
	_, client, key := newPacedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "0.05")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"still limited"}}`))
	})

	resp, err := doStripeGet(t.Context(), client, key, "/v1/invoices")
	if resp != nil {
		_ = resp.Body.Close()
	}
	var backoff *stripeapi.Backoff
	require.ErrorAs(t, err, &backoff)
	require.ErrorIs(t, err, stripeapi.ErrRateLimited)
	require.Equal(t, int32(3), hits.Load(), "read should exhaust all 3 attempts then return *Backoff")
}

func TestPacerHandlesHugeRetryAfterWithoutOverflow(t *testing.T) {
	_, client, key := newPacedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1e20")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"huge retry-after"}}`))
	})

	start := time.Now()
	resp, err := doStripeGet(stripeapi.Bulk(t.Context()), client, key, "/v1/invoices")
	if resp != nil {
		_ = resp.Body.Close()
	}
	var backoff *stripeapi.Backoff
	require.ErrorAs(t, err, &backoff)
	require.True(t, backoff.BackoffUntil().After(start.Add(9*time.Minute)), "huge Retry-After must clamp to maxRetryAfter, not overflow negative")
	require.True(t, backoff.BackoffUntil().Before(start.Add(11*time.Minute)))
}

func TestBulkPacerFailsFastDuringLongBackoffEvenWithLiveActive(t *testing.T) {
	liveStarted := make(chan struct{})
	releaseLive := make(chan struct{})
	var liveHits atomic.Int32
	_, client, key := newPacedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/live-hold" {
			liveHits.Add(1)
			close(liveStarted)
			<-releaseLive
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
	})

	// Hold a live request active first.
	var wg sync.WaitGroup
	wg.Go(func() {
		resp, err := doStripeGet(t.Context(), client, key, "/v1/live-hold")
		require.NoError(t, err)
		_ = resp.Body.Close()
	})
	<-liveStarted

	// Trigger a 600s backoff on the same account via a second live call.
	resp, err := doStripeGet(t.Context(), client, key, "/v1/trigger-429")
	if resp != nil {
		_ = resp.Body.Close()
	}
	var backoff *stripeapi.Backoff
	require.ErrorAs(t, err, &backoff)

	// While live-hold is still active, a bulk request must fail fast with *Backoff
	// instead of spinning on liveActive for 30s.
	start := time.Now()
	resp, err = doStripeGet(stripeapi.Bulk(t.Context()), client, key, "/v1/bulk-fastfail")
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorAs(t, err, &backoff)
	require.Less(t, time.Since(start), 300*time.Millisecond)

	close(releaseLive)
	wg.Wait()
	require.Equal(t, int32(1), liveHits.Load())
}
