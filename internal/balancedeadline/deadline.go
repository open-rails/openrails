// Package balancedeadline schedules credit expiry and threshold crossings
// caused by running charges.
package balancedeadline

import (
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

const Kind = "openrails.balance_deadline"

type Args struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	CustomerID uuid.UUID `json:"customer_id" river:"unique"`
	Currency   string    `json:"currency" river:"unique"`
	At         time.Time `json:"at" river:"unique"`
}

func (Args) Kind() string { return Kind }

func (a Args) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", ScheduledAt: a.At, MaxAttempts: 5, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled,
	}}}
}
