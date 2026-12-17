package invoices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/commits"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
	paycharge "github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/servicelog"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// Charge is money a provider took for an invoice, as its qualified receipt
// reports it, or (Manual) money the merchant received outside OpenRails.
type Charge struct {
	Manual    bool
	PaymentID uuid.UUID
	// OperationID is the collection that took it; nil for a manual payment.
	OperationID     uuid.UUID
	PSPID           uuid.UUID
	Rail            string
	TransactionID   string
	Amount          int64
	Currency        string
	PaymentMethodID uuid.UUID
	// Card is the card reported for a new card no method keeps (Stripe's,
	// a Basis Theory collection's, or the one NMI's sale names).
	Card        models.Card
	PurchasedAt time.Time
	TokenType   string
	Metadata    map[string]any
	// Cites is the card's lineage the charge used; nil when it was its
	// agreement's storing transaction, referenced by StoringRef.
	Cites      *paycharge.Mandate
	StoringRef string
	// NetworkTransactionID is the scheme transaction ID from a customer-initiated
	// charge, recorded write-once on the card and on any mandate this charge creates.
	NetworkTransactionID string
	// Reuse: the charge stored the card for the customer's one-click buys,
	// its card_on_file agreement.
	Reuse bool
	// KeepDefault: the customer keeps their default card; the subscriptions
	// this charge buys keep its card as their own.
	KeepDefault bool
	// Enrolled is the subscription the provider opened for the invoice's one
	// recurring line with this charge: the provider collects it.
	Enrolled *Enrolled
}

// Enrolled is a provider's subscription as its first payment opened it.
type Enrolled struct {
	RailSubscriptionID     string
	PeriodStart, PeriodEnd time.Time
	// PriceID is the provider price the provider bills, when it is not the
	// line's own (a CCBill FlexForm standing in for a price of ours).
	PriceID *uuid.UUID
}

// lineage is the agreement references the charge leaves on the card.
func (c *Charge) lineage() *paycharge.Mandate {
	if c.Cites != nil {
		return c.Cites
	}
	return &paycharge.Mandate{InitialTransactionID: c.StoringRef, NetworkTransactionID: c.NetworkTransactionID}
}

// Outcome is what a charge did to its invoice.
type Outcome string

const (
	// OutcomePaid: the invoice is paid (now, or by an earlier delivery).
	OutcomePaid Outcome = "paid"
	// OutcomeRefunded: the invoice is void, or another payment holds it; the
	// payment is recorded and its refund queued.
	OutcomeRefunded Outcome = "refunded"
)

// Paid settles an invoice a charge paid, in d's transaction (the caller's
// provider-intent completion), under its customer's lock: the payment,
// fulfilment and the invoice.paid event, preserving the number assigned when
// the invoice opened. A sale's lines the customer already owns are not
// delivered and their amounts are refunded; when it owns them all the bill
// closes void instead. A charge on a void invoice, or on one another payment
// holds, is recorded and refunded with a finding; a void invoice is never
// revived.
func (s *Service) Paid(ctx context.Context, d *db.DB, invoiceID uuid.UUID, charge Charge) (Outcome, error) {
	if d == nil || d.Pool() != nil {
		return "", errors.New("an invoice is settled in its charge's transaction")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return "", err
	}
	head, err := d.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: invoiceID})
	if db.IsNotFound(err) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: head.CustomerID}); err != nil {
		return "", err
	}
	invoice, err := s.load(ctx, d.Gen(ctx), mid.UUID(), invoiceID, true)
	if err != nil {
		return "", err
	}
	alreadySettled := invoice.Status == string(billing.InvoicePaid) || invoice.Status == string(billing.InvoiceVoid)
	validAmount := charge.Amount == invoice.AmountDue()
	if alreadySettled {
		validAmount = charge.Amount == invoice.Total || charge.Amount == max(invoice.Total-invoice.CreditedAmount, 0)
	}
	if !validAmount || !strings.EqualFold(charge.Currency, invoice.Currency) || charge.PaymentID == uuid.Nil {
		return "", fmt.Errorf("invoice %s charge contradicts its amount due", invoiceID)
	}
	return s.settle(ctx, d, invoice, &charge)
}

