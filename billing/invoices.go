package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// InvoiceStatus is where a bill stands, as Stripe's Invoice: draft (a usage
// invoice still taking its period's usage), open (it is owed; its payment may
// be in progress), paid (paid and fulfilled), void (withdrawn by the
// merchant, or a renewal its subscription's end left unowed) or
// uncollectible (a usage invoice the merchant wrote off; collecting it
// reopens it). An invoice never expires.
type InvoiceStatus string

const (
	// InvoiceDraft is a usage invoice whose period runs: its lines grow as
	// usage posts, and it is issued, open or paid, at the period's end.
	InvoiceDraft InvoiceStatus = "draft"
	InvoiceOpen  InvoiceStatus = "open"
	InvoicePaid  InvoiceStatus = "paid"
	InvoiceVoid  InvoiceStatus = "void"
	// InvoiceUncollectible is a usage invoice written off.
	InvoiceUncollectible InvoiceStatus = "uncollectible"
)

// InvoiceOrigin says what issued an invoice.
type InvoiceOrigin string

const (
	// InvoiceOriginMerchant is a bill the merchant created for the customer.
	InvoiceOriginMerchant InvoiceOrigin = "merchant"
	// InvoiceOriginCheckout is the paid invoice issued by a completed checkout.
	InvoiceOriginCheckout InvoiceOrigin = "checkout"
	// InvoiceOriginSubscription is a renewal of an engine-owned subscription:
	// one per period, due when it starts. Its automatic collection and
	// retries are its attempts; a failed one leaves it open for the customer
	// to pay.
	InvoiceOriginSubscription InvoiceOrigin = "subscription"
	// InvoiceOriginUsage is usage and running charges billed in arrears: one
	// per customer, currency and period (or, past the customer's threshold,
	// the period so far), a draft until the period ends, with a line per
	// meter cell and price version and per running charge, due after the
	// customer's net terms. The balance its postings drew pays it first;
	// what they left owed is collected or remitted.
	InvoiceOriginUsage InvoiceOrigin = "usage"
)

// CreateInvoiceParams creates a merchant invoice: a bill for one customer,
// which they pay on the merchant's own site (POST /v1/me/invoices/{id}/pay),
// or, with PayURL, at its pay URL. It never charges and never expires: it
// stays open until paid or voided. A pay URL expires on its own.
type CreateInvoiceParams struct {
	CustomerID CustomerID   `json:"customer_id"`
	Lines      []LineParams `json:"lines"`
	// PayURL asks for the invoice's pay URL (Invoice.PayURL), where the
	// customer pays. The deployment must serve a checkout origin. Cannot be
	// combined with AutoFinalize=false; pass PayURL to Finalize instead.
	PayURL *InvoicePayURLParams `json:"pay_url,omitempty"`
	// CollectionMethod is how the invoice is collected: send_invoice (the
	// default) waits for the customer to pay it; charge_automatically charges
	// their default card at once, then retries a decline on the merchant's
	// dunning policy. An invoice charged automatically is in a card currency,
	// in whole minor units, and sells no recurring price.
	CollectionMethod InvoiceCollectionMethod `json:"collection_method,omitempty"`
	// AutoFinalize controls whether the merchant invoice is finalized
	// immediately (default true). When false, the invoice is created in
	// editable draft status with no invoice number, no finalized_at timestamp,
	// and no collection started until Finalize is called.
	AutoFinalize *bool `json:"auto_finalize,omitempty"`
	// Memo is an optional merchant memo attached to the invoice.
	Memo *string `json:"memo,omitempty"`
	// DueAt optionally sets when the merchant invoice is due.
	DueAt *time.Time `json:"due_at,omitempty"`
	// Metadata holds optional merchant key-value pairs on the invoice.
	Metadata map[string]string `json:"metadata,omitempty"`
	// TaxAddress optionally overrides the customer's stored tax address when
	// calculating tax for this invoice.
	TaxAddress *TaxAddress `json:"tax_address,omitempty"`
}

// UpdateInvoiceParams updates an editable draft merchant invoice
// (PATCH /v1/invoices/{id}). Only draft merchant invoices can be updated;
// finalized invoices return 409 invoice_action_not_allowed.
type UpdateInvoiceParams struct {
	// Lines replaces all draft invoice lines when non-nil and recomputes
	// subtotal, discount_amount, and total.
	Lines []LineParams `json:"lines,omitempty"`
	// Memo updates the draft invoice memo when non-nil (an empty string clears it).
	Memo *string `json:"memo,omitempty"`
	// DueAt updates the draft invoice due date when non-nil.
	DueAt *time.Time `json:"due_at,omitempty"`
	// Metadata replaces the draft invoice metadata when non-nil (an empty map clears it).
	Metadata map[string]string `json:"metadata,omitempty"`
}

