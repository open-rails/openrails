package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// MandateKind is the permission a mandate records.
type MandateKind string

const (
	// MandateRecurring covers one subscription's merchant-initiated renewals.
	MandateRecurring MandateKind = "recurring"
	// MandateUnscheduled covers merchant-initiated collection on the
	// customer's default card, one per customer, in every currency.
	MandateUnscheduled MandateKind = "unscheduled"
	// MandateCardOnFile is the customer's consent to reuse the card for
	// one-click buys; it never covers a merchant-initiated charge.
	MandateCardOnFile MandateKind = "card_on_file"
)

// MandateStatus is whether a mandate can authorize charges.
type MandateStatus string

const (
	MandateActive MandateStatus = "active"
	// MandateRequiresReconsent: merchant-initiated charges wait for the
	// customer's fresh consent.
	MandateRequiresReconsent MandateStatus = "requires_reconsent"
	// MandateRevoked: the customer withdrew it.
	MandateRevoked MandateStatus = "revoked"
	MandateEnded   MandateStatus = "ended"
)

// MandateEndReason is why a mandate stopped.
type MandateEndReason string

const (
	MandateEndReplaced          MandateEndReason = "replaced"
	MandateEndBrandChanged      MandateEndReason = "brand_changed"
	MandateEndClosed            MandateEndReason = "closed"
	MandateEndCustomerRevoked   MandateEndReason = "customer_revoked"
	MandateEndSubscriptionEnded MandateEndReason = "subscription_ended"
	// MandateEndPaymentMethodRemoved: the card was deleted.
	MandateEndPaymentMethodRemoved MandateEndReason = "payment_method_removed"
	// MandateEndDisputed: a charge on the card was charged back.
	MandateEndDisputed MandateEndReason = "disputed"
)

// Mandate is a customer's consent to stored-credential use of one saved card
// and the network references its storing transaction established: agreement
// evidence for issuers, acquirers and chargebacks. Merchant-initiated charges
// run only under an active mandate and send its references; they belong to
// the PSP account that ran the storing transaction. A recurring mandate covers
// one subscription's renewals; an unscheduled one covers charges for usage on
// the customer's default card, in every currency. The customer revokes each on
// its own, unilaterally.
type Mandate struct {
	ID         MandateID  `json:"id"`
	CustomerID CustomerID `json:"customer_id"`
	// PaymentMethodID is null once an ended mandate's card was deleted.
	PaymentMethodID *PaymentMethodID `json:"payment_method_id"`
	PSPID           PSPID            `json:"psp_id"`
	Kind            MandateKind      `json:"kind"`
	// Currency is what a recurring mandate charges in; null for an
	// unscheduled one (which collects in every currency), a card_on_file
	// mandate, or when embedded on a PaymentMethod.
	Currency *catalog.Currency `json:"currency"`
	// SubscriptionID scopes a recurring mandate; an unscheduled one is the
	// customer's collection on its default card.
	SubscriptionID *SubscriptionID   `json:"subscription_id"`
	Status         MandateStatus     `json:"status"`
	EndReason      *MandateEndReason `json:"end_reason"`
	EndedAt        *time.Time        `json:"ended_at"`
	// CardBrand is the brand the mandate was established on.
	CardBrand *string `json:"card_brand"`
	// Card is the card this mandate charges; null once the card of an ended
	// mandate was deleted or when embedded on a PaymentMethod.
	Card *CardDetails `json:"card"`
	// Subscription is a recurring mandate's terms; null for unscheduled,
	// card_on_file, or when embedded on a PaymentMethod.
	Subscription *MandateSubscription `json:"subscription"`
	// InitialTransactionID is the provider's id of the storing transaction
	// (NMI transactionid, Stripe pi_ or seti_); null until one is approved.
	InitialTransactionID *string `json:"initial_transaction_id"`
	// NetworkTransactionID (Visa TID, Mastercard Trace ID) and
	// TransactionLinkID (Mastercard TLID) are the scheme's references, where
	// the provider returns them.
	NetworkTransactionID *string `json:"network_transaction_id"`
	TransactionLinkID    *string `json:"transaction_link_id"`
	// StoringAttemptID is the storing transaction's payment attempt while it
	// is retained.
	StoringAttemptID *PaymentAttemptID `json:"storing_attempt_id"`
	// AcceptedAt is when the customer gave the consent; null when no source
	// recorded it (an imported mandate).
	AcceptedAt *time.Time `json:"accepted_at"`
	CreatedAt  time.Time  `json:"created_at"`
}

// MandateSubscription is what a recurring mandate charges: the subscription's
// amount every billing interval, next on NextChargeAt (null once the
// subscription is canceled).
type MandateSubscription struct {
	ID                    SubscriptionID  `json:"id"`
	Product               string          `json:"product"`
	Amount                catalog.Decimal `json:"amount"`
	BillingIntervalHours  *int            `json:"billing_interval_hours"`
	BillingIntervalMonths *int            `json:"billing_interval_months"`
	NextChargeAt          *time.Time      `json:"next_charge_at"`
}

// MandateRevocation answers a revoke: the mandate, now revoked; for a
// recurring one its subscription, canceled at the period's end; for an
// unscheduled one the open usage invoices of what was owed until then, one
// per currency, which the customer pays themselves (empty when nothing was
// owed).
type MandateRevocation struct {
	Mandate       Mandate       `json:"mandate"`
	Subscription  *Subscription `json:"subscription"`
	UsageInvoices []Invoice     `json:"usage_invoices"`
}

// MandateHostEvent is mandate.revoked: which mandate the customer revoked
// and what it covered (Currency is null for an unscheduled one).
type MandateHostEvent struct {
	MandateID      MandateID         `json:"mandate_id"`
	Kind           MandateKind       `json:"kind"`
	CustomerID     CustomerID        `json:"customer_id"`
	Currency       *catalog.Currency `json:"currency"`
	SubscriptionID *SubscriptionID   `json:"subscription_id"`
	RevokedAt      time.Time         `json:"revoked_at"`
}
