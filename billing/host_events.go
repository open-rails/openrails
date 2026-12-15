package billing

import (
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/catalog"
)

// HostEventID names one host event; on the wire "evt_<uuid>" (retained
// "hev_<uuid>" IDs are also accepted on parse).
type HostEventID uuid.UUID

const (
	hostEventIDPrefix       = "evt_"
	legacyHostEventIDPrefix = "hev_"
)

func ParseHostEventID(s string) (HostEventID, error) {
	if strings.HasPrefix(s, legacyHostEventIDPrefix) {
		u, err := parsePrefixedID("host event", legacyHostEventIDPrefix, s)
		return HostEventID(u), err
	}
	u, err := parsePrefixedID("host event", hostEventIDPrefix, s)
	return HostEventID(u), err
}

func (id HostEventID) UUID() uuid.UUID              { return uuid.UUID(id) }
func (id HostEventID) IsZero() bool                 { return uuid.UUID(id) == uuid.Nil }
func (id HostEventID) String() string               { return formatPrefixedID(hostEventIDPrefix, uuid.UUID(id)) }
func (id HostEventID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *HostEventID) UnmarshalText(b []byte) error {
	v, err := ParseHostEventID(string(b))
	*id = v
	return err
}

// HostEventType names the durable event's typed payload.
type HostEventType string

const (
	HostEventPaymentSettled     HostEventType = "payment.settled"
	HostEventPaymentRefunded    HostEventType = "payment.refunded"
	HostEventPaymentFailed      HostEventType = "payment.failed"
	HostEventDelinquencyGrace   HostEventType = "delinquency.grace"
	HostEventDelinquencyEntered HostEventType = "delinquency.entered"
	HostEventDelinquencyCleared HostEventType = "delinquency.cleared"
	// HostEventProductEntitlementsChanged is a product gaining or losing keys:
	// every holder's access changed with it.
	HostEventProductEntitlementsChanged HostEventType = "product.entitlements_changed"
	// Invoice transitions: fulfil on invoice.paid.
	HostEventInvoiceCreated             HostEventType = "invoice.created"
	HostEventInvoiceFinalized           HostEventType = "invoice.finalized"
	HostEventInvoicePaid                HostEventType = "invoice.paid"
	HostEventInvoiceRequiresAction      HostEventType = "invoice.requires_action"
	HostEventInvoicePaymentFailed       HostEventType = "invoice.payment_failed"
	HostEventInvoiceMarkedUncollectible HostEventType = "invoice.marked_uncollectible"
	// HostEventInvoiceVoided: an invoice the merchant voided, or a renewal
	// invoice its subscription's end left unowed.
	HostEventInvoiceVoided HostEventType = "invoice.voided"
	// Subscription lifecycle transitions.
	HostEventSubscriptionCreated  HostEventType = "subscription.created"
	HostEventSubscriptionUpdated  HostEventType = "subscription.updated"
	HostEventSubscriptionRenewed  HostEventType = "subscription.renewed"
	HostEventSubscriptionCanceled HostEventType = "subscription.canceled"
	HostEventSubscriptionPastDue  HostEventType = "subscription.past_due"
	HostEventSubscriptionResumed  HostEventType = "subscription.resumed"
	HostEventSubscriptionEnded    HostEventType = "subscription.ended"
	// Dispute lifecycle transitions.
	HostEventDisputeCreated HostEventType = "dispute.created"
	HostEventDisputeUpdated HostEventType = "dispute.updated"
	HostEventDisputeClosed  HostEventType = "dispute.closed"
	// Customer lifecycle transitions.
	HostEventCustomerCreated HostEventType = "customer.created"
	HostEventCustomerUpdated HostEventType = "customer.updated"
	// Payment method lifecycle transitions.
	HostEventPaymentMethodAttached HostEventType = "payment_method.attached"
	HostEventPaymentMethodDetached HostEventType = "payment_method.detached"
	HostEventPaymentMethodUpdated  HostEventType = "payment_method.updated"
	// Credit grant lifecycle transitions.
	HostEventCreditGrantCreated HostEventType = "credit_grant.created"
	HostEventCreditGrantRevoked HostEventType = "credit_grant.revoked"
	HostEventCreditGrantExpired HostEventType = "credit_grant.expired"
	// Credit note lifecycle transitions.
	HostEventCreditNoteCreated HostEventType = "credit_note.created"
	// Commit lifecycle transitions.
	HostEventCommitCreated             HostEventType = "commit.created"
	HostEventCommitInstallmentInvoiced HostEventType = "commit.installment_invoiced"
	HostEventCommitShortfallInvoiced   HostEventType = "commit.shortfall_invoiced"
	HostEventCommitCanceled            HostEventType = "commit.canceled"
	HostEventCommitCompleted           HostEventType = "commit.completed"
	// Checkout session transitions: a created session froze its terms for
	// customer payment (drafts emit nothing); a completed session names its
	// paid invoice; an expired one never had one.
	HostEventCheckoutSessionCreated   HostEventType = "checkout.session.created"
	HostEventCheckoutSessionCompleted HostEventType = "checkout.session.completed"
	HostEventCheckoutSessionExpired   HostEventType = "checkout.session.expired"
	// HostEventMandateRevoked: the customer revoked one of its charge
	// agreements; the merchant charges nothing more under it.
	HostEventMandateRevoked HostEventType = "mandate.revoked"
	// A watched customer's balance (every prepaid one, and every one with a
	// running charge) went under its low line, or its capacity reached zero:
	// once per crossing, re-armed by a funding.
	HostEventBalanceLow      HostEventType = "balance.low"
	HostEventBalanceDepleted HostEventType = "balance.depleted"
	// What a customer owes in one registry currency reached its amount-due
	// line (settings.balance_notices.due_amounts, or the customer's own):
	// once per crossing, re-armed once it is back under the line or the line
	// changes.
	HostEventReceivableHigh HostEventType = "receivable.high"
	// A PSP's record went stale past its renewal deadline or its provider
	// refused the credentials (psp.stale), and was caught up (psp.recovered):
	// once per crossing.
	HostEventPSPStale     HostEventType = "psp.stale"
	HostEventPSPRecovered HostEventType = "psp.recovered"
	// A merchant's incident that needs a person opened, grew graver, or was
	// resolved or dismissed: once per transition.
	HostEventIncidentOpened   HostEventType = "incident.opened"
	HostEventIncidentUpdated  HostEventType = "incident.updated"
	HostEventIncidentResolved HostEventType = "incident.resolved"
	// HostEventCustomerErased: the merchant erased the customer's personal
	// data, once per erasure, as it ran. Erase what you keep of the
	// customer; its billing stays.
	HostEventCustomerErased HostEventType = "customer.erased"
)

