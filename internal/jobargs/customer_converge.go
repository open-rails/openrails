package jobargs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

const KindCustomerConverge = "openrails.customer_converge"

// CustomerConvergeArgs names one customer. After is the job already running
// when the mutation committed: it may have read before it, so this one reads
// again.
type CustomerConvergeArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	CustomerID uuid.UUID `json:"customer_id" river:"unique"`
	After      int64     `json:"after,omitempty" river:"unique"`
}

func (CustomerConvergeArgs) Kind() string { return KindCustomerConverge }

// InsertOpts routes customer convergence to QueueConverge at River's lowest
// priority so bulk import bursts never contend with billing workers and live
// subscription converges run ahead of customer converges.
func (CustomerConvergeArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: QueueConverge, Priority: 4, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: UniqueStates}}
}

// maxConvergeChain bounds the follow-ups behind running jobs.
const maxConvergeChain = 4

// QueueCustomerConverge commits the customer's convergence with d's
// transaction. A handle outside a transaction queues nothing: its writer has no
// commit to join. A process with no River producer (an operator tool) queues
// nothing either; the operator's converge command covers it.
func QueueCustomerConverge(ctx context.Context, d *db.DB, merchant billing.MerchantID, customer uuid.UUID) error {
	tx := d.Tx()
	if tx == nil || merchant.IsZero() || customer == uuid.Nil {
		return nil
	}
	args := CustomerConvergeArgs{MerchantID: merchant.UUID(), CustomerID: customer}
	opts := args.InsertOpts()
	for range maxConvergeChain {
		res, err := d.InsertRiverJobTx(ctx, tx, args, &opts)
		if errors.Is(err, db.ErrNoRiverProducer) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("queue customer convergence: %w", err)
		}
		if res == nil || !res.UniqueSkippedAsDuplicate || res.Job == nil || res.Job.State != rivertype.JobStateRunning {
			return nil
		}
		args.After = res.Job.ID
	}
	// Under burst concurrency for one customer, coalesce into one shortly-
	// scheduled convergence pass instead of failing the caller's transaction.
	args.After = -1
	opts.ScheduledAt = time.Now().Add(250 * time.Millisecond)
	res, err := d.InsertRiverJobTx(ctx, tx, args, &opts)
	if errors.Is(err, db.ErrNoRiverProducer) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("queue customer convergence: %w", err)
	}
	if res != nil && res.UniqueSkippedAsDuplicate && res.Job != nil && res.Job.State == rivertype.JobStateRunning {
		args.After = res.Job.ID
		_, err = d.InsertRiverJobTx(ctx, tx, args, &opts)
		if err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
			return fmt.Errorf("queue customer convergence: %w", err)
		}
	}
	return nil
}

// maxEmailSharers bounds the customers one end queues by a shared email.
const maxEmailSharers = 100

// QueueCustomerConvergeEmailSharers queues, in d's transaction, the convergence
// of the customers sharing customer's email (lowercased): one account in
// imported data, whose duplicate records each run clears.
func QueueCustomerConvergeEmailSharers(ctx context.Context, d *db.DB, merchant billing.MerchantID, customer uuid.UUID) error {
	if d.Tx() == nil || merchant.IsZero() || customer == uuid.Nil {
		return nil
	}
	sharers, err := d.Gen(ctx).ListEmailSharers(ctx, gen.ListEmailSharersParams{MerchantID: merchant.UUID(), CustomerID: customer, RowLimit: maxEmailSharers})
	if err != nil {
		return fmt.Errorf("customers sharing an email: %w", err)
	}
	for _, other := range sharers {
		if err := QueueCustomerConverge(ctx, d, merchant, other); err != nil {
			return err
		}
	}
	return nil
}
