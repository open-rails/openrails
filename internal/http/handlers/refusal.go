package handlers

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	catalogmanage "github.com/open-rails/openrails/internal/modules/catalog/manage"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/service"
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

// Refusal is err as the API answers it, the same over HTTP and in process:
// merchant configuration out of reach (Vault) as a retryable 503, an invoice
// line's, card, money or PSP refusal, a record not found, and every typed
// refusal refusalOf knows. Nil is an internal failure.
func Refusal(err error) *api.APIError {
	var line *invoices.LineError
	var blocked *checkout.CardAttemptsBlockedError
	var totalChanged *checkout.TotalChangedError
	var refused *payments.PaymentMethodError
	var lastActive *merchants.LastActivePSPError
	var limited *merchants.ProbeLimitedError
	var catalogFailed *catalogmanage.CatalogApplyError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &totalChanged):
		out := api.Coded(billing.CodeTotalChanged, totalChanged.Error())
		out.CheckoutSession = totalChanged.Session
		return out
	case errors.As(err, &catalogFailed):
		out := api.Coded(billing.CodeCatalogApplyFailed, catalogFailed.Error())
		out.CatalogReceipt = catalogFailed.Receipt
		return out
	case errors.Is(err, merchantdocs.ErrUnavailable):
		message := "merchant configuration is unavailable"
		if errors.Is(err, merchantdocs.ErrWriteUncertain) {
			message = merchantdocs.ErrWriteUncertain.Error()
		}
		out := api.Coded(billing.CodeServiceUnavailable, message).WithCause(err)
		out.RetryAfter = merchantdocs.UnavailableRetryAfter
		return out
	case errors.Is(err, merchantdocs.ErrWriteUncertain):
		return api.Coded(billing.CodeResourceConflict, merchantdocs.ErrWriteUncertain.Error())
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
	case errors.Is(err, payments.ErrDirectCardNotEnabled):
		return api.Coded(billing.CodeDirectCardNotEnabled, payments.ErrDirectCardNotEnabled.Error())
	case errors.Is(err, checkout.ErrPaymentMethodStale):
		return paymentMethodStale()
	case errors.Is(err, ledger.ErrIdempotencyKeyReused):
		return api.Coded(billing.CodeIdempotencyKeyReused, err.Error())
	case errors.Is(err, billing.ErrIdempotencyKeyReused):
		return api.Coded(billing.CodeIdempotencyKeyReused, "")
	case errors.Is(err, billing.ErrInsufficientCredits):
		return api.Coded(billing.CodeInsufficientCredits, err.Error())
	case errors.Is(err, ledger.ErrWalletGrantNotFound):
		return api.Coded(billing.CodeResourceNotFound, err.Error()).WithParam("wallet_grant")
	case errors.Is(err, checkout.ErrCollectionValidation):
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
	return service.RefusalOf(err)
}
