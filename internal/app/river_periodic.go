package app

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	riverhelpers "github.com/open-rails/helpers/river"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/logx"
	riverjobs "github.com/open-rails/openrails/internal/river"
)

// periodicJob declares p with River, whose one leader across every replica
// queues it. RunOnStart catches up an overdue pass after a leader change; for
// an interval the shared helper's retained-history check skips a recent one,
// and an hourly pass skips an hour that already queued one.
func (r *Runtime) periodicJob(cfg *river.Config, p riverjobs.Periodic) *river.PeriodicJob {
	id := p.Args.Kind()
	opts := &river.PeriodicJobOpts{ID: id, RunOnStart: true}
	if p.Hourly {
		return river.NewPeriodicJob(riverjobs.TopOfHour, func() (river.JobArgs, *river.InsertOpts) {
			if r.queuedThisHour(id) {
				return nil, nil
			}
			return p.Args, nil
		}, opts)
	}
	return riverhelpers.NewPeriodicJob(cfg, p.Every, func() (river.JobArgs, *river.InsertOpts) { return p.Args, nil }, opts)
}

// queuedThisHour reports a job of kind queued in the current UTC hour. One it
// cannot read is not: a second pass in the hour is safe, a missed one is not.
func (r *Runtime) queuedThisHour(kind string) bool {
	if r.DB == nil || r.DB.Pool() == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var queued bool
	err := r.DB.Pool().QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+pgx.Identifier{r.riverSchema(), "river_job"}.Sanitize()+
		" WHERE kind = $1 AND created_at >= date_trunc('hour', now(), 'UTC'))", kind).Scan(&queued)
	if err != nil {
		r.Log.WarnContext(ctx, "periodic pass: cannot read this hour's; queuing it", logx.Err(err), "periodic", kind)
		return false
	}
	return queued
}
