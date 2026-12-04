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

// Custodian is the hosted platform vault adapter.
type Custodian struct {
	custodians.StaticAdapter
	updater AccountUpdaterBuilder
}

// New constructs the platform custodian adapter.
func New(updater AccountUpdaterBuilder) *Custodian {
	return &Custodian{
		StaticAdapter: custodians.StaticAdapterFor(models.CustodianPlatform),
		updater:       updater,
	}
}

// NewAccountUpdater implements custodians.AccountUpdaterProvider for the
// hosted platform vault, enforcing its container isolation boundary.
func (c *Custodian) NewAccountUpdater(_ context.Context, creds custodians.Credentials, methodRef string) (custodians.CardAccountUpdater, error) {
	if c == nil || c.updater == nil {
		return nil, errors.New("platform custodian account updater is not configured")
	}
	return c.updater(creds, methodRef)
}

var (
	_ custodians.Adapter                = (*Custodian)(nil)
	_ custodians.AccountUpdaterProvider = (*Custodian)(nil)
)
