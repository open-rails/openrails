package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/railresolve"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/pspimport"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// Webhooks are wake-up signals. This worker is the coalesced dirty-flag
// fetch: unique per (merchant, PSP, rail, subscription reference) with a
// short debounce, so a burst of events about one subscription collapses to
// one provider fetch, converged through the decider. Provider outages leave
// the job retrying, access intact.

const (
	KindSubscriptionConverge = jobargs.KindSubscriptionConverge

	// SubscriptionConvergeDebounce delays the fetch so a burst of events about
	// one subscription (dunning storms, renewal event fans) coalesces into one
	// provider read.
	SubscriptionConvergeDebounce = jobargs.WakeDebounce
)

// SubscriptionConvergeArgs identifies one dirty subscription.
type SubscriptionConvergeArgs = jobargs.SubscriptionConvergeArgs

// SubscriptionConvergeEnqueuer implements webhooks.SubscriptionConvergeEnqueuer
// on the enqueue-only River client.
type SubscriptionConvergeEnqueuer struct {
	Client *river.Client[pgx.Tx]
	// Debounce overrides SubscriptionConvergeDebounce (tests); zero = default.
	Debounce time.Duration
	// Now is River's clock when injected in tests; nil uses real time.
	Now func() time.Time
}

func NewSubscriptionConvergeEnqueuer(client *river.Client[pgx.Tx]) *SubscriptionConvergeEnqueuer {
	return &SubscriptionConvergeEnqueuer{Client: client}
}

func (e *SubscriptionConvergeEnqueuer) EnqueueSubscriptionConverge(ctx context.Context, req webhooks.ConvergeRequest) error {
	if e == nil || e.Client == nil {
		return fmt.Errorf("subscription converge enqueuer: river client unavailable")
	}
	if req.PSPID == uuid.Nil {
		return db.ErrNoPSPInContext
	}
	return jobargs.EnqueueWake(ctx, jobargs.WakeClient{River: e.Client, Clock: e.Now}, SubscriptionConvergeArgs{
		MerchantID:            req.MerchantID,
		PSPID:                 req.PSPID,
		Rail:                  strings.ToLower(strings.TrimSpace(req.Rail)),
		SubscriptionReference: strings.TrimSpace(req.SubscriptionReference),
		EventType:             req.EventType,
		EventCreated:          req.EventCreated,
	}, e.Debounce)
}

// SubscriptionConvergeWorker fetches provider truth for one subscription and
// converges the local row through the registered rails.SubscriptionConverger.
type SubscriptionConvergeWorker struct {
	Registry *rails.Registry
	WorkerDefaults[SubscriptionConvergeArgs]
	DB     *db.DB
	Config *billing.Config
	Rails  railresolve.Source
	Clock  clockwork.Clock

	PriceService                 *catalog.PriceService
	ProductService               *catalog.ProductService
	SubscriptionRepo             *subscriptions.SubscriptionRepo
	SubscriptionLifecycleService *subscriptions.SubscriptionLifecycleService
	PaymentService               *payments.PaymentService
	// Importer adopts live NMI subscriptions OpenRails does not hold.
	Importer func() *pspimport.Importer
	Contacts identity.Directory
	Log      *slog.Logger
}

func (SubscriptionConvergeWorker) Kind() string { return KindSubscriptionConverge }

