// Package admission reads what a view's balance line admits.
package admission

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// Balance gives a view's available funds, remaining credit line and the
// corresponding refusal code if a request cannot afford its estimated cost.
func Balance(c ledger.AdmissionCapacity) (available, creditLine int64, deny billing.DenyCode) {
	creditLine = c.CreditLine()
	available = c.Standing() - creditLine - c.Pending
	deny = billing.DenyInsufficientBalance
	if creditLine > 0 {
		deny = billing.DenyInsufficientCredit
	} else if available <= 0 && c.OutstandingOwed > 0 {
		deny = billing.DenyOutstandingCapReached
	}
	return available, creditLine, deny
}