var hostEventTypes = []HostEventType{
	HostEventBalanceDepleted,
	HostEventBalanceLow,
	HostEventCheckoutSessionCompleted,
	HostEventCheckoutSessionCreated,
	HostEventCheckoutSessionExpired,
	HostEventCommitCanceled,
	HostEventCommitCompleted,
	HostEventCommitCreated,
	HostEventCommitInstallmentInvoiced,
	HostEventCommitShortfallInvoiced,
	HostEventCreditGrantCreated,
	HostEventCreditGrantExpired,
	HostEventCreditGrantRevoked,
	HostEventCreditNoteCreated,
	HostEventCustomerCreated,
	HostEventCustomerErased,
	HostEventCustomerUpdated,
	HostEventDelinquencyCleared,
	HostEventDelinquencyEntered,
	HostEventDelinquencyGrace,
	HostEventDisputeClosed,
	HostEventDisputeCreated,
	HostEventDisputeUpdated,
	HostEventIncidentOpened,
	HostEventIncidentResolved,
	HostEventIncidentUpdated,
	HostEventInvoiceCreated,
	HostEventInvoiceFinalized,
	HostEventInvoiceMarkedUncollectible,
	HostEventInvoicePaid,
	HostEventInvoicePaymentFailed,
	HostEventInvoiceRequiresAction,
	HostEventInvoiceVoided,
	HostEventMandateRevoked,
	HostEventPaymentFailed,
	HostEventPaymentRefunded,
	HostEventPaymentSettled,
	HostEventPaymentMethodAttached,
	HostEventPaymentMethodDetached,
	HostEventPaymentMethodUpdated,
	HostEventProductEntitlementsChanged,
	HostEventPSPRecovered,
	HostEventPSPStale,
	HostEventReceivableHigh,
	HostEventSubscriptionCanceled,
	HostEventSubscriptionCreated,
	HostEventSubscriptionEnded,
	HostEventSubscriptionPastDue,
	HostEventSubscriptionRenewed,
	HostEventSubscriptionResumed,
	HostEventSubscriptionUpdated,
}

// HostEventTypes returns every durable host event type in sorted order.
func HostEventTypes() []HostEventType {
	return slices.Clone(hostEventTypes)
}

