package billing

var (
	// ErrRefundRailUnavailable: the payment's rail cannot currently accept a
	// refund (account not armed or not configured). Nothing was reserved.
	ErrRefundRailUnavailable error = newCodedError(CodeRefundRailUnavailable, ErrConflict)
	// ErrRefundUnsupported: the payment's rail has no automatic refund (CCBill,
	// off-rail channels). Refund it at the provider and record it there.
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
// at the payment currency's scale) or Full is required. RevokeAccess removes only access funded by this payment, in the refund's
// transaction; newer paid periods are preserved. Once the payment is fully
// refunded, a membership OpenRails renews is canceled with it: it ends now
// when the payment bought its latest period, else at its period end.
// If seat or plan changes make the funding ambiguous, the refund completes
// and a merchant finding requests review while access stays intact.
// Provider notifications of an OpenRails refund preserve this decision.
//
// Reason is the merchant's own words; RefundReason the kind of refund, for
// reporting refunds by reason (default requested_by_customer).
type RefundPaymentParams struct {
	Amount       int64        `json:"amount,omitempty,string"`
	Full         bool         `json:"full,omitempty"`
	Reason       string       `json:"reason,omitempty"`
	RefundReason RefundReason `json:"refund_reason,omitempty"`
	RevokeAccess bool         `json:"revoke_access,omitempty"`
}
