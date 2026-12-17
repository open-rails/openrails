package handlers

import (
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strconv"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/archivewire"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantarchive"
	billingservice "github.com/open-rails/openrails/internal/service"
)

// ExportBillingArchive completes the bounded snapshot before publishing HTTP
// headers. Disk spooling keeps memory bounded and lets preflight or snapshot
// failures return the ordinary error envelope instead of a partial success.
func ExportBillingArchive(r *httprequest.Request) {
	mid, err := merchant.Require(r.Request.Context())
	if err != nil || r.State == nil || r.State.DB == nil {
		writeMerchantArchiveError(r, nil)
		return
	}
	file, err := os.CreateTemp("", "openrails-billing-archive-*")
	if err != nil {
		writeMerchantArchiveError(r, nil)
		return
	}
	defer func() { _ = file.Close(); _ = os.Remove(file.Name()) }()
	if err := merchantarchive.Export(r.Request.Context(), r.State.DB, r.Clock, mid, file); err != nil {
		writeMerchantArchiveError(r, err)
		return
	}
	info, err := file.Stat()
	if err != nil {
		writeMerchantArchiveError(r, nil)
		return
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		writeMerchantArchiveError(r, nil)
		return
	}
	r.SetHeader("Content-Type", "application/x-ndjson")
	r.SetHeader("Content-Disposition", `attachment; filename="merchant-billing.ndjson"`)
	r.SetHeader("Cache-Control", "no-store")
	r.SetHeader("Content-Length", strconv.FormatInt(info.Size(), 10))
	if err := r.Stream(http.StatusOK, file); err != nil {
		panic(http.ErrAbortHandler)
	}
}

// ImportBillingArchive spools and verifies the whole upload before Restore
// opens its transaction, so a slow client holds no lock.
func ImportBillingArchive(r *httprequest.Request) {
	mid, err := merchant.Require(r.Request.Context())
	if err != nil || r.State == nil || r.State.DB == nil {
		writeMerchantArchiveError(r, nil)
		return
	}
	file, err := os.CreateTemp("", "openrails-billing-import-*")
	if err != nil {
		writeMerchantArchiveError(r, nil)
		return
	}
	defer func() { _ = file.Close(); _ = os.Remove(file.Name()) }()
	if _, err := archivewire.CopyVerified(file, r.BodyWithIdleTimeout()); err != nil {
		var disk *fs.PathError
		if !errors.As(err, &disk) {
			err = &merchantarchive.Error{Code: "invalid_artifact", Err: err}
		}
		writeMerchantArchiveError(r, err)
		return
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		writeMerchantArchiveError(r, nil)
		return
	}
	result, err := merchantarchive.Restore(r.Request.Context(), r.State.DB, r.Clock, mid, file)
	if err != nil {
		writeMerchantArchiveError(r, err)
		return
	}
	r.State.MerchantChanged(mid)
	r.JSON(http.StatusOK, billing.BillingArchiveImport{
		MerchantID: mid, Digest: result.Digest, Rows: result.Rows, AlreadyImported: result.Replayed,
	})
}

func writeMerchantArchiveError(r *httprequest.Request, err error) {
	out := billingservice.RefusalOf(err)
	if out == nil {
		out = api.Coded(billing.CodeBillingArchiveUnavailable, "billing archive operation failed")
	} else if out.Code == billing.CodeRequestBodyTooLarge {
		out = api.Coded(billing.CodeRequestBodyTooLarge, "billing archive exceeds its size limit")
	}
	// Do not expose PostgreSQL failing-row details or archive/provider bytes;
	// the operator's log keeps the cause.
	if err != nil {
		cause := err
		var failure *merchantarchive.Error
		if errors.As(err, &failure) && failure.Err != nil {
			cause = failure.Err
		}
		level, msg := slog.LevelWarn, "billing archive refused"
		if out.HTTPStatus >= http.StatusInternalServerError {
			level, msg = slog.LevelError, "billing archive failed"
		}
		r.Log.Log(r.Request.Context(), level, msg, logx.Err(err), "cause", logx.Redact(cause.Error()), "code", out.Code)
	}
	out.WithRequestID(r.RequestID())
	r.JSON(out.HTTPStatus, out.ToResponse())
}