// PaidAgain records, in d's transaction, a charge on an invoice another payment
// paid, or a void one holding an earlier late payment: the payment is recorded
// against the invoice, grants nothing, and its refund is queued with a finding.
// It reports whether it recorded the charge; a replay records nothing.
func (s *Service) PaidAgain(ctx context.Context, d *db.DB, invoiceID uuid.UUID, charge Charge) (bool, error) {
	if d == nil || d.Pool() != nil {
		return false, errors.New("an invoice is settled in its charge's transaction")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	q := d.Gen(ctx)
	invoice, err := s.load(ctx, q, mid.UUID(), invoiceID, true)
	if err != nil {
		return false, err
	}
	held := invoice.Status == string(billing.InvoicePaid) || invoice.Status == string(billing.InvoiceVoid)
	if !held || invoice.PaymentID == nil || *invoice.PaymentID == charge.PaymentID {
		return false, fmt.Errorf("invoice %s is not paid by another payment", invoiceID)
	}
	if charge.Amount != invoice.Total && charge.Amount != max(invoice.Total-invoice.CreditedAmount, 0) || !strings.EqualFold(charge.Currency, invoice.Currency) || charge.PaymentID == uuid.Nil {
		return false, fmt.Errorf("invoice %s charge contradicts its total", invoiceID)
	}
	return s.holdBeside(ctx, d, invoice, &charge)
}

// holdBeside records a charge on an invoice another payment holds: it grants
// nothing and its refund is queued with a finding. A replay records nothing.
func (s *Service) holdBeside(ctx context.Context, d *db.DB, invoice *Invoice, charge *Charge) (bool, error) {
	q := d.Gen(ctx)
	if _, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: invoice.MerchantID, ID: charge.PaymentID}); err == nil {
		return false, nil
	} else if !db.IsNotFound(err) {
		return false, err
	}
	payment, err := s.recordPayment(ctx, d, invoice, charge)
	if err != nil {
		return false, err
	}
	if err := s.collected(ctx, q, invoice, charge, s.now()); err != nil {
		return false, err
	}
	if payment.Amount <= 0 {
		return true, nil
	}
	return true, intents.RefundLatePayment(ctx, d, payment, s.Clock)
}

// settle is Paid for a locked invoice; charge is nil for a free invoice.
func (s *Service) settle(ctx context.Context, d *db.DB, invoice *Invoice, charge *Charge) (Outcome, error) {
	q := d.Gen(ctx)
	now := s.now()
	if invoice.Status == string(billing.InvoicePaid) {
		if charge != nil && uuidOf(invoice.PaymentID) != charge.PaymentID {
			// Another payment completed it: this one is held for refund.
			_, err := s.holdBeside(ctx, d, invoice, charge)
			return OutcomeRefunded, err
		}
		if charge != nil && charge.PaymentMethodID != uuid.Nil {
			if err := s.restoreInvoiceCard(ctx, d, invoice, charge, now); err != nil {
				return "", err
			}
		}
		return OutcomePaid, nil
	}
	var payment *gen.BillingPayment
	if charge != nil {
		if invoice.PaymentID != nil {
			// It is void holding an earlier late payment: this one is held
			// beside it.
			if *invoice.PaymentID != charge.PaymentID {
				_, err := s.holdBeside(ctx, d, invoice, charge)
				return OutcomeRefunded, err
			}
			return OutcomeRefunded, nil
		}
		var err error
		if payment, err = s.recordPayment(ctx, d, invoice, charge); err != nil {
			return "", err
		}
	}
	if invoice.Status == string(billing.InvoiceVoid) {
		if payment == nil {
			return "", fmt.Errorf("void invoice %s cannot be paid", invoice.ID)
		}
		if _, err := q.SetInvoiceLatePayment(ctx, gen.SetInvoiceLatePaymentParams{MerchantID: invoice.MerchantID, ID: invoice.ID, PaymentID: payment.ID, Now: now}); err != nil {
			return "", err
		}
		if err := s.collected(ctx, q, invoice, charge, now); err != nil {
			return "", err
		}
		if payment.Amount <= 0 {
			return OutcomeRefunded, nil
		}
		return OutcomeRefunded, intents.RefundLatePayment(ctx, d, payment, s.Clock)
	}
	var owned []intents.OwnedLine
	if payment != nil && (invoice.Origin == string(billing.InvoiceOriginMerchant) || invoice.Origin == string(billing.InvoiceOriginCheckout)) {
		taken, err := Owned(ctx, q, invoice.MerchantID, invoice.CustomerID, invoice.Lines, now)
		if err != nil {
			return "", err
		}
		if len(taken) == len(invoice.Lines) {
			return s.closeOwned(ctx, d, invoice, payment, charge, now)
		}
		for _, i := range taken {
			line := invoice.Lines[i]
			owned = append(owned, intents.OwnedLine{Position: line.Position, ProductID: models.DerefUUID(line.ProductID), Description: line.Description, Amount: line.Amount - line.DiscountAmount})
		}
	}
	if invoice.Number == nil {
		return "", fmt.Errorf("invoice %s has no number", invoice.ID)
	}
	number := *invoice.Number
	var paymentID *uuid.UUID
	if payment != nil {
		paymentID = &payment.ID
	}
	if n, err := q.SetInvoicePaid(ctx, gen.SetInvoicePaidParams{MerchantID: invoice.MerchantID, ID: invoice.ID, PaymentID: paymentID, Now: now}); err != nil || n != 1 {
		if err == nil {
			err = fmt.Errorf("invoice %s did not complete", invoice.ID)
		}
		return "", err
	}
	if invoice.SubscriptionID != nil {
		var excludeOp uuid.UUID
		if charge != nil {
			excludeOp = charge.OperationID
		}
		if err := subscriptionlog.SupersedeUnsubmittedManualRebill(ctx, q, invoice.MerchantID, *invoice.SubscriptionID, &invoice.ID, excludeOp, "target invoice paid", now); err != nil {
			return "", err
		}
	}
	before := invoice.BillingInvoice
	invoice.Status, invoice.PaymentStatus = string(billing.InvoicePaid), string(billing.PaymentIntentSucceeded)
	if err := subscriptions.ResolveInvoicePaymentNotices(ctx, d, before); err != nil {
		return "", err
	}
	if charge != nil && !charge.Manual && charge.PaymentMethodID != uuid.Nil && charge.NetworkTransactionID != "" {
		if err := payments.RecordNetworkTransactionID(ctx, q, invoice.MerchantID, charge.PaymentMethodID, charge.NetworkTransactionID, now); err != nil {
			return "", err
		}
	}
	if charge != nil && !charge.Manual && charge.Reuse {
		if err := payments.RecordStoredMandate(ctx, q, payments.StoredMandate{MerchantID: invoice.MerchantID, CustomerID: invoice.CustomerID, PaymentMethodID: charge.PaymentMethodID, PSPID: charge.PSPID,
			Rail: charge.Rail, Lineage: *charge.lineage(), AcceptedAt: now}); err != nil {
			return "", err
		}
	}
	own, err := s.adoptCard(ctx, d, invoice, charge)
	if err != nil {
		return "", err
	}
	services := map[uuid.UUID]ledger.ServicePeriod{}
	for _, line := range invoice.Lines {
		if slices.ContainsFunc(owned, func(o intents.OwnedLine) bool { return o.Position == line.Position }) {
			continue
		}
		if err := s.fulfil(ctx, d, invoice, line, charge, own, services, now); err != nil {
			return "", fmt.Errorf("fulfil invoice line %s: %w", line.ID, err)
		}
	}
	if err := servicelog.Record(ctx, q, invoice.MerchantID, invoice.ID, services); err != nil {
		return "", err
	}
	if err := s.collected(ctx, q, invoice, charge, now); err != nil {
		return "", err
	}
	if charge != nil && invoice.HasOneOff() {
		if err := subscriptions.QueuePurchaseReceipt(ctx, d, subscriptions.PurchaseReceipt{PaymentID: charge.PaymentID, CustomerID: invoice.CustomerID, Items: invoice.Items(),
			Amount: charge.Amount, Currency: invoice.Currency, Rail: charge.Rail, InvoiceID: invoice.ID, InvoiceNumber: number, PaidAt: now}); err != nil {
			return "", err
		}
	}
	data := hostevents.Invoice{Number: &number}
	if paymentID != nil {
		data.PaymentID = (*billing.PaymentID)(paymentID)
	}
	if err := s.event(ctx, q, &invoice.BillingInvoice, "invoice.paid", now, data); err != nil {
		return "", err
	}
	if len(owned) > 0 && payment.Amount > 0 {
		var positive []intents.OwnedLine
		for _, o := range owned {
			if o.Amount > 0 {
				positive = append(positive, o)
			}
		}
		if len(positive) > 0 {
			return OutcomePaid, intents.RefundOwnedLines(ctx, d, payment, positive, s.Clock)
		}
	}
	return OutcomePaid, nil
}

