package billing

import (
	"encoding/json"
	"time"

	"github.com/open-rails/openrails/catalog"
)

// NotificationEvent is an immutable billing fact about a customer. OpenRails
// emails the customer those whose type the merchant's messages document turns
// on; applications may read any of them. Unknown kinds remain consumable.
type NotificationEvent struct {
	ID         NotificationID  `json:"id"`
	MerchantID MerchantID      `json:"merchant_id"`
	CustomerID CustomerID      `json:"customer_id"`
	EventType  string          `json:"event_type"`
	Data       json.RawMessage `json:"data"`
	CreatedAt  time.Time       `json:"created_at"`
	// ActionRequested describes the event when emitted, not current debt state.
	ActionRequested bool `json:"action_requested,omitempty"`
	// Optional marks ordinary successful-charge facts consumers skip by default.
	Optional bool `json:"optional,omitempty"`
}

// NotificationRetryStatus records the collection decision when a failure was
// observed. Unknown never promises an automatic retry.
type NotificationRetryStatus string

const (
	NotificationRetryScheduled             NotificationRetryStatus = "scheduled"
	NotificationRetryPaymentMethodRequired NotificationRetryStatus = "payment_method_required"
	NotificationRetryStopped               NotificationRetryStatus = "stopped"
	NotificationRetryUnknown               NotificationRetryStatus = "unknown"
)

// NotificationRecoveryAction identifies the customer action supported by the
// billing outcome. A customer message links it to the merchant profile's
// URLs; another reader supplies its own destination.
type NotificationRecoveryAction string

const (
	NotificationRecoveryUpdatePaymentMethod NotificationRecoveryAction = "update_payment_method"
	NotificationRecoveryResubscribe         NotificationRecoveryAction = "resubscribe"
	NotificationRecoveryAuthenticatePayment NotificationRecoveryAction = "authenticate_payment"
	NotificationRecoveryContactSupport      NotificationRecoveryAction = "contact_support"
)

// CustomerNotificationActionRequested classifies what the fact originally asked.
func CustomerNotificationActionRequested(kind string) bool {
	switch kind {
	case "payment_method_failed", "payment_method_update_required", "payment_authentication_required",
		"invoice_due", "invoice_overdue", "invoice_collection_stopped", "account_delinquent",
		"balance_low", "balance_depleted", "receivable_high", "access_renewal_required", "access_renewal_reminder":
		return true
	default:
		return false
	}
}

// CustomerNotificationOptional identifies routine charge confirmations.
func CustomerNotificationOptional(kind string, data NotificationData) bool {
	switch kind {
	case "subscription_renewed":
		return !data.DowngradeApplied
	case "one_off_purchase_completed", "usage_charged":
		return true
	default:
		return false
	}
}

