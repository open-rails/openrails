package handlers

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/modules/idempotency"
)

// applyCatalogOperation names catalog applies in the idempotency store.
const applyCatalogOperation = "catalog_documents.apply"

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
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	ctx := r.Request.Context()
	key := strings.TrimSpace(r.Header("Idempotency-Key"))
	if key == "" {
		receipt, err := svc.ApplyCatalog(ctx, *application)
		if err != nil {
			writeRefusal(r, err, "catalog operation failed")
			return
		}
		r.JSON(http.StatusOK, receipt)
		return
	}
	if r.State.Idempotency == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "catalog apply unavailable")
		return
	}
	sum, err := application.CanonicalDigest()
	if err != nil {
		r.ErrorCode(billing.CodeInvalidRequestBody, err.Error())
		return
	}
	digest := hex.EncodeToString(sum[:])
	claim, rec, err := r.State.Idempotency.Begin(ctx, applyCatalogOperation, key)
	if err != nil {
		r.InternalError("claim idempotency key", err)
		return
	}
	if claim == nil {
		replayCatalogApply(r, rec, digest)
		return
	}
	work, stop := claim.Hold(ctx)
	receipt, err := svc.ApplyCatalog(db.WithCommitGuard(work, claim.InTx), *application)
	stop()
	if err != nil {
		_ = claim.Fail(ctx, err)
		writeRefusal(r, err, "catalog operation failed")
		return
	}
	stored, err := json.Marshal(catalogApplyReplay{Digest: digest, Receipt: receipt})
	if err == nil {
		err = claim.Complete(ctx, stored)
	}
	if err != nil && !errors.Is(err, idempotency.ErrClaimLost) {
		r.InternalError("settle idempotency key", err)
		return
	}
	r.JSON(http.StatusOK, receipt)
}

// catalogApplyReplay is what an apply's key answers again.
type catalogApplyReplay struct {
	Digest  string                             `json:"digest"`
	Receipt *billing.CatalogApplicationReceipt `json:"receipt"`
}

func replayCatalogApply(r *httprequest.Request, rec *idempotency.Record, digest string) {
	if rec == nil || rec.Status != idempotency.StatusSucceeded {
		r.ErrorCode(billing.CodeIdempotencyKeyInUse, "")
		return
	}
	var first catalogApplyReplay
	if err := json.Unmarshal(rec.Result, &first); err != nil {
		r.InternalError("read idempotency key", err)
		return
	}
	if first.Digest != digest {
		r.ErrorCode(billing.CodeIdempotencyKeyReused, "the Idempotency-Key was first sent with another catalog document")
		return
	}
	r.JSON(http.StatusOK, first.Receipt)
}

// GetCatalogDocument reads the catalog as the document ApplyCatalog takes.
func GetCatalogDocument(r *httprequest.Request) {
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	document, err := svc.CatalogDocument(r.Request.Context())
	if err != nil {
		writeRefusal(r, err, "catalog operation failed")
		return
	}
	r.JSON(http.StatusOK, document)
}
