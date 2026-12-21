package observed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/invoiceevent"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/servicelog"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// Record writes verified bill and payment facts in the caller's transaction.
// It never charges a provider or changes subscription access. The caller must
// retain rejected observations for reconciliation rather than acknowledge loss.
func Record(ctx context.Context, d *db.DB, bill Bill, now time.Time) (Result, error) {
	var result Result
	if d == nil {
		return result, errors.New("observed bill requires a transaction")
	}
	tx, ok := d.Qx(ctx).(pgx.Tx)
	if !ok {
		return result, errors.New("observed bill requires a transaction-bound database")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return result, err
	}
	if err := validate(bill); err != nil {
		return result, err
	}
	now = now.UTC()
	q := d.Gen(ctx)
	if err := verifyExecution(ctx, q, mid.UUID(), bill); err != nil {
		return result, err
	}
	if bill.ExistingInvoiceID != nil {
		if result.Invoice, _, err = admit(ctx, q, mid.UUID(), bill, now); err != nil {
			return result, err
		}
	} else {
		if err := q.LockProviderBillIdentity(ctx, gen.LockProviderBillIdentityParams{MerchantID: mid.String(), PspID: bill.PSPID.String(), SourceKind: bill.SourceKind, SourceKey: bill.SourceKey}); err != nil {
			return result, err
		}
		result.Invoice, err = q.GetInvoiceBySource(ctx, gen.GetInvoiceBySourceParams{MerchantID: mid.UUID(), PspID: bill.PSPID, SourceKind: bill.SourceKind, SourceKey: bill.SourceKey})
		switch {
		case err == nil:
			if err := sameBill(ctx, q, result.Invoice, bill); err != nil {
				return result, err
			}
		case errors.Is(err, pgx.ErrNoRows):
			if result.Invoice, result.Created, err = admit(ctx, q, mid.UUID(), bill, now); err != nil {
				return result, err
			}
		default:
			return result, err
		}
		if result.Invoice.Total != bill.Total {
			return result, ErrConflict
		}
	}
	if result.Invoice.CustomerID != bill.CustomerID || result.Invoice.Currency != bill.Currency || result.Invoice.CollectionOwner != bill.Owner || result.Invoice.PspID == nil || *result.Invoice.PspID != bill.PSPID {
		return result, ErrConflict
	}
	if bill.Payment != nil {
		payment := *bill.Payment
		payment.InvoiceID = &result.Invoice.ID
		payment.PspID = &bill.PSPID
		if payment.ID == uuid.Nil {
			payment.ID = uuidutil.NewV7()
		}
		if payment.CreatedAt.IsZero() {
			payment.CreatedAt = now
		}
		if payment.OccurredAt.IsZero() {
			payment.OccurredAt = now
		}
		// The bill's clock, so the books' start it may record is by it.
		svc := payments.NewPaymentService(d, clockwork.NewFakeClockAt(now))
		result.PaymentCreated, err = svc.CreateIfNotExists(db.WithPSPID(ctx, bill.PSPID), &payment)
		if err != nil {
			return result, fmt.Errorf("record observed payment: %w", err)
		}
		if !result.PaymentCreated {
			stored, err := svc.GetByPSPTransactionID(db.WithPSPID(ctx, bill.PSPID), payments.RailOf(&payment), payment.TransactionID)
			if err != nil {
				return result, err
			}
			if !samePayment(stored, &payment) {
				if !bill.AttachCustomerPayment {
					return result, ErrConflict
				}
				stored, err = attachCustomerPayment(ctx, q, stored, &payment, now)
				if err != nil {
					return result, err
				}
			}
			payment = *stored
		}
		result.Payment = &payment
	}
	if err := recordExecution(ctx, q, mid.UUID(), bill, result, now); err != nil {
		return result, err
	}
	captured, err := q.ObservedInvoiceCaptured(ctx, gen.ObservedInvoiceCapturedParams{MerchantID: mid.UUID(), InvoiceID: result.Invoice.ID})
	if err != nil {
		return result, err
	}
	if err := recordObservedIncidents(ctx, q, mid.UUID(), bill, result, captured, now); err != nil {
		return result, err
	}
	if !bill.Settled {
		return result, nil
	}
	// A provider that settled without cash proved it; cash is its payments.
	cash := bill.SettlementSource == "cash"
	if cash && captured < bill.Total {
		return result, errors.New("settled provider bill lacks verified cash")
	}
	// A late receipt retains a closed invoice's disposition. It never revives an
	// expired/canceled purchase or a voided subscription obligation; an
	// invoice another bill still owes part of completes with that bill.
	if result.Invoice.Status != "open" && result.Invoice.Status != "processing" || cash && captured < result.Invoice.Total {
		return result, nil
	}
	var paymentID *uuid.UUID
	if result.Payment != nil {
		paymentID = &result.Payment.ID
	}
	if paymentID == nil {
		paymentID = result.Invoice.PaymentID
	}
	if result.Invoice.Number == nil {
		return result, fmt.Errorf("observed invoice %s has no number", result.Invoice.ID)
	}
	n, err := q.SetInvoicePaid(ctx, gen.SetInvoicePaidParams{MerchantID: mid.UUID(), ID: result.Invoice.ID, PaymentID: paymentID, Now: now})
	if err != nil {
		return result, err
	}
	result.Completed = n == 1
	if result.Completed {
		before := result.Invoice
		result.Invoice.Status, result.Invoice.PaymentStatus = "paid", "succeeded"
		result.Invoice.PaymentID = paymentID
		if result.Invoice.SubscriptionID != nil {
			if err := subscriptionlog.SupersedeUnsubmittedManualRebill(ctx, q, mid.UUID(), *result.Invoice.SubscriptionID, &result.Invoice.ID, uuid.Nil, "target invoice paid", now); err != nil {
				return result, err
			}
		}
		if err := invoiceevent.Enqueue(ctx, q, &result.Invoice, "invoice.paid", now, hostevents.Invoice{Number: result.Invoice.Number, SettlementSource: bill.SettlementSource}); err != nil {
			return result, err
		}
		if err := notificationinbox.ResolveInvoice(ctx, d, before); err != nil {
			return result, err
		}
		if err := servicelog.Record(ctx, q, mid.UUID(), result.Invoice.ID, nil); err != nil {
			return result, err
		}
		if bill.Kind == "renewal" && bill.SourceKind != SourceHistory && !bill.Restores {
			if err := entitlements.RollCompsPastPaidRenewal(ctx, tx, result.Invoice, now); err != nil {
				return result, fmt.Errorf("roll comps for paid renewal %s: %w", result.Invoice.ID, err)
			}
		}
	}
	result.Invoice, err = q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: result.Invoice.ID})
	return result, err
}