// FinalizeInvoiceParams finalizes a draft merchant invoice
// (POST /v1/invoices/{id}/finalize), assigning its sequential invoice number,
// setting finalized_at, transitioning to open (or paid if zero-total / unit),
// and optionally attaching a pay URL.
type FinalizeInvoiceParams struct {
	// PayURL optionally attaches a hosted pay URL when finalizing the draft.
	PayURL *InvoicePayURLParams `json:"pay_url,omitempty"`
}

// InvoiceCollectionOwner names the authority allowed to collect an invoice.
// Provider and NMI schedule invoices cannot be paid through generic invoice APIs.
type InvoiceCollectionOwner string

const (
	InvoiceCollectionEngine      InvoiceCollectionOwner = "engine"
	InvoiceCollectionNMISchedule InvoiceCollectionOwner = "nmi_schedule"
	InvoiceCollectionProvider    InvoiceCollectionOwner = "provider"
)

// Invoice is one bill with frozen lines and total. Its collection owner decides
// how it is paid; its id is not a credential. Payments record money that
// moved and name their invoice (or the expired checkout session that holds
// late money); a refund or dispute names the original payment.
//
// Provider-run bills are invoices too: an NMI schedule's renewal
// (CollectionOwner InvoiceCollectionNMISchedule) or a Stripe or CCBill bill
// (InvoiceCollectionProvider), with CollectionPSPID when known and Source
// naming the provider bill it records. Such an invoice takes no saved-card
// collection from
// OpenRails; the server refuses pay, confirm, remittance and retries on it.
// The provider's confirmed amount, currency, service dates and terms are
// frozen: catalog edits never reprice them. A renewal, an enrollment and an
// adjustment are distinct bills; a decline then a successful retry is one.
// Replayed or reordered webhooks reuse the accepted bill and payment, and a
// financial identity reused with another amount, currency, customer or invoice
// is refused. NMI and CCBill receipts match the accepted schedule version in
// force; an extra capture is kept as money for review and grants nothing. A
// charge before the first accepted cycle is settled history
// (provider_pre_schedule): a complete invoice that renews and grants nothing.
type Invoice struct {
	ID         InvoiceID  `json:"id"`
	CustomerID CustomerID `json:"customer_id"`
	// CustomerContact is the customer's directory contact on a staff list;
	// null when the directory holds none or could not answer.
	CustomerContact *CustomerContact `json:"customer_contact"`
	// CheckoutSessionID is the checkout session that issued the invoice
	// (origin checkout) or bought the subscription a renewal bills; null on
	// any other.
	CheckoutSessionID *CheckoutSessionID `json:"checkout_session_id"`
	Origin            InvoiceOrigin      `json:"origin"`
	Status            InvoiceStatus      `json:"status"`
	// CollectionOwner is frozen when the bill is accepted. Only engine
	// invoices accept generic pay, confirm and remittance commands.
	CollectionOwner InvoiceCollectionOwner `json:"collection_owner"`
	// CollectionMethod is how the invoice is collected: charge_automatically
	// (charged when due, then retried on the dunning policy, or paid by its
	// provider) or send_invoice (the customer pays it by its due date). It is
	// how the invoice is paid, not its content: an open usage invoice follows
	// its customer's current invoice profile.
	CollectionMethod InvoiceCollectionMethod `json:"collection_method"`
	// CollectionPSPID is the account responsible for collection, when known.
	CollectionPSPID *PSPID `json:"collection_psp_id"`
	// Source is the provider bill the invoice records, null on one OpenRails
	// issued. It never authorizes local collection.
	Source *InvoiceSource `json:"source"`
	// Number is the invoice number, taken when the invoice is finalized (issued
	// open or paid) and kept through every later transition; null on a draft.
	// Each merchant numbers its own invoices from 1, consecutively in the order
	// they were finalized.
	Number             *int64            `json:"number"`
	Currency           catalog.Currency  `json:"currency"`
	Subtotal           catalog.Decimal   `json:"subtotal"`
	DiscountAmount     catalog.Decimal   `json:"discount_amount"`
	ShippingAddress    *ShippingAddress  `json:"shipping_address,omitempty"`
	BillingAddress     *ShippingAddress  `json:"billing_address,omitempty"`
	ShippingOption     *ShippingSnapshot `json:"shipping_option,omitempty"`
	ShippingAmount     catalog.Decimal   `json:"shipping_amount,omitempty"`
	ShippingProvider   ShippingProvider  `json:"shipping_provider,omitempty"`
	TaxAmount          catalog.Decimal   `json:"tax_amount"`
	TaxInclusiveAmount catalog.Decimal   `json:"tax_inclusive_amount"`
	TaxProviderKey     *string           `json:"tax_provider_key,omitempty"`
	TaxBehavior        *TaxBehavior      `json:"tax_behavior,omitempty"`
	TaxValuation       *TaxValuation     `json:"tax_valuation,omitempty"`
	Total              catalog.Decimal   `json:"total"`
	// CreditedAmount is the cumulative applied_to_invoice_amount from credit
	// notes reducing what is due on this invoice without mutating Total.
	CreditedAmount catalog.Decimal `json:"credited_amount"`
	// AmountDue is what remains owed on this invoice (0 when paid or void).
	AmountDue     catalog.Decimal   `json:"amount_due"`
	Discount      *DiscountSnapshot `json:"discount"`
	TaxAddress    *TaxAddress       `json:"tax_address"`
	TaxExempt     TaxExempt         `json:"tax_exempt"`
	CustomerTaxID *TaxID            `json:"customer_tax_id"`
	TaxLines      []TaxLine         `json:"tax_lines"`
	// DueAt is when the invoice is due, if set.
	DueAt *time.Time `json:"due_at"`
	// Memo is an optional merchant memo attached to the invoice.
	Memo *string `json:"memo"`
	// Metadata holds optional merchant key-value pairs on the invoice.
	Metadata map[string]string `json:"metadata,omitempty"`
	Lines    []InvoiceLine     `json:"lines"`
	Payment  PaymentState      `json:"payment"`
	// PaymentOptions are the PSPs that can take this invoice while it is open.
	PaymentOptions []PaymentOption `json:"payment_options"`
	// PayURL is where the customer pays a merchant invoice on the checkout
	// origin, /pay/<invoice>#<secret>; the secret stays in the fragment and is
	// stored hashed. Its creation and a retry under the same key answer it;
	// other reads are null.
	PayURL *string `json:"pay_url"`
	// PayURLExpiresAt is when the pay URL stops working; null without one.
	PayURLExpiresAt *time.Time `json:"pay_url_expires_at"`
	// Embedded: the merchant's page frames the pay URL.
	Embedded bool `json:"embedded"`
	// SuccessURL and CancelURL are where a merchant invoice's pay URL returns
	// and its back link.
	SuccessURL          *string `json:"success_url"`
	CancelURL           *string `json:"cancel_url"`
	SavedPaymentMethods bool    `json:"saved_payment_methods"`
	// Renewal is the subscription period a renewal invoice (origin
	// subscription) bills; null on any other.
	Renewal *InvoiceRenewal `json:"renewal"`
	// Usage is a usage invoice's period, collection and document fields; null
	// on any other.
	Usage *InvoiceUsage `json:"usage"`
	// FinalizedAt is when the invoice left draft and received its immutable
	// number and financial totals; null while draft.
	FinalizedAt *time.Time `json:"finalized_at"`
	CompletedAt *time.Time `json:"completed_at"`
	VoidedAt    *time.Time `json:"voided_at"`
	// UncollectibleAt is when a usage invoice was written off.
	UncollectibleAt *time.Time `json:"uncollectible_at"`
	CreatedAt       time.Time  `json:"created_at"`
}

