package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// UsageBillingSettings configures monthly, threshold-triggered usage billing.
// Amounts use each currency's native units. An absent currency offers no credit.
type UsageBillingSettings struct {
	// BillingDay is the day of the month usage is invoiced.
	BillingDay int `json:"billing_day"`
	// Currencies are the currencies usage is billed in, each with its credit.
	Currencies []UsageBillingCurrency `json:"currencies"`
}

// UsageBillingCurrency is the merchant's default policy for one registry currency.
type UsageBillingCurrency struct {
	// Currency is the currency these amounts are in.
	Currency catalog.Currency `json:"currency"`
	// CreditLimit is the unpaid usage a customer may run up, in the currency's units.
	CreditLimit int64 `json:"credit_limit,string"`
	// MinimumInvoiceAmount is the smallest usage invoice invoiced.
	MinimumInvoiceAmount int64 `json:"minimum_invoice_amount,string"`
	// CollectionThreshold invoices arrears in the currency once they reach it,
	// before the credit limit: nil is the credit limit.
	CollectionThreshold *int64 `json:"collection_threshold,string"`
	// DelinquencyGraceDays is how long an unpaid usage invoice may be overdue
	// before the customer is delinquent: 0 to 3650 days (nil is the default
	// grace window).
	DelinquencyGraceDays *int `json:"delinquency_grace_days,omitempty"`
	// DelinquencyFloor is the smallest overdue balance in the currency that
	// can make a customer delinquent: nil is one unit of the currency, 0
	// delinquent once anything is overdue.
	DelinquencyFloor *int64 `json:"delinquency_floor,string"`
}

// UsageBillingAccount is a customer's stored usage-billing overrides and schedule.
// Nil override fields inherit the merchant's per-currency usage_billing defaults;
// the fixed anchor never moves on payment.
type UsageBillingAccount struct {
	Currency             catalog.Currency `json:"currency"`
	BillingAnchor        *time.Time       `json:"billing_anchor"`
	NextBillAt           *time.Time       `json:"next_bill_at"`
	MinimumInvoiceAmount *int64           `json:"minimum_invoice_amount,string"`
	CollectionThreshold  *int64           `json:"collection_threshold,string"`
	DelinquencyGraceDays *int             `json:"delinquency_grace_days"`
	DelinquencyFloor     *int64           `json:"delinquency_floor,string"`
}

// UsageBillingAccountUpdate patches one currency. A null field restores the
// merchant's per-currency default; an omitted field is unchanged.
type UsageBillingAccountUpdate struct {
	Currency             catalog.Currency         `json:"currency"`
	BillingAnchor        catalog.Field[time.Time] `json:"billing_anchor,omitzero"`
	MinimumInvoiceAmount catalog.Field[int64]     `json:"minimum_invoice_amount,omitzero"`
	CollectionThreshold  catalog.Field[int64]     `json:"collection_threshold,omitzero"`
	DelinquencyGraceDays catalog.Field[int]       `json:"delinquency_grace_days,omitzero"`
	DelinquencyFloor     catalog.Field[int64]     `json:"delinquency_floor,omitzero"`
}
