package iputil

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOutboundIPDetectorNilSafe(t *testing.T) {
	var d *OutboundIPDetector
	if got := d.Detect(context.Background()); got != "" {
		t.Fatalf("nil detector returned %q, want empty", got)
	}
}

func TestOutboundIPDetectorSuccessAndCacheTTL(t *testing.T) {
	var calls atomic.Int32
	var ip atomic.Value
	ip.Store("203.0.113.10")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "fl=21f123\nh=1.1.1.1\nip=%s\nts=1733700000.123\n", ip.Load().(string))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	detector := &OutboundIPDetector{
		URL:         srv.URL,
		HTTPClient:  srv.Client(),
		CacheTTL:    15 * time.Minute,
		NegativeTTL: 2 * time.Minute,
		Now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		},
	}

	if got := detector.Detect(context.Background()); got != "203.0.113.10" {
		t.Fatalf("first Detect() = %q, want 203.0.113.10", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 upstream call, got %d", calls.Load())
	}

	// Within CacheTTL: returns cached value without hitting upstream again.
	ip.Store("198.51.100.42")
	clockMu.Lock()
	now = now.Add(14 * time.Minute)
	clockMu.Unlock()
	if got := detector.Detect(context.Background()); got != "203.0.113.10" {
		t.Fatalf("cached Detect() = %q, want 203.0.113.10", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected cache hit with 1 upstream call, got %d", calls.Load())
	}

	// Past CacheTTL: refreshes from upstream.
	clockMu.Lock()
	now = now.Add(2 * time.Minute)
	clockMu.Unlock()
	if got := detector.Detect(context.Background()); got != "198.51.100.42" {
		t.Fatalf("refreshed Detect() = %q, want 198.51.100.42", got)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 upstream calls after TTL expiry, got %d", calls.Load())
	}
}

func TestOutboundIPDetectorNegativeCacheAndRecovery(t *testing.T) {
	var calls atomic.Int32
	var healthy atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "ip=203.0.113.77")
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	detector := &OutboundIPDetector{
		URL:         srv.URL,
		HTTPClient:  srv.Client(),
		CacheTTL:    15 * time.Minute,
		NegativeTTL: 2 * time.Minute,
		Now:         func() time.Time { return now },
	}

	if got := detector.Detect(context.Background()); got != "" {
		t.Fatalf("failed Detect() = %q, want empty", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 upstream call, got %d", calls.Load())
	}

	// Even if server recovers immediately, negative cache prevents hammering for NegativeTTL.
	healthy.Store(true)
	now = now.Add(1 * time.Minute)
	if got := detector.Detect(context.Background()); got != "" {
		t.Fatalf("negative-cached Detect() = %q, want empty", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected negative cache hit with 1 upstream call, got %d", calls.Load())
	}

	// After NegativeTTL expires, detector retries and recovers.
	now = now.Add(2 * time.Minute)
	if got := detector.Detect(context.Background()); got != "203.0.113.77" {
		t.Fatalf("recovered Detect() = %q, want 203.0.113.77", got)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 upstream calls after negative TTL expiry, got %d", calls.Load())
	}
}

func TestOutboundIPDetectorRejectsNonPublicAndMalformedAddresses(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"loopback", "ip=127.0.0.1\n"},
		{"rfc1918 10/8", "ip=10.0.0.1\n"},
		{"rfc1918 172.16/12", "ip=172.16.10.2\n"},
		{"rfc1918 192.168/16", "ip=192.168.1.5\n"},
		{"link-local", "ip=169.254.169.254\n"},
		{"unspecified", "ip=0.0.0.0\n"},
		{"this-network", "ip=0.1.2.3\n"},
		{"multicast", "ip=224.0.0.1\n"},
		{"cgnat start", "ip=100.64.0.1\n"},
		{"cgnat end", "ip=100.127.255.254\n"},
		{"reserved", "ip=240.0.0.1\n"},
		{"broadcast", "ip=255.255.255.255\n"},
		{"ietf protocol", "ip=192.0.0.1\n"},
		{"benchmarking", "ip=198.18.0.1\n"},
		{"ipv6 public", "ip=2001:db8::1\n"},
		{"ipv6 loopback", "ip=::1\n"},
		{"ipv4-mapped ipv6", "ip=::ffff:203.0.113.10\n"},
		{"cidr rejected", "ip=203.0.113.10/32\n"},
		{"garbage", "ip=not-an-ip\n"},
		{"missing ip line", "fl=21f\nh=1.1.1.1\n"},
		{"empty ip line", "ip=\n"},
		{"duplicate ip lines", "ip=203.0.113.10\nip=198.51.100.20\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			detector := &OutboundIPDetector{
				URL:        srv.URL,
				HTTPClient: srv.Client(),
			}
			if got := detector.Detect(context.Background()); got != "" {
				t.Fatalf("Detect(%q) = %q, want empty", tc.body, got)
			}
		})
	}
}

