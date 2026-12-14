package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// An invoice paid on Stripe's hosted page (Stripe Checkout): paying opens a
// collection and a payment-mode Checkout Session for the invoice's total, and the
// invoice awaits the customer with a redirect_to_url next action. Stripe sends
// them back to return_url. The session's completion (its webhook, or confirm
// reading it) completes the invoice; its expiry or failed payment returns the
// invoice to requires_payment_method. A session that took another amount or
// currency pays nothing: its money is recorded and held for a person's
// refund (PageMismatch). Closing the invoice expires the session.
// One-time lines only: a recurring line needs a saved card.

// InvoiceHosted pays on the hosted page of the PSP named (zero: the only one
// that takes the invoice): Stripe Checkout, returning to ReturnURL, or a CCBill
// FlexForm.
type InvoiceHosted struct {
	PSPID     uuid.UUID
	ReturnURL string
}

// payInvoiceHosted opens the key's hosted collection on the invoice; a key
// already used answers where its collection stands.
func (s *Collector) payInvoiceHosted(ctx context.Context, in InvoicePayInput) (InvoiceCharge, error) {
	return s.payHosted(ctx, in, invoicePayable(in.Invoice))
}

type payable struct {
	id, customer              uuid.UUID
	currency, publicID, items string
	total                     int64
	discountAmount            int64
	shippingAmount            int64
	taxAmount                 int64
	creditedAmount            int64
	recurring                 bool
	invoice                   *invoices.Invoice
	session                   *Session
}

func invoicePayable(invoice *invoices.Invoice) payable {
	return payable{
		id: invoice.ID, customer: invoice.CustomerID, currency: invoice.Currency, total: invoice.AmountDue(),
		discountAmount: invoice.DiscountAmount, shippingAmount: invoice.ShippingAmount, taxAmount: invoice.TaxAmount, creditedAmount: invoice.CreditedAmount,
		publicID: billing.InvoiceID(invoice.ID).String(), items: invoice.Items(), invoice: invoice, recurring: invoice.HasRecurring(),
	}
}

func checkoutPayable(session *Session) payable {
	items := make([]string, 0, len(session.Lines))
	var recurring bool
	for _, line := range session.Lines {
		items = append(items, line.Description)
		recurring = recurring || line.BillingIntervalHours != nil || line.BillingIntervalMonths != nil
	}
	return payable{
		id: session.ID, customer: sessionCustomerUUID(session.BillingCheckoutSession), currency: models.DerefStr(session.Currency), total: session.AmountDue(),
		discountAmount: models.DerefInt64(session.DiscountAmount), shippingAmount: session.ShippingAmount, taxAmount: models.DerefInt64(session.TaxAmount), creditedAmount: session.CreditedAmount,
		publicID: billing.CheckoutSessionID(session.ID).String(), items: strings.Join(items, ", "), session: session, recurring: recurring,
	}
}

func (p payable) owns(attempt gen.BillingPaymentCollection) bool {
	if customerOf(attempt) != p.customer {
		return false
	}
	if p.session != nil {
		return attempt.CheckoutSessionID != nil && *attempt.CheckoutSessionID == p.id
	}
	return attempt.InvoiceID != nil && *attempt.InvoiceID == p.id
}

