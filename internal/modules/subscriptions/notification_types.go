package subscriptions

// SubscriptionEndReason is why a subscription ended: the reason of its
// subscription_ended fact, and of the subscription_canceled fact it becomes while
// paid access remains.
type SubscriptionEndReason string

const (
	// SubscriptionEndReasonUserCancel: the customer canceled.
	SubscriptionEndReasonUserCancel SubscriptionEndReason = "user_cancel"
	// SubscriptionEndReasonExpired: payments failed. Dunning spent its schedule,
	// the wait for a new card ran out, or the provider stopped after failed
	// rebills.
	SubscriptionEndReasonExpired SubscriptionEndReason = "expired"
	// SubscriptionEndReasonRefund: a refund revoked access; the customer
	// receives the refund receipt instead of an ending email by default.
	SubscriptionEndReasonRefund     SubscriptionEndReason = "refund"
	SubscriptionEndReasonChargeback SubscriptionEndReason = "chargeback"
	// SubscriptionEndReasonAdmin: the merchant's staff canceled it in OpenRails.
	SubscriptionEndReasonAdmin SubscriptionEndReason = "admin"
	// SubscriptionEndReasonRail: the provider or a system action ended it (a
	// provider-side cancel, a void, a tier change).
	SubscriptionEndReasonRail SubscriptionEndReason = "rail_cancel"
	// SubscriptionEndReasonAccessEnded: access reached its end with no cause
	// recorded: the converge pass saw the customer's last entitlement window
	// close with no transition-site notice, or a provider expired the term.
	// Neutral copy, no charge or dunning language.
	SubscriptionEndReasonAccessEnded SubscriptionEndReason = "access_ended"
	// SubscriptionEndReasonNonRecoverable (bucket 3): the issuer withdrew the
	// recurring mandate or the instrument is dead. The rail schedule was
	// canceled, the stored payment method untouched; the copy invites a
	// re-subscribe.
	SubscriptionEndReasonNonRecoverable SubscriptionEndReason = "non_recoverable"
	SubscriptionEndReasonUnknown        SubscriptionEndReason = "unknown"
)
