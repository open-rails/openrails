package billing

import (
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/catalog"
)

// CreditGrantID names one credit grant: a grant of prepaid credit.
type CreditGrantID uuid.UUID

// CreditTransactionID names one movement on a customer's credit balance.
type CreditTransactionID uuid.UUID

const (
	creditGrantIDPrefix       = "wgr_"
	creditTransactionIDPrefix = "txn_"
)

func ParseCreditGrantID(s string) (CreditGrantID, error) {
	u, err := parsePrefixedID("credit grant", creditGrantIDPrefix, s)
	return CreditGrantID(u), err
}
func (id CreditGrantID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id CreditGrantID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id CreditGrantID) String() string  { return formatPrefixedID(creditGrantIDPrefix, uuid.UUID(id)) }
func (id CreditGrantID) MarshalText() ([]byte, error) {
	return []byte(id.String()), nil
}
func (id *CreditGrantID) UnmarshalText(text []byte) error {
	parsed, err := ParseCreditGrantID(string(text))
	*id = parsed
	return err
}

func ParseCreditTransactionID(s string) (CreditTransactionID, error) {
	u, err := parsePrefixedID("credit transaction", creditTransactionIDPrefix, s)
	return CreditTransactionID(u), err
}
func (id CreditTransactionID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id CreditTransactionID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id CreditTransactionID) String() string {
	return formatPrefixedID(creditTransactionIDPrefix, uuid.UUID(id))
}
func (id CreditTransactionID) MarshalText() ([]byte, error) {
	return []byte(id.String()), nil
}
func (id *CreditTransactionID) UnmarshalText(text []byte) error {
	parsed, err := ParseCreditTransactionID(string(text))
	*id = parsed
	return err
}

// CreateCreditGrantParams grants a customer prepaid credit, in a registry
// currency or a merchant's pricing unit. SourceID identifies the grant per customer
// and must be reproducible across retries: an identical retry returns the
// existing grant (Replayed), one whose amount, currency, expiry, priority,
// applicability scope or named funding source differs is ErrIdempotencyKeyReused;
// a retry that names no funding source or priority matches the grant's. Source
// labels where the credit came from; Invoker records who granted it (default:
// the customer), at most 512 bytes. Priority orders spending, 0 to 255, lowest
// first; absent, a staff grant takes 1, before paid credit's 2.
// ApplicableProductIDs, ApplicableMeterKeys and ApplicableOrigins optionally
// restrict what the grant may pay (each empty or nil is unrestricted on that
// axis; scoped grants burn before unrestricted credit within the same priority).
type CreateCreditGrantParams struct {
	CustomerID           CustomerID         `json:"customer_id"`
	Currency             catalog.Currency   `json:"currency"`
	Amount               catalog.Decimal    `json:"amount"`
	SourceID             string             `json:"source_id"`
	Source               string             `json:"source"`
	FundingSource        CreditGrantFunding `json:"funding_source,omitempty"`
	Priority             *int               `json:"priority,omitempty"`
	Invoker              string             `json:"invoker,omitempty"`
	ExpiresAt            *time.Time         `json:"expires_at,omitempty"`
	Description          *string            `json:"description,omitempty"`
	ApplicableProductIDs []ProductID        `json:"applicable_product_ids,omitempty"`
	ApplicableMeterKeys  []string           `json:"applicable_meter_keys,omitempty"`
	ApplicableOrigins    []InvoiceOrigin    `json:"applicable_origins,omitempty"`
}

// CreditGrantFunding is where a staff grant's units came from: given by the
// merchant (grant, the default; promotion) or brought from another system
// (import). Bought grants come from invoices.
type CreditGrantFunding string

const (
	CreditGrantFundingGrant     CreditGrantFunding = "grant"
	CreditGrantFundingPromotion CreditGrantFunding = "promotion"
	CreditGrantFundingImport    CreditGrantFunding = "import"
)

// CreditFundingSource is where a credit grant's amount came from: bought
// (purchase, or recurring for a recurring price's cycle), given (grant,
// promotion) or brought from another system (import).
type CreditFundingSource string

