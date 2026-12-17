package eventnotice

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

// The notices' client reaches loopback, never a private or metadata address,
// and follows no redirect.
func TestNewClientEnforcesEndpointPolicyAndNoRedirects(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(target.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	c := NewClient()
	for _, raw := range []string{"http://10.255.255.1/events", "http://169.254.169.254/latest/meta-data"} {
		resp, err := c.Get(raw)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, httpx.ErrBlockedAddress) {
			t.Errorf("GET %s: err = %v, want ErrBlockedAddress", raw, err)
		}
	}
	resp, err := c.Get(redirector.URL)
	if err != nil {
		t.Fatalf("GET redirector: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || hits.Load() != 0 {
		t.Fatalf("redirect status %d, target hit %d times: want 302 and none", resp.StatusCode, hits.Load())
	}
	resp, err = c.Get(target.URL)
	if err != nil {
		t.Fatalf("GET loopback: %v", err)
	}
	_ = resp.Body.Close()
	if hits.Load() != 1 {
		t.Fatalf("loopback target hit %d times, want 1", hits.Load())
	}
}

func TestPostInvalidConfigReturnsErrInvalidConfig(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	err := post(t.Context(), http.DefaultClient, billing.EventNoticesConfig{
		URL:     "https://example.com/events",
		Secrets: billing.NotificationsSecrets{SigningSecret: "not-a-valid-whsec"},
	}, mid, billing.MerchantEnvironmentLive, uuid.New(), 1, now)
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid signing secret: got %v, want ErrInvalidConfig", err)
	}
}
