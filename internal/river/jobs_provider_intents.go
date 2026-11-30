package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/intents/wake"
	"github.com/open-rails/openrails/internal/logx"
)

func workerNow(c clockwork.Clock) time.Time {
	if c != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

// ProviderOperationWorker keeps one durable River job alive until the accepted
// financial operation is terminal. River owns waking/retrying; the ledger owns
// authorization, submission fences, provider evidence, and final accounting.
type ProviderOperationWorker struct {
	WorkerDefaults[wake.Args]
	DB     *db.DB
	Config *billing.Config
	Clock  clockwork.Clock
	// Runner is the runtime's shared intent runner: the registry, gates and
	// card-abuse accounting every executor uses. Each job runs a copy that
	// carries its own successor hook.
	Runner *intents.Runner
	Log    *slog.Logger
}

func (ProviderOperationWorker) Kind() string { return wake.Kind }

const operationInfrastructureRetry = time.Minute

// unresolvedNoted is each operation's unresolved cause last logged.
var unresolvedNoted logx.States

func (w ProviderOperationWorker) Work(ctx context.Context, job *river.Job[wake.Args]) (result error) {
	var successorCommitted bool
	// A handler panic is still unresolved money. River snoozing leaves the job
	// active without spending its finite infrastructure-crash rescue attempts.
	defer func() {
		if p := recover(); p != nil {
			w.Log.ErrorContext(ctx, "provider operation panicked; retained for retry", logx.Err(fmt.Errorf("panic: %v", p)), "intent_id", job.Args.IntentID, "merchant_id", job.Args.MerchantID)
			if successorCommitted {
				result = nil
			} else {
				result = river.JobSnooze(operationInfrastructureRetry)
			}
		}
	}()
	if job == nil || job.Args.MerchantID == uuid.Nil || job.Args.IntentID == uuid.Nil {
		return river.JobCancel(fmt.Errorf("provider operation requires merchant and operation ids"))
	}
	if w.DB == nil || w.Runner == nil {
		return river.JobSnooze(operationInfrastructureRetry)
	}
	args := job.Args
	store := intents.NewStore(w.DB)
	shared := *w.Runner
	runner := &shared
	runner.OnSuccessorCommitted = func(mid, id uuid.UUID) {
		if mid == args.MerchantID && id == args.IntentID {
			successorCommitted = true
		}
	}
	delay := time.Duration(0)
	terminal := false
	err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(args.MerchantID), "provider operation", func(ctx context.Context) error {
		now := workerNow(w.Clock)
		row, err := store.PrepareDispatch(ctx, args.IntentID, now)
		if errors.Is(err, pgx.ErrNoRows) {
			// A purged operation leaves its wake nothing to run.
			terminal = true
			return nil
		}
		if err != nil {
			return err
		}
		if intents.OperationTerminal(row.Status) {
			if err := runner.CompleteTerminalAction(ctx, row); err != nil {
				return err
			}
			terminal = true
			return nil
		}
		wake := row.NextAttemptAt
		if row.LeaseExpiresAt != nil && (row.Status == intents.StatusInFlight || row.LeaseExpiresAt.After(wake)) {
			wake = *row.LeaseExpiresAt
		}
		// One the write posture held runs once the posture admits it: a
		// change of writes wakes it before its recheck.
		lifted := wake.After(now) && runner.PostureLifted(ctx, row)
		if wake.After(now) && !lifted {
			delay = wake.Sub(now)
			return nil
		}
		switch row.Status {
		case intents.StatusPending, intents.StatusFailedRetryable:
			if lifted {
				row, err = runner.ExecuteNowByID(ctx, row.ID)
			} else {
				row, err = runner.ExecuteDueByID(ctx, row.ID)
			}
		case intents.StatusUnknownNeedsVerify:
			row, err = runner.VerifyByID(ctx, row.ID)
		case intents.StatusInFlight:
			// A concurrent executor acquired/renewed its claim after PrepareDispatch.
			delay = operationInfrastructureRetry
			return nil
		default:
			return fmt.Errorf("unknown financial operation status %q", row.Status)
		}
		if err != nil {
			return err
		}
		if intents.OperationTerminal(row.Status) {
			if err := runner.CompleteTerminalAction(ctx, row); err != nil {
				return err
			}
			terminal = true
			return nil
		}
		wake = row.NextAttemptAt
		if row.LeaseExpiresAt != nil && (row.Status == intents.StatusInFlight || row.LeaseExpiresAt.After(wake)) {
			wake = *row.LeaseExpiresAt
		}
		delay = wake.Sub(workerNow(w.Clock))
		if delay <= 0 && row.Status == intents.StatusPending && row.ExpiresAt != nil && !row.ExpiresAt.After(now) {
			// Expiry preserved a held/submitted operation whose financial gates
			// refused a claim. Keep its existing hold cadence, not a busy loop.
			delay = intents.ParkRetryInterval
		}
		return nil
	})
	if successorCommitted {
		// The replacement wake is already durable. Retaining this consumed job
		// as another snooze would grow active jobs on every unresolved cycle.
		return nil
	}
	if err != nil {
		// A cause that persists logs once per operation.
		level := slog.LevelDebug
		if unresolvedNoted.Changed(args.IntentID, failures.Cause(err)) {
			level = slog.LevelError
		}
		w.Log.Log(ctx, level, "provider operation unresolved; River will retry", logx.Err(err), "intent_id", args.IntentID, "merchant_id", args.MerchantID)
		return river.JobSnooze(operationInfrastructureRetry)
	}
	unresolvedNoted.Clear(args.IntentID)
	if terminal {
		return nil
	}
	if delay <= 0 {
		delay = time.Second
	}
	return river.JobSnooze(delay)
}
