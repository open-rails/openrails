// Package platform provides the concrete custodian adapter for the hosted
// platform card vault.
package platform

import (
	"context"

	"github.com/open-rails/openrails/internal/custodians"
	btcust "github.com/open-rails/openrails/internal/custodians/basistheory"
	"github.com/open-rails/openrails/internal/db/models"
)

// Custodian is the hosted platform vault adapter.
type Custodian struct {
	custodians.StaticAdapter
}

// New constructs the platform custodian adapter.
func New() *Custodian {
	return &Custodian{StaticAdapter: custodians.StaticAdapterFor(models.CustodianPlatform)}
}

// NewAccountUpdater implements custodians.AccountUpdaterProvider for the
// hosted platform vault, enforcing its container isolation boundary.
func (c *Custodian) NewAccountUpdater(_ context.Context, creds custodians.Credentials, methodRef string) (custodians.CardAccountUpdater, error) {
	return btcust.NewAccountUpdater(creds, methodRef)
}

var (
	_ custodians.Adapter                = (*Custodian)(nil)
	_ custodians.AccountUpdaterProvider = (*Custodian)(nil)
)
