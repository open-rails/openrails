package billing

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/open-rails/openrails/catalog"
)

// DeclaredBilling is one merchant's declared billing facts: what a host knows
// to be true at AsOf, classified by OpenRails through the same pipeline the
// pull/probe/webhook planes use. Imports are idempotent by the rows' stable
// identities; re-posting the same book at the same as_of is a no-op.
type DeclaredBilling struct {
	// AsOf is the evidence horizon: every classification evaluates against it,
	// never wall-clock, so the same book classifies identically whenever it runs.
	AsOf time.Time `json:"as_of"`
	// SubscriptionsExhaustive declares that this call covers the merchant's
	// entire subscription book. It is checked against ExpectedSubscriptions;
	// a subscription the book omits is not visited, never canceled.
	SubscriptionsExhaustive bool `json:"subscriptions_exhaustive,omitempty"`
	// ExpectedSubscriptions is the typed confirmation required alongside
	// SubscriptionsExhaustive; a mismatch refuses the whole import.
	ExpectedSubscriptions *int `json:"expected_subscriptions,omitempty"`
	// DefaultPSP attributes every declared provider row that names no PSP of
	// its own. A row that resolves to neither refuses the whole import.
	DefaultPSP     PSPRef                  `json:"default_psp,omitzero"`
	Customers      []DeclaredCustomer      `json:"customers,omitempty"`
	PaymentMethods []DeclaredPaymentMethod `json:"payment_methods,omitempty"`
	// PSPCustomers link customers to their customer objects at a PSP, so
	// later provider events on them attribute to the customer.
	PSPCustomers  []DeclaredPSPCustomer  `json:"psp_customers,omitempty"`
	Subscriptions []DeclaredSubscription `json:"subscriptions,omitempty"`
	Transactions  []DeclaredTransaction  `json:"transactions,omitempty"`
	// TransactionRefs are provider transactions known only by id, read from
	// the provider after the import.
	TransactionRefs []DeclaredTransactionRef `json:"transaction_refs,omitempty"`
	// ReportedAttempts are charge attempts the source logged, outcome and
	// time only: renewal evidence until the provider's record replaces it.
	ReportedAttempts []DeclaredReportedAttempt `json:"reported_attempts,omitempty"`
	// AdminGrants are comped access windows with no payment behind them.
	// Re-declarations reconcile imported grants at AsOf; removal is explicit.
	AdminGrants []DeclaredAdminGrant `json:"admin_grants,omitempty"`
	// Purchases are settled one-off sales, each an invoice with its payment.
	Purchases []DeclaredPurchase `json:"purchases,omitempty"`
	// HistoricalPayments records confirmed receipts without inventing
	// subscriptions or access.
	HistoricalPayments []DeclaredHistoricalPayment `json:"historical_payments,omitempty"`
}

// DeclaredHistoricalPayment is a confirmed successful NMI payment and its
// known refunds, whose subscription or catalog purchase is unavailable.
// The caller supplies those facts. It records history only:
// no access, recurring agreement or future collection is created.
// Amount is in native units (micros for USD); PSP falls back to DefaultPSP.
type DeclaredHistoricalPayment struct {
	SourceID      string                     `json:"source_id"`
	Customer      CustomerID                 `json:"customer"`
	PSP           PSPRef                     `json:"psp,omitzero"`
	Rail          Rail                       `json:"rail"`
	TransactionID string                     `json:"transaction_id"`
	Amount        int64                      `json:"amount,string"`
	Currency      catalog.Currency           `json:"currency"`
	PaidAt        time.Time                  `json:"paid_at"`
	Refunds       []DeclaredHistoricalRefund `json:"refunds,omitempty"`
}

// DeclaredHistoricalRefund is a confirmed refund with its own provider ID.
// Amount is positive in the original payment's currency and native units.
// Customer and PSP are inherited from the enclosing historical payment.
type DeclaredHistoricalRefund struct {
	TransactionID string    `json:"transaction_id"`
	Amount        int64     `json:"amount,string"`
	RefundedAt    time.Time `json:"refunded_at"`
}