// CustomerErasedHostEvent is customer.erased: the customer erased, as the
// account of its issuer ("" for the host's own users). It carries nothing of
// the person.
type CustomerErasedHostEvent struct {
	CustomerID    CustomerID `json:"customer_id"`
	AccountIssuer string     `json:"account_issuer"`
}

// IncidentHostEvent is an incident.* event: the incident as the transition
// left it.
type IncidentHostEvent struct {
	IncidentID IncidentID     `json:"incident_id"`
	Type       string         `json:"type"`
	Subject    string         `json:"subject"`
	Severity   string         `json:"severity"`
	Status     IncidentStatus `json:"status"`
	Episode    int32          `json:"episode"`
	PSPID      *PSPID         `json:"psp_id,omitempty"`
}

// BalanceHostEvent is balance.low or balance.depleted: the customer's balance
// in one currency as the crossing was seen, at AsOf. LowBalanceAmount is the
// line it was judged at, 0 with none. AccrualRatePerHour is its running
// charges' rate; DepletesAt is exact (running charges and wallet grant lapses),
// null when neither moves the balance. On balance.depleted, stop what the
// customer's running charges pay for.
type BalanceHostEvent struct {
	CustomerID         CustomerID       `json:"customer_id"`
	Currency           catalog.Currency `json:"currency"`
	AvailableAmount    catalog.Decimal  `json:"available_amount"`
	OwedAmount         catalog.Decimal  `json:"owed_amount"`
	AccrualRatePerHour catalog.Decimal  `json:"accrual_rate_per_hour"`
	LowBalanceAmount   catalog.Decimal  `json:"low_balance_amount"`
	AsOf               time.Time        `json:"as_of"`
	DepletesAt         *time.Time       `json:"depletes_at"`
}

// ReceivableHostEvent is receivable.high: what the customer owes in one
// currency as the crossing was seen, at AsOf, and the amount-due line it was
// judged at.
type ReceivableHostEvent struct {
	CustomerID  CustomerID       `json:"customer_id"`
	Currency    catalog.Currency `json:"currency"`
	AmountDue   catalog.Decimal  `json:"amount_due"`
	AlertAmount catalog.Decimal  `json:"alert_amount"`
	AsOf        time.Time        `json:"as_of"`
}

// InvoiceHostEvent is one invoice transition: the invoice's status and its
// payment's as the transition left them. Number is set once the invoice is
// finalized (null on draft invoice.created); PaymentID is set when a payment
// pays or voids the invoice, except for observed provider bills. Reason is set
// on invoice.payment_failed. SettlementSource is set on invoice.paid for an
// observed provider bill. Amount is the invoice's total, negative only on a
// usage invoice whose period credited more than it charged.
type InvoiceHostEvent struct {
	InvoiceID        InvoiceID           `json:"invoice_id"`
	CustomerID       CustomerID          `json:"customer_id"`
	Status           InvoiceStatus       `json:"status"`
	PaymentStatus    PaymentIntentStatus `json:"payment_status"`
	Amount           catalog.Decimal     `json:"amount"`
	Currency         catalog.Currency    `json:"currency"`
	Number           *int64              `json:"number,omitempty"`
	PaymentID        *PaymentID          `json:"payment_id,omitempty"`
	Reason           DeclineReason       `json:"reason,omitempty"`
	SettlementSource string              `json:"settlement_source,omitempty"`
}

// CheckoutSessionHostEvent is checkout.session.created,
// checkout.session.completed or checkout.session.expired: the session's frozen
// terms and checkout facts. InvoiceID, the invoice it paid, is set on
// checkout.session.completed.
type CheckoutSessionHostEvent struct {
	CheckoutSessionID CheckoutSessionID `json:"checkout_session_id"`
	CustomerID        CustomerID        `json:"customer_id"`
	InvoiceID         *InvoiceID        `json:"invoice_id,omitempty"`
	Amount            catalog.Decimal   `json:"amount"`
	Currency          catalog.Currency  `json:"currency"`
	OpenedAt          *time.Time        `json:"opened_at,omitempty"`
	SubmittedAt       *time.Time        `json:"submitted_at,omitempty"`
	ProductIDs        []ProductID       `json:"product_ids,omitempty"`
	Country           *string           `json:"country,omitempty"`
	Attribution       *Attribution      `json:"attribution,omitempty"`
	Livemode          bool              `json:"livemode"`
}

// ProductEntitlementsChangedEvent is one key edit of a product. Holders is how
// many customers held the product when it changed.
type ProductEntitlementsChangedEvent struct {
	ProductID  ProductID `json:"product_id"`
	ProductKey string    `json:"product_key"`
	Added      []string  `json:"added"`
	Removed    []string  `json:"removed"`
	Holders    int64     `json:"holders"`
}

