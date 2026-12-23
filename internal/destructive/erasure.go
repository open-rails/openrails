package destructive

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
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/incidents"
)

// Erasures (EraseContact) keep a budget and a hold of their own: the
// merchant's hold.erasures incident, which holds only erasures. No other
// command counts toward the budget or is held by it, and erasures count
// toward and are held by nothing else. An erasure is never refused: behind an
// earlier one, under the hold or over the budget it waits reserved, and the
// first over the budget opens the hold, which only a person resolves. The
// queue drains within the budget (StartErasures) while it is unheld.

// StuckErasure is how long a started erasure may run before the drain runs it
// again: an erasure is safe to repeat.
const StuckErasure = 5 * time.Minute

// erasureTransaction runs f under the merchant's erasure lock alone: erasures
// share no budget with any other command or merchant.
func (a *Admissions) erasureTransaction(ctx context.Context, mid uuid.UUID, f func(context.Context, *gen.Queries, pgx.Tx) error) error {
	if a == nil || a.db == nil {
		return errors.New("destructive admission must be configured")
	}
	return a.db.DataPool().CommittedMerchantTx(ctx, billing.MerchantID(mid), func(ctx context.Context, tx pgx.Tx) error {
		q := a.db.NewWithPgxTx(tx).Gen(ctx)
		if err := q.LockErasureAdmissions(ctx, mid); err != nil {
			return err
		}
		return f(ctx, q, tx)
	})
}

