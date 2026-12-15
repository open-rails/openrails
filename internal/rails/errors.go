package rails

import (
	"errors"
	"fmt"
	"time"
)

// ErrNoCatalog signals that a rail has no provider-side catalog to read.
var ErrNoCatalog = errors.New("the PSP's rail has no catalog to read")

// Rail-agnostic write-path sentinel errors. Concrete rail adapters and
// integration clients wrap these via Sentinel / Unwrap / errors.Join so core
// packages never import provider integration packages to classify errors.
var (
	// ErrTransportAmbiguous signals that a provider write may or may not have
	// executed (transport loss, timeout, ambiguous HTTP/gateway response).
	ErrTransportAmbiguous = errors.New("provider transport outcome unknown")

	// ErrDuplicateTransaction signals that the provider refused a charge or
	// verification unprocessed as a duplicate of a recent identical request.
	ErrDuplicateTransaction = errors.New("provider refused duplicate transaction")

	// ErrProviderReadOnly signals that provider writes are blocked by the
	// merchant's readonly write posture.
	ErrProviderReadOnly = errors.New("provider writes are blocked (readonly write posture)")

	// ErrReceiptMismatch signals that an exact provider object exists but does
	// not match the accepted operation's frozen terms.
	ErrReceiptMismatch = errors.New("provider receipt does not match the operation")

	// ErrCardRefused signals that the provider refused the card itself (not a
	// malformed request or transport failure).
	ErrCardRefused = errors.New("provider refused the card")

	// ErrSaleRefused signals that the gateway refused a sale cleanly without
	// processing it.
	ErrSaleRefused = errors.New("provider refused the sale without processing it")

	// ErrVaultMissing signals that the vault or billing entry does not exist at
	// the provider.
	ErrVaultMissing = errors.New("provider vault resource missing")

	// ErrRefundUnsupported signals that the rail or transaction cannot be
	// refunded through OpenRails.
	ErrRefundUnsupported = errors.New("refund unsupported on this rail")

	// ErrMissingSalt signals that a FlexForm signing salt is missing.
	ErrMissingSalt = errors.New("provider signing salt is missing")

	// ErrAccountNotArmed signals that the provider account is not armed or is
	// missing required credentials.
	ErrAccountNotArmed = errors.New("provider account is not armed")

	// ErrKeyRefused signals that the provider refused the API key (401/403).
	ErrKeyRefused = errors.New("provider refused the key")

	// ErrCredentialsRejected signals that the provider rejected the account
	// credentials.
	ErrCredentialsRejected = errors.New("provider rejected credentials")

	// ErrRawCardDataNotEnabled signals that a Stripe account does not have raw
	// card data API access enabled and therefore cannot charge neutral-vault cards.
	ErrRawCardDataNotEnabled = errors.New("stripe account does not have raw card data API access enabled")

	// ErrNotFound signals that the requested provider object does not exist.
	ErrNotFound = errors.New("provider object not found")

	// ErrRequiresVerification signals that the outcome of a provider write is
	// uncertain and requires a provider read to verify.
	ErrRequiresVerification = errors.New("provider outcome requires verification")
)

type wrappedSentinel struct {
	msg    string
	target error
}

func (e wrappedSentinel) Error() string { return e.msg }
func (e wrappedSentinel) Unwrap() error { return e.target }

// Sentinel wraps target while preserving msg verbatim as Error(). Integration
// packages use this to align their package-specific sentinels with Layer-0
// rails sentinels without altering existing error strings.
func Sentinel(msg string, target error) error {
	return wrappedSentinel{msg: msg, target: target}
}

// UnverifiedNMISaleResponse carries NMI's numeric answer to an ambiguous sale.
type UnverifiedNMISaleResponse struct{ Code int }

func (e *UnverifiedNMISaleResponse) Error() string {
	return fmt.Sprintf("NMI outcome requires verification (response code %d)", e.Code)
}

// CardRefusal is a sanitized, structured refusal returned by a rail adapter or
// integration client. Core packages match it with errors.As without importing
// provider packages.
type CardRefusal struct {
	Rail               string
	StatusCode         int
	ResponseCode       int
	Code               string
	DeclineCode        string
	Message            string
	RawResponse        string
	TransactionID      string
	CustomerVaultID    string
	AVS                string
	CVV                string
	ResponseText       string
	AdviceCode         string
	NetworkAdviceCode  string
	NetworkDeclineCode string
	HardDecline        bool
	SaleRefusal        bool
	VaultAPI           bool
	CardRefused        bool
}

func (r *CardRefusal) Error() string {
	if r == nil {
		return "provider refused card operation"
	}
	if r.Message != "" {
		return r.Message
	}
	if r.Code != "" {
		return r.Code
	}
	return "provider refused card operation"
}

// IsTransportAmbiguous reports whether err carries ErrTransportAmbiguous.
func IsTransportAmbiguous(err error) bool {
	return errors.Is(err, ErrTransportAmbiguous)
}

// RequiresVerification reports whether err signals an uncertain write outcome
// that must be verified against the provider.
func RequiresVerification(err error) bool {
	return errors.Is(err, ErrRequiresVerification) || errors.Is(err, ErrTransportAmbiguous)
}

// ProbeError is a credential probe that did not pass: the provider rejected
// the credentials (Rejected), or could not complete the check. Err says why;
// the caller maps the verdict to its own refusal.
type ProbeError struct {
	Rejected bool
	Err      error
}

func (e *ProbeError) Error() string { return e.Err.Error() }
func (e *ProbeError) Unwrap() error { return e.Err }

// CredentialsRejected is the provider refusing the credentials, or proving
// they belong to another account or environment, for err's reason.
func CredentialsRejected(err error) error { return &ProbeError{Rejected: true, Err: err} }

// ProbeUnavailable is the provider not reached, or answering nothing
// determinate, for err's reason.
func ProbeUnavailable(err error) error { return &ProbeError{Err: err} }

// ProbeLimitedError signals that the provider's rate limit or lockout forbids
// probing the credentials until RetryAfter has elapsed.
type ProbeLimitedError struct {
	RetryAfter time.Duration
}

func (e *ProbeLimitedError) Error() string {
	return fmt.Sprintf("provider probe rate-limited; retry in %s", e.RetryAfter.Round(time.Second))
}
