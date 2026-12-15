package ccbill

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/retry"
)

func TestViewSubscriptionStatusDedicatedTimeout(t *testing.T) {
	release := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
			_, _ = io.WriteString(w, "<results><subscriptionStatus>2</subscriptionStatus></results>")
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum:     "945280",
		Subaccounts:      []string{"0001"},
		DatalinkUsername: "timeout-user",
		DatalinkPassword: "p",
	})
	// Confirm HTTPClient keeps the 15-minute bulk CSV export timeout, while
	// ViewSubscriptionStatus enforces its own short timeout.
	require.Equal(t, 15*time.Minute, c.HTTPClient.Timeout)
	c.BaseURL = server.URL
	c.Pacing = Pacing{Slots: &memorySlots{next: map[string]time.Time{}}}
	c.smsMinSpacing = -1
	c.smsTimeout = 80 * time.Millisecond

	start := time.Now()
	_, err := c.ViewSubscriptionStatus(context.Background(), "0123")
	elapsed := time.Since(start)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, elapsed, time.Second, "ViewSubscriptionStatus must not inherit 15-minute bulk export timeout")

	// A shorter parent context deadline must still win over smsTimeout.
	c.smsTimeout = 2 * time.Second
	shortCtx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	start = time.Now()
	_, err = c.ViewSubscriptionStatus(shortCtx, "0123")
	elapsed = time.Since(start)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, elapsed, 500*time.Millisecond)
}

func TestViewSubscriptionStatusRejectsRedirects(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = io.WriteString(w, "<results><subscriptionStatus>2</subscriptionStatus></results>")
	}))
	t.Cleanup(target.Close)

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/leaked", http.StatusFound)
	}))
	t.Cleanup(redirect.Close)

	for name, customClient := range map[string]*http.Client{
		"default client": nil,
		"caller-supplied client without CheckRedirect": {Timeout: 15 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
				ClientAccnum:     "945280",
				Subaccounts:      []string{"0001"},
				DatalinkUsername: "redirect-user",
				DatalinkPassword: "secret-password",
			})
			c.BaseURL = redirect.URL
			c.Pacing = Pacing{Slots: &memorySlots{next: map[string]time.Time{}}}
			c.smsMinSpacing = -1
			if customClient != nil {
				c.HTTPClient = customClient
			}

			_, err := c.ViewSubscriptionStatus(t.Context(), "0123")
			require.Error(t, err)
			require.Contains(t, err.Error(), "unexpected http status 302")
			require.Zero(t, targetHits.Load(), "redirect target must never receive forwarded credentials")
		})
	}
}

func TestViewSubscriptionStatusPacingAndConcurrencyCap(t *testing.T) {
	var inFlight atomic.Int32
	var maxSeen atomic.Int32
	var calls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		calls.Add(1)
		time.Sleep(45 * time.Millisecond)
		inFlight.Add(-1)
		_, _ = io.WriteString(w, "<results><subscriptionStatus>2</subscriptionStatus></results>")
	}))
	t.Cleanup(server.Close)

	const spacing = 50 * time.Millisecond
	const total = 6
	shared := &memorySlots{next: map[string]time.Time{}}

	newClient := func() *DataLinkClient {
		c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
			ClientAccnum:     "945281",
			Subaccounts:      []string{"0001"},
			DatalinkUsername: "pace-user",
			DatalinkPassword: "p",
		})
		c.BaseURL = server.URL
		c.Pacing = Pacing{Slots: shared}
		c.smsMinSpacing = spacing
		return c
	}

	start := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, total)
	for i := range total {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_, err := newClient().ViewSubscriptionStatus(t.Context(), fmt.Sprintf("sub-%d", id))
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	elapsed := time.Since(start)

	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, int32(total), calls.Load())
	require.LessOrEqual(t, maxSeen.Load(), int32(smsMaxInFlight), "concurrent in-flight requests must stay capped")
	// 6 requests spaced 50ms apart require at least 5 intervals (~250ms).
	require.GreaterOrEqual(t, elapsed, time.Duration(total-1)*spacing-20*time.Millisecond, "rapid requests must be paced")
}