func (s *Collector) payHosted(ctx context.Context, in InvoicePayInput, target payable) (InvoiceCharge, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return InvoiceCharge{}, err
	}
	attemptID := CollectionID(mid.UUID(), target.id, in.Key)
	prior, err := s.deps.db.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: attemptID})
	switch {
	case err == nil:
		if !stripeCheckoutCollection(prior) && !ccbillCollection(prior) || !target.owns(prior) {
			return InvoiceCharge{}, fmt.Errorf("%w: %w", ErrCollectionConflict, billing.ErrIdempotencyKeyReused)
		}
		if target.session != nil && (strings.TrimSpace(in.Hosted.ReturnURL) != railStateText(prior.RailState, "return_url") ||
			(in.Hosted.PSPID != uuid.Nil && in.Hosted.PSPID != pspOf(prior))) {
			return InvoiceCharge{}, billing.ErrIdempotencyKeyReused
		}
		if stripeHostedIncomplete(prior) {
			if target.session != nil && target.session.Status != string(billing.CheckoutSessionOpen) {
				return InvoiceCharge{}, ErrNotPayable
			}
			if err := s.requireProviderWrites(ctx); err != nil {
				return InvoiceCharge{}, err
			}
			return InvoiceCharge{}, s.completeStripeHostedAttempt(ctx, mid, in, target, prior)
		}
		return InvoiceCharge{}, nil
	case !db.IsNotFound(err):
		return InvoiceCharge{}, err
	}
	if target.session != nil && target.session.Status != string(billing.CheckoutSessionOpen) {
		return InvoiceCharge{}, ErrNotPayable
	}
	if err := s.requireProviderWrites(ctx); err != nil {
		return InvoiceCharge{}, err
	}
	returnURL := strings.TrimSpace(in.Hosted.ReturnURL)
	if returnURL == "" {
		return InvoiceCharge{}, fmt.Errorf("%w: return_url is required", ErrCollectionValidation)
	}
	if err := s.validateReturnURLs(ctx, returnURL); err != nil {
		return InvoiceCharge{}, err
	}
	if err := moneyutil.RequireFiatCurrency(target.currency); err != nil {
		return InvoiceCharge{}, fmt.Errorf("%w: %v", ErrCollectionValidation, err)
	}
	options, err := s.InvoiceOptions(ctx, in.Prices, in.Products)
	if err != nil {
		return InvoiceCharge{}, err
	}
	options = FilterInvoiceOptions(options, OptionFilter{
		Discounted:    target.discountAmount > 0,
		Shipping:      target.shippingAmount > 0,
		Taxed:         target.taxAmount > 0,
		Credited:      target.creditedAmount > 0,
		ZeroRecurring: target.total == 0 && target.recurring,
	}, in.Prices)
	option, err := HostedOption(options, in.Hosted.PSPID)
	if err != nil {
		return InvoiceCharge{}, err
	}
	if models.Rail(option.Rail) == models.RailCCBill {
		return InvoiceCharge{}, s.payCCBill(ctx, in, target, *option, attemptID, returnURL)
	}
	minor, err := moneyutil.NativeToRailMinorExact(target.currency, target.total)
	if err != nil {
		return InvoiceCharge{}, invoices.ErrOptionMissing
	}
	raw, err := json.Marshal(map[string]any{"return_url": returnURL})
	if err != nil {
		return InvoiceCharge{}, err
	}
	err = s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return s.startHostedAttempt(ctx, s.deps.db.NewWithPgxTx(tx), mid.UUID(), target, attemptID, models.CollectionStripeCheckout, *option, raw, collectionTTL)
	})
	if err != nil {
		return InvoiceCharge{}, err
	}
	session, err := s.createStripeHostedSession(ctx, mid, in, target, attemptID, option.PSPID, returnURL, target.currency, moneyutil.Cents(minor))
	if err != nil {
		if target.session != nil && rails.RequiresVerification(err) {
			return InvoiceCharge{}, err
		}
		// No page to send the customer to: the invoice takes another payment.
		failure := &billing.PaymentFailure{Reason: "processing_error", Message: "The payment page could not be opened. Try again."}
		if derr := s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return s.declineHostedAttempt(ctx, s.deps.db.NewWithPgxTx(tx), target, attemptID, failure)
		}); derr != nil {
			return InvoiceCharge{}, errors.Join(err, derr)
		}
		return InvoiceCharge{Failed: true}, nil
	}
	return InvoiceCharge{}, s.persistStripeHostedSession(ctx, mid, target, attemptID, session)
}

