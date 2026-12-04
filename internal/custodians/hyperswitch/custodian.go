// Package hyperswitch provides the concrete custodian adapter for HyperSwitch.
package hyperswitch

import (
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
)

// Custodian is the HyperSwitch neutral vault adapter.
type Custodian struct {
	custodians.StaticAdapter
}

// New constructs the HyperSwitch custodian adapter.
func New() *Custodian {
	return &Custodian{StaticAdapter: custodians.StaticAdapterFor(models.CustodianHyperSwitch)}
}

var _ custodians.Adapter = (*Custodian)(nil)
