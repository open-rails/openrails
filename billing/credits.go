package billing

import (
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/catalog"
)

// WalletGrantID names one wallet grant: a grant of prepaid credit.
type WalletGrantID uuid.UUID

// WalletTransactionID names one movement on a customer's balance.
type WalletTransactionID uuid.UUID

const (
	walletGrantIDPrefix       = "wgr_"
	walletTransactionIDPrefix = "txn_"
)

func ParseWalletGrantID(s string) (WalletGrantID, error) {
	u, err := parsePrefixedID("wallet grant", walletGrantIDPrefix, s)
	return WalletGrantID(u), err
}
func (id WalletGrantID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id WalletGrantID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id WalletGrantID) String() string  { return formatPrefixedID(walletGrantIDPrefix, uuid.UUID(id)) }
func (id WalletGrantID) MarshalText() ([]byte, error) {
	return []byte(id.String()), nil
}
func (id *WalletGrantID) UnmarshalText(text []byte) error {
	parsed, err := ParseWalletGrantID(string(text))
	*id = parsed
	return err
}

func ParseWalletTransactionID(s string) (WalletTransactionID, error) {
	u, err := parsePrefixedID("wallet transaction", walletTransactionIDPrefix, s)
	return WalletTransactionID(u), err
}
func (id WalletTransactionID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id WalletTransactionID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id WalletTransactionID) String() string {
	return formatPrefixedID(walletTransactionIDPrefix, uuid.UUID(id))
}
func (id WalletTransactionID) MarshalText() ([]byte, error) {
	return []byte(id.String()), nil
}
func (id *WalletTransactionID) UnmarshalText(text []byte) error {
	parsed, err := ParseWalletTransactionID(string(text))
	*id = parsed
	return err
}

// CreateWalletGrantParams grants a customer prepaid credit. SourceID identifies the
// grant per customer and must be reproducible across retries: an identical
// retry returns the existing grant (Replayed), one whose amount, currency,
// expiry, priority or named funding source differs is
// ErrIdempotencyKeyReused; a retry that names no funding source or priority
// matches the grant's. Source labels where the credit came from; Invoker
// records who granted it (default: the customer), at most 512 bytes.
// Priority orders spending, 0 to 255, lowest first; absent, a staff grant
// takes 1, before paid credit's 2.
type CreateWalletGrantParams struct {
	CustomerID    CustomerID         `json:"customer_id"`
	Currency      catalog.Currency   `json:"currency"`
	Amount        int64              `json:"amount,string"`
	SourceID      string             `json:"source_id"`
	Source        string             `json:"source"`
	FundingSource WalletGrantFunding `json:"funding_source,omitempty"`
	Priority      *int               `json:"priority,omitempty"`
	Invoker       string             `json:"invoker,omitempty"`
	ExpiresAt     *time.Time         `json:"expires_at,omitempty"`
	Description   *string            `json:"description,omitempty"`
}

// WalletGrantFunding is where a staff grant's units came from: given by the
// merchant (grant, the default; promotion) or brought from another system
// (import). Bought grants come from invoices.
type WalletGrantFunding string

const (
	WalletGrantFundingGrant     WalletGrantFunding = "grant"
	WalletGrantFundingPromotion WalletGrantFunding = "promotion"
	WalletGrantFundingImport    WalletGrantFunding = "import"
)

// WalletFundingSource is where a wallet grant's amount came from: bought
// (purchase), given (grant, promotion) or brought from another system
// (import).
type WalletFundingSource string

const (
	WalletFundingPurchase  WalletFundingSource = "purchase"
	WalletFundingGrant     WalletFundingSource = "grant"
	WalletFundingPromotion WalletFundingSource = "promotion"
	WalletFundingImport    WalletFundingSource = "import"
)

// WalletGrantState is where a wallet grant stands. The first that holds
// wins: refunded, when settled refunds or chargebacks took all of it,
// whatever its expiry; voided, once voided; expired, past its expiry; spent,
// when nothing is left (what refunds took is in RefundedAmount); scheduled,
// before it is effective; else active.
type WalletGrantState string

