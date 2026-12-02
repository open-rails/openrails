package payment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/externalwrite"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// An invoice paid on Stripe's hosted page (Stripe Checkout): paying opens an
// attempt and a payment-mode Checkout Session for the invoice's total, and the
// invoice awaits the customer with a redirect_to_url next action. Stripe sends
// them back to return_url. The session's completion (its webhook, or confirm
// reading it) completes the invoice; its expiry or failed payment returns the
// invoice to requires_payment_method. Closing the invoice expires the session.
// One-time lines only: a recurring line needs a saved card.

// InvoiceHosted pays on the hosted page of the PSP named (zero: the only one
// that takes the invoice): Stripe Checkout, returning to ReturnURL, or a CCBill
// FlexForm.
type InvoiceHosted struct {
	PSPID     uuid.UUID
	ReturnURL string
}

// hostedFlow marks a collection attempt paid on a provider's hosted page.
const hostedFlow = "hosted"

// payInvoiceHosted opens the key's hosted attempt on the invoice; a key already
// used answers where its attempt stands.
func (s *CollectionAttemptService) payInvoiceHosted(ctx context.Context, in InvoicePayInput) (InvoiceCharge, error) {
	invoice := in.Invoice
	return s.payHosted(ctx, in, hostedPayable{
		id: invoice.ID, customer: invoice.CustomerID, currency: invoice.Currency, total: invoice.Total,
		publicID: billing.InvoiceID(invoice.ID).String(), items: invoice.Items(), invoice: invoice,
	})
}

// PayCheckoutHosted opens the same hosted attempt for a checkout session.
func (s *CollectionAttemptService) PayCheckoutHosted(ctx context.Context, session *checkout.Session, in InvoicePayInput) (InvoiceCharge, error) {
	if session == nil || in.Hosted == nil || in.User == nil || in.Key == "" {
		return InvoiceCharge{}, ErrCollectionAttemptValidation
	}
	items := make([]string, 0, len(session.Lines))
	for _, line := range session.Lines {
		items = append(items, line.Description)
	}
	return s.payHosted(ctx, in, hostedPayable{
		id: session.ID, customer: session.CustomerID, currency: session.Currency, total: session.Total,
		publicID: billing.CheckoutSessionID(session.ID).String(), items: strings.Join(items, ", "), session: session,
	})
}

type hostedPayable struct {
	id, customer              uuid.UUID
	currency, publicID, items string
	total                     int64
	invoice                   *invoices.Invoice
	session                   *checkout.Session
}

func (p hostedPayable) owns(attempt gen.BillingCollectionAttempt) bool {
	if attempt.CustomerID != p.customer {
		return false
	}
	if p.session != nil {
		return attempt.CheckoutSessionID != nil && *attempt.CheckoutSessionID == p.id
	}
	return attempt.InvoiceID != nil && *attempt.InvoiceID == p.id
}