// stripeHostedIncomplete reports a Stripe Checkout collection still waiting in
// requires_action whose Checkout Session id or URL was never persisted (for
// example, if MergeCollectionRailState failed after startHostedAttempt).
func stripeHostedIncomplete(attempt gen.BillingPaymentCollection) bool {
	return stripeCheckoutCollection(attempt) &&
		attempt.Status == string(billing.PaymentIntentRequiresAction) &&
		(railStateText(attempt.RailState, "checkout_session_id") == "" || railStateText(attempt.RailState, "checkout_url") == "")
}

func (s *Collector) createStripeHostedSession(ctx context.Context, mid billing.MerchantID, in InvoicePayInput, target payable, attemptID, pspID uuid.UUID, returnURL, currency string, minor moneyutil.Cents) (stripeCheckoutSession, error) {
	if s == nil || s.deps == nil {
		return stripeCheckoutSession{}, errors.New("hosted invoice payment is unavailable")
	}
	pspCtx := db.WithPSPID(ctx, pspID)
	customerID := ""
	if setup, ok := rails.As[rails.CardSetupAdapter](s.deps.railsRegistry, models.RailStripe); ok {
		user := in.User
		if user == nil {
			user = &CustomerIdentity{ID: target.customer.String()}
		} else if strings.TrimSpace(user.ID) == "" {
			cp := *user
			cp.ID = target.customer.String()
			user = &cp
		}
		resolved, err := resolveStripeCustomerWith(pspCtx, s.deps.db, setup, rails.PSPTarget{MerchantID: mid, ID: pspID, Rail: models.RailStripe}, user)
		if err != nil {
			return stripeCheckoutSession{}, err
		}
		customerID = resolved
	}
	return s.createStripeCheckoutSession(pspCtx, stripeCheckoutParams{
		InlinePrice: stripeCheckoutInlinePrice{Name: target.items, Currency: currency, AmountMinor: minor},
		SuccessURL:  returnURL, CancelURL: returnURL, UserID: target.customer.String(), CustomerID: customerID, CustomerEmail: userEmail(in.User),
		OperationID: billing.ProviderOperationID(attemptID).String(), InvoiceID: target.publicID, IdempotencyKey: "order:" + attemptID.String(),
	})
}

func (s *Collector) completeStripeHostedAttempt(ctx context.Context, mid billing.MerchantID, in InvoicePayInput, target payable, prior gen.BillingPaymentCollection) error {
	returnURL := railStateText(prior.RailState, "return_url")
	if returnURL == "" {
		returnURL = strings.TrimSpace(in.Hosted.ReturnURL)
	}
	currency := target.currency
	if prior.Currency != "" {
		currency = prior.Currency
	}
	total := prior.Amount
	minor, err := moneyutil.NativeToRailMinorExact(currency, total)
	if err != nil {
		return invoices.ErrOptionMissing
	}
	session, err := s.createStripeHostedSession(ctx, mid, in, target, prior.ID, pspOf(prior), returnURL, currency, moneyutil.Cents(minor))
	if err != nil {
		return err
	}
	return s.persistStripeHostedSession(ctx, mid, target, prior.ID, session)
}

func (s *Collector) persistStripeHostedSession(ctx context.Context, mid billing.MerchantID, target payable, attemptID uuid.UUID, session stripeCheckoutSession) error {
	state, err := json.Marshal(map[string]any{"checkout_session_id": session.ID, "checkout_url": session.URL})
	if err != nil {
		return err
	}
	merge := func(ctx context.Context, q *gen.Queries) error {
		_, err := q.MergeCollectionRailState(ctx, gen.MergeCollectionRailStateParams{MerchantID: mid.UUID(), ID: attemptID, RailState: state, Now: s.now()})
		return err
	}
	if target.session == nil {
		return merge(ctx, s.deps.db.Gen(ctx))
	}
	return s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.deps.db.NewWithPgxTx(tx).Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: target.customer}); err != nil {
			return err
		}
		row, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: mid.UUID(), ID: target.id})
		if err != nil {
			return err
		}
		if row.Status != string(billing.CheckoutSessionOpen) || !row.ExpiresAt.After(s.now()) ||
			row.PaymentStatus != string(billing.PaymentIntentRequiresAction) || !checkoutHasAttempt(row, attemptID) {
			return ErrNotPayable
		}
		return merge(ctx, q)
	})
}

