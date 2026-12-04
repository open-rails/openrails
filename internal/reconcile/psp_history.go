package reconcile

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/rails"
)

// A PSP's transaction history is read once, after its import's subscriptions
// are read (psp_reads): back from the read's start, a window at a time, on
// the PSP's history marks, until the provider's history ends. Each
// transaction is placed by the rail's attachment rule and recorded through
// the same writers a subscription read uses. Its reads are the bootstrap's,
// yielding to live ones. Transactions changed after the read began are the
// daily read's.

// KindPSPHistory reads one PSP's transaction history back.
const KindPSPHistory = "openrails.psp_history"

// PSPHistoryArgs names the PSP whose history a job reads.
type PSPHistoryArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	PSPID      uuid.UUID `json:"psp_id" river:"unique"`
}

func (PSPHistoryArgs) Kind() string { return KindPSPHistory }

// InsertOpts: one job per PSP.
func (PSPHistoryArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
		rivertype.JobStateRetryable, rivertype.JobStateScheduled}}}
}

// queuePSPHistory queues the PSP's history read, in d's transaction.
func queuePSPHistory(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID) error {
	return d.QueueRiverJobNowTx(ctx, d.Tx(), PSPHistoryArgs{MerchantID: merchantID, PSPID: psp}, nil)
}

// ReadHistory reads the PSP's next windows of history back and records them.
// It answers when to read again: zero once its history is read, or its rail
// has no history read.
func (v *Verifier) ReadHistory(ctx context.Context, mid billing.MerchantID, psp uuid.UUID) (time.Duration, error) {
	v.init()
	var wait time.Duration
	err := v.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		now := v.Clock.Now()
		armed, provider, arming := v.Builder.ArmPSP(ctx, mid, psp)
		switch {
		case arming == PSPArmingUnavailable:
			return fmt.Errorf("psp history %s: %w", psp, ErrPSPConfigUnavailable)
		case arming != PSPArmed:
			wait = time.Hour
			return nil
		}
		hp, ok := rails.As[HistoryProvider](v.Builder.Rails, models.Rail(provider))
		if !ok {
			return nil
		}
		var err error
		wait, err = hp.StepHistory(ctx, HistoryStepRequest{
			Armed:      armed,
			DB:         v.DB,
			Lifecycle:  v.lifecycle(),
			MerchantID: mid.UUID(),
			PSPID:      psp,
			Now:        now,
		})
		return err
	})
	if until, ok := BackoffUntil(err); ok {
		// The provider's pacing holds the account: read again once it may.
		return max(time.Until(until), time.Second), nil
	}
	return wait, err
}

// historyMark reads one of the PSP's history marks.
func historyMark(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, domain string) (time.Time, bool, error) {
	at, err := q.GetPSPHistoryMark(ctx, gen.GetPSPHistoryMarkParams{MerchantID: merchantID, PspID: psp, EventDomain: domain})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	return at.UTC(), err == nil, err
}