const (
	WalletGrantActive    WalletGrantState = "active"
	WalletGrantScheduled WalletGrantState = "scheduled"
	WalletGrantSpent     WalletGrantState = "spent"
	WalletGrantExpired   WalletGrantState = "expired"
	WalletGrantRefunded  WalletGrantState = "refunded"
	WalletGrantVoided    WalletGrantState = "voided"
)

// WalletGrant is one grant of prepaid credit in a customer's wallet, spent
// in priority order (lowest first), then soonest expiry, then oldest. Amount
// is its face value; RemainingAmount what is left, and the spent, expired
// and refunded amounts what left it. RefundedAmount is what settled refunds
// and chargebacks took. PaidAmount and PaidCurrency are what was paid for
// it: 0 and null for a free grant. Its money follows what was paid, pro rata
// as its face is spent. SourceID is the funding's id: the payment that
// bought it, or the caller's key. Replayed: a create that found the grant
// already made.
type WalletGrant struct {
	ID              WalletGrantID       `json:"id"`
	CustomerID      CustomerID          `json:"customer_id"`
	Currency        catalog.Currency    `json:"currency"`
	Amount          int64               `json:"amount,string"`
	SpentAmount     int64               `json:"spent_amount,string"`
	RemainingAmount int64               `json:"remaining_amount,string"`
	ExpiredAmount   int64               `json:"expired_amount,string"`
	RefundedAmount  int64               `json:"refunded_amount,string"`
	Priority        int                 `json:"priority"`
	State           WalletGrantState    `json:"state"`
	FundingSource   WalletFundingSource `json:"funding_source"`
	PaidAmount      int64               `json:"paid_amount,string"`
	PaidCurrency    *catalog.Currency   `json:"paid_currency"`
	SourceID        *string             `json:"source_id"`
	Description     *string             `json:"description"`
	EffectiveAt     time.Time           `json:"effective_at"`
	ExpiresAt       *time.Time          `json:"expires_at"`
	VoidedAt        *time.Time          `json:"voided_at"`
	CreatedAt       time.Time           `json:"created_at"`
	Replayed        bool                `json:"replayed"`
}

// WalletGrantListParams filters a customer's wallet grants, newest first.
type WalletGrantListParams struct {
	// CustomerID is whose grants to list; required unless IDs is set.
	CustomerID CustomerID       `form:"customer_id"`
	Currency   catalog.Currency `form:"currency"`
	SourceID   string           `form:"source_id"`
	// IDs instead reads 1 to MaxBatchItems named grants in one page, whatever
	// their state; unknown ones are absent.
	IDs []WalletGrantID `form:"ids,comma"`
	PageRequest
}

// CreateWalletGrantBatchParams grants 1 to MaxBatchItems credits, across any
// customers, all or none.
type CreateWalletGrantBatchParams struct {
	Items []CreateWalletGrantParams `json:"items"`
}

// CreateWalletGrantBatchResult is every grant, in request order.
type CreateWalletGrantBatchResult struct {
	Items []WalletGrant `json:"items"`
}

// WalletTransactionType is what a wallet movement did.
type WalletTransactionType string

const (
	WalletTransactionDeposit WalletTransactionType = "deposit"
	// Spend draws a grant: usage, an invoice it paid, or what a usage
	// invoice had due (InvoiceID names it). Positive, it is usage given back.
	WalletTransactionSpend  WalletTransactionType = "spend"
	WalletTransactionExpire WalletTransactionType = "expire"
	// Refund removes live amounts when a refund or chargeback settles.
	WalletTransactionRefund WalletTransactionType = "refund"
)

