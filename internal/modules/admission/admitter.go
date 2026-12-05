// Package admission checks whether a customer's request may proceed before
// the gate applies its balance and metered allowances.
package admission

import (
	"context"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/delinquency"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// Admitter checks refusals that apply to requests regardless of their cost.
type Admitter struct {
	delinquency *delinquency.Service
}

func NewAdmitter() *Admitter { return &Admitter{} }

func (a *Admitter) WithDelinquency(g *delinquency.Service) *Admitter {
	a.delinquency = g
	return a
}

// Check returns the refusal for delinquency. The gate checks spendable balance
// and metered allowances.
func (a *Admitter) Check(ctx context.Context, customer billing.CustomerID, currency string) (*billing.Refusal, error) {
	if a.delinquency != nil {
		delinquent, err := a.delinquency.IsDelinquent(ctx, customer, currency)
		if err != nil {
			return nil, err
		}
		if delinquent {
			return &billing.Refusal{DenyCode: billing.DenyDelinquentUnpaidInvoice}, nil
		}
	}
	return nil, nil
}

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