// closeOwned closes a bill its payment settled after the customer came to own
// every line: void, holding the payment, which is refunded. A checkout holds
// such a payment before it issues an invoice.
func (s *Service) closeOwned(ctx context.Context, d *db.DB, invoice *Invoice, payment *gen.BillingPayment, charge *Charge, now time.Time) (Outcome, error) {
	if invoice.Origin != string(billing.InvoiceOriginMerchant) {
		return "", fmt.Errorf("invoice %s: its customer owns every line it sells", invoice.ID)
	}
	q := d.Gen(ctx)
	if n, err := q.VoidOwnedInvoice(ctx, gen.VoidOwnedInvoiceParams{MerchantID: invoice.MerchantID, ID: invoice.ID, PaymentID: payment.ID, Now: now}); err != nil || n != 1 {
		return "", errors.Join(err, fmt.Errorf("invoice %s did not close", invoice.ID))
	}
	if err := s.collected(ctx, q, invoice, charge, now); err != nil {
		return "", err
	}
	before := invoice.BillingInvoice
	invoice.Status, invoice.PaymentStatus, invoice.PaymentID = string(billing.InvoiceVoid), string(billing.PaymentIntentSucceeded), &payment.ID
	if err := s.event(ctx, q, &invoice.BillingInvoice, "invoice.voided", now, hostevents.Invoice{PaymentID: (*billing.PaymentID)(&payment.ID)}); err != nil {
		return "", err
	}
	if err := notificationinbox.ResolveInvoice(ctx, d, before); err != nil {
		return "", err
	}
	if payment.Amount <= 0 {
		return OutcomeRefunded, nil
	}
	return OutcomeRefunded, intents.RefundLatePayment(ctx, d, payment, s.Clock)
}

