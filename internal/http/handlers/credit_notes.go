package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// CreateCreditNote handles POST /v1/credit-notes.
func CreateCreditNote(r *httprequest.Request) {
	var body billing.CreateCreditNoteParams
	if !r.BindJSON(&body) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, replayed, err := svc.CreateCreditNote(r.Request.Context(), r.Header("Idempotency-Key"), body)
	if err != nil {
		writeRefusal(r, err, "credit note creation failed")
		return
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
		r.SetHeader("Idempotent-Replayed", "true")
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(status, out)
}

// PreviewCreditNote handles POST /v1/credit-notes/preview.
func PreviewCreditNote(r *httprequest.Request) {
	var body billing.CreateCreditNoteParams
	if !r.BindJSON(&body) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.PreviewCreditNote(r.Request.Context(), body)
	if err != nil {
		writeRefusal(r, err, "credit note preview failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(out)
}

// ListCreditNotes handles GET /v1/credit-notes.
func ListCreditNotes(r *httprequest.Request) {
	var params billing.CreditNoteListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.ListCreditNotes(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "credit note list failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(out)
}

// GetCreditNote handles GET /v1/credit-notes/{id}.
func GetCreditNote(r *httprequest.Request) {
	id, err := billing.ParseCreditNoteID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "Credit note not found.").WithParam("credit_note"))
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.GetCreditNote(r.Request.Context(), id)
	if err != nil {
		writeRefusal(r, err, "credit note read failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(out)
}