const (
	CreditFundingPurchase  CreditFundingSource = "purchase"
	CreditFundingRecurring CreditFundingSource = "recurring"
	CreditFundingGrant     CreditFundingSource = "grant"
	CreditFundingPromotion CreditFundingSource = "promotion"
	CreditFundingImport    CreditFundingSource = "import"
)

// CreditGrantStatus is where a credit grant stands. The first that holds
// wins: refunded, when settled refunds or chargebacks took all of it,
// whatever its expiry; voided, once voided; expired, past its expiry; spent,
// when nothing is left (what refunds took is in RefundedAmount); scheduled,
// before it is effective; else active.
type CreditGrantStatus string

const (
	CreditGrantActive    CreditGrantStatus = "active"
	CreditGrantScheduled CreditGrantStatus = "scheduled"
	CreditGrantSpent     CreditGrantStatus = "spent"
	CreditGrantExpired   CreditGrantStatus = "expired"
	CreditGrantRefunded  CreditGrantStatus = "refunded"
	CreditGrantVoided    CreditGrantStatus = "voided"
)

// CreditGrant is one grant of prepaid credit in a customer's credit balance, spent
// in priority order (lowest first), then scoped grants before unrestricted ones,
// then soonest expiry, then oldest. Amount
// is its face value; RemainingAmount what is left, and the spent, expired
// and refunded amounts what left it. RefundedAmount is what settled refunds
// and chargebacks took. PaidAmount and PaidCurrency are what was paid for
// it: 0 and null for a free grant. Its money follows what was paid, pro rata
// as its face is spent. SourceID is the funding's id: the payment that
// bought it, or the caller's key. ApplicableProductIDs, ApplicableMeterKeys
// and ApplicableOrigins are its optional applicability scopes (null when
// unrestricted on that axis). Replayed: a create that found the grant
// already made.
type CreditGrant struct {
	ID                   CreditGrantID       `json:"id"`
	CustomerID           CustomerID          `json:"customer_id"`
	Currency             catalog.Currency    `json:"currency"`
	Amount               catalog.Decimal     `json:"amount"`
	SpentAmount          catalog.Decimal     `json:"spent_amount"`
	RemainingAmount      catalog.Decimal     `json:"remaining_amount"`
	ExpiredAmount        catalog.Decimal     `json:"expired_amount"`
	RefundedAmount       catalog.Decimal     `json:"refunded_amount"`
	Priority             int                 `json:"priority"`
	Status               CreditGrantStatus   `json:"status"`
	FundingSource        CreditFundingSource `json:"funding_source"`
	PaidAmount           catalog.Decimal     `json:"paid_amount"`
	PaidCurrency         *catalog.Currency   `json:"paid_currency"`
	SourceID             *string             `json:"source_id"`
	Description          *string             `json:"description"`
	ApplicableProductIDs []ProductID         `json:"applicable_product_ids"`
	ApplicableMeterKeys  []string            `json:"applicable_meter_keys"`
	ApplicableOrigins    []InvoiceOrigin     `json:"applicable_origins"`
	EffectiveAt          time.Time           `json:"effective_at"`
	ExpiresAt            *time.Time          `json:"expires_at"`
	VoidedAt             *time.Time          `json:"voided_at"`
	CreatedAt            time.Time           `json:"created_at"`
	Replayed             bool                `json:"replayed"`
}

// CreditGrantListParams filters a customer's credit grants, newest first.
type CreditGrantListParams struct {
	// CustomerID is whose grants to list; required unless IDs is set.
	CustomerID CustomerID       `form:"customer_id"`
	Currency   catalog.Currency `form:"currency"`
	SourceID   string           `form:"source_id"`
	// IDs instead reads 1 to MaxBatchItems named grants in one page, whatever
	// their state; unknown ones are absent.
	IDs []CreditGrantID `form:"ids,comma"`
	PageRequest
}

// CreateCreditGrantBatchParams grants 1 to MaxBatchItems credits, across any
// customers, all or none.
type CreateCreditGrantBatchParams struct {
	Items []CreateCreditGrantParams `json:"items"`
}

