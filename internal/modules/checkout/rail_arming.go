package checkout

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/integrations/hyperswitch"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
	hscharge "github.com/open-rails/openrails/internal/modules/payments/hsproxy"
	"github.com/open-rails/openrails/internal/modules/payments/nmiproxy"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/railresolve"
)

var errLiveCustodyTestWire = errors.New("live custody cannot use a test wire")

// custodianTransportFor looks up the optional test transport for a custodian kind.
func custodianTransportFor(transports custodians.Transports, kind string) http.RoundTripper {
	return transports.TransportFor(kind)
}

// resolveCustodianTransport resolves the optional transport for custody and
// enforces the live-vs-test-wire guard: a test wire may never carry live custody.
func resolveCustodianTransport(transports custodians.Transports, custody *config.ResolvedCustodian) (http.RoundTripper, error) {
	if custody == nil {
		return nil, nil
	}
	transport := custodianTransportFor(transports, custody.Custodian)
	if transport != nil && custody.Environment != config.ClassTest {
		return nil, errLiveCustodyTestWire
	}
	return transport, nil
}

// nmiFactoryOrDefault returns the shared PSP-scoped NMI factory, or constructs
// a posture-backed default when none was wired.
func nmiFactoryOrDefault(factory *railresolve.NMIFactory, d *db.DB, log *slog.Logger) *railresolve.NMIFactory {
	if factory != nil {
		return factory
	}
	return &railresolve.NMIFactory{Postures: controls.View{DB: d}, Log: log}
}

// armBasisTheoryClient constructs a posture-guarded Basis Theory client for
// custody after enforcing the live-vs-test-wire guard.
func armBasisTheoryClient(ctx context.Context, d *db.DB, transports custodians.Transports, mid billing.MerchantID, custody *config.ResolvedCustodian) (*basistheory.Client, error) {
	transport, err := resolveCustodianTransport(transports, custody)
	if err != nil {
		return nil, err
	}
	return railresolve.BasisTheoryClient(ctx, controls.View{DB: d}, mid, basistheory.Config{
		APIKey:        custody.APIKey,
		BaseURL:       custody.APIBaseURL,
		WebhookKeyURL: custody.WebhookKeyURL,
		Transport:     transport,
	})
}

// armBasisTheoryNMIProxy builds an NMI proxy charger over bt using the
// resolved gateway posture and security key.
func armBasisTheoryNMIProxy(log *slog.Logger, bt *basistheory.Client, posture *nmi.NMIClient, securityKey string) *nmiproxy.Charger {
	if securityKey == "" && posture != nil {
		securityKey = posture.SecurityKey
	}
	return nmiproxy.New(log, bt, nmiproxy.GatewayConfig{
		SecurityKey:   securityKey,
		DirectPostURL: posture.DirectPostURL,
		Posture:       posture,
	})
}

func hyperSwitchConfigured(cfg *billing.Config) bool {
	return cfg != nil && cfg.HyperSwitch != (billing.HyperSwitchConfig{})
}

// armHyperSwitchCharger freezes custodian's binding, verifies it against
// accepted when provided, constructs the posture-guarded HyperSwitch client,
// and returns the bound charger targeting gateway.
func armHyperSwitchCharger(
	ctx context.Context,
	reg *custodians.Registry,
	cfg *billing.Config,
	d *db.DB,
	mid billing.MerchantID,
	custodian merchants.CustodianScope,
	gateway *nmi.NMIClient,
	accepted *custodians.FrozenBinding,
) (*hscharge.Charger, custodians.FrozenBinding, error) {
	if !hyperSwitchConfigured(cfg) || gateway == nil {
		return nil, custodians.FrozenBinding{}, errors.New("HyperSwitch custody is not armed")
	}
	binding, err := payments.FreezeCustodianBindingFromScope(reg, custodian, cfg.HyperSwitch.APIBaseURL)
	if err != nil {
		if accepted != nil {
			return nil, custodians.FrozenBinding{}, payments.ErrInstrumentChanged
		}
		return nil, custodians.FrozenBinding{}, err
	}
	if accepted != nil && !custodians.BindingEqual(binding, *accepted) {
		return nil, custodians.FrozenBinding{}, payments.ErrInstrumentChanged
	}
	client, err := railresolve.HyperSwitchClient(ctx, cfg, controls.View{DB: d}, mid, custodian)
	if err != nil {
		return nil, custodians.FrozenBinding{}, err
	}
	return &hscharge.Charger{
		Client:      client,
		Destination: gateway.DirectPostURL,
		SecurityKey: hyperswitch.Secret(gateway.SecurityKey),
		Posture:     gateway,
	}, binding, nil
}

// requireStripeEngineService resolves the Stripe engine service for an
// operation's accepted merchant and PSP, failing closed when the resolver or
// account is absent.
func requireStripeEngineService(
	ctx context.Context,
	resolver intents.StripeEngineServiceResolver,
	merchantID uuid.UUID,
	pspID *uuid.UUID,
	missingResolverMsg, missingAccountMsg string,
) (*subscriptions.StripeService, error) {
	if resolver == nil {
		return nil, errors.New(missingResolverMsg)
	}
	service, armed, err := resolver.ResolveStripeEngineService(ctx, merchantID, pspID)
	if err != nil {
		return nil, err
	}
	if !armed || service == nil {
		return nil, errors.New(missingAccountMsg)
	}
	return service, nil
}
