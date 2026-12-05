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
// its usage-billing overrides, credit lines, low-balance and amount-due lines,
// usage suspension state, abuse-protection allowance overrides, and invoice
// terms. A currency with no credit limit or own low-balance line is omitted.
// A null InvoiceProfile invoices at net 0, charged automatically.
type CustomerSettings struct {
	UsageBilling          []UsageBillingAccount       `json:"usage_billing,omitempty"`
	CreditLimits          []CreditLimit               `json:"credit_limits"`
	LowBalanceLines       []LowBalanceLine            `json:"low_balance_lines"`
	AmountDueLines        []AmountDueLine             `json:"amount_due_lines"`
	InvoiceProfile        *InvoiceProfile             `json:"invoice_profile"`
	UsageSuspended        bool                        `json:"usage_suspended"`
	UsageSuspendedAt      *time.Time                  `json:"usage_suspended_at"`
	UsageSuspensionReason *string                     `json:"usage_suspension_reason"`
	AllowanceOverrides    []CustomerAllowanceOverride `json:"allowance_overrides"`
}

// CustomerAllowanceOverride is a per-customer numeric override for an
// abuse-protection (overage: refuse) allowance, replacing the resolved catalog
// limit for that customer. Purchased plan allowances (overage: charge) are
// governed by entitlements, never overrides.
type CustomerAllowanceOverride struct {
	Allowance string          `json:"allowance"`
	Amount    catalog.Decimal `json:"amount"`
}

// AllowanceOverrideInput sets or clears (Inherit: true) a customer's numeric
// override on an abuse-protection (overage: refuse) allowance.
type AllowanceOverrideInput struct {
	Allowance string          `json:"allowance"`
	Amount    catalog.Decimal `json:"amount,omitempty"`
	Inherit   bool            `json:"inherit,omitempty"`
}

// AmountDueLine is a customer's own amount-due line in one registry
// currency: once what it owes is at or over Amount, receivable.high is told,
// once per crossing. 0 turns it off; null inherits the merchant's
// settings.balance_notices.due_amounts.
type AmountDueLine struct {
	Currency catalog.Currency `json:"currency"`
	Amount   *catalog.Decimal `json:"amount"`
}

// LowBalanceLine is a customer's own low-balance line in one currency: its
// balance is low once what it may spend is at or under Amount. 0 turns it off;
// null inherits the merchant's settings.balance_notices.
type LowBalanceLine struct {
	Currency catalog.Currency `json:"currency"`
	Amount   *catalog.Decimal `json:"amount"`
}

// SetLowBalanceLineParams sets the signed-in customer's low-balance line in
// one currency; null inherits the merchant's.
type SetLowBalanceLineParams struct {
	Amount *catalog.Decimal `json:"amount"`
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
	Amount   catalog.Decimal      `json:"amount"`
	Source   LowBalanceLineSource `json:"source"`
}

// CreditLimit is how much a customer may owe in arrears in one currency;
// zero allows no arrears.
type CreditLimit struct {
	// Inherit clears an override. Amount zero without Inherit explicitly disables credit.
	Inherit  bool             `json:"inherit,omitempty"`
	Currency catalog.Currency `json:"currency"`
	Amount   catalog.Decimal  `json:"amount"`
}

// UpdateCustomerParams changes the settings it names for one customer; an
// omitted field is unchanged. CreditLimits and LowBalanceLines merge by
// currency: a credit limit's inherit clears that currency's and amount 0
// allows no arrears, and a low-balance line replaces that currency's (nulls
// inherit the merchant's). A null InvoiceProfile clears it. Key is the
// merchant's own identifier for the customer, which usage events
// (UsageEvent.CustomerKey) and the customer's usage reads may name it by in
// place of its id: 1 to MaxCustomerKeyBytes bytes of printable text without
// surrounding spaces, never a UUID, "." or ".." (invalid_param); a key
// another customer of the merchant holds is customer_key_taken, and null
// clears it. A write needs the admin route's permission; no recent sign-in
// is asked for.
type UpdateCustomerParams struct {
	Key                   catalog.Field[string]         `json:"key,omitzero"`
	UsageBilling          []UsageBillingAccountUpdate   `json:"usage_billing,omitempty"`
	CreditLimits          []CreditLimit                 `json:"credit_limits,omitempty"`
	LowBalanceLines       []LowBalanceLine              `json:"low_balance_lines,omitempty"`
	AmountDueLines        []AmountDueLine               `json:"amount_due_lines,omitempty"`
	InvoiceProfile        catalog.Field[InvoiceProfile] `json:"invoice_profile,omitzero"`
	UsageSuspended        *bool                         `json:"usage_suspended,omitempty"`
	UsageSuspensionReason *string                       `json:"usage_suspension_reason,omitempty"`
	AllowanceOverrides    []AllowanceOverrideInput      `json:"allowance_overrides,omitempty"`
}

// EnsureCustomersParams names 1 to MaxBatchItems customers to make.
type EnsureCustomersParams struct {
	CustomerIDs []CustomerID `json:"customer_ids"`
}