func (s *CollectionAttemptService) payHosted(ctx context.Context, in InvoicePayInput, target hostedPayable) (InvoiceCharge, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return InvoiceCharge{}, err
	}
	attemptID := CollectionAttemptID(mid.UUID(), target.id, in.Key)
	prior, err := s.db.Gen(ctx).GetCollectionAttempt(ctx, gen.GetCollectionAttemptParams{MerchantID: mid.UUID(), ID: attemptID})
	switch {
	case err == nil:
		if flow := railStateText(prior.RailState, "flow"); flow != hostedFlow && flow != ccbillFlow || !target.owns(prior) {
			return InvoiceCharge{}, fmt.Errorf("%w: %w", ErrCollectionAttemptConflict, billing.ErrIdempotencyKeyReused)
		}
		return InvoiceCharge{}, nil
	case !db.IsNotFound(err):
		return InvoiceCharge{}, err
	}
	if err := s.requireProviderWrites(ctx); err != nil {
		return InvoiceCharge{}, err
	}
	returnURL := strings.TrimSpace(in.Hosted.ReturnURL)
	if returnURL == "" {
		return InvoiceCharge{}, fmt.Errorf("%w: return_url is required", ErrCollectionAttemptValidation)
	}
	if err := s.validateReturnURLs(ctx, returnURL); err != nil {
		return InvoiceCharge{}, err
	}
	if err := moneyutil.RequireFiatCurrency(target.currency); err != nil {
		return InvoiceCharge{}, fmt.Errorf("%w: %v", ErrCollectionAttemptValidation, err)
	}
	purchase := s.purchaseService
	if purchase == nil {
		return InvoiceCharge{}, errors.New("hosted invoice payment is unavailable")
	}
	options, err := s.InvoiceOptions(ctx, in.Prices, in.Products)
	if err != nil {
		return InvoiceCharge{}, err
	}
	option, err := HostedOption(options, in.Hosted.PSPID)
	if err != nil {
		return InvoiceCharge{}, err
	}
	ctx = externalwrite.WithChargeDispatch(db.WithPSPID(ctx, option.PSPID))
	if models.Rail(option.Rail) == models.RailCCBill {
		if target.session != nil {
			return InvoiceCharge{}, invoices.ErrOptionMissing
		}
		return InvoiceCharge{}, s.payInvoiceCCBill(ctx, in, *option, attemptID, returnURL)
	}
	minor, err := moneyutil.NativeToRailMinorExact(target.currency, target.total)
	if err != nil {
		return InvoiceCharge{}, invoices.ErrOptionMissing
	}
	raw, err := json.Marshal(map[string]any{"flow": hostedFlow, "return_url": returnURL})
	if err != nil {
		return InvoiceCharge{}, err
	}
	err = purchase.admitHostedCharge(ctx, mid.UUID(), "stripe_checkout", attemptID.String(), func(ctx context.Context, d *db.DB) error {
		return s.startHostedAttempt(ctx, d, mid.UUID(), target, attemptID, *option, raw)
	})
	if err != nil {
		return InvoiceCharge{}, err
	}
	session, err := purchase.createStripeCheckoutSession(db.WithPSPID(ctx, option.PSPID), stripeCheckoutParams{
		InlinePrice: stripeCheckoutInlinePrice{Name: target.items, Currency: target.currency, AmountMinor: moneyutil.Cents(minor)},
		SuccessURL:  returnURL, CancelURL: returnURL, UserID: target.customer.String(), CustomerEmail: userEmail(in.User),
		CollectionAttemptID: billing.CollectionAttemptID(attemptID).String(), InvoiceID: target.publicID, IdempotencyKey: "order:" + attemptID.String(),
	})
	if err != nil {
		// No page to send the customer to: the invoice takes another payment.
		failure := &billing.PaymentFailure{Reason: "processing_error", Message: "The payment page could not be opened. Try again."}
		if derr := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return s.declineHostedAttempt(ctx, s.db.NewWithPgxTx(tx), target, attemptID, failure)
		}); derr != nil {
			return InvoiceCharge{}, errors.Join(err, derr)
		}
		return InvoiceCharge{Failed: true}, nil
	}
	state, err := json.Marshal(map[string]any{"checkout_session_id": session.ID, "checkout_url": session.URL})
	if err != nil {
		return InvoiceCharge{}, err
	}
	_, err = s.db.Gen(ctx).SetCollectionAttemptStatus(ctx, gen.SetCollectionAttemptStatusParams{MerchantID: mid.UUID(), ID: attemptID,
		Status: string(models.CollectionAttemptStatusRequiresAction), RailState: state, Now: s.now().UTC()})
	return InvoiceCharge{}, err
}