// attachCustomerPayment moves the existing capture, retiring its purchase bill
// in the same transaction as settlement of the proven subscription bill.
func attachCustomerPayment(ctx context.Context, q *gen.Queries, stored, target *gen.BillingPayment, now time.Time) (*gen.BillingPayment, error) {
	if stored.InvoiceID == nil || stored.SubscriptionID != nil || target.SubscriptionID == nil ||
		stored.CustomerID != target.CustomerID || stored.Amount != target.Amount || stored.Currency != target.Currency ||
		!payments.IsCharge(stored) || !stored.OccurredAt.Equal(target.OccurredAt.Truncate(time.Microsecond)) {
		return nil, ErrConflict
	}
	old, err := q.VoidCustomerPaymentBill(ctx, gen.VoidCustomerPaymentBillParams{
		MerchantID: stored.MerchantID, ID: *stored.InvoiceID, PaymentID: &stored.ID,
		SourceKind: SourceCustomerPayment, SourceKey: stored.TransactionID, Now: now,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	moved, err := q.MoveCustomerPaymentBillPayments(ctx, gen.MoveCustomerPaymentBillPaymentsParams{
		MerchantID: stored.MerchantID, OldInvoiceID: stored.InvoiceID, InvoiceID: target.InvoiceID, SubscriptionID: target.SubscriptionID, PaymentID: stored.ID,
	})
	if err != nil {
		return nil, err
	}
	var capture *gen.BillingPayment
	for _, p := range moved {
		before := p
		before.InvoiceID, before.SubscriptionID = stored.InvoiceID, nil
		if err := payments.LogChanged(ctx, q, &before, &p); err != nil {
			return nil, err
		}
		if p.ID == stored.ID {
			capture = &p
		}
	}
	if capture == nil {
		return nil, ErrConflict
	}
	if err := q.MoveCustomerPaymentAttempt(ctx, gen.MoveCustomerPaymentAttemptParams{
		MerchantID: stored.MerchantID, PaymentID: &stored.ID, OldInvoiceID: stored.InvoiceID,
		InvoiceID: target.InvoiceID, SubscriptionID: target.SubscriptionID,
	}); err != nil {
		return nil, err
	}
	if err := invoiceevent.Enqueue(ctx, q, &old, "invoice.voided", now, hostevents.Invoice{}); err != nil {
		return nil, err
	}
	return capture, nil
}

// Overpaid prefixes the charge.unexpected subject of a provider-run bill
// charged more than its total.
const Overpaid = "overpaid:"

func recordObservedIncidents(ctx context.Context, q *gen.Queries, mid uuid.UUID, bill Bill, result Result, captured int64, now time.Time) error {
	// A subscription's overpaid bill is converge's (drift.duplicate_billing
	// "charge"): one incident per cause.
	if bill.SubscriptionID == nil && captured > result.Invoice.Total {
		evidence, _ := json.Marshal(map[string]any{"invoice_id": billing.InvoiceID(result.Invoice.ID).String(), "currency": bill.Currency,
			"billed_amount": strconv.FormatInt(result.Invoice.Total, 10), "captured_amount": strconv.FormatInt(captured, 10)})
		action := "Review the distinct captured payments and refund any excess; do not collect this invoice again."
		key := "order:" + result.Invoice.ID.String()
		if _, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: mid, PSP: &bill.PSPID, Type: incidents.ChargeUnexpected, Subject: Overpaid + key,
			Action: action, Evidence: evidence}, incidents.Item{Key: key, Body: evidence}); err != nil {
			return err
		}
	}
	if !result.PaymentCreated || bill.SubscriptionID == nil {
		return nil
	}
	sub, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid, ID: *bill.SubscriptionID})
	if err != nil {
		return err
	}
	terminal := models.EndReason(models.DerefStr(sub.EndReason)).Terminal()
	canceled := incidents.EffectiveCancelAt(sub.Status == "ended", sub.StartedAt, sub.CanceledAt, sub.EndedAt)
	// An engine charge after cancellation is its collection's; this
	// names the provider's. Only charges within the 180-day refund window
	// raise an actionable refund review.
	if !(sub.Status == "ended" || sub.CancelAtPeriodEnd) || canceled == nil || !result.Payment.OccurredAt.After(*canceled) || bill.Restores || bill.Owner == OwnerEngine || !terminal ||
		!incidents.WithinRefundWindow(result.Payment.OccurredAt, now) {
		return nil
	}
	endReason := models.DerefStr(sub.EndReason)
	ev := map[string]any{
		"customer_id":     billing.CustomerID(result.Payment.CustomerID).String(),
		"subscription_id": billing.SubscriptionID(*bill.SubscriptionID).String(),
		"payment_id":      billing.PaymentID(result.Payment.ID).String(),
		"invoice_id":      billing.InvoiceID(result.Invoice.ID).String(),
		"amount":          strconv.FormatInt(result.Payment.Amount, 10),
		"currency":        result.Payment.Currency,
		"charged_at":      result.Payment.OccurredAt.UTC().Format(time.RFC3339),
		"end_reason":      endReason,
	}
	recommend.RefundChargeOffer(billing.PaymentID(result.Payment.ID), 0, billing.RefundChargedAfterCancel).Apply(ev)
	if validCanceled := incidents.ValidCanceledAt(sub.StartedAt, sub.CanceledAt); validCanceled != nil {
		ev["canceled_at"] = validCanceled.UTC().Format(time.RFC3339)
	}
	if sub.EndedAt != nil {
		ev["ended_at"] = sub.EndedAt.UTC().Format(time.RFC3339)
	}
	if sub.RailSubscriptionID != nil && *sub.RailSubscriptionID != "" {
		ev["rail_subscription_id"] = *sub.RailSubscriptionID
	}
	if result.Payment.TransactionID != "" {
		ev["transaction_id"] = result.Payment.TransactionID
	}
	var scheduleActive *bool
	if sub.DeletionScheduledAt != nil {
		active := true
		scheduleActive = &active
		ev["schedule_active"] = true
	}
	evidence, _ := json.Marshal(ev)
	action := incidents.ChargeAfterCancelAction(result.Payment.Amount, result.Payment.Currency, result.Payment.OccurredAt, canceled, endReason, scheduleActive)
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: mid, PSP: &bill.PSPID, Type: incidents.PullChargeAfterCancel,
		Subject: "payment:" + result.Payment.ID.String(), Action: action, Evidence: evidence})
	return err
}

