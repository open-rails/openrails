package eventnotice

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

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

	// Under the strict production EndpointPolicy, loopback and private/metadata
	// addresses are refused at the dialer.
	strict := NewClient()
	for _, raw := range []string{target.URL, "http://10.255.255.1/events", "http://169.254.169.254/latest/meta-data"} {
		resp, err := strict.Get(raw)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, httpx.ErrBlockedAddress) {
			t.Errorf("strict client GET %s: err = %v, want ErrBlockedAddress", raw, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("strict client unexpectedly reached loopback server %d times", hits.Load())
	}

	// With test loopback opt-in, loopback is reachable, private/metadata IPs
	// stay blocked, and redirects are never followed.
	prev := config.EndpointPolicy
	config.EndpointPolicy = httpx.Policy{Allow: func(ip net.IP) bool { return ip.IsLoopback() }}
	t.Cleanup(func() { config.EndpointPolicy = prev })

	c := NewClient()
	resp, err := c.Get(redirector.URL)
	if err != nil {
		t.Fatalf("GET redirector: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("redirect status = %d, want 302", resp.StatusCode)
	}
	if hits.Load() != 0 {
		t.Fatalf("NewClient followed a redirect (%d hits on target)", hits.Load())
	}

	resp, err = c.Get("http://169.254.169.254/latest/meta-data")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, httpx.ErrBlockedAddress) {
		t.Fatalf("metadata IP with loopback opt-in: err = %v, want ErrBlockedAddress", err)
	}
}
