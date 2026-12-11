package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// ListProviderReads handles GET /v1/provider-reads: each PSP still
// carrying work and how far it is read at its provider.
func ListProviderReads(r *httprequest.Request) {
	_, id, ok := pspContext(r)
	if !ok {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	ctx := r.Request.Context()
	psps, err := svc.ListPSPs(ctx, billing.PSPListParams{PageRequest: billing.PageRequest{Limit: 500}})
	if err != nil {
		writeRefusal(r, err, "PSP operation failed")
		return
	}
	now := r.Clock.Now()
	var ids []uuid.UUID
	for _, p := range psps.Items {
		if p.Status != billing.PSPStatusArchived {
			ids = append(ids, p.ID.UUID())
		}
	}
	q := r.State.DB.Gen(ctx)
	rows, err := q.LiveProviderReadProgress(ctx, gen.LiveProviderReadProgressParams{MerchantID: id.UUID(), PspIds: ids})
	if err != nil {
		r.InternalError("list provider reads", err)
		return
	}
	progress := make(map[uuid.UUID]gen.LiveProviderReadProgressRow, len(rows))
	for _, row := range rows {
		progress[row.PspID] = row
	}
	out := billing.ListPage[billing.ProviderRead]{Items: []billing.ProviderRead{}}
	for _, p := range psps.Items {
		if p.Status == billing.PSPStatusArchived {
			continue
		}
		read, err := providerRead(ctx, q, r.State.Rails, id.UUID(), redactPSPWebhookSecretValues(p), progress[p.ID.UUID()], now)
		if err != nil {
			r.InternalError("list provider reads", err)
			return
		}
		out.Items = append(out.Items, read)
	}
	r.JSON(http.StatusOK, out)
}

// providerRead is one PSP's catch-up, from its live counts, and its daily read.
func providerRead(ctx context.Context, q *gen.Queries, reg *rails.Registry, merchantID uuid.UUID, p billing.PSP, row gen.LiveProviderReadProgressRow, now time.Time) (billing.ProviderRead, error) {
	out := billing.ProviderRead{PSP: p, Readable: readable(reg, p.Rail)}
	var nextAt *time.Time
	if row.Queued > 0 {
		next, err := q.NextPreparatoryPSPReadDue(ctx, gen.NextPreparatoryPSPReadDueParams{MerchantID: merchantID, PspID: p.ID.UUID()})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return out, err
		}
		if err == nil {
			nextAt = new(next.UTC())
		}
	}
	out.CatchUp = providerCatchUp(row, nextAt, now)
	mark, err := q.GetPSPTransactionsMark(ctx, gen.GetPSPTransactionsMarkParams{MerchantID: merchantID, PspID: p.ID.UUID()})
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.DailyRead.Through = new(mark.WatermarkAt.UTC())
	out.DailyRead.NextAt = new(mark.WatermarkAt.UTC().Add(reconcile.PSPTransactionsInterval))
	if mark.RowsRead != nil {
		out.DailyRead.Transactions = new(int64(*mark.RowsRead))
	}
	return out, nil
}

// providerCatchUp computes catch-up progress and ETA from a PSP's live read
// progress counts.
func providerCatchUp(row gen.LiveProviderReadProgressRow, nextAt *time.Time, now time.Time) billing.ProviderCatchUp {
	out := billing.ProviderCatchUp{
		Read:   row.Done,
		Total:  row.Done + row.Waiting,
		Queued: row.Queued,
		NextAt: nextAt,
	}
	if row.Waiting > 0 && row.DoneRecently > 0 {
		left := time.Duration(float64(time.Hour) * float64(row.Waiting) / float64(row.DoneRecently))
		out.FinishesAt = new(now.Add(left).Truncate(time.Minute))
	}
	return out
}

// readable reports whether OpenRails reads rail's subscriptions or history at
// the provider via a registered ReaderProvider or HistoryProvider capability.
func readable(reg *rails.Registry, rail billing.Rail) bool {
	if _, ok := rails.As[reconcile.ReaderProvider](reg, models.Rail(rail)); ok {
		return true
	}
	if _, ok := rails.As[reconcile.HistoryProvider](reg, models.Rail(rail)); ok {
		return true
	}
	return false
}

