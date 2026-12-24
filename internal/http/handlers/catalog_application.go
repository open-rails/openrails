package handlers

import (
	"io"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// ApplyCatalog applies a catalog document, JSON or YAML. A retry under the
// first request's Idempotency-Key answers its receipt; without a key, applying
// again reconciles the document with the catalog as it is then.
func ApplyCatalog(r *httprequest.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Request.Body, catalog.MaxApplicationBytes+1))
	if err != nil {
		r.ErrorCode(billing.CodeInvalidRequestBody, "could not read catalog application")
		return
	}
	var application *catalog.Application
	contentType := strings.TrimSpace(strings.SplitN(r.Request.Header.Get("Content-Type"), ";", 2)[0])
	switch contentType {
	case "application/yaml", "application/x-yaml", "text/yaml":
		application, err = catalog.ParseApplicationYAML(body)
	case "application/json", "":
		application, err = catalog.ParseApplicationJSON(body)
	default:
		r.ErrorCode(billing.CodeUnsupportedMediaType, "catalog applications require JSON or YAML")
		return
	}
	if err != nil {
		r.ErrorCode(billing.CodeInvalidRequestBody, err.Error())
		return
	}
	svc, ok := catalogManager(r)
	if !ok {
		return
	}
	receipt, err := svc.ApplyCatalogWithKey(r.Request.Context(), r.Header("Idempotency-Key"), *application)
	if err != nil {
		writeRefusal(r, err, "catalog operation failed")
		return
	}
	r.JSON(http.StatusOK, receipt)
}

// GetCatalogDocument reads the catalog as the document ApplyCatalog takes.
// One ApplyCatalog would refuse as one file carries the reason in
// OpenRails-Catalog-Not-Applicable.
func GetCatalogDocument(r *httprequest.Request) {
	svc, ok := catalogManager(r)
	if !ok {
		return
	}
	document, err := svc.CatalogDocument(r.Request.Context())
	if err != nil {
		writeRefusal(r, err, "catalog operation failed")
		return
	}
	if err := svc.CatalogDocumentRefusal(*document); err != nil {
		r.SetHeader("OpenRails-Catalog-Not-Applicable", err.Error())
	}
	r.JSON(http.StatusOK, document)
}