// WalletTransaction is one change to a customer's wallet. Amount is the
// signed change to its balance and to the grant it names; EndingBalance is
// the wallet's balance after it.
type WalletTransaction struct {
	ID            WalletTransactionID   `json:"id"`
	CustomerID    CustomerID            `json:"customer_id"`
	Currency      catalog.Currency      `json:"currency"`
	Type          WalletTransactionType `json:"type"`
	Amount        int64                 `json:"amount,string"`
	EndingBalance int64                 `json:"ending_balance,string"`
	WalletGrantID WalletGrantID         `json:"wallet_grant_id"`
	Invoker       *string               `json:"invoker"`
	Resource      *string               `json:"resource"`
	Source        string                `json:"source"`
	SourceID      string                `json:"source_id"`
	// InvoiceID is the invoice the movement pays: every draw of a usage
	// posting names its usage invoice, whose lines list the usage and running
	// charges it took, and a payment of what a usage invoice had due names
	// it. Null on other movements.
	InvoiceID *InvoiceID `json:"invoice_id"`
	CreatedAt time.Time  `json:"created_at"`
}

// WalletTransactionListParams selects a customer's movements in one currency,
// newest first. IDs instead reads 1 to MaxBatchItems of the customer's named
// transactions in one page, in any currency; unknown ones are absent.
type WalletTransactionListParams struct {
	Currency catalog.Currency      `form:"currency"`
	IDs      []WalletTransactionID `form:"ids,comma"`
	PageRequest
}

// BillingMode is how a customer pays for spend: from prepaid balance, or
// accrued as owed and invoiced.
type BillingMode string

const (
	BillingModePrepaid BillingMode = "prepaid"
	BillingModeArrears BillingMode = "arrears"
)

// GetWalletParams names the currency of a customer's wallet.
type GetWalletParams struct {
	Currency catalog.Currency `form:"currency"`
}

// Wallet is a customer's wallet in one currency or merchant unit, as of AsOf.
// Balance is what its grants hold; AvailableAmount is Balance less
// PendingAmount and AccruedAmount. No wallet holds a real currency: there
// Balance is 0, AvailableAmount is minus what is pending and accrued, and it
// returns to 0 when a posting moves that usage onto a usage invoice, owed in
// Receivable.
//
// PendingAmount is usage the wallet has not taken yet, at the prices intake
// gave it: it posts at the end of the merchant's accounting day, before a
// usage invoice, and before a grant's expiry, revocation or refund.
// AccruedAmount is what the customer's running charges have accrued and the
// wallet has not taken, and AccrualRatePerHour their rates summed: until
// DepletesAt a page shows AvailableAmount - AccrualRatePerHour x hours since
// AsOf, without reading again. DepletesAt is when the customer's capacity
// (what is available less what it owes, plus its overdraft or credit line)
// reaches zero at that rate, counting each grant's expiry; null with no
// running charge. Receivable is what the customer owes in the currency and
// how it is billed; null in a merchant's unit, which is never owed.
type Wallet struct {
	CustomerID CustomerID       `json:"customer_id"`
	Currency   catalog.Currency `json:"currency"`
	// Unit is the merchant's own unit Currency is, with the name, symbol and
	// scale its amounts show at; null for a currency of OpenRails' registry.
	Unit               *MerchantCurrency `json:"unit"`
	Balance            int64             `json:"balance,string"`
	PendingAmount      int64             `json:"pending_amount,string"`
	AccruedAmount      int64             `json:"accrued_amount,string"`
	AvailableAmount    int64             `json:"available_amount,string"`
	AccrualRatePerHour int64             `json:"accrual_rate_per_hour,string"`
	AsOf               time.Time         `json:"as_of"`
	DepletesAt         *time.Time        `json:"depletes_at"`
	Receivable         *Receivable       `json:"receivable"`
}

// Receivable is what a customer owes in a registry currency: AmountDue is
// what its usage invoices leave due, never negative; BillingMode how its
// spend is paid, from the wallet first or billed in arrears.
type Receivable struct {
	BillingMode BillingMode `json:"billing_mode"`
	AmountDue   int64       `json:"amount_due,string"`
}

