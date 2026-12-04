package balance

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// GrantDrift is a grant whose remaining units disagree with the transactions
// naming it.
type GrantDrift struct {
	Grant    uuid.UUID `json:"grant_id"`
	Customer uuid.UUID `json:"customer_id"`
	Unit     string    `json:"unit"`
	Stored   int64     `json:"units_remaining"`
	Logged   int64     `json:"transactions"`
}

func (d GrantDrift) String() string {
	return fmt.Sprintf("grant %s (%s, customer %s): units_remaining %d, transactions %d", d.Grant, d.Unit, d.Customer, d.Stored, d.Logged)
}

// BalanceDrift is a customer's balance whose amount or owed disagrees with
// its transactions, or a customer with transactions and no balance row.
type BalanceDrift struct {
	Customer                   uuid.UUID
	Currency                   string
	StoredAmount, LoggedAmount int64
	StoredOwed, LoggedOwed     int64
	Kept                       bool
}

func (d BalanceDrift) String() string {
	if !d.Kept {
		return fmt.Sprintf("customer %s %s: transactions with no balance (amount %d, owed %d)", d.Customer, d.Currency, d.LoggedAmount, d.LoggedOwed)
	}
	return fmt.Sprintf("customer %s %s: balance %d/owed %d, transactions %d/%d", d.Customer, d.Currency, d.StoredAmount, d.StoredOwed, d.LoggedAmount, d.LoggedOwed)
}

// Report is what balance-audit found for one merchant.
type Report struct {
	Grants   []GrantDrift   `json:"grants"`
	Balances []BalanceDrift `json:"balances"`
}

// OK reports whether every grant and balance is what its transactions say.
func (r Report) OK() bool { return len(r.Grants) == 0 && len(r.Balances) == 0 }

// Audit recomputes every grant's remaining units and every balance from the
// transactions, for one explicitly selected merchant.
func Audit(ctx context.Context, q gen.DBTX, merchant uuid.UUID) (Report, error) {
	g := gen.New(q)
	var r Report
	grants, err := g.ListGrantDrifts(ctx, merchant)
	if err != nil {
		return r, fmt.Errorf("balance: audit grants: %w", err)
	}
	for _, l := range grants {
		r.Grants = append(r.Grants, GrantDrift{Grant: l.ID, Customer: l.CustomerID, Unit: l.Unit, Stored: l.Stored, Logged: l.Logged})
	}
	balances, err := g.ListBalanceDrifts(ctx, merchant)
	if err != nil {
		return r, fmt.Errorf("balance: audit balances: %w", err)
	}
	for _, b := range balances {
		r.Balances = append(r.Balances, BalanceDrift{Customer: b.CustomerID, Currency: b.Currency, StoredAmount: b.StoredAmount, LoggedAmount: b.LoggedAmount,
			StoredOwed: b.StoredOwed, LoggedOwed: b.LoggedOwed, Kept: b.Kept})
	}
	return r, nil
}
