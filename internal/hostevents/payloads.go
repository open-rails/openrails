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

// PaymentRefunded is billing.PaymentRefundedEvent as stored.
type PaymentRefunded struct {
	PaymentID         billing.PaymentID          `json:"payment_id"`
	RefundedPaymentID *billing.PaymentID         `json:"refunded_payment_id,omitempty"`
	CustomerID        billing.CustomerID         `json:"customer_id"`
	InvoiceID         *billing.InvoiceID         `json:"invoice_id,omitempty"`
	SubscriptionID    *billing.SubscriptionID    `json:"subscription_id,omitempty"`
	CheckoutSessionID *billing.CheckoutSessionID `json:"checkout_session_id,omitempty"`
	Amount            int64                      `json:"amount,string"`
	Currency          catalog.Currency           `json:"currency"`
	Reason            billing.RefundReason       `json:"reason,omitempty"`
}

// PaymentFailed is billing.PaymentFailedEvent as stored.
type PaymentFailed struct {
	PaymentAttemptID  billing.PaymentAttemptID   `json:"payment_attempt_id"`
	CustomerID        billing.CustomerID         `json:"customer_id"`
	InvoiceID         *billing.InvoiceID         `json:"invoice_id,omitempty"`
	SubscriptionID    *billing.SubscriptionID    `json:"subscription_id,omitempty"`
	CheckoutSessionID *billing.CheckoutSessionID `json:"checkout_session_id,omitempty"`
	Amount            *int64                     `json:"amount,string,omitempty"`
	Currency          catalog.Currency           `json:"currency,omitempty"`
	DeclineCause      billing.DeclineCause       `json:"decline_cause,omitempty"`
	Reason            billing.DeclineReason      `json:"reason,omitempty"`
}

// Dispute is billing.DisputeHostEvent as stored.
type Dispute struct {
	DisputeID  billing.DisputeID     `json:"dispute_id"`
	CustomerID *billing.CustomerID   `json:"customer_id,omitempty"`
	PaymentID  *billing.PaymentID    `json:"payment_id,omitempty"`
	Kind       billing.DisputeKind   `json:"kind"`
	Status     billing.DisputeStatus `json:"status"`
	Reason     billing.DisputeReason `json:"reason"`
	Network    billing.CardNetwork   `json:"network"`
	Amount     *int64                `json:"amount,string,omitempty"`
	Currency   catalog.Currency      `json:"currency,omitempty"`
	ClosedAt   *time.Time            `json:"closed_at,omitempty"`
}

// CreditGrant is billing.CreditGrantHostEvent as stored.
type CreditGrant struct {
	CreditGrantID billing.WalletGrantID       `json:"credit_grant_id"`
	CustomerID    billing.CustomerID          `json:"customer_id"`
	Currency      catalog.Currency            `json:"currency"`
	Amount        int64                       `json:"amount,string"`
	FundingSource billing.WalletFundingSource `json:"funding_source"`
	ProductID     *billing.ProductID          `json:"product_id,omitempty"`
	PaymentID     *billing.PaymentID          `json:"payment_id,omitempty"`
	EffectiveAt   *time.Time                  `json:"effective_at,omitempty"`
	ExpiresAt     *time.Time                  `json:"expires_at,omitempty"`
}
