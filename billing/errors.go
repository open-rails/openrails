package billing

import (
	"errors"
	"fmt"
	"net/http"
)

// Sentinel errors classify the shared client response by status and machine code.
var (
	// ErrUnreachable marks transport failures and server failures. It never proves
	// that a write did not commit; retry with the same operation identity.
	ErrUnreachable = errors.New("openrails: unreachable")

	// ErrResponseTooLarge is an answer longer than the client reads of its
	// route: MaxSyncResponseBytes for a stream's sync, 1 MiB for any other.
	// OpenRails answered, so a write may have committed: retry it with the
	// same operation identity, asking for less. It is not ErrUnreachable.
	ErrResponseTooLarge = errors.New("openrails: response too large")

	// ErrInvalid is a malformed/rejected request (HTTP 400 family).
	ErrInvalid = errors.New("openrails: invalid request")
	// ErrUnauthorized is a missing/invalid credential (HTTP 401).
	ErrUnauthorized = errors.New("openrails: unauthorized")
	// ErrDenied is an authorization/scope denial (HTTP 403/429).
	ErrDenied = errors.New("openrails: denied")
	// ErrNotFound is a missing resource (HTTP 404).
	ErrNotFound = errors.New("openrails: not found")
	// ErrConflict is a state conflict (HTTP 409).
	ErrConflict = errors.New("openrails: conflict")
	// ErrInternal is an engine-side failure (HTTP 5xx, or the embedded
	// equivalent: a service error the handlers would have mapped to 500).
	ErrInternal = errors.New("openrails: internal error")

	// ErrInsufficientCredits is the customer-balance refusal (HTTP 402
	// "insufficient_credits").
	ErrInsufficientCredits = errors.New("insufficient_credits")

	// ErrIdempotencyKeyReused is the money-write refusal (HTTP 422
	// "idempotency_key_reused"): the key already committed with different
	// charging terms. A caller bug: retrying it unchanged refuses again. The
	// StatusError's Message says which field differs.
	ErrIdempotencyKeyReused = errors.New("idempotency_key_reused")
)

// codedError is a stable machine code that also matches its status class, so a
// host transaction error and a Client StatusError classify identically.
type codedError struct {
	code  ErrorCode
	class error
}

func (e *codedError) Error() string { return string(e.code) }

// ErrorCode is the wire error code.
func (e *codedError) ErrorCode() ErrorCode { return e.code }

func (e *codedError) Is(target error) bool { return target == e.class }

func newCodedError(code ErrorCode, class error) *codedError {
	return &codedError{code: code, class: class}
}

// ErrorCodeFrom returns the wire code of an OpenRails refusal: a Client's
// StatusError, or an in-process error with an ErrorCode method.
func ErrorCodeFrom(err error) (ErrorCode, bool) {
	var status *StatusError
	if errors.As(err, &status) {
		return status.Code, status.Code != ""
	}
	var coded interface{ ErrorCode() ErrorCode }
	if errors.As(err, &coded) {
		code := coded.ErrorCode()
		return code, code != ""
	}
	return "", false
}

// ErrorDetails is the canonical HTTP error payload. Metadata numbers decode as
// json.Number so identifiers and monetary values retain their exact precision.
type ErrorDetails struct {
	Type      ErrorType      `json:"type"`
	Code      ErrorCode      `json:"code"`
	Message   string         `json:"message"`
	RequestID string         `json:"request_id,omitempty"`
	Param     *string        `json:"param,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
	// Invoice is the invoice a declined payment left open (402 card_error), as
	// Stripe's error carries its PaymentIntent.
	Invoice         *Invoice         `json:"invoice,omitempty"`
	CheckoutSession *CheckoutSession `json:"checkout_session,omitempty"`
	// CatalogReceipt is a catalog application some of whose objects did
	// not apply (catalog_apply_failed): Failed names them beside what did.
	CatalogReceipt *CatalogApplicationReceipt `json:"catalog_receipt,omitempty"`
}

// StatusError preserves the full server error and relevant response headers.
// Human messages are diagnostic; classification uses only Status and Code.
type StatusError struct {
	Status int
	ErrorDetails
	RetryAfter string
}

func (e *StatusError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = string(e.Code)
	}
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("openrails: status=%d %s", e.Status, msg)
}

// Is classifies this response without inspecting its human message.
func (e *StatusError) Is(target error) bool {
	if coded, ok := target.(*codedError); ok {
		return e.Code == coded.code
	}
	switch target {
	case ErrInsufficientCredits:
		return e.Code == CodeInsufficientCredits
	case ErrIdempotencyKeyReused:
		return e.Code == CodeIdempotencyKeyReused
	case ErrUnauthorized:
		return e.Status == http.StatusUnauthorized
	case ErrDenied:
		return e.Status == http.StatusForbidden || e.Status == http.StatusTooManyRequests
	case ErrNotFound:
		return e.Status == http.StatusNotFound
	case ErrConflict:
		return e.Status == http.StatusConflict
	case ErrPaymentRefused:
		return e.Status == http.StatusPaymentRequired
	case ErrMerchantUnresolved:
		return e.Code == CodeMerchantUnresolved
	case ErrInternal, ErrUnreachable:
		return e.Status >= 500
	case ErrInvalid:
		return e.Status >= 400 && e.Status < 500 && e.Status != http.StatusUnauthorized &&
			e.Status != http.StatusPaymentRequired && e.Status != http.StatusForbidden &&
			e.Status != http.StatusTooManyRequests && e.Status != http.StatusNotFound && e.Status != http.StatusConflict
	default:
		return false
	}
}
