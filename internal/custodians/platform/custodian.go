// Package platform provides the concrete custodian adapter for the hosted
// platform card vault.
package platform

import (
	"github.com/open-rails/openrails/internal/custodians"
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

var _ custodians.Adapter = (*Custodian)(nil)