// StillBuyable refuses starting a payment of an open invoice whose unique
// lines the customer owns, or another purchase of theirs is paying, or whose
// products require entitlements the customer no longer holds. q is the
// caller's transaction, holding the customer lock.
func (s *Service) StillBuyable(ctx context.Context, q *gen.Queries, invoice *Invoice, at time.Time) error {
	// Renewals and usage are not new sales.
	return s.stillBuyable(ctx, q, invoice.MerchantID, invoice.CustomerID, invoice.ID, invoice.Origin == string(billing.InvoiceOriginMerchant), invoice.Lines, at)
}

// CheckoutStillBuyable is StillBuyable for a checkout's frozen lines.
func (s *Service) CheckoutStillBuyable(ctx context.Context, q *gen.Queries, session gen.BillingCheckoutSession, checkoutLines []gen.BillingCheckoutSessionLine, at time.Time) error {
	return s.stillBuyable(ctx, q, session.MerchantID, uuidOf(session.CustomerID), session.ID, true, CheckoutLines(checkoutLines), at)
}

func (s *Service) stillBuyable(ctx context.Context, q *gen.Queries, merchantID, customerID, payable uuid.UUID, sale bool, lines []gen.BillingInvoiceLine, at time.Time) error {
	held, err := frozen(ctx, q, merchantID, lines)
	if err != nil {
		return err
	}
	if err := refuseHeld(ctx, q, merchantID, customerID, held, payable, true, at); err != nil {
		return err
	}
	for i, l := range held {
		if l.Refusal != nil {
			return &LineError{Index: i, Refusal: *l.Refusal}
		}
	}
	if !sale {
		return nil
	}
	return entitled(ctx, s.DB, q, merchantID, customerID, lines, at, true)
}

// recordPayment writes the charge as the invoice's payment.
func (s *Service) recordPayment(ctx context.Context, d *db.DB, invoice *Invoice, charge *Charge) (*gen.BillingPayment, error) {
	meta, err := models.ToJSONB(charge.Metadata)
	if err != nil {
		return nil, err
	}
	payment := &gen.BillingPayment{
		ID: charge.PaymentID, CustomerID: invoice.CustomerID, InvoiceID: &invoice.ID, TransactionID: charge.TransactionID,
		Amount: charge.Amount, Currency: invoice.Currency, OccurredAt: charge.PurchasedAt, CreatedAt: s.now(), Metadata: meta,
		Channel: string(models.ChannelManual),
	}
	if !charge.Manual {
		psp := charge.PSPID
		payment.Channel, payment.Rail, payment.PspID = string(models.ChannelRail), payments.RailPtr(models.Rail(charge.Rail)), &psp
	}
	if charge.TokenType != "" {
		payment.TokenType = &charge.TokenType
	}
	// The card it charged: its saved method's, else the one reported for a
	// new card no method keeps.
	if charge.PaymentMethodID != uuid.Nil {
		if err := payments.SetMethodCard(ctx, d.Gen(ctx), invoice.MerchantID, charge.PaymentMethodID, payment); err != nil {
			return nil, err
		}
	} else {
		payments.SetCard(payment, charge.Card)
	}
	if err := payments.NewPaymentService(d, s.Clock).Create(ctx, payment); err != nil {
		return nil, err
	}
	return payment, nil
}

// linePaid is what charge took for line, for its receipt: the charge when the
// invoice is the line alone, else the line's amount.
func linePaid(invoice *Invoice, line gen.BillingInvoiceLine, charge *Charge) *subscriptions.Paid {
	if len(invoice.Lines) == 1 && charge.Amount > 0 && charge.Currency != "" {
		return &subscriptions.Paid{Amount: charge.Amount, Currency: charge.Currency}
	}
	return &subscriptions.Paid{Amount: line.Amount - line.DiscountAmount, Currency: invoice.Currency}
}

// adoptCard settles the card a customer paid a purchase with
// (subscriptions.AdoptPurchaseCard): own reports that the subscriptions it
// buys keep it as their own card rather than follow the default.
func (s *Service) adoptCard(ctx context.Context, d *db.DB, invoice *Invoice, charge *Charge) (bool, error) {
	if charge == nil || charge.Manual || charge.Enrolled != nil || charge.PaymentMethodID == uuid.Nil || s.Memberships == nil ||
		invoice.Origin != string(billing.InvoiceOriginCheckout) && invoice.Origin != string(billing.InvoiceOriginMerchant) {
		return false, nil
	}
	card := subscriptions.PurchaseCard{Customer: invoice.CustomerID, Card: charge.PaymentMethodID, PSP: charge.PSPID, KeepDefault: charge.KeepDefault, Swaps: s.Swaps}
	if invoice.HasRecurring() {
		recurring := *charge.lineage()
		recurring.Kind = paycharge.AgreementRecurring
		card.Recurring = &recurring
	}
	return s.Memberships.AdoptPurchaseCard(ctx, d, card)
}