func TestViewSubscriptionStatusPacingRespectsContextCancel(t *testing.T) {
	arrived := make(chan struct{}, smsMaxInFlight)
	release := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-release
		_, _ = io.WriteString(w, "<results><subscriptionStatus>2</subscriptionStatus></results>")
	}))
	t.Cleanup(server.Close)
	var wg sync.WaitGroup
	t.Cleanup(func() {
		close(release)
		wg.Wait()
	})

	shared := &memorySlots{next: map[string]time.Time{}}
	newClient := func() *DataLinkClient {
		c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
			ClientAccnum:     "945282",
			Subaccounts:      []string{"0001"},
			DatalinkUsername: "cancel-user",
			DatalinkPassword: "p",
		})
		c.BaseURL = server.URL
		c.Pacing = Pacing{Slots: shared}
		c.smsMinSpacing = -1
		return c
	}

	for range smsMaxInFlight {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = newClient().ViewSubscriptionStatus(context.Background(), "0123")
		}()
	}
	for range smsMaxInFlight {
		<-arrived
	}

	// All concurrency slots are full; a third caller with a short ctx must cancel promptly.
	waitCtx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := newClient().ViewSubscriptionStatus(waitCtx, "0123")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 300*time.Millisecond)
}

func TestViewSubscriptionStatusAuthLockoutCircuitBreaker(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string
		body string
		http int
	}{
		{name: "xml -1", code: "-1", body: "<results>-1</results>", http: http.StatusOK},
		{name: "bare -1", code: "-1", body: "-1", http: http.StatusOK},
		{name: "xml -8", code: "-8", body: "<results>-8</results>", http: http.StatusOK},
		{name: "xml -9", code: "-9", body: "<results>-9</results>", http: http.StatusOK},
		{name: "xml -10", code: "-10", body: "<results>-10</results>", http: http.StatusOK},
		{name: "http 401", code: "401", body: "unauthorized", http: http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.http != http.StatusOK {
					w.WriteHeader(tc.http)
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(server.Close)

			now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
			var mu sync.Mutex
			clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
			shared := &memorySlots{next: map[string]time.Time{}}

			client := func(username string) *DataLinkClient {
				c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
					ClientAccnum:     "945290",
					Subaccounts:      []string{"0001"},
					DatalinkUsername: username,
					DatalinkPassword: "p",
				})
				c.BaseURL = server.URL
				c.Pacing = Pacing{Slots: shared, Now: clock}
				c.smsMinSpacing = -1
				return c
			}

			c := client("bad-login")

			// Failure #1: returns ErrDataLinkAuth, does not trip backoff yet.
			_, err := c.ViewSubscriptionStatus(t.Context(), "0123")
			require.ErrorIs(t, err, ErrDataLinkAuth)
			var lockout *AuthLockoutError
			require.False(t, errors.As(err, &lockout), "first refusal should not trip lockout yet")
			require.Equal(t, int32(1), calls.Load())

			// Failure #2: returns ErrDataLinkAuth AND trips AuthLockoutError (BackoffUntil).
			_, err = c.ViewSubscriptionStatus(t.Context(), "0123")
			require.ErrorIs(t, err, ErrDataLinkAuth)
			require.True(t, errors.As(err, &lockout), "second refusal must trip auth lockout")
			require.True(t, lockout.BackoffUntil().Equal(now.Add(ProbeInterval)))
			require.Equal(t, int32(2), calls.Load())

			// Call #3 (ViewSubscriptionStatus): blocked BEFORE hitting CCBill!
			_, err = c.ViewSubscriptionStatus(t.Context(), "0123")
			require.ErrorIs(t, err, ErrDataLinkAuth)
			require.True(t, errors.As(err, &lockout))
			require.True(t, lockout.BackoffUntil().Equal(now.Add(ProbeInterval)))
			require.Equal(t, int32(2), calls.Load(), "third call must never reach CCBill")

			// Shared with ProbeCredentials, CancelSubscription, RefundTransaction.
			var probeLimited *ProbeLimitedError
			err = c.ProbeCredentials(t.Context())
			require.True(t, errors.As(err, &probeLimited), "ProbeCredentials must honor shared auth lockout")
			require.True(t, probeLimited.BackoffUntil().Equal(now.Add(ProbeInterval)))

			_, err = c.CancelSubscription(t.Context(), "0123")
			require.ErrorIs(t, err, ErrDataLinkAuth)
			require.True(t, errors.As(err, &lockout))

			_, err = c.RefundTransaction(t.Context(), "0123", 1000, "USD")
			require.ErrorIs(t, err, ErrDataLinkAuth)
			require.True(t, errors.As(err, &lockout))
			require.Equal(t, int32(2), calls.Load(), "no SMS action may trigger a 3rd failed login")

			// Different username on the same account is unaffected.
			_, err = client("other-login").ViewSubscriptionStatus(t.Context(), "0123")
			require.ErrorIs(t, err, ErrDataLinkAuth)
			require.Equal(t, int32(3), calls.Load())

			// After ProbeInterval elapses, the breaker reopens.
			mu.Lock()
			now = now.Add(ProbeInterval)
			mu.Unlock()
			_, err = c.ViewSubscriptionStatus(t.Context(), "0123")
			require.ErrorIs(t, err, ErrDataLinkAuth)
			require.Equal(t, int32(4), calls.Load())
		})
	}

	t.Run("code -12 trips immediate lockout on first refusal", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = io.WriteString(w, "<results>-12</results>")
		}))
		t.Cleanup(server.Close)

		now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
			ClientAccnum:     "945291",
			Subaccounts:      []string{"0001"},
			DatalinkUsername: "locked-user",
			DatalinkPassword: "p",
		})
		c.BaseURL = server.URL
		c.Pacing = Pacing{Slots: &memorySlots{next: map[string]time.Time{}}, Now: func() time.Time { return now }}
		c.smsMinSpacing = -1

		_, err := c.ViewSubscriptionStatus(t.Context(), "0123")
		require.ErrorIs(t, err, ErrDataLinkAuth)
		var lockout *AuthLockoutError
		require.True(t, errors.As(err, &lockout), "-12 must trip immediate lockout")
		require.True(t, lockout.BackoffUntil().Equal(now.Add(ProbeInterval)))
		require.Equal(t, int32(1), calls.Load())

		_, err = c.ViewSubscriptionStatus(t.Context(), "0123")
		require.True(t, errors.As(err, &lockout))
		require.Equal(t, int32(1), calls.Load(), "call after -12 must never hit CCBill")
	})

	t.Run("shared budget across ProbeCredentials and ViewSubscriptionStatus", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = io.WriteString(w, "<results>-1</results>")
		}))
		t.Cleanup(server.Close)

		now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
			ClientAccnum:     "945292",
			Subaccounts:      []string{"0001"},
			DatalinkUsername: "shared-budget-user",
			DatalinkPassword: "p",
		})
		c.BaseURL = server.URL
		c.Pacing = Pacing{Slots: &memorySlots{next: map[string]time.Time{}}, Now: func() time.Time { return now }}
		c.smsMinSpacing = -1

		require.ErrorIs(t, c.ProbeCredentials(t.Context()), ErrDataLinkAuth)
		_, err := c.ViewSubscriptionStatus(t.Context(), "0123")
		var lockout *AuthLockoutError
		require.True(t, errors.As(err, &lockout))
		require.Equal(t, int32(2), calls.Load())

		// Next ProbeCredentials and ViewSubscriptionStatus are both blocked before wire.
		var limited *ProbeLimitedError
		require.True(t, errors.As(c.ProbeCredentials(t.Context()), &limited))
		_, err = c.ViewSubscriptionStatus(t.Context(), "0123")
		require.True(t, errors.As(err, &lockout))
		require.Equal(t, int32(2), calls.Load())
	})

	t.Run("in-process fallback when Pacing.Slots is nil", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = io.WriteString(w, "<results>-1</results>")
		}))
		t.Cleanup(server.Close)

		c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
			ClientAccnum:     "945299",
			Subaccounts:      []string{"0001"},
			DatalinkUsername: t.Name(),
			DatalinkPassword: "p",
		})
		c.BaseURL = server.URL
		c.smsMinSpacing = -1

		_, err := c.ViewSubscriptionStatus(t.Context(), "0123")
		require.ErrorIs(t, err, ErrDataLinkAuth)
		_, err = c.ViewSubscriptionStatus(t.Context(), "0123")
		var lockout *AuthLockoutError
		require.True(t, errors.As(err, &lockout))
		_, err = c.ViewSubscriptionStatus(t.Context(), "0123")
		require.True(t, errors.As(err, &lockout))
		require.Equal(t, int32(2), calls.Load())
	})

	t.Run("non-auth codes never trip lockout", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch calls.Add(1) {
			case 1:
				_, _ = io.WriteString(w, "<results>-7</results>")
			case 2:
				_, _ = io.WriteString(w, "<results>-3</results>")
			case 3:
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				_, _ = io.WriteString(w, "<results><subscriptionStatus>2</subscriptionStatus></results>")
			}
		}))
		t.Cleanup(server.Close)

		c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
			ClientAccnum:     "945293",
			Subaccounts:      []string{"0001"},
			DatalinkUsername: "non-auth-user",
			DatalinkPassword: "p",
		})
		c.BaseURL = server.URL
		c.Pacing = Pacing{Slots: &memorySlots{next: map[string]time.Time{}}}
		c.smsMinSpacing = -1

		_, err := c.ViewSubscriptionStatus(t.Context(), "0123")
		require.ErrorIs(t, err, ErrDataLinkIndeterminate)
		_, err = c.ViewSubscriptionStatus(t.Context(), "0123")
		require.ErrorIs(t, err, ErrStatusUnanswered)
		_, err = c.ViewSubscriptionStatus(t.Context(), "0123")
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrDataLinkAuth)

		res, err := c.ViewSubscriptionStatus(t.Context(), "0123")
		require.NoError(t, err)
		require.Equal(t, "2", res.RawStatus)
		require.Equal(t, int32(4), calls.Load())
	})
}

