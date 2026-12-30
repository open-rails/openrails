package models

import (
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// NotificationData is the payload a notification event stores
// (notification_events.data) and a customer fact carries in the event log:
// each event fills the fields it has and the rest are omitted. Money is
// native units of Currency as an exact decimal string; the log's readers get
// NotificationData, the same fields with major-unit decimals.
type NotificationData struct {
	// Reason qualifies subscription_ended and subscription_canceled (user_cancel,
	// admin, expired, non_recoverable, refund, chargeback, rail_cancel,
	// access_ended, unknown) and invoice_collection_stopped
	// (schedule_exhausted, non_recoverable) and balance_depleted
	// (expired: credit that lapsed emptied it), payment_method_update_required
	// (card_expiring: the card expires before the renewal at PeriodEndsAt),
	// and subscription_renewal_upcoming (annual: annual-or-longer term renewal
	// reminder; upcoming: shorter-term renewal reminder).
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	// Source names the emitter when it is not the lifecycle itself
	// (admin_manual, converge_notify).
	Source    string            `json:"source,omitempty"`
	ProductID billing.ProductID `json:"product_id,omitzero"`
	EndedAt   *time.Time        `json:"ended_at,omitempty"`
	// AccessEnded distinguishes observed access loss from stopping recurrence.
	// A subscription_canceled fact may retain paid access until EndedAt.
	AccessEnded bool             `json:"access_ended,omitempty"`
	Currency    catalog.Currency `json:"currency,omitempty"`

	// Scheduled reprice / plan change (subscription_reprice_scheduled,
	// subscription_plan_change_scheduled).
	SubscriptionID   billing.SubscriptionID        `json:"subscription_id,omitzero"`
	ResolutionID     billing.DuplicateResolutionID `json:"resolution_id,omitzero"`
	PriceMigrationID billing.PriceMigrationID      `json:"price_migration_id,omitzero"`
	FromPriceID      billing.PriceID               `json:"from_price_id,omitzero"`
	FromProductID    billing.ProductID             `json:"from_product_id,omitzero"`
	FromProductName  string                        `json:"from_product_name,omitempty"`
	ToPriceID        billing.PriceID               `json:"to_price_id,omitzero"`
	ToProductID      billing.ProductID             `json:"to_product_id,omitzero"`
	ToProductName    string                        `json:"to_product_name,omitempty"`
	OldAmount        *int64                        `json:"old_amount,omitempty,string"`
	NewAmount        *int64                        `json:"new_amount,omitempty,string"`
	EffectiveAt      *time.Time                    `json:"effective_at,omitempty"`

	// Renewal receipt (subscription_renewed): the renewed period, and whether it
	// applied a scheduled downgrade. A start (subscription_started) has its first
	// period and, when it was charged, Amount. An upcoming renewal reminder
	// (subscription_renewal_upcoming) carries PeriodEndsAt (the renewal date),
	// Amount, Currency, and the subscription's billing interval.
	PeriodStartsAt        *time.Time `json:"period_starts_at,omitempty"`
	PeriodEndsAt          *time.Time `json:"period_ends_at,omitempty"`
	BillingIntervalMonths *int       `json:"billing_interval_months,omitempty"`
	BillingIntervalHours  *int       `json:"billing_interval_hours,omitempty"`
	DowngradeApplied      bool       `json:"downgrade_applied,omitempty"`
	NewProduct            string     `json:"new_product,omitempty"`

	// Arrears delinquency (account_delinquent, account_delinquency_cleared).
	OverdueAmount    *int64     `json:"overdue_amount,omitempty,string"`
	OverdueInvoices  int        `json:"overdue_invoices,omitempty"`
	OverdueStartedAt *time.Time `json:"overdue_started_at,omitempty"`
	FromState        string     `json:"from_state,omitempty"`
	ToState          string     `json:"to_state,omitempty"`

	// A usage invoice's billing and collection (invoice_due, invoice_overdue,
	// payment_method_failed, payment_method_update_required,
	// invoice_collection_stopped); InvoiceID names it. CollectionMethod, on
	// invoice_due, records whether collection is automatic or invoiced.
	// RetriesLeft, on a subscription's payment issue, is how many more times
	// its renewal is retried on OpenRails' schedule; absent where a provider
	// retries.
	AmountDue        *int64                             `json:"amount_due,omitempty,string"`
	DueAt            *time.Time                         `json:"due_at,omitempty"`
	CollectionMethod billing.InvoiceCollectionMethod    `json:"collection_method,omitempty"`
	FailureCode      string                             `json:"failure_code,omitempty"`
	FailureReason    string                             `json:"failure_reason,omitempty"`
	DeclineOutcome   string                             `json:"decline_outcome,omitempty"`
	NextAttemptAt    *time.Time                         `json:"next_attempt_at,omitempty"`
	RetriesLeft      *int                               `json:"retries_left,omitempty"`
	RetryStatus      billing.NotificationRetryStatus    `json:"retry_status,omitempty"`
	RecoveryAction   billing.NotificationRecoveryAction `json:"recovery_action,omitempty"`

	// A watched balance went low or ran out (balance_low, balance_depleted):
	// what was available and owed in Currency as the crossing was seen, and
	// the low line it was judged at.
	AvailableAmount  *int64 `json:"available_amount,omitempty,string"`
	OwedAmount       *int64 `json:"owed_amount,omitempty,string"`
	LowBalanceAmount *int64 `json:"low_balance_amount,omitempty,string"`
	// What the customer owes reached its amount-due line (receivable_high):
	// AmountDue is what it owes in Currency, AmountDueLine the line.
	AmountDueLine *int64 `json:"amount_due_line,omitempty,string"`

	// Rail context on payment_method_failed. PSPID is the account a decline
	// came from when the fact names no payment, invoice or subscription that
	// does (a declined checkout).
	PSPID              billing.PSPID `json:"psp_id,omitzero"`
	Rail               billing.Rail  `json:"rail,omitempty"`
	RailSubscriptionID string        `json:"rail_subscription_id,omitempty"`
	TransactionID      string        `json:"transaction_id,omitempty"`

	// Quantity is the seats a subscription_changed notice's subscription has
	// from EffectiveAt; Amount is what the change charged now.
	Quantity *int `json:"quantity,omitempty"`

	// One-off purchase receipt (one_off_purchase_completed): what was bought,
	// the amount paid, the payment and, for an invoice, the invoice and its
	// number. A refund receipt (refund_completed) has the same fields:
	// Amount is what was refunded, PaymentID the refund and
	// RefundedPaymentID the charge it reverses; Voided is a charge canceled
	// before it settled, so the customer was not charged.
	Amount            *int64            `json:"amount,omitempty,string"`
	ProductName       string            `json:"product_name,omitempty"`
	PaymentMethod     string            `json:"payment_method,omitempty"`
	PaymentID         billing.PaymentID `json:"payment_id,omitzero"`
	RefundedPaymentID billing.PaymentID `json:"refunded_payment_id,omitzero"`
	Voided            bool              `json:"voided,omitempty"`
	InvoiceID         billing.InvoiceID `json:"invoice_id,omitzero"`
	InvoiceNumber     int64             `json:"invoice_number,omitempty"`

	// NoticeKind, on notice_updated and notice_resolved, is the kind of the
	// account-inbox notice the fact updates or resolves: the notice of that
	// kind about SubscriptionID, InvoiceID, or ProductID + NoticeID. An update
	// carries the notice's whole content.
	NoticeKind string `json:"notice_kind,omitempty"`
	// NoticeID, on notice_resolved for per-fact ongoing notices
	// (access_renewal_required, access_renewal_reminder), is the fact id
	// (without the ntf_ prefix) of the notice it withdraws.
	NoticeID string `json:"notice_id,omitempty"`

	// Access renewal discount context (access_renewal_required,
	// access_renewal_reminder): the attached discount's ID, duration
	// (forever, once, repeating), its billing cycles when repeating, and
	// effective claim deadline.
	DiscountID             billing.DiscountID       `json:"discount_id,omitzero"`
	DiscountDuration       billing.DiscountDuration `json:"discount_duration,omitempty"`
	DiscountDurationCycles *int                     `json:"discount_duration_cycles,omitempty"`
	DiscountExpiresAt      *time.Time               `json:"discount_expires_at,omitempty"`
}
