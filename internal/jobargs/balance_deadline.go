package jobargs

import (
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
)

const KindBalanceDeadline = "openrails.balance_deadline"

// BalanceDeadlineArgs schedules credit expiry and threshold crossings caused by
// running charges.
type BalanceDeadlineArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	CustomerID uuid.UUID `json:"customer_id" river:"unique"`
	Currency   string    `json:"currency" river:"unique"`
	At         time.Time `json:"at" river:"unique"`
}

func (BalanceDeadlineArgs) Kind() string { return KindBalanceDeadline }

func (a BalanceDeadlineArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       Queue,
		ScheduledAt: a.At,
		MaxAttempts: 5,
		UniqueOpts:  river.UniqueOpts{ByArgs: true, ByState: UniqueStates},
	}
}
