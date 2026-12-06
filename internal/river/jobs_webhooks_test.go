package riverjobs

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/httpx"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

func TestMatchesWebhookEventType(t *testing.T) {
	require.True(t, matchesWebhookEventType([]string{"*"}, "payment.settled"))
	require.True(t, matchesWebhookEventType([]string{"*"}, "customer.created"))
	require.True(t, matchesWebhookEventType([]string{"invoice.paid", "payment.settled"}, "payment.settled"))
	require.False(t, matchesWebhookEventType([]string{"invoice.paid", "payment.settled"}, "customer.created"))
	require.False(t, matchesWebhookEventType(nil, "payment.settled"))
}

func TestWebhookDeliverRetryDelay(t *testing.T) {
	require.Equal(t, 15*time.Second, webhookDeliverRetryDelay(0))
	require.Equal(t, 15*time.Second, webhookDeliverRetryDelay(1))
	require.Equal(t, 1*time.Minute, webhookDeliverRetryDelay(2))
	require.Equal(t, 5*time.Minute, webhookDeliverRetryDelay(3))
	require.Equal(t, 15*time.Minute, webhookDeliverRetryDelay(4))
	require.Equal(t, 1*time.Hour, webhookDeliverRetryDelay(5))
	require.Equal(t, 4*time.Hour, webhookDeliverRetryDelay(6))
	require.Equal(t, 12*time.Hour, webhookDeliverRetryDelay(7))
	require.Equal(t, 12*time.Hour, webhookDeliverRetryDelay(8))
	require.Equal(t, 12*time.Hour, webhookDeliverRetryDelay(99))
}

func TestSanitizeResponseExcerpt(t *testing.T) {
	require.Nil(t, sanitizeResponseExcerpt(nil, 1024))
	require.Nil(t, sanitizeResponseExcerpt([]byte{}, 1024))
	require.Nil(t, sanitizeResponseExcerpt([]byte("\x00\x00"), 1024))

	// NUL bytes stripped and invalid UTF-8 replaced cleanly.
	got := sanitizeResponseExcerpt([]byte("ok\x00bad\xff\xfeend"), 1024)
	require.NotNil(t, got)
	require.True(t, utf8.ValidString(*got))
	require.NotContains(t, *got, "\x00")
	require.Contains(t, *got, "okbad")
	require.Contains(t, *got, "end")

	// Multi-byte UTF-8 truncation respects rune boundaries and never exceeds 1024 bytes.
	multi := strings.Repeat("é", 600) // 1200 bytes (2 bytes per rune)
	trunc := sanitizeResponseExcerpt([]byte(multi), 1024)
	require.NotNil(t, trunc)
	require.True(t, utf8.ValidString(*trunc))
	require.LessOrEqual(t, len(*trunc), 1024)
	require.Equal(t, 1024, len(*trunc))

	// Odd boundary inside 2-byte rune trims back to clean rune boundary.
	odd := "a" + strings.Repeat("é", 600) // 1 + 1200 bytes -> byte 1024 is mid-rune
	truncOdd := sanitizeResponseExcerpt([]byte(odd), 1024)
	require.NotNil(t, truncOdd)
	require.True(t, utf8.ValidString(*truncOdd))
	require.Equal(t, 1023, len(*truncOdd))
}

func TestNewWebhookHTTPClientEnforcesSSRFAndNoRedirects(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	client := NewWebhookHTTPClient()
	for _, blocked := range []string{"http://10.255.255.1/webhooks", "http://169.254.169.254/latest/meta-data"} {
		resp, err := client.Get(blocked)
		if resp != nil {
			_ = resp.Body.Close()
		}
		require.True(t, errors.Is(err, httpx.ErrBlockedAddress), "GET %s: got %v, want ErrBlockedAddress", blocked, err)
	}

	resp, err := client.Get(redirector.URL)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusFound, resp.StatusCode)
	require.Equal(t, int32(0), hits.Load(), "redirect target must never be hit")

	resp, err = client.Get(target.URL)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, int32(1), hits.Load())
}

func TestWebhookJobArgsAndTimeouts(t *testing.T) {
	require.Equal(t, DefaultTimeout, Timeout(jobargs.KindWebhookDispatch))
	require.Equal(t, DefaultTimeout, Timeout(jobargs.KindWebhookDeliver))
	require.Equal(t, 90*retention.Day, retention.WebhookDeliveries)

	dispatchOpts := (jobargs.WebhookDispatchArgs{MerchantID: uuid.New()}).InsertOpts()
	require.Equal(t, jobargs.Queue, dispatchOpts.Queue)
	require.True(t, dispatchOpts.UniqueOpts.ByArgs)
	require.Contains(t, dispatchOpts.UniqueOpts.ByState, rivertype.JobStateAvailable)
	require.Contains(t, dispatchOpts.UniqueOpts.ByState, rivertype.JobStatePending)
	require.Contains(t, dispatchOpts.UniqueOpts.ByState, rivertype.JobStateRetryable)
	require.Contains(t, dispatchOpts.UniqueOpts.ByState, rivertype.JobStateRunning)
	require.Contains(t, dispatchOpts.UniqueOpts.ByState, rivertype.JobStateScheduled)

	deliverOpts := (jobargs.WebhookDeliverArgs{MerchantID: uuid.New(), DeliveryID: uuid.New()}).InsertOpts()
	require.Equal(t, jobargs.Queue, deliverOpts.Queue)
	require.Equal(t, 8, deliverOpts.MaxAttempts)
	require.True(t, deliverOpts.UniqueOpts.ByArgs)
	require.Equal(t, jobargs.UniqueStates, deliverOpts.UniqueOpts.ByState)
}

func TestIsFinalWebhookDeliverAttempt(t *testing.T) {
	require.False(t, isFinalWebhookDeliverAttempt(nil))
	require.False(t, isFinalWebhookDeliverAttempt(&river.Job[jobargs.WebhookDeliverArgs]{}))
	require.False(t, isFinalWebhookDeliverAttempt(&river.Job[jobargs.WebhookDeliverArgs]{
		JobRow: &rivertype.JobRow{Attempt: 0, MaxAttempts: 8},
	}))
	require.False(t, isFinalWebhookDeliverAttempt(&river.Job[jobargs.WebhookDeliverArgs]{
		JobRow: &rivertype.JobRow{Attempt: 7, MaxAttempts: 8},
	}))
	require.True(t, isFinalWebhookDeliverAttempt(&river.Job[jobargs.WebhookDeliverArgs]{
		JobRow: &rivertype.JobRow{Attempt: 8, MaxAttempts: 8},
	}))
	require.True(t, isFinalWebhookDeliverAttempt(&river.Job[jobargs.WebhookDeliverArgs]{
		JobRow: &rivertype.JobRow{Attempt: 3, MaxAttempts: 3},
	}))
	require.True(t, isFinalWebhookDeliverAttempt(&river.Job[jobargs.WebhookDeliverArgs]{
		JobRow: &rivertype.JobRow{Attempt: 8, MaxAttempts: 0},
	}))
}
