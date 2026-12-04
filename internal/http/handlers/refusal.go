package handlers

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/destructive"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payment"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/service"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// writeRefusal answers a refusal (Refusal) by its status and code. Any other
// error is an internal failure: a stable message, the cause logged against
// the request id, never raw driver text.
func writeRefusal(r *httprequest.Request, err error, internalMessage string) {
	if out := Refusal(err); out != nil {
		r.APIError(out)
		return
	}
	r.InternalError(internalMessage, err)
}

// setRetryAfter names when a destructive action the breaker refused may be
// tried again.
func setRetryAfter(r *httprequest.Request, err error) {
	if errors.Is(err, destructive.ErrHeld) {
		r.SetHeader("Retry-After", strconv.FormatInt(int64(destructive.HeldRetryAfter/time.Second), 10))
	}
}

// Refusal is err as the API answers it, the same over HTTP and in process:
// merchant configuration out of reach (Vault) as a retryable 503, an invoice
// line's, card, money or PSP refusal, a record not found, and every typed
// refusal refusalOf knows. Nil is an internal failure.
func Refusal(err error) *api.APIError {
	var line *invoices.LineError
	var blocked *payment.CardAttemptsBlockedError
	var refused *paymentmethods.PaymentMethodError
	var lastActive *merchants.LastActivePSPError
	var limited *merchants.ProbeLimitedError
	var catalogFailed *service.CatalogApplyError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &catalogFailed):
		out := api.Coded(billing.CodeCatalogApplyFailed, catalogFailed.Error())
		out.CatalogReceipt = catalogFailed.Receipt
		return out
	case errors.Is(err, merchantdocs.ErrUnavailable):
		out := api.Coded(billing.CodeServiceUnavailable, "merchant configuration is unavailable").WithCause(err)
		out.RetryAfter = merchantdocs.UnavailableRetryAfter
		return out
	case errors.As(err, &line):
		out := api.Coded(line.Code(), line.Refusal.Message).WithParam(lineParam(line.Index))
		out.Metadata = map[string]any{"code": line.Refusal.Code}
		if line.Refusal.OwnedBy != nil {
			out.Metadata["owned_by"] = *line.Refusal.OwnedBy
		}
		if line.Refusal.Hint != nil {
			out.Metadata["hint"] = *line.Refusal.Hint
		}
		if len(line.Refusal.Missing) > 0 {
			out.Metadata["missing"] = line.Refusal.Missing
		}
		return out
	case errors.As(err, &blocked):
		return cardAttemptsBlocked(blocked.RetryAfter)
	case errors.As(err, &refused):
		return railPaymentRefusalError(refused.Rail, strings.TrimSpace(refused.LocalizationID), refused.Reason)
	case errors.Is(err, payment.ErrPaymentMethodStale):
		return paymentMethodStale()
	case errors.Is(err, ledger.ErrIdempotencyKeyReused):
		return api.Coded(billing.CodeIdempotencyKeyReused, err.Error())
	case errors.Is(err, billing.ErrIdempotencyKeyReused):
		return api.Coded(billing.CodeIdempotencyKeyReused, "")
	case errors.Is(err, billing.ErrInsufficientCredits):
		return api.Coded(billing.CodeInsufficientCredits, err.Error())
	case errors.Is(err, ledger.ErrCreditGrantNotFound):
		return api.Coded(billing.CodeCreditGrantNotFound, err.Error())
	case errors.Is(err, payment.ErrCollectionValidation):
		return api.Coded(billing.CodeInvalidParam, err.Error())
	case errors.Is(err, billing.ErrMerchantUnresolved):
		return api.Coded(billing.CodeMerchantUnresolved, "")
	case errors.As(err, &lastActive):
		return api.NewAPIError(http.StatusConflict, billing.ErrorTypeInvalidRequest, billing.CodePSPLastActive, err.Error()).
			WithMetadata(map[string]any{"psp_id": lastActive.PSP.String()})
	case errors.As(err, &limited):
		out := api.NewAPIError(http.StatusTooManyRequests, billing.ErrorTypeRateLimit, billing.CodePSPProbeLimited, err.Error()).
			WithMetadata(map[string]any{"retry_after_seconds": int64((limited.RetryAfter + time.Second - 1) / time.Second)})
		out.RetryAfter = limited.RetryAfter
		return out
	}
	return refusalOf(err)
}

// refusalOf is the answer to a typed refusal, nil for any other error. A
// write posture refusal is retryable, never an internal failure.
func refusalOf(err error) *api.APIError {
	if errors.Is(err, destructive.ErrHeld) {
		out := api.Coded(billing.CodeRateLimitExceeded, destructive.ErrHeld.Error()).WithMetadata(map[string]any{"retry_after_seconds": int64(destructive.HeldRetryAfter / time.Second)})
		out.RetryAfter = destructive.HeldRetryAfter
		return out
	}
	if errors.Is(err, destructive.ErrConflict) {
		return api.Coded(billing.CodeIdempotencyKeyReused, "the operation identity already names another destructive action")
	}

	// A refusal a billing type answered, as its Validate does.
	var status *billing.StatusError
	if errors.As(err, &status) && status.Status < 500 {
		out := api.NewAPIError(status.Status, status.Type, status.Code, status.Message)
		if status.Param != nil {
			out.WithParam(*status.Param)
		}
		return out
	}

	// A coded refusal a service already answered in the wire's terms, a
	// provider's 502 among them.
	var coded *api.APIError
	if errors.As(err, &coded) {
		return coded
	}
	var refusal *apperr.Error
	if !errors.As(err, &refusal) {
		return nil
	}
	out := api.NewAPIError(refusal.Status, api.ErrorTypeForStatus(refusal.Status), refusal.Code, err.Error())
	if refusal.Status >= 500 {
		out.Message = refusal.Error()
		out.WithCause(err)
	}
	if refusal.Param != "" {
		out.WithParam(refusal.Param)
	}
	if len(refusal.Metadata) > 0 {
		out.Metadata = refusal.Metadata
	}
	return out
}
