package balance

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// GrantDrift is a grant whose remaining amount disagrees with the
// transactions naming it.
type GrantDrift struct {
	Grant    uuid.UUID `json:"grant_id"`
	Customer uuid.UUID `json:"customer_id"`
	Currency string    `json:"currency"`
	Stored   int64     `json:"remaining"`
	Logged   int64     `json:"transactions"`
}

func (d GrantDrift) String() string {
	return fmt.Sprintf("grant %s (%s, customer %s): remaining %d, transactions %d", d.Grant, d.Currency, d.Customer, d.Stored, d.Logged)
}

// WalletDrift is a customer's wallet whose balance disagrees with its
// transactions or its latest ending balance, or a customer with transactions
// and no wallet.
type WalletDrift struct {
	Customer               uuid.UUID
	Currency               string
	Stored, Logged, Ending int64
	Kept                   bool
}

func (d WalletDrift) String() string {
	if !d.Kept {
		return fmt.Sprintf("customer %s %s: transactions with no wallet (amount %d)", d.Customer, d.Currency, d.Logged)
	}
	return fmt.Sprintf("customer %s %s: wallet %d, transactions %d, ending balance %d", d.Customer, d.Currency, d.Stored, d.Logged, d.Ending)
}

// ReceivableDrift is a customer's receivable whose amount due disagrees with
// what its usage invoices leave due.
type ReceivableDrift struct {
	Customer       uuid.UUID
	Currency       string
	Stored, Billed int64
}

func (d ReceivableDrift) String() string {
	return fmt.Sprintf("customer %s %s: amount due %d, usage invoices leave %d due", d.Customer, d.Currency, d.Stored, d.Billed)
}

// Report is what balance-audit found for one merchant.
type Report struct {
	Grants      []GrantDrift      `json:"grants"`
	Wallets     []WalletDrift     `json:"wallets"`
	Receivables []ReceivableDrift `json:"receivables"`
}

// OK reports whether every grant and wallet is what its transactions say
// and every receivable what its invoices leave due.
func (r Report) OK() bool {
	return len(r.Grants) == 0 && len(r.Wallets) == 0 && len(r.Receivables) == 0
}

// Audit recomputes every grant's remaining amount and every wallet from the
// transactions, and every receivable from the usage invoices, for one
// explicitly selected merchant.
func Audit(ctx context.Context, q gen.DBTX, merchant uuid.UUID) (Report, error) {
	g := gen.New(q)
	var r Report
	grants, err := g.ListGrantDrifts(ctx, merchant)
	if err != nil {
		return r, fmt.Errorf("balance: audit grants: %w", err)
	}
	for _, l := range grants {
		r.Grants = append(r.Grants, GrantDrift{Grant: l.ID, Customer: l.CustomerID, Currency: l.Currency, Stored: l.Stored, Logged: l.Logged})
	}
	wallets, err := g.ListWalletDrifts(ctx, merchant)
	if err != nil {
		return r, fmt.Errorf("balance: audit wallets: %w", err)
	}
	for _, w := range wallets {
		r.Wallets = append(r.Wallets, WalletDrift{Customer: w.CustomerID, Currency: w.Currency, Stored: w.Stored, Logged: w.Logged, Ending: w.Ending, Kept: w.Kept})
	}
	receivables, err := g.ListReceivableDrifts(ctx, merchant)
	if err != nil {
		return r, fmt.Errorf("balance: audit receivables: %w", err)
	}
	for _, d := range receivables {
		r.Receivables = append(r.Receivables, ReceivableDrift{Customer: d.CustomerID, Currency: d.Currency, Stored: d.Stored, Billed: d.Billed})
	}
	return r, nil
}