// LineKind classifies how a paid invoice line is fulfilled.
type LineKind int

const (
	lineKindAccess LineKind = iota
	lineKindInstallment
	lineKindTrueup
	lineKindRecurring
	lineKindCredit
)

func classifyLineKind(line gen.BillingInvoiceLine) LineKind {
	if line.Source != nil {
		switch *line.Source {
		case commits.LineSourceInstallment:
			return lineKindInstallment
		case commits.LineSourceTrueup:
			return lineKindTrueup
		}
	}
	if line.BillingIntervalHours != nil || line.BillingIntervalMonths != nil {
		return lineKindRecurring
	}
	if hasCreditGrant(line) {
		return lineKindCredit
	}
	return lineKindAccess
}

func hasCreditGrant(line gen.BillingInvoiceLine) bool {
	return len(line.CreditGrant) > 0 && string(line.CreditGrant) != "null"
}

// fulfil delivers one paid line: a subscription for a recurring line, a
// wallet grant for a credit product, product access otherwise. A subscription's
// first period is the service its line's revenue is recognised over; own: it
// keeps the charge's card as its own (adoptCard).
func (s *Service) fulfil(ctx context.Context, d *db.DB, invoice *Invoice, line gen.BillingInvoiceLine, charge *Charge, own bool, services map[uuid.UUID]ledger.ServicePeriod, now time.Time) error {
	switch classifyLineKind(line) {
	case lineKindInstallment:
		return s.fulfilInstallment(ctx, d, invoice, line, charge, now)
	case lineKindTrueup:
		return s.fulfilTrueup(ctx, d, invoice, line, services, now)
	case lineKindRecurring:
		if err := s.fulfilRecurring(ctx, d, invoice, line, charge, own, services, now); err != nil {
			return err
		}
		if hasCreditGrant(line) {
			return s.fulfilCreditGrant(ctx, d, line, charge, now)
		}
		return nil
	case lineKindCredit:
		return s.fulfilCreditGrant(ctx, d, line, charge, now)
	default:
		return s.fulfilAccess(ctx, d, invoice, line, charge)
	}
}

func (s *Service) fulfilInstallment(ctx context.Context, d *db.DB, invoice *Invoice, line gen.BillingInvoiceLine, charge *Charge, now time.Time) error {
	var paymentID *uuid.UUID
	if charge != nil && charge.PaymentID != uuid.Nil {
		id := charge.PaymentID
		paymentID = &id
	}
	return commits.SettleInstallmentLine(ctx, d, invoice.BillingInvoice, line, paymentID, now, s.Clock)
}

func (s *Service) fulfilTrueup(ctx context.Context, d *db.DB, invoice *Invoice, line gen.BillingInvoiceLine, services map[uuid.UUID]ledger.ServicePeriod, now time.Time) error {
	svc, err := commits.SettleTrueupLine(ctx, d, invoice.BillingInvoice, line, now)
	if err != nil {
		return err
	}
	if svc != nil {
		services[line.ID] = *svc
	}
	return nil
}

func (s *Service) fulfilCreditGrant(ctx context.Context, d *db.DB, line gen.BillingInvoiceLine, charge *Charge, now time.Time) error {
	if charge == nil {
		return errors.New("a credit line needs its charge")
	}
	return fundCreditLine(ctx, d, line, charge.PaymentID, now, s.Clock)
}

