package billing

import (
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/catalog"
)

// HostEventID names one host event; on the wire "hev_<uuid>".
type HostEventID uuid.UUID

const hostEventIDPrefix = "hev_"

func ParseHostEventID(s string) (HostEventID, error) {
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
	HostEventDelinquencyGrace   HostEventType = "delinquency.grace"
	HostEventDelinquencyEntered HostEventType = "delinquency.entered"
	HostEventDelinquencyCleared HostEventType = "delinquency.cleared"
	// HostEventProductEntitlementsChanged is a product gaining or losing keys:
	// every holder's access changed with it.
	HostEventProductEntitlementsChanged HostEventType = "product.entitlements_changed"
	// Invoice transitions: fulfil on invoice.paid.
	HostEventInvoicePaid           HostEventType = "invoice.paid"
	HostEventInvoiceRequiresAction HostEventType = "invoice.requires_action"
	HostEventInvoicePaymentFailed  HostEventType = "invoice.payment_failed"
	// HostEventInvoiceVoided: an invoice the merchant voided, or a renewal
	// invoice its subscription's end left unowed.
	HostEventInvoiceVoided HostEventType = "invoice.voided"
	// Checkout session transitions: a completed session names its paid
	// invoice; an expired one never had one.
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
	IncidentID IncidentID    `json:"incident_id"`
	Type       string        `json:"type"`
	Subject    string        `json:"subject"`
	Severity   string        `json:"severity"`
	State      IncidentState `json:"state"`
	Episode    int32         `json:"episode"`
	PSPID      *PSPID        `json:"psp_id,omitempty"`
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
	AvailableAmount    int64            `json:"available_amount,string"`
	OwedAmount         int64            `json:"owed_amount,string"`
	AccrualRatePerHour int64            `json:"accrual_rate_per_hour,string"`
	LowBalanceAmount   int64            `json:"low_balance_amount,string"`
	AsOf               time.Time        `json:"as_of"`
	DepletesAt         *time.Time       `json:"depletes_at"`
}

// ReceivableHostEvent is receivable.high: what the customer owes in one
// currency as the crossing was seen, at AsOf, and the amount-due line it was
// judged at.
type ReceivableHostEvent struct {
	CustomerID  CustomerID       `json:"customer_id"`
	Currency    catalog.Currency `json:"currency"`
	AmountDue   int64            `json:"amount_due,string"`
	AlertAmount int64            `json:"alert_amount,string"`
	AsOf        time.Time        `json:"as_of"`
}

// InvoiceHostEvent is one invoice transition: the invoice's status and its
// payment's as the transition left them. Number is set on invoice.paid;
// PaymentID is set when a payment pays or voids the invoice, except for
// observed provider bills. Reason is set on invoice.payment_failed.
// SettlementSource is set on invoice.paid for an observed provider bill.
// Amount is the invoice's total, negative only on a usage invoice whose
// period credited more than it charged.
type InvoiceHostEvent struct {
	InvoiceID        InvoiceID           `json:"invoice_id"`
	CustomerID       CustomerID          `json:"customer_id"`
	Status           InvoiceStatus       `json:"status"`
	PaymentStatus    PaymentIntentStatus `json:"payment_status"`
	Amount           int64               `json:"amount,string"`
	Currency         catalog.Currency    `json:"currency"`
	Number           *int64              `json:"number,omitempty"`
	PaymentID        *PaymentID          `json:"payment_id,omitempty"`
	Reason           DeclineReason       `json:"reason,omitempty"`
	SettlementSource string              `json:"settlement_source,omitempty"`
}

// CheckoutSessionHostEvent is checkout.session.completed or
// checkout.session.expired: the session's total as it closed. InvoiceID, the
// invoice it paid, is set on checkout.session.completed.
type CheckoutSessionHostEvent struct {
	CheckoutSessionID CheckoutSessionID `json:"checkout_session_id"`
	CustomerID        CustomerID        `json:"customer_id"`
	InvoiceID         *InvoiceID        `json:"invoice_id,omitempty"`
	Amount            int64             `json:"amount,string"`
	Currency          catalog.Currency  `json:"currency"`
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
	Amount            int64              `json:"amount,string"`
	Currency          catalog.Currency   `json:"currency"`
}

type DelinquencyHostEvent struct {
	CustomerID       CustomerID       `json:"customer_id"`
	Currency         catalog.Currency `json:"currency"`
	FromState        string           `json:"from_state"`
	ToState          string           `json:"to_state"`
	OverdueStartedAt *time.Time       `json:"overdue_started_at,omitempty"`
	OverdueAmount    int64            `json:"overdue_amount,string"`
	OverdueInvoices  int64            `json:"overdue_invoices"`
	GraceDays        int64            `json:"grace_days"`
	AmountFloor      int64            `json:"amount_floor,string"`
}

// HostEvent is a typed host-fact projection with one payload selected by Type.
// The retained Event log is the transport; reading never mutates a fact.
type HostEvent struct {
	ID          HostEventID           `json:"id"`
	MerchantID  MerchantID            `json:"merchant_id"`
	Type        HostEventType         `json:"type"`
	OccurredAt  time.Time             `json:"occurred_at"`
	Payment     *PaymentSettledEvent  `json:"payment"`
	Delinquency *DelinquencyHostEvent `json:"delinquency"`
	// ProductEntitlements is set for product.entitlements_changed.
	ProductEntitlements *ProductEntitlementsChangedEvent `json:"product_entitlements"`
	// Invoice is set for the invoice.* events.
	Invoice *InvoiceHostEvent `json:"invoice"`
	// Mandate is set for mandate.revoked.
	Mandate *MandateHostEvent `json:"mandate"`
	// Balance is set for balance.low and balance.depleted.
	Balance *BalanceHostEvent `json:"balance"`
	// Receivable is set for receivable.high.
	Receivable *ReceivableHostEvent `json:"receivable"`
	// PSP is set for psp.stale and psp.recovered.
	PSP *PSPHostEvent `json:"psp"`
	// Incident is set for the incident.* events.
	Incident *IncidentHostEvent `json:"incident"`
	// CustomerErased is set for customer.erased.
	CustomerErased *CustomerErasedHostEvent `json:"customer_erased"`
}
