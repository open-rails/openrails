package handlers

import (
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// ListConnections handles GET /v1/connections: each PSP still
// carrying work, with how its webhooks arrive and what waits for a read of
// it.
func ListConnections(r *httprequest.Request) {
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
	since := r.Clock.Now().Truncate(24 * time.Hour).Add(-24 * time.Hour)
	rows, err := r.State.DB.Gen(ctx).ListPSPConnections(ctx, gen.ListPSPConnectionsParams{MerchantID: id.UUID(), ErrorsSince: since})
	if err != nil {
		r.InternalError("list connections", err)
		return
	}
	health := make(map[uuid.UUID]gen.ListPSPConnectionsRow, len(rows))
	for _, row := range rows {
		health[row.PspID] = row
	}
	out := billing.ListPage[billing.Connection]{Items: []billing.Connection{}}
	for _, p := range psps.Items {
		if p.Status == billing.PSPStatusArchived {
			continue
		}
		row := health[p.ID.UUID()]
		var received *time.Time
		if row.LastWebhookAt != nil {
			received = new(row.LastWebhookAt.UTC())
		}
		out.Items = append(out.Items, billing.Connection{PSP: p,
			Webhooks:            billing.ConnectionWebhooks{LastReceivedAt: received, Errors: row.WebhookErrors, ErrorsSince: since},
			Reads:               billing.ConnectionReads{Queued: row.QueuedReads},
			ActiveSubscriptions: row.ActiveSubscriptions})
	}
	r.JSON(http.StatusOK, out)
}
