package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog/providercatalog"
	"github.com/open-rails/openrails/internal/modules/webhooks"
)

const KindProviderObjectObserve = jobargs.KindProviderObjectObserve

// ProviderObjectObserveEnqueuer implements webhooks.ProviderObjectObserveEnqueuer
// on the enqueue-only River client.
type ProviderObjectObserveEnqueuer struct {
	Client *river.Client[pgx.Tx]
	Now    func() time.Time
}

func (e ProviderObjectObserveEnqueuer) EnqueueProviderObjectObserve(ctx context.Context, req webhooks.ObserveRequest) error {
	if req.MerchantID == uuid.Nil || req.PSPID == uuid.Nil || strings.TrimSpace(req.Ref) == "" {
		return fmt.Errorf("observe %s: incomplete identity", req.Kind)
	}
	return jobargs.EnqueueWake(ctx, jobargs.WakeClient{River: e.Client, Clock: e.Now}, jobargs.ProviderObjectObserveArgs{
		MerchantID: req.MerchantID, PSPID: req.PSPID, ObjectKind: req.Kind, Ref: strings.TrimSpace(req.Ref), EventType: req.EventType,
	}, 0)
}

// ProviderObjectObserveWorker reads one catalog object a Stripe event
// announced, read-only: a price flags its binding and keeps its own unmapped
// record true to it; a product re-reads each bound price under it. Provider
// errors retry; a lost read is caught by the next event, a pull or a verify.
type ProviderObjectObserveWorker struct {
	WorkerDefaults[jobargs.ProviderObjectObserveArgs]
	Catalogs func() *providercatalog.Catalogs
	Log      *slog.Logger
}

func (ProviderObjectObserveWorker) Kind() string { return KindProviderObjectObserve }

func (w *ProviderObjectObserveWorker) Work(ctx context.Context, job *river.Job[jobargs.ProviderObjectObserveArgs]) error {
	if job == nil {
		return river.JobCancel(errors.New("provider object observe: missing job"))
	}
	args := job.Args
	if args.MerchantID == uuid.Nil || args.PSPID == uuid.Nil || args.Ref == "" || (args.ObjectKind != "product" && args.ObjectKind != "price") {
		if w.Log != nil {
			w.Log.WarnContext(ctx, "provider object observe: incomplete identity; canceling job", "kind", args.ObjectKind, "ref", args.Ref)
		}
		return river.JobCancel(errors.New("provider object observe: incomplete identity"))
	}
	if args.After != 0 && predecessorRunning(ctx, args.After) {
		return river.JobSnooze(jobargs.WakeDebounce)
	}
	if w.Catalogs == nil {
		return river.JobCancel(errors.New("provider object observe: catalogs not wired"))
	}
	catalogs := w.Catalogs()
	if catalogs == nil || catalogs.Merchants == nil || catalogs.DB == nil {
		return river.JobCancel(errors.New("provider object observe: catalogs not wired"))
	}
	mid := billing.MerchantID(args.MerchantID)
	return catalogs.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		psp, found, err := catalogs.Merchants.PSPScopeByID(ctx, mid, args.PSPID)
		if err != nil {
			return err
		}
		if !found || psp.Archived {
			w.Log.InfoContext(ctx, "provider object observe: PSP archived or no longer declared; dropping job", "psp_id", args.PSPID)
			return nil
		}
		reader, err := catalogs.Reader(ctx, psp)
		if err != nil {
			return fmt.Errorf("observe %s %s: %w", args.ObjectKind, args.Ref, err)
		}
		if args.ObjectKind == "product" {
			refs, err := catalogs.DB.Gen(ctx).ListPSPBoundPricesOfProduct(ctx, gen.ListPSPBoundPricesOfProductParams{MerchantID: args.MerchantID, PspID: psp.ID, Product: args.Ref})
			if err != nil {
				return err
			}
			for _, ref := range refs {
				if _, _, err := catalogs.Read(ctx, reader, psp, ref); err != nil {
					return fmt.Errorf("observe price %s of product %s: %w", ref, args.Ref, err)
				}
			}
			return nil
		}
		at := catalogs.Now()
		price, found, err := reader.Price(ctx, args.Ref)
		if err != nil {
			return fmt.Errorf("observe price %s: %w", args.Ref, err)
		}
		if !found {
			price = providercatalog.Price{Ref: args.Ref, Retired: true}
		}
		flagged := false
		err = catalogs.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			var err error
			if flagged, err = providercatalog.Flag(ctx, q, args.MerchantID, psp.ID, providercatalog.Sighting{Price: price, At: at}); err != nil {
				return err
			}
			// A live price made since the PSP's last roster read is new to
			// the merchant: raise it. One the pull saw is the import's to list.
			pulled, err := q.GetPSPLastPulledAt(ctx, gen.GetPSPLastPulledAtParams{MerchantID: args.MerchantID, PspID: psp.ID})
			if err != nil {
				return err
			}
			raise := found && !price.Retired && !price.CreatedAt.IsZero() && !price.CreatedAt.Before(pulled.Truncate(time.Second))
			return blocks.SyncPrice(ctx, q, args.MerchantID, psp.ID, args.Ref, price.Retired, raise, map[string]any{"terms": price})
		})
		if err == nil && flagged {
			catalogs.Announce(mid)
		}
		return err
	})
}

// predecessorRunning reports whether the job a follow-up chains behind is
// still running. An unreadable predecessor is treated as finished.
func predecessorRunning(ctx context.Context, id int64) bool {
	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err != nil {
		return false
	}
	job, err := client.JobGet(ctx, id)
	return err == nil && job.State == rivertype.JobStateRunning
}
