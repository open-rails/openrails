package jobargs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

const (
	// KindDisputeMonitor evaluates one PSP's monitoring programs: after a
	// chargeback or a fraud warning, and after a sale while one of its
	// incidents is open.
	KindDisputeMonitor = "openrails.dispute_monitor"
	// KindDisputeResponse is the River kind for chargeback and fraud-warning
	// protection.
	KindDisputeResponse = "openrails.dispute_response"
	// DisputeThreshold prefixes the disputes subject of a PSP's ratio at a
	// program's warning or excessive level in a month.
	DisputeThreshold = "threshold:"
	// DisputeWakeChannel receives the schema when a condition holding payment
	// protection changes.
	DisputeWakeChannel = "openrails_dispute_responses"
)

// DisputeMonitorArgs names one PSP. After is the job already running when the
// write committed: it may have read before it, so this one reads again.
type DisputeMonitorArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	PSPID      uuid.UUID `json:"psp_id" river:"unique"`
	After      int64     `json:"after,omitempty" river:"unique"`
}

func (DisputeMonitorArgs) Kind() string { return KindDisputeMonitor }

// InsertOpts coalesce a batch of writes on one PSP into one evaluation.
func (DisputeMonitorArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: Queue, Priority: 3, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: UniqueStates}}
}

// DisputeResponseArgs names one case: a chargeback or a fraud warning. After is
// the job already running when it was queued: it may have read before the
// change that queued this one.
type DisputeResponseArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	ID         uuid.UUID `json:"id" river:"unique"`
	After      int64     `json:"after,omitempty" river:"unique"`
}

func (DisputeResponseArgs) Kind() string { return KindDisputeResponse }

// InsertOpts keep one protection job per case waiting.
func (DisputeResponseArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: Queue, Priority: 2, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: UniqueStates}}
}

// QueueDisputeMonitor commits the PSP's evaluation with d's transaction. A
// handle outside a transaction, or a process with no River producer, queues
// none.
func QueueDisputeMonitor(ctx context.Context, d *db.DB, merchant, psp uuid.UUID) error {
	tx := d.Tx()
	if tx == nil || merchant == uuid.Nil || psp == uuid.Nil {
		return nil
	}
	args := DisputeMonitorArgs{MerchantID: merchant, PSPID: psp}
	opts := args.InsertOpts()
	for range 4 {
		res, err := d.InsertRiverJobTx(ctx, tx, args, &opts)
		if errors.Is(err, db.ErrNoRiverProducer) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("queue dispute monitor: %w", err)
		}
		if res == nil || !res.UniqueSkippedAsDuplicate || res.Job == nil || res.Job.State != rivertype.JobStateRunning {
			return nil
		}
		args.After = res.Job.ID
	}
	return fmt.Errorf("queue dispute monitor: jobs already running for PSP %s", psp)
}

// QueueDisputeMonitorIfFlagged queues the PSP's evaluation when one of its
// threshold incidents is open for the month the sale settled in: the sale may
// resolve it. An ended month's incident is settled already.
func QueueDisputeMonitorIfFlagged(ctx context.Context, d *db.DB, merchant, psp uuid.UUID, settled time.Time) error {
	if d.Tx() == nil || merchant == uuid.Nil || psp == uuid.Nil {
		return nil
	}
	open, err := d.Gen(ctx).PSPHasOpenThresholdIncident(ctx, gen.PSPHasOpenThresholdIncidentParams{MerchantID: merchant, PspID: psp, Month: settled.UTC().Format("2006-01")})
	if err != nil || !open {
		return err
	}
	return QueueDisputeMonitor(ctx, d, merchant, psp)
}

// QueueDisputeProtection commits the case's protection job with d's
// transaction.
func QueueDisputeProtection(ctx context.Context, d *db.DB, merchant, id uuid.UUID) error {
	tx := d.Tx()
	if tx == nil {
		return errors.New("payment protection is queued with the record that triggers it")
	}
	args := DisputeResponseArgs{MerchantID: merchant, ID: id}
	opts := args.InsertOpts()
	for range 4 {
		res, err := d.InsertRiverJobTx(ctx, tx, args, &opts)
		if errors.Is(err, db.ErrNoRiverProducer) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("queue payment protection: %w", err)
		}
		if res == nil || !res.UniqueSkippedAsDuplicate || res.Job == nil || res.Job.State != rivertype.JobStateRunning {
			return nil
		}
		args.After = res.Job.ID
	}
	return fmt.Errorf("queue payment protection: jobs already running for case %s", id)
}

// WakeDisputeResponses tells the payment protection worker to queue held steps
// after q commits.
func WakeDisputeResponses(ctx context.Context, q *gen.Queries) error {
	return q.Notify(ctx, gen.NotifyParams{Channel: DisputeWakeChannel, Payload: db.SchemaOf(q)})
}