// AdmitErasure records erasure c and starts it when nothing waits before it,
// its scope is unheld and its budget has room; otherwise it waits reserved. A
// replay answers the recorded admission. The in-process host's own erasure
// starts at once, uncounted. The caller runs an erasure that answers started
// or uncertain. Either way the drain is queued with it: at once for one that
// waits, past StuckErasure for one that started, to run it again should its
// run not finish.
func (a *Admissions) AdmitErasure(ctx context.Context, c Command, hasSuppliedEmails bool) (Action, error) {
	if c.Kind != EraseContact {
		return Action{}, errors.New("AdmitErasure admits erasures only")
	}
	if err := c.validate(); err != nil {
		return Action{}, err
	}
	var out Action
	err := a.erasureTransaction(ctx, c.MerchantID, func(ctx context.Context, q *gen.Queries, tx pgx.Tx) error {
		old, err := q.GetDestructiveActionByKey(ctx, gen.GetDestructiveActionByKeyParams{MerchantID: c.MerchantID, ActionKey: c.Key})
		switch {
		case err == nil && old.State != string(StateNoEffect):
			if old.RequestDigest != c.Digest || old.Kind != string(c.Kind) || old.Target != c.Target || old.ActorIssuer != c.Actor.Issuer || old.ActorID != c.Actor.ID {
				return ErrConflict
			}
			out = actionOf(old)
			out.Replayed = true
			return nil
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		covered, err := q.FindCoveringErasure(ctx, gen.FindCoveringErasureParams{
			MerchantID: c.MerchantID, Target: c.Target, ActorIssuer: c.Actor.Issuer, ActorID: c.Actor.ID,
			RequestDigest: c.Digest, RecordIds: nonEmpty(c.ImportRecords), HasSuppliedEmails: hasSuppliedEmails,
		})
		if err == nil {
			out = actionOf(covered)
			out.Replayed = true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		id, err := uuid.NewV7()
		if err != nil {
			return err
		}
		now := a.clock.Now()
		row, err := q.CreateDestructiveAction(ctx, gen.CreateDestructiveActionParams{MerchantID: c.MerchantID, ID: id, Kind: string(c.Kind), Target: c.Target, ActionKey: c.Key, RequestDigest: c.Digest, Origin: c.originName(), ActorIssuer: c.Actor.Issuer, ActorID: c.Actor.ID, ActorKey: c.Actor.key(), Credential: optional(c.Actor.Credential), Units: c.Units, AdmittedAt: now, ImportRecordIds: nonEmpty(c.ImportRecords)})
		if err != nil {
			return err
		}
		out = actionOf(row)
		start := c.originName() == "host"
		if !start {
			if start, err = a.erasureMayStart(ctx, q, row, now); err != nil {
				return err
			}
		}
		if !start {
			return QueueDrain(ctx, a.db, tx, c.MerchantID)
		}
		if row, err = q.StartDestructiveAction(ctx, gen.StartDestructiveActionParams{MerchantID: c.MerchantID, ID: id, Now: now}); err != nil {
			return err
		}
		out = actionOf(row)
		recovery := DrainErasuresArgs{MerchantID: c.MerchantID, Recovers: id.String()}
		later := recovery.InsertOpts()
		later.ScheduledAt = now.Add(StuckErasure + time.Minute)
		_, err = a.db.InsertRiverJobTx(ctx, tx, recovery, &later)
		return err
	})
	return out, err
}

// erasureMayStart reports whether erasure row may start now: nothing waits
// before it, the merchant's erasures are unheld and their budget has room.
// Over the budget it opens their hold, row its trigger.
func (a *Admissions) erasureMayStart(ctx context.Context, q *gen.Queries, row gen.BillingDestructiveAction, now time.Time) (bool, error) {
	if held, err := erasureHold(ctx, q, row.MerchantID); err != nil || held != nil {
		return false, err
	}
	queued, err := q.ErasureQueuedBefore(ctx, gen.ErasureQueuedBeforeParams{MerchantID: row.MerchantID, AdmissionSequence: row.AdmissionSequence})
	if err != nil || queued {
		return false, err
	}
	budget, err := a.erasureBudget(ctx, q, row.MerchantID, now)
	if err != nil || budget.room > 0 {
		return budget.room > 0, err
	}
	evidence, err := json.Marshal(map[string]any{"window": budget.window, "observed": budget.count, "requested": row.Units, "limit": budget.limit,
		"opened_at": now.UTC(), "target": row.Target, "trigger": triggerOf(Actor{Issuer: row.ActorIssuer, ID: row.ActorID})})
	if err != nil {
		return false, err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: row.MerchantID, Type: incidents.HoldErasures, Evidence: evidence,
		Action: "Review the waiting contact erasures: nothing of them runs until a person other than the one whose erasure opened this hold, holding merchant:config:manage and merchant:customer:manage, resolves it."})
	if err != nil {
		return false, fmt.Errorf("open the erasure hold: %w", err)
	}
	return false, nil
}

// erasureHold is the merchant's open erasure hold, nil when there is none.
func erasureHold(ctx context.Context, q *gen.Queries, mid uuid.UUID) (*HeldError, error) {
	open, err := holds.Open(ctx, q, holds.Work{Merchant: mid, Erasure: true})
	if err != nil || len(open) == 0 {
		return nil, err
	}
	return &HeldError{Trip: tripOf(open[0]), RetryAfter: HeldRetryAfter}, nil
}

// erasureBudget is what the merchant's erasure scope has left: the tighter of
// its hour and day limits.
type erasureBudget struct {
	room, count, limit int64
	window             string
}

func (a *Admissions) erasureBudget(ctx context.Context, q *gen.Queries, mid uuid.UUID, now time.Time) (erasureBudget, error) {
	reset, err := q.HoldResetAt(ctx, gen.HoldResetAtParams{Type: incidents.HoldErasures, MerchantID: &mid})
	if err != nil {
		return erasureBudget{}, err
	}
	n, err := q.CountErasureUnits(ctx, gen.CountErasureUnitsParams{MerchantID: mid, HourSince: now.Add(-time.Hour), DaySince: now.Add(-24 * time.Hour), ResetAt: reset})
	if err != nil {
		return erasureBudget{}, err
	}
	p := a.limitsNow()
	hourLimit, dayLimit := p.ErasurePerHour, p.ErasurePerDay
	if hourLimit-n.Hourly <= dayLimit-n.Daily {
		return erasureBudget{room: max(hourLimit-n.Hourly, 0), count: n.Hourly, limit: hourLimit, window: "hour"}, nil
	}
	return erasureBudget{room: max(dayLimit-n.Daily, 0), count: n.Daily, limit: dayLimit, window: "day"}, nil
}

// StartErasures starts the merchant's waiting erasures, oldest first, as far
// as its budget allows while its scope is unheld, and hands back those a crash
// left started (StuckErasure) to run again. Waiting reports any left queued.
func (a *Admissions) StartErasures(ctx context.Context, mid uuid.UUID, limit int32) (out []Action, waiting bool, err error) {
	if limit < 1 || limit > 1000 {
		return nil, false, errors.New("start 1 to 1000 erasures")
	}
	err = a.erasureTransaction(ctx, mid, func(ctx context.Context, q *gen.Queries, tx pgx.Tx) error {
		now := a.clock.Now()
		rows, err := q.ListErasureQueue(ctx, gen.ListErasureQueueParams{MerchantID: mid, StuckBefore: now.Add(-StuckErasure), RowLimit: limit + 1})
		if err != nil {
			return err
		}
		var room int64
		held, err := erasureHold(ctx, q, mid)
		if err != nil {
			return err
		}
		if held == nil {
			budget, err := a.erasureBudget(ctx, q, mid, now)
			if err != nil {
				return err
			}
			room = budget.room
		}
		for i, row := range rows {
			if i == int(limit) {
				waiting = true
				break
			}
			if row.State == string(StateStarted) {
				out = append(out, actionOf(row))
				continue
			}
			if room <= 0 {
				waiting = true
				continue
			}
			started, err := q.StartDestructiveAction(ctx, gen.StartDestructiveActionParams{MerchantID: mid, ID: row.ID, Now: now})
			if err != nil {
				return err
			}
			out = append(out, actionOf(started))
			room--
		}
		return nil
	})
	return out, waiting, err
}

// DrainErasuresKind is the erasure drain's job kind.
const DrainErasuresKind = "openrails.contact_erasures"

// DrainErasuresArgs is the due work that drains a merchant's erasure queue:
// queued when an erasure waits and when a person resolves its hold
// (QueueDrain), and for each started erasure when it would be stuck.
type DrainErasuresArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	// Follows is the running drain this one was queued behind: that drain
	// may have read the queue before the erasure now waiting.
	Follows int64 `json:"follows,omitempty" river:"unique"`
	// Recovers is the started erasure this drain runs again should its run
	// not finish; it leaves waiting erasures to the other drains.
	Recovers string `json:"recovers,omitempty" river:"unique"`
}