// CreateCreditGrantBatchResult is every grant, in request order.
type CreateCreditGrantBatchResult struct {
	Items []CreditGrant `json:"items"`
}

// CreditTransactionType is what a credit balance movement did.
type CreditTransactionType string

const (
	CreditTransactionDeposit CreditTransactionType = "deposit"
	// Spend draws a grant: usage, an invoice it paid, or what a usage
	// invoice had due (InvoiceID names it). Positive, it is usage given back.
	CreditTransactionSpend  CreditTransactionType = "spend"
	CreditTransactionExpire CreditTransactionType = "expire"
	// Refund withdraws from a grant when a refund or chargeback of the
	// purchase that bought it settles.
	CreditTransactionRefund CreditTransactionType = "refund"
	// Rollover moves unused prepaid commit balance into a successor rollover
	// grant at tranche expiry without recognizing breakage revenue.
	CreditTransactionRollover CreditTransactionType = "rollover"
)

// CreditTransaction is one change to a customer's credit balance. Amount is the
// signed change to its balance and to the grant it names; EndingBalance is
// the balance after it.
type CreditTransaction struct {
	ID            CreditTransactionID   `json:"id"`
	CustomerID    CustomerID            `json:"customer_id"`
	Currency      catalog.Currency      `json:"currency"`
	Type          CreditTransactionType `json:"type"`
	Amount        catalog.Decimal       `json:"amount"`
	EndingBalance catalog.Decimal       `json:"ending_balance"`
	CreditGrantID CreditGrantID         `json:"credit_grant_id"`
	Invoker       *string               `json:"invoker"`
	Resource      *string               `json:"resource"`
	Source        string                `json:"source"`
	SourceID      string                `json:"source_id"`
	// InvoiceID is the invoice the movement pays: every draw of a usage
	// posting names its usage invoice, whose lines list the usage and usage
	// sessions it took, and a payment of what a usage invoice had due names
	// it. Null on other movements.
	InvoiceID *InvoiceID `json:"invoice_id"`
	CreatedAt time.Time  `json:"created_at"`
}

// CreditTransactionListParams selects a customer's movements in one currency,
// newest first. IDs instead reads 1 to MaxBatchItems of the customer's named
// transactions in one page, in any currency; unknown ones are absent.
type CreditTransactionListParams struct {
	Currency catalog.Currency      `form:"currency"`
	IDs      []CreditTransactionID `form:"ids,comma"`
	PageRequest
}

// BillingMode is how a customer pays for spend: from prepaid balance, or
// accrued as owed and invoiced.
type BillingMode string

const (
	BillingModePrepaid BillingMode = "prepaid"
	BillingModeArrears BillingMode = "arrears"
)

// GetCreditBalanceParams names the currency of a customer's credit balance.
type GetCreditBalanceParams struct {
	Currency catalog.Currency `form:"currency"`
}