func TestDataLinkStreamingLargeActiveMembersCSV(t *testing.T) {
	// Stream >26 MiB of valid ACTIVEMEMBERS CSV (exceeding the legacy 25 MiB
	// limit) directly from the HTTP handler without buffering a single string.
	const rowTemplate = `"ACTIVEMEMBERS","999999","0001","%010d","20260105103000","member%06d","member%06d@example.test","Y","2026-02-06","2026-03-08"` + "\n"
	const targetBytes = 26 << 20 // 26 MiB (> old 25 MiB cap)

	var streamedRows atomic.Int64
	var streamedBytes atomic.Int64
	handlerDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		w.WriteHeader(http.StatusOK)
		var written int64
		var count int64
		for written < targetBytes {
			count++
			line := fmt.Sprintf(rowTemplate, count, count, count)
			n, err := io.WriteString(w, line)
			if err != nil {
				return
			}
			written += int64(n)
		}
		streamedRows.Store(count)
		streamedBytes.Store(written)
	}))
	t.Cleanup(server.Close)

	c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum:     "999999",
		Subaccounts:      []string{"0001"},
		DatalinkUsername: "stream-user",
		DatalinkPassword: "p",
		Environment:      billing.EnvironmentSandbox,
	})
	c.BaseURL = server.URL
	c.Pacing = Pacing{Slots: &memorySlots{next: map[string]time.Time{}}}

	records, err := c.FetchActiveMembers(t.Context())
	<-handlerDone
	require.NoError(t, err)
	require.Greater(t, streamedBytes.Load(), int64(25<<20))
	wantRows := int(streamedRows.Load())
	require.Equal(t, wantRows, len(records))
	require.Equal(t, "0000000001", records[0].SubscriptionID)
	require.Equal(t, fmt.Sprintf("%010d", wantRows), records[len(records)-1].SubscriptionID)
}