// PaymentSettledEvent is one successful rail payment. CustomerID and what it
// paid (an invoice or a subscription's period) come
// from the authoritative payment row so a host can route the settlement
// without a second read.
type PaymentSettledEvent struct {
	PaymentID         PaymentID          `json:"payment_id"`
	CustomerID        CustomerID         `json:"customer_id"`
	InvoiceID         *InvoiceID         `json:"invoice_id,omitempty"`
	SubscriptionID    *SubscriptionID    `json:"subscription_id,omitempty"`
	CheckoutSessionID *CheckoutSessionID `json:"checkout_session_id,omitempty"`
	Amount            catalog.Decimal    `json:"amount"`
	Currency          catalog.Currency   `json:"currency"`
}

type DelinquencyHostEvent struct {
	CustomerID       CustomerID       `json:"customer_id"`
	Currency         catalog.Currency `json:"currency"`
	FromState        string           `json:"from_state"`
	ToState          string           `json:"to_state"`
	OverdueStartedAt *time.Time       `json:"overdue_started_at,omitempty"`
	OverdueAmount    catalog.Decimal  `json:"overdue_amount"`
	OverdueInvoices  int64            `json:"overdue_invoices"`
	GraceDays        int64            `json:"grace_days"`
	AmountFloor      catalog.Decimal  `json:"amount_floor"`
}

// SubscriptionHostEvent is a subscription.* lifecycle transition.
type SubscriptionHostEvent struct {
	SubscriptionID        SubscriptionID     `json:"subscription_id"`
	CustomerID            CustomerID         `json:"customer_id"`
	ProductID             ProductID          `json:"product_id"`
	Status                SubscriptionStatus `json:"status"`
	DunningState          *DunningState      `json:"dunning_state,omitempty"`
	PreviousStatus        SubscriptionStatus `json:"previous_status,omitempty"`
	CancelAtPeriodEnd     bool               `json:"cancel_at_period_end,omitempty"`
	EndReason             EndReason          `json:"end_reason,omitempty"`
	Quantity              *int32             `json:"quantity,omitempty"`
	CurrentPeriodStartsAt *time.Time         `json:"current_period_starts_at,omitempty"`
	CurrentPeriodEndsAt   *time.Time         `json:"current_period_ends_at,omitempty"`
	CanceledAt            *time.Time         `json:"canceled_at,omitempty"`
	EndedAt               *time.Time         `json:"ended_at,omitempty"`
}

// DisputeHostEvent is a dispute.* lifecycle transition.
type DisputeHostEvent struct {
	DisputeID  DisputeID        `json:"dispute_id"`
	CustomerID *CustomerID      `json:"customer_id,omitempty"`
	PaymentID  *PaymentID       `json:"payment_id,omitempty"`
	Kind       DisputeKind      `json:"kind"`
	Status     DisputeStatus    `json:"status"`
	Reason     DisputeReason    `json:"reason"`
	Network    CardNetwork      `json:"network"`
	Amount     *catalog.Decimal `json:"amount,omitempty"`
	Currency   catalog.Currency `json:"currency,omitempty"`
	ClosedAt   *time.Time       `json:"closed_at,omitempty"`
}

// PaymentRefundedEvent is payment.refunded: one settled refund of a charge.
type PaymentRefundedEvent struct {
	PaymentID         PaymentID          `json:"payment_id"`
	RefundedPaymentID *PaymentID         `json:"refunded_payment_id,omitempty"`
	CustomerID        CustomerID         `json:"customer_id"`
	InvoiceID         *InvoiceID         `json:"invoice_id,omitempty"`
	SubscriptionID    *SubscriptionID    `json:"subscription_id,omitempty"`
	CheckoutSessionID *CheckoutSessionID `json:"checkout_session_id,omitempty"`
	Amount            catalog.Decimal    `json:"amount"`
	Currency          catalog.Currency   `json:"currency"`
	Reason            RefundReason       `json:"reason,omitempty"`
}

// PaymentFailedEvent is payment.failed: one declined payment authorization.
type PaymentFailedEvent struct {
	PaymentAttemptID  PaymentAttemptID   `json:"payment_attempt_id"`
	CustomerID        CustomerID         `json:"customer_id"`
	InvoiceID         *InvoiceID         `json:"invoice_id,omitempty"`
	SubscriptionID    *SubscriptionID    `json:"subscription_id,omitempty"`
	CheckoutSessionID *CheckoutSessionID `json:"checkout_session_id,omitempty"`
	Amount            *catalog.Decimal   `json:"amount,omitempty"`
	Currency          catalog.Currency   `json:"currency,omitempty"`
	DeclineCause      DeclineCause       `json:"decline_cause,omitempty"`
	Reason            DeclineReason      `json:"reason,omitempty"`
}