// InvoiceSource is the provider bill an invoice records: its kind
// (provider_cycle, provider_pre_schedule, provider_unpriced_renewal,
// stripe_invoice, solana_pull, ...) and its key, unique at the invoice's
// CollectionPSPID. What a complete one's payments did not capture was
// settled without cash.
type InvoiceSource struct {
	Kind string `json:"kind"`
	Key  string `json:"key"`
}

// InvoiceRenewal is the period of a subscription a renewal invoice bills. It is
// due when the period starts; open past DueAt, it is overdue.
type InvoiceRenewal struct {
	SubscriptionID SubscriptionID `json:"subscription_id"`
	PeriodStartsAt time.Time      `json:"period_starts_at"`
	PeriodEndsAt   time.Time      `json:"period_ends_at"`
	DueAt          time.Time      `json:"due_at"`
}

// InvoiceUsage is what a usage invoice bills and how it is collected: its
// period, when it is due (a draft's: its period's end), how much of its total
// is paid (the balance its postings drew, funding, payments and remittances)
// and the document fields of the customer's invoice profile when it was
// issued.
type InvoiceUsage struct {
	PeriodStartsAt time.Time       `json:"period_starts_at"`
	PeriodEndsAt   time.Time       `json:"period_ends_at"`
	DueAt          time.Time       `json:"due_at"`
	AmountPaid     catalog.Decimal `json:"amount_paid"`
	AmountDue      catalog.Decimal `json:"amount_due"`
	// CollectionMethod is the invoice's (Invoice.CollectionMethod).
	CollectionMethod InvoiceCollectionMethod `json:"collection_method"`
	// NextCollectionAttemptAt is when the customer's collection card is
	// charged next; null when none is scheduled.
	NextCollectionAttemptAt *time.Time `json:"next_collection_attempt_at"`
	// RetryReason explains why NextCollectionAttemptAt was scheduled at its
	// planned time; omitted when no retry is scheduled.
	RetryReason *DunningRetryReason `json:"retry_reason,omitempty"`
	// ScheduledWindow is a human-readable summary of the local window chosen
	// for NextCollectionAttemptAt (carrying no PII); omitted when none is
	// scheduled.
	ScheduledWindow *string          `json:"scheduled_window,omitempty"`
	PONumber        *string          `json:"po_number"`
	Memo            *string          `json:"memo"`
	Tax             map[string]any   `json:"tax"`
	BillingContacts []InvoiceContact `json:"billing_contacts"`
	// Delinquent: the invoice is overdue and its customer's grace has run out,
	// so their new usage in its currency is refused.
	Delinquent bool `json:"delinquent"`
}