func TestOutboundIPDetectorRefusesRedirectsAndOversizedBodies(t *testing.T) {
	t.Run("no redirects followed", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintln(w, "ip=203.0.113.10")
		}))
		defer target.Close()

		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		defer redirector.Close()

		detector := &OutboundIPDetector{
			URL:        redirector.URL,
			HTTPClient: redirector.Client(),
		}
		if got := detector.Detect(context.Background()); got != "" {
			t.Fatalf("Detect() followed redirect and returned %q, want empty", got)
		}
		if targetHits.Load() != 0 {
			t.Fatalf("redirect target was contacted %d times, want 0", targetHits.Load())
		}
	})

	t.Run("oversized body rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintln(w, "ip=203.0.113.10")
			_, _ = w.Write([]byte(strings.Repeat("a", maxOutboundTraceBodyBytes+10)))
		}))
		defer srv.Close()

		detector := &OutboundIPDetector{
			URL:        srv.URL,
			HTTPClient: srv.Client(),
		}
		if got := detector.Detect(context.Background()); got != "" {
			t.Fatalf("oversized body Detect() = %q, want empty", got)
		}
	})
}

func TestOutboundIPDetectorTimeoutAndCanceledContext(t *testing.T) {
	t.Run("timeout fails open and caches negatively", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			select {
			case <-time.After(500 * time.Millisecond):
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintln(w, "ip=203.0.113.10")
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		detector := &OutboundIPDetector{
			URL:         srv.URL,
			HTTPClient:  srv.Client(),
			Timeout:     40 * time.Millisecond,
			NegativeTTL: 2 * time.Minute,
		}
		if got := detector.Detect(context.Background()); got != "" {
			t.Fatalf("timed-out Detect() = %q, want empty", got)
		}
		if got := detector.Detect(context.Background()); got != "" {
			t.Fatalf("negative-cached Detect() = %q, want empty", got)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 upstream call due to negative cache, got %d", calls.Load())
		}
	})

	t.Run("caller cancellation does not poison cache", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintln(w, "ip=203.0.113.88")
		}))
		defer srv.Close()

		detector := &OutboundIPDetector{
			URL:        srv.URL,
			HTTPClient: srv.Client(),
		}
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if got := detector.Detect(canceledCtx); got != "" {
			t.Fatalf("canceled Detect() = %q, want empty", got)
		}
		if calls.Load() != 0 {
			t.Fatalf("expected 0 calls for pre-canceled ctx, got %d", calls.Load())
		}
		if got := detector.Detect(context.Background()); got != "203.0.113.88" {
			t.Fatalf("subsequent Detect() = %q, want 203.0.113.88", got)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 call after canceled ctx, got %d", calls.Load())
		}
	})
}

func TestOutboundIPDetectorCoalescesConcurrentRequests(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "ip=203.0.113.55")
	}))
	defer srv.Close()

	detector := &OutboundIPDetector{
		URL:        srv.URL,
		HTTPClient: srv.Client(),
	}

	const n = 8
	results := make([]string, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := range n {
		go func(idx int) {
			defer wg.Done()
			results[idx] = detector.Detect(context.Background())
		}(i)
	}
	<-started
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected 1 coalesced upstream call, got %d", calls.Load())
	}
	for i, got := range results {
		if got != "203.0.113.55" {
			t.Fatalf("results[%d] = %q, want 203.0.113.55", i, got)
		}
	}
}
