package billing

import (
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/catalog"
)

// CreditGrantID names one credit grant: a lot of prepaid credit.
type CreditGrantID uuid.UUID

// BalanceTransactionID names one movement on a customer's balance.
type BalanceTransactionID uuid.UUID

const (
	creditGrantIDPrefix        = "cgr_"
	balanceTransactionIDPrefix = "txn_"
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

func ParseBalanceTransactionID(s string) (BalanceTransactionID, error) {
	u, err := parsePrefixedID("balance transaction", balanceTransactionIDPrefix, s)
	return BalanceTransactionID(u), err
}
func (id BalanceTransactionID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id BalanceTransactionID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id BalanceTransactionID) String() string {
	return formatPrefixedID(balanceTransactionIDPrefix, uuid.UUID(id))
}
func (id BalanceTransactionID) MarshalText() ([]byte, error) {
	return []byte(id.String()), nil
}
func (id *BalanceTransactionID) UnmarshalText(text []byte) error {
	parsed, err := ParseBalanceTransactionID(string(text))
	*id = parsed
	return err
}

// CreateCreditGrantParams grants a customer prepaid credit. SourceID identifies the
// grant per customer and must be reproducible across retries: an identical
// retry returns the existing grant (Replayed), one whose amount, currency,
// expiry or named funding source differs is ErrIdempotencyKeyReused; a retry
// that names no funding source matches the grant's. Source labels
// where the credit came from; Invoker records who granted it (default: the
// customer), at most 512 bytes.
type CreateCreditGrantParams struct {
	CustomerID    CustomerID         `json:"customer_id"`
	Currency      catalog.Currency   `json:"currency"`
	Amount        int64              `json:"amount,string"`
	SourceID      string             `json:"source_id"`
	Source        string             `json:"source"`
	FundingSource CreditGrantFunding `json:"funding_source,omitempty"`
	Invoker       string             `json:"invoker,omitempty"`
	ExpiresAt     *time.Time         `json:"expires_at,omitempty"`
	Description   *string            `json:"description,omitempty"`
}

// CreditGrantFunding is where a granted lot's units came from: given by the
// merchant (grant, the default; promotion) or brought from another system
// (import). Bought lots come from invoices.
type CreditGrantFunding string

const (
	CreditGrantFundingGrant     CreditGrantFunding = "grant"
	CreditGrantFundingPromotion CreditGrantFunding = "promotion"
	CreditGrantFundingImport    CreditGrantFunding = "import"
)

// CreditFundingSource is where a credit grant's units came from: bought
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

// CreditGrantState is where a credit grant stands. The first that holds
// wins: revoked; pending, when none of its units has posted; refund_pending,
// while pending refunds of its payment hold units off its balance (RefundingAmount);
// refunded, when settled refunds or chargebacks took all of it, whatever its expiry;
// expired, past its expiry; spent, when nothing is left (what refunds took is
// in RefundedAmount); scheduled, before it starts; else active.
type CreditGrantState string

const (
	CreditGrantActive        CreditGrantState = "active"
	CreditGrantScheduled     CreditGrantState = "scheduled"
	CreditGrantPending       CreditGrantState = "pending"
	CreditGrantRefundPending CreditGrantState = "refund_pending"
	CreditGrantSpent         CreditGrantState = "spent"
	CreditGrantExpired       CreditGrantState = "expired"
	CreditGrantRevoked       CreditGrantState = "revoked"
	CreditGrantRefunded      CreditGrantState = "refunded"
)

// CreditGrant is one lot of prepaid credit on a customer's balance, spent
// soonest expiry first. Amount is what it delivered; RemainingAmount what is
// left, and the spent, expired, revoked and refunded amounts what left it.
// RefundedAmount is what settled refunds and chargebacks took; RefundingAmount
// what pending refunds hold off the balance until they settle (back on the lot
// if refused).
// PaidAmount and PaidCurrency are what was paid for it, null for a gift.
// SourceID is the funding's id: the payment that bought it, or the caller's
// key. Replayed: a create that found the grant already made.
type CreditGrant struct {
	ID              CreditGrantID       `json:"id"`
	CustomerID      CustomerID          `json:"customer_id"`
	Currency        catalog.Currency    `json:"currency"`
	Amount          int64               `json:"amount,string"`
	SpentAmount     int64               `json:"spent_amount,string"`
	RemainingAmount int64               `json:"remaining_amount,string"`
	RevokedAmount   int64               `json:"revoked_amount,string"`
	ExpiredAmount   int64               `json:"expired_amount,string"`
	RefundedAmount  int64               `json:"refunded_amount,string"`
	RefundingAmount int64               `json:"refunding_amount,string"`
	State           CreditGrantState    `json:"state"`
	FundingSource   CreditFundingSource `json:"funding_source"`
	PaidAmount      *int64              `json:"paid_amount,string"`
	PaidCurrency    *catalog.Currency   `json:"paid_currency"`
	SourceID        *string             `json:"source_id"`
	Description     *string             `json:"description"`
	StartsAt        time.Time           `json:"starts_at"`
	ExpiresAt       *time.Time          `json:"expires_at"`
	CreatedAt       time.Time           `json:"created_at"`
	RevokedAt       *time.Time          `json:"revoked_at"`
	RevokeReason    *string             `json:"revoke_reason"`
	Replayed        bool                `json:"replayed"`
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

// RevokeCreditGrantParams revokes a grant's unspent remainder. Revoking a
// revoked grant returns it (Replayed).
type RevokeCreditGrantParams struct {
	Reason string `json:"reason"`
}

// ReinstateCreditGrantParams reverses a grant's revocation: the units it
// froze return to the balance. Reinstating a live grant returns it
// (Replayed), as does a retry under the same idempotency key; a lapsed grant
// is not reinstated (credit_grant_unavailable).
type ReinstateCreditGrantParams struct {
	Reason string `json:"reason"`
}

// BalanceTransactionType is what a balance movement did.
type BalanceTransactionType string

const (
	BalanceTransactionDeposit   BalanceTransactionType = "deposit"
	BalanceTransactionSpend     BalanceTransactionType = "spend"
	BalanceTransactionExpire    BalanceTransactionType = "expire"
	BalanceTransactionRevoke    BalanceTransactionType = "revoke"
	BalanceTransactionReinstate BalanceTransactionType = "reinstate"
	// Refund takes units off the balance for a refund or chargeback of the
	// payment that bought their lot: refund_pending until a refund settles,
	// refund_failed if the provider refused it. RefundReversed gives units
	// back (a refused refund, a refund that settled for less, a won dispute).
	BalanceTransactionRefund         BalanceTransactionType = "refund"
	BalanceTransactionRefundPending  BalanceTransactionType = "refund_pending"
	BalanceTransactionRefundFailed   BalanceTransactionType = "refund_failed"
	BalanceTransactionRefundReversed BalanceTransactionType = "refund_reversed"
	// The owed_ types move what the customer owes in arrears.
	BalanceTransactionOwedAccrual  BalanceTransactionType = "owed_accrual"
	BalanceTransactionOwedPayment  BalanceTransactionType = "owed_payment"
	BalanceTransactionOwedWriteoff BalanceTransactionType = "owed_writeoff"
	// BalanceTransactionOwedRepayment pays debt from newly funded credit; Amount is the
	// (negative) change to both the balance and what is owed.
	BalanceTransactionOwedRepayment BalanceTransactionType = "owed_repayment"
	// BalanceTransactionOwedReopened owes again what a usage invoice payment paid,
	// once it is charged back.
	BalanceTransactionOwedReopened BalanceTransactionType = "owed_reopened"
)

// BalanceTransaction is one movement on a customer's balance. Amount is
// signed: the change to the balance, or for owed_ types to what is owed.
type BalanceTransaction struct {
	ID            BalanceTransactionID   `json:"id"`
	CustomerID    CustomerID             `json:"customer_id"`
	Currency      catalog.Currency       `json:"currency"`
	Type          BalanceTransactionType `json:"type"`
	Amount        int64                  `json:"amount,string"`
	CreditGrantID *CreditGrantID         `json:"credit_grant_id"`
	Invoker       *string                `json:"invoker"`
	Resource      *string                `json:"resource"`
	Source        string                 `json:"source"`
	SourceID      string                 `json:"source_id"`
	// Usage is the usage receipt a posting's movement took: its usage per
	// period and meter, and its running charges. Every leg of one posting
	// carries it; null on other movements.
	Usage     *UsageReceipt `json:"usage"`
	CreatedAt time.Time     `json:"created_at"`
}

// BalanceTransactionListParams selects a customer's ledger in one currency,
// newest first. IDs instead reads 1 to MaxBatchItems of the customer's named
// transactions in one page, in any currency; unknown ones are absent.
type BalanceTransactionListParams struct {
	Currency catalog.Currency       `form:"currency"`
	IDs      []BalanceTransactionID `form:"ids,comma"`
	PageRequest
}

// BillingMode is how a customer pays for spend: from prepaid balance, or
// accrued as owed and invoiced.
type BillingMode string

const (
	BillingModePrepaid BillingMode = "prepaid"
	BillingModeArrears BillingMode = "arrears"
)

// GetBalanceParams names the currency of a customer's balance.
type GetBalanceParams struct {
	Currency catalog.Currency `form:"currency"`
}

// Balance is a customer's money in one currency, as of AsOf. BalanceAmount
// is the ledger's; AvailableAmount is BalanceAmount less PendingAmount and
// AccruedAmount; OwedAmount is unpaid arrears.
//
// PendingAmount is usage the ledger has not taken yet, at the prices intake
// gave it: it posts at the end of the merchant's accounting day, before a
// usage invoice, and before a credit lot's expiry, revocation or refund.
// AccruedAmount is what the customer's running charges have accrued and the
// ledger has not taken, and AccrualRatePerHour their rates summed: until
// DepletesAt a page shows AvailableAmount - AccrualRatePerHour x hours since
// AsOf, without reading again. DepletesAt is when the customer's capacity
// (what is available less what is owed, plus its overdraft or credit line)
// reaches zero at that rate, counting each credit lot's expiry; null with no
// running charge.
type Balance struct {
	CustomerID CustomerID       `json:"customer_id"`
	Currency   catalog.Currency `json:"currency"`
	// Unit is the merchant's own unit Currency is, with the name, symbol and
	// scale its amounts show at; null for a currency of OpenRails' registry.
	Unit               *MerchantCurrency `json:"unit"`
	BillingMode        BillingMode       `json:"billing_mode"`
	BalanceAmount      int64             `json:"balance_amount,string"`
	PendingAmount      int64             `json:"pending_amount,string"`
	AccruedAmount      int64             `json:"accrued_amount,string"`
	AvailableAmount    int64             `json:"available_amount,string"`
	OwedAmount         int64             `json:"owed_amount,string"`
	AccrualRatePerHour int64             `json:"accrual_rate_per_hour,string"`
	AsOf               time.Time         `json:"as_of"`
	DepletesAt         *time.Time        `json:"depletes_at"`
}

// BudgetWindow caps spend at Limit per WindowSeconds, in Currency (the
// request's currency when empty). A spend window is at most 31 days.
type BudgetWindow struct {
	// Key names the window.
	Key string `json:"key"`
	// WindowSeconds is the rolling window, at most 31 days.
	WindowSeconds int64 `json:"window_seconds"`
	// Limit is the spend allowed per window, in Currency's units.
	Limit int64 `json:"limit,string"`
	// Currency is the window's; empty is the request's.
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
// gives the customer: access ended (premium_ended) links to SubscribeURL;
// failed or due payments, payment method updates, receipts and confirmations
// link to BillingURL. Either falls back to SupportURL.
func (p MerchantProfile) NotificationURL(kind string) string {
	link := p.BillingURL
	if kind == "premium_ended" {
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

// BalanceNoticeSettings are a merchant's default low-balance lines: a
// customer's own line (LowBalanceLine) overrides one. A balance is low once
// what the customer may spend is at or under its currency's amount; a
// currency not listed has no line, and 0 turns it off. balance.depleted
// cannot be turned off.
type BalanceNoticeSettings struct {
	// LowAmounts are amount lines per currency; none for a currency not listed.
	LowAmounts []BalanceNoticeAmount `json:"low_amounts,omitempty"`
}

// BalanceNoticeAmount is an amount line in one currency.
type BalanceNoticeAmount struct {
	// Currency is the balance's currency.
	Currency catalog.Currency `json:"currency"`
	// Amount is the line, in the currency's units; 0 turns it off.
	Amount int64 `json:"amount,string"`
}

// CardVaultPlatform is the card_vault holding new cards in the deployment's
// platform vault, in the merchant's partition.
const CardVaultPlatform = "platform"

// MerchantSettings is the policy part of a merchant's configuration, beside
// its display name, alert webhooks, PSPs and custodians. Merchant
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
// (MerchantProfile.NotificationURL), else support_url. AlertEmail receives
// high and critical findings. UsageBilling is the default billing day (it
// seeds new accounts only) and per-currency credit limits, minimum invoices,
// collection thresholds and delinquency floors; BillingPeriodBoundary and
// ArrearsGraceDays govern when usage arrears are billed and become
// delinquent. BillingPolicies are named spend policies and
// BillingPolicyBindings decide which customers get which; TrustTiers raise
// a customer's tier by what it paid.
// RepriceNoticeWindowDays is the notice before a price migration takes
// effect. PSPRouting chooses the PSP for a new charge.
type MerchantSettings struct {
	// UsageBilling is automatic usage billing on credit, per currency.
	UsageBilling *UsageBillingSettings `json:"usage_billing,omitempty"`
	// Profile is what customers see of the merchant: its links, mailbox, logo and statement name.
	Profile *MerchantProfile `json:"profile,omitempty"`
	// BillingPeriodBoundary cuts usage statement periods: fixed_interval (default), calendar_month or anniversary.
	BillingPeriodBoundary string `json:"billing_period_boundary,omitempty"`
	// AlertEmail is the one mailbox critical alerts and test messages go to.
	AlertEmail *string `json:"alert_email,omitempty"`
	// RepriceNoticeWindowDays is how close to a renewal a price migration may not raise a price unacknowledged.
	RepriceNoticeWindowDays *int `json:"reprice_notice_window_days,omitempty"`
	// ProviderRefundAccess decides what a refund made in the provider's own
	// dashboard does to access, on every rail: ProviderRefundRevokeOnFull
	// (default), ProviderRefundRevokeOnAny or ProviderRefundKeep. Refunds made
	// through OpenRails follow their own revoke_access choice.
	ProviderRefundAccess *ProviderRefundAccess `json:"provider_refund_access,omitempty"`
	// FraudWarningRefund decides what an actionable early fraud warning does:
	// FraudWarningRefundCharge (default) or FraudWarningRecord.
	FraudWarningRefund *FraudWarningRefund `json:"fraud_warning_refund,omitempty"`
	// ArrearsGraceDays is how long an unpaid usage invoice may be overdue before the customer is delinquent.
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
	// CardVault is where new cards are saved: a card PSP's key, whose own
	// vault (or the custodian it names) holds them, or CardVaultPlatform.
	// Absent: each card is saved where the PSP that takes it keeps cards. It
	// changes new cards only.
	CardVault string `json:"card_vault,omitempty"`
	// ChargePSPs are the card PSPs, in order, that new card charges go to:
	// each must charge cards from CardVault. Absent: every armed card PSP
	// that can, the CardVault PSP alone when it is a PSP. OpenRails-run
	// renewals stay on the PSP their subscription was sold through.
	ChargePSPs []string `json:"charge_psps,omitempty"`
	// BillingPolicies are named spend limits: a cap on what is owed, spend windows, or both.
	BillingPolicies []BillingPolicy `json:"billing_policies,omitempty"`
	// BillingPolicyBindings choose the merchant default policy and each trust tier's.
	BillingPolicyBindings []BillingPolicyBinding `json:"billing_policy_bindings,omitempty"`
	// TrustTiers are the tiers customers graduate to by what they paid, lowest first.
	TrustTiers []TrustTier `json:"trust_tiers,omitempty"`
	// DelegatedInvokerWastedSpendLimits bound the wasted spend a delegated invoker is forgiven per window.
	DelegatedInvokerWastedSpendLimits []BudgetWindow `json:"delegated_invoker_wasted_spend_limits,omitempty"`
	// Currencies are the merchant's own units (MerchantCurrency), at most 32.
	// They join the currency registry for this merchant alone: balances,
	// credit lots, prices, credit grants and rate cards may count them; the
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

// BillingPolicy declares one named billing policy (or#897): the caps it sets,
// any of them; the binding says who it applies to.
type BillingPolicy struct {
	// Name is the policy's, which bindings name.
	Name string `json:"name"`
	// OutstandingCapAmount (micros) is the credit line on unpaid arrears of a
	// bound customer without its own credit limit; what it owes is taken from
	// it, and a request past it is refused with outstanding_cap_reached. Zero
	// defers to the merchant's usage terms.
	OutstandingCapAmount int64 `json:"outstanding_cap_amount,omitempty,string"`
	// SpendWindows are the rolling NEW-spend ceilings, refused with
	// budget_exceeded.
	SpendWindows []BudgetWindow `json:"spend_windows,omitempty"`
	// CollectionThresholdAmount / DelinquencyGraceDays / DelinquencyAmountFloor
	// override the merchant-wide invoice policy for customers bound here; nil defers
	// to it. DelinquencyAmountFloor is in
	// PolicyCurrency, which it requires, and applies to debt in it.
	CollectionThresholdAmount *int64 `json:"collection_threshold_amount,omitempty,string"`
	DelinquencyGraceDays      *int   `json:"delinquency_grace_days,omitempty"`
	DelinquencyAmountFloor    *int64 `json:"delinquency_amount_floor,omitempty,string"`
	// CollectionCycleBoundary is declarable and REFUSED: statement periods must
	// tile a customer's lifetime, and rebinding is a live lever, so the boundary
	// stays merchant-wide. Declaring it here fails with that reason.
	CollectionCycleBoundary string `json:"collection_cycle_boundary,omitempty"`
	// BadSpendWindows are the #497 per-CUSTOMER direct-credential wasted-spend grace
	// windows: at most Limit of host-reported wasted spend is forgiven per window;
	// direct-customer overage is charged.
	BadSpendWindows []BudgetWindow `json:"bad_spend_windows,omitempty"`
	// PolicyCurrency is the currency of the policy's amounts and of a spend or
	// bad-spend window that names none; absent, the request's. The outstanding
	// cap and collection threshold bind only money in it, in admission and
	// usage billing; windows are converted to the request's currency.
	PolicyCurrency catalog.Currency `json:"policy_currency,omitempty"`
}

// TrustTier is a tier a customer graduates to in a currency by meeting its
// requirement there. Tiers are listed lowest first; a requirement never asks
// less than the one below it in its currency, and asks more of one criterion.
// Each tier has a billing policy binding, and none is the default tier, free.
type TrustTier struct {
	// Name is the tier, as bindings and trust levels name it.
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

// BillingPolicyBinding declares a merchant-default or per-tier policy.
// Customer assignments are runtime state managed by SetCustomerBillingPolicy.
type BillingPolicyBinding struct {
	// PolicyName is the billing policy bound.
	PolicyName string `json:"policy"`
	// Tier is the trust tier it applies to; empty makes it the merchant default.
	Tier string `json:"tier,omitempty"`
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
	// nothing is sent). An NMI charge sent but unresolved keeps access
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
