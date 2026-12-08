package reconcile

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// Verifier wakes the provider-read queue when a subscription becomes unverified.
type Verifier struct {
	DB                     *db.DB
	Clock                  clockwork.Clock
	Builder                MerchantFetcherBuilder
	DeferDelete            subscriptions.ProviderCancelScheduler
	Disputes               DisputeRecorder
	VerifyObservedUnknowns UnknownBatchVerifier
	Log                    *slog.Logger

	once     sync.Once
	listener sync.WaitGroup
	stop     context.CancelFunc
}

func (v *Verifier) init() {
	v.once.Do(func() { v.Clock = timeutil.FirstClock(v.Clock) })
}

// Start listens for newly queued reads.
func (v *Verifier) Start() {
	if v.DB.Pool() == nil {
		return
	}
	v.init()
	ctx, stop := context.WithCancel(context.Background())
	v.stop = stop
	v.listener.Go(func() {
		v.DB.Listen(ctx, db.Listener{
			Channel: subscriptionlog.UnverifiedChannel + v.DB.DataPool().Schema(),
			Connected: func(ctx context.Context) {
				if err := v.RetryDue(ctx); err != nil && ctx.Err() == nil {
					v.Log.WarnContext(ctx, "psp reads: due reads not woken", logx.Err(err))
				}
			},
			Notified: func(ctx context.Context, payload string) {
				m, p, ok := strings.Cut(payload, ":")
				if !ok {
					return
				}
				mid, merr := uuid.Parse(m)
				psp, perr := uuid.Parse(p)
				if merr == nil && perr == nil {
					if err := v.wakeRead(ctx, mid, psp); err != nil && ctx.Err() == nil {
						v.Log.WarnContext(ctx, "psp reads: notification could not wake the queue", "psp_id", psp, logx.Err(err))
					}
				}
			},
			Interrupted: func(ctx context.Context, err error) {
				v.Log.WarnContext(ctx, "psp reads: notifications interrupted; reconnecting", logx.Err(err))
			},
		})
	})
}

// Close stops the listener. Queued rows remain for the next worker.
func (v *Verifier) Close() {
	if v.stop != nil {
		v.stop()
		v.listener.Wait()
	}
}

// RetryDue wakes the job of each PSP holding a verification due now: one a
// missed notification left asleep reads it within the hour. Run on each
// (re)connect of the listener and by the hourly psp_read_retry scan.
func (v *Verifier) RetryDue(ctx context.Context) error {
	v.init()
	accounts, err := v.DB.GenDirectory().ListDuePSPReadAccounts(ctx, v.Clock.Now())
	if err != nil {
		return err
	}
	var errs error
	for _, account := range accounts {
		errs = errors.Join(errs, v.wakeRead(ctx, account.MerchantID, account.PspID))
	}
	return errs
}

// wakeRead runs the PSP's reads job now (jobargs.WakePSPReads).
func (v *Verifier) wakeRead(ctx context.Context, mid, psp uuid.UUID) error {
	return v.DB.MerchantTx(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context, tx pgx.Tx) error {
		return jobargs.WakePSPReads(ctx, v.DB.NewWithPgxTx(tx).Gen(ctx), mid, psp)
	})
}

func (v *Verifier) lifecycle() *subscriptions.SubscriptionLifecycleService {
	lc := subscriptions.NewSubscriptionLifecycleService(v.DB, nil, nil, nil, nil, v.Clock)
	lc.SetConfig(v.Builder.Config)
	if v.DeferDelete != nil {
		lc.SetProviderCancelScheduler(v.DeferDelete)
	}
	return lc
}

// Pass is an operator refresh's verification: every unblocked queued read of
// the merchant, a failed one waiting out its backoff included, falls due now
// and its PSP's job is woken to read it. The job is a PSP's one reader, so a
// refresh never reads a row beside it.
func (v *Verifier) Pass(ctx context.Context, mid billing.MerchantID) error {
	v.init()
	return v.DB.MerchantTx(merchant.WithID(ctx, mid), func(ctx context.Context, tx pgx.Tx) error {
		d := v.DB.NewWithPgxTx(tx)
		psps, err := d.Gen(ctx).ExpeditePSPReads(ctx, gen.ExpeditePSPReadsParams{MerchantID: mid.UUID(), Now: v.Clock.Now()})
		if err != nil {
			return err
		}
		for _, psp := range psps {
			if err := jobargs.WakePSPReads(ctx, d.Gen(ctx), mid.UUID(), psp); err != nil {
				return err
			}
		}
		return nil
	})
}
