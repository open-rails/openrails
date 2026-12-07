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

// UsageBillingCurrency is the merchant's terms in one registry currency,
// every customer's unless the customer has its own (UsageBillingAccount,
// CreditLimit).
type UsageBillingCurrency struct {
	// Currency is the currency these amounts are in.
	Currency catalog.Currency `json:"currency"`
	// CreditLimit is the unpaid usage a customer may run up, in the currency's major units.
	CreditLimit catalog.Decimal `json:"credit_limit"`
	// MinimumInvoiceAmount is the smallest usage invoice invoiced.
	MinimumInvoiceAmount catalog.Decimal `json:"minimum_invoice_amount"`
	// CollectionThreshold invoices arrears in the currency once they reach it,
	// before the credit limit: nil is the credit limit.
	CollectionThreshold *catalog.Decimal `json:"collection_threshold"`
	// DelinquencyGraceDays is how long an unpaid usage invoice may be overdue
	// before the customer is delinquent: 0 to 3650 days; nil is 14.
	DelinquencyGraceDays *int `json:"delinquency_grace_days"`
	// DelinquencyFloor is the smallest overdue balance in the currency that
	// can make a customer delinquent: nil is one unit of the currency, 0
	// delinquent once anything is overdue.
	DelinquencyFloor *catalog.Decimal `json:"delinquency_floor"`
}

// UsageBillingAccount is a customer's own usage billing terms and schedule
// in one currency. A nil term is the merchant's (UsageBillingCurrency); the
// fixed anchor never moves on payment.
type UsageBillingAccount struct {
	Currency             catalog.Currency `json:"currency"`
	BillingAnchor        *time.Time       `json:"billing_anchor"`
	NextBillAt           *time.Time       `json:"next_bill_at"`
	MinimumInvoiceAmount *catalog.Decimal `json:"minimum_invoice_amount"`
	CollectionThreshold  *catalog.Decimal `json:"collection_threshold"`
	DelinquencyGraceDays *int             `json:"delinquency_grace_days"`
	DelinquencyFloor     *catalog.Decimal `json:"delinquency_floor"`
}

// UsageBillingAccountUpdate patches one currency. A null field restores the
// merchant's term; an omitted field is unchanged. A change of the collection
// threshold, delinquency grace or floor needs UpdateCustomerParams.Reason.
type UsageBillingAccountUpdate struct {
	Currency             catalog.Currency               `json:"currency"`
	BillingAnchor        catalog.Field[time.Time]       `json:"billing_anchor,omitzero"`
	MinimumInvoiceAmount catalog.Field[catalog.Decimal] `json:"minimum_invoice_amount,omitzero"`
	CollectionThreshold  catalog.Field[catalog.Decimal] `json:"collection_threshold,omitzero"`
	DelinquencyGraceDays catalog.Field[int]             `json:"delinquency_grace_days,omitzero"`
	DelinquencyFloor     catalog.Field[catalog.Decimal] `json:"delinquency_floor,omitzero"`
}