// DeclaredPurchase is one settled one-off sale: an engine-owned invoice with
// frozen lines and the rail payment that paid it. Idempotent by SourceID and
// by (PSP, TransactionID). Amount must equal the lines' total, in a fiat
// currency; a row that does not is refused with a finding. A sale whose
// amount the source did not record omits Amount and every line's
// UnitAmount: it grants its lines' access and records no money until a later
// book states the amount.
type DeclaredPurchase struct {
	SourceID string     `json:"source_id"`
	Customer CustomerID `json:"customer"`
	Rail     Rail       `json:"rail"`
	// PSP is the account that took the payment; falls back to DefaultPSP.
	PSP           PSPRef           `json:"psp,omitzero"`
	TransactionID string           `json:"transaction_id"`
	Currency      catalog.Currency `json:"currency"`
	// Amount is what the sale took, nil when the source did not record it.
	Amount     *int64                `json:"amount,string,omitempty"`
	PaidAt     time.Time             `json:"paid_at"`
	Lines      []DeclaredInvoiceLine `json:"lines"`
	Settlement *DeclaredSettlement   `json:"settlement,omitempty"`
	// Evidence is the host's verbatim legacy payload, stored for forensics.
	Evidence json.RawMessage `json:"evidence,omitempty"`
}

// DeclaredInvoiceLine is one line as sold. Price is the price it was sold at;
// a sale whose source recorded no price omits it and names the Product sold:
// exactly one of the two is set. UnitAmount is what the line took, not
// today's catalog price; nil when the purchase's amount is unknown.
// AccessEndsAt ends the product's access window; nil takes the price's access
// duration from PaidAt, and a line without a price then grants no access.
type DeclaredInvoiceLine struct {
	Price        PriceID    `json:"price,omitzero"`
	Product      ProductID  `json:"product,omitzero"`
	Quantity     *int       `json:"quantity,omitempty"`
	UnitAmount   *int64     `json:"unit_amount,string,omitempty"`
	Description  string     `json:"description,omitempty"`
	AccessEndsAt *time.Time `json:"access_ends_at,omitempty"`
}

// DeclaredSettlement is how the rail settled a purchase, as its record shows:
// for Solana, the transfer's token mint, its amount in the token's base units
// and the wallets it moved from and to.
type DeclaredSettlement struct {
	Asset      string `json:"asset"`
	Quantity   string `json:"quantity"`
	FromWallet string `json:"from_wallet,omitempty"`
	ToWallet   string `json:"to_wallet,omitempty"`
}

// DeclaredCustomer ensures a customer row for a host subject. Who the
// customer is comes from the host's directory, never the import.
type DeclaredCustomer struct {
	Customer CustomerID `json:"customer"`
}

// PSPRef names the PSP a declared row belongs to: the psps row id, or the
// merchant's manifest PSP key. Exactly one form is set.
type PSPRef struct {
	ID  *PSPID `json:"id,omitempty"`
	Key string `json:"key,omitempty"`
}

// ParsePSPRef reads a PSP named by id (psp_…) or key: the inverse of
// String. A psp_ prefix that is no id is an error.
func ParsePSPRef(s string) (PSPRef, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, pspIDPrefix) {
		return PSPRef{Key: s}, nil
	}
	id, err := ParsePSPID(s)
	if err != nil {
		return PSPRef{}, err
	}
	return PSPRef{ID: &id}, nil
}

// IsZero reports whether the ref names nothing.
func (r PSPRef) IsZero() bool {
	return (r.ID == nil || r.ID.IsZero()) && strings.TrimSpace(r.Key) == ""
}

func (r PSPRef) String() string {
	if r.ID != nil && !r.ID.IsZero() {
		return r.ID.String()
	}
	return strings.TrimSpace(r.Key)
}

// DeclaredPaymentMethod is a stored instrument fact, idempotent by
// (psp, rail_customer_ref, rail_method_ref).
type DeclaredPaymentMethod struct {
	Customer CustomerID `json:"customer"`
	Rail     Rail       `json:"rail"`
	// PSP is the account holding the vault entry; falls back to DefaultPSP.
	PSP             PSPRef `json:"psp,omitzero"`
	RailCustomerRef string `json:"rail_customer_ref"`
	RailMethodRef   string `json:"rail_method_ref"`
	// RecurringTransactionID is the NMI transaction the source says stored
	// the card for its recurring agreement; when omitted, the first approved
	// sale of the method's NMI schedule. A mandate cites it only once NMI's
	// record shows an approved customer-initiated charge on this vault. It
	// never replaces an already captured reference.
	RecurringTransactionID string `json:"recurring_transaction_id,omitempty"`
	// Card is the stored card's display facts, as the provider reported them.
	Card *CardDetails `json:"card,omitempty"`
	// CreatedAt is when the source stored the card; omitted, the card is
	// dated when OpenRails recorded it.
	CreatedAt time.Time `json:"created_at,omitempty"`
}

