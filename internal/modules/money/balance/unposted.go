package balance

import (
	"context"
	"fmt"
	"math"
	"math/bits"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// Unposted is what the balance has not taken of a customer's balance: its
// pending usage, and what its running charges accrued since their last
// posting, a stopped one up to its stop.
type Unposted struct{ Pending, Accrued int64 }

// PendingReader prices a customer's usage no posting took: the money
// service, bound to a transaction as its db.UsageLedger.
type PendingReader interface {
	PendingUsage(ctx context.Context, q *gen.Queries, merchant, customer uuid.UUID, currency string) (int64, error)
}

// ReadUnposted reads a customer's unposted amounts in a currency as of asOf,
// its pending usage through usage; a posting through an instant prices the
// accrual as of it (accruedAsOf).
func ReadUnposted(ctx context.Context, q *gen.Queries, usage PendingReader, merchant, customer uuid.UUID, currency string, asOf time.Time, accruedAsOf *time.Time) (Unposted, error) {
	if usage == nil {
		return Unposted{}, fmt.Errorf("balance: no usage ledger is bound to read pending usage")
	}
	pending, err := usage.PendingUsage(ctx, q, merchant, customer, currency)
	if err != nil {
		return Unposted{}, fmt.Errorf("balance: pending usage: %w", err)
	}
	at := asOf
	if accruedAsOf != nil {
		at = *accruedAsOf
	}
	accrued, err := Accrued(ctx, q, merchant, currency, []uuid.UUID{customer}, at)
	if err != nil {
		return Unposted{}, err
	}
	return Unposted{Pending: pending, Accrued: accrued[customer]}, nil
}

// Accrued is what each customer's running charges in a currency accrued
// since their last posting as of asOf, a stopped one up to its stop.
func Accrued(ctx context.Context, q *gen.Queries, merchant uuid.UUID, currency string, customers []uuid.UUID, asOf time.Time) (map[uuid.UUID]int64, error) {
	rows, err := q.ListAccruingRunningCharges(ctx, gen.ListAccruingRunningChargesParams{MerchantID: merchant, CustomerIds: customers, Currency: currency})
	if err != nil {
		return nil, fmt.Errorf("balance: running charges: %w", err)
	}
	out := make(map[uuid.UUID]int64, len(customers))
	for _, rc := range rows {
		through := asOf
		if rc.StoppedAt != nil && rc.StoppedAt.Before(through) {
			through = *rc.StoppedAt
		}
		total, err := RunningChargeTotal(rc.RatePerHour, rc.StartedAt, through)
		if err != nil {
			return nil, err
		}
		out[rc.CustomerID] += max(total-rc.PostedAmount, 0)
	}
	return out, nil
}

// RunningChargeTotal is what a charge at ratePerHour has charged by at: the
// rate times the whole seconds since startedAt (never negative), over 3600,
// rounded half up.
func RunningChargeTotal(ratePerHour int64, startedAt, at time.Time) (int64, error) {
	if ratePerHour < 0 {
		return 0, fmt.Errorf("running charge: rate is negative")
	}
	var seconds int64
	if micros := at.UnixMicro() - startedAt.UnixMicro(); micros > 0 {
		seconds = micros / 1_000_000
	}
	hi, lo := bits.Mul64(uint64(ratePerHour), uint64(seconds)) // #nosec G115 -- both are nonnegative
	lo, carry := bits.Add64(lo, 1800, 0)
	hi += carry
	if hi >= 3600 {
		return 0, fmt.Errorf("running charge: amount overflows")
	}
	total, _ := bits.Div64(hi, lo, 3600)
	if total > math.MaxInt64 {
		return 0, fmt.Errorf("running charge: amount overflows")
	}
	return int64(total), nil
}

// WalletReader reads what a customer's wallet may spend now outside the
// gates: the money service, bound to a transaction as its db.UsageLedger.
type WalletReader interface {
	WalletAvailable(ctx context.Context, q *gen.Queries, merchant, customer uuid.UUID, currency string, now time.Time) (int64, error)
}

// Available is what a customer's wallet in currency may spend now outside
// the gates (WalletReader), through the usage ledger bound to q.
func Available(ctx context.Context, q *gen.Queries, merchant, customer uuid.UUID, currency string, now time.Time) (int64, error) {
	reader, ok := db.UsageLedgerOf(q).(WalletReader)
	if !ok {
		return 0, fmt.Errorf("balance: no usage ledger is bound to read what the wallet may spend")
	}
	return reader.WalletAvailable(ctx, q, merchant, customer, currency, now)
}

// Ledger is the usage ledger bound to q's transaction, nil outside one.
func Ledger(q *gen.Queries) PendingReader {
	if l := db.UsageLedgerOf(q); l != nil {
		return l
	}
	return nil
}
