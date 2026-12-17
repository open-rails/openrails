package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

type pspLockFunc func(ctx context.Context, database *db.DB, mid billing.MerchantID, pspID uuid.UUID) (workCtx context.Context, release func(), acquired bool, err error)

type pspJobConfig struct {
	label       string
	db          *db.DB
	log         *slog.Logger
	verifier    *reconcile.Verifier
	rails       *rails.Registry
	lock        pspLockFunc
	merchantID  uuid.UUID
	pspID       uuid.UUID
	jobRow      *rivertype.JobRow
	checkHeld   bool
	onHeld      func(workCtx context.Context, held *holds.PSPHeld) error
	skipIfOther func(workCtx context.Context) bool
	onError     func(err error) error
}

// runPSPJob executes one per-PSP River job under its Postgres session advisory
// lock, handling lock acquisition/snooze, optional duplicate-root suppression,
// optional credentials-held parking, and advisory-lock-loss detection in one place.
func runPSPJob(ctx context.Context, cfg pspJobConfig, fn func(workCtx context.Context) error) error {
	if cfg.merchantID == uuid.Nil || cfg.pspID == uuid.Nil {
		return river.JobCancel(fmt.Errorf("%s: merchant_id and psp_id are required", cfg.label))
	}
	mid, psp := billing.MerchantID(cfg.merchantID), cfg.pspID
	workCtx, release, acquired, err := cfg.lock(ctx, cfg.db, mid, psp)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		logx.Or(cfg.log).WarnContext(ctx, cfg.label+": lock check failed; snoozing",
			"merchant_id", mid.UUID(), "psp_id", psp, logx.Err(err))
		return river.JobSnooze(pspReadLockErrorSnooze)
	}
	if !acquired {
		return river.JobSnooze(pspReadLockContentionSnooze)
	}
	defer release()

	abortIfLockLost := func(err error) (error, bool) {
		if err == nil {
			return nil, false
		}
		if cause := context.Cause(workCtx); errors.Is(cause, errPSPReadLockLost) {
			logx.Or(cfg.log).WarnContext(ctx, cfg.label+": advisory lock session lost; aborting run",
				"merchant_id", mid.UUID(), "psp_id", psp, logx.Err(cause))
			return cause, true
		}
		return err, false
	}

	if cfg.skipIfOther != nil && cfg.skipIfOther(workCtx) {
		return nil
	}
	if cfg.checkHeld {
		held, err := pspCredentialsHeld(workCtx, cfg.verifier, cfg.rails, mid, psp, cfg.label)
		if err != nil {
			out, _ := abortIfLockLost(err)
			return out
		}
		if held != nil {
			if cfg.onHeld != nil {
				out, _ := abortIfLockLost(cfg.onHeld(workCtx, held))
				return out
			}
			return holds.SleepPSPHeld(workCtx, cfg.jobRow)
		}
	}
	err = fn(workCtx)
	if err == nil {
		return nil
	}
	if out, lost := abortIfLockLost(err); lost {
		return out
	}
	if cfg.onError != nil {
		return cfg.onError(err)
	}
	return err
}

func pspErrorOutcome(err error, now time.Time) error {
	if err == nil {
		return nil
	}
	if reconcile.IsCredentialsRefused(err) {
		return river.JobCancel(err)
	}
	if until, ok := reconcile.BackoffUntil(err); ok {
		return river.JobSnooze(max(until.Sub(now), time.Second))
	}
	return err
}

type pagedContinuationArgs interface {
	river.JobArgs
	river.JobArgsWithInsertOpts
}

// PagedContinuationWorker executes bounded per-PSP cursor-continuation passes
// (vault hydration, post-history residual sweep) under a single template:
// cumulative step ceiling, per-PSP advisory lock, duplicate-root suppression,
// credentials-held parking, partial-progress retry handoff, and continuation
// enqueueing.
type PagedContinuationWorker[Args pagedContinuationArgs, Res any] struct {
	Label             string
	Unit              string // e.g. "batches", "pages"
	CountLogKey       string // e.g. "batches_read", "pages_read"
	MaxCount          int
	PartialRetryDelay time.Duration
	Verifier          *reconcile.Verifier
	Rails             *rails.Registry
	Lock              pspLockFunc
	Scope             func(Args) (merchantID, pspID uuid.UUID)
	Count             func(Args) int
	IsRoot            func(Args) bool
	Step              func(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, args Args) (Res, time.Duration, error)
	HasProgress       func(Args, Res) bool
	HasMore           func(Args, Res) bool
	Next              func(Args, Res) (Args, int)
	NotReadySnooze    func(Res) time.Duration
}

