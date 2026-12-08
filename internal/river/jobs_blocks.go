package riverjobs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/reconcile"
)

// KindHoldRecheck rechecks the open holds and orphan causes.
const KindHoldRecheck = "openrails.hold_recheck"

// HoldRecheckInterval is its cadence: a hold that clears by itself (a trip
// past its day, a PSP's credentials restored) releases within it.
const HoldRecheckInterval = 5 * time.Minute

// HoldRecheckArgs is one recheck of every open hold and orphan cause.
type HoldRecheckArgs struct{}

func (HoldRecheckArgs) Kind() string { return KindHoldRecheck }

func (HoldRecheckArgs) InsertOpts() river.InsertOpts { return periodPass(HoldRecheckInterval) }

// HoldRecheckWorker resolves the open holds that cleared by themselves
// (holds.Truth.Recheck), which releases what they held, and places the
// orphans of the causes that cleared (blocks.PlaceOrphans): its cost is the
// open holds and causes, not what waits on them.
type HoldRecheckWorker struct {
	WorkerDefaults[HoldRecheckArgs]
	DB    *db.DB
	Truth holds.Truth
	Clock clockwork.Clock
	Log   *slog.Logger
}

func (HoldRecheckWorker) Kind() string { return KindHoldRecheck }

func (w HoldRecheckWorker) Work(ctx context.Context, _ *river.Job[HoldRecheckArgs]) error {
	now := workerNow(w.Clock)
	resolved, err := w.Truth.Recheck(ctx, w.DB, now)
	if resolved > 0 {
		w.Log.InfoContext(ctx, "holds cleared by themselves; what waited on them runs", "holds", resolved)
	}
	err = errors.Join(
		err,
		blocks.PlaceOrphans(ctx, w.DB),
		observeStillBilling(ctx, w.DB, w.Clock),
		reconcile.HealStaleIncidents(ctx, w.DB, now),
	)
	if err != nil {
		return fmt.Errorf("hold recheck: %w", err)
	}
	return nil
}

// MerchantDueWorker runs one merchant's due work (controls.DueArgs), queued by
// the hourly pass or a change of its controls. One merchant's runs go one at
// a time across every replica: a run waits while an earlier-started one of
// its merchant still runs (one queued behind it by a pass or a change that
// the earlier run may have read before).
type MerchantDueWorker struct {
	WorkerDefaults[controls.DueArgs]
	Dunning *DunningWorker
}

func (MerchantDueWorker) Kind() string { return controls.DueKind }

// dueWait is how long a merchant's due run waits for the one before it.
const dueWait = 15 * time.Second

func (w MerchantDueWorker) Work(ctx context.Context, job *river.Job[controls.DueArgs]) error {
	if w.Dunning == nil {
		return nil
	}
	if before, err := earlierDueRun(ctx, job); err != nil || before {
		return cmp.Or(err, river.JobSnooze(dueWait))
	}
	return w.Dunning.DueMerchant(ctx, job.Args.MerchantID)
}

// earlierDueRun reports another run of job's merchant that started before it
// and still runs, read from River's own job state.
func earlierDueRun(ctx context.Context, job *river.Job[controls.DueArgs]) (bool, error) {
	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err != nil {
		return false, nil
	}
	running, err := client.JobList(ctx, river.NewJobListParams().Kinds(controls.DueKind).States(rivertype.JobStateRunning).First(1000))
	if err != nil {
		return false, fmt.Errorf("merchant due: read the merchant's runs: %w", err)
	}
	for _, other := range running.Jobs {
		var args controls.DueArgs
		if other.ID == job.ID || other.AttemptedAt == nil || json.Unmarshal(other.EncodedArgs, &args) != nil || args.MerchantID != job.Args.MerchantID {
			continue
		}
		mine := job.AttemptedAt
		if mine == nil || other.AttemptedAt.Before(*mine) || other.AttemptedAt.Equal(*mine) && other.ID < job.ID {
			return true, nil
		}
	}
	return false, nil
}

// orphansPage is how many records one read of a cause's orphans takes.
const orphansPage = 200

// OrphanPlaceWorker places the orphans of one cause again (blocks.PlaceArgs)
// once the cause no longer holds: a subscription converges, which lands it or
// keeps it under its next cause; an unmapped price's own record clears; a
// kept event applies again (Replay) and a kept charge is placed as a history
// read places it (PlaceTransactions), each then clearing. While the cause
// holds, a racing event past its race asks a person, and the job sleeps until
// the next race ends. A record still unplaced when its attempts run out asks
// a person too, and is skipped until the provider reports it again. One run
// places a cause at a time.
type OrphanPlaceWorker struct {
	WorkerDefaults[blocks.PlaceArgs]
	DB *db.DB
	// Replay applies a kept provider event named key again, as its webhook
	// would; the PSP is on ctx.
	Replay func(ctx context.Context, rail, eventType, key string, event json.RawMessage) error
	// PlaceTransactions places kept provider charges as a history read would.
	PlaceTransactions func(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, raw []json.RawMessage) error
	Clock             clockwork.Clock
	Log               *slog.Logger
}

func (OrphanPlaceWorker) Kind() string { return blocks.PlaceKind }

