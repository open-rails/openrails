package reconcile

import (
	"context"
	"encoding/json"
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
		if isCredentialsRefused(err) {
			recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, err)
		}
		return err
	})
	return historyReadOutcome(wait, err, v.Clock.Now())
}

func historyReadOutcome(wait time.Duration, err error, now time.Time) (time.Duration, error) {
	if isCredentialsRefused(err) {
		return 0, err
	}
	if until, ok := BackoffUntil(err); ok {
		// The provider's pacing holds the account: read again once it may.
		return max(until.Sub(now), time.Second), nil
	}
	return wait, err
}

// History marks (psp_refresh_watermarks event domains) and bounds shared by
// rail history readers.
const (
	HistoryCursor = "history"
	HistoryRows   = "history_rows"
	// HistoryQuiet is how long a provider answers nothing before its history is
	// taken to end: longer than a yearly cycle.
	HistoryQuiet = 400 * 24 * time.Hour

	// HistoryUnplaced is a provider charge the history read placed on
	// no subscription of its vault's customer: recorded as the customer's
	// payment. One on a vault no customer holds is an orphan of the vault
	// (blocks.CustomerUnlinked).
	HistoryUnplaced = "history_unplaced"
	// HistoryUnknownSchedule is a schedule the provider charged on a
	// known customer's vault that OpenRails holds no subscription of and the
	// provider's record cannot land.
	HistoryUnknownSchedule = "history_unknown_schedule"
)

// KindCCBillHistory reads a CCBill PSP's DataLink history back for what its
// subscriptions did not record.
const KindCCBillHistory = "openrails.ccbill_history"

// CCBillHistoryArgs names the PSP; one is outstanding per PSP.
type CCBillHistoryArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	PSPID      uuid.UUID `json:"psp_id" river:"unique"`
}

func (CCBillHistoryArgs) Kind() string { return KindCCBillHistory }

func (CCBillHistoryArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled}}}
}

// QueueCCBillHistory queues each PSP's history read, in d's transaction; one
// already outstanding stands.
func QueueCCBillHistory(ctx context.Context, d *db.DB, psps []uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	for _, psp := range psps {
		args := CCBillHistoryArgs{MerchantID: mid.UUID(), PSPID: psp}
		opts := args.InsertOpts()
		if _, err := d.InsertRiverJob(ctx, args, &opts); err != nil {
			return fmt.Errorf("queue the ccbill history read: %w", err)
		}
	}
	return nil
}

// PlaceTransactions places provider charges kept as orphans
// (blocks.OrphanTransaction) again once their blocking cause is released.
func (v *Verifier) PlaceTransactions(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, raw []json.RawMessage) error {
	v.init()
	return v.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		armed, provider, arming := v.Builder.ArmPSP(ctx, mid, psp)
		switch {
		case arming == PSPArmingUnavailable:
			return fmt.Errorf("place charges of %s: %w", psp, ErrPSPConfigUnavailable)
		case arming != PSPArmed:
			return fmt.Errorf("place charges of %s: the PSP is not armed", psp)
		}
		tp, ok := rails.As[TransactionPlacer](v.Builder.Rails, models.Rail(provider))
		if !ok {
			return fmt.Errorf("place charges of %s: the PSP is not armed", psp)
		}
		return tp.PlaceTransactions(ctx, PlaceTransactionsRequest{
			Armed:      armed,
			DB:         v.DB,
			Lifecycle:  v.lifecycle(),
			MerchantID: mid.UUID(),
			PSPID:      psp,
			Raw:        raw,
			Now:        v.Clock.Now().Truncate(time.Second),
		})
	})
}

// HistoryMark reads one of the PSP's history marks.
func HistoryMark(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, domain string) (time.Time, bool, error) {
	at, err := q.GetPSPHistoryMark(ctx, gen.GetPSPHistoryMarkParams{MerchantID: merchantID, PspID: psp, EventDomain: domain})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	return at.UTC(), err == nil, err
}
