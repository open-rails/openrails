package reconcile

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
)

// Once a day each armed NMI PSP's new transactions are read forward from its
// transactions mark, NMI's transaction search by last change a thousand a
// page, and placed and recorded as the history read places them: money
// facts are recorded, anything that would end access is decided as a read
// decides it, through the cancel gate. The reads are paced and write nothing
// to the provider. A PSP never read starts its mark at its first read.

// KindPSPTransactions reads one PSP's new transactions; with no PSP it is the
// daily pass that queues every armed NMI PSP's.
const KindPSPTransactions = "openrails.psp_transactions"

// PSPTransactionsInterval is the daily read's cadence.
const PSPTransactionsInterval = 24 * time.Hour

// transactionsMark is the instant through which a PSP's transactions are
// read forward (psp_refresh_watermarks).
const transactionsMark = "transactions"

// transactionsOverlap re-reads the end of the last window: NMI indexes a
// transaction some time after it happens, and recording is idempotent.
const transactionsOverlap = time.Hour

// PSPTransactionsArgs names one PSP; none is the daily pass.
type PSPTransactionsArgs struct {
	MerchantID uuid.UUID `json:"merchant_id,omitzero"`
	PSPID      uuid.UUID `json:"psp_id,omitzero"`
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
		now := v.Clock.Now().UTC().Truncate(time.Second)
		armed, provider, arming := v.Builder.ArmPSP(ctx, mid, psp)
		switch {
		case arming == PSPArmingUnavailable:
			return fmt.Errorf("psp transactions %s: %w", psp, ErrPSPConfigUnavailable)
		case arming != PSPArmed || provider != ProviderNMI:
			return nil
		}
		client, _ := NMIReader(armed)
		if client == nil {
			return nil
		}
		return nmiNewTransactions(ctx, v.DB, client, mid.UUID(), psp, now)
	})
}

// nmiNewTransactions reads NMI's transactions changed in [mark - overlap,
// now) and records them.
func nmiNewTransactions(ctx context.Context, d *db.DB, client *nmi.NMIClient, merchantID, psp uuid.UUID, now time.Time) error {
	q := d.Gen(ctx)
	setMark := func(at time.Time) error {
		return q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{MerchantID: merchantID, PspID: psp, EventDomain: transactionsMark, WatermarkAt: at})
	}
	mark, marked, err := historyMark(ctx, q, merchantID, psp, transactionsMark)
	if err != nil {
		return err
	}
	if !marked {
		// Never read: what happens from now is read from now.
		return setMark(now)
	}
	from := mark.Add(-transactionsOverlap)
	filter := nmi.QueryFilter{StartDate: from.Format(nmi.QueryTimeFormat), EndDate: now.Add(-time.Second).Format(nmi.QueryTimeFormat)}
	var txns []nmi.QueryTransaction
	if err := client.PageTransactions(ctx, filter, time.Time{}, func(page []nmi.QueryTransaction) error {
		txns = append(txns, page...)
		return nil
	}); err != nil {
		return fmt.Errorf("nmi transactions [%s, %s): %w", from.Format(time.RFC3339), now.Format(time.RFC3339), err)
	}
	if err := recordNMIHistory(ctx, d, client, merchantID, psp, txns, false, now); err != nil {
		return err
	}
	d.Log.InfoContext(ctx, "psp transactions: NMI read", "psp_id", psp, "from", from, "through", now, "transactions", len(txns))
	return setMark(now)
}
