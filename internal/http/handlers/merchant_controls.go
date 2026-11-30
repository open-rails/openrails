package handlers

import (
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/controls"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
)

// GetMerchantControls handles GET /v1/merchant/controls.
func GetMerchantControls(r *httprequest.Request) {
	mid, ok := controlsMerchant(r)
	if !ok {
		return
	}
	c, err := (controls.View{DB: r.State.DB}).Get(r.Request.Context(), mid.UUID())
	if err != nil {
		r.InternalError("read merchant controls failed", err)
		return
	}
	r.SuccessJSON(merchantControlsView(c))
}

// UpdateMerchantControls handles PATCH /v1/merchant/controls: the person
// deciding is who the change records.
func UpdateMerchantControls(r *httprequest.Request) {
	var params billing.UpdateMerchantControlsParams
	if !r.BindJSON(&params) {
		return
	}
	reason := strings.TrimSpace(params.Reason)
	if reason == "" || len(reason) > 2000 {
		r.ErrorCode(billing.CodeInvalidParam, "reason is required (at most 2000 bytes)")
		return
	}
	var change controls.Change
	if params.Writes.Set {
		mode, ok := controls.ParseMode(string(params.Writes.Value))
		if params.Writes.Null || !ok {
			r.ErrorCode(billing.CodeInvalidParam, "writes is full, limited or readonly")
			return
		}
		change.Writes = &mode
	}
	for _, f := range []struct {
		field catalog.Field[bool]
		to    **bool
		name  string
	}{{params.RebillsHeld, &change.RebillsHeld, "rebills_held"}, {params.DestructiveArmed, &change.DestructiveArmed, "destructive_armed"}} {
		if !f.field.Set {
			continue
		}
		if f.field.Null {
			r.ErrorCode(billing.CodeInvalidParam, f.name+" is true or false")
			return
		}
		value := f.field.Value
		*f.to = &value
	}
	if change == (controls.Change{}) {
		r.ErrorCode(billing.CodeInvalidParam, "name writes, rebills_held or destructive_armed")
		return
	}
	mid, ok := controlsMerchant(r)
	if !ok {
		return
	}
	after, _, err := controls.Apply(r.Request.Context(), r.State.DB, mid, change, personActor(r), reason, r.Clock.Now())
	if err != nil {
		r.InternalError("change merchant controls failed", err)
		return
	}
	r.SuccessJSON(merchantControlsView(after))
}

func controlsMerchant(r *httprequest.Request) (billing.MerchantID, bool) {
	mid, err := merchant.Require(r.Request.Context())
	if err != nil {
		r.ErrorCode(billing.CodePermissionRequired, "")
		return billing.MerchantID{}, false
	}
	if r.State == nil || r.State.DB == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "")
		return billing.MerchantID{}, false
	}
	return mid, true
}

func merchantControlsView(c controls.Controls) billing.MerchantControls {
	out := billing.MerchantControls{
		Writes: billing.ProviderWrites(c.Writes.String()), RebillsHeld: c.RebillsHeld, DestructiveArmed: c.DestructiveArmed,
		BookArmed: c.BookArmed, FirstPullCompletedAt: c.FirstPullCompletedAt,
	}
	if c.ChangedBy != "" {
		by, reason, at := c.ChangedBy, c.Reason, c.ChangedAt
		out.ChangedBy, out.Reason, out.ChangedAt = &by, &reason, &at
	}
	return out
}
