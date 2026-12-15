package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
	if row.CustomerID == nil {
		return "", fmt.Errorf("checkout %s has no customer bound", id)
	}
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
		MerchantID: mid.UUID(), ID: *row.CustomerID,
	}); err != nil {
		return "", err
	}
	row, err = q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: mid.UUID(), ID: id})
	if err != nil {
		return "", err
	}
	if charge == nil || charge.PaymentID == uuid.Nil || row.Total == nil || !strings.EqualFold(charge.Currency, models.DerefStr(row.Currency)) {
		return "", fmt.Errorf("checkout %s charge contradicts frozen terms", id)
	}
	now := s.now()
	current := checkoutHasAttempt(row, charge.OperationID)
	if row.CreditedAmount > 0 && (!current || row.Status == string(billing.CheckoutSessionOpen) &&
		row.PaymentStatus == string(billing.PaymentIntentRequiresPaymentMethod)) {
		return s.holdPayment(ctx, d, row, charge, now)
	}
	if !current && charge.Amount != sessionAmountDue(row) {
		return s.holdPayment(ctx, d, row, charge, now)
	}
	if charge.Amount != sessionAmountDue(row) {
		return "", fmt.Errorf("checkout %s charge contradicts frozen terms", id)
	}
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
	if row.PaymentID != nil || row.CreditedAmount > 0 {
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
	if row.CustomerID == nil {
		return "", fmt.Errorf("checkout %s has no customer bound for late payment", row.ID)
	}
	meta, err := models.ToJSONB(charge.Metadata)
	if err != nil {
		return "", err
	}
	p := &gen.BillingPayment{
		ID: charge.PaymentID, CustomerID: *row.CustomerID, CheckoutSessionID: &row.ID,
		Channel: string(models.ChannelRail), Rail: payments.RailPtr(models.Rail(charge.Rail)), PspID: &charge.PSPID,
		TransactionID: charge.TransactionID, Amount: charge.Amount, Currency: models.DerefStr(row.Currency),
		Metadata: meta, OccurredAt: charge.PurchasedAt, CreatedAt: now,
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
	// The first matching cash-only charge can hold an expired checkout.
	// With credit, only the attempt that owns the draw can hold it.
	if checkoutHasAttempt(row, charge.OperationID) || row.CreditedAmount == 0 && charge.Amount == sessionAmountDue(row) {
		if _, err := q.RecordCheckoutLatePayment(ctx, gen.RecordCheckoutLatePaymentParams{
			MerchantID: row.MerchantID, ID: row.ID, PaymentID: p.ID, Now: now,
		}); err != nil {
			return "", err
		}
		if p.Amount == 0 && row.CreditedAmount > 0 {
			if err := releaseCheckoutCredit(ctx, q, row, charge.OperationID, now); err != nil {
				return "", err
			}
		}
	}
	if p.Amount <= 0 {
		return invoices.OutcomeRefunded, nil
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
	n, err := q.SettleCollection(ctx, gen.SettleCollectionParams{
		MerchantID: row.MerchantID, ID: charge.OperationID, PaymentID: charge.PaymentID, TransactionID: transaction, Now: now,
	})
	if err != nil || n > 0 {
		return err
	}
	_, err = q.SetActionPaymentID(ctx, gen.SetActionPaymentIDParams{
		MerchantID: row.MerchantID, ID: charge.OperationID, PaymentID: charge.PaymentID, Now: &now,
	})
	return err
}

// complete issues the checkout's invoice and settles it. When an owned line
// prevents a credited checkout's fulfillment, both tenders are returned.
// A cash-only checkout can refund just the owned lines.
func (s *Service) complete(ctx context.Context, d *db.DB, row gen.BillingCheckoutSession, charge *invoices.Charge, now time.Time) (invoices.Outcome, error) {
	q := d.Gen(ctx)
	if row.CustomerID == nil {
		return "", fmt.Errorf("checkout %s cannot complete without a bound customer", row.ID)
	}
	custID := *row.CustomerID
	var (
		checkoutLines []gen.BillingCheckoutSessionLine
		linesLoaded   bool
	)
	if charge != nil {
		lines, err := q.ListCheckoutSessionLines(ctx, gen.ListCheckoutSessionLinesParams{MerchantID: row.MerchantID, CheckoutSessionID: row.ID})
		if err != nil {
			return "", err
		}
		checkoutLines, linesLoaded = lines, true
		owned, err := invoices.Owned(ctx, q, row.MerchantID, custID, invoices.CheckoutLines(lines), now)
		if err != nil {
			return "", err
		}
		if len(owned) > 0 && (len(owned) == len(lines) || row.CreditedAmount > 0 && slices.ContainsFunc(owned, func(i int) bool {
			return lines[i].Amount > lines[i].DiscountAmount
		})) {
			if err := expirePaidCheckout(ctx, q, row, charge.PSPID, now); err != nil {
				return "", err
			}
			return s.holdPayment(ctx, d, row, charge, now)
		}
	}
	id := uuidutil.NewV7()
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
	var chargePSPID *uuid.UUID
	if charge != nil && charge.PSPID != uuid.Nil {
		psp := charge.PSPID
		chargePSPID = &psp
	}
	if !linesLoaded {
		var err error
		checkoutLines, err = q.ListCheckoutSessionLines(ctx, gen.ListCheckoutSessionLinesParams{
			MerchantID:        row.MerchantID,
			CheckoutSessionID: row.ID,
		})
		if err != nil {
			return "", err
		}
	}
	completedPayload, err := buildSessionEventPayloadWithLines(ctx, q, row, checkoutLines, &id, chargePSPID)
	if err != nil {
		return "", err
	}
	completedEventBody, err := json.Marshal(completedPayload)
	if err != nil {
		return "", err
	}
	number, err := q.NextInvoiceNumber(ctx, row.MerchantID)
	if err != nil {
		return "", err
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
		MerchantID:     row.MerchantID,
		ID:             id,
		CustomerID:     custID,
		Status:         string(billing.InvoiceOpen),
		PaymentStatus:  string(billing.PaymentIntentRequiresPaymentMethod),
		Total:          models.DerefInt64(row.Total),
		CreditedAmount: row.CreditedAmount,
		Currency:       models.DerefStr(row.Currency),
		Number:         &number,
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
	return outcome, recordSessionEvent(ctx, q, row, billing.HostEventCheckoutSessionCompleted, completedEventBody, now)
}

func expirePaidCheckout(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, psp uuid.UUID, now time.Time) error {
	if row.Status != string(billing.CheckoutSessionOpen) {
		return nil
	}
	if _, err := q.ExpirePaidCheckoutSession(ctx, gen.ExpirePaidCheckoutSessionParams{MerchantID: row.MerchantID, ID: row.ID, Now: now}); err != nil {
		return err
	}
	if err := discounts.ReleaseForCheckout(ctx, q, row.MerchantID, row.ID, now); err != nil {
		return err
	}
	var pspID *uuid.UUID
	if psp != uuid.Nil {
		pspID = &psp
	}
	return sessionEvent(ctx, q, row, billing.HostEventCheckoutSessionExpired, nil, pspID, now)
}

func sessionEvent(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, kind billing.HostEventType, invoice *uuid.UUID, pspID *uuid.UUID, at time.Time) error {
	payload, err := buildSessionEventPayload(ctx, q, row, invoice, pspID)
	if err != nil {
		return err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return recordSessionEvent(ctx, q, row, kind, body, at)
}

func recordSessionEvent(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, kind billing.HostEventType, body []byte, at time.Time) error {
	return hostevents.Record(ctx, q, hostevents.Fact{
		MerchantID: row.MerchantID, EventType: string(kind), SubjectType: "checkout_session", SubjectID: row.ID,
		Amount: row.Total, Currency: row.Currency, OccurredAt: at, Data: body, DedupeKey: string(kind) + ":" + row.ID.String(),
	})
}

func buildSessionEventPayload(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, invoice *uuid.UUID, pspID *uuid.UUID) (hostevents.CheckoutSession, error) {
	lines, err := q.ListCheckoutSessionLines(ctx, gen.ListCheckoutSessionLinesParams{
		MerchantID:        row.MerchantID,
		CheckoutSessionID: row.ID,
	})
	if err != nil {
		return hostevents.CheckoutSession{}, err
	}
	return buildSessionEventPayloadWithLines(ctx, q, row, lines, invoice, pspID)
}

func buildSessionEventPayloadWithLines(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, lines []gen.BillingCheckoutSessionLine, invoice *uuid.UUID, pspID *uuid.UUID) (hostevents.CheckoutSession, error) {
	productIDs := make([]billing.ProductID, 0, len(lines))
	for _, line := range lines {
		pid := billing.ProductID(line.ProductID)
		if !slices.Contains(productIDs, pid) {
			productIDs = append(productIDs, pid)
		}
	}
	var country *string
	switch {
	case row.BillingCountry != nil && *row.BillingCountry != "":
		c := *row.BillingCountry
		country = &c
	case row.IpCountry != nil && *row.IpCountry != "":
		c := *row.IpCountry
		country = &c
	}
	var attribution *billing.Attribution
	if row.AttributionSource != nil || row.AttributionMedium != nil || row.AttributionCampaign != nil ||
		row.AttributionTerm != nil || row.AttributionContent != nil || row.AttributionReferrer != nil || row.AttributionAffiliate != nil {
		attribution = &billing.Attribution{
			Source:    row.AttributionSource,
			Medium:    row.AttributionMedium,
			Campaign:  row.AttributionCampaign,
			Term:      row.AttributionTerm,
			Content:   row.AttributionContent,
			Referrer:  row.AttributionReferrer,
			Affiliate: row.AttributionAffiliate,
		}
	}
	livemode, err := sessionLivemode(ctx, q, row.MerchantID, pspID, row.PspID)
	if err != nil {
		return hostevents.CheckoutSession{}, err
	}
	return hostevents.CheckoutSession{
		CheckoutSessionID: billing.CheckoutSessionID(row.ID),
		CustomerID:        billing.CustomerID(sessionCustomerUUID(row)),
		InvoiceID:         (*billing.InvoiceID)(invoice),
		Amount:            models.DerefInt64(row.Total),
		Currency:          catalog.Currency(models.DerefStr(row.Currency)),
		OpenedAt:          row.OpenedAt,
		SubmittedAt:       row.SubmittedAt,
		ProductIDs:        productIDs,
		Country:           country,
		Attribution:       attribution,
		Livemode:          livemode,
	}, nil
}

func sessionLivemode(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, candidates ...*uuid.UUID) (bool, error) {
	for _, candidate := range candidates {
		if candidate == nil || *candidate == uuid.Nil {
			continue
		}
		psp, err := q.GetPSP(ctx, gen.GetPSPParams{MerchantID: merchantID, ID: *candidate})
		if err == nil {
			return psp.Live, nil
		}
		if !db.IsNotFound(err) {
			return false, err
		}
	}
	psps, err := q.ListPSPsForMerchant(ctx, merchantID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(psps, func(p gen.BillingPsp) bool {
		return p.SupersededAt == nil && p.Live
	}), nil
}