// CreditBalance is a customer's credit in one currency or merchant pricing unit, as of
// AsOf: a closed-loop offset against the merchant's own invoices, never
// withdrawn as cash or transferred. Balance is what its grants hold;
// OverdraftAmount what a unit's usage took beyond them, which its next
// grants settle (0 in a currency, whose excess is owed); AvailableAmount is
// Balance less OverdraftAmount, PendingAmount and AccruedAmount, negative
// where usage has gone beyond the credit: in a currency owed, in Receivable,
// once a posting bills it.
//
// PendingAmount is usage the balance has not taken yet, at the prices intake
// gave it: it posts at the end of the merchant's accounting day, before a
// usage invoice, and before a grant's expiry, revocation or refund.
// AccruedAmount is what the customer's usage sessions have accrued and the
// balance has not taken, and AccrualRatePerHour their rates summed: until
// DepletesAt a page shows AvailableAmount - AccrualRatePerHour x hours since
// AsOf, without reading again. DepletesAt is when the customer's capacity
// (what is available less what it owes, plus its overdraft or credit line)
// reaches zero at that rate, counting each grant's expiry; null with no
// usage session. Receivable is what the customer owes in the currency and
// how it is billed; null in a merchant's pricing unit, which is never owed.
type CreditBalance struct {
	CustomerID CustomerID       `json:"customer_id"`
	Currency   catalog.Currency `json:"currency"`
	// Unit is the merchant's own pricing unit Currency is, with the name, symbol and
	// scale its amounts show at; null for a currency of OpenRails' registry.
	Unit               *PricingUnit    `json:"unit"`
	Balance            catalog.Decimal `json:"balance"`
	OverdraftAmount    catalog.Decimal `json:"overdraft_amount"`
	PendingAmount      catalog.Decimal `json:"pending_amount"`
	AccruedAmount      catalog.Decimal `json:"accrued_amount"`
	AvailableAmount    catalog.Decimal `json:"available_amount"`
	AccrualRatePerHour catalog.Decimal `json:"accrual_rate_per_hour"`
	AsOf               time.Time       `json:"as_of"`
	DepletesAt         *time.Time      `json:"depletes_at"`
	Receivable         *Receivable     `json:"receivable"`
}

// Receivable is what a customer owes in a registry currency: AmountDue is
// what its usage invoices leave due, never negative; BillingMode how its
// spend is paid, from the wallet first or billed in arrears.
type Receivable struct {
	BillingMode BillingMode     `json:"billing_mode"`
	AmountDue   catalog.Decimal `json:"amount_due"`
}

// MerchantProfile is the merchant's public and communication metadata; its
// name is the merchant's display_name.
type MerchantProfile struct {
	// LogoURL is the merchant's logo, an https URL.
	LogoURL string `json:"logo_url,omitempty"`
	// FromEmail is the mailbox the merchant's billing mail is sent from.
	FromEmail string `json:"from_email,omitempty"`
	// SupportURL is where customers get help.
	SupportURL string `json:"support_url,omitempty"`
	// SubscribeURL is where new customers, and those whose access ended,
	// buy a subscription.
	SubscribeURL string `json:"subscribe_url,omitempty"`
	// BillingURL is where customers manage and cancel their subscriptions
	// and payment agreements.
	BillingURL string `json:"billing_url,omitempty"`
	// TermsURL is the merchant's terms of service.
	TermsURL string `json:"terms_url,omitempty"`
	// PrivacyURL is the merchant's privacy policy.
	PrivacyURL string `json:"privacy_url,omitempty"`
	// StatementDescriptor is the name card charges carry on statements, shown
	// under the pay button.
	StatementDescriptor string `json:"statement_descriptor,omitempty"`
}

// NotificationURL is the link a message about a notification event of kind
// gives the customer: access ended (subscription_ended) links to SubscribeURL;
// failed or due payments, payment method updates, receipts and confirmations
// link to BillingURL. Either falls back to SupportURL.
func (p MerchantProfile) NotificationURL(kind string) string {
	link := p.BillingURL
	if kind == "subscription_ended" {
		link = p.SubscribeURL
	}
	if link == "" {
		return p.SupportURL
	}
	return link
}

// MerchantCheckoutSettings are the merchant's checkout settings.
type MerchantCheckoutSettings struct {
	// EmbedOrigins are the origins that may frame the merchant's embedded
	// pay URLs: exact https origins (http on loopback), at most 10, no
	// wildcards.
	EmbedOrigins []string `json:"embed_origins,omitempty"`
	// BillingFields are the billing details a new card's form asks for and
	// OpenRails requires; absent, country always and the postal code in the
	// US.
	BillingFields *BillingFieldSettings `json:"billing_fields,omitempty"`
	// Fallbacks keeps a backup PSP out of payment_options until the PSPs it
	// stands in for are not offered or have failed AfterFailures times
	// combined on the payable. Keyed by fallback PSP key (e.g. "ccbill").
	Fallbacks map[string]CheckoutFallback `json:"fallbacks,omitempty"`
}