// BudgetWindow caps spend at Limit per WindowSeconds, in Currency. A spend
// window is at most 31 days.
type BudgetWindow struct {
	// Key names the window.
	Key string `json:"key"`
	// WindowSeconds is the rolling window, at most 31 days.
	WindowSeconds int64 `json:"window_seconds"`
	// Limit is the spend allowed per window, in Currency's units.
	Limit int64 `json:"limit,string"`
	// Currency is the window's limit's, which a document writes with it
	// ("5 USD").
	Currency catalog.Currency `json:"currency,omitempty"`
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
	Amount int64 `json:"amount,string"`
}

// PlatformCustodian is the custodian a PSP names to store its new cards in
// the deployment's hosted vault, in the merchant's partition.
const PlatformCustodian = "platform"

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
// fields, aliases, anchors, merge keys or tags). Policy references must
// resolve, and removing a policy a customer is bound to is refused.
// Per-customer overrides are CustomerSettings.
//
// Profile holds the public links (support_url, subscribe_url, billing_url,
// terms and privacy) and sender details; notices pick a URL by purpose
// (MerchantProfile.NotificationURL), else support_url. UsageBilling is the billing day of every
// account without its own anchor (a change moves each from its next bill) and
// per-currency credit limits, minimum invoices,
// collection thresholds and delinquency floors; BillingPeriodBoundary and
// ArrearsGraceDays govern when usage arrears are billed and become
// delinquent. BillingPolicy sets what customers may owe, by level;
// TrustTiers raise a customer's tier by what it paid.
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
	// dashboard does to access, on every rail: ProviderRefundRevokeOnFull
	// (default), ProviderRefundRevokeOnAny or ProviderRefundKeep. Refunds made
	// through OpenRails follow their own revoke_access choice.
	ProviderRefundAccess *ProviderRefundAccess `json:"provider_refund_access,omitempty"`
	// FraudWarningRefund decides what an actionable early fraud warning does:
	// FraudWarningRefundCharge (default) or FraudWarningRecord.
	FraudWarningRefund *FraudWarningRefund `json:"fraud_warning_refund,omitempty"`
	// ArrearsGraceDays is how long an unpaid usage invoice may be overdue before the customer is delinquent: 0 to 3650 days.
	ArrearsGraceDays *int `json:"arrears_grace_days,omitempty"`
	// PSPRouting are ordered rules that pick one PSP before a purchase is attempted.
	PSPRouting *[]PSPRoutingRule `json:"psp_routing,omitempty"`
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
	// BillingPolicy sets arrears, collection and failed-usage terms, for
	// every customer and by level; a patch replaces it whole.
	BillingPolicy *BillingPolicy `json:"billing_policy,omitempty"`
	// TrustTiers are the tiers customers graduate to by what they paid, lowest first.
	TrustTiers []TrustTier `json:"trust_tiers,omitempty"`
	// DelegatedInvokerWastedSpendLimits bound the wasted spend a delegated invoker is forgiven per window.
	DelegatedInvokerWastedSpendLimits []BudgetWindow `json:"delegated_invoker_wasted_spend_limits,omitempty"`
	// Currencies are the merchant's own units (MerchantCurrency), at most 32.
	// They join the currency registry for this merchant alone: balances,
	// wallet grants, prices and wallet grants may count them; the
	// money settings refuse them (merchant_unit_unsupported).
	Currencies []MerchantCurrency `json:"currencies,omitempty"`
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

// BillingPolicy is what a customer may owe and how its arrears are
// collected. Its terms apply to every customer, and each of its Levels a
// customer qualifies for overrides the terms it names, in list order, a later
// level winning. A customer's own credit limit (Customers.Update) wins over
// any cap.
type BillingPolicy struct {
	BillingPolicyTerms `yaml:",inline"`
	// Levels are the terms of customers in a trust tier or holding an
	// entitlement, applied in list order.
	Levels []BillingPolicyLevel `json:"levels,omitempty"`
	// PolicyCurrency is the currency of every amount of the policy, its
	// levels' included, which a policy with amounts names (a document writes
	// it with them, "20 USD"). The outstanding cap and collection threshold
	// bind only money in it, in admission and usage billing.
	PolicyCurrency catalog.Currency `json:"policy_currency,omitempty"`
}