func (s *CollectionAttemptService) startHostedAttempt(ctx context.Context, d *db.DB, merchantID uuid.UUID, target hostedPayable, id uuid.UUID, option InvoiceOption, state []byte) error {
	q := d.Gen(ctx)
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: target.customer}); err != nil {
		return err
	}
	now := s.now().UTC().Truncate(time.Microsecond)
	p := gen.CreateCollectionAttemptParams{
		ID: id, MerchantID: merchantID, CustomerID: target.customer, Rail: option.Rail,
		Status: string(models.CollectionAttemptStatusRequiresAction), Amount: target.total, Currency: target.currency,
		ExpiresAt: now.Add(collectionAttemptTTL), RailState: state, PspID: option.PSPID, Now: now,
	}
	if target.session != nil {
		current, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: merchantID, ID: target.id})
		if err != nil {
			return err
		}
		if current.CustomerID != target.customer || current.Total != target.total || current.Currency != target.currency ||
			current.Status != string(billing.CheckoutSessionOpen) || !current.ExpiresAt.After(now) {
			return checkout.ErrNotPayable
		}
		if current.PaymentStatus == string(billing.InvoicePaymentProcessing) || current.PaymentStatus == string(billing.InvoicePaymentRequiresAction) {
			return invoices.ErrInProgress
		}
		if err := s.checkouts.StillBuyable(ctx, q, target.session, now); err != nil {
			return err
		}
		p.CheckoutSessionID, p.ExpiresAt = &current.ID, current.ExpiresAt
	} else {
		current, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: merchantID, ID: target.id})
		if err != nil {
			return err
		}
		if err := s.releaseLapsedCCBill(ctx, d, &current, now); err != nil {
			return err
		}
		switch {
		case current.PaymentStatus == string(billing.InvoicePaymentProcessing) || current.PaymentStatus == string(billing.InvoicePaymentRequiresAction):
			return invoices.ErrInProgress
		case !invoices.Payable(current, now), current.CustomerID != target.customer, current.Total != target.total, current.Currency != target.currency:
			return invoices.ErrNotPayable
		}
		if err := s.invoices.StillBuyable(ctx, q, target.invoice, now); err != nil {
			return err
		}
		p.InvoiceID = current.ID
		if current.ExpiresAt != nil && current.ExpiresAt.Before(p.ExpiresAt) {
			p.ExpiresAt = *current.ExpiresAt
		}
	}
	if err := q.CreateCollectionAttempt(ctx, p); err != nil {
		return err
	}
	if target.session != nil {
		n, err := q.StartCheckoutCollectionAttempt(ctx, gen.StartCheckoutCollectionAttemptParams{
			MerchantID: merchantID, ID: target.id, AttemptID: id, PspID: option.PSPID, Now: now,
		})
		if err != nil || n != 1 {
			return errors.Join(err, checkout.ErrNotPayable)
		}
		n, err = q.SetCheckoutPaymentPending(ctx, gen.SetCheckoutPaymentPendingParams{
			MerchantID: merchantID, ID: target.id, AttemptID: id, PaymentStatus: string(billing.InvoicePaymentRequiresAction), Now: now,
		})
		if err != nil || n != 1 {
			return errors.Join(err, checkout.ErrNotPayable)
		}
		return nil
	}
	n, err := q.StartCollectionAttempt(ctx, gen.StartCollectionAttemptParams{MerchantID: merchantID, ID: target.id, AttemptID: id, PspID: option.PSPID, Now: now})
	if err != nil || n != 1 {
		return errors.Join(err, invoices.ErrNotPayable)
	}
	n, err = q.SetInvoicePending(ctx, gen.SetInvoicePendingParams{MerchantID: merchantID, ID: target.id, AttemptID: id, PaymentStatus: string(billing.InvoicePaymentRequiresAction), Now: now})
	if err != nil || n != 1 {
		return errors.Join(err, invoices.ErrNotPayable)
	}
	return nil
}

func (s *CollectionAttemptService) declineHostedAttempt(ctx context.Context, d *db.DB, target hostedPayable, id uuid.UUID, failure *billing.PaymentFailure) error {
	if target.session != nil {
		return s.checkouts.Declined(ctx, d, target.id, id, failure)
	}
	return s.invoices.Declined(ctx, d, target.id, id, failure)
}

// CheckReturnURL refuses a return URL off the merchant's return origins.
func (s *CollectionAttemptService) CheckReturnURL(ctx context.Context, raw string) error {
	return s.validateReturnURLs(ctx, raw)
}

// HostedOption is the hosted-page PSP that takes the invoice: the one named, or
// the only one.
func HostedOption(options []InvoiceOption, psp uuid.UUID) (*InvoiceOption, error) {
	return pick(options, psp, func(o InvoiceOption) bool { return o.Hosted })
}

// hostedAttempt reports a collection attempt paid on a hosted page.
func hostedAttempt(attempt gen.BillingCollectionAttempt) bool {
	return railStateText(attempt.RailState, "flow") == hostedFlow
}

// invoiceHostedAction sends the customer to the attempt's hosted page.
func invoiceHostedAction(attempt gen.BillingCollectionAttempt) *billing.NextAction {
	link := railStateText(attempt.RailState, "checkout_url")
	if link == "" {
		return nil
	}
	psp := billing.PSPID(attempt.PspID)
	return &billing.NextAction{Type: "redirect_to_url", URL: &link, PSPID: &psp, Transactions: []string{}, Payload: map[string]string{}}
}

