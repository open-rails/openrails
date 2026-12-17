package models

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// MerchantConfiguration is a merchant's validated settings, as readers use
// them (merchantconfig.Normalize).
type MerchantConfiguration struct {
	UsageBilling *UsageBillingConfiguration   `json:"usage_billing,omitempty"`
	Profile      MerchantProfileConfiguration `json:"profile,omitempty"`

	// Usage billing settings: the billing period and collection knobs.
	// Missing values use money service defaults.
	BillingPeriodBoundary string `json:"billing_period_boundary,omitempty"`

	// RepriceNoticeWindowDays is the minimum advance notice a price migration
	// must give a subscriber whose cost per unit of time rises; equal or lower
	// cost is exempt.
	// Nil ⇒ DefaultPriceIncreaseNoticeDays; zero enforces none.
	RepriceNoticeWindowDays *int `json:"reprice_notice_window_days,omitempty"`

	// ProviderRefundAccess decides what a refund made at the provider (not
	// through OpenRails) does to the refunded charge's access. The empty
	// default waits for the period's prepaid share as well as the refund.
	ProviderRefundAccess billing.ProviderRefundAccess `json:"provider_refund_access,omitempty"`

	// FraudWarningRefund decides what an actionable early fraud warning does:
	// refund ("" default) or record.
	FraudWarningRefund billing.FraudWarningRefund `json:"fraud_warning_refund,omitempty"`

	// DunningPolicy configures access and customer-retry policy around
	// OpenRails's automatic smart dunning schedule. Nil ⇒
	// collection.DefaultPolicy.
	DunningPolicy *billing.DunningPolicy `json:"dunning_policy,omitempty"`

	// ResumedAttemptsPerDay caps the resumed dunning cases' attempts each UTC
	// day. Nil ⇒ collection.DefaultResumedAttemptsPerDay.
	ResumedAttemptsPerDay *int `json:"resumed_attempts_per_day,omitempty"`

	// PSPRouting is the merchant's processor preference: ordered rules,
	// first match wins. Empty ⇒ the built-in default order.
	PSPRouting []PSPRoutingRule `json:"psp_routing,omitempty"`

	// PaymentFailover is the merchant's validated cascading failover and
	// per-PSP circuit breaker configuration.
	PaymentFailover *PaymentFailoverConfiguration `json:"payment_failover,omitempty"`

	// BalanceNotices are the customers' default low-balance and amount-due
	// lines.
	BalanceNotices BalanceNoticeConfiguration `json:"balance_notices,omitempty"`

	// AccountingTimezone is the IANA zone the merchant's books are dated in;
	// never empty (UTC by default).
	AccountingTimezone string `json:"accounting_timezone,omitempty"`

	// AccountingBasis is the view of revenue the overview leads with; never
	// empty (accrual by default).
	AccountingBasis billing.AccountingBasis `json:"accounting_basis,omitempty"`

	// BillingFields are the billing details a new card needs, defaults
	// filled in.
	BillingFields billing.BillingFieldSettings `json:"billing_fields"`

	// CheckoutFallbacks keeps backup PSPs out of payment_options until the
	// primaries they stand in for are absent or hit their failure threshold.
	CheckoutFallbacks map[string]billing.CheckoutFallback `json:"checkout_fallbacks,omitempty"`

	// Tax configures tax calculation (none or external TaxCalculator), defaults
	// filled in.
	Tax billing.TaxSettings `json:"tax"`

	// Shipping configures shipping calculation (none, manual shipping_rates, or
	// external ShippingCalculator / webhook), defaults filled in.
	Shipping billing.ShippingSettings `json:"shipping"`

	// CustomerAccountMode controls whether customers are strictly isolated to
	// this merchant ("isolated", default) or may opt into deployment-global
	// network profiles ("shared").
	CustomerAccountMode billing.CustomerAccountMode `json:"customer_account_mode"`
}

// UsageBillingConfiguration is a merchant's validated monthly/threshold usage
// billing policy with all money amounts parsed into native currency units.
type UsageBillingConfiguration struct {
	BillingDay int                                 `json:"billing_day"`
	Currencies []UsageBillingCurrencyConfiguration `json:"currencies"`
}

// UsageBillingCurrencyConfiguration is one registry currency's validated usage
// billing policy in native units.
type UsageBillingCurrencyConfiguration struct {
	Currency             catalog.Currency `json:"currency"`
	CreditLimit          int64            `json:"credit_limit"`
	MinimumInvoiceAmount int64            `json:"minimum_invoice_amount"`
	CollectionThreshold  *int64           `json:"collection_threshold,omitempty"`
	DelinquencyGraceDays *int             `json:"delinquency_grace_days,omitempty"`
	DelinquencyFloor     *int64           `json:"delinquency_floor,omitempty"`
}

// BalanceNoticeConfiguration is a merchant's validated default alert lines:
// a currency absent from LowAmounts or DueAmounts has none.
type BalanceNoticeConfiguration struct {
	LowAmounts map[string]int64 `json:"low_amounts,omitempty"`
	DueAmounts map[string]int64 `json:"due_amounts,omitempty"`
}

type PSPRoutingRule = billing.PSPRoutingRule
type PSPRoutingMatch = billing.PSPRoutingMatch

// PaymentFailoverConfiguration is a merchant's validated cascading failover
// policy with defaults normalized.
type PaymentFailoverConfiguration struct {
	Enabled                  bool
	MaxHops                  int
	FailoverPSPKeys          []string
	Rules                    []billing.PaymentFailoverRule
	CascadeReasons           []billing.DeclineReason
	CascadeInsufficientFunds bool
	AllowMIT                 bool
	CircuitBreaker           PSPCircuitBreakerConfiguration
}

// PSPCircuitBreakerConfiguration holds validated circuit breaker settings.
type PSPCircuitBreakerConfiguration struct {
	Enabled          bool
	WindowSeconds    int
	MinSamples       int
	ErrorRatePercent int
	CooldownSeconds  int
}

// MerchantProfileConfiguration is merchant-owned public/communication metadata.
// It is stored per merchant, not in process-wide runtime config.
type MerchantProfileConfiguration struct {
	DisplayName string `json:"display_name,omitempty"`
	LogoURL     string `json:"logo_url,omitempty"`
	FromEmail   string `json:"from_email,omitempty"`
	SupportURL  string `json:"support_url,omitempty"`
	// SubscribeURL is where new customers, and those whose access ended,
	// buy a subscription.
	SubscribeURL string `json:"subscribe_url,omitempty"`
	// BillingURL is where customers manage and cancel their subscriptions
	// and payment agreements.
	BillingURL          string `json:"billing_url,omitempty"`
	TermsURL            string `json:"terms_url,omitempty"`
	PrivacyURL          string `json:"privacy_url,omitempty"`
	StatementDescriptor string `json:"statement_descriptor,omitempty"`
}
