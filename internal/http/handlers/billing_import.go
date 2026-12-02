package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"

	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/billingimport"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
)

// ImportDeclaredBilling handles POST /v1/merchant/billing-import: the HTTP door to
// billingimport.Import (Client.ImportBilling's body and result). The merchant
// is the credential's. A book is a batch keyed by source ids; the body cap
// bounds a batch.
func ImportDeclaredBilling(r *httprequest.Request) {
	importDeclaredBilling(r, false)
}

// PreviewDeclaredBilling computes the same outcomes and rolls the landing back.
func PreviewDeclaredBilling(r *httprequest.Request) {
	importDeclaredBilling(r, true)
}

func importDeclaredBilling(r *httprequest.Request, preview bool) {
	var book billingimport.DeclaredBilling
	if !r.BindJSON(&book) {
		return
	}
	if book.AsOf.IsZero() {
		r.APIError(&api.APIError{
			HTTPStatus: http.StatusBadRequest,
			Type:       api.ErrorTypeInvalidRequest,
			Code:       billing.CodeAsOfRequired,
			Message:    "as_of (RFC3339 evidence horizon) is required",
		})
		return
	}
	mid, ok := merchant.FromContext(r.Request.Context())
	if !ok || mid.IsZero() {
		r.ErrorCode(billing.CodeInternalError, "merchant unresolved")
		return
	}
	if r.State == nil || r.State.DB == nil {
		r.ErrorCode(billing.CodeInternalError, "billing import unavailable")
		return
	}
	res, err := billingimport.Import(r.Request.Context(), r.Log, billingimport.Options{
		DB:         r.State.DB,
		MerchantID: mid,
		Book:       book,
		Clock:      r.Clock,
		Preview:    preview,
	})
	if err != nil {
		writeRefusal(r, err, "billing import failed")
		return
	}
	r.JSON(http.StatusOK, res)
}
