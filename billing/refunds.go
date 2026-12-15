package billing

import "github.com/open-rails/openrails/catalog"

var (
	// ErrRefundRailUnavailable: the payment's rail cannot currently accept a
	// refund (account not armed or not configured). Nothing was reserved.
	ErrRefundRailUnavailable error = newCodedError(CodeRefundRailUnavailable, ErrConflict)
	// ErrRefundUnsupported: the payment's rail cannot refund it automatically:
	// an off-rail payment, or a CCBill charge other than its subscription's
	// only one, refunded whole. The message says which; refund it at the
	// provider.
	ErrRefundUnsupported error = newCodedError(CodeRefundUnsupported, ErrInvalid)
)

// RefundKeyState is what a refund's Idempotency-Key already did when it is
// sent again with other terms (idempotency_key_reused, error.metadata.state):
// its refund is booked, settled or settling (refunded); it certainly moved no
// money, its refund declined or its admission ended with no effect
// (no_effect); or its first try may still be running, nothing booked yet
// (in_progress). Only no_effect frees the caller to send a new key.
type RefundKeyState string

const (
	RefundKeyRefunded   RefundKeyState = "refunded"
	RefundKeyNoEffect   RefundKeyState = "no_effect"
	RefundKeyInProgress RefundKeyState = "in_progress"
)

// RefundPaymentParams refunds one charge. Exactly one of Amount (native units
// at the payment currency's scale) or Full is required. A refund that brings
// the payment's refunds to all it took revokes the access this payment
// funded, once any prepaid share of that period has also been returned,
// unless KeepAccess. Newer paid periods are preserved, and a partial refund
// keeps access. A refund never cancels a subscription: renewal stays
// scheduled, and cancelling is its own action.
// If seat or plan changes make the funding ambiguous, the refund completes
// and a merchant finding requests review while access stays intact.
// Provider notifications of an OpenRails refund preserve this decision.
//
// Reason is the merchant's own words; RefundReason the kind of refund, for
// reporting refunds by reason (default requested_by_customer).
type RefundPaymentParams struct {
	Amount       catalog.Decimal `json:"amount,omitempty"`
	Full         bool            `json:"full,omitempty"`
	Reason       string          `json:"reason,omitempty"`
	RefundReason RefundReason    `json:"refund_reason,omitempty"`
	KeepAccess   bool            `json:"keep_access,omitempty"`
}