// DeclaredPSPCustomer is a customer's customer object at one PSP (a Stripe
// cus_), on a rail that has one. It is recorded unless the customer already
// maps another one there: that one is kept and Reasons[SourceID] says so. A
// ref another customer holds refuses the import.
type DeclaredPSPCustomer struct {
	SourceID string     `json:"source_id,omitempty"`
	Customer CustomerID `json:"customer"`
	Rail     Rail       `json:"rail"`
	// PSP is the account holding the customer; falls back to DefaultPSP.
	PSP               PSPRef `json:"psp,omitzero"`
	RemoteCustomerRef string `json:"remote_customer_ref"`
}

// PaymentMethodRef links a DeclaredSubscription to a DeclaredPaymentMethod.
type PaymentMethodRef struct {
	Rail            Rail   `json:"rail"`
	RailCustomerRef string `json:"rail_customer_ref"`
	RailMethodRef   string `json:"rail_method_ref"`
}

// EndReason is why a declared subscription ended, as its source recorded it.
type EndReason string

const (
	EndUserCanceled  EndReason = "user_canceled"
	EndChargeback    EndReason = "chargeback"
	EndPaymentFailed EndReason = "payment_failed"
	// EndUnknown: the source recorded the end, not why. The provider's
	// records refine it where they can.
	EndUnknown EndReason = "unknown"
)

// DeclaredEnd is a subscription's end as its source recorded it. At is when
// access ends or ended, zero when the source recorded that it ended by AsOf
// but not when: its provider's record dates it, and until then it grants no
// access and counts in no churn. CanceledAt is when the cancel was decided,
// nil when the source did not record it, never after AsOf. ScheduleLive: the
// provider's schedule was not confirmed dead at AsOf, so the end is a claim a
// read of the provider settles; nothing is stopped at the provider.
type DeclaredEnd struct {
	At           time.Time  `json:"at,omitzero"`
	Reason       EndReason  `json:"reason"`
	CanceledAt   *time.Time `json:"canceled_at,omitempty"`
	ScheduleLive bool       `json:"schedule_live,omitempty"`
}

// DunningEvidence is the host's dunning state at AsOf. NextRetryAt is the
// source's planned retry and is not read: OpenRails schedules the next
// attempt by the merchant's dunning policy from Retries and LastRetryAt.
type DunningEvidence struct {
	Retries      int        `json:"retries"`
	LastRetryAt  *time.Time `json:"last_retry_at,omitempty"`
	NextRetryAt  *time.Time `json:"next_retry_at,omitempty"`
	ScheduleLive bool       `json:"schedule_live"`
}

// DeclaredTransaction is one provider receipt whose facts the source holds,
// including charges and refunds. Amount is in the currency's native units
// (micros for USD), and must be a whole number of the provider's minor unit.
// An NMI or CCBill charge names the provider's own transaction id (digits
// only). A charge known only by its id is a DeclaredTransactionRef.
type DeclaredTransaction struct {
	// SourceID requests a receipt outcome independently of the subscription (NMI).
	SourceID string `json:"source_id,omitempty"`
	// OriginalTransactionID links a separate NMI refund to its successful charge.
	OriginalTransactionID string           `json:"original_transaction_id,omitempty"`
	RailSubscriptionID    string           `json:"rail_subscription_id"`
	TransactionID         string           `json:"transaction_id"`
	Type                  string           `json:"type,omitempty"` // sale | refund | chargeback | decline; "" = sale
	Success               bool             `json:"success"`
	Amount                int64            `json:"amount,string"`
	Currency              catalog.Currency `json:"currency"`
	OccurredAt            time.Time        `json:"occurred_at"`
	// NextBillingAt is the verified provider boundary accompanying this receipt.
	NextBillingAt *time.Time `json:"next_billing_at,omitempty"`
	// StripeInvoice is the complete verified bill, repeated identically for each receipt.
	StripeInvoice *DeclaredStripeInvoice `json:"stripe_invoice,omitempty"`
}

