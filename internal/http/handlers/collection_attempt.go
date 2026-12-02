package handlers

import (
	"net/http"

	httprequest "github.com/open-rails/openrails/internal/http/request"
	billingservice "github.com/open-rails/openrails/internal/service"
)

func GetMyInvoiceCollectionAttempt(r *httprequest.Request) {
	actor := invoiceActor(r, false)
	if actor == nil {
		return
	}
	readInvoiceCollectionAttempt(r, actor)
}

func GetInvoiceCollectionAttempt(r *httprequest.Request) { readInvoiceCollectionAttempt(r, nil) }

func readInvoiceCollectionAttempt(r *httprequest.Request, actor *billingservice.InvoiceActor) {
	id, ok := invoiceID(r)
	if !ok {
		return
	}
	key := invoiceKey(r)
	if key == "" {
		return
	}
	svc := invoiceService(r)
	if svc == nil {
		return
	}
	receipt, err := svc.GetInvoiceCollectionAttempt(r.Request.Context(), actor, id, key)
	if err != nil {
		writeInvoiceError(r, err)
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, receipt)
}

func GetMyCheckoutCollectionAttempt(r *httprequest.Request) {
	actor := invoiceActor(r, false)
	if actor != nil {
		readCheckoutCollectionAttempt(r, actor)
	}
}

func GetCheckoutSessionCollectionAttempt(r *httprequest.Request) {
	readCheckoutCollectionAttempt(r, nil)
}

func readCheckoutCollectionAttempt(r *httprequest.Request, actor *billingservice.InvoiceActor) {
	id, ok := checkoutSessionID(r)
	if !ok {
		return
	}
	key := invoiceKey(r)
	if key == "" {
		return
	}
	svc := invoiceService(r)
	if svc == nil {
		return
	}
	result, err := svc.GetCheckoutSessionCollectionAttempt(r.Request.Context(), actor, id, key)
	if err != nil {
		writeInvoiceError(r, err)
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, result)
}
