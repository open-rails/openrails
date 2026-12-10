package ccbill

import (
	"bufio"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/retry"
)

func TestStreamDataLinkDoesNotRetryNonTransientHTTPStatuses(t *testing.T) {
	statuses := []int{
		http.StatusFound,
		http.StatusBadRequest,
		http.StatusNotFound,
		http.StatusMethodNotAllowed,
		http.StatusUnprocessableEntity,
	}

	for _, status := range statuses {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				if status == http.StatusFound {
					w.Header().Set("Location", "https://example.com/other")
				}
				w.WriteHeader(status)
			}))
			t.Cleanup(srv.Close)

			c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
				ClientAccnum:     "945280",
				Subaccounts:      []string{"0001"},
				DatalinkUsername: "user-non-retry",
				DatalinkPassword: "secret-password",
				Environment:      billing.EnvironmentSandbox,
			})
			c.BaseURL = srv.URL

			start := time.Now()
			err := c.streamDataLink(t.Context(), nil, func(*bufio.Reader) error { return nil })
			elapsed := time.Since(start)

			require.Error(t, err)
			require.False(t, retry.IsTransient(err), "status %d must not be classified transient", status)
			require.NotErrorIs(t, err, retry.ErrUnavailable)
			require.Equal(t, int32(1), hits.Load(), "non-transient status %d must not retry 5x", status)
			require.Less(t, elapsed, time.Second, "non-transient status %d must fail immediately without sleeping", status)
		})
	}
}

func TestStreamDataLinkRetriesHTTP408(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusRequestTimeout)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum:     "945280",
		Subaccounts:      []string{"0001"},
		DatalinkUsername: "user-408-retry",
		DatalinkPassword: "secret-password",
		Environment:      billing.EnvironmentSandbox,
	})
	c.BaseURL = srv.URL

	err := c.streamDataLink(t.Context(), nil, func(*bufio.Reader) error { return nil })
	require.NoError(t, err)
	require.Equal(t, int32(2), hits.Load(), "HTTP 408 must be retried rather than failing fast")
}

func TestDataLinkRetryDelayJitterAndRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	// Equal jitter for transport/5xx stays within [base/2, base] and varies.
	seen := map[time.Duration]bool{}
	for range 20 {
		d := dataLinkRetryDelay(2, nil, now)
		require.GreaterOrEqual(t, d, time.Second)
		require.LessOrEqual(t, d, 2*time.Second)
		seen[d] = true
	}
	require.Greater(t, len(seen), 1, "retry backoff must apply jitter rather than a fixed delay")

	// 429 honors Retry-After in delta-seconds and HTTP-date, capped at maxDataLinkRetryAfter.
	respSecs := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Retry-After": {"7"}},
	}
	require.Equal(t, 7*time.Second, dataLinkRetryDelay(1, respSecs, now))

	respDate := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Retry-After": {now.Add(12 * time.Second).Format(http.TimeFormat)}},
	}
	require.Equal(t, 12*time.Second, dataLinkRetryDelay(1, respDate, now))

	respHuge := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Retry-After": {"3600"}},
	}
	require.Equal(t, maxDataLinkRetryAfter, dataLinkRetryDelay(1, respHuge, now))

	// Huge delta-seconds that would overflow int64 time.Duration (or strconv.ParseInt) must clamp safely.
	for _, raw := range []string{"99999999999999", "99999999999999999999999"} {
		respOverflow := &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Retry-After": {raw}},
		}
		require.Equal(t, maxDataLinkRetryAfter, dataLinkRetryDelay(1, respOverflow, now), "Retry-After %q must clamp without overflow", raw)
	}

	// Zero, negative, and past HTTP-date Retry-After fall back to jittered backoff.
	for _, raw := range []string{"0", "-5", now.Add(-5 * time.Minute).Format(http.TimeFormat)} {
		respPast := &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Retry-After": {raw}},
		}
		d := dataLinkRetryDelay(1, respPast, now)
		require.GreaterOrEqual(t, d, 500*time.Millisecond, "Retry-After %q must fall back to jittered backoff", raw)
		require.LessOrEqual(t, d, time.Second, "Retry-After %q must fall back to jittered backoff", raw)
	}

	// Non-429 responses ignore Retry-After and use jittered backoff.
	resp503 := &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{"Retry-After": {"20"}},
	}
	d503 := dataLinkRetryDelay(1, resp503, now)
	require.GreaterOrEqual(t, d503, 500*time.Millisecond)
	require.LessOrEqual(t, d503, time.Second)
}

func TestStreamDataLink429RetryAfterRespectsContextCancel(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)

	c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum:     "945280",
		Subaccounts:      []string{"0001"},
		DatalinkUsername: "user-429-cancel",
		DatalinkPassword: "secret-password",
		Environment:      billing.EnvironmentSandbox,
	})
	c.BaseURL = srv.URL

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := c.streamDataLink(ctx, nil, func(*bufio.Reader) error { return nil })
	elapsed := time.Since(start)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, int32(1), hits.Load())
	require.Less(t, elapsed, time.Second, "429 Retry-After sleep must abort promptly on ctx cancellation")
}