// BillingPolicyTerms are a billing policy's terms; one left out defers, to
// an earlier level or the merchant's usage terms.
type BillingPolicyTerms struct {
	// OutstandingCapAmount is the credit line on unpaid arrears of a customer
	// without its own credit limit; what it owes is taken from it, and a
	// request past it is refused with outstanding_cap_reached. Zero allows
	// none.
	OutstandingCapAmount *int64 `json:"outstanding_cap_amount,omitempty,string"`
	// CollectionThresholdAmount invoices arrears once they reach it, before
	// the credit line.
	CollectionThresholdAmount *int64 `json:"collection_threshold_amount,omitempty,string"`
	// DelinquencyGraceDays is how long an unpaid usage invoice may be overdue
	// before the customer is delinquent: 0 to 3650 days.
	DelinquencyGraceDays *int `json:"delinquency_grace_days,omitempty"`
	// DelinquencyAmountFloor is the smallest overdue balance in the policy's
	// currency that makes the customer delinquent.
	DelinquencyAmountFloor *int64 `json:"delinquency_amount_floor,omitempty,string"`
	// BadSpendWindows are the per-customer direct-credential wasted-spend
	// grace windows: at most Limit of host-reported wasted spend is forgiven
	// per window; direct-customer overage is charged. Their lengths nest
	// across the policy's base and levels: each window_seconds divides every
	// longer one, and a key keeps one length.
	// Nil, or a nil list (null on the wire), defers; an empty list ([])
	// names none, so a level can clear the windows of the terms below it.
	BadSpendWindows *[]BudgetWindow `json:"bad_spend_windows,omitempty"`
}

// BillingPolicyLevel is the terms of the customers in its trust tier or
// holding its entitlement, exactly one of them.
type BillingPolicyLevel struct {
	// Tier is the trust tier the level matches, in the request's currency.
	Tier string `json:"tier,omitempty"`
	// Entitlement is the entitlement a matched customer holds.
	Entitlement        string `json:"entitlement,omitempty"`
	BillingPolicyTerms `yaml:",inline"`
}

// TrustTier is a tier a customer graduates to in a currency by meeting its
// requirement there. Tiers are listed lowest first; a requirement never asks
// less than the one below it in its currency, and asks more of one criterion.
// None is the default tier, free.
type TrustTier struct {
	// Name is the tier, as billing policy levels and trust levels name it.
	Name string `json:"name"`
	// Requirements are what the tier asks, at most one per currency; a
	// currency they do not name never reaches the tier.
	Requirements []TrustTierRequirement `json:"requirements"`
}

// TrustTierRequirement is what a trust tier asks in one currency: at least
// one criterion, a zero one asking nothing.
type TrustTierRequirement struct {
	// Currency is the requirement's.
	Currency catalog.Currency `json:"currency"`
	// NetPaidAmount is the least the customer has paid in it, settled payments less refunds and chargebacks, in whole minor units of its native units.
	NetPaidAmount int64 `json:"net_paid_amount,omitempty,string"`
	// DaysSinceFirstPayment is the least time since its first settled payment in it, in 24-hour days.
	DaysSinceFirstPayment int `json:"days_since_first_payment,omitempty"`
}