// Kind names the job.
func (DrainErasuresArgs) Kind() string { return DrainErasuresKind }

// InsertOpts keeps one unfinished drain per args: River's unique states but
// completed, so a finished drain never blocks the next.
func (DrainErasuresArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: 10, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled}}}
}

// maxFollows bounds the drains queued behind running ones.
const maxFollows = 4

// ErrDrainsBusy means the running erasure drains must finish before retrying.
var ErrDrainsBusy = errors.New("erasure drains are busy")

// QueueDrain queues the merchant's erasure drain to run now, in tx. One
// waiting for later is brought forward; one running may have read the queue
// before tx commits, so another is queued to follow it.
func QueueDrain(ctx context.Context, d *db.DB, tx pgx.Tx, mid uuid.UUID) error {
	args := DrainErasuresArgs{MerchantID: mid}
	for range maxFollows {
		res, err := d.InsertRiverJobTx(ctx, tx, args, nil)
		if err != nil || res == nil || !res.UniqueSkippedAsDuplicate || res.Job == nil {
			return err
		}
		switch res.Job.State {
		case rivertype.JobStateRunning:
			args.Follows = res.Job.ID
		case rivertype.JobStateScheduled, rivertype.JobStateRetryable:
			return d.RetryRiverJobTx(ctx, tx, res.Job.ID)
		default:
			return nil
		}
	}
	return fmt.Errorf("queue the erasure drain: %d drains of merchant %s are running: %w", maxFollows, mid, ErrDrainsBusy)
}

// nonEmpty is ids, nil when there are none: an action holds no empty list.
func nonEmpty(ids []uuid.UUID) []uuid.UUID {
	if len(ids) == 0 {
		return nil
	}
	return ids
}