// DeclaredSubscription is one subscription's facts, not classifications.
type DeclaredSubscription struct {
	SourceID string     `json:"source_id"` // host's stable id: idempotency and audit
	Customer CustomerID `json:"customer"`
	// Price is what the subscription bills. A provider-run subscription
	// (NMI, CCBill, Stripe) whose price the source does not know omits it and
	// names the Product it grants instead: exactly one of the two is set. It
	// lands unverified, adds no MRR, and its provider's record or a later
	// book fills the price in.
	Price              PriceID   `json:"price,omitzero"`
	Product            ProductID `json:"product,omitzero"`
	Rail               Rail      `json:"rail"`
	RailSubscriptionID string    `json:"rail_subscription_id"`
	// PSP is the merchant account owning this subscription at the provider;
	// falls back to DefaultPSP.
	PSP PSPRef `json:"psp,omitzero"`
	// StartedAt is when the subscription began, zero when the source did
	// not record it: it then counts from the earliest evidence the book holds
	// (a charge, its paid cycle, its cancel or end, else as_of) until its
	// provider's record or a later book states the start.
	StartedAt time.Time `json:"started_at,omitzero"`
	// PaidThrough is when the paid period ends. Unless a declared approved
	// charge paid the cycle before it, it is the source's claim: the
	// subscription lands unverified, its access kept, until a read of its
	// provider confirms or corrects it.
	PaidThrough *time.Time `json:"paid_through,omitempty"`
	// End is the subscription's end, when the source recorded one.
	End           *DeclaredEnd      `json:"end,omitempty"`
	Dunning       *DunningEvidence  `json:"dunning,omitempty"`
	PaymentMethod *PaymentMethodRef `json:"payment_method,omitempty"`
	// AcceptedSchedule is required for a live imported NMI/CCBill schedule.
	// These are operator-verified accepted terms, not a request to reconstruct
	// historical bills from the current catalog or paid-through timestamp.
	AcceptedSchedule *DeclaredProviderSchedule `json:"accepted_schedule,omitempty"`
	// Evidence is the host's verbatim legacy payload, stored for forensics.
	Evidence json.RawMessage `json:"evidence,omitempty"`
}

// DeclaredTransactionRef is a provider transaction the source knows only by
// its id and customer. Its provider's record gives its amount, date and
// outcome. It belongs to the subscription the provider's record names, else
// to the one RailSubscriptionID names; otherwise an approved charge is
// recorded as the customer's payment, with no access. NMI only.
type DeclaredTransactionRef struct {
	SourceID      string     `json:"source_id,omitempty"`
	Customer      CustomerID `json:"customer"`
	PSP           PSPRef     `json:"psp,omitzero"`
	TransactionID string     `json:"transaction_id"`
	// RailSubscriptionID is the provider subscription the source recorded
	// the charge on, omitted when it recorded none.
	RailSubscriptionID string `json:"rail_subscription_id,omitempty"`
}

// DeclaredReportedAttempt is a charge attempt its source logged: its outcome
// and time, unconfirmed by the provider, and NMI's transaction id when the
// source kept one. A renewal attempt counts in the renewal outcome measures
// (evidence host_reported) on the cycle it tried to collect until the
// provider's record replaces it: the record of its id, or a read of its
// cycle. A checkout attempt (a new signup's charge) is kept and counts in no
// renewal measure. Neither records money. NMI only; a charge known by id is
// also declared as a DeclaredTransactionRef for its money.
type DeclaredReportedAttempt struct {
	// SourceID is the source's own record of the attempt, unique per PSP.
	SourceID string              `json:"source_id"`
	Customer CustomerID          `json:"customer"`
	PSP      PSPRef              `json:"psp,omitzero"`
	Kind     ReportedAttemptKind `json:"kind"`
	// RailSubscriptionID is the schedule a renewal attempt was for, omitted
	// when the source recorded none: it is then the customer's one
	// subscription on the PSP whose life spans At, or unplaced.
	RailSubscriptionID string `json:"rail_subscription_id,omitempty"`
	// TransactionID is NMI's id, omitted when the source kept none.
	TransactionID string         `json:"transaction_id,omitempty"`
	Outcome       AttemptOutcome `json:"outcome"`
	At            time.Time      `json:"at"`
	// Currency is the currency the source charged in, when it knows it. A
	// renewal of a subscription with no price needs it: its attempts make
	// cycles of their own, with no amount or period, counted in the outcome
	// rates only.
	Currency catalog.Currency `json:"currency,omitempty"`
}

// ReportedAttemptKind is what a reported attempt tried to collect.
type ReportedAttemptKind string

const (
	// ReportedRenewal is a subscription's rebill or one of its retries.
	ReportedRenewal ReportedAttemptKind = "renewal"
	// ReportedCheckout is a new signup's charge, before any subscription.
	ReportedCheckout ReportedAttemptKind = "checkout"
)

// DeclaredProviderSchedule is the accepted recurring obligation of a provider
// schedule. FirstDueAt anchors its first renewal; retry dates do not move it.
type DeclaredProviderSchedule struct {
	SourceReference string           `json:"source_reference"`
	Amount          int64            `json:"amount,string"`
	Currency        catalog.Currency `json:"currency"`
	Quantity        *int             `json:"quantity,omitempty"`
	IntervalHours   int              `json:"interval_hours,omitempty"`
	// IntervalMonths selects calendar cadence; exactly one interval is set.
	IntervalMonths int       `json:"interval_months,omitempty"`
	FirstDueAt     time.Time `json:"first_due_at"`
}