func (w OrphanPlaceWorker) Work(ctx context.Context, job *river.Job[blocks.PlaceArgs]) error {
	args := job.Args
	cause, err := blocks.Parse(args.Cause)
	if err != nil {
		return river.JobCancel(fmt.Errorf("orphans place: %q is no orphan cause: %w", args.Cause, err))
	}
	if (args.After != 0 && predecessorRunning(ctx, args.After)) || placingCause(ctx, job.JobRow) {
		return river.JobSnooze(time.Second)
	}
	last := job.Attempt >= job.MaxAttempts
	now := workerNow(w.Clock)
	psp, _ := cause.PSP()
	ctx = db.WithPSPID(merchant.WithID(ctx, billing.MerchantID(args.MerchantID)), psp)
	var next time.Time
	err = w.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		in, err := blocks.InForce(ctx, w.DB.Gen(ctx), args.MerchantID, cause)
		if err != nil {
			return err
		}
		var errs []error
		after := ""
		for {
			page, err := blocks.PlaceRecords(ctx, w.DB.Gen(ctx), args.MerchantID, cause, after, orphansPage)
			if err != nil {
				return errors.Join(append(errs, err)...)
			}
			for _, r := range page {
				ends, err := w.place(ctx, args.MerchantID, cause, in, now, last, r)
				if err != nil {
					errs = append(errs, fmt.Errorf("place %s: %w", r.Key, err))
				}
				if !ends.IsZero() && (next.IsZero() || ends.Before(next)) {
					next = ends
				}
			}
			if len(page) < orphansPage {
				return errors.Join(errs...)
			}
			after = page[len(page)-1].Key
		}
	})
	if err != nil || next.IsZero() {
		return err
	}
	return river.JobSnooze(max(next.Sub(now), time.Second))
}

// place places one record of cause. in: the cause still holds, so a racing
// event past its race asks a person, and one still racing answers when its
// race ends. last: this is the job's last attempt, so a record it fails to
// place asks a person instead of failing the job.
func (w OrphanPlaceWorker) place(ctx context.Context, mid uuid.UUID, cause blocks.Cause, in bool, now time.Time, last bool, r gen.BillingIncidentItem) (time.Time, error) {
	var facts blocks.OrphanFacts
	if err := json.Unmarshal(r.Body, &facts); err != nil {
		return time.Time{}, err
	}
	inTx := func(fn func(q *gen.Queries) error) error {
		return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error { return fn(w.DB.NewWithPgxTx(tx).Gen(ctx)) })
	}
	if in {
		if facts.Kind != blocks.OrphanEvent || facts.RaceEnds.IsZero() {
			return time.Time{}, nil
		}
		if now.Before(facts.RaceEnds) {
			return facts.RaceEnds, nil
		}
		return time.Time{}, inTx(func(q *gen.Queries) error { return blocks.Raced(ctx, q, mid, cause, r) })
	}
	err := w.apply(ctx, mid, cause, facts)
	if err == nil {
		if facts.Kind == blocks.OrphanSubscription {
			// Its converge lands it, which clears it, or keeps it under its
			// next cause.
			return time.Time{}, nil
		}
		return time.Time{}, inTx(func(q *gen.Queries) error { return blocks.Placed(ctx, q, mid, r) })
	}
	if !last {
		return time.Time{}, err
	}
	w.Log.WarnContext(ctx, "orphans place: a kept fact could not be placed; a person is asked", "cause", cause, "subject", r.Key, logx.Err(err))
	return time.Time{}, inTx(func(q *gen.Queries) error { return blocks.Unplaceable(ctx, q, mid, cause, r, err) })
}

// apply places one kept fact as its kind's placement does.
func (w OrphanPlaceWorker) apply(ctx context.Context, mid uuid.UUID, cause blocks.Cause, facts blocks.OrphanFacts) error {
	psp, _ := cause.PSP()
	switch facts.Kind {
	case blocks.OrphanSubscription:
		return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return jobargs.EnqueueWake(ctx, jobargs.WakeTx{DB: w.DB.NewWithPgxTx(tx)}, jobargs.SubscriptionConvergeArgs{MerchantID: mid, PSPID: psp, Rail: facts.Rail,
				SubscriptionReference: cmp.Or(facts.Subscription, facts.Ref)}, 0)
		})
	case blocks.OrphanPrice:
		return nil
	case blocks.OrphanEvent:
		if w.Replay == nil {
			return errors.New("replay is not wired")
		}
		return w.Replay(ctx, facts.Rail, facts.EventType, facts.Ref, facts.Event)
	case blocks.OrphanTransaction:
		if w.PlaceTransactions == nil {
			return errors.New("transaction placement is not wired")
		}
		return w.PlaceTransactions(ctx, billing.MerchantID(mid), psp, []json.RawMessage{facts.Transaction})
	}
	return fmt.Errorf("unknown orphan %q", facts.Kind)
}

// placingCause reports a running placement of job's cause whose run began
// before job's: the later run waits.
func placingCause(ctx context.Context, job *rivertype.JobRow) bool {
	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err != nil || job.AttemptedAt == nil {
		return false
	}
	var args blocks.PlaceArgs
	if json.Unmarshal(job.EncodedArgs, &args) != nil {
		return false
	}
	where := "args->>'merchant_id' = @merchant_id AND args->>'cause' = @cause AND id <> @id AND (attempted_at < @attempted_at OR (attempted_at = @attempted_at AND id < @id))"
	found, err := client.JobList(ctx, river.NewJobListParams().Kinds(blocks.PlaceKind).States(rivertype.JobStateRunning).
		Where(where, river.NamedArgs{"merchant_id": args.MerchantID.String(), "cause": args.Cause, "id": job.ID, "attempted_at": *job.AttemptedAt}).First(1))
	return err == nil && len(found.Jobs) > 0
}
