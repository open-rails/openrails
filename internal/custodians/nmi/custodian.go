// Package nmi provides the concrete custodian adapter for NMI's customer vault.
package nmi

import (
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
)

// Custodian is the NMI PSP-bound vault adapter.
type Custodian struct {
	custodians.StaticAdapter
}

// New constructs the NMI custodian adapter.
func New() *Custodian {
	return &Custodian{StaticAdapter: custodians.StaticAdapterFor(models.CustodianNMI)}
}

var _ custodians.Adapter = (*Custodian)(nil)
