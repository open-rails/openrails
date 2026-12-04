// Package stripe provides the concrete custodian adapter for Stripe's vault.
package stripe

import (
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
)

// Custodian is the Stripe PSP-bound vault adapter.
type Custodian struct {
	custodians.StaticAdapter
}

// New constructs the Stripe custodian adapter.
func New() *Custodian {
	return &Custodian{StaticAdapter: custodians.StaticAdapterFor(models.CustodianStripe)}
}

var _ custodians.Adapter = (*Custodian)(nil)