func TestDataLinkStreamingErrorDetectionAndSafetyCeiling(t *testing.T) {
	newClient := func(url string) *DataLinkClient {
		c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
			ClientAccnum:     "999999",
			Subaccounts:      []string{"0001"},
			DatalinkUsername: "datalink-err-user",
			DatalinkPassword: "p",
			Environment:      billing.EnvironmentSandbox,
		})
		c.BaseURL = url
		c.Pacing = Pacing{Slots: &memorySlots{next: map[string]time.Time{}}}
		return c
	}

	t.Run("plain-text error payloads and empty responses", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			body       string
			wantErr    string
			wantDetail string
			wantIs     error
			wantNotIs  error
			wantPaced  bool
			wantTrans  bool
			wantNil    bool
		}{
			{
				name:       "invalid or no transaction types",
				body:       "Error: Invalid or no transaction type(s).1781",
				wantIs:     ErrDataLinkInvalidTxnTypes,
				wantNotIs:  ErrDataLinkAuth,
				wantDetail: "Error: Invalid or no transaction type(s).1781",
			},
			{
				name:       "error prefix preserves reason",
				body:       "Error: invalid clientAccnum",
				wantErr:    "ccbill api returned an error payload",
				wantDetail: "Error: invalid clientAccnum",
				wantNotIs:  ErrDataLinkAuth,
			},
			{
				name:       "invalid prefix preserves reason",
				body:       "Invalid request parameters",
				wantErr:    "ccbill api returned an error payload",
				wantDetail: "Invalid request parameters",
				wantNotIs:  ErrDataLinkAuth,
			},
			{
				name:       "auth failed",
				body:       "Authentication failed for user",
				wantIs:     ErrDataLinkAuth,
				wantDetail: "Authentication failed for user",
			},
			{
				name:       "access denied",
				body:       "Access denied from IP",
				wantIs:     ErrDataLinkAuth,
				wantDetail: "Access denied from IP",
			},
			{
				name:       "invalid username",
				body:       "Invalid username or password",
				wantIs:     ErrDataLinkAuth,
				wantDetail: "Invalid username or password",
			},
			{
				name:       "not authorized",
				body:       "Error: Account is not authorized for DataLink extract",
				wantIs:     ErrDataLinkAuth,
				wantDetail: "Error: Account is not authorized for DataLink extract",
			},
			{
				name:       "ip address not allowed",
				body:       "Error: IP address 203.0.113.5 is not allowed",
				wantIs:     ErrDataLinkAuth,
				wantDetail: "Error: IP address 203.0.113.5 is not allowed",
			},
			{
				name:       "ip whitelist rejection",
				body:       "Error: Requesting IP is not on the whitelist",
				wantIs:     ErrDataLinkAuth,
				wantDetail: "Error: Requesting IP is not on the whitelist",
			},
			{
				name:       "access denied with too many attempts stays auth",
				body:       "Access denied: too many failed login attempts",
				wantIs:     ErrDataLinkAuth,
				wantDetail: "Access denied: too many failed login attempts",
			},
			{
				name:       "paced 60 min",
				body:       "You have requested data within the last 60 minutes",
				wantIs:     ErrDataLinkPaced,
				wantDetail: "You have requested data within the last 60 minutes",
				wantPaced:  true,
			},
			{
				name:       "paced once per hour",
				body:       "Error: DataLink extract may only be called once per hour",
				wantIs:     ErrDataLinkPaced,
				wantDetail: "Error: DataLink extract may only be called once per hour",
				wantPaced:  true,
			},
			{
				name:       "paced rate limit",
				body:       "Error: Rate limit exceeded for this account",
				wantIs:     ErrDataLinkPaced,
				wantDetail: "Error: Rate limit exceeded for this account",
				wantPaced:  true,
			},
			{
				name:       "paced too many requests",
				body:       "Error: Too many requests, try again later",
				wantIs:     ErrDataLinkPaced,
				wantDetail: "Error: Too many requests, try again later",
				wantPaced:  true,
			},
			{
				name:       "paced daily quota exceeded",
				body:       "Error: Daily extract quota exceeded",
				wantIs:     ErrDataLinkPaced,
				wantDetail: "Error: Daily extract quota exceeded",
				wantPaced:  true,
			},
			{
				name:       "maintenance is transient without auth error",
				body:       "Error: DataLink is currently down for scheduled maintenance",
				wantIs:     retry.ErrUnavailable,
				wantNotIs:  ErrDataLinkAuth,
				wantDetail: "Error: DataLink is currently down for scheduled maintenance",
				wantTrans:  true,
			},
			{
				name:       "temporarily unavailable is transient",
				body:       "Service temporarily unavailable",
				wantIs:     retry.ErrUnavailable,
				wantNotIs:  ErrDataLinkAuth,
				wantDetail: "Service temporarily unavailable",
				wantTrans:  true,
			},
			{
				name:       "try again later is transient",
				body:       "Error: System busy, please try again later",
				wantIs:     retry.ErrUnavailable,
				wantNotIs:  ErrDataLinkAuth,
				wantDetail: "Error: System busy, please try again later",
				wantTrans:  true,
			},
			{name: "empty body", body: "", wantNil: true},
			{name: "whitespace only", body: "   \r\n  ", wantNil: true},
			{name: "wrong client account", body: `"ACTIVEMEMBERS","999998","0001","0123","20260105103000","m","m@example.test","Y","2026-02-06",""`, wantErr: "belongs to another client account"},
			{name: "wrong CSV type", body: `"REBILL","999999","0001","0123","2026-11-28","0425","10.00"`, wantErr: "expected ACTIVEMEMBERS data"},
			{name: "malformed CSV", body: `"ACTIVEMEMBERS","999999","unclosed`, wantErr: "reading CSV record"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.WriteString(w, tc.body)
				}))
				t.Cleanup(server.Close)

				recs, err := newClient(server.URL).FetchActiveMembers(t.Context())
				if tc.wantNil {
					require.NoError(t, err)
					require.Empty(t, recs)
					return
				}
				require.Error(t, err)
				if tc.wantIs != nil {
					require.ErrorIs(t, err, tc.wantIs)
				}
				if tc.wantNotIs != nil {
					require.NotErrorIs(t, err, tc.wantNotIs)
				}
				if tc.wantErr != "" {
					require.Contains(t, err.Error(), tc.wantErr)
				}
				if tc.wantDetail != "" {
					require.Contains(t, err.Error(), tc.wantDetail)
				}
				if tc.wantPaced {
					var paced *PacedError
					require.True(t, errors.As(err, &paced), "expected *PacedError")
					require.Contains(t, paced.Reason, tc.wantDetail)
					require.False(t, paced.BackoffUntil().IsZero())
				}
				if tc.wantTrans {
					require.True(t, retry.IsTransient(err), "maintenance/outage payload must be transient")
				}
			})
		}
	})

	t.Run("logs error_summary and redacts echoed credentials", func(t *testing.T) {
		var logBuf bytes.Buffer
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "Error: bad subaccount for password=supersecret999&token=tok_abc123456\nignored footer line")
		}))
		t.Cleanup(server.Close)

		c := NewDataLinkClient(slog.New(slog.NewTextHandler(&logBuf, nil)), &billing.CCBillPSP{
			ClientAccnum:     "999999",
			Subaccounts:      []string{"0001"},
			DatalinkUsername: "datalink-err-user",
			DatalinkPassword: "supersecret999",
			Environment:      billing.EnvironmentSandbox,
		})
		c.BaseURL = server.URL
		c.Pacing = Pacing{Slots: &memorySlots{next: map[string]time.Time{}}}

		_, err := c.FetchActiveMembers(t.Context())
		require.Error(t, err)
		require.Contains(t, err.Error(), "ccbill api returned an error payload:")
		require.Contains(t, err.Error(), "Error: bad subaccount")
		require.NotContains(t, err.Error(), "supersecret999")
		require.NotContains(t, err.Error(), "tok_abc123456")
		require.NotContains(t, err.Error(), "ignored footer line")
		require.Contains(t, logBuf.String(), "error_summary=")
		require.Contains(t, logBuf.String(), "response_length=")
		require.NotContains(t, logBuf.String(), "supersecret999")
	})

	t.Run("sanitizeDataLinkError normalizes whitespace, control chars, length, and secrets", func(t *testing.T) {
		require.Equal(t, "", sanitizeDataLinkError(nil))
		require.Equal(t, "", sanitizeDataLinkError([]byte("  \r\n\t\x00  ")))
		require.Equal(t, "Error: IP address 203.0.113.5 is not allowed",
			sanitizeDataLinkError([]byte("Error:\n\t  IP\x00address   203.0.113.5 is not allowed \r\nsecond detail")))
		require.Equal(t, "Error: password=[REDACTED]&api_key=[REDACTED] Bearer [REDACTED]",
			sanitizeDataLinkError([]byte("Error: password=myPass123&api_key=k_987654 Bearer eyJhbGciOiJIUzI1NiJ9")))

		longBody := "Error: " + strings.Repeat("a", 250)
		capped := sanitizeDataLinkError([]byte(longBody))
		require.Len(t, []rune(capped), maxDataLinkErrorSummaryRunes)
		require.True(t, strings.HasSuffix(capped, "..."))
	})

	t.Run("enforces streaming byte ceiling on active members and exports", func(t *testing.T) {
		const row = `"ACTIVEMEMBERS","999999","0001","0000000001","20260105103000","member","member@example.test","Y","2026-02-06","2026-03-08"` + "\n"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for range 200 {
				if _, err := io.WriteString(w, row); err != nil {
					return
				}
			}
		}))
		t.Cleanup(server.Close)

		c := newClient(server.URL)
		c.maxResponseBytes = 2048

		_, err := c.FetchActiveMembers(t.Context())
		require.Error(t, err)
		require.Contains(t, err.Error(), "ccbill datalink response exceeded 2048 bytes")

		now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		_, err = c.FetchTransactionExport(t.Context(), now.Add(-time.Hour), now, AllDataLinkTxnTypes)
		require.Error(t, err)
		require.Contains(t, err.Error(), "ccbill datalink response exceeded 2048 bytes")
	})
}