// CheckoutFallback keeps a backup PSP out of payment_options while any PSP in
// For is offered and their combined failed attempts on the payable are below
// AfterFailures.
type CheckoutFallback struct {
	// For names the primary PSP keys this fallback stands in for (e.g. ["nmi-primary"]).
	For []string `json:"for"`
	// AfterFailures is the combined failed attempts on the payable through For
	// that reveal this fallback (1 to 100).
	AfterFailures int `json:"after_failures"`
}

// BalanceNoticeSettings are a merchant's default alert lines: a customer's
// own line (LowBalanceLine, AmountDueLine) overrides one. A wallet is low
// once what the customer may spend is at or under its currency's low amount;
// a receivable is high once what the customer owes is at or over its
// currency's due amount (receivable.high). A currency not listed has no line,
// and 0 turns it off. balance.depleted cannot be turned off.
type BalanceNoticeSettings struct {
	// LowAmounts are low-balance lines per currency; none for a currency not listed.
	LowAmounts []BalanceNoticeAmount `json:"low_amounts,omitempty"`
	// DueAmounts are amount-due lines per registry currency; none for a
	// currency not listed.
	DueAmounts []BalanceNoticeAmount `json:"due_amounts,omitempty"`
}

// BalanceNoticeAmount is an amount line in one currency.
type BalanceNoticeAmount struct {
	// Currency is the balance's currency.
	Currency catalog.Currency `json:"currency"`
	// Amount is the line, in the currency's units; 0 turns it off.
	Amount catalog.Decimal `json:"amount"`
}

// PlatformCardVault is the card vault a PSP names to store its new cards in
// the deployment's hosted vault, in the merchant's partition.
const PlatformCardVault = "platform"