// confirmInvoiceHosted reads the attempt's Checkout Session: a paid one
// completes the invoice, a closed one returns it to requires_payment_method.
func (s *CollectionAttemptService) confirmInvoiceHosted(ctx context.Context, attempt gen.BillingCollectionAttempt) (InvoiceCharge, error) {
	id := railStateText(attempt.RailState, "checkout_session_id")
	if id == "" {
		return InvoiceCharge{}, nil
	}
	session, err := s.stripeCheckoutSession(db.WithPSPID(ctx, attempt.PspID), id, false)
	if err != nil {
		return InvoiceCharge{}, err
	}
	switch {
	case session.Status == "complete" && (session.PaymentStatus == "paid" || session.PaymentStatus == "no_payment_required"):
		return InvoiceCharge{}, s.SettleInvoiceHosted(ctx, attempt.ID, session.ID, session.PaymentIntent, session.Currency, session.AmountTotal)
	case session.Status == "expired":
		return InvoiceCharge{Failed: true}, s.CloseInvoiceHosted(ctx, attempt.ID, false)
	}
	return InvoiceCharge{}, nil
}

// abandonInvoiceHosted expires the Checkout Session of a closed invoice's
// attempt. A session paid first completes the invoice late instead.
func (s *CollectionAttemptService) abandonInvoiceHosted(ctx context.Context, attempt gen.BillingCollectionAttempt) error {
	id := railStateText(attempt.RailState, "checkout_session_id")
	if id == "" {
		return nil
	}
	session, err := s.stripeCheckoutSession(db.WithPSPID(ctx, attempt.PspID), id, true)
	if err != nil {
		return err
	}
	if session.Status == "complete" && session.PaymentStatus == "paid" {
		return s.SettleInvoiceHosted(ctx, attempt.ID, session.ID, session.PaymentIntent, session.Currency, session.AmountTotal)
	}
	return nil
}

// SettleInvoiceHosted completes the invoice a paid Checkout Session pays, in
// one transaction: the payment, completion and fulfilment. A replay of the
// same session answers the completed invoice.
func (s *CollectionAttemptService) SettleInvoiceHosted(ctx context.Context, attemptID uuid.UUID, sessionID, paymentIntent, currency string, amountMinor int64) error {
	if s.invoices == nil {
		return errors.New("invoice settlement is unavailable")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	attempt, err := s.db.Gen(ctx).GetCollectionAttempt(ctx, gen.GetCollectionAttemptParams{MerchantID: mid.UUID(), ID: attemptID})
	if err != nil {
		return err
	}
	if !hostedAttempt(attempt) || railStateText(attempt.RailState, "checkout_session_id") != sessionID {
		return fmt.Errorf("checkout session %s does not pay collection attempt %s", sessionID, attemptID)
	}
	if attempt.Amount == nil || attempt.Currency == nil || !strings.EqualFold(*attempt.Currency, currency) {
		return fmt.Errorf("checkout session %s currency %s is not the invoice's", sessionID, currency)
	}
	minor, err := moneyutil.NativeToRailMinorExact(*attempt.Currency, *attempt.Amount)
	if err != nil {
		return err
	}
	if int64(minor) != amountMinor {
		return fmt.Errorf("checkout session %s amount %d is not the invoice's %d", sessionID, amountMinor, minor)
	}
	transaction := strings.TrimSpace(paymentIntent)
	if transaction == "" {
		transaction = sessionID
	}
	payment := uuidutil.DerivedV7(uuidutil.TimeOf(attemptID), uuid.NameSpaceURL, "openrails:order-payment:"+attemptID.String()+":"+transaction)
	return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := s.settleCollectionAttempt(db.WithPSPID(ctx, attempt.PspID), s.db.NewWithPgxTx(tx), attempt, invoices.Charge{PaymentID: payment, AttemptID: attemptID, PSPID: attempt.PspID,
			Rail: string(models.RailStripe), TransactionID: transaction, Amount: *attempt.Amount, Currency: *attempt.Currency, PurchasedAt: s.now().UTC(),
			Metadata: map[string]any{"stripe_checkout_session_id": sessionID, "stripe_payment_intent_id": paymentIntent, "collection_attempt_id": attemptID.String()}})
		return err
	})
}

