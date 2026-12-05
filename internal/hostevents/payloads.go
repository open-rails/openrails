package hostevents

import (
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// What the log stores of each host event with money: billing's payload of the
// same name with its money in native units of Currency. The log's readers get
// billing's types, money as major-unit decimals (eventlog.WireData).

// Balance is billing.BalanceHostEvent as stored.
type Balance struct {
	CustomerID         billing.CustomerID `json:"customer_id"`
	Currency           catalog.Currency   `json:"currency"`
	AvailableAmount    int64              `json:"available_amount,string"`
	OwedAmount         int64              `json:"owed_amount,string"`
	AccrualRatePerHour int64              `json:"accrual_rate_per_hour,string"`
	LowBalanceAmount   int64              `json:"low_balance_amount,string"`
	AsOf               time.Time          `json:"as_of"`
	DepletesAt         *time.Time         `json:"depletes_at"`
}

// Receivable is billing.ReceivableHostEvent as stored.
type Receivable struct {
	CustomerID  billing.CustomerID `json:"customer_id"`
	Currency    catalog.Currency   `json:"currency"`
	AmountDue   int64              `json:"amount_due,string"`
	AlertAmount int64              `json:"alert_amount,string"`
	AsOf        time.Time          `json:"as_of"`
}

// Invoice is billing.InvoiceHostEvent as stored.
type Invoice struct {
	InvoiceID        billing.InvoiceID           `json:"invoice_id"`
	CustomerID       billing.CustomerID          `json:"customer_id"`
	Status           billing.InvoiceStatus       `json:"status"`
	PaymentStatus    billing.PaymentIntentStatus `json:"payment_status"`
	Amount           int64                       `json:"amount,string"`
	Currency         catalog.Currency            `json:"currency"`
	Number           *int64                      `json:"number,omitempty"`
	PaymentID        *billing.PaymentID          `json:"payment_id,omitempty"`
	Reason           billing.DeclineReason       `json:"reason,omitempty"`
	SettlementSource string                      `json:"settlement_source,omitempty"`
}

// CheckoutSession is billing.CheckoutSessionHostEvent as stored.
type CheckoutSession struct {
	CheckoutSessionID billing.CheckoutSessionID `json:"checkout_session_id"`
	CustomerID        billing.CustomerID        `json:"customer_id"`
	InvoiceID         *billing.InvoiceID        `json:"invoice_id,omitempty"`
	Amount            int64                     `json:"amount,string"`
	Currency          catalog.Currency          `json:"currency"`
}

// PaymentSettled is billing.PaymentSettledEvent as stored.
type PaymentSettled struct {
	PaymentID         billing.PaymentID          `json:"payment_id"`
	CustomerID        billing.CustomerID         `json:"customer_id"`
	InvoiceID         *billing.InvoiceID         `json:"invoice_id,omitempty"`
	SubscriptionID    *billing.SubscriptionID    `json:"subscription_id,omitempty"`
	CheckoutSessionID *billing.CheckoutSessionID `json:"checkout_session_id,omitempty"`
	Amount            int64                      `json:"amount,string"`
	Currency          catalog.Currency           `json:"currency"`
}