func (p *PagedContinuationWorker[Args, Res]) Work(ctx context.Context, job *river.Job[Args]) error {
	if p.Verifier == nil {
		return river.JobCancel(fmt.Errorf("%s: verifier not wired", p.Label))
	}
	if job == nil {
		return river.JobCancel(fmt.Errorf("%s: merchant_id and psp_id are required", p.Label))
	}
	midUUID, pspID := p.Scope(job.Args)
	if midUUID == uuid.Nil || pspID == uuid.Nil {
		return river.JobCancel(fmt.Errorf("%s: merchant_id and psp_id are required", p.Label))
	}
	if count := p.Count(job.Args); count >= p.MaxCount {
		logx.Or(p.Verifier.Log).WarnContext(ctx, p.Label+": exceeded cumulative ceiling; canceling job",
			"merchant_id", midUUID, "psp_id", pspID, p.CountLogKey, count)
		return river.JobCancel(fmt.Errorf("%s: exceeded %d %s across continuations", p.Label, p.MaxCount, p.Unit))
	}
	mid := billing.MerchantID(midUUID)
	return runPSPJob(ctx, pspJobConfig{
		label:      p.Label,
		db:         p.Verifier.DB,
		log:        p.Verifier.Log,
		verifier:   p.Verifier,
		rails:      p.Rails,
		lock:       p.Lock,
		merchantID: midUUID,
		pspID:      pspID,
		jobRow:     job.JobRow,
		checkHeld:  true,
		// Guard against a duplicate root sweep starting when a continuation pass
		// is already queued or scheduled for the same (merchant_id, psp_id).
		// Active runs are serialized by the per-PSP advisory lock, so
		// JobStateRunning is omitted to avoid mutual cancellation.
		skipIfOther: func(workCtx context.Context) bool {
			return p.IsRoot(job.Args) && job.JobRow != nil && pspJobs(workCtx, job.JobRow,
				rivertype.JobStateAvailable, rivertype.JobStatePending,
				rivertype.JobStateRetryable, rivertype.JobStateScheduled)
		},
	}, func(workCtx context.Context) error {
		res, wait, err := p.Step(workCtx, mid, pspID, job.Args)
		if err != nil {
			if errors.Is(context.Cause(workCtx), errPSPReadLockLost) {
				return err
			}
			if reconcile.IsCredentialsRefused(err) {
				return river.JobCancel(err)
			}
			if p.HasProgress(job.Args, res) {
				return p.scheduleContinuation(workCtx, job.Args, res, timeutil.FirstClock(p.Verifier.Clock).Now().Add(p.PartialRetryDelay), err)
			}
			return err
		}
		if p.NotReadySnooze != nil {
			if d := p.NotReadySnooze(res); d > 0 {
				return river.JobSnooze(d)
			}
		}
		if wait > 0 {
			if p.HasProgress(job.Args, res) {
				return p.scheduleContinuation(workCtx, job.Args, res, timeutil.FirstClock(p.Verifier.Clock).Now().Add(wait), nil)
			}
			return river.JobSnooze(wait)
		}
		if p.HasMore(job.Args, res) {
			next, nextCount := p.Next(job.Args, res)
			if nextCount >= p.MaxCount {
				logx.Or(p.Verifier.Log).WarnContext(ctx, p.Label+": exceeded cumulative ceiling; refusing continuation",
					"merchant_id", midUUID, "psp_id", pspID, p.CountLogKey, nextCount)
				return river.JobCancel(fmt.Errorf("%s: exceeded %d %s across continuations", p.Label, p.MaxCount, p.Unit))
			}
			return continuePass(workCtx, next)
		}
		return nil
	})
}

func (p *PagedContinuationWorker[Args, Res]) scheduleContinuation(ctx context.Context, prev Args, res Res, at time.Time, fallbackErr error) error {
	midUUID, pspID := p.Scope(prev)
	next, nextCount := p.Next(prev, res)
	if nextCount >= p.MaxCount {
		logx.Or(p.Verifier.Log).WarnContext(ctx, p.Label+": exceeded cumulative ceiling during partial handoff; canceling job",
			"merchant_id", midUUID, "psp_id", pspID, p.CountLogKey, nextCount)
		return river.JobCancel(fmt.Errorf("%s: exceeded %d %s across continuations", p.Label, p.MaxCount, p.Unit))
	}
	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err != nil {
		if fallbackErr != nil {
			return fallbackErr
		}
		return river.JobSnooze(max(at.Sub(timeutil.FirstClock(p.Verifier.Clock).Now()), time.Second))
	}
	opts := next.InsertOpts()
	opts.ScheduledAt = at
	if _, err := client.Insert(ctx, next, &opts); err != nil {
		return fmt.Errorf("continue %s: %w", next.Kind(), err)
	}
	return nil
}
