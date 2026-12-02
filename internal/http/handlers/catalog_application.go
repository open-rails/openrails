package handlers

import (
	"io"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// ApplyCatalog applies a catalog document, JSON or YAML.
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
	// A request body refuses what a document would ignore.
	if ignored := application.Ignored(); len(ignored) > 0 {
		r.ErrorCode(billing.CodeInvalidRequestBody, ignored[0])
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	receipt, err := svc.ApplyCatalog(r.Request.Context(), *application)
	if err != nil {
		writeCatalogError(r, err)
		return
	}
	r.JSON(http.StatusOK, receipt)
}

// GetCatalogDocument reads the catalog as the document ApplyCatalog takes.
func GetCatalogDocument(r *httprequest.Request) {
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	document, err := svc.CatalogDocument(r.Request.Context())
	if err != nil {
		writeCatalogError(r, err)
		return
	}
	r.JSON(http.StatusOK, document)
}
