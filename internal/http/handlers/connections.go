package handlers

import (
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// ListConnections handles GET /v1/merchant/connections: each PSP still
// carrying work, with how its webhooks arrive and what waits for a read of
// it.
func ListConnections(r *httprequest.Request) {
	svc, id, ok := pspContext(r)
	if !ok {
		return
	}
	ctx := r.Request.Context()
	psps, err := svc.ListPSPs(ctx, id, billing.PSPListParams{PageRequest: billing.PageRequest{Limit: 500}})
	if err == nil {
		err = markArmed(r, svc, id, psps.Items)
	}
	if err != nil {
		writePSPError(r, err)
		return
	}
	since := r.Clock.Now().UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour)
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
		if row.LastAcceptedAt != nil {
			received = new(row.LastAcceptedAt.UTC())
		}
		out.Items = append(out.Items, billing.Connection{PSP: p,
			Webhooks: billing.ConnectionWebhooks{LastReceivedAt: received, Errors: row.WebhookErrors, ErrorsSince: since},
			Reads:    billing.ConnectionReads{Queued: row.QueuedReads}})
	}
	r.JSON(http.StatusOK, out)
}
