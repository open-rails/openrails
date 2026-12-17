package service

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/deploymentdocs"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/merchantarchive"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	catalogmanage "github.com/open-rails/openrails/internal/modules/catalog/manage"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/network"
)

// RefusalOf is the canonical error-to-wire-refusal translator shared across
// HTTP handlers and the in-process SDK. Returns nil for unexpected internal
// failures.
func RefusalOf(err error) *api.APIError {
	if err == nil {
		return nil
	}

	// Destructive-action holds and conflicts.
	var held *destructive.HeldError
	if errors.As(err, &held) {
		out := api.Coded(billing.CodeRateLimitExceeded, held.Error()).WithMetadata(map[string]any{"retry_after_seconds": int64(held.RetryAfter / time.Second)})
		out.RetryAfter = held.RetryAfter
		return out
	}
	if errors.Is(err, destructive.ErrConflict) {
		return api.Coded(billing.CodeIdempotencyKeyReused, "the operation identity already names another destructive action")
	}

	// A coded refusal already expressed in wire terms (including 502 provider
	// faults).
	var coded *api.APIError
	if errors.As(err, &coded) {
		return coded
	}

	// A refusal a billing type answered (e.g. Validate).
	var status *billing.StatusError
	if errors.As(err, &status) && status.Status < 500 {
		out := api.NewAPIError(status.Status, status.Type, status.Code, status.Message)
		if status.Param != nil {
			out.WithParam(*status.Param)
		}
		return out
	}

	// Typed domain errors carrying structured wire payloads/metadata.
	if out := typedDomainRefusal(err); out != nil {
		return out
	}

	// Canonical domain sentinels across checkout, subscriptions, payments,
	// metering, network, deployment config, and infrastructure.
	if out := sentinelRefusal(err); out != nil {
		return out
	}

	// Generic *apperr.Error fallback.
	var refusal *apperr.Error
	if !errors.As(err, &refusal) {
		return nil
	}
	out := api.NewAPIError(refusal.Status, api.TypeForCode(refusal.Status, refusal.Code), refusal.Code, err.Error())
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

func typedDomainRefusal(err error) *api.APIError {
	var totalChanged *checkout.TotalChangedError
	var catalogFailed *catalogmanage.CatalogApplyError
	var line *invoices.LineError
	var blocked *checkout.CardAttemptsBlockedError
	var inFlight *checkout.TierChangeInFlightError
	var tierErr *checkout.TierChangeError
	var declined *checkout.TierChangeDeclinedError
	var pmErr *payments.PaymentMethodError
	var lastActive *merchants.LastActivePSPError
	var limited *merchants.ProbeLimitedError
	var depLocked *deploymentdocs.LockedError
	var depCAS *deploymentdocs.CASMismatchError
	var depVal *deploymentdocs.ValidationError
	var archiveErr *merchantarchive.Error
	var oversized *http.MaxBytesError

	switch {
	case errors.As(err, &totalChanged):
		out := api.Coded(billing.CodeTotalChanged, totalChanged.Error())
		out.CheckoutSession = totalChanged.Session
		return out
	case errors.As(err, &catalogFailed):
		out := api.Coded(billing.CodeCatalogApplyFailed, catalogFailed.Error())
		out.CatalogReceipt = catalogFailed.Receipt
		return out
	case errors.As(err, &line):
		out := api.Coded(line.Code(), line.Refusal.Message).WithParam("lines[" + strconv.Itoa(line.Index) + "]")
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
		return CardAttemptsBlockedError(blocked.RetryAfter)
	case errors.As(err, &inFlight):
		return api.Coded(billing.CodeSubscriptionChangeInFlight, inFlight.Error())
	case errors.As(err, &tierErr):
		out := api.Coded(tierErr.Code, tierErr.Message)
		if tierErr.Param != "" {
			out = out.WithParam(tierErr.Param)
		}
		return out
	case errors.As(err, &declined):
		return RailPaymentRefusalError(declined.Rail, declined.FailureCode, declined.Reason)
	case errors.As(err, &pmErr):
		return RailPaymentRefusalError(pmErr.Rail, strings.TrimSpace(pmErr.LocalizationID), pmErr.Reason)
	case errors.As(err, &lastActive):
		return api.NewAPIError(http.StatusConflict, billing.ErrorTypeInvalidRequest, billing.CodePSPLastActive, err.Error()).
			WithMetadata(map[string]any{"psp_id": lastActive.PSP.String()})
	case errors.As(err, &limited):
		out := api.NewAPIError(http.StatusTooManyRequests, billing.ErrorTypeRateLimit, billing.CodePSPProbeLimited, err.Error()).
			WithMetadata(map[string]any{"retry_after_seconds": int64((limited.RetryAfter + time.Second - 1) / time.Second)})
		out.RetryAfter = limited.RetryAfter
		return out
	case errors.As(err, &depLocked):
		return api.Coded(billing.CodeConfigFieldLocked, depLocked.Error()).WithMetadata(map[string]any{
			"locked_fields": depLocked.Fields,
		})
	case errors.As(err, &depCAS):
		return api.Coded(billing.CodeRevisionMismatch, depCAS.Error()).WithMetadata(map[string]any{
			"revision": depCAS.Current,
		})
	case errors.As(err, &depVal):
		out := api.Coded(billing.CodeInvalidParam, depVal.Message)
		if depVal.Param != "" {
			out = out.WithParam(depVal.Param)
		}
		return out
	case errors.As(err, &oversized):
		return api.Coded(billing.CodeRequestBodyTooLarge, "request body too large")
	case errors.As(err, &archiveErr):
		return merchantArchiveRefusal(archiveErr)
	default:
		return nil
	}
}

func merchantArchiveRefusal(failure *merchantarchive.Error) *api.APIError {
	var code billing.ErrorCode
	var msg string
	switch failure.Code {
	case "invalid_artifact":
		code, msg = billing.CodeBillingArchiveInvalidArtifact, "invalid, incomplete or unsupported billing archive"
	case "merchant_mismatch":
		code, msg = billing.CodeBillingArchiveMerchantMismatch, "archive merchant does not match the destination binding"
	case "not_empty":
		code, msg = billing.CodeBillingArchiveNotEmpty, "destination billing state must be empty"
	case "unsupported_state":
		code, msg = billing.CodeBillingArchiveUnsupportedState, "merchant has state that cannot safely be moved"
	case "platform_cards":
		code, msg = billing.CodeBillingArchivePlatformCards, "the merchant holds cards in the platform vault; export or remove them first"
	case "integrity":
		code, msg = billing.CodeBillingArchiveIntegrity, "billing archive integrity validation failed"
	default:
		code, msg = billing.CodeBillingArchiveUnavailable, "billing archive operation failed"
	}
	out := api.Coded(code, msg)
	if failure.Table != "" && out.HTTPStatus < http.StatusInternalServerError {
		out = out.WithMetadata(map[string]any{"table": failure.Table, "count": failure.Count})
	}
	if failure.Err != nil {
		out = out.WithCause(failure.Err)
	}
	return out
}

func sentinelRefusal(err error) *api.APIError {
	switch {
	// Configuration & infrastructure availability.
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
	case errors.Is(err, deploymentdocs.ErrReadOnly):
		return api.Coded(billing.CodeDeploymentConfigReadOnly, err.Error())
	case errors.Is(err, deploymentdocs.ErrUnavailable):
		return api.Coded(billing.CodeServiceUnavailable, err.Error())
	case errors.Is(err, merchants.ErrConfigUnavailable), errors.Is(err, payments.ErrPaymentMethodProviderUnavailable):
		return api.Coded(billing.CodeServiceUnavailable, "Payment rail credentials are temporarily unavailable")
	case errors.Is(err, db.ErrNoRiverProducer):
		return api.Coded(billing.CodeServiceUnavailable, "operation unavailable: no job runner")
	case rails.IsTransportAmbiguous(err):
		return api.Coded(billing.CodeProviderOutcomeUnknown, "The payment provider did not confirm the outcome. Refresh before trying again.")

	// Payment methods & card entry.
	case errors.Is(err, payments.ErrDirectCardNotEnabled):
		return api.Coded(billing.CodeDirectCardNotEnabled, payments.ErrDirectCardNotEnabled.Error())
	case errors.Is(err, payments.ErrCardWithToken):
		return api.Coded(billing.CodeInvalidParam, payments.ErrCardWithToken.Error())
	case errors.Is(err, payments.ErrCardNotSaved):
		return api.NewAPIError(http.StatusConflict, billing.ErrorTypeAPI, billing.CodeCardNotSaved, "The card was not saved. Enter it again.")
	case errors.Is(err, payments.ErrPaymentDuplicateRefused):
		return api.Coded(billing.CodePaymentDuplicateRefused, err.Error())
	case errors.Is(err, payments.ErrPaymentMethodNotFound):
		return api.Coded(billing.CodeResourceNotFound, "Payment method not found")
	case errors.Is(err, ErrPaymentMethodNotUsable):
		return api.Coded(billing.CodePaymentMethodNotUsable, "This payment method is closed, replaced, removed or being deleted.")
	case errors.Is(err, ErrPaymentMethodEditUnsupported):
		return api.Coded(billing.CodePaymentMethodUpdateUnsupported, err.Error())
	case errors.Is(err, ErrPaymentMethodEditRefused):
		return api.Coded(billing.CodePaymentProviderRejected, "The payment provider refused the change; the card is unchanged.")
	case errors.Is(err, checkout.ErrPaymentMethodStale):
		return PaymentMethodStaleError()

	// Subscription change & items (consistent 422 price_change_currency_mismatch everywhere).
	// Note: apperr.Error.Is matches by (Status, Code), so generic-code *apperr.Error
	// sentinels like subscriptions.ErrSubscriptionItemNotFound (404 resource_not_found)
	// must NOT be matched here or they would strip .Param from every other 404 *apperr.Error.
	case errors.Is(err, subscriptions.ErrPriceCurrencyMismatch):
		return api.Coded(billing.CodePriceChangeCurrencyMismatch, "the target price must be in the subscription's currency").WithParam("price_id")
	case errors.Is(err, subscriptions.ErrSubscriptionMultiItemUnsupported):
		return api.Coded(billing.CodeSubscriptionMultiItemUnsupportedOnRail, err.Error())
	case errors.Is(err, subscriptions.ErrSubscriptionItemCadenceMismatch):
		return api.Coded(billing.CodeSubscriptionItemCadenceMismatch, err.Error()).WithParam("price_id")
	case errors.Is(err, subscriptions.ErrSubscriptionItemCannotRemovePrimary):
		return api.Coded(billing.CodeSubscriptionItemCannotRemovePrimary, err.Error())
	case errors.Is(err, subscriptions.ErrSubscriptionItemLimitExceeded):
		return api.Coded(billing.CodeSubscriptionItemLimitExceeded, err.Error())
	case errors.Is(err, subscriptions.ErrSubscriptionItemCreditUnsupported):
		return api.Coded(billing.CodeSubscriptionItemCreditUnsupported, err.Error()).WithParam("price_id")
	case errors.Is(err, subscriptions.ErrSubscriptionNotActive):
		return api.Coded(billing.CodeSubscriptionNotActive, err.Error())
	case errors.Is(err, subscriptions.ErrRebillTermsCommitted):
		return api.Coded(billing.CodeRebillTermsCommitted, err.Error())
	case errors.Is(err, subscriptions.ErrUpgradeRenewalDue):
		return api.Coded(billing.CodeSubscriptionChangeRenewalDue, "the subscription is due for renewal")
	case errors.Is(err, subscriptions.ErrUpgradeReplacedChanged):
		return api.Coded(billing.CodeResourceConflict, "subscription changed concurrently; retry")
	case errors.Is(err, checkout.ErrTierChangeNoSubscription):
		return api.Coded(billing.CodeResourceNotFound, "subscription not found")
	case errors.Is(err, checkout.ErrTierChangePending), errors.Is(err, checkout.ErrPurchaseProcessing), errors.Is(err, checkout.ErrNoChangeToConfirm):
		return api.Coded(billing.CodeResourceConflict, err.Error())
	case errors.Is(err, checkout.ErrTierChangeSameProduct):
		return api.Coded(billing.CodeResourceConflict, "already on this plan")
	case errors.Is(err, checkout.ErrTierChangeDifferentGroup):
		return api.Coded(billing.CodeInvalidParam, "cannot change to a different tier group")

	// Ledger, metering & credits (check idempotency-key reuse before generic collection conflict).
	case errors.Is(err, ledger.ErrIdempotencyKeyReused):
		return api.Coded(billing.CodeIdempotencyKeyReused, err.Error())
	case errors.Is(err, billing.ErrIdempotencyKeyReused):
		return api.Coded(billing.CodeIdempotencyKeyReused, "")
	case errors.Is(err, billing.ErrInsufficientCredits):
		return api.Coded(billing.CodeInsufficientCredits, err.Error())
	case errors.Is(err, ledger.ErrWalletGrantNotFound):
		return api.Coded(billing.CodeResourceNotFound, err.Error()).WithParam("wallet_grant")
	case errors.Is(err, ledger.ErrUsageMeterNotFound):
		return api.Coded(billing.CodeResourceNotFound, err.Error()).WithParam("usage_meter")
	case errors.Is(err, ledger.ErrMeterInUse):
		return api.Coded(billing.CodeMeterInUse, err.Error())
	case errors.Is(err, ledger.ErrMeterPriceConflict):
		return api.Coded(billing.CodeMeterPriceConflict, err.Error())
	case errors.Is(err, billing.ErrMerchantUnresolved):
		return api.Coded(billing.CodeMerchantUnresolved, "")

	// Checkout collection sentinels (Solana-specific wording lives in handlers/solana_pay.go;
	// *apperr.Error sentinels like invoices.ErrInProgress, invoices.ErrNotPayable, and
	// checkout.ErrNotPayable fall through to the generic *apperr.Error handler below).
	case errors.Is(err, checkout.ErrCollectionValidation):
		return api.Coded(billing.CodeInvalidParam, err.Error())
	case errors.Is(err, checkout.ErrCollectionAlreadyCompleted), errors.Is(err, checkout.ErrCollectionConflict):
		return api.Coded(billing.CodeResourceConflict, err.Error())

	// Network customer profiles.
	case errors.Is(err, network.ErrInvalid):
		return api.Coded(billing.CodeInvalidParam, err.Error())
	case errors.Is(err, network.ErrNotFound):
		return api.Coded(billing.CodeResourceNotFound, err.Error())
	case errors.Is(err, network.ErrConflict), errors.Is(err, network.ErrDuplicatePaymentMethod), errors.Is(err, network.ErrPaymentMethodNotActive):
		return api.Coded(billing.CodeResourceConflict, err.Error())
	case errors.Is(err, network.ErrAddressLimitReached):
		return api.Coded(billing.CodeAddressLimitExceeded, err.Error())
	case errors.Is(err, network.ErrProfileUnclaimed):
		return api.Coded(billing.CodeNetworkProfileUnclaimed, err.Error())
	case errors.Is(err, network.ErrProfileDeleting), errors.Is(err, network.ErrProfileDeleted):
		return api.Coded(billing.CodeNetworkProfileDeleting, err.Error())
	case errors.Is(err, network.ErrTermsNotAccepted):
		return api.Coded(billing.CodeNetworkTermsRequired, err.Error())
	case errors.Is(err, network.ErrVaultRequired):
		return api.Coded(billing.CodeNetworkVaultUnavailable, err.Error())
	default:
		return nil
	}
}

// CardAttemptsBlockedError renders the 429 card_attempts_blocked refusal with
// its Retry-After duration.
func CardAttemptsBlockedError(wait time.Duration) *api.APIError {
	out := api.NewAPIError(http.StatusTooManyRequests, billing.ErrorTypeRateLimit, billing.CodeCardAttemptsBlocked,
		"Too many declined card attempts. Try again later.")
	out.RetryAfter = max(wait, time.Second)
	return out
}

// PaymentMethodStaleError renders billing.CodePaymentMethodStale.
func PaymentMethodStaleError() *api.APIError {
	return api.NewAPIError(http.StatusPaymentRequired, billing.ErrorTypeCard, billing.CodePaymentMethodStale,
		"This saved payment method can no longer be used. Add the card again.")
}

// RailPaymentRefusalError renders a provider payment refusal: reason, when
// set, was classified with the refusal's full evidence; otherwise failureCode
// is classified in rail's vocabulary.
func RailPaymentRefusalError(rail, failureCode string, reason billing.DeclineReason) *api.APIError {
	if rail == "" {
		rail = "nmi"
	}
	if reason == "" {
		reason = decline.Classify(rail, failureCode).Reason
	}
	failure := reason.Failure()
	metadata := map[string]any{"decline_reason": string(reason), "failure": failure}
	if failureCode != "" {
		metadata["failure_code"] = failureCode
	}
	if decline.ProviderFault(reason) {
		return api.NewAPIError(http.StatusBadGateway, billing.ErrorTypeAPI, billing.CodePaymentProviderRejected,
			"The payment processor could not complete this payment. Please try again later.").WithMetadata(metadata)
	}
	return api.NewAPIError(http.StatusPaymentRequired, billing.ErrorTypeCard, billing.CodeCardDeclined,
		failure.Message).WithMetadata(metadata)
}
