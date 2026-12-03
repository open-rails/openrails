package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"

	httprequest "github.com/open-rails/openrails/internal/http/request"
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
	var book billing.DeclaredBilling
	if !r.BindJSON(&book) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	res, err := svc.ImportBilling(r.Request.Context(), book, preview)
	if err != nil {
		writeRefusal(r, err, "billing import failed")
		return
	}
	r.JSON(http.StatusOK, res)
}
