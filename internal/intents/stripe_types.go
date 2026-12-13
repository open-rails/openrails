package intents

import (
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
)

// StripeCancelPayload is the stored payload for a Stripe provider_cancel
// intent. The rail subscription id is re-read from the subscription row at
// execution time; the copy is evidence.
type StripeCancelPayload struct {
	RailSubscriptionID string `json:"rail_subscription_id"`
	// Reversible is true only when this cancel is expected to set
	// cancel_at_period_end=true on a live active/trialing subscription rather
	// than issuing an immediate DELETE /v1/subscriptions/{id}.
	Reversible bool `json:"reversible,omitempty"`
	// DisputeID names the dispute (dsp_…) that staged this cancel while payment
	// protection was held by controls.
	DisputeID string `json:"dispute_id,omitempty"`
}

// StripeCancelIdempotencyKey: one remote cancel per cancellation of the
// subscription, named by its instant in the microseconds the row stores, so
// a cancel keyed in memory and one keyed from the stored row are one. A
// resumed and again canceled subscription is a new cancel.
func StripeCancelIdempotencyKey(subscriptionID uuid.UUID, canceledAt *time.Time) string {
	key := "stripe_cancel_subscription:" + subscriptionID.String()
	if canceledAt != nil {
		key += ":" + strconv.FormatInt(canceledAt.UnixMicro(), 10)
	}
	return key
}

// StripeOwned reports a subscription Stripe bills on its own schedule.
func StripeOwned(sub *models.Subscription) bool {
	return sub != nil && sub.Rail == models.RailStripe && sub.CollectionPolicy != models.CollectionPolicyEngine &&
		strings.TrimSpace(sub.RailSubscriptionID) != ""
}

// TypeStripeResumeSubscription undoes the Stripe cancel of a membership its
// member or merchant resumed inside the paid period: Stripe bills it again
// (cancel_at_period_end false). Queued in the transaction that resumes the
// subscription.
const TypeStripeResumeSubscription = "stripe_resume_subscription"

// StripeResumePayload is the stored payload. The rail subscription id is
// re-read from the subscription row at execution time; the copy is evidence.
type StripeResumePayload struct {
	RailSubscriptionID string `json:"rail_subscription_id"`
}

// StripeResumeIdempotencyKey: one remote resume per cancellation undone,
// named by when the locked row was canceled, in stored microseconds.
func StripeResumeIdempotencyKey(subscriptionID uuid.UUID, canceledAt time.Time) string {
	return TypeStripeResumeSubscription + ":" + subscriptionID.String() + ":" + strconv.FormatInt(canceledAt.UnixMicro(), 10)
}

// TypeStripePaymentMethodDomain registers the payment page's host as a
// payment-method domain on a Stripe PSP's account, so Stripe's Express
// Checkout Element offers Apple Pay and Google Pay there.
const TypeStripePaymentMethodDomain = "stripe_payment_method_domain"

// StripePaymentMethodDomainPayload is the stored payload.
type StripePaymentMethodDomainPayload struct {
	DomainName string `json:"domain_name"`
}

// StripePaymentMethodDomainKey: one registration per PSP and host.
func StripePaymentMethodDomainKey(psp uuid.UUID, domain string) string {
	return TypeStripePaymentMethodDomain + ":" + psp.String() + ":" + domain
}

// TypeStripeSubscriptionItem creates, updates, or deletes a recurring item on
// a provider-billed Stripe subscription via Stripe's Subscription Items API.
const TypeStripeSubscriptionItem = "stripe_subscription_item"

// StripeSubscriptionItemIdempotencyKey keys one outbound Stripe subscription
// item mutation per subscription and request idempotency key.
func StripeSubscriptionItemIdempotencyKey(subscriptionID uuid.UUID, key string) string {
	return TypeStripeSubscriptionItem + ":" + subscriptionID.String() + ":" + strings.TrimSpace(key)
}
