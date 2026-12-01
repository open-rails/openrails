// Package admission checks whether a customer's request may proceed before
// the gate applies its balance and metered resource limits.
package admission

import (
	"context"

	"github.com/open-rails/openrails/billing"
	identity "github.com/open-rails/openrails/internal/billingidentity"
	"github.com/open-rails/openrails/internal/modules/delinquency"
	"github.com/open-rails/openrails/internal/modules/money"
)

// Admitter checks refusals that apply to requests regardless of their cost.
type Admitter struct {
	delinquency  *delinquency.Service
	failedCutoff FailedUsageCutoff
}

func NewAdmitter() *Admitter { return &Admitter{} }

func (a *Admitter) WithDelinquency(g *delinquency.Service) *Admitter {
	a.delinquency = g
	return a
}

// FailedUsageCutoff answers whether a delegated invoker has reached its cutoff.
type FailedUsageCutoff interface {
	CutoffReached(ctx context.Context, customer identity.CustomerID, invoker, currency string) (bool, error)
}

func (a *Admitter) WithFailedUsageCutoff(c FailedUsageCutoff) *Admitter {
	a.failedCutoff = c
	return a
}

// Check returns the refusal for failed-usage cutoffs, delinquency or a
// delegated invoker. The gate checks spendable balance and metered limits.
func (a *Admitter) Check(ctx context.Context, customer identity.CustomerID, invoker string, invokerType billing.InvokerType, currency string) (*billing.Refusal, error) {
	delegated := !identity.IsCustomerInvoker(string(invokerType))
	if a.failedCutoff != nil && delegated && invoker != "" {
		reached, err := a.failedCutoff.CutoffReached(ctx, customer, invoker, currency)
		if err != nil {
			return nil, err
		}
		if reached {
			return &billing.Refusal{DenyCode: billing.DenyFailureRateLimited}, nil
		}
	}
	if a.delinquency != nil {
		delinquent, err := a.delinquency.IsDelinquent(ctx, customer, currency)
		if err != nil {
			return nil, err
		}
		if delinquent {
			return &billing.Refusal{DenyCode: billing.DenyDelinquentUnpaidInvoice}, nil
		}
	}
	if delegated {
		return &billing.Refusal{DenyCode: billing.DenyDelegatedSpendNotAllowed}, nil
	}
	return nil, nil
}

// Balance gives a view's available funds, remaining credit line and the
// corresponding refusal code if a request cannot afford its estimated cost.
func Balance(c money.AdmissionCapacity) (available, creditLine int64, deny billing.DenyCode) {
	available = c.Balance - c.Unposted()
	deny = billing.DenyInsufficientBalance
	if c.BillingMode == money.BillingModeArrears {
		creditLine = max(c.CreditLimit-c.OutstandingOwed, 0)
	} else {
		available -= c.OutstandingOwed
	}
	if creditLine > 0 {
		deny = billing.DenyInsufficientCredit
	} else if available <= 0 && c.OutstandingOwed > 0 {
		deny = billing.DenyOutstandingCapReached
	}
	return available, creditLine, deny
}