func TestMutationPermissionRefusalCodeMinus9DoesNotTripLoginLockout(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		require.NoError(t, r.ParseForm())
		switch r.PostForm.Get("action") {
		case actionCancelSubscription, actionRefundTransaction:
			_, _ = io.WriteString(w, "<results>-9</results>")
		case actionViewSubscriptionStatus:
			_, _ = io.WriteString(w, "<results><subscriptionStatus>2</subscriptionStatus></results>")
		default:
			_, _ = io.WriteString(w, `"ACTIVEMEMBERS","945295","0001","0123","20260105103000","m","m@example.test","Y","2026-02-06","2026-03-08"`+"\n")
		}
	}))
	t.Cleanup(server.Close)

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	shared := &memorySlots{next: map[string]time.Time{}}
	c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum:     "945295",
		Subaccounts:      []string{"0001"},
		DatalinkUsername: "readonly-login",
		DatalinkPassword: "p",
	})
	c.BaseURL = server.URL
	c.Pacing = Pacing{Slots: shared, Now: func() time.Time { return now }}
	c.smsMinSpacing = -1

	// Three consecutive -9 refusals on mutations must return ErrDataLinkAuth
	// without tripping the login-wide 1-hour lockout breaker.
	var lockout *AuthLockoutError
	for range 2 {
		_, err := c.CancelSubscription(t.Context(), "0123")
		require.ErrorIs(t, err, ErrDataLinkAuth)
		require.False(t, errors.As(err, &lockout), "cancel -9 must not trip login lockout")
	}
	_, err := c.RefundTransaction(t.Context(), "0123", 1000, "USD")
	require.ErrorIs(t, err, ErrDataLinkAuth)
	require.False(t, errors.As(err, &lockout), "refund -9 must not trip login lockout")

	// Reads on the same login remain completely unaffected.
	status, err := c.ViewSubscriptionStatus(t.Context(), "0123")
	require.NoError(t, err)
	require.Equal(t, "2", status.RawStatus)

	recs, err := c.FetchActiveMembers(t.Context())
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, int32(5), calls.Load())
}