// DunningPolicy is a merchant's retry schedule for declined renewals. A
// dunning case runs under the policy in force at its first decline; an edit
// applies to the next case. Tiers (default: the built-in schedule) are
// ordered by billing cycle: the first tier whose MaxCycleHours exceeds a
// subscription's cycle applies, and the last tier (MaxCycleHours 0) takes
// every longer cycle. RetryAfterHours are measured from the first decline.
// TransientRetryMinutes (default: the built-in ladder, 5 and 30 minutes; an
// empty list is none) is the quick ladder for processor try-again answers,
// which does not count as dunning failures.
//
// It governs renewals OpenRails collects: engine memberships on Stripe and
// NMI, Solana pulls and NMI schedules; provider-owned Stripe and CCBill
// subscriptions use the provider's dunning. Usage invoices retry on its tiers
// too, under the policy in force at each decline. The built-in tiers end inside one
// cycle: under 4 days no retry; 4 to 27 days +1 and +2 days; 28 days and
// longer +2, +4, +6 and +9 days, the fifth failure terminal. A failure older
// than its last offset plus min(24h, cycle/2) is never charged: it parks
// unverified with access kept. An unknown cycle gets no schedule
// (life.cadence.unknown). Per tier, scheduled, transient and customer retries
// total at most 15 (Visa's 30-day limit), and the attempts inside any 24
// hours at most 10 (Mastercard's); a policy past either is invalid_param.
//
// Soft declines and processor errors retry on schedule. Bad card data and
// codes the networks forbid retrying wait for a new card (awaiting_method,
// one payment_method_update_required notice), as do Stripe advice
// do_not_try_again or confirm_card_data, Mastercard advice 01, 03 or 21, and
// issuer codes 04, 07, 12, 14, 15, 41, 43, 46, 54, 57, R0, R1, R3. Stolen,
// fraud and stop-recurring codes are terminal at once. Terminal failure
// cancels, revokes access and queues the provider delete; with the kill
// switch off it leaves the membership past_due. On an NMI schedule NMI's
// decline is the first failure, and under a 96-hour cycle NMI's next charge
// is the retry.
//
// A renewal is an invoice (origin subscription) per period. After each paid
// period the member keeps access for min(24h, max(2h, period/10)) while the
// hourly due pass admits it; a renewal held because collection is stopped
// raises life.renewal.held. An NMI schedule with no attempt 24 hours after its
// period is read from NMI (life.rebill.missed); OpenRails charges the period
// itself only when NMI holds no transaction and moved on (provider_skipped).
type DunningPolicy struct {
	// Tiers are the retry schedules by billing cycle length.
	Tiers []DunningTier `json:"tiers"`
	// TransientRetryMinutes are the quick retries after a transient decline, in minutes.
	TransientRetryMinutes *[]int `json:"transient_retry_minutes,omitempty"`
	// CustomerRetries is how many declined attempts of the customer's own
	// (retry-now, or paying the renewal invoice) one renewal takes on one card
	// before only another card is charged. Nil is 3; 0 refuses any retry of a
	// card the renewal declined; at most 9. A policy whose scheduled,
	// transient and customer retries together could pass the card networks'
	// reattempt limits is refused.
	CustomerRetries *int `json:"customer_retries,omitempty"`
	// AccessDuringDunning is DunningAccessKeep (default: members keep access
	// until a confirmed outcome ends it) or DunningAccessSuspend (access ends
	// with the paid period while a declined renewal is retried).
	AccessDuringDunning DunningAccess `json:"access_during_dunning,omitempty"`
	// AccessWhileRenewalHeld is DunningAccessKeep (default: a renewal with no
	// outcome because collection is stopped keeps access until it is
	// attempted) or DunningAccessSuspend (access ends at the renewal
	// allowance, min(24h, max(2h, period/10)) past the paid period, while
	// nothing is sent). Suspend applies only to a subscription OpenRails
	// charges; one its provider bills keeps access until the provider's
	// answer is read. An NMI charge sent but unresolved keeps access
	// under either policy; proven nonexecution restores this held-renewal rule.
	AccessWhileRenewalHeld DunningAccess `json:"access_while_renewal_held,omitempty"`
}

// DunningAccess is whether access holds while a renewal is unpaid.
type DunningAccess string

const (
	DunningAccessKeep    DunningAccess = "keep"
	DunningAccessSuspend DunningAccess = "suspend"
)

// DunningTier is the retry schedule for cycles shorter than MaxCycleHours.
type DunningTier struct {
	// MaxCycleHours bounds the cycles this tier schedules; 0 is every longer one.
	MaxCycleHours int `json:"max_cycle_hours,omitempty"`
	// RetryAfterHours are the retries after a declined renewal, in hours from the first attempt.
	RetryAfterHours []int `json:"retry_after_hours,omitempty"`
}