// NotificationData is the typed payload every notification event writes:
// each event fills the fields it has and the rest are omitted. Money is an
// exact decimal string of Currency's native unit, ids are typed and
// timestamps are RFC3339 instants — the same rules as every other wire shape,
// so the JSONB round-trip never touches a float.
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
	Source    string     `json:"source,omitempty"`
	ProductID ProductID  `json:"product_id,omitzero"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	// AccessEnded distinguishes observed access loss from stopping recurrence.
	// A subscription_canceled fact may retain paid access until EndedAt.
	AccessEnded bool             `json:"access_ended,omitempty"`
	Currency    catalog.Currency `json:"currency,omitempty"`

	// Scheduled reprice / plan change (subscription_reprice_scheduled,
	// subscription_plan_change_scheduled).
	SubscriptionID   SubscriptionID   `json:"subscription_id,omitzero"`
	PriceMigrationID PriceMigrationID `json:"price_migration_id,omitzero"`
	FromPriceID      PriceID          `json:"from_price_id,omitzero"`
	FromProductID    ProductID        `json:"from_product_id,omitzero"`
	FromProductName  string           `json:"from_product_name,omitempty"`
	ToPriceID        PriceID          `json:"to_price_id,omitzero"`
	ToProductID      ProductID        `json:"to_product_id,omitzero"`
	ToProductName    string           `json:"to_product_name,omitempty"`
	OldAmount        *catalog.Decimal `json:"old_amount,omitempty"`
	NewAmount        *catalog.Decimal `json:"new_amount,omitempty"`
	EffectiveAt      *time.Time       `json:"effective_at,omitempty"`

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
	OverdueAmount    *catalog.Decimal `json:"overdue_amount,omitempty"`
	OverdueInvoices  int              `json:"overdue_invoices,omitempty"`
	OverdueStartedAt *time.Time       `json:"overdue_started_at,omitempty"`
	FromState        string           `json:"from_state,omitempty"`
	ToState          string           `json:"to_state,omitempty"`

	// A usage invoice's billing and collection (invoice_due, invoice_overdue,
	// payment_method_failed, payment_method_update_required,
	// invoice_collection_stopped); InvoiceID names it. CollectionMethod, on
	// invoice_due, records whether collection is automatic or invoiced.
	// RetriesLeft, on a subscription's payment issue, is how many more times
	// its renewal is retried on OpenRails' schedule; absent where a provider
	// retries.
	AmountDue        *catalog.Decimal           `json:"amount_due,omitempty"`
	DueAt            *time.Time                 `json:"due_at,omitempty"`
	CollectionMethod InvoiceCollectionMethod    `json:"collection_method,omitempty"`
	FailureCode      string                     `json:"failure_code,omitempty"`
	FailureReason    string                     `json:"failure_reason,omitempty"`
	DeclineOutcome   string                     `json:"decline_outcome,omitempty"`
	NextAttemptAt    *time.Time                 `json:"next_attempt_at,omitempty"`
	RetriesLeft      *int                       `json:"retries_left,omitempty"`
	RetryStatus      NotificationRetryStatus    `json:"retry_status,omitempty"`
	RecoveryAction   NotificationRecoveryAction `json:"recovery_action,omitempty"`

	// A watched balance went low or ran out (balance_low, balance_depleted):
	// what was available and owed in Currency as the crossing was seen, and
	// the low line it was judged at.
	AvailableAmount  *catalog.Decimal `json:"available_amount,omitempty"`
	OwedAmount       *catalog.Decimal `json:"owed_amount,omitempty"`
	LowBalanceAmount *catalog.Decimal `json:"low_balance_amount,omitempty"`
	// What the customer owes reached its amount-due line (receivable_high):
	// AmountDue is what it owes in Currency, AmountDueLine the line.
	AmountDueLine *catalog.Decimal `json:"amount_due_line,omitempty"`

	// Rail context on payment_method_failed. PSPID is the account a decline
	// came from when the fact names no payment, invoice or subscription that
	// does (a declined checkout).
	PSPID              PSPID  `json:"psp_id,omitzero"`
	Rail               Rail   `json:"rail,omitempty"`
	RailSubscriptionID string `json:"rail_subscription_id,omitempty"`
	TransactionID      string `json:"transaction_id,omitempty"`

	// Quantity is the seats a subscription_changed notice's subscription has
	// from EffectiveAt; Amount is what the change charged now.
	Quantity *int `json:"quantity,omitempty"`

	// One-off purchase receipt (one_off_purchase_completed): what was bought,
	// the amount paid, the payment and, for an invoice, the invoice and its
	// number. A refund receipt (refund_completed) has the same fields:
	// Amount is what was refunded, PaymentID the refund and
	// RefundedPaymentID the charge it reverses; Voided is a charge canceled
	// before it settled, so the customer was not charged.
	Amount            *catalog.Decimal `json:"amount,omitempty"`
	ProductName       string           `json:"product_name,omitempty"`
	PaymentMethod     string           `json:"payment_method,omitempty"`
	PaymentID         PaymentID        `json:"payment_id,omitzero"`
	RefundedPaymentID PaymentID        `json:"refunded_payment_id,omitzero"`
	Voided            bool             `json:"voided,omitempty"`
	InvoiceID         InvoiceID        `json:"invoice_id,omitzero"`
	InvoiceNumber     int64            `json:"invoice_number,omitempty"`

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
	DiscountID             DiscountID       `json:"discount_id,omitzero"`
	DiscountDuration       DiscountDuration `json:"discount_duration,omitempty"`
	DiscountDurationCycles *int             `json:"discount_duration_cycles,omitempty"`
	DiscountExpiresAt      *time.Time       `json:"discount_expires_at,omitempty"`
}