// DeclaredAdminGrant is a comped product window with no payment behind it,
// keyed by SourceID within the merchant. A changed window takes effect at
// DeclaredBilling.AsOf; identical declarations are skipped. A nil EndsAt is
// indefinite. Omitting a grant does not remove it.
type DeclaredAdminGrant struct {
	Customer CustomerID `json:"customer"`
	Product  ProductID  `json:"product"`
	SourceID string     `json:"source_id"`
	// StartsAt is when the comp began, zero when the source did not record
	// it: the grant then runs from when OpenRails first records it (the
	// book's AsOf), reads show no start and access tenure through it is
	// unknown. Nothing fills it in; EndsAt must then be after that AsOf.
	StartsAt time.Time  `json:"starts_at,omitzero"`
	EndsAt   *time.Time `json:"ends_at,omitempty"`
	// Removed ends an imported grant at AsOf. StartsAt and EndsAt are ignored.
	Removed bool `json:"removed,omitempty"`
}

// BillingImportResult reports per-SourceID outcomes for subscriptions, admin
// grants, purchases, historical payments and named NMI receipts. Customers and
// payment methods are idempotent upserts. Reasons says why a source was
// blocked, or skipped untouched: provider_authority for a subscription whose
// facts the provider's evidence owns, which a host's book never rewrites.
type BillingImportResult struct {
	Imported []string          `json:"imported"`
	Skipped  []string          `json:"skipped"`
	Blocked  []string          `json:"blocked"`
	Reasons  map[string]string `json:"reasons"`
	// ReportedAttempts counts the book's reported attempts and its declared
	// NMI charges and declines, as renewal outcomes.
	ReportedAttempts ReportedAttemptCounts `json:"reported_attempts"`
}

// ReportedAttemptCounts are a book's reported renewal attempts: placed on
// the rebill cycle they tried to collect; already answered by the provider,
// whose record confirmed or contradicted them; or unplaced (no subscription
// to hold them, no cycle terms, before the first renewal or after the end).
// Checkouts are the checkout attempts kept.
type ReportedAttemptCounts struct {
	Placed       int `json:"placed"`
	Confirmed    int `json:"confirmed"`
	Contradicted int `json:"contradicted"`
	Unplaced     int `json:"unplaced"`
	Checkouts    int `json:"checkouts"`
}

// DeclaredStripeInvoice is an operator-verified invoice snapshot. All amounts
// use the currency's native units, like DeclaredTransaction; no amount is
// inferred from the current catalog. At most 1000 lines/payments are accepted.
type DeclaredStripeInvoice struct {
	ID                string                         `json:"id"`
	CustomerReference string                         `json:"customer_reference"`
	Status            string                         `json:"status"`
	Reason            string                         `json:"reason"`
	Currency          catalog.Currency               `json:"currency"`
	Total             int64                          `json:"total,string"`
	AmountDue         int64                          `json:"amount_due,string"`
	AmountPaid        int64                          `json:"amount_paid,string"`
	AmountRemaining   int64                          `json:"amount_remaining,string"`
	AmountOffStripe   int64                          `json:"amount_off_stripe,string"`
	StartingBalance   int64                          `json:"starting_balance,string"`
	PrePaymentCredit  int64                          `json:"pre_payment_credit,string"`
	DueAt             time.Time                      `json:"due_at"`
	Lines             []DeclaredStripeInvoiceLine    `json:"lines"`
	Payments          []DeclaredStripeInvoicePayment `json:"payments"`
}

// DeclaredStripeInvoiceLine preserves one finalized line and its service period.
type DeclaredStripeInvoiceLine struct {
	ID             string    `json:"id"`
	PriceReference string    `json:"price_reference,omitempty"`
	Description    string    `json:"description"`
	Quantity       *int      `json:"quantity,omitempty"`
	Amount         int64     `json:"amount,string"`
	PeriodStart    time.Time `json:"period_start"`
	PeriodEnd      time.Time `json:"period_end"`
}

// DeclaredStripeInvoicePayment is a verified actual invoice allocation. Credit
// and out-of-band settlement belong on the invoice, never in this cash list.
type DeclaredStripeInvoicePayment struct {
	ID              string    `json:"id"`
	ChargeID        string    `json:"charge_id"`
	PaymentIntentID string    `json:"payment_intent_id,omitempty"`
	Amount          int64     `json:"amount,string"`
	PaidAt          time.Time `json:"paid_at"`
}