// CloseInvoiceHosted ends an attempt whose Checkout Session expired (or whose
// delayed payment failed): its invoice takes another payment.
func (s *CollectionAttemptService) CloseInvoiceHosted(ctx context.Context, attemptID uuid.UUID, failed bool) error {
	if s.invoices == nil {
		return errors.New("invoice settlement is unavailable")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	attempt, err := s.db.Gen(ctx).GetCollectionAttempt(ctx, gen.GetCollectionAttemptParams{MerchantID: mid.UUID(), ID: attemptID})
	if err != nil || !hostedAttempt(attempt) {
		return err
	}
	failure := &billing.PaymentFailure{Reason: billing.DeclinePaymentPageExpired, Message: "The payment page expired before you paid."}
	if failed {
		failure = &billing.PaymentFailure{Reason: "generic_decline", Message: "The payment was declined."}
	}
	return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		if attempt.CheckoutSessionID != nil && s.checkouts != nil {
			return s.checkouts.Declined(ctx, d, *attempt.CheckoutSessionID, attemptID, failure)
		}
		if attempt.InvoiceID == nil {
			return errors.New("collection attempt payable is unavailable")
		}
		return s.invoices.Declined(ctx, d, *attempt.InvoiceID, attemptID, failure)
	})
}

// stripeCheckoutSession reads (or, with expire, expires) a Checkout Session
// on the context's Stripe PSP.
func (s *CollectionAttemptService) stripeCheckoutSession(ctx context.Context, id string, expire bool) (stripeCheckoutSession, error) {
	purchase := s.purchaseService
	if purchase == nil || purchase.StripeClients == nil {
		return stripeCheckoutSession{}, errors.New("stripe is unavailable")
	}
	_, secret, err := subscriptions.RequireStripeSecretKey(ctx, purchase.Rails)
	if err != nil {
		return stripeCheckoutSession{}, err
	}
	method, path := http.MethodGet, "https://api.stripe.com/v1/checkout/sessions/"+id
	if expire {
		method, path = http.MethodPost, path+"/expire"
	}
	req, err := http.NewRequestWithContext(ctx, method, path, nil)
	if err != nil {
		return stripeCheckoutSession{}, err
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	if expire {
		stripeapi.SetIdempotencyKey(req, stripeCheckoutIdempotencyKey("expire:"+id))
	}
	resp, err := purchase.StripeClients.Client(0).Do(req)
	if err != nil {
		return stripeCheckoutSession{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		// A session no longer open cannot be expired: read where it stands.
		if expire && resp.StatusCode == http.StatusBadRequest {
			return s.stripeCheckoutSession(ctx, id, false)
		}
		return stripeCheckoutSession{}, fmt.Errorf("stripe checkout session %s: %s", id, parseStripeError(body))
	}
	var out stripeCheckoutSession
	return out, json.Unmarshal(body, &out)
}

// CheckoutHostedAction reads the current session's own hosted page.
func (s *CollectionAttemptService) CheckoutHostedAction(ctx context.Context, session *checkout.Session) (*billing.NextAction, error) {
	attempt, err := s.checkoutHostedAttempt(ctx, session)
	if err != nil || attempt == nil {
		return nil, err
	}
	return invoiceHostedAction(*attempt), nil
}

// ConfirmCheckoutHosted verifies a hosted payment with the PSP.
func (s *CollectionAttemptService) ConfirmCheckoutHosted(ctx context.Context, session *checkout.Session) error {
	attempt, err := s.checkoutHostedAttempt(ctx, session)
	if err != nil || attempt == nil {
		return err
	}
	_, err = s.confirmInvoiceHosted(ctx, *attempt)
	return err
}

func (s *CollectionAttemptService) checkoutHostedAttempt(ctx context.Context, session *checkout.Session) (*gen.BillingCollectionAttempt, error) {
	if session.AttemptID == nil {
		return nil, nil
	}
	attempt, err := s.db.Gen(ctx).GetCollectionAttempt(ctx, gen.GetCollectionAttemptParams{
		MerchantID: session.MerchantID, ID: *session.AttemptID,
	})
	if err != nil {
		return nil, err
	}
	if attempt.CheckoutSessionID == nil || *attempt.CheckoutSessionID != session.ID || attempt.CustomerID != session.CustomerID {
		return nil, ErrCollectionAttemptConflict
	}
	if !hostedAttempt(attempt) {
		return nil, nil
	}
	return &attempt, nil
}
