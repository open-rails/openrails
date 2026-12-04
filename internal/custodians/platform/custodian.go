// Package platform provides the concrete custodian adapter for the hosted
// platform card vault.
package platform

import (
	"context"
	"errors"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
)

// AccountUpdaterBuilder constructs a CardAccountUpdater for the hosted
// platform vault using its underlying card-updater implementation.
type AccountUpdaterBuilder func(creds custodians.Credentials, methodRef string) (custodians.CardAccountUpdater, error)

// ProxyChargerBuilder constructs a ProxyCharger for the hosted platform vault
// using its underlying proxy implementation.
type ProxyChargerBuilder func(ctx context.Context, opts custodians.ProxyChargerOptions) (custodians.ProxyCharger, error)

// Deps supplies the underlying vault capability implementations wired by the
// composition root so platform never imports another concrete custodian adapter.
type Deps struct {
	Updater      AccountUpdaterBuilder
	ProxyCharger ProxyChargerBuilder
	TokenCapture custodians.TokenCaptureAdapter
}

// Custodian is the hosted platform vault adapter.
type Custodian struct {
	custodians.StaticAdapter
	deps Deps
}

// New constructs the platform custodian adapter.
func New(deps Deps) *Custodian {
	return &Custodian{
		StaticAdapter: custodians.StaticAdapterFor(models.CustodianPlatform),
		deps:          deps,
	}
}

// NewAccountUpdater implements custodians.AccountUpdaterProvider for the
// hosted platform vault, enforcing its container isolation boundary.
func (c *Custodian) NewAccountUpdater(_ context.Context, creds custodians.Credentials, methodRef string) (custodians.CardAccountUpdater, error) {
	if c == nil || c.deps.Updater == nil {
		return nil, errors.New("platform custodian account updater is not configured")
	}
	return c.deps.Updater(creds, methodRef)
}

// NewProxyCharger implements custodians.ProxyChargerProvider for the hosted
// platform vault.
func (c *Custodian) NewProxyCharger(ctx context.Context, opts custodians.ProxyChargerOptions) (custodians.ProxyCharger, error) {
	if c == nil || c.deps.ProxyCharger == nil {
		return nil, errors.New("platform custodian proxy charger is not configured")
	}
	return c.deps.ProxyCharger(ctx, opts)
}

func (c *Custodian) InspectTokenIntent(ctx context.Context, creds custodians.Credentials, tokenIntentID string) (custodians.InspectedTokenIntent, error) {
	if c == nil || c.deps.TokenCapture == nil {
		return custodians.InspectedTokenIntent{}, errors.New("platform custodian token capture is not configured")
	}
	return c.deps.TokenCapture.InspectTokenIntent(ctx, creds, tokenIntentID)
}

func (c *Custodian) InspectStoredToken(ctx context.Context, creds custodians.Credentials, tokenID string) (custodians.StoredToken, error) {
	if c == nil || c.deps.TokenCapture == nil {
		return custodians.StoredToken{}, errors.New("platform custodian token capture is not configured")
	}
	return c.deps.TokenCapture.InspectStoredToken(ctx, creds, tokenID)
}

func (c *Custodian) VerifyCard(ctx context.Context, creds custodians.Credentials, target custodians.GatewayTarget, tokenIntentID, orderRef string) (string, error) {
	if c == nil || c.deps.TokenCapture == nil {
		return "", errors.New("platform custodian token capture is not configured")
	}
	return c.deps.TokenCapture.VerifyCard(ctx, creds, target, tokenIntentID, orderRef)
}

func (c *Custodian) ConvertTokenIntent(ctx context.Context, creds custodians.Credentials, req custodians.ConvertTokenIntentRequest) (custodians.StoredToken, error) {
	if c == nil || c.deps.TokenCapture == nil {
		return custodians.StoredToken{}, errors.New("platform custodian token capture is not configured")
	}
	return c.deps.TokenCapture.ConvertTokenIntent(ctx, creds, req)
}

var (
	_ custodians.Adapter                = (*Custodian)(nil)
	_ custodians.AccountUpdaterProvider = (*Custodian)(nil)
	_ custodians.ProxyChargerProvider   = (*Custodian)(nil)
	_ custodians.TokenCaptureAdapter    = (*Custodian)(nil)
)