func (s *Collector) startHostedAttempt(ctx context.Context, d *db.DB, merchantID uuid.UUID, target payable, id uuid.UUID, kind string, option InvoiceOption, state []byte, ttl time.Duration) error {
	p, err := s.lockPayable(ctx, d, merchantID, target, id)
	if err != nil {
		return err
	}
	now := p.Now
	p.ID, p.Rail, p.CollectionType, p.PspID, p.RailState = id, option.Rail, kind, option.PSPID, state
	if limit := now.Add(ttl); p.ExpiresAt.After(limit) {
		p.ExpiresAt = limit
	}
	if err := openCollection(ctx, d.Gen(ctx), p, target); err != nil {
		return err
	}
	return s.setPayablePending(ctx, d, merchantID, target, id, billing.PaymentIntentRequiresAction, now)
}

// lockPayable verifies the frozen terms and ownership in the collection's
// admission transaction and draws the checkout's credit for the attempt.
// Invoice and checkout admissions take the customer lock first.
func (s *Collector) lockPayable(ctx context.Context, d *db.DB, merchantID uuid.UUID, target payable, attempt uuid.UUID) (gen.CreateCollectionParams, error) {
	q := d.Gen(ctx)
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: target.customer}); err != nil {
		return gen.CreateCollectionParams{}, err
	}
	now := s.now()
	p := gen.CreateCollectionParams{
		MerchantID: merchantID, CustomerID: target.customer, Amount: target.total, Currency: target.currency,
		ExpiresAt: now.Add(collectionTTL), Now: now,
	}
	if target.session != nil {
		current, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: merchantID, ID: target.id})
		if err != nil {
			return p, err
		}
		if sessionCustomerUUID(current) != target.customer || models.DerefStr(current.Currency) != target.currency ||
			current.Status != string(billing.CheckoutSessionOpen) || !current.ExpiresAt.After(now) {
			return p, ErrNotPayable
		}
		if err := s.releaseLapsedCheckoutCCBill(ctx, d, &current, now); err != nil {
			return p, err
		}
		if current.PaymentStatus == string(billing.PaymentIntentProcessing) || current.PaymentStatus == string(billing.PaymentIntentRequiresAction) {
			return p, invoices.ErrInProgress
		}
		if current.Revision != target.session.Revision || sessionAmountDue(current) != target.total {
			return p, invoices.ErrTotalChanged
		}
		if err := s.sessions.StillBuyable(ctx, q, target.session, now); err != nil {
			return p, err
		}
		if err := freezeCheckoutCredit(ctx, d, current, target.session.Lines, ledger.CheckoutAttemptDraw(attempt), now); err != nil {
			return p, err
		}
		p.CheckoutSessionID = &current.ID
		if current.ExpiresAt.Before(p.ExpiresAt) {
			p.ExpiresAt = current.ExpiresAt
		}
		return p, nil
	}
	current, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: merchantID, ID: target.id})
	if err != nil {
		return p, err
	}
	if err := s.releaseLapsedCCBill(ctx, d, &current, now); err != nil {
		return p, err
	}
	due := max(current.Total-current.CreditedAmount, 0)
	if current.AmountPaid != nil {
		due = max(current.Total-*current.AmountPaid-current.CreditedAmount, 0)
	}
	switch {
	case current.CollectionOwner != string(billing.InvoiceCollectionEngine):
		return p, invoices.ErrNotPayable
	case current.PaymentStatus == string(billing.PaymentIntentProcessing) || current.PaymentStatus == string(billing.PaymentIntentRequiresAction):
		return p, invoices.ErrInProgress
	case !invoices.Payable(current), current.CustomerID != target.customer, due != target.total, current.Currency != target.currency:
		return p, invoices.ErrNotPayable
	}
	if err := s.deps.invoices.StillBuyable(ctx, q, target.invoice, now); err != nil {
		return p, err
	}
	p.Amount = due
	p.InvoiceID = &current.ID
	return p, nil
}

