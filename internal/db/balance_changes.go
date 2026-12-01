package db

import (
	"cmp"
	"context"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// BalanceChange records what may have moved a customer's spendable balance.
type BalanceChange struct {
	MerchantID, CustomerID uuid.UUID
	Currency               string
	Funded, RearmLow       bool
	Expired                bool
}

type balanceActionLedger interface {
	ApplyBalanceAction(ctx context.Context, q *gen.Queries, change BalanceChange) error
}

type balanceKey struct {
	merchant, customer uuid.UUID
	currency           string
}

type balanceChanges map[balanceKey]BalanceChange

// MarkBalanceChanged checks the final balance once, after its transaction's writes.
func MarkBalanceChanged(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string, funded, rearmLow bool) error {
	return RecordBalanceChange(ctx, q, BalanceChange{MerchantID: merchantID, CustomerID: customerID, Currency: currency, Funded: funded, RearmLow: rearmLow})
}

func RecordBalanceChange(ctx context.Context, q *gen.Queries, change BalanceChange) error {
	action, ok := UsageLedgerOf(q).(balanceActionLedger)
	if !ok {
		return nil
	}
	if changes, ok := CommitWork(q, StageBalanceActions, func() balanceChanges { return make(balanceChanges) }); ok {
		changes.add(change)
		return nil
	}
	return action.ApplyBalanceAction(ctx, q, change)
}

func (b balanceChanges) add(change BalanceChange) {
	k := balanceKey{change.MerchantID, change.CustomerID, change.Currency}
	prior := b[k]
	change.Funded = change.Funded || prior.Funded
	change.RearmLow = change.RearmLow || prior.RearmLow
	change.Expired = change.Expired || prior.Expired
	b[k] = change
}

func (b balanceChanges) Pending() bool { return len(b) != 0 }

func (b balanceChanges) Merge(other CommitStage) {
	for _, change := range other.(balanceChanges) {
		b.add(change)
	}
}

func (b balanceChanges) Settle(ctx context.Context, tx pgx.Tx) error {
	q := gen.New(tx)
	changes := make([]BalanceChange, 0, len(b))
	for _, change := range b {
		changes = append(changes, change)
	}
	slices.SortFunc(changes, func(a, b BalanceChange) int {
		if order := slices.Compare(a.MerchantID[:], b.MerchantID[:]); order != 0 {
			return order
		}
		if order := slices.Compare(a.CustomerID[:], b.CustomerID[:]); order != 0 {
			return order
		}
		return cmp.Compare(a.Currency, b.Currency)
	})
	action := UsageLedgerOf(q).(balanceActionLedger)
	for _, change := range changes {
		if err := action.ApplyBalanceAction(merchant.WithID(ctx, billing.MerchantID(change.MerchantID)), q, change); err != nil {
			return err
		}
	}
	clear(b)
	return nil
}
