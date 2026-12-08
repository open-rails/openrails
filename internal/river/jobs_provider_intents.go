package riverjobs

import (
	"context"
	"crypto/rand"
	"encoding/binary"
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
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

func workerNow(c clockwork.Clock) time.Time { return timeutil.FirstClock(c).Now() }

// ProviderOperationWorker keeps one durable River job alive until the accepted
// financial operation is terminal. River owns waking/retrying; the ledger owns
// authorization, submission fences, provider evidence, and final accounting.
type ProviderOperationWorker struct {
	WorkerDefaults[jobargs.ProviderOperationArgs]
	DB     *db.DB
	Config *billing.Config
	Clock  clockwork.Clock
	// Runner is the runtime's shared intent runner: the registry, gates and
	// card-abuse accounting every executor uses. Each job runs a copy that
	// carries its own successor hook.
	Runner *intents.Runner
	// MaxInFlightPerPSP is a soft multi-replica concurrency cap on in_flight
	// actions per (merchant, psp), checked via CountInFlightActionsByPSP before
	// ClaimDueByID. Because the count and claim are separate transactions,
	// concurrent workers waking simultaneously may briefly overshoot the cap by
	// a small delta without correctness impact. Zero defaults to
	// DefaultMaxInFlightPerPSP; negative disables the cap.
	MaxInFlightPerPSP int
	Log               *slog.Logger
}

func (ProviderOperationWorker) Kind() string { return jobargs.KindProviderOperation }

const (
	operationInfrastructureRetry = time.Minute
	// DefaultMaxInFlightPerPSP is the default multi-replica per-PSP in_flight
	// cap enforced before ClaimDueByID.
	DefaultMaxInFlightPerPSP = 3
	pspCapBaseSnooze         = 2 * time.Second
	pspCapJitterMax          = time.Second
)

func (w ProviderOperationWorker) maxInFlightPerPSP() int {
	if w.MaxInFlightPerPSP == 0 {
		return DefaultMaxInFlightPerPSP
	}
	return w.MaxInFlightPerPSP
}

func pspCapSnooze() time.Duration {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return pspCapBaseSnooze + time.Duration(binary.LittleEndian.Uint32(b[:]))%pspCapJitterMax
}

// unresolvedNoted is each operation's unresolved cause last logged.
var unresolvedNoted logx.States

func (w ProviderOperationWorker) Work(ctx context.Context, job *river.Job[jobargs.ProviderOperationArgs]) (result error) {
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
	// done: nothing is left for this job: the operation is terminal, or it
	// waits on a cause whose release wakes it.
	done := false
	err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(args.MerchantID), "provider operation", func(ctx context.Context) error {
		now := workerNow(w.Clock)
		row, err := store.PrepareDispatch(ctx, args.IntentID, now)
		if errors.Is(err, pgx.ErrNoRows) {
			// A purged operation leaves its wake nothing to run.
			done = true
			return nil
		}
		if err != nil {
			return err
		}
		if intents.OperationTerminal(row.Status) {
			if err := runner.CompleteTerminalAction(ctx, row); err != nil {
				return err
			}
			done = true
			return nil
		}
		if row.BlockedBy != nil {
			// It waits on its hold, whose release wakes it; a wake that ran
			// early keeps its window's end, when it expires.
			delay, done = heldWake(row, now)
			return nil
		}
		if job.Args.Released && intents.ManualPaymentMethodDelete(row) {
			// A request the cause held runs on its release, as that request.
			ctx = intents.AsReleased(ctx, row.ID)
		}
		// The next attempt is on business time, a lease on the database's.
		if delay, err = operationWait(ctx, store, row, now); err != nil || delay > 0 {
			return err
		}
		switch row.Status {
		case intents.StatusPending, intents.StatusFailedRetryable:
			if row.PspID != nil {
				if cap := w.maxInFlightPerPSP(); cap > 0 {
					inFlight, cerr := store.CountInFlightByPSP(ctx, *row.PspID)
					if cerr != nil {
						return cerr
					}
					if inFlight >= int64(cap) {
						delay = pspCapSnooze()
						return nil
					}
				}
			}
			row, err = runner.ExecuteDueByID(ctx, row.ID)
		case intents.StatusUnknownNeedsVerify:
			if row.PspID != nil && !intents.ManualPaymentMethodDelete(row) {
				row, err = runner.VerifyUnknownBatchForPSP(ctx, *row.PspID, row.ID)
			} else {
				row, err = runner.VerifyByID(ctx, row.ID)
			}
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
			done = true
			return nil
		}
		if row.BlockedBy != nil {
			done = true
			return nil
		}
		if delay, err = operationWait(ctx, store, row, workerNow(w.Clock)); err != nil {
			return err
		}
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
	if done {
		return nil
	}
	if delay <= 0 {
		delay = time.Second
	}
	return river.JobSnooze(delay)
}

// heldWake is how long a wake of row, held on an incident, sleeps: until its
// window ends, on business time. Without a window, or request-only, it has
// no wake of its own (intents.Store.Block): the hold's release wakes it, and
// this wake is done.
func heldWake(row gen.BillingAction, now time.Time) (time.Duration, bool) {
	if row.ExpiresAt == nil || !row.ExpiresAt.After(now) || intents.ManualPaymentMethodDelete(row) {
		return 0, true
	}
	return row.ExpiresAt.Sub(now), false
}

// operationWait is how long row's operation waits: until its next attempt,
// on business time, and while a lease holds it (an executor's, or on a
// pending one a producer's), on the database's clock.
func operationWait(ctx context.Context, store *intents.Store, row gen.BillingAction, now time.Time) (time.Duration, error) {
	wait := row.NextAttemptAt.Sub(now)
	if row.Status == intents.StatusInFlight {
		wait = 0
	}
	if row.LeaseExpiresAt == nil {
		return max(wait, 0), nil
	}
	left, err := store.LeaseLeft(ctx, row.ID)
	if err != nil {
		return 0, err
	}
	return max(wait, left, 0), nil
}
