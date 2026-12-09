package custodians

import (
	"context"
	"errors"

	"github.com/open-rails/openrails/internal/db/models"
)

// PlatformAccountUpdaterBuilder constructs a CardAccountUpdater for the hosted
// platform vault using its underlying card-updater implementation.
type PlatformAccountUpdaterBuilder func(creds Credentials, methodRef string) (CardAccountUpdater, error)

// PlatformDetokenizingTransportBuilder constructs a DetokenizingTransport for
// the hosted platform vault using its underlying proxy implementation.
type PlatformDetokenizingTransportBuilder func(ctx context.Context, opts DetokenizingTransportOptions) (DetokenizingTransport, error)

// PlatformDeps supplies the underlying vault capability implementations wired
// by the composition root so the platform adapter never imports another
// concrete custodian adapter.
type PlatformDeps struct {
	Updater      PlatformAccountUpdaterBuilder
	Transport    PlatformDetokenizingTransportBuilder
	TokenCapture TokenCaptureAdapter
}

// PlatformCustodian is the hosted platform vault adapter.
type PlatformCustodian struct {
	StaticAdapter
	deps PlatformDeps
}

// NewPlatformCustodian constructs the platform custodian adapter.
func NewPlatformCustodian(deps PlatformDeps) *PlatformCustodian {
	return &PlatformCustodian{
		StaticAdapter: StaticAdapterFor(models.CustodianPlatform),
		deps:          deps,
	}
}

// NewAccountUpdater implements AccountUpdaterProvider for the hosted platform
// vault, enforcing its container isolation boundary.
func (c *PlatformCustodian) NewAccountUpdater(_ context.Context, creds Credentials, methodRef string) (CardAccountUpdater, error) {
	if c == nil || c.deps.Updater == nil {
		return nil, errors.New("platform custodian account updater is not configured")
	}
	return c.deps.Updater(creds, methodRef)
}

// NewDetokenizingTransport implements DetokenizingTransportProvider for the
// hosted platform vault.
func (c *PlatformCustodian) NewDetokenizingTransport(ctx context.Context, opts DetokenizingTransportOptions) (DetokenizingTransport, error) {
	if c == nil || c.deps.Transport == nil {
		return nil, errors.New("platform custodian detokenizing transport is not configured")
	}
	return c.deps.Transport(ctx, opts)
}

func (c *PlatformCustodian) InspectTokenIntent(ctx context.Context, creds Credentials, tokenIntentID string) (InspectedTokenIntent, error) {
	if c == nil || c.deps.TokenCapture == nil {
		return InspectedTokenIntent{}, errors.New("platform custodian token capture is not configured")
	}
	return c.deps.TokenCapture.InspectTokenIntent(ctx, creds, tokenIntentID)
}

func (c *PlatformCustodian) InspectStoredToken(ctx context.Context, creds Credentials, tokenID string) (StoredToken, error) {
	if c == nil || c.deps.TokenCapture == nil {
		return StoredToken{}, errors.New("platform custodian token capture is not configured")
	}
	return c.deps.TokenCapture.InspectStoredToken(ctx, creds, tokenID)
}

func (c *PlatformCustodian) ConvertTokenIntent(ctx context.Context, creds Credentials, req ConvertTokenIntentRequest) (StoredToken, error) {
	if c == nil || c.deps.TokenCapture == nil {
		return StoredToken{}, errors.New("platform custodian token capture is not configured")
	}
	return c.deps.TokenCapture.ConvertTokenIntent(ctx, creds, req)
}

var (
	_ Adapter                       = (*PlatformCustodian)(nil)
	_ AccountUpdaterProvider        = (*PlatformCustodian)(nil)
	_ DetokenizingTransportProvider = (*PlatformCustodian)(nil)
	_ TokenCaptureAdapter           = (*PlatformCustodian)(nil)
)