func (s *Service) fulfilRecurring(ctx context.Context, d *db.DB, invoice *Invoice, line gen.BillingInvoiceLine, charge *Charge, own bool, services map[uuid.UUID]ledger.ServicePeriod, now time.Time) error {
	if charge == nil || s.Memberships == nil {
		return errors.New("a recurring line needs its charge and the membership service")
	}
	end, err := recurringFirstPeriodEnd(line, now)
	if err != nil {
		return err
	}
	terms := subscriptions.InitialMembershipTerms{
		Rail: models.Rail(charge.Rail), CollectionPolicy: models.CollectionPolicyEngine, SubscriptionID: uuidutil.NewV7(), CustomerID: invoice.CustomerID, PSPID: charge.PSPID,
		ProductID: models.DerefUUID(line.ProductID), PriceID: models.DerefUUID(line.PriceID), PaymentMethodID: charge.PaymentMethodID, OwnCard: own, ProductName: line.Description,
		RecurringAmount: line.Amount, Currency: invoice.Currency, AccessDurationHours: intPtr(line.AccessDurationHours), ProviderAccessDefault: line.ProviderAccessDefault,
		RecurringIntervalHours: intPtr(line.BillingIntervalHours),
		AcceptedAt:             now, PeriodStart: now, PeriodEnd: end, Quantity: models.DerefIntPtr(line.Quantity),
	}
	if line.BillingIntervalMonths != nil {
		terms.RecurringIntervalMonths, terms.CalendarAnchor = intPtr(line.BillingIntervalMonths), &now
		terms.CalendarAccessDefault = line.AccessDurationHours == nil
		if terms.CalendarAccessDefault {
			terms.AccessDurationHours = new(int(end.Sub(now) / time.Hour))
		}
	}
	terms.AwaitingMethod = charge.PaymentMethodID == uuid.Nil && charge.Enrolled == nil && (charge.Rail == string(models.RailNMI) || charge.Rail == string(models.RailStripe))
	params := &subscriptions.CreateMembershipParams{
		Prepared: &terms, UserID: invoice.CustomerID.String(), PriceID: models.DerefUUID(line.PriceID), Rail: models.Rail(charge.Rail), PurchasedAt: &now,
		ExistingInvoiceID: &invoice.ID, PaymentMetadata: map[string]any{"invoice_id": invoice.ID.String()}, Paid: linePaid(invoice, line, charge),
	}
	if e := charge.Enrolled; e != nil {
		if len(invoice.Lines) != 1 {
			return errors.New("a provider enrolls an invoice of one subscription")
		}
		terms.CollectionPolicy, terms.PeriodStart, terms.PeriodEnd = models.ProviderCollectionPolicy(charge.Rail), e.PeriodStart, e.PeriodEnd
		params.RailSubscriptionID = &e.RailSubscriptionID
		if e.PriceID != nil {
			terms.PriceID, params.PriceID = *e.PriceID, *e.PriceID
		}
	}
	sub, _, err := s.Memberships.CreateMembershipTx(db.WithPSPID(ctx, charge.PSPID), d, params)
	if err != nil {
		return err
	}
	q := d.Gen(ctx)
	// Its bills name the checkout that bought it.
	if invoice.Origin == string(billing.InvoiceOriginCheckout) {
		if _, err := subscriptionlog.SetCheckout(ctx, q, subscriptionlog.By(ctx, ""), gen.SetSubscriptionCheckoutParams{MerchantID: invoice.MerchantID, ID: sub.ID, InvoiceID: invoice.ID}); err != nil {
			return err
		}
	}
	// The engine's card agreement; a provider holds its own.
	if charge.Enrolled == nil && charge.PaymentMethodID != uuid.Nil {
		if _, err := payments.CreateMandate(ctx, q, payments.MandateAgreement{MerchantID: invoice.MerchantID, CustomerID: invoice.CustomerID, PaymentMethodID: charge.PaymentMethodID, PSPID: charge.PSPID,
			Rail: charge.Rail, Kind: paycharge.AgreementRecurring, SubscriptionID: &sub.ID, Lineage: charge.lineage(), AcceptedAt: now}); err != nil {
			return err
		}
	}
	services[line.ID] = ledger.ServicePeriod{Starts: terms.PeriodStart, Ends: terms.PeriodEnd}
	if line.BillingIntervalMonths != nil {
		services[line.ID] = ledger.ServicePeriod{Starts: terms.PeriodStart, Ends: terms.PeriodEnd, Months: int(*line.BillingIntervalMonths)}
	}
	if err := q.SetInvoiceLineProduced(ctx, gen.SetInvoiceLineProducedParams{MerchantID: invoice.MerchantID, ID: line.ID, SubscriptionID: &sub.ID}); err != nil {
		return err
	}
	if charge.Enrolled == nil && invoice.DiscountID != nil && line.DiscountAmount > 0 && terms.CollectionPolicy == models.CollectionPolicyEngine {
		if err := discounts.AttachSubscriptionDiscount(ctx, q, invoice.MerchantID, sub.ID, invoice.BillingInvoice, now); err != nil {
			return err
		}
	}
	if charge.Enrolled != nil {
		owner := string(terms.CollectionPolicy)
		n, err := q.BindObservedInvoiceOwner(ctx, gen.BindObservedInvoiceOwnerParams{MerchantID: invoice.MerchantID, InvoiceID: invoice.ID,
			CollectionOwner: owner, PspID: charge.PSPID})
		if err != nil || n != 1 {
			return errors.Join(err, observed.ErrConflict)
		}
		invoice.CollectionOwner, invoice.PspID = owner, &charge.PSPID
		if charge.Rail == string(models.RailNMI) || charge.Rail == string(models.RailCCBill) {
			if err := observed.SeedSchedule(ctx, d, invoice.ID, sub.ID, terms.PeriodEnd, int(*line.BillingIntervalHours), terms.RecurringAmount, now); err != nil {
				return err
			}
		}
	}
	if len(invoice.Lines) == 1 && charge.PaymentID != uuid.Nil {
		if err := q.SetPaymentSubscription(ctx, gen.SetPaymentSubscriptionParams{MerchantID: invoice.MerchantID, ID: charge.PaymentID, SubscriptionID: sub.ID}); err != nil {
			return err
		}
	}
	return nil
}

