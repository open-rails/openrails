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

// DetokenizingTransportBuilder constructs a DetokenizingTransport for the
// hosted platform vault using its underlying proxy implementation.
type DetokenizingTransportBuilder func(ctx context.Context, opts custodians.DetokenizingTransportOptions) (custodians.DetokenizingTransport, error)

// Deps supplies the underlying vault capability implementations wired by the
// composition root so platform never imports another concrete custodian adapter.
type Deps struct {
	Updater      AccountUpdaterBuilder
	Transport    DetokenizingTransportBuilder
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

// NewDetokenizingTransport implements custodians.DetokenizingTransportProvider
// for the hosted platform vault.
func (c *Custodian) NewDetokenizingTransport(ctx context.Context, opts custodians.DetokenizingTransportOptions) (custodians.DetokenizingTransport, error) {
	if c == nil || c.deps.Transport == nil {
		return nil, errors.New("platform custodian detokenizing transport is not configured")
	}
	return c.deps.Transport(ctx, opts)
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

func (c *Custodian) ConvertTokenIntent(ctx context.Context, creds custodians.Credentials, req custodians.ConvertTokenIntentRequest) (custodians.StoredToken, error) {
	if c == nil || c.deps.TokenCapture == nil {
		return custodians.StoredToken{}, errors.New("platform custodian token capture is not configured")
	}
	return c.deps.TokenCapture.ConvertTokenIntent(ctx, creds, req)
}

var (
	_ custodians.Adapter                       = (*Custodian)(nil)
	_ custodians.AccountUpdaterProvider        = (*Custodian)(nil)
	_ custodians.DetokenizingTransportProvider = (*Custodian)(nil)
	_ custodians.TokenCaptureAdapter           = (*Custodian)(nil)
)
