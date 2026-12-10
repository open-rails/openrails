package nmi

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/holds"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/railresolve"
)

// NMIFactory is the only way OpenRails builds an NMI client for a PSP. The
// client is bound to the exact merchant, PSP and account, the PSP's versioned
// security key and its declared environment, so its posture key is the one
// startup verified. There is no bare-key path.
type NMIFactory struct {
	// Gateway is the loopback NMI gateway (Deps.ProviderEndpoints), or empty
	// for NMI's own endpoints.
	Gateway string
	// Postures is each merchant's write posture: a readonly merchant's
	// client writes nothing, and so does every client without Postures.
	Postures controls.Reader
	Proofs   nmiint.PostureProofs
	// Transport replaces the wire at the real endpoints (test seam or caller-owned
	// shared transport). Unlike the sandbox gateway it exempts nothing: posture is
	// verified through it. When nil, the factory lazily allocates one shared
	// *http.Transport reused across every client it builds.
	Transport http.RoundTripper
	Log       *slog.Logger

	transportOnce    sync.Once
	defaultTransport http.RoundTripper
}

func (f *NMIFactory) transport() http.RoundTripper {
	if f == nil {
		return nil
	}
	if f.Transport != nil {
		return f.Transport
	}
	f.transportOnce.Do(func() {
		f.defaultTransport = nmiint.NewTransport()
	})
	return f.defaultTransport
}

func (f *NMIFactory) gateway() string {
	if f == nil {
		return ""
	}
	return f.Gateway
}

// Settings reads the PSP's credential set: its security key, the optional
// webhook secret and the declared environment.
func (f *NMIFactory) Settings(mid billing.MerchantID, scope merchants.PSPScope) (*billing.NMIPSP, error) {
	if scope.Archived {
		return nil, fmt.Errorf("NMI PSP %s: %w: %w", scope.ID, railresolve.ErrPSPArchived, railresolve.ErrRailNotArmed)
	}
	securityKey := scope.Secret("security_key")
	if securityKey == "" && !scope.Declared {
		return nil, fmt.Errorf("merchant %s: %w", mid.String(), scope.ErrUndeclared())
	}
	if securityKey == "" {
		// A declared account never falls back to boot rails.
		return nil, holds.PSPMissing(mid.UUID(), scope.ID, scope.Key, scope.Rail, "security_key")
	}
	return &billing.NMIPSP{
		GatewayID:            scope.AccountID,
		SecurityKey:          securityKey,
		WebhookSigningSecret: scope.Secret("webhook_signing_secret"),
		Environment:          billing.Environment(scope.Environment),
	}, nil
}

// Client builds the PSP-bound client for scope.
func (f *NMIFactory) Client(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope) (*nmiint.NMIClient, error) {
	if scope.Archived {
		return nil, fmt.Errorf("NMI PSP %s: %w: %w", scope.ID, railresolve.ErrPSPArchived, railresolve.ErrRailNotArmed)
	}
	settings, err := f.Settings(mid, scope)
	if err != nil {
		return nil, err
	}
	return f.ClientFor(ctx, mid, scope, settings)
}

// ClientFor binds already-read settings to scope (callers that hold the
// credential set, such as a custodian proxy, still get the same client). The
// client is readonly when the merchant's write posture is.
func (f *NMIFactory) ClientFor(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope, settings *billing.NMIPSP) (*nmiint.NMIClient, error) {
	if scope.Archived {
		return nil, fmt.Errorf("NMI PSP %s: %w: %w", scope.ID, railresolve.ErrPSPArchived, railresolve.ErrRailNotArmed)
	}
	client, err := nmiint.NewAccountClient(f.Log, mid.UUID(), scope.ID, scope.AccountID, settings)
	if err != nil {
		return nil, fmt.Errorf("build NMI client for PSP %s: %w", scope.ID, err)
	}
	client.ReadOnly = f == nil || f.Postures == nil || f.Postures.Posture(ctx, mid.UUID()).ReadOnly()
	f.Wire(client)
	return client, nil
}

// Wire points a client at the factory's loopback gateway and transport, as
// every client the factory builds; a credential probe built elsewhere uses it.
func (f *NMIFactory) Wire(client *nmiint.NMIClient) {
	if f == nil || client == nil {
		return
	}
	client.PostureProofs = f.Proofs
	if gateway := f.gateway(); gateway != "" {
		// Loopback fake gateways only: the client refuses any mutation whose
		// destination is not a literal loopback IP.
		client.LoopbackFixture = true
		client.V5BaseURL, client.DirectPostURL, client.QueryURL = gateway, gateway, gateway
	}
	if tr := f.transport(); tr != nil {
		client.UseTransport(tr)
	}
}

// ProxyPosture is the posture identity of scope's credential forwarded by a
// custodian proxy: the same identity, environment and destination rules.
func (f *NMIFactory) ProxyPosture(mid billing.MerchantID, scope merchants.PSPScope, settings *billing.NMIPSP) (*nmiint.NMIClient, error) {
	client, err := nmiint.ProxyPostureClient(f.Log, mid.UUID(), scope.ID, scope.AccountID, settings, f.gateway())
	if err != nil {
		return nil, err
	}
	client.PostureProofs = f.Proofs
	return client, nil
}
