package jobargs

import (
	"context"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// KindPSPReads reads one PSP's due rows in billing.psp_reads.
const KindPSPReads = "openrails.psp_reads"

// PSPReadsArgs names the PSP whose due rows a job reads.
type PSPReadsArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	PSPID      uuid.UUID `json:"psp_id" river:"unique"`
	// Again follows a run that was running when a read was queued: that run
	// may have checked its queue before the read, so this one reads after it.
	Again bool `json:"again,omitzero" river:"unique"`
}

func (PSPReadsArgs) Kind() string { return KindPSPReads }

// InsertOpts: one job per PSP, so its reads keep one pace.
func (PSPReadsArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: Queue, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: UniqueStates}}
}

// WakePSPReads runs the PSP's reads job now, in the transaction q runs in: one
// asleep until a later row is due is woken; one running, which may have checked
// its queue already, is followed by another run (Again), which waits for it.
func WakePSPReads(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID) error {
	res, err := db.InsertRiverJobWith(ctx, q, PSPReadsArgs{MerchantID: merchantID, PSPID: psp}, nil)
	if err != nil || res == nil || !res.UniqueSkippedAsDuplicate || res.Job == nil {
		return err
	}
	if res.Job.State == rivertype.JobStateRunning {
		again, err := db.InsertRiverJobWith(ctx, q, PSPReadsArgs{MerchantID: merchantID, PSPID: psp, Again: true}, nil)
		if err != nil || again == nil || !again.UniqueSkippedAsDuplicate || again.Job == nil {
			return err
		}
		if s := again.Job.State; s != rivertype.JobStateScheduled && s != rivertype.JobStateRetryable {
			return nil
		}
		res = again
	}
	// Asleep until a later row is due (scheduled, retrying, or a short
	// snooze River keeps available): it runs now.
	_, err = db.RetryRiverJobWith(ctx, q, res.Job.ID)
	return err
}
