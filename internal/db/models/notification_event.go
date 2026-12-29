package models

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// NotificationEventType represents the type of notification event
type NotificationEventType string

const (
	// Subscription lifecycle notifications
	NotificationSubscriptionStarted NotificationEventType = "subscription_started"
	NotificationSubscriptionRenewed NotificationEventType = "subscription_renewed"
	NotificationSubscriptionEnded   NotificationEventType = "subscription_ended"
	// Recurrence stopped; paid access may remain. This is distinct from access loss.
	NotificationSubscriptionCanceled NotificationEventType = "subscription_canceled"

	// Payment method notifications
	NotificationPaymentMethodFailed         NotificationEventType = "payment_method_failed"
	NotificationPaymentMethodAutoUpdated    NotificationEventType = "payment_method_auto_updated"
	NotificationPaymentMethodUpdateRequired NotificationEventType = "payment_method_update_required"
	// The bank asks the customer to authenticate a renewal's payment: its
	// invoice (data.invoice_id) awaits them.
	NotificationPaymentAuthenticationRequired NotificationEventType = "payment_authentication_required"

	// One-off payment notifications
	NotificationOneOffPurchaseCompleted NotificationEventType = "one_off_purchase_completed" // a one-off purchase's receipt

	// A refund of the customer's payment settled: its receipt (data.amount
	// refunded, payment_id the refund, refunded_payment_id the charge, the
	// invoice and what it bought). One per refund.
	NotificationRefundCompleted NotificationEventType = "refund_completed"

	// A usage invoice's collection stopped: nothing is canceled and the debt
	// stands. data.reason is schedule_exhausted (we gave up) or non_recoverable
	// (the issuer withdrew the mandate).
	NotificationInvoiceCollectionStopped NotificationEventType = "invoice_collection_stopped"

	// Arrears delinquency: the debt outlived the merchant's grace window.
	// Nothing is canceled or withdrawn; OpenRails refuses new spend and tells
	// the host, which owns any shutoff.
	NotificationAccountDelinquent        NotificationEventType = "account_delinquent"
	NotificationAccountDelinquencyClosed NotificationEventType = "account_delinquency_cleared"

	// The customer revoked its agreement to be charged for usage in a
	// currency (data.currency, effective_at; amount_due and invoice_id: what it
	// still owes, which it pays itself).
	NotificationAgreementRevoked NotificationEventType = "agreement_revoked"
	// A usage invoice charged under the customer's collection agreement: its
	// receipt (data.invoice_id, amount, currency, payment_id).
	NotificationUsageCharged NotificationEventType = "usage_charged"

	// A watched balance reached its low line, or its capacity reached zero:
	// once per crossing (data.currency, available_amount, owed_amount,
	// low_balance_amount).
	NotificationBalanceLow      NotificationEventType = "balance_low"
	NotificationBalanceDepleted NotificationEventType = "balance_depleted"
	// What the customer owes reached its amount-due line: once per crossing
	// (data.currency, amount_due, amount_due_line).
	NotificationReceivableHigh NotificationEventType = "receivable_high"

	// A usage invoice with an amount due, and one past its due date.
	NotificationInvoiceDue     NotificationEventType = "invoice_due"
	NotificationInvoiceOverdue NotificationEventType = "invoice_overdue"

	// Fired when a subscription reprice is scheduled, not applied: the
	// card-network-required advance notice of a recurring amount change.
	NotificationSubscriptionRepriceScheduled NotificationEventType = "subscription_reprice_scheduled"

	// Fired when a plan migration is scheduled; distinct from
	// reprice_scheduled because the plan itself changes, not just the amount.
	NotificationSubscriptionPlanChangeScheduled NotificationEventType = "subscription_plan_change_scheduled"

	// Staff changed a subscription at the customer's request: its receipt
	// (amount charged now, if any) and the plan and seats from effective_at.
	NotificationSubscriptionChanged NotificationEventType = "subscription_changed"

	// Advance notice that an active subscription will renew at period_ends_at
	// (data.amount, currency, period_ends_at, billing_interval_months or
	// billing_interval_hours, reason "annual" or "upcoming"). One per period.
	NotificationSubscriptionRenewalUpcoming NotificationEventType = "subscription_renewal_upcoming"

	// Duplicate billing resolved with prepaid credit on the kept subscription's
	// customer (data.amount, currency, resolution_id, subscription_id, product_name).
	NotificationDuplicateBillingResolved NotificationEventType = "duplicate_billing_resolved"

	// Customer's free or transitional access to a product ends on ended_at;
	// subscribing before then keeps access (and applies any attached
	// grandfathered discount automatically at checkout).
	NotificationAccessRenewalRequired NotificationEventType = "access_renewal_required"

	// Final reminder sent automatically within 48 hours of ended_at when an
	// access_renewal_required notice is still open and the customer has not
	// subscribed.
	NotificationAccessRenewalReminder NotificationEventType = "access_renewal_reminder"
)

// NotificationEvent is a customer billing fact written in the domain transaction.
type NotificationEvent struct {
	ID         uuid.UUID
	MerchantID uuid.UUID
	CustomerID uuid.UUID
	EventType  NotificationEventType
	Data       NotificationData
	CreatedAt  time.Time
	// Ongoing marks a notice of state that holds as it is recorded (a renewal
	// in dunning, a card asked for): the account inbox takes its content now
	// even when its fact and email were recorded before. Never stored.
	Ongoing bool
}

func (n *NotificationEvent) DataJSONB() ([]byte, error) { return json.Marshal(n.Data) }
