package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// CustomerSettingsResult confirms a customer's saved key and billing
// settings.
type CustomerSettingsResult struct {
	ID         CustomerID       `json:"id"`
	Key        *string          `json:"key"`
	Settings   CustomerSettings `json:"settings"`
	TaxAddress *TaxAddress      `json:"tax_address"`
	TaxID      *TaxID           `json:"tax_id"`
	TaxExempt  TaxExempt        `json:"tax_exempt"`
}

// MaxCustomerKeyBytes bounds a customer's key.
const MaxCustomerKeyBytes = 255

// CustomerSettings is the configuration a merchant keeps for one customer:
// its own credit and collection terms, limits and usage suspension, which a
// trust system outside OpenRails sets, its low-balance lines and invoice
// terms. A currency with no credit limit or own low-balance line is
// omitted; a term or limit it has none of is the merchant's. A null
// InvoiceProfile invoices at net 0, charged automatically. Who changed a
// term, limit or suspension and why is the customer's changes
// (GET /v1/customers/{customer_id}/changes).
type CustomerSettings struct {
	UsageBilling    []UsageBillingAccount `json:"usage_billing,omitempty"`
	CreditLimits    []CreditLimit         `json:"credit_limits"`
	Limits          []CustomerLimit       `json:"limits"`
	UsageSuspension *UsageSuspension      `json:"usage_suspension"`
	LowBalanceLines []LowBalanceLine      `json:"low_balance_lines"`
	AmountDueLines  []AmountDueLine       `json:"amount_due_lines"`
	InvoiceProfile  *InvoiceProfile       `json:"invoice_profile"`
}

// CustomerLimit is a customer's own amount on one of the merchant's limits
// (MerchantSettings.Limits), in the limit's form.
type CustomerLimit struct {
	Key    string                  `json:"key"`
	Amount catalog.AllowanceAmount `json:"amount"`
}

// CustomerLimitUpdate sets a customer's own amount on the merchant's limit
// Key, or with Inherit drops it, the merchant's applying again. A limit the
// merchant does not declare is refused: catalog allowances take no
// customer's own amount.
type CustomerLimitUpdate struct {
	Key     string                  `json:"key"`
	Amount  catalog.AllowanceAmount `json:"amount,omitempty"`
	Inherit bool                    `json:"inherit,omitempty"`
}

// UsageSuspension is a customer's usage refused (DenyUsageSuspended) from
// SuspendedAt, for Reason. It refuses usage only: no subscription, access
// or card changes.
type UsageSuspension struct {
	SuspendedAt time.Time `json:"suspended_at"`
	Reason      string    `json:"reason"`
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
// inherit the merchant's). Limits merge by key. UsageSuspended true refuses
// the customer's usage, false admits it again. A change of a credit limit,
// collection term, limit or the suspension needs Reason, which the
// customer's changes record with who made it. A null InvoiceProfile clears
// it. Key is the
// merchant's own identifier for the customer, which usage events
// (UsageEvent.CustomerKey) and the customer's usage reads may name it by in
// place of its id: 1 to MaxCustomerKeyBytes bytes of printable text without
// surrounding spaces, never a UUID, "." or ".." (invalid_param); a key
// another customer of the merchant holds is customer_key_taken, and null
// clears it. A write needs the admin route's permission; no recent sign-in
// is asked for.
type UpdateCustomerParams struct {
	Key             catalog.Field[string]         `json:"key,omitzero"`
	UsageBilling    []UsageBillingAccountUpdate   `json:"usage_billing,omitempty"`
	CreditLimits    []CreditLimit                 `json:"credit_limits,omitempty"`
	Limits          []CustomerLimitUpdate         `json:"limits,omitempty"`
	UsageSuspended  *bool                         `json:"usage_suspended,omitempty"`
	Reason          string                        `json:"reason,omitempty"`
	LowBalanceLines []LowBalanceLine              `json:"low_balance_lines,omitempty"`
	AmountDueLines  []AmountDueLine               `json:"amount_due_lines,omitempty"`
	InvoiceProfile  catalog.Field[InvoiceProfile] `json:"invoice_profile,omitzero"`
	TaxAddress      catalog.Field[TaxAddress]     `json:"tax_address,omitzero"`
	TaxID           catalog.Field[TaxID]          `json:"tax_id,omitzero"`
	TaxExempt       *TaxExempt                    `json:"tax_exempt,omitempty"`
}

// CreateCustomerParams creates one customer OpenRails has not billed yet.
type CreateCustomerParams struct {
	CustomerID CustomerID `json:"customer_id"`
}

// EnsureCustomersParams names 1 to MaxBatchItems customers to make.
type EnsureCustomersParams struct {
	CustomerIDs []CustomerID `json:"customer_ids"`
}

// EnsureCustomersResult lists the customer IDs ensured by a batch call.
type EnsureCustomersResult struct {
	CustomerIDs []CustomerID `json:"customer_ids"`
}