// CustomerHostEvent is customer.created or customer.updated. It carries no
// personal data.
type CustomerHostEvent struct {
	CustomerID    CustomerID `json:"customer_id"`
	AccountIssuer string     `json:"account_issuer"`
	UpdatedFields []string   `json:"updated_fields,omitempty"`
}

// PaymentMethodHostEvent is payment_method.attached, payment_method.detached or
// payment_method.updated.
type PaymentMethodHostEvent struct {
	PaymentMethodID PaymentMethodID `json:"payment_method_id"`
	CustomerID      CustomerID      `json:"customer_id"`
	Rail            Rail            `json:"rail,omitempty"`
	Status          string          `json:"status,omitempty"`
	CardBrand       string          `json:"card_brand,omitempty"`
	CardLast4       string          `json:"card_last4,omitempty"`
	CardExpMonth    *int16          `json:"card_exp_month,omitempty"`
	CardExpYear     *int16          `json:"card_exp_year,omitempty"`
	Change          string          `json:"change,omitempty"`
}

// CreditGrantHostEvent is credit_grant.created, credit_grant.revoked or
// credit_grant.expired.
type CreditGrantHostEvent struct {
	CreditGrantID CreditGrantID       `json:"credit_grant_id"`
	CustomerID    CustomerID          `json:"customer_id"`
	Currency      catalog.Currency    `json:"currency"`
	Amount        catalog.Decimal     `json:"amount"`
	FundingSource CreditFundingSource `json:"funding_source"`
	ProductID     *ProductID          `json:"product_id,omitempty"`
	PaymentID     *PaymentID          `json:"payment_id,omitempty"`
	EffectiveAt   *time.Time          `json:"effective_at,omitempty"`
	ExpiresAt     *time.Time          `json:"expires_at,omitempty"`
}

// CreditNoteHostEvent is credit_note.created: one immutable credit note issued
// against a finalized invoice.
type CreditNoteHostEvent struct {
	CreditNoteID           CreditNoteID         `json:"credit_note_id"`
	Number                 string               `json:"number"`
	InvoiceID              InvoiceID            `json:"invoice_id"`
	InvoiceNumber          int64                `json:"invoice_number"`
	CustomerID             CustomerID           `json:"customer_id"`
	Currency               catalog.Currency     `json:"currency"`
	Subtotal               catalog.Decimal      `json:"subtotal"`
	TaxAmount              catalog.Decimal      `json:"tax_amount"`
	Total                  catalog.Decimal      `json:"total"`
	RefundAmount           catalog.Decimal      `json:"refund_amount"`
	CreditAmount           catalog.Decimal      `json:"credit_amount"`
	AppliedToInvoiceAmount catalog.Decimal      `json:"applied_to_invoice_amount"`
	OutOfBandAmount        catalog.Decimal      `json:"out_of_band_amount"`
	RefundPaymentID        *PaymentID           `json:"refund_payment_id,omitempty"`
	RefundActionID         *ProviderOperationID `json:"refund_action_id,omitempty"`
	CreditGrantID          *CreditGrantID       `json:"credit_grant_id,omitempty"`
	Reason                 CreditNoteReason     `json:"reason"`
	IssuedAt               time.Time            `json:"issued_at"`
}

// CommitHostEvent is a commit.* lifecycle transition.
type CommitHostEvent struct {
	CommitID        CommitID             `json:"commit_id"`
	CustomerID      CustomerID           `json:"customer_id"`
	Kind            CommitKind           `json:"kind"`
	Status          CommitStatus         `json:"status"`
	Currency        catalog.Currency     `json:"currency"`
	TotalAmount     catalog.Decimal      `json:"total_amount"`
	InstallmentID   *CommitInstallmentID `json:"installment_id,omitempty"`
	InvoiceID       *InvoiceID           `json:"invoice_id,omitempty"`
	CreditGrantID   *CreditGrantID       `json:"credit_grant_id,omitempty"`
	InvoiceAmount   *catalog.Decimal     `json:"invoice_amount,omitempty"`
	QualifiedSpend  *catalog.Decimal     `json:"qualified_spend,omitempty"`
	ShortfallAmount *catalog.Decimal     `json:"shortfall_amount,omitempty"`
	CancelReason    *string              `json:"cancel_reason,omitempty"`
}
