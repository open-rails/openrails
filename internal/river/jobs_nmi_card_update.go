package riverjobs

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// NMICardUpdateWorker reads one vault an NMI Account Updater summary named
// and applies its cards' new details (webhooks.NMICardUpdater).
type NMICardUpdateWorker struct {
	WorkerDefaults[webhooks.NMICardUpdateArgs]
	DB      *db.DB
	Clock   clockwork.Clock
	Updater webhooks.NMICardUpdateApplier
}

func (NMICardUpdateWorker) Kind() string { return webhooks.KindNMICardUpdate }

func (w *NMICardUpdateWorker) Work(ctx context.Context, job *river.Job[webhooks.NMICardUpdateArgs]) error {
	if w.DB == nil || w.Updater == nil {
		return river.JobCancel(errors.New("nmi card update worker is not wired"))
	}
	if job == nil || job.Args.MerchantID == uuid.Nil || job.Args.PSPID == uuid.Nil || strings.TrimSpace(job.Args.Vault) == "" {
		return river.JobCancel(errors.New("nmi card update: merchant_id, psp_id, and vault are required"))
	}
	now := timeutil.FirstClock(w.Clock).Now()
	err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(job.Args.MerchantID), "nmi card update", func(ctx context.Context) error {
		applyErr := w.Updater.Apply(ctx, job.Args)
		if reconcile.IsCredentialsRefused(applyErr) {
			if recErr := reconcile.RecordPSPRead(ctx, w.DB, job.Args.MerchantID, job.Args.PSPID, now, applyErr); recErr != nil {
				logx.Or(w.DB.Log).WarnContext(ctx, "nmi card update: record credentials refusal failed",
					"merchant_id", job.Args.MerchantID, "psp_id", job.Args.PSPID, logx.Err(recErr))
			}
		}
		return applyErr
	})
	return nmiCardUpdateOutcome(err)
}

func nmiCardUpdateOutcome(err error) error {
	if err == nil || errors.Is(err, railresolve.ErrPSPArchived) {
		return nil
	}
	if reconcile.IsCredentialsRefused(err) {
		return river.JobCancel(err)
	}
	if until, ok := reconcile.BackoffUntil(err); ok {
		return river.JobSnooze(max(time.Until(until), time.Second))
	}
	return err
}
