package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	riverjobs "github.com/open-rails/openrails/internal/river"
)

// JobHealth reads OpenRails' jobs from its River tables on the primary pool:
// river_leader is UNLOGGED, so PostgreSQL standbys reject reads of it during
// recovery (SQLSTATE 0A000).
func (r *Runtime) JobHealth(ctx context.Context) (riverjobs.Health, error) {
	if r == nil || r.DB == nil {
		return riverjobs.Health{}, fmt.Errorf("job health: runtime not initialized")
	}
	if r.riverClosed.Load() {
		return riverjobs.Health{}, fmt.Errorf("runtime is closed")
	}
	return riverjobs.ReadHealth(ctx, r.DB.Pool(), r.riverSchema())
}

// ListWorkerHealth is each OpenRails job kind in its River tables.
func (r *Runtime) ListWorkerHealth(ctx context.Context) ([]billing.WorkerHealth, error) {
	h, err := r.JobHealth(ctx)
	return h.Kinds, err
}

// JobProgress is the openrails_job_progress verdict, a pure read of River's
// tables, which every replica shares: the queue has a leader, no OpenRails
// job runs past its timeout, and within a day and the pass's timeout a
// billing pass was queued (the leader queues one at its election), each pass
// queued ran to its end, and the last found no critical work a day overdue.
func (r *Runtime) JobProgress(ctx context.Context) error {
	h, err := r.JobHealth(ctx)
	if err != nil {
		return err
	}
	if h.LeaderElectedAt == nil {
		return fmt.Errorf("no River leader in schema %q: periodic passes and crash rescue are not running", r.riverSchema())
	}
	var stalled []string
	for _, k := range h.Kinds {
		if k.Overrunning > 0 {
			stalled = append(stalled, fmt.Sprintf("%s: %d running past its %s timeout", k.Kind, k.Overrunning, riverjobs.Timeout(k.Kind)))
		}
	}
	window := riverjobs.CriticalOverdue + riverjobs.Timeout(riverjobs.KindBillingPass)
	queued := *h.LeaderElectedAt
	if h.LastPass != nil && h.LastPass.FinishedAt.After(queued) {
		queued = h.LastPass.FinishedAt
	}
	if q := h.PassQueuedAt; q != nil && q.After(queued) {
		queued = *q
	}
	if h.CheckedAt.Sub(queued) > window {
		stalled = append(stalled, fmt.Sprintf("no %s queued since %s", riverjobs.KindBillingPass, queued.UTC().Format(time.RFC3339)))
	}
	if q := h.PassQueuedAt; q != nil && h.CheckedAt.Sub(*q) > window {
		stalled = append(stalled, fmt.Sprintf("%s queued at %s has not run to its end", riverjobs.KindBillingPass, q.UTC().Format(time.RFC3339)))
	}
	if h.LastPass != nil && len(h.LastPass.Overdue) > 0 {
		stalled = append(stalled, fmt.Sprintf("a day overdue at %s: %s", h.LastPass.FinishedAt.UTC().Format(time.RFC3339), strings.Join(h.LastPass.Overdue, ", ")))
	}
	if len(stalled) > 0 {
		return errors.New("OpenRails jobs are not progressing: " + strings.Join(stalled, "; "))
	}
	return nil
}
