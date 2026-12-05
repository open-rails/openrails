package solana

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/open-rails/openrails/internal/shared/httpx"
)

func TestRPCHTTPTransportAndClientSSRFHardening(t *testing.T) {
	tr := newRPCHTTPTransport(rpcEndpointPolicy("mainnet", false))
	if tr.Proxy != nil {
		t.Fatal("RPC transport must not use ProxyFromEnvironment")
	}

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"ok"}`))
	}))
	t.Cleanup(target.Close)

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	// Live mainnet rpc_url policy blocks loopback and private/metadata IPs.
	liveClient := newEndpointClient(newSecretEndpoint("rpc_url", target.URL+"/secret", 0), rpcEndpointPolicy("mainnet", false))
	if _, err := liveClient.GetSlot(t.Context(), ""); !errors.Is(err, httpx.ErrBlockedAddress) {
		t.Fatalf("mainnet rpc_url dialing loopback: err = %v, want ErrBlockedAddress", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("mainnet rpc_url reached loopback server %d times", targetHits.Load())
	}

	// Non-live devnet rpc_url allows loopback, blocks private/metadata IPs, and
	// refuses redirects instead of following them to another host.
	devnetMeta := newEndpointClient(newSecretEndpoint("rpc_url", "http://169.254.169.254/rpc", 0), rpcEndpointPolicy("devnet", false))
	if _, err := devnetMeta.GetSlot(t.Context(), ""); !errors.Is(err, httpx.ErrBlockedAddress) {
		t.Fatalf("devnet rpc_url dialing metadata IP: err = %v, want ErrBlockedAddress", err)
	}

	devnetRedirect := newEndpointClient(newSecretEndpoint("rpc_url", redirector.URL+"/rpc", 0), rpcEndpointPolicy("devnet", false))
	if _, err := devnetRedirect.GetSlot(t.Context(), ""); err == nil {
		t.Fatal("expected error on 302 redirect response from RPC endpoint")
	}
	if targetHits.Load() != 0 {
		t.Fatalf("RPC client followed a redirect (%d hits on target)", targetHits.Load())
	}
}