func TestSMSPacersMapEvictsIdleEntries(t *testing.T) {
	smsPacersMu.Lock()
	orig := smsPacers
	smsPacers = make(map[string]*smsPacer, maxSMSPacers+1)
	past := time.Now().Add(-time.Minute)
	future := time.Now().Add(time.Hour)
	for i := range maxSMSPacers {
		smsPacers[fmt.Sprintf("ccbill:sms:idle-%d:host", i)] = &smsPacer{
			sem:  make(chan struct{}, smsMaxInFlight),
			next: past,
		}
	}
	activeKey := "ccbill:sms:active:host"
	active := &smsPacer{
		sem:  make(chan struct{}, smsMaxInFlight),
		next: future,
	}
	smsPacers[activeKey] = active
	smsPacersMu.Unlock()
	t.Cleanup(func() {
		smsPacersMu.Lock()
		smsPacers = orig
		smsPacersMu.Unlock()
	})

	c := &DataLinkClient{ClientAccNum: "999999", BaseURL: "https://example.invalid"}
	p := c.smsPacer()
	require.NotNil(t, p)

	smsPacersMu.Lock()
	defer smsPacersMu.Unlock()
	require.Less(t, len(smsPacers), maxSMSPacers, "idle entries must be evicted when map reaches maxSMSPacers")
	require.Same(t, active, smsPacers[activeKey], "active entries must be preserved during eviction")
	require.Same(t, p, smsPacers[c.smsPacerKey()])
}

func TestProbeLoginKeyIsolatesNonDefaultHosts(t *testing.T) {
	prod := &DataLinkClient{ClientAccNum: "945280", Username: "u", BaseURL: defaultDataLinkBaseURL}
	fixtureA := &DataLinkClient{ClientAccNum: "945280", Username: "u", BaseURL: "http://127.0.0.1:41001"}
	fixtureB := &DataLinkClient{ClientAccNum: "945280", Username: "u", BaseURL: "http://127.0.0.1:41002"}

	require.NotEqual(t, prod.probeLogin(), fixtureA.probeLogin())
	require.NotEqual(t, fixtureA.probeLogin(), fixtureB.probeLogin())
	require.Equal(t, prod.probeLogin(), (&DataLinkClient{ClientAccNum: "945280", Username: "u"}).probeLogin())
}