// InvoiceLine is one line of an invoice, and what paying it produced.
type InvoiceLine struct {
	ID InvoiceLineID `json:"id"`
	// PriceID, ProductID and Ownership are what a purchased line sold. A
	// usage line has no product and names its kind in Source (metered:<meter>,
	// usage_session, chargeback); a metered one's PriceID or
	// CustomerPriceOverrideID identifies the rate terms that priced it.
	PriceID                 *PriceID                `json:"price_id"`
	CustomerPriceOverrideID CustomerPriceOverrideID `json:"customer_price_override_id,omitzero"`
	ProductID               *ProductID              `json:"product_id"`
	Source                  *string                 `json:"source"`
	Description             string                  `json:"description"`
	// Quantity is null on a recurring line of a price without seats.
	Quantity           *int               `json:"quantity"`
	UnitAmount         catalog.Decimal    `json:"unit_amount"`
	Amount             catalog.Decimal    `json:"amount"`
	DiscountAmount     catalog.Decimal    `json:"discount_amount"`
	TaxAmount          catalog.Decimal    `json:"tax_amount"`
	TaxInclusiveAmount catalog.Decimal    `json:"tax_inclusive_amount"`
	Ownership          *catalog.Ownership `json:"ownership"`
	// BillingIntervalHours is set on a recurring line, whose subscription
	// renews every interval (for Quantity seats on a per-seat price).
	BillingIntervalHours  *int                `json:"billing_interval_hours"`
	BillingIntervalMonths *int                `json:"billing_interval_months"`
	AccessDurationHours   *int                `json:"access_duration_hours"`
	SubscriptionID        *SubscriptionID     `json:"subscription_id"`
	SubscriptionItemID    *SubscriptionItemID `json:"subscription_item_id,omitempty"`
	EntitlementGrantID    *EntitlementGrantID `json:"entitlement_grant_id"`
	// Usage is what a usage line bills; null on any other line.
	Usage *InvoiceLineUsage `json:"usage"`
}

// InvoiceLineUsage is what a usage invoice's line bills over
// [PeriodStartsAt, PeriodEndsAt): a meter cell's quantity in that pricing
// period under the line's price version (MeterKey, Cell, Quantity in
// micro-units of the meter's unit: 0.25 is 250000), or a usage session over
// that span (UsageSessionID). A metered line is negative where a volume
// tier's price fell below what earlier invoices billed of the period.
type InvoiceLineUsage struct {
	MeterKey       *string          `json:"meter_key"`
	Cell           *string          `json:"cell"`
	Quantity       *catalog.Decimal `json:"quantity"`
	UsageSessionID *UsageSessionID  `json:"usage_session_id"`
	PeriodStartsAt time.Time        `json:"period_starts_at"`
	PeriodEndsAt   time.Time        `json:"period_ends_at"`
}

// InvoiceListParams selects invoices, newest first; every filter is optional.
// PriceID names invoices with a line on that price; SubscriptionID a
// subscription's renewals; Overdue the open invoices past their due date.
// Imported keeps invoices whose source kind starts with import_. A customer's
// own list ignores CustomerID. IDs instead reads 1 to
// MaxBatchItems named invoices in one page; unknown ones are absent.
type InvoiceListParams struct {
	IDs            []InvoiceID    `form:"ids,comma"`
	CustomerID     CustomerID     `form:"customer_id"`
	PriceID        PriceID        `form:"price_id"`
	SubscriptionID SubscriptionID `form:"subscription_id"`
	Status         InvoiceStatus  `form:"status"`
	Origin         InvoiceOrigin  `form:"origin"`
	Imported       bool           `form:"imported"`
	Overdue        bool           `form:"overdue"`
	PageRequest
}
