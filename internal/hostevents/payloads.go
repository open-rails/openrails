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
	OpenedAt          *time.Time                `json:"opened_at,omitempty"`
	SubmittedAt       *time.Time                `json:"submitted_at,omitempty"`
	ProductIDs        []billing.ProductID       `json:"product_ids,omitempty"`
	Country           *string                   `json:"country,omitempty"`
	Attribution       *billing.Attribution      `json:"attribution,omitempty"`
	Livemode          bool                      `json:"livemode"`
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
	CreditGrantID billing.CreditGrantID       `json:"credit_grant_id"`
	CustomerID    billing.CustomerID          `json:"customer_id"`
	Currency      catalog.Currency            `json:"currency"`
	Amount        int64                       `json:"amount,string"`
	FundingSource billing.CreditFundingSource `json:"funding_source"`
	ProductID     *billing.ProductID          `json:"product_id,omitempty"`
	PaymentID     *billing.PaymentID          `json:"payment_id,omitempty"`
	EffectiveAt   *time.Time                  `json:"effective_at,omitempty"`
	ExpiresAt     *time.Time                  `json:"expires_at,omitempty"`
}

// CreditNote is billing.CreditNoteHostEvent as stored.
type CreditNote struct {
	CreditNoteID           billing.CreditNoteID         `json:"credit_note_id"`
	Number                 string                       `json:"number"`
	InvoiceID              billing.InvoiceID            `json:"invoice_id"`
	InvoiceNumber          int64                        `json:"invoice_number"`
	CustomerID             billing.CustomerID           `json:"customer_id"`
	Currency               catalog.Currency             `json:"currency"`
	Subtotal               int64                        `json:"subtotal,string"`
	TaxAmount              int64                        `json:"tax_amount,string"`
	Total                  int64                        `json:"total,string"`
	RefundAmount           int64                        `json:"refund_amount,string"`
	CreditAmount           int64                        `json:"credit_amount,string"`
	AppliedToInvoiceAmount int64                        `json:"applied_to_invoice_amount,string"`
	OutOfBandAmount        int64                        `json:"out_of_band_amount,string"`
	RefundPaymentID        *billing.PaymentID           `json:"refund_payment_id,omitempty"`
	RefundActionID         *billing.ProviderOperationID `json:"refund_action_id,omitempty"`
	CreditGrantID          *billing.CreditGrantID       `json:"credit_grant_id,omitempty"`
	Reason                 billing.CreditNoteReason     `json:"reason"`
	IssuedAt               time.Time                    `json:"issued_at"`
}

// Commit is billing.CommitHostEvent as stored.
type Commit struct {
	CommitID        billing.CommitID             `json:"commit_id"`
	CustomerID      billing.CustomerID           `json:"customer_id"`
	Kind            billing.CommitKind           `json:"kind"`
	Status          billing.CommitStatus         `json:"status"`
	Currency        catalog.Currency             `json:"currency"`
	TotalAmount     int64                        `json:"total_amount,string"`
	InstallmentID   *billing.CommitInstallmentID `json:"installment_id,omitempty"`
	InvoiceID       *billing.InvoiceID           `json:"invoice_id,omitempty"`
	CreditGrantID   *billing.CreditGrantID       `json:"credit_grant_id,omitempty"`
	InvoiceAmount   *int64                       `json:"invoice_amount,string,omitempty"`
	QualifiedSpend  *int64                       `json:"qualified_spend,string,omitempty"`
	ShortfallAmount *int64                       `json:"shortfall_amount,string,omitempty"`
	CancelReason    *string                      `json:"cancel_reason,omitempty"`
}