func recurringFirstPeriodEnd(line gen.BillingInvoiceLine, now time.Time) (time.Time, error) {
	if line.BillingIntervalMonths != nil {
		return calendarutil.NextBoundary(now, now, int(*line.BillingIntervalMonths))
	}
	return now.Add(time.Duration(*line.BillingIntervalHours) * time.Hour), nil
}

func (s *Service) fulfilAccess(ctx context.Context, d *db.DB, invoice *Invoice, line gen.BillingInvoiceLine, charge *Charge) error {
	params := entitlements.PushAccessParams{UserID: invoice.CustomerID.String(), CustomerID: invoice.CustomerID, ProductID: models.DerefUUID(line.ProductID),
		SourceType: models.AccessSourcePurchase, SourceID: line.ID.String()}
	if charge != nil {
		params.PaymentID = &charge.PaymentID
	}
	if line.AccessDurationHours != nil {
		duration, ok := accessDuration(int(*line.AccessDurationHours), seats(line.Quantity))
		if !ok {
			return fmt.Errorf("access duration %dh x %d exceeds maximum duration", *line.AccessDurationHours, seats(line.Quantity))
		}
		params.Duration = &duration
	} else {
		params.Indefinite = true
	}
	access, err := entitlements.NewEntitlementService(d, s.Clock).PushAccess(ctx, params)
	if err != nil {
		return err
	}
	if access == nil {
		return nil
	}
	return d.Gen(ctx).SetInvoiceLineProduced(ctx, gen.SetInvoiceLineProducedParams{MerchantID: invoice.MerchantID, ID: line.ID, ProductAccessID: &access.ID})
}

// seats is a line's quantity as a count; a recurring line without seats bills
// one unit.
func seats(quantity *int32) int {
	if quantity == nil {
		return 1
	}
	return int(*quantity)
}

// collected records the charge on the collection or direct charge action that took it.
func (s *Service) collected(ctx context.Context, q *gen.Queries, invoice *Invoice, charge *Charge, now time.Time) error {
	if charge == nil || charge.OperationID == uuid.Nil {
		return nil
	}
	n, err := q.SettleCollection(ctx, gen.SettleCollectionParams{MerchantID: invoice.MerchantID, ID: charge.OperationID, PaymentID: charge.PaymentID, TransactionID: textOrNil(charge.TransactionID), Now: now})
	if err != nil || n > 0 {
		return err
	}
	_, err = q.SetActionPaymentID(ctx, gen.SetActionPaymentIDParams{MerchantID: invoice.MerchantID, ID: charge.OperationID, PaymentID: charge.PaymentID, Now: &now})
	return err
}

func textOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Declined records a definite decline of the invoice's collection, in d's
// transaction: the invoice is open again with the reason. A page or wallet
// collection closes here; the runner closes its own.
func (s *Service) Declined(ctx context.Context, d *db.DB, invoiceID, operationID uuid.UUID, failure *billing.PaymentFailure) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := d.Gen(ctx)
	invoice, err := s.load(ctx, q, mid.UUID(), invoiceID, true)
	if err != nil {
		return err
	}
	now := s.now()
	if failure == nil {
		failure = &billing.PaymentFailure{Reason: "generic_decline", Message: "The payment was declined."}
	}
	if _, err := q.CloseCollection(ctx, gen.CloseCollectionParams{MerchantID: invoice.MerchantID, ID: operationID, Status: models.OperationFailed, Reason: textOrNil(string(failure.Reason)), Now: now}); err != nil {
		return err
	}
	matchesInteractive := invoice.CollectionID != nil && *invoice.CollectionID == operationID
	matchesAction := invoice.CollectionActionID != nil && *invoice.CollectionActionID == operationID
	if (!matchesInteractive && !matchesAction) || !invoice.Live() {
		return nil
	}
	raw, err := json.Marshal(failure)
	if err != nil {
		return err
	}
	if _, err := q.SetInvoiceDeclined(ctx, gen.SetInvoiceDeclinedParams{MerchantID: invoice.MerchantID, ID: invoice.ID, OperationID: operationID, LastPaymentError: raw, Now: now}); err != nil {
		return err
	}
	invoice.Status, invoice.PaymentStatus = string(billing.InvoiceOpen), string(billing.PaymentIntentRequiresPaymentMethod)
	return s.event(ctx, q, &invoice.BillingInvoice, "invoice.payment_failed", now, hostevents.Invoice{Reason: failure.Reason})
}

// Pending records that the invoice's live collection waits for the customer
// (requires_action) or the provider (processing). The collection's own status
// is its runner's.
func (s *Service) Pending(ctx context.Context, invoiceID, operationID uuid.UUID, status billing.PaymentIntentStatus) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := s.DB.Gen(ctx)
	now := s.now()
	n, err := q.SetInvoicePending(ctx, gen.SetInvoicePendingParams{MerchantID: mid.UUID(), ID: invoiceID, OperationID: operationID, PaymentStatus: string(status), Now: now})
	if err != nil || n == 0 {
		return err
	}
	if status != billing.PaymentIntentRequiresAction {
		return nil
	}
	invoice, err := s.load(ctx, q, mid.UUID(), invoiceID, false)
	if err != nil {
		return err
	}
	return s.event(ctx, q, &invoice.BillingInvoice, "invoice.requires_action", now, hostevents.Invoice{})
}

