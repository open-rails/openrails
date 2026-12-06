package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/invoices/invoiceevent"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Settle creates the invoice in the verified provider result's transaction.
func (s *Service) Settle(ctx context.Context, d *db.DB, id uuid.UUID, charge *invoices.Charge) (invoices.Outcome, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return "", err
	}
	q := d.Gen(ctx)
	row, err := q.GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: mid.UUID(), ID: id})
	if err != nil {
		return "", err
	}
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
		MerchantID: mid.UUID(), ID: row.CustomerID,
	}); err != nil {
		return "", err
	}
	row, err = q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: mid.UUID(), ID: id})
	if err != nil {
		return "", err
	}
	if charge == nil || charge.PaymentID == uuid.Nil || row.Total == nil || charge.Amount != *row.Total || !strings.EqualFold(charge.Currency, models.DerefStr(row.Currency)) {
		return "", fmt.Errorf("checkout %s charge contradicts frozen terms", id)
	}
	now := s.now()
	if row.Status == string(billing.CheckoutSessionComplete) && row.InvoiceID != nil {
		outcome, err := s.deps.invoices.SettleCheckoutInvoice(ctx, d, *row.InvoiceID, charge)
		if err != nil {
			return "", err
		}
		return outcome, recordAttemptReceipt(ctx, q, row, charge, now)
	}
	if row.Status == string(billing.CheckoutSessionOpen) && row.PaymentStatus != string(billing.PaymentIntentProcessing) && !row.ExpiresAt.After(now) {
		if _, err := expire(ctx, q, row, now); err != nil {
			return "", err
		}
		row.Status = string(billing.CheckoutSessionExpired)
	}
	switch row.Status {
	case string(billing.CheckoutSessionOpen):
		return s.complete(ctx, d, row, charge, now)
	case string(billing.CheckoutSessionExpired):
		return s.settleExpired(ctx, d, row, charge, now)
	default:
		return "", fmt.Errorf("checkout %s cannot settle from %s", id, row.Status)
	}
}

// settleExpired completes an expired checkout with money that arrived late
// when its products are still sold to the customer; otherwise the payment is
// held for refund.
func (s *Service) settleExpired(ctx context.Context, d *db.DB, row gen.BillingCheckoutSession, charge *invoices.Charge, now time.Time) (invoices.Outcome, error) {
	q := d.Gen(ctx)
	if row.PaymentID != nil {
		return s.holdPayment(ctx, d, row, charge, now)
	}
	lines, err := q.ListCheckoutSessionLines(ctx, gen.ListCheckoutSessionLinesParams{MerchantID: row.MerchantID, CheckoutSessionID: row.ID})
	if err != nil {
		return "", err
	}
	if err := s.deps.invoices.CheckoutEntitled(ctx, q, row, lines, now); err != nil {
		var line *invoices.LineError
		var refusal *apperr.Error
		if !errors.As(err, &line) && (!errors.As(err, &refusal) || refusal.Status < 400 || refusal.Status >= 500) {
			return "", err
		}
		return s.holdPayment(ctx, d, row, charge, now)
	}
	return s.complete(ctx, d, row, charge, now)
}

func (s *Service) holdPayment(ctx context.Context, d *db.DB, row gen.BillingCheckoutSession, charge *invoices.Charge, now time.Time) (invoices.Outcome, error) {
	q := d.Gen(ctx)
	prior, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: row.MerchantID, ID: charge.PaymentID})
	switch {
	case err == nil && prior.CheckoutSessionID != nil && *prior.CheckoutSessionID == row.ID:
		return invoices.OutcomeRefunded, nil
	case err == nil:
		return "", fmt.Errorf("payment %s belongs to another payable", charge.PaymentID)
	case !db.IsNotFound(err):
		return "", err
	}
	p := &models.Payment{
		ID: charge.PaymentID, CustomerID: row.CustomerID, CheckoutSessionID: &row.ID,
		Channel: models.ChannelRail, Rail: models.Rail(charge.Rail), PspID: &charge.PSPID,
		TransactionID: charge.TransactionID, Amount: charge.Amount, Currency: models.DerefStr(row.Currency),
		Metadata: charge.Metadata, OccurredAt: charge.PurchasedAt, CreatedAt: now,
	}
	if charge.PaymentMethodID == uuid.Nil {
		payments.SetCard(p, charge.Card)
	} else if err := payments.SetMethodCard(ctx, q, row.MerchantID, charge.PaymentMethodID, p); err != nil {
		return "", err
	}
	if err := payments.NewPaymentService(d, s.deps.clock).Create(ctx, p); err != nil {
		return "", err
	}
	if err := recordAttemptReceipt(ctx, q, row, charge, now); err != nil {
		return "", err
	}
	if _, err := q.RecordCheckoutLatePayment(ctx, gen.RecordCheckoutLatePaymentParams{
		MerchantID: row.MerchantID, ID: row.ID, PaymentID: p.ID, Now: now,
	}); err != nil {
		return "", err
	}
	return invoices.OutcomeRefunded, intents.RefundLatePayment(ctx, d, p, s.deps.clock)
}

