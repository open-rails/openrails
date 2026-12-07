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
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/rails"
)

// Once a day each armed PSP on a rail with a TransactionsProvider has its new
// transactions read forward from its transactions mark and placed and recorded
// as the history read places them: money facts are recorded, a renewal charge
// renews its live subscription, and anything that would end access is decided
// as a read decides it, through the cancel gate. The reads are paced and write
// nothing to the provider. A PSP never read starts its mark at its first read.
// The read then walks the PSP's live roster, once a day (walkRosterDaily).

// KindPSPTransactions reads one PSP's new transactions; with no PSP it is the
// daily pass that queues every armed TransactionsProvider PSP's read.
const KindPSPTransactions = "openrails.psp_transactions"

// PSPTransactionsInterval is the daily read's cadence.
const PSPTransactionsInterval = 24 * time.Hour

// TransactionsOverlap re-reads the end of the last window: providers may index
// a transaction some time after it happens, and recording is idempotent.
const TransactionsOverlap = time.Hour

// PSPTransactionsArgs names one PSP; none is the daily pass. From and To,
// when set, are a window a person asked to read again (ReadTransactionsWindow).
type PSPTransactionsArgs struct {
	MerchantID uuid.UUID `json:"merchant_id,omitzero"`
	PSPID      uuid.UUID `json:"psp_id,omitzero"`
	From       time.Time `json:"from,omitzero"`
	To         time.Time `json:"to,omitzero"`
}

func (PSPTransactionsArgs) Kind() string { return KindPSPTransactions }

// InsertOpts: one read of a PSP at a time.
func (PSPTransactionsArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
		rivertype.JobStateRetryable, rivertype.JobStateScheduled}}}
}

// QueuePSPTransactions queues the read of each of the merchant's PSPs, in
// d's transaction.
func QueuePSPTransactions(ctx context.Context, d *db.DB, merchantID uuid.UUID, psps []uuid.UUID) error {
	for _, psp := range psps {
		if _, err := d.InsertRiverJob(ctx, PSPTransactionsArgs{MerchantID: merchantID, PSPID: psp}, nil); err != nil {
			return err
		}
	}
	return nil
}

// ReadNewTransactions reads the PSP's transactions changed since its mark
// and records them; the mark moves to the read's start only once all is
// recorded. A PSP that cannot be read waits for the next day's pass.
func (v *Verifier) ReadNewTransactions(ctx context.Context, mid billing.MerchantID, psp uuid.UUID) error {
	v.init()
	return v.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		now := v.Clock.Now().Truncate(time.Second)
		armed, provider, arming := v.Builder.ArmPSP(ctx, mid, psp)
		switch {
		case arming == PSPArmingUnavailable:
			return fmt.Errorf("psp transactions %s: %w", psp, ErrPSPConfigUnavailable)
		case arming != PSPArmed:
			return nil
		}
		tp, ok := rails.As[TransactionsProvider](v.Builder.Rails, models.Rail(provider))
		if !ok {
			return nil
		}
		if err := tp.ReadNewTransactions(ctx, TransactionsReadRequest{
			Armed:      armed,
			DB:         v.DB,
			Lifecycle:  v.lifecycle(),
			MerchantID: mid.UUID(),
			PSPID:      psp,
			Now:        now,
		}); err != nil {
			if isCredentialsRefused(err) {
				recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, err)
			}
			return err
		}
		// Once a day its live roster is walked for schedules the book lacks.
		if err := v.walkRosterDaily(ctx, armed, provider, mid, psp, now); err != nil {
			v.Log.WarnContext(ctx, "psp transactions: the roster walk failed; the next daily read walks it", "psp_id", psp, logx.Err(err))
		}
		return nil
	})
}

// TransactionsMarkOf is the instant through which the PSP's new transactions
// are read; marked is false before its first read.
func TransactionsMarkOf(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID) (time.Time, bool, error) {
	row, err := q.GetPSPTransactionsMark(ctx, gen.GetPSPTransactionsMarkParams{MerchantID: merchantID, PspID: psp})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	return row.WatermarkAt.UTC(), err == nil, err
}

// MaxReadWindow bounds a window a person asks to read again.
const MaxReadWindow = 92 * 24 * time.Hour

// ReadTransactionsWindow reads the PSP's transactions changed in [from, to)
// again and records them, as the daily read records its own; recording is
// idempotent and the daily read's mark does not move.
func (v *Verifier) ReadTransactionsWindow(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, from, to time.Time) error {
	v.init()
	return v.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		now := v.Clock.Now().Truncate(time.Second)
		armed, provider, arming := v.Builder.ArmPSP(ctx, mid, psp)
		switch {
		case arming == PSPArmingUnavailable:
			return fmt.Errorf("psp transactions %s: %w", psp, ErrPSPConfigUnavailable)
		case arming != PSPArmed:
			return nil
		}
		tp, ok := rails.As[TransactionsProvider](v.Builder.Rails, models.Rail(provider))
		if !ok {
			return nil
		}
		if now.Before(to) {
			to = now
		}
		if !from.Before(to) {
			return nil
		}
		if err := tp.ReadTransactionsWindow(ctx, TransactionsWindowRequest{
			Armed:      armed,
			DB:         v.DB,
			Lifecycle:  v.lifecycle(),
			MerchantID: mid.UUID(),
			PSPID:      psp,
			From:       from,
			To:         to,
			Now:        now,
		}); err != nil {
			if isCredentialsRefused(err) {
				recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, err)
			}
			return err
		}
		return nil
	})
}
