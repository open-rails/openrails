package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// CustomerSettingsResult confirms a customer's saved key and billing
// settings.
type CustomerSettingsResult struct {
	ID       CustomerID       `json:"id"`
	Key      *string          `json:"key"`
	Settings CustomerSettings `json:"settings"`
}

// MaxCustomerKeyBytes bounds a customer's key.
const MaxCustomerKeyBytes = 255

// CustomerSettings is the configuration a merchant keeps for one customer:
// its credit lines, trust levels, low-balance and amount-due lines, billing
// policy and invoice terms. A currency with no credit limit, trust level or
// own line is omitted. A null
// BillingPolicy inherits the customer's tier's or the merchant's default
// policy, and a null InvoiceProfile invoices at net 0, charged automatically.
type CustomerSettings struct {
	UsageBilling    []UsageBillingAccount `json:"usage_billing,omitempty"`
	CreditLimits    []CreditLimit         `json:"credit_limits"`
	TrustLevels     []TrustLevel          `json:"trust_levels"`
	LowBalanceLines []LowBalanceLine      `json:"low_balance_lines"`
	AmountDueLines  []AmountDueLine       `json:"amount_due_lines"`
	BillingPolicy   *string               `json:"billing_policy"`
	InvoiceProfile  *InvoiceProfile       `json:"invoice_profile"`
}

// AmountDueLine is a customer's own amount-due line in one registry
// currency: once what it owes is at or over Amount, receivable.high is told,
// once per crossing. 0 turns it off; null inherits the merchant's
// settings.balance_notices.due_amounts.
type AmountDueLine struct {
	Currency catalog.Currency `json:"currency"`
	Amount   *int64           `json:"amount,string"`
}

// LowBalanceLine is a customer's own low-balance line in one currency: its
// balance is low once what it may spend is at or under Amount. 0 turns it off;
// null inherits the merchant's settings.balance_notices.
type LowBalanceLine struct {
	Currency catalog.Currency `json:"currency"`
	Amount   *int64           `json:"amount,string"`
}

// SetLowBalanceLineParams sets the signed-in customer's low-balance line in
// one currency; null inherits the merchant's.
type SetLowBalanceLineParams struct {
	Amount *int64 `json:"amount,string"`
}

// LowBalanceLineSource is where an effective low-balance line comes from.
type LowBalanceLineSource string

const (
	// LowBalanceLineCustomer: the customer's own line.
	LowBalanceLineCustomer LowBalanceLineSource = "customer"
	// LowBalanceLineMerchant: the merchant's settings.balance_notices.
	LowBalanceLineMerchant LowBalanceLineSource = "merchant"
	// LowBalanceLineNone: neither sets one; no balance.low is sent.
	LowBalanceLineNone LowBalanceLineSource = "none"
)

// EffectiveLowBalanceLine is the low-balance line a customer's balance in
// one currency is judged at: the customer's own, else the merchant's, else
// none. Amount 0 is no line.
type EffectiveLowBalanceLine struct {
	Currency catalog.Currency     `json:"currency"`
	Amount   int64                `json:"amount,string"`
	Source   LowBalanceLineSource `json:"source"`
}

// CreditLimit is how much a customer may owe in arrears in one currency;
// zero allows no arrears.
type CreditLimit struct {
	// Inherit clears an override. Amount zero without Inherit explicitly disables credit.
	Inherit  bool             `json:"inherit,omitempty"`
	Currency catalog.Currency `json:"currency"`
	Amount   int64            `json:"amount,string"`
}

// TrustLevel is the trust tier staff assign a customer in one currency: a
// floor under the tier the merchant's trust_tiers rules earn it, which applies
// when higher. A request's own trust level picks only that request's spend
// windows.
type TrustLevel struct {
	Currency   catalog.Currency `json:"currency"`
	TrustLevel string           `json:"trust_level"`
}

// TrustLevelSource is where an effective trust level comes from.
type TrustLevelSource string

const (
	// TrustLevelExplicit: the customer's assigned trust level, above what it
	// earned, or the request's.
	TrustLevelExplicit TrustLevelSource = "explicit"
	// TrustLevelRule: the highest of the merchant's trust_tiers it meets.
	TrustLevelRule TrustLevelSource = "rule"
	// TrustLevelDefault: neither; the default tier, free.
	TrustLevelDefault TrustLevelSource = "default"
)

// EffectiveTrustLevel is the trust tier a customer's requests in one
// currency are judged at, with what the rules read: what it paid net of
// refunds and chargebacks, and when it first paid.
type EffectiveTrustLevel struct {
	Currency      catalog.Currency `json:"currency"`
	TrustLevel    string           `json:"trust_level"`
	Source        TrustLevelSource `json:"source"`
	NetPaidAmount int64            `json:"net_paid_amount,string"`
	FirstPaidAt   *time.Time       `json:"first_paid_at"`
}

// UpdateCustomerParams changes the settings it names for one customer; an
// omitted field is unchanged. CreditLimits, TrustLevels, LowBalanceLines and
// AmountDueLines merge by currency: a credit limit's inherit clears that
// currency's and amount 0 allows no arrears, an empty level clears that
// currency's, and a low-balance or amount-due line replaces that currency's
// (nulls inherit the merchant's).
// A null BillingPolicy or InvoiceProfile clears it. Key is the merchant's own
// identifier for the customer, which usage events (UsageEvent.CustomerKey)
// and the customer's usage reads may name it by in place of its id: 1 to
// MaxCustomerKeyBytes bytes of printable text without surrounding spaces,
// never a UUID, "." or ".." (invalid_param); a key another customer of the
// merchant holds is customer_key_taken, and null clears it. A write needs the
// admin route's permission; no recent sign-in is asked for.
type UpdateCustomerParams struct {
	Key             catalog.Field[string]         `json:"key,omitzero"`
	UsageBilling    []UsageBillingAccountUpdate   `json:"usage_billing,omitempty"`
	CreditLimits    []CreditLimit                 `json:"credit_limits,omitempty"`
	TrustLevels     []TrustLevel                  `json:"trust_levels,omitempty"`
	LowBalanceLines []LowBalanceLine              `json:"low_balance_lines,omitempty"`
	AmountDueLines  []AmountDueLine               `json:"amount_due_lines,omitempty"`
	BillingPolicy   catalog.Field[string]         `json:"billing_policy,omitzero"`
	InvoiceProfile  catalog.Field[InvoiceProfile] `json:"invoice_profile,omitzero"`
}

// EnsureCustomersParams names 1 to MaxBatchItems customers to make.
type EnsureCustomersParams struct {
	CustomerIDs []CustomerID `json:"customer_ids"`
}