func recordAttemptReceipt(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, charge *invoices.Charge, now time.Time) error {
	if charge == nil || charge.OperationID == uuid.Nil {
		return nil
	}
	var transaction *string
	if charge.TransactionID != "" {
		transaction = &charge.TransactionID
	}
	_, err := q.SettleCollection(ctx, gen.SettleCollectionParams{
		MerchantID: row.MerchantID, ID: charge.OperationID, PaymentID: charge.PaymentID, TransactionID: transaction, Now: now,
	})
	return err
}

// complete issues the checkout's invoice and settles it. Money that arrives
// when the customer owns every line by then is held for refund instead, and
// the checkout closes expired; owning some lines refunds just theirs. An open
// checkout's sale whose provider bills the subscription it opened lands
// beside what the customer holds (invoices.Charge.ProviderBills).
func (s *Service) complete(ctx context.Context, d *db.DB, row gen.BillingCheckoutSession, charge *invoices.Charge, now time.Time) (invoices.Outcome, error) {
	q := d.Gen(ctx)
	if charge != nil && (!charge.ProviderBills() || row.Status != string(billing.CheckoutSessionOpen)) {
		lines, err := q.ListCheckoutSessionLines(ctx, gen.ListCheckoutSessionLinesParams{MerchantID: row.MerchantID, CheckoutSessionID: row.ID})
		if err != nil {
			return "", err
		}
		owned, err := invoices.Owned(ctx, q, row.MerchantID, row.CustomerID, invoices.CheckoutLines(lines), now)
		if err != nil {
			return "", err
		}
		if len(lines) > 0 && len(owned) == len(lines) {
			if row.Status == string(billing.CheckoutSessionOpen) {
				if _, err := q.ExpireOwnedCheckoutSession(ctx, gen.ExpireOwnedCheckoutSessionParams{MerchantID: row.MerchantID, ID: row.ID, Now: now}); err != nil {
					return "", err
				}
				if err := discounts.ReleaseForCheckout(ctx, q, row.MerchantID, row.ID, discounts.ReleasePaymentAbandoned, now); err != nil {
					return "", err
				}
				if err := sessionEvent(ctx, q, row, billing.HostEventCheckoutSessionExpired, nil, now); err != nil {
					return "", err
				}
			}
			return s.holdPayment(ctx, d, row, charge, now)
		}
	}
	id := uuidutil.NewV7()
	number, err := q.NextInvoiceNumber(ctx, row.MerchantID)
	if err != nil {
		return "", err
	}
	var discountSnap []byte
	if row.DiscountID != nil {
		snap, err := discounts.SnapshotForIDs(ctx, q, row.MerchantID, row.DiscountID, row.DiscountCodeID)
		if err != nil {
			return "", err
		}
		if snap != nil {
			discountSnap, err = json.Marshal(snap)
			if err != nil {
				return "", err
			}
		}
	}
	n, err := q.CreateCheckoutInvoice(ctx, gen.CreateCheckoutInvoiceParams{
		MerchantID: row.MerchantID, CheckoutSessionID: row.ID, InvoiceID: id,
		DiscountSnapshot: discountSnap, Number: number, Now: now,
	})
	if err != nil {
		return "", err
	}
	if n != 1 {
		return "", fmt.Errorf("checkout %s did not create its invoice", row.ID)
	}
	if err := q.CopyCheckoutInvoiceLines(ctx, gen.CopyCheckoutInvoiceLinesParams{
		MerchantID: row.MerchantID, CheckoutSessionID: row.ID, InvoiceID: id, Now: now,
	}); err != nil {
		return "", err
	}
	if err := q.CopyCheckoutInvoiceTaxLines(ctx, gen.CopyCheckoutInvoiceTaxLinesParams{
		MerchantID: row.MerchantID, CheckoutSessionID: row.ID, InvoiceID: id, Now: now,
	}); err != nil {
		return "", err
	}
	if row.TaxProvider != nil && *row.TaxProvider == string(billing.TaxProviderExternal) {
		if err := jobargs.QueueTaxCommit(ctx, q, row.MerchantID, id); err != nil {
			return "", err
		}
	}
	createdInvoice := gen.BillingInvoice{
		MerchantID:    row.MerchantID,
		ID:            id,
		CustomerID:    row.CustomerID,
		Status:        string(billing.InvoiceOpen),
		PaymentStatus: string(billing.PaymentIntentRequiresPaymentMethod),
		Total:         models.DerefInt64(row.Total),
		Currency:      models.DerefStr(row.Currency),
		Number:        &number,
	}
	if err := invoiceevent.Enqueue(ctx, q, &createdInvoice, string(billing.HostEventInvoiceCreated), now, hostevents.Invoice{}); err != nil {
		return "", err
	}
	if err := invoiceevent.Enqueue(ctx, q, &createdInvoice, string(billing.HostEventInvoiceFinalized), now, hostevents.Invoice{}); err != nil {
		return "", err
	}
	outcome, err := s.deps.invoices.SettleCheckoutInvoice(ctx, d, id, charge)
	if err != nil {
		return "", err
	}
	if outcome != invoices.OutcomePaid {
		return "", fmt.Errorf("checkout %s settlement returned %q", row.ID, outcome)
	}
	if row.DiscountID != nil {
		var subID *uuid.UUID
		invLines, err := q.ListInvoiceLines(ctx, gen.ListInvoiceLinesParams{MerchantID: row.MerchantID, InvoiceIds: []uuid.UUID{id}})
		if err != nil {
			return "", err
		}
		for _, il := range invLines {
			if il.SubscriptionID != nil {
				idCopy := *il.SubscriptionID
				subID = &idCopy
				break
			}
		}
		if err := discounts.RedeemForCheckout(ctx, q, row, id, subID, now); err != nil {
			return "", err
		}
	}
	if err := recordAttemptReceipt(ctx, q, row, charge, now); err != nil {
		return "", err
	}
	p := gen.CompleteCheckoutSessionParams{MerchantID: row.MerchantID, ID: row.ID, InvoiceID: id, Now: now}
	if charge != nil && charge.PaymentID != uuid.Nil {
		p.PaymentID = &charge.PaymentID
		if charge.PaymentMethodID != uuid.Nil {
			p.PaymentMethodID = &charge.PaymentMethodID
			if _, err := q.SetInvoicePaymentMethod(ctx, gen.SetInvoicePaymentMethodParams{
				MerchantID: row.MerchantID, ID: id, PaymentMethodID: charge.PaymentMethodID, Now: now,
			}); err != nil {
				return "", err
			}
		}
	}
	n, err = q.CompleteCheckoutSession(ctx, p)
	if err != nil {
		return "", err
	}
	if n != 1 {
		return "", fmt.Errorf("checkout %s did not record its completion", row.ID)
	}
	return outcome, sessionEvent(ctx, q, row, billing.HostEventCheckoutSessionCompleted, &id, now)
}

func sessionEvent(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, kind billing.HostEventType, invoice *uuid.UUID, at time.Time) error {
	body, err := json.Marshal(hostevents.CheckoutSession{CheckoutSessionID: billing.CheckoutSessionID(row.ID), CustomerID: billing.CustomerID(row.CustomerID),
		InvoiceID: (*billing.InvoiceID)(invoice), Amount: models.DerefInt64(row.Total), Currency: catalog.Currency(models.DerefStr(row.Currency))})
	if err != nil {
		return err
	}
	return hostevents.Record(ctx, q, hostevents.Fact{
		MerchantID: row.MerchantID, EventType: string(kind), SubjectType: "checkout_session", SubjectID: row.ID,
		Amount: row.Total, Currency: row.Currency, OccurredAt: at, Data: body, DedupeKey: string(kind) + ":" + row.ID.String(),
	})
}