// Remittance is money the merchant received for an invoice outside OpenRails.
// TransactionID is its identity: recording it again with the same terms
// answers the first payment.
type Remittance struct {
	InvoiceID     uuid.UUID
	Amount        int64
	TransactionID string
	// PaidAt defaults to now; a replay that omits it does not compare it.
	PaidAt *time.Time
}

// RecordRemittance pays an open invoice with money received outside OpenRails:
// a manual payment, then what Paid does. An invoice with a recurring line is
// refused, since its renewals need the customer's card. created is false
// when the same remittance was already recorded.
func (s *Service) RecordRemittance(ctx context.Context, in Remittance) (payment *gen.BillingPayment, created bool, err error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	in.TransactionID = strings.TrimSpace(in.TransactionID)
	if in.InvoiceID == uuid.Nil || in.Amount <= 0 || in.TransactionID == "" {
		return nil, false, errors.New("invoice, positive amount and transaction id are required")
	}
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		head, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: in.InvoiceID})
		if db.IsNotFound(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: head.CustomerID}); err != nil {
			return err
		}
		invoice, err := s.load(ctx, q, mid.UUID(), in.InvoiceID, true)
		if err != nil {
			return err
		}
		if invoice.CollectionOwner != string(billing.InvoiceCollectionEngine) {
			return ErrNotPayable
		}
		prior, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: mid.UUID(), Channel: string(models.ChannelManual), TransactionID: in.TransactionID})
		switch {
		case err == nil:
			if prior.InvoiceID == nil || *prior.InvoiceID != in.InvoiceID || prior.Amount != in.Amount || in.PaidAt != nil && !prior.OccurredAt.Equal(in.PaidAt.UTC().Truncate(time.Microsecond)) {
				return billing.ErrIdempotencyKeyReused
			}
			payment = &prior
			return nil
		case !db.IsNotFound(err):
			return err
		}
		now := s.now()
		switch {
		case invoice.HasRecurring():
			return ErrRecurringLine
		case invoice.AwaitsCustomer() || invoice.PaymentStatus == string(billing.PaymentIntentProcessing):
			return ErrInProgress
		case !Payable(invoice.BillingInvoice):
			return ErrNotPayable
		case in.Amount != invoice.AmountDue():
			return ErrAmountNotTotal
		}
		paidAt := now
		if in.PaidAt != nil {
			paidAt = in.PaidAt.UTC()
		}
		// Money received outside OpenRails buys what a purchase would then: a
		// product still requires its underlying entitlement. Use the dunning
		// access at payment time and ignore the current held-renewal rule.
		if err := entitled(ctx, s.DB, q, mid.UUID(), invoice.CustomerID, invoice.Lines, paidAt, false); err != nil {
			return err
		}
		charge := Charge{Manual: true, PaymentID: uuidutil.NewV7(), TransactionID: in.TransactionID, Amount: in.Amount, Currency: invoice.Currency, PurchasedAt: paidAt.Truncate(time.Microsecond)}
		if _, err := s.settle(ctx, d, invoice, &charge); err != nil {
			if db.IsUniqueViolation(err) {
				return billing.ErrIdempotencyKeyReused
			}
			return err
		}
		row, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid.UUID(), ID: charge.PaymentID})
		if err != nil {
			return err
		}
		created = true
		payment = &row
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return payment, created, nil
}

// SettleCheckoutInvoice applies a checkout's provider charge, funded balance or
// zero total to the bill made from its frozen lines in this transaction.
func (s *Service) SettleCheckoutInvoice(ctx context.Context, d *db.DB, id uuid.UUID, charge *Charge) (Outcome, error) {
	if charge != nil {
		return s.Paid(ctx, d, id, *charge)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return "", err
	}
	invoice, err := s.load(ctx, d.Gen(ctx), mid.UUID(), id, true)
	if err != nil {
		return "", err
	}
	if invoice.Total > 0 && invoice.AmountDue() > 0 {
		return s.payFromBalance(ctx, d, invoice)
	}
	return s.settle(ctx, d, invoice, nil)
}

// SettleCreditedInTx transitions an open non-usage invoice whose credited_amount
// reached total to paid and runs fulfilment inside the caller's transaction.
func (s *Service) SettleCreditedInTx(ctx context.Context, d *db.DB, id uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	invoice, err := s.load(ctx, d.Gen(ctx), mid.UUID(), id, true)
	if err != nil {
		return err
	}
	_, err = s.settle(ctx, d, invoice, nil)
	return err
}