func validate(b Bill) error {
	if err := validateHeader(b); err != nil {
		return err
	}
	if err := validateLines(b); err != nil {
		return err
	}
	if err := validateSettlement(b); err != nil {
		return err
	}
	return validatePayment(b)
}

func validateHeader(b Bill) error {
	if b.PSPID == uuid.Nil || b.CustomerID == uuid.Nil || len(b.SourceKind) > 128 || len(b.SourceKey) > 512 || len(b.ProviderReference) > 512 || b.Total < 0 || b.CreditedAmount < 0 || b.CreditedAmount > b.Total {
		return errors.New("provider bill identity or amount is invalid")
	}
	if b.Owner != OwnerEngine && b.Owner != OwnerProvider && b.Owner != OwnerNMISchedule {
		return errors.New("provider bill collection owner is invalid")
	}
	if b.Payment != nil && payments.RailOf(b.Payment) == models.RailSolana {
		if err := moneyutil.ValidateCurrency(b.Currency); err != nil {
			return err
		}
	} else if err := moneyutil.RequireFiatCurrency(b.Currency); err != nil {
		return err
	}
	if b.Currency != moneyutil.NormalizeCurrency(b.Currency) {
		return errors.New("provider bill currency must be canonical")
	}
	switch b.Kind {
	case "purchase":
		if b.SubscriptionID != nil {
			return errors.New("purchase bill cannot name a subscription")
		}
	case "initial", "renewal", "adjustment", KindUnknown:
		if b.SubscriptionID == nil || *b.SubscriptionID == uuid.Nil || b.PeriodStart.IsZero() || !b.PeriodEnd.After(b.PeriodStart) {
			return errors.New("subscription bill requires verified subscription and service period")
		}
	default:
		return errors.New("provider bill kind is invalid")
	}
	if b.ExistingInvoiceID == nil && (strings.TrimSpace(b.SourceKind) == "" || strings.TrimSpace(b.SourceKey) == "") {
		return errors.New("provider bill identity is invalid")
	}
	return nil
}

