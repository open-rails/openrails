package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// Price migrations move subscribers to another price at their renewal; a
// subscription's pending move reads as its scheduled_change.

func priceMigrationsReady(r *httprequest.Request) bool {
	if r.State.PriceMigrationService == nil {
		r.ErrorCode(billing.CodeInternalError, "price migration service unavailable")
		return false
	}
	return true
}

func priceMigrationIDParam(r *httprequest.Request) (billing.PriceMigrationID, bool) {
	id, err := billing.ParsePriceMigrationID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "invalid price migration ID").WithParam("id"))
		return id, false
	}
	return id, true
}

// CreatePriceMigration moves the subscribers and answers the migration.
func CreatePriceMigration(r *httprequest.Request) {
	var body billing.CreatePriceMigrationParams
	if !r.BindJSON(&body) || !priceMigrationsReady(r) {
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	out, err := svc.CreatePriceMigration(r.Request.Context(), body)
	if err != nil {
		writeRefusal(r, err, "price migration failed")
		return
	}
	r.JSON(http.StatusCreated, out)
}

// PreviewPriceMigration answers what creating it would do, writing nothing.
func PreviewPriceMigration(r *httprequest.Request) {
	var body billing.CreatePriceMigrationParams
	if !r.BindJSON(&body) || !priceMigrationsReady(r) {
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	out, err := svc.PreviewPriceMigration(r.Request.Context(), body)
	if err != nil {
		writeRefusal(r, err, "price migration preview failed")
		return
	}
	r.SuccessJSON(out)
}

// ListPriceMigrations is one page of the merchant's migrations, newest first.
func ListPriceMigrations(r *httprequest.Request) {
	var params billing.PriceMigrationListParams
	if !bindList(r, &params, &params.PageRequest) || !priceMigrationsReady(r) {
		return
	}
	var ok bool
	if params.IDs, ok = listIDs(r, params.IDs); !ok {
		return
	}
	out, err := r.State.PriceMigrationService.List(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "price migration list failed")
		return
	}
	r.SuccessJSON(out)
}

// GetPriceMigration reads one migration with its moves counted.
func GetPriceMigration(r *httprequest.Request) {
	id, ok := priceMigrationIDParam(r)
	if !ok || !priceMigrationsReady(r) {
		return
	}
	out, err := r.State.PriceMigrationService.Get(r.Request.Context(), id)
	if err != nil {
		writeRefusal(r, err, "price migration read failed")
		return
	}
	r.SuccessJSON(out)
}

// CancelPriceMigration stops its moves not yet applied or pushed.
func CancelPriceMigration(r *httprequest.Request) {
	id, ok := priceMigrationIDParam(r)
	if !ok || !priceMigrationsReady(r) {
		return
	}
	out, err := r.State.PriceMigrationService.Cancel(r.Request.Context(), id)
	if err != nil {
		writeRefusal(r, err, "price migration cancel failed")
		return
	}
	r.SuccessJSON(out)
}
