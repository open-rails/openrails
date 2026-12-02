package intents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// PrepareEngineRenewalTerms qualifies the exact paid predecessor under the
// admission transaction's subscription lock. A current catalog row is never
// evidence of what this customer accepted. Missing/pruned/ambiguous custody or
// a payment-only completion cannot authorize another recurring charge.
func PrepareEngineRenewalTerms(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) (subscriptions.RenewalTerms, error) {
	var agreement subscriptions.RenewalTerms
	if d == nil || d.Pool() != nil || sub == nil || sub.CollectionPolicy != models.CollectionPolicyEngine || sub.CurrentPeriodEndsAt == nil {
		return agreement, fmt.Errorf("%w: engine agreement requires a locked current obligation", ErrRebillNotRetryable)
	}
	rows, err := d.Gen(ctx).ListPaidEngineAgreementsAtBoundary(ctx, gen.ListPaidEngineAgreementsAtBoundaryParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, PeriodEnd: *sub.CurrentPeriodEndsAt})
	if err != nil {
		return agreement, err
	}
	if len(rows) != 1 {
		return agreement, fmt.Errorf("%w: engine paid agreement is missing or ambiguous", ErrRebillNotRetryable)
	}
	op := rows[0]
	var accepted subscriptions.InitialMembershipTerms
	var payment gen.BillingPayment
	switch op.IntentType {
	case subscriptions.TypeInitialMembership:
		if err := ValidateInitialMembershipTerminal(op); err != nil {
			return agreement, fmt.Errorf("%w: %w", ErrRebillNotRetryable, err)
		}
		p, err := subscriptions.DecodeInitialMembershipPayload(op)
		if err != nil {
			return agreement, fmt.Errorf("%w: %w", ErrRebillNotRetryable, err)
		}
		if p.Terms.CollectionPolicy != models.CollectionPolicyEngine || op.Origin != string(OriginUser) || op.Actor == nil || *op.Actor != p.Terms.CustomerID.String() {
			return agreement, fmt.Errorf("%w: engine initial agreement lacks its customer acceptance", ErrRebillNotRetryable)
		}
		accepted = p.Terms
		agreement = subscriptions.RenewalTerms{PSPID: accepted.PSPID, SubscriptionID: accepted.SubscriptionID, CustomerID: accepted.CustomerID, FromPriceID: accepted.PriceID, FromProductID: accepted.ProductID, PriceID: accepted.PriceID, ProductID: accepted.ProductID, ProductName: accepted.ProductName, Quantity: accepted.Quantity, Amount: accepted.RecurringAmount, Currency: accepted.Currency, PeriodStart: accepted.PeriodStart, PeriodEnd: accepted.PeriodEnd, AccessDurationHours: accepted.AccessDurationHours, RecurringIntervalMonths: accepted.RecurringIntervalMonths, CalendarAnchor: accepted.CalendarAnchor, CalendarAccessDefault: accepted.CalendarAccessDefault}
		payment, err = d.Gen(ctx).GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: op.MerchantID, ID: accepted.PaymentID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return agreement, fmt.Errorf("%w: paid agreement payment is missing", ErrRebillNotRetryable)
			}
			return agreement, err
		}
		if kind, err := payments.BillKind(ctx, d.Gen(ctx), op.MerchantID, payment.ID); err != nil || kind != payments.AttemptInitial {
			return agreement, errors.Join(fmt.Errorf("%w: engine predecessor is not its initial payment", ErrRebillNotRetryable), err)
		}
	case subscriptions.TypeSubscriptionCollection:
		if err := ValidateSubscriptionCollectionTerminal(op); err != nil {
			return agreement, fmt.Errorf("%w: %w", ErrRebillNotRetryable, err)
		}
		p, err := subscriptions.DecodeSubscriptionCollectionPayload(op)
		if err != nil {
			return agreement, fmt.Errorf("%w: %w", ErrRebillNotRetryable, err)
		}
		agreement = p.Renewal
		receipt, _, err := LoadCollectedReceipt(op)
		if err != nil {
			return agreement, fmt.Errorf("%w: %w", ErrRebillNotRetryable, err)
		}
		payment, err = d.Gen(ctx).GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: op.MerchantID, PspID: op.PspID, Channel: string(models.ChannelRail), Rail: &op.Rail, TransactionID: receipt.TransactionID()})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return agreement, fmt.Errorf("%w: paid agreement payment is missing", ErrRebillNotRetryable)
			}
			return agreement, err
		}
		accepted = subscriptions.InitialMembershipTerms{PaymentID: payment.ID, PSPID: p.Instrument.PSPID, SubscriptionID: agreement.SubscriptionID, CustomerID: agreement.CustomerID, PriceID: agreement.PriceID, ProductID: agreement.ProductID, Amount: agreement.Amount, RecurringAmount: agreement.Amount, Currency: agreement.Currency}
		if kind, err := payments.BillKind(ctx, d.Gen(ctx), op.MerchantID, payment.ID); err != nil || kind != payments.AttemptRenewal {
			return agreement, errors.Join(fmt.Errorf("%w: engine predecessor is not a recurring payment", ErrRebillNotRetryable), err)
		}
	case payments.TypeNMISale:
		agreement, payment, err = invoiceAgreement(ctx, d, sub, op)
		if err != nil {
			return agreement, err
		}
	default:
		return agreement, fmt.Errorf("%w: engine predecessor is not an accepted membership operation", ErrRebillNotRetryable)
	}
	receipt, paid, err := LoadCollectedReceipt(op)
	if err != nil {
		return agreement, fmt.Errorf("%w: %w", ErrRebillNotRetryable, err)
	}
	if !paid {
		return agreement, fmt.Errorf("%w: engine predecessor has no paid receipt", ErrRebillNotRetryable)
	}
	observed, err := models.PaymentFromGen(payment)
	if err != nil {
		return agreement, fmt.Errorf("%w: %w", ErrRebillNotRetryable, err)
	}
	if _, moneyOnly := observed.Metadata["refund_review"]; moneyOnly {
		return agreement, fmt.Errorf("%w: payment-only completion is not a recurring agreement", ErrRebillNotRetryable)
	}
	if op.IntentType == payments.TypeNMISale {
		if observed.TransactionID != receipt.TransactionID() || observed.Rail != models.Rail(op.Rail) {
			return agreement, fmt.Errorf("%w: invoice payment contradicts its receipt", ErrRebillNotRetryable)
		}
	} else if err := subscriptions.ValidateInitialMembershipPayment(accepted, observed, models.Rail(op.Rail), receipt.TransactionID()); err != nil {
		return agreement, fmt.Errorf("%w: %w", ErrRebillNotRetryable, err)
	}
	terms, err := subscriptions.PrepareRenewalTerms(ctx, d, sub, now, &agreement)
	if errors.Is(err, subscriptions.ErrEngineAgreementMismatch) {
		return terms, fmt.Errorf("%w: %w", ErrRebillNotRetryable, err)
	}
	return terms, err
}

