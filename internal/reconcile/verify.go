package reconcile

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// Verifier wakes the provider-read queue when a subscription becomes unverified.
type Verifier struct {
	DB            *db.DB
	Clock         clockwork.Clock
	Builder       MerchantFetcherBuilder
	DeferDelete   subscriptions.ProviderCancelScheduler
	Notifications *subscriptions.NotificationService
	Log           *slog.Logger

	once     sync.Once
	listener sync.WaitGroup
	stop     context.CancelFunc
	vaults   vaultRosters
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
					if err := v.wakeRead(ctx, mid, psp, true); err != nil && ctx.Err() == nil {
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

// RetryDue recovers queued reads whose wake-up was missed. Already scheduled
// jobs keep their own pacing and backoff.
func (v *Verifier) RetryDue(ctx context.Context) error {
	v.init()
	accounts, err := v.DB.GenDirectory().ListDuePSPReadAccounts(ctx, v.Clock.Now().UTC())
	if err != nil {
		return err
	}
	var errs error
	for _, account := range accounts {
		errs = errors.Join(errs, v.wakeRead(ctx, account.MerchantID, account.PspID, false))
	}
	return errs
}

func (v *Verifier) wakeRead(ctx context.Context, mid, psp uuid.UUID, immediate bool) error {
	return v.DB.MerchantTx(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context, tx pgx.Tx) error {
		d := v.DB.NewWithPgxTx(tx)
		if immediate {
			return WakePSPReads(ctx, d, mid, psp)
		}
		_, err := d.InsertRiverJobTx(ctx, tx, PSPReadsArgs{MerchantID: mid, PSPID: psp}, nil)
		return err
	})
}

func (v *Verifier) lifecycle() *subscriptions.SubscriptionLifecycleService {
	lc := subscriptions.NewSubscriptionLifecycleService(v.DB, nil, nil, nil, v.Notifications, nil, v.Clock)
	lc.SetConfig(v.Builder.Config)
	if v.DeferDelete != nil {
		lc.SetProviderCancelScheduler(v.DeferDelete)
	}
	return lc
}

// Pass reads the merchant's queued verifications as part of an operator refresh.
func (v *Verifier) Pass(ctx context.Context, mid billing.MerchantID) error {
	v.init()
	psps, err := v.DB.Gen(ctx).ExpeditePSPVerifications(ctx, gen.ExpeditePSPVerificationsParams{MerchantID: mid.UUID(), Now: v.Clock.Now().UTC()})
	if err != nil {
		return err
	}
	var errs error
	seen := map[uuid.UUID]bool{}
	for _, psp := range psps {
		if seen[psp] {
			continue
		}
		seen[psp] = true
		_, err := v.readQueued(ctx, mid, psp, true)
		errs = errors.Join(errs, err)
	}
	return errs
}