// openCollection writes a page or wallet collection and starts it on its
// payable.
func openCollection(ctx context.Context, q *gen.Queries, p gen.CreateCollectionParams, target payable) error {
	if err := q.CreateCollection(ctx, p); err != nil {
		return err
	}
	return startPayable(ctx, q, p.MerchantID, target, p.ID, p.PspID, nil, p.Now)
}

// startPayable points the payable at its live interactive collection.
func startPayable(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, target payable, operation, psp uuid.UUID, charged *uuid.UUID, now time.Time) error {
	if target.session != nil {
		n, err := q.StartCheckoutCollection(ctx, gen.StartCheckoutCollectionParams{
			MerchantID: merchantID, ID: target.id, OperationID: operation, PspID: psp, PaymentMethodID: charged, Now: now,
		})
		if err == nil && n != 1 {
			return ErrNotPayable
		}
		return err
	}
	n, err := q.StartInvoiceCollection(ctx, gen.StartInvoiceCollectionParams{
		MerchantID: merchantID, ID: target.id, OperationID: operation, PspID: psp, PaymentMethodID: charged, Now: now,
	})
	if err == nil && n != 1 {
		return invoices.ErrNotPayable
	}
	return err
}

// startActionPayable points the payable at its live direct charge action.
func startActionPayable(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, target payable, operation, psp uuid.UUID, charged *uuid.UUID, now time.Time) error {
	if target.session != nil {
		n, err := q.StartCheckoutActionCollection(ctx, gen.StartCheckoutActionCollectionParams{
			MerchantID: merchantID, ID: target.id, OperationID: operation, PspID: psp, PaymentMethodID: charged, Now: now,
		})
		if err == nil && n != 1 {
			return ErrNotPayable
		}
		return err
	}
	n, err := q.StartInvoiceActionCollection(ctx, gen.StartInvoiceActionCollectionParams{
		MerchantID: merchantID, ID: target.id, OperationID: operation, PspID: psp, PaymentMethodID: charged, Now: now,
	})
	if err == nil && n != 1 {
		return invoices.ErrNotPayable
	}
	return err
}

// setPayablePending also handles a result that settled during a retry by
// updating only the open document that still owns this attempt.
func (s *Collector) setPayablePending(ctx context.Context, d *db.DB, merchantID uuid.UUID, target payable, attemptID uuid.UUID, status billing.PaymentIntentStatus, now time.Time) error {
	q := d.Gen(ctx)
	if target.session != nil {
		_, err := q.SetCheckoutPaymentPending(ctx, gen.SetCheckoutPaymentPendingParams{
			MerchantID: merchantID, ID: target.id, OperationID: attemptID, PaymentStatus: string(status), Now: now,
		})
		return err
	}
	_, err := q.SetInvoicePending(ctx, gen.SetInvoicePendingParams{
		MerchantID: merchantID, ID: target.id, OperationID: attemptID, PaymentStatus: string(status), Now: now,
	})
	return err
}

func (s *Collector) declineHostedAttempt(ctx context.Context, d *db.DB, target payable, id uuid.UUID, failure *billing.PaymentFailure) error {
	if target.session != nil {
		return s.sessions.Declined(ctx, d, target.id, id, failure)
	}
	return s.deps.invoices.Declined(ctx, d, target.id, id, failure)
}

// CheckReturnURL refuses a return URL off the merchant's return origins.
func (s *Collector) CheckReturnURL(ctx context.Context, raw string) error {
	return s.validateReturnURLs(ctx, raw)
}