// transactionsReadable reports whether OpenRails reads date-windowed
// transactions at the provider via a registered TransactionsProvider.
func transactionsReadable(reg *rails.Registry, rail billing.Rail) bool {
	_, ok := rails.As[reconcile.TransactionsProvider](reg, models.Rail(rail))
	return ok
}

// CreateProviderRead handles POST /v1/provider-reads: the console's Read
// now, of subscriptions or customers named, or of a window of transactions.
func CreateProviderRead(r *httprequest.Request) {
	svc, id, ok := pspContext(r)
	if !ok {
		return
	}
	var req billing.CreateProviderReadParams
	if !r.BindJSON(&req) {
		return
	}
	ctx := r.Request.Context()
	if req.PSP.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "psp must name a PSP").WithParam("psp"))
		return
	}
	scope, found, err := svc.PSPScopeByID(ctx, id, req.PSP.UUID())
	if err != nil {
		writeRefusal(r, err, "PSP operation failed")
		return
	}
	if !found || !scope.Declared {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "PSP not found").WithParam("psp"))
		return
	}
	if scope.Archived {
		r.APIError(api.Coded(billing.CodeInvalidParam, "an archived PSP cannot be read; unarchive it first").WithParam("psp"))
		return
	}
	if !readable(r.State.Rails, billing.Rail(scope.Rail)) {
		r.APIError(api.Coded(billing.CodeInvalidParam, "OpenRails does not read this provider's subscriptions or transactions yet").WithParam("psp"))
		return
	}
	named := len(req.Subscriptions) + len(req.Customers)
	window := req.From != nil || req.To != nil
	now := r.Clock.Now()
	switch {
	case named == 0 && !window:
		r.APIError(api.Coded(billing.CodeInvalidParam, "name subscriptions, customers or a window of transactions; a new import reads the whole account").WithParam("subscriptions"))
		return
	case named > billing.MaxBatchItems:
		r.APIError(api.Coded(billing.CodeInvalidParam, fmt.Sprintf("name at most %d subscriptions and customers together", billing.MaxBatchItems)).WithParam("subscriptions"))
		return
	case window && (req.From == nil || req.To == nil):
		r.APIError(api.Coded(billing.CodeInvalidParam, "a window needs both from and to").WithParam("from"))
		return
	case window && !transactionsReadable(r.State.Rails, billing.Rail(scope.Rail)):
		r.APIError(api.Coded(billing.CodeInvalidParam, "OpenRails does not read transaction windows for this provider yet").WithParam("from"))
		return
	case window && (!req.From.Before(*req.To) || req.From.After(now)):
		r.APIError(api.Coded(billing.CodeInvalidParam, "from must be before to, and not in the future").WithParam("from"))
		return
	case window && req.To.Sub(*req.From) > reconcile.MaxReadWindow:
		r.APIError(api.Coded(billing.CodeInvalidParam, "a window spans at most 92 days").WithParam("to"))
		return
	}
	out := billing.ProviderReadRequest{}
	err = r.State.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := r.State.DB.NewWithPgxTx(tx)
		if named > 0 {
			n, err := reconcile.QueueRequestedReads(ctx, d, id.UUID(), scope.ID, uuidutil.Of(req.Subscriptions), uuidutil.Of(req.Customers), now)
			if err != nil {
				return err
			}
			out.Subscriptions = n
		}
		if window {
			from, to := req.From.UTC().Truncate(time.Second), req.To.UTC().Truncate(time.Second)
			if _, err := d.InsertRiverJobTx(ctx, tx, reconcile.PSPTransactionsArgs{MerchantID: id.UUID(), PSPID: scope.ID, From: from, To: to}, nil); err != nil {
				return err
			}
			out.From, out.To = &from, &to
		}
		return nil
	})
	if err != nil {
		r.InternalError("read provider", err)
		return
	}
	r.JSON(http.StatusAccepted, out)
}
