package handlers

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/destructive"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/intents"
)

// CancelProviderIntents handles POST /v1/provider-operations/cancel: a
// person cancels the merchant's queued provider operations that never ran.
func CancelProviderIntents(r *httprequest.Request) {
	if r.State == nil || r.State.DB == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "provider operations unavailable")
		return
	}
	var params billing.CancelProviderOperationsParams
	if !r.BindJSON(&params) {
		return
	}
	ids := make([]uuid.UUID, 0, len(params.IDs))
	for _, id := range params.IDs {
		if id.IsZero() {
			r.ErrorCode(billing.CodeInvalidParam, "ids names an empty provider operation id")
			return
		}
		ids = append(ids, id.UUID())
	}
	ctx := destructive.BindAdmissions(r.Request.Context(), r.State.DestructiveAdmissions)
	out, err := intents.NewStore(r.State.DB).Cancel(ctx, intents.CancelRequest{
		Filter: intents.CancelFilter{IDs: ids, Type: params.Type, OriginReason: params.OriginReason},
		Reason: params.Reason, DryRun: params.DryRun,
	})
	if err != nil {
		writeRefusal(r, err, "cancel provider intents failed")
		return
	}
	r.JSON(http.StatusOK, out.View(params.DryRun))
}