// HostedOption is the hosted-page PSP that takes the invoice: the one named, or
// the only one.
func HostedOption(options []InvoiceOption, psp uuid.UUID) (*InvoiceOption, error) {
	return pick(options, psp, func(o InvoiceOption) bool { return o.Hosted })
}

// invoiceHostedAction sends the customer to the collection's hosted page.
func invoiceHostedAction(attempt gen.BillingPaymentCollection) *billing.NextAction {
	link := railStateText(attempt.RailState, "checkout_url")
	if link == "" {
		return nil
	}
	psp := billing.PSPID(pspOf(attempt))
	return &billing.NextAction{Type: "redirect_to_url", URL: &link, PSPID: &psp, Transactions: []string{}, Payload: map[string]string{}}
}

// confirmInvoiceHosted reads the collection's Checkout Session: a paid one
// completes the invoice, a closed one returns it to requires_payment_method.
func (s *Collector) confirmInvoiceHosted(ctx context.Context, attempt gen.BillingPaymentCollection) (InvoiceCharge, error) {
	id := railStateText(attempt.RailState, "checkout_session_id")
	if id == "" {
		return InvoiceCharge{}, nil
	}
	session, err := s.stripeCheckoutSession(db.WithPSPID(ctx, pspOf(attempt)), id, false)
	if err != nil {
		return InvoiceCharge{}, err
	}
	switch {
	case session.Status == "complete" && (session.PaymentStatus == "paid" || session.PaymentStatus == "no_payment_required" || session.PaymentIntentStatus == "succeeded"):
		return InvoiceCharge{}, s.SettleInvoiceHosted(ctx, attempt.ID, session.ID, session.PaymentIntent, session.Currency, session.AmountTotal)
	case session.Status == "complete" && (session.PaymentIntentStatus == "requires_payment_method" || session.PaymentIntentStatus == "canceled"):
		return InvoiceCharge{Failed: true}, s.CloseInvoiceHosted(ctx, attempt.ID, true)
	case session.Status == "complete":
		return InvoiceCharge{}, s.holdHostedProcessing(ctx, attempt, s.now())
	case session.Status == "expired":
		return InvoiceCharge{Failed: true}, s.CloseInvoiceHosted(ctx, attempt.ID, false)
	}
	return InvoiceCharge{}, nil
}

// abandonInvoiceHosted expires the Checkout Session of a closed invoice's
// collection. A session paid first completes the invoice late instead.
func (s *Collector) abandonInvoiceHosted(ctx context.Context, attempt gen.BillingPaymentCollection) error {
	if attempt.CheckoutSessionID != nil {
		return s.expireLapsedPage(ctx, attempt, s.now())
	}
	id := railStateText(attempt.RailState, "checkout_session_id")
	if id == "" {
		return nil
	}
	session, err := s.stripeCheckoutSession(db.WithPSPID(ctx, pspOf(attempt)), id, true)
	if err != nil {
		return err
	}
	if session.Status == "complete" && (session.PaymentStatus == "paid" || session.PaymentStatus == "no_payment_required" || session.PaymentIntentStatus == "succeeded") {
		return s.SettleInvoiceHosted(ctx, attempt.ID, session.ID, session.PaymentIntent, session.Currency, session.AmountTotal)
	}
	return nil
}