func (w *SubscriptionConvergeWorker) Work(ctx context.Context, job *river.Job[SubscriptionConvergeArgs]) error {
	if w.DB == nil {
		return river.JobCancel(errors.New("subscription converge: db not configured"))
	}
	if job == nil {
		return river.JobCancel(errors.New("subscription converge: missing job"))
	}
	args := job.Args
	if args.PSPID == uuid.Nil || args.MerchantID == uuid.Nil || strings.TrimSpace(args.Rail) == "" || strings.TrimSpace(args.SubscriptionReference) == "" {
		if w.Log != nil {
			w.Log.WarnContext(ctx, "subscription converge: incomplete identity; canceling job", "merchant_id", args.MerchantID, "rail", args.Rail, "reference", args.SubscriptionReference)
		}
		return river.JobCancel(errors.New("subscription converge: incomplete identity"))
	}

	if args.After != 0 && predecessorRunning(ctx, args.After) {
		// Converge in order: the older fetch must not commit after this one.
		return river.JobSnooze(SubscriptionConvergeDebounce)
	}

	now := timeutil.FirstClock(w.Clock).Now()
	mctx := db.WithPSPID(merchant.WithID(ctx, billing.MerchantID(args.MerchantID)), args.PSPID)
	err := w.DB.RunInMerchantConn(mctx, func(cctx context.Context) error {
		_, cerr := w.convergeOne(cctx, args)
		if errors.Is(cerr, blocks.ErrCauseFixed) {
			// The cause was fixed while this read was in flight: read again.
			_, cerr = w.convergeOne(cctx, args)
		}
		if reconcile.IsCredentialsRefused(cerr) {
			if recErr := reconcile.RecordPSPRead(cctx, w.DB, args.MerchantID, args.PSPID, now, cerr); recErr != nil {
				logx.Or(w.Log).WarnContext(cctx, "subscription converge: record credentials refusal failed",
					"merchant_id", args.MerchantID, "psp_id", args.PSPID, logx.Err(recErr))
			}
		}
		return cerr
	})
	return subscriptionConvergeOutcome(ctx, w.Log, err, timeutil.FirstClock(w.Clock).Now())
}

func subscriptionConvergeOutcome(ctx context.Context, log *slog.Logger, err error, now time.Time) error {
	if err == nil || errors.Is(err, railresolve.ErrPSPArchived) {
		return nil
	}
	// A held PSP waits for its configuration to change, which wakes it.
	if h, ok := holds.AsPSPHeld(err); ok {
		return holds.ParkPSPHeld(ctx, log, h)
	}
	if reconcile.IsCredentialsRefused(err) {
		return river.JobCancel(err)
	}
	if until, ok := reconcile.BackoffUntil(err); ok {
		return river.JobSnooze(max(until.Sub(now), time.Second))
	}
	// Retryable: provider API down / transient DB failure — the job IS the
	// dirty mark; River backoff re-fetches and converges later. Access intact.
	return err
}

func (w *SubscriptionConvergeWorker) convergeOne(ctx context.Context, args SubscriptionConvergeArgs) (uuid.UUID, error) {
	if args.EventType != "" {
		ctx = payments.ObservedVia(ctx, "webhook") // the provider answers it fetches were announced by a webhook
	}
	converger, ok := rails.As[rails.SubscriptionConverger](w.Registry, models.Rail(args.Rail))
	if !ok {
		w.Log.WarnContext(ctx, "subscription converge: rail has no fetch-and-converge implementation; dropping", "rail", args.Rail)
		return uuid.Nil, nil
	}
	env := &webhooks.ConvergeEnv{
		DB:                           w.DB,
		Clock:                        w.Clock,
		RailConfigs:                  w.Rails,
		PriceService:                 w.PriceService,
		ProductService:               w.ProductService,
		SubscriptionRepo:             w.SubscriptionRepo,
		SubscriptionLifecycleService: w.SubscriptionLifecycleService,
		PaymentService:               w.PaymentService,
		Contacts:                     w.Contacts,
		Log:                          w.Log,
	}
	if w.Importer != nil {
		if im := w.Importer(); im != nil {
			env.Adopter = im
		}
	}
	return converger.ConvergeSubscription(ctx, env, rails.SubscriptionConvergeRequest{
		MerchantID:            args.MerchantID,
		PSPID:                 args.PSPID,
		Rail:                  args.Rail,
		SubscriptionReference: args.SubscriptionReference,
		EventType:             args.EventType,
		EventCreated:          args.EventCreated,
	})
}