func validateLines(b Bill) error {
	if len(b.Lines) == 0 || len(b.Lines) > 100 {
		return errors.New("provider bill requires between one and one hundred frozen lines")
	}
	var sum int64
	for _, l := range b.Lines {
		net, err := validateLine(l)
		if err != nil {
			return err
		}
		if net > 0 && sum > math.MaxInt64-net || net < 0 && sum < math.MinInt64-net {
			return errors.New("provider bill total overflow")
		}
		sum += net
	}
	if sum != b.Total {
		return errors.New("provider bill lines do not match its frozen total")
	}
	return nil
}

func validateLine(l Line) (int64, error) {
	if l.ProviderAccessDefault && l.AccessDurationHours != nil {
		return 0, errors.New("provider-default access contradicts an explicit hourly duration")
	}
	if l.BillingIntervalMonths != nil && (l.BillingIntervalHours != nil || *l.BillingIntervalMonths < 1 || *l.BillingIntervalMonths > 1200) {
		return 0, errors.New("provider line calendar cadence is invalid")
	}
	if strings.TrimSpace(l.Description) == "" || l.Quantity != nil && (*l.Quantity < 1 || *l.Quantity > math.MaxInt32) || l.UnitAmount < 0 || l.Amount < 0 && l.Source != "provider_adjustment" {
		return 0, errors.New("invalid provider bill line")
	}
	if l.DiscountAmount < 0 || (l.Amount >= 0 && l.DiscountAmount > l.Amount) || (l.Amount < 0 && l.DiscountAmount != 0) {
		return 0, errors.New("invalid provider bill line discount")
	}
	if l.TaxAmount < 0 {
		return 0, errors.New("invalid provider bill line tax")
	}
	// A catalog line names its product; an imported sale whose price its
	// source never recorded names no price.
	if l.Source == "" && l.ProductID == nil {
		return 0, errors.New("catalog bill line requires its product")
	}
	if l.Source != "" && (l.PriceID != nil || l.ProductID != nil || l.Ownership != "" || l.ClaimKey != "") {
		return 0, errors.New("provider adjustment must not pretend to be a catalog line")
	}
	return l.Amount - l.DiscountAmount + l.TaxAmount, nil
}

func validateSettlement(b Bill) error {
	if b.Settled {
		switch b.SettlementSource {
		case "cash", "credit", "out_of_band", "mixed":
			return nil
		default:
			return errors.New("verified settlement source is required")
		}
	}
	if b.SettlementSource != "" {
		return errors.New("unsettled bill contains settlement facts")
	}
	return nil
}

func validatePayment(b Bill) error {
	p := b.Payment
	if p == nil {
		return nil
	}
	if p.CustomerID != b.CustomerID || p.PspID != nil && *p.PspID != b.PSPID || p.Currency != b.Currency || p.Amount <= 0 || !payments.IsCharge(p) || payments.StatusOf(p) != "" || p.Channel == string(models.ChannelManual) || p.TransactionID == "" || !sameID(p.SubscriptionID, b.SubscriptionID) {
		return errors.New("bill payment must be an actual scoped positive capture")
	}
	return nil
}

func sameID(a, b *uuid.UUID) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }
func samePayment(a, b *gen.BillingPayment) bool {
	return sameID(a.InvoiceID, b.InvoiceID) && sameID(a.SubscriptionID, b.SubscriptionID) && sameID(a.PspID, b.PspID) && a.CustomerID == b.CustomerID && a.Amount == b.Amount && a.Currency == b.Currency && payments.RailOf(a) == payments.RailOf(b) && a.TransactionID == b.TransactionID && payments.IsCharge(a)
}