// SettleInvoiceHosted completes the invoice a paid Checkout Session pays, in
// one transaction: the payment, completion and fulfilment. A replay of the
// same session answers the completed invoice.
func (s *Collector) SettleInvoiceHosted(ctx context.Context, attemptID uuid.UUID, sessionID, paymentIntent, currency string, amountMinor int64) error {
	if s.deps.invoices == nil {
		return errors.New("invoice settlement is unavailable")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	attempt, err := s.deps.db.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: attemptID})
	if err != nil {
		return err
	}
	if !stripeCheckoutCollection(attempt) || railStateText(attempt.RailState, "checkout_session_id") != sessionID {
		return fmt.Errorf("checkout session %s does not pay collection %s", sessionID, attemptID)
	}
	minor, err := moneyutil.NativeToRailMinorExact(attempt.Currency, attempt.Amount)
	if err != nil {
		return err
	}
	transaction := strings.TrimSpace(paymentIntent)
	if transaction == "" {
		transaction = sessionID
	}
	payment := uuidutil.DerivedV7(uuidutil.TimeOf(attemptID), uuid.NameSpaceURL, "openrails:order-payment:"+attemptID.String()+":"+transaction)
	// Stripe took the money whatever it took: other terms are recorded, never
	// refused.
	if !strings.EqualFold(attempt.Currency, currency) || int64(minor) != amountMinor {
		return s.holdMismatchedPage(ctx, attempt, payment, sessionID, paymentIntent, transaction, currency, amountMinor)
	}
	return s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := s.settleCollection(db.WithPSPID(ctx, pspOf(attempt)), s.deps.db.NewWithPgxTx(tx), attempt, invoices.Charge{PaymentID: payment, OperationID: attemptID, PSPID: pspOf(attempt),
			Rail: string(models.RailStripe), TransactionID: transaction, Amount: attempt.Amount, Currency: attempt.Currency, PurchasedAt: s.now(),
			Metadata: map[string]any{"stripe_payment_intent_id": paymentIntent}})
		return err
	})
}

// CloseInvoiceHosted ends a collection whose Checkout Session expired (or whose
// delayed payment failed): its invoice takes another payment.
func (s *Collector) CloseInvoiceHosted(ctx context.Context, attemptID uuid.UUID, failed bool) error {
	if s.deps.invoices == nil {
		return errors.New("invoice settlement is unavailable")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	attempt, err := s.deps.db.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: attemptID})
	if err != nil || !stripeCheckoutCollection(attempt) {
		return err
	}
	failure := &billing.PaymentFailure{Reason: billing.DeclinePaymentPageExpired, Message: "The payment page expired before you paid."}
	if failed {
		failure = &billing.PaymentFailure{Reason: "generic_decline", Message: "The payment was declined."}
	}
	return s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.deps.db.NewWithPgxTx(tx)
		if attempt.CheckoutSessionID != nil && s.sessions != nil {
			return s.sessions.Declined(ctx, d, *attempt.CheckoutSessionID, attemptID, failure)
		}
		// An expired page closes expired, as the expiry pass closes it.
		if !failed {
			if err := closeLapsed(ctx, d.Gen(ctx), attempt, s.now()); err != nil {
				return err
			}
		}
		if attempt.InvoiceID == nil {
			return errors.New("collection payable is unavailable")
		}
		return s.deps.invoices.Declined(ctx, d, *attempt.InvoiceID, attemptID, failure)
	})
}

// stripeCheckoutSession reads (or, with expire, expires) a Checkout Session
// on the context's Stripe PSP.
func (s *Collector) stripeCheckoutSession(ctx context.Context, id string, expire bool) (rails.HostedCheckoutSession, error) {
	if s == nil || s.deps == nil {
		return rails.HostedCheckoutSession{}, errors.New("stripe is unavailable")
	}
	hosted, ok := rails.As[rails.HostedCheckoutAdapter](s.deps.railsRegistry, models.RailStripe)
	if !ok {
		return rails.HostedCheckoutSession{}, errors.New("stripe is unavailable")
	}
	mid, _ := merchant.Require(ctx)
	target := rails.PSPTarget{MerchantID: mid, ID: db.PSPIDFromContext(ctx), Rail: models.RailStripe}
	if expire {
		return hosted.ExpireHostedCheckout(ctx, target, id)
	}
	return hosted.ReadHostedCheckout(ctx, target, id)
}