// MerchantSettings is the policy part of a merchant's configuration, beside
// its display name, PSPs and custodians. Merchant
// configuration lives in a file (Config.Merchants or the standalone manifest,
// read at startup, settings flat on the merchant) or, with a Vault KV mount,
// in Vault, where UpdateMerchantConfiguration edits it; never in PostgreSQL.
// An edit merges the fields it names: an omitted field keeps its value and a
// declared list replaces the stored one. expected_revision refuses an edit
// made since (409 revision_mismatch); the whole document is validated first,
// a refusal changes nothing, and every replica reloads on commit. YAML and
// JSON share one strict contract of at most 1 MiB (no unknown or duplicate
// fields, aliases, anchors, merge keys or tags). Per-customer overrides are
// CustomerSettings.
//
// Profile holds the public links (support_url, subscribe_url, billing_url,
// terms and privacy) and sender details; notices pick a URL by purpose
// (MerchantProfile.NotificationURL), else support_url. UsageBilling is the billing day of every
// account without its own anchor (a change moves each from its next bill) and
// each currency's credit limit, minimum invoice, collection threshold,
// delinquency grace and floor; BillingPeriodBoundary governs how usage
// periods are cut. Limits are the abuse limits every customer is held to.
// RepriceNoticeWindowDays is the notice before a price migration takes
// effect. PSPRouting chooses the PSP for a new charge.
type MerchantSettings struct {
	// UsageBilling is automatic usage billing on credit, per currency.
	UsageBilling *UsageBillingSettings `json:"usage_billing,omitempty"`
	// Profile is what customers see of the merchant: its links, mailbox, logo and statement name.
	Profile *MerchantProfile `json:"profile,omitempty"`
	// BillingPeriodBoundary cuts usage statement periods: fixed_interval (default), calendar_month or anniversary.
	BillingPeriodBoundary string `json:"billing_period_boundary,omitempty"`
	// RepriceNoticeWindowDays is how long after its creation a price migration that raises a price moves no one, unless short notice is acknowledged (default 30): 0 to 3650 days.
	RepriceNoticeWindowDays *int `json:"reprice_notice_window_days,omitempty"`
	// ProviderRefundAccess decides what a refund made in the provider's own
	// dashboard does to access on every rail. The default waits for the
	// entire period to be refunded. Explicit policies act on the provider
	// payment. Refunds made through OpenRails follow KeepAccess.
	ProviderRefundAccess *ProviderRefundAccess `json:"provider_refund_access,omitempty"`
	// FraudWarningRefund decides what an actionable early fraud warning does:
	// FraudWarningRefundCharge (default) or FraudWarningRecord.
	FraudWarningRefund *FraudWarningRefund `json:"fraud_warning_refund,omitempty"`
	// PSPRouting are ordered rules that pick one PSP before a purchase is attempted.
	PSPRouting *[]PSPRoutingRule `json:"psp_routing,omitempty"`
	// PaymentFailover configures multi-PSP cascading failover and per-PSP
	// circuit breaking for neutral-vaulted cards.
	PaymentFailover *PaymentFailoverSettings `json:"payment_failover,omitempty" yaml:"payment_failover,omitempty"`
	// DunningPolicy replaces the built-in dunning schedule. Nil keeps the
	// stored policy; the built-in one applies until a merchant declares one.
	DunningPolicy *DunningPolicy `json:"dunning_policy,omitempty"`
	// ResumedAttemptsPerDay caps the attempts the merchant's resumed dunning
	// cases (renewals missed while OpenRails was not collecting) make together
	// each UTC day: nil is 50, 0 holds them. On-time renewals and their
	// retries are never counted.
	ResumedAttemptsPerDay *int `json:"resumed_attempts_per_day,omitempty"`
	// Checkout is the checkout's settings (embed origins, billing fields); a
	// patch replaces it whole.
	Checkout *MerchantCheckoutSettings `json:"checkout,omitempty"`
	// BalanceNotices are the default low-balance lines of the merchant's
	// customers; a patch replaces it whole.
	BalanceNotices *BalanceNoticeSettings `json:"balance_notices,omitempty"`
	// Accounting is how the merchant's books are dated; a patch replaces it
	// whole.
	Accounting *AccountingSettings `json:"accounting,omitempty"`
	// Tax configures tax calculation (none or external TaxCalculator); a patch
	// replaces it whole.
	Tax *TaxSettings `json:"tax,omitempty"`
	// Shipping configures shipping cost and delivery-time calculation (none,
	// manual shipping_rates, or external ShippingCalculator / webhook); a patch
	// replaces it whole.
	Shipping *ShippingSettings `json:"shipping,omitempty"`
	// CustomerAccountMode controls whether customers are isolated to this
	// merchant ("isolated", the default) or may opt into deployment-global
	// network profiles ("shared", requires deployment network.enabled: true).
	CustomerAccountMode CustomerAccountMode `json:"customer_account_mode,omitempty" yaml:"customer_account_mode,omitempty"`
	// PricingUnits are the merchant's own units (PricingUnit), at most 32.
	// They join the currency registry for this merchant alone: credit balances,
	// credit grants and prices may count them; receivables and the money
	// settings refuse them (merchant_unit_unsupported).
	PricingUnits []PricingUnit `json:"pricing_units,omitempty"`
	// Limits are the abuse limits every customer is held to, by key; a
	// patch replaces them whole.
	Limits map[string]Limit `json:"limits,omitempty"`
}

// AccountingSettings date a merchant's books.
type AccountingSettings struct {
	// Timezone is the IANA zone (Europe/Berlin) whose days and months the
	// metrics, MRR reports and usage history group in, and where usage posts
	// at the end of each day; empty is UTC. Rollups and usage history are
	// kept in UTC quarter hours, so a change regroups every day and month,
	// past ones too. Posted books keep their effective instants and never
	// change.
	Timezone string `json:"timezone,omitempty"`
	// Basis is which view of revenue leads the overview's Revenue charts:
	// accrual (recognised revenue, the default) or cash (cash collected). Both
	// are read from the same postings; nothing is kept per basis.
	Basis AccountingBasis `json:"basis,omitempty"`
}

// AccountingBasis is a view of revenue: accrual (as the books recognise it)
// or cash (as it is collected).
type AccountingBasis string

const (
	AccountingAccrual AccountingBasis = "accrual"
	AccountingCash    AccountingBasis = "cash"
)
