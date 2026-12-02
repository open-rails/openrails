package billing

import "errors"

// ErrPaymentRefused classifies HTTP 402: the payment was not made and no money
// moved. Purchase refusals carry one of the codes below; the customer may try
// again with another instrument in a new collection attempt.
var ErrPaymentRefused = errors.New("openrails: payment refused")

// Payment refusal codes. They are stable; human messages are not.
const (
	// CodeCardDeclined is a provider decline of the presented card (type
	// card_error, 402). Metadata: decline_reason is a DeclineReason (read it
	// with DeclineReasonFrom); failure is the PaymentFailure to show the buyer
	// (PaymentFailureFrom); failure_code is the provider's verbatim code.
	CodeCardDeclined ErrorCode = "card_declined"
	// CodePaymentMethodStale means the saved payment method the request named
	// can no longer be charged for this customer and processor (deleted, not
	// theirs, vaulted elsewhere, or its collection token expired): collect the
	// card again (type card_error, 402).
	CodePaymentMethodStale ErrorCode = "payment_method_stale"
	// CodePaymentProviderRejected means the provider refused to process the
	// charge for a reason unrelated to the card — gateway or merchant account
	// configuration (type api_error, 502). Nothing was charged; another card
	// will not help.
	CodePaymentProviderRejected ErrorCode = "payment_provider_rejected"
	// CodePaymentMethodRequired refuses a charge that names neither a saved
	// payment method nor a new card token (type invalid_request_error, 400).
	// OpenRails never charges an implied card such as the default one.
	CodePaymentMethodRequired ErrorCode = "payment_method_required"
)

var (
	ErrCardDeclined            error = newCodedError(CodeCardDeclined, ErrPaymentRefused)
	ErrPaymentMethodStale      error = newCodedError(CodePaymentMethodStale, ErrPaymentRefused)
	ErrPaymentProviderRejected error = newCodedError(CodePaymentProviderRejected, ErrInternal)
	ErrPaymentMethodRequired   error = newCodedError(CodePaymentMethodRequired, ErrInvalid)
)

// PaymentFailureFrom returns the customer-facing decline carried by a
// card_declined refusal, for hosts that relay it to the buyer.
func PaymentFailureFrom(err error) (*PaymentFailure, bool) {
	var status *StatusError
	if !errors.As(err, &status) || status.Code != CodeCardDeclined {
		return nil, false
	}
	raw, ok := status.Metadata["failure"].(map[string]any)
	if !ok {
		return nil, false
	}
	reason, _ := raw["reason"].(string)
	message, _ := raw["message"].(string)
	field, _ := raw["field"].(string)
	failure := &PaymentFailure{Reason: DeclineReason(reason), Message: message, Field: CardField(field)}
	return failure, failure.Reason != ""
}