// CheckoutNextAction reads the current collection's customer action.
func (s *Collector) CheckoutNextAction(ctx context.Context, session *Session, principal billingauth.Payer, railReg *rails.Registry) (*billing.NextAction, error) {
	if session.CollectionID != nil {
		attempt, err := s.checkoutAttempt(ctx, session)
		if err != nil || attempt == nil {
			return nil, err
		}
		switch {
		case attempt.Rail == string(models.RailSolana):
			return s.solanaAction(checkoutPayable(session), *attempt), nil
		case stripeCheckoutCollection(*attempt), ccbillCollection(*attempt):
			return invoiceHostedAction(*attempt), nil
		}
		return nil, nil
	}
	if session.CollectionActionID == nil {
		return nil, nil
	}
	if railReg == nil && s.deps != nil {
		railReg = s.deps.railsRegistry
	}
	if railReg == nil {
		return nil, errors.New("checkout authentication is unavailable")
	}
	operation, err := s.checkoutAction(ctx, session)
	if err != nil {
		return nil, err
	}
	return s.authenticateAction(ctx, operation, principal, railReg)
}

// ConfirmCheckout verifies the current collection after the customer acted.
func (s *Collector) ConfirmCheckout(ctx context.Context, session *Session, principal billingauth.Payer, signature string) (InvoiceCharge, error) {
	if session.PaymentStatus != string(billing.PaymentIntentRequiresAction) && session.PaymentStatus != string(billing.PaymentIntentProcessing) {
		return InvoiceCharge{}, nil
	}
	if session.CollectionID != nil {
		attempt, err := s.checkoutAttempt(ctx, session)
		if err != nil || attempt == nil {
			return InvoiceCharge{}, err
		}
		switch {
		case attempt.Rail == string(models.RailSolana):
			return InvoiceCharge{}, s.confirmInvoiceSolana(ctx, *attempt, signature)
		case stripeCheckoutCollection(*attempt):
			return s.confirmInvoiceHosted(ctx, *attempt)
		case ccbillCollection(*attempt):
			return s.confirmCheckoutCCBill(ctx, *attempt)
		}
		return InvoiceCharge{}, nil
	}
	if session.CollectionActionID == nil {
		return InvoiceCharge{}, nil
	}
	operation, err := s.checkoutAction(ctx, session)
	if err != nil {
		return InvoiceCharge{}, err
	}
	if operation.Rail == string(models.RailStripe) {
		if _, err := s.confirmStripeAuthentication(ctx, operation.ID, principal); err != nil {
			return InvoiceCharge{}, err
		}
	} else if s.deps.intents != nil {
		if _, err := s.deps.intents.VerifyByID(ctx, operation.ID); err != nil {
			return InvoiceCharge{}, err
		}
	}
	current, err := intents.NewStore(s.deps.db).Get(ctx, operation.ID)
	if err != nil {
		return InvoiceCharge{}, err
	}
	return s.afterCardCharge(ctx, checkoutPayable(session), operation.ID, current)
}

func (s *Collector) checkoutAttempt(ctx context.Context, session *Session) (*gen.BillingPaymentCollection, error) {
	if session.CollectionID == nil {
		return nil, nil
	}
	attempt, err := s.deps.db.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{
		MerchantID: session.MerchantID, ID: *session.CollectionID,
	})
	if err != nil {
		return nil, err
	}
	if attempt.CheckoutSessionID == nil || *attempt.CheckoutSessionID != session.ID || customerOf(attempt) != sessionCustomerUUID(session.BillingCheckoutSession) {
		return nil, ErrCollectionConflict
	}
	return &attempt, nil
}

func (s *Collector) checkoutAction(ctx context.Context, session *Session) (gen.BillingAction, error) {
	operation, err := s.InvoiceOperation(ctx, *session.CollectionActionID)
	if err != nil {
		return gen.BillingAction{}, err
	}
	if operation.CheckoutSessionID == nil || *operation.CheckoutSessionID != session.ID || operation.CustomerID == nil || *operation.CustomerID != sessionCustomerUUID(session.BillingCheckoutSession) {
		return gen.BillingAction{}, ErrCollectionConflict
	}
	return operation, nil
}