// invoiceAgreement uses the paid invoice's frozen recurring line. A checkout
// sale identifies the session that issued the invoice.
func invoiceAgreement(ctx context.Context, d *db.DB, sub *models.Subscription, op gen.BillingProviderIntent) (subscriptions.RenewalTerms, gen.BillingPayment, error) {
	var agreement subscriptions.RenewalTerms
	var payment gen.BillingPayment
	if err := ValidateNMISaleTerminal(op); err != nil {
		return agreement, payment, fmt.Errorf("%w: %w", ErrRebillNotRetryable, err)
	}
	p, err := payments.DecodeNMISalePayload(op)
	if err != nil || !p.Recurring || op.Origin != string(OriginUser) || p.UserID != sub.CustomerID.String() {
		return agreement, payment, fmt.Errorf("%w: engine predecessor lacks its customer's recurring payment", ErrRebillNotRetryable)
	}
	q := d.Gen(ctx)
	invoiceID := p.InvoiceID
	if p.CheckoutSessionID != uuid.Nil {
		session, err := q.GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: sub.MerchantID, ID: p.CheckoutSessionID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return agreement, payment, err
		}
		if err != nil || session.Status != string(billing.CheckoutSessionComplete) || session.CustomerID != sub.CustomerID ||
			session.InvoiceID == nil || session.PaymentID == nil || *session.PaymentID != p.PaymentID {
			return agreement, payment, fmt.Errorf("%w: checkout does not prove its initial payment and invoice", ErrRebillNotRetryable)
		}
		invoiceID = *session.InvoiceID
	}
	line, err := q.GetInvoiceLineBySubscription(ctx, gen.GetInvoiceLineBySubscriptionParams{MerchantID: sub.MerchantID, InvoiceID: invoiceID, SubscriptionID: sub.ID})
	if err != nil {
		return agreement, payment, fmt.Errorf("%w: %w", ErrRebillNotRetryable, err)
	}
	invoice, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: sub.MerchantID, ID: invoiceID})
	if err != nil {
		return agreement, payment, fmt.Errorf("%w: %w", ErrRebillNotRetryable, err)
	}
	if line.InvoiceID != invoice.ID || line.PriceID == nil || line.ProductID == nil || invoice.CompletedAt == nil || invoice.PaymentID == nil || *invoice.PaymentID != p.PaymentID || (line.BillingIntervalHours == nil && line.BillingIntervalMonths == nil) || invoice.CustomerID != sub.CustomerID {
		return agreement, payment, fmt.Errorf("%w: invoice line contradicts its subscription", ErrRebillNotRetryable)
	}
	if p.CheckoutSessionID != uuid.Nil && (invoice.Origin != string(billing.InvoiceOriginCheckout) ||
		invoice.CheckoutSessionID == nil || *invoice.CheckoutSessionID != p.CheckoutSessionID) {
		return agreement, payment, fmt.Errorf("%w: the paid invoice contradicts its checkout", ErrRebillNotRetryable)
	}
	if payment, err = q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: op.MerchantID, ID: p.PaymentID}); err != nil {
		return agreement, payment, fmt.Errorf("%w: paid agreement payment is missing", ErrRebillNotRetryable)
	}
	if payment.InvoiceID == nil || *payment.InvoiceID != invoice.ID || payment.Amount != invoice.Total || payment.ReversalKind != nil ||
		invoice.Origin != string(billing.InvoiceOriginCheckout) && invoice.Origin != string(billing.InvoiceOriginMerchant) {
		return agreement, payment, fmt.Errorf("%w: invoice payment contradicts its invoice", ErrRebillNotRetryable)
	}
	var access *int
	if line.AccessDurationHours != nil {
		hours := int(*line.AccessDurationHours)
		access = &hours
	}
	start := *invoice.CompletedAt
	end := start
	if line.BillingIntervalMonths != nil {
		end, err = calendarutil.NextBoundary(start, start, int(*line.BillingIntervalMonths))
		if err != nil {
			return agreement, payment, err
		}
	} else {
		end = start.Add(time.Duration(*line.BillingIntervalHours) * time.Hour)
	}
	agreement = subscriptions.RenewalTerms{PSPID: *op.PspID, SubscriptionID: sub.ID, CustomerID: invoice.CustomerID, FromPriceID: *line.PriceID, FromProductID: *line.ProductID,
		PriceID: *line.PriceID, ProductID: *line.ProductID, ProductName: line.Description, Quantity: models.DerefIntPtr(line.Quantity), Amount: line.Amount, Currency: invoice.Currency,
		PeriodStart: start, PeriodEnd: end, AccessDurationHours: access}
	if len(line.CreditGrant) > 0 && string(line.CreditGrant) != "null" {
		if err := json.Unmarshal(line.CreditGrant, &agreement.CreditGrant); err != nil {
			return agreement, payment, fmt.Errorf("%w: invoice credit promise is unreadable: %w", ErrRebillNotRetryable, err)
		}
	}
	if line.BillingIntervalMonths != nil {
		agreement.RecurringIntervalMonths, agreement.CalendarAnchor = new(int(*line.BillingIntervalMonths)), &start
		agreement.CalendarAccessDefault = access == nil
		if agreement.CalendarAccessDefault {
			agreement.AccessDurationHours = new(int(end.Sub(start) / time.Hour))
		}
	}
	return agreement, payment, nil
}
