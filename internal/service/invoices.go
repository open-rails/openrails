package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/idempotency"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/paymentpage"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Invoices: a customer previews, buys (one call, or create then pay), confirms
// after acting, cancels and reads their own invoices. The invoice id is not a
// credential: every action is the customer's own, and another customer's
// invoice does not exist.

var (
	// ErrIdempotencyKeyInUse: the request first sent with the key is still
	// running.
	ErrIdempotencyKeyInUse = apperr.New(http.StatusConflict, billing.CodeIdempotencyKeyInUse, "The request first sent with this Idempotency-Key is still running.")
	errInvoiceKeyReused    = apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused, "The Idempotency-Key was first sent with a different request.")
	errInvoicesFenced      = apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "The merchant takes no invoices right now.")
)

// InvoiceActor is the customer acting on their invoices, as the request proved
// them. Principal is the interactive session paying needs. Present is the
// customer in person; Country (a trusted proxy's) and Language
// (Accept-Language) are their request's, recorded on a checkout only then.
type InvoiceActor struct {
	Customer  billing.CustomerID
	Principal billingauth.Payer
	ClientIP  string
	Present   bool
	Country   string
	Language  string
	Brand     string
}

// checkout is what the actor's request tells a checkout of its customer.
func (a InvoiceActor) checkout() invoices.RequestFacts {
	if !a.Present {
		return invoices.RequestFacts{}
	}
	return invoices.RequestFacts{IPCountry: a.Country, Language: a.Language, Brand: a.Brand}
}

// attribution is what of given a checkout keeps. A field it leaves out is
// counted, never the reason to refuse a sale.
func (s *Service) attribution(ctx context.Context, given *billing.Attribution) billing.Attribution {
	kept, drops := invoices.CheckAttribution(given)
	for _, drop := range drops {
		mid, _ := merchant.FromContext(ctx)
		logx.EmitMetric(ctx, s.Log, logx.MetricAttributionDropped, []any{"merchant_id", mid.String(), "field", drop.Field, "reason", drop.Reason})
	}
	return kept
}

const (
	invoicePayOperation = "invoice_pay"
)

// invoiceKeyResult is what a key's request answered: the invoice, and the
// answer replayed verbatim (its next action read again, since no client
// secret is stored).
type invoiceKeyResult struct {
	InvoiceID uuid.UUID         `json:"invoice_id"`
	Digest    []byte            `json:"digest"`
	Status    int               `json:"status,omitempty"`
	Code      billing.ErrorCode `json:"code,omitempty"`
	Invoice   *billing.Invoice  `json:"invoice,omitempty"`
}

// InvoiceAnswer is an invoice request's answer: the invoice, and Status 201
// (created), 200, or 402 when its payment failed (Code card_declined or
// payment_failed; payment.last_payment_error says why). Replayed: the
// Idempotency-Key's first request gave this answer.
type InvoiceAnswer struct {
	Invoice  *billing.Invoice
	Status   int
	Code     billing.ErrorCode
	Replayed bool
}

// invoicePayment is a request's payment: a saved card, a card just entered or
// a Solana wallet. keepDefault: a card pays without becoming the default.
type invoicePayment struct {
	method      uuid.UUID
	card        *checkout.InvoiceCard
	solana      *checkout.InvoiceSolana
	hosted      *checkout.InvoiceHosted
	keepDefault bool
}

func readInvoicePayment(p *billing.PaymentParams, reusable *bool, keepDefault bool) (invoicePayment, error) {
	if p == nil {
		if reusable != nil || keepDefault {
			return invoicePayment{}, apperr.Invalidf("reusable and keep_default apply to a card payment").WithParam("payment")
		}
		return invoicePayment{}, nil
	}
	pay, err := readPaymentParams(p, reusable)
	if keepDefault && err == nil && pay.method == uuid.Nil && pay.card == nil {
		return invoicePayment{}, apperr.Invalidf("keep_default applies to a card payment").WithParam("keep_default")
	}
	pay.keepDefault = keepDefault
	return pay, err
}

func readPaymentParams(p *billing.PaymentParams, reusable *bool) (invoicePayment, error) {
	saved := p.PaymentMethodID != nil && !p.PaymentMethodID.IsZero()
	token := strings.TrimSpace(p.Token) != ""
	directCard := p.Card != nil
	wallet := strings.TrimSpace(p.TokenSymbol) != ""
	hosted := strings.TrimSpace(p.ReturnURL) != ""
	switch {
	case btoi(saved)+btoi(token)+btoi(directCard)+btoi(wallet)+btoi(hosted) != 1:
		return invoicePayment{}, apperr.Invalidf("payment names exactly one of payment_method_id, token, card, token_symbol or return_url").WithParam("payment")
	case saved && (reusable != nil || p.PSPID != nil || p.BillingDetails != nil):
		return invoicePayment{}, apperr.Invalidf("psp_id, billing_details and reusable describe a new card").WithParam("payment")
	case saved:
		return invoicePayment{method: p.PaymentMethodID.UUID()}, nil
	case (wallet || hosted) && (reusable != nil || p.BillingDetails != nil):
		return invoicePayment{}, apperr.Invalidf("billing_details and reusable describe a new card").WithParam("payment")
	case hosted:
		pay := &checkout.InvoiceHosted{ReturnURL: strings.TrimSpace(p.ReturnURL)}
		if p.PSPID != nil {
			pay.PSPID = p.PSPID.UUID()
		}
		return invoicePayment{hosted: pay}, nil
	case wallet:
		pay := &checkout.InvoiceSolana{TokenSymbol: strings.TrimSpace(p.TokenSymbol)}
		if p.PSPID != nil {
			pay.PSPID = p.PSPID.UUID()
		}
		return invoicePayment{solana: pay}, nil
	}
	card := &checkout.InvoiceCard{Token: p.Token, Card: (*cardguard.Card)(p.Card), Billing: p.BillingDetails, Reusable: reusable}
	if p.PSPID != nil {
		card.PSPID = p.PSPID.UUID()
	}
	return invoicePayment{card: card}, nil
}

func (s *Service) invoiceAnswer(ctx context.Context, rt *invoiceRuntime, actor InvoiceActor, id uuid.UUID, status int, charged checkout.InvoiceCharge, replayed bool, err error) (InvoiceAnswer, error) {
	if err != nil {
		return InvoiceAnswer{}, err
	}
	view, err := s.invoiceView(ctx, rt, actor, id)
	if err != nil {
		return InvoiceAnswer{}, err
	}
	out := InvoiceAnswer{Invoice: view, Status: status, Replayed: replayed}
	if charged.Failed && view.Payment.Status == billing.PaymentIntentRequiresPaymentMethod {
		out.Status, out.Code = http.StatusPaymentRequired, billing.CodePaymentFailed
		if charged.Declined {
			out.Code = billing.CodeCardDeclined
		}
	}
	return out, nil
}

// replayInvoiceAnswer answers a key whose request finished with the answer it
// gave.
func (s *Service) replayInvoiceAnswer(ctx context.Context, rt *invoiceRuntime, actor InvoiceActor, rec *idempotency.Record, digest []byte) (InvoiceAnswer, error) {
	if rec.Status != idempotency.StatusSucceeded {
		return InvoiceAnswer{}, ErrIdempotencyKeyInUse
	}
	var result invoiceKeyResult
	if err := json.Unmarshal(rec.Result, &result); err != nil {
		return InvoiceAnswer{}, err
	}
	if string(result.Digest) != string(digest) {
		return InvoiceAnswer{}, errInvoiceKeyReused
	}
	if result.Invoice == nil {
		return InvoiceAnswer{}, errors.New("idempotency record holds no answer")
	}
	if result.Invoice.Payment.Status == billing.PaymentIntentRequiresAction {
		invoice, err := rt.Invoices.GetForCustomer(ctx, actor.Customer.UUID(), result.InvoiceID)
		if err != nil {
			return InvoiceAnswer{}, err
		}
		if result.Invoice.Payment.NextAction, err = rt.Attempts.InvoiceNextAction(ctx, invoice, actor.Principal, s.rt.Rails); err != nil {
			return InvoiceAnswer{}, err
		}
	}
	return InvoiceAnswer{Invoice: result.Invoice, Status: result.Status, Code: result.Code, Replayed: true}, nil
}

// settleInvoiceClaim records a key's answer, its next action left out.
func (s *Service) settleInvoiceClaim(ctx context.Context, claim *idempotency.Claim, invoice uuid.UUID, digest []byte, answer InvoiceAnswer, err error) {
	if err != nil {
		_ = claim.Fail(ctx, err)
		return
	}
	stored := *answer.Invoice
	stored.Payment.NextAction = nil
	raw, _ := json.Marshal(invoiceKeyResult{InvoiceID: invoice, Digest: digest, Status: answer.Status, Code: answer.Code, Invoice: &stored})
	_ = claim.Complete(ctx, raw)
}

// PayInvoice pays the customer's open invoice. One key is one attempt.
func (s *Service) PayInvoice(ctx context.Context, actor InvoiceActor, id billing.InvoiceID, params billing.PayParams, key string) (InvoiceAnswer, error) {
	defer params.Payment.Card.Zero()
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return InvoiceAnswer{}, err
	}
	defer release()
	rt, err := s.invoiceRuntime()
	if err != nil {
		return InvoiceAnswer{}, err
	}
	if params.Payment.Card != nil && (s.rt == nil || !config.DirectCardEnabled(s.rt.EffectiveConfig())) {
		return InvoiceAnswer{}, payments.ErrDirectCardNotEnabled
	}
	pay, err := readInvoicePayment(&params.Payment, params.Reusable, params.KeepDefault)
	if err != nil {
		return InvoiceAnswer{}, err
	}
	invoice, err := rt.Invoices.GetForCustomer(ctx, actor.Customer.UUID(), id.UUID())
	if err != nil {
		return InvoiceAnswer{}, err
	}
	if invoice.CollectionOwner != string(billing.InvoiceCollectionEngine) {
		return InvoiceAnswer{}, invoices.ErrNotPayable
	}
	// A usage invoice's collection is a durable operation that waits out
	// disabled writes and provider recovery itself.
	if invoice.Origin != string(billing.InvoiceOriginUsage) {
		if err := s.invoiceCustomerAllowed(ctx, actor.Customer); err != nil {
			return InvoiceAnswer{}, err
		}
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return InvoiceAnswer{}, err
	}
	digest := invoiceDigest(params)
	scoped := invoice.ID.String() + ":" + key
	claim, rec, err := rt.Idempotency.Begin(ctx, invoicePayOperation, scoped)
	if err != nil {
		return InvoiceAnswer{}, err
	}
	if claim == nil {
		return s.replayInvoiceAnswer(ctx, rt, actor, rec, digest)
	}
	work, stop := claim.Hold(ctx)
	work = db.WithCommitGuard(work, claim.InTx)
	var charged checkout.InvoiceCharge
	var replayed bool
	expectedTotal, expectedErr := moneyutil.ParseWire(invoice.Reg, invoice.Currency, params.ExpectedTotal)
	switch {
	case expectedErr != nil:
		err = apperr.Invalidf("expected_total: %v", expectedErr).WithParam("expected_total")
	case expectedTotal != invoice.AmountDue():
		err = invoices.ErrTotalChanged
	case invoice.Origin == string(billing.InvoiceOriginSubscription):
		charged, replayed, err = s.payRenewal(work, actor, invoice, pay, key)
	case invoice.Origin == string(billing.InvoiceOriginUsage):
		charged, replayed, err = s.payUsage(work, actor, invoice, pay, key)
	default:
		attemptID := checkout.CollectionID(mid.UUID(), invoice.ID, "pay:"+key)
		_, attemptErr := rt.DB.Gen(work).GetCollection(work, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: attemptID})
		if db.IsNotFound(attemptErr) {
			_, attemptErr = rt.DB.Gen(work).GetAction(work, gen.GetActionParams{MerchantID: mid.UUID(), ID: attemptID})
		}
		replayed = attemptErr == nil
		charged, err = s.payInvoice(work, rt, actor, invoice, pay, "pay:"+key)
	}
	stop() // before settling: a renewal never races the final state
	if errors.Is(context.Cause(work), idempotency.ErrClaimLost) || errors.Is(err, idempotency.ErrClaimLost) {
		return InvoiceAnswer{}, ErrIdempotencyKeyInUse
	}
	answer, err := s.invoiceAnswer(ctx, rt, actor, invoice.ID, http.StatusOK, charged, replayed, err)
	s.settleInvoiceClaim(ctx, claim, invoice.ID, digest, answer, err)
	return answer, err
}

// payInvoice pays a purchase. A saved card awaiting the customer's consent
// (its brand changed) is verified with them present first.
func (s *Service) payInvoice(ctx context.Context, rt *invoiceRuntime, actor InvoiceActor, invoice *invoices.Invoice, pay invoicePayment, key string) (checkout.InvoiceCharge, error) {
	if invoice.CollectionOwner != string(billing.InvoiceCollectionEngine) {
		return checkout.InvoiceCharge{}, invoices.ErrNotPayable
	}
	quote, err := s.frozenQuote(ctx, invoice)
	if err != nil {
		return checkout.InvoiceCharge{}, err
	}
	if err := s.reconsentPaying(ctx, actor.Customer.UUID(), pay.method, key); err != nil {
		return checkout.InvoiceCharge{}, err
	}
	user := &checkout.CustomerIdentity{ID: actor.Customer.String(), ClientIP: actor.ClientIP}
	identify := func(ctx context.Context, user *checkout.CustomerIdentity) error { return s.identify(ctx, actor, user) }
	return rt.Attempts.PayInvoice(ctx, checkout.InvoicePayInput{Invoice: invoice, PaymentMethodID: pay.method, Card: pay.card, Solana: pay.solana, Hosted: pay.hosted, KeepDefault: pay.keepDefault, Key: key, User: user,
		Identify: identify, Prices: quote.prices, Products: quote.products})
}

// identify names the customer to a provider's own page (a CCBill FlexForm):
// the verified email and username their credential carries, else the
// merchant's directory's.
func (s *Service) identify(ctx context.Context, actor InvoiceActor, user *checkout.CustomerIdentity) error {
	if p := actor.Principal; p.EmailVerified && strings.TrimSpace(p.Email) != "" {
		email := strings.TrimSpace(p.Email)
		user.Email = &email
	}
	user.Username = strings.TrimSpace(actor.Principal.Username)
	if (user.Email != nil && user.Username != "") || s.rt.Contacts == nil {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	found, err := s.rt.Contacts.Contacts(ctx, mid, []uuid.UUID{actor.Customer.UUID()})
	if err != nil {
		return err
	}
	contact, ok := found[actor.Customer.UUID()]
	if !ok {
		return nil
	}
	if email := strings.TrimSpace(contact.Email); user.Email == nil && email != "" {
		user.Email = &email
	}
	if user.Username == "" {
		user.Username = strings.TrimSpace(contact.Username)
	}
	return nil
}

// ConfirmInvoice reads the provider after the customer completed next_action;
// an attempt that failed answers 402.
func (s *Service) ConfirmInvoice(ctx context.Context, actor InvoiceActor, id billing.InvoiceID, params billing.ConfirmParams) (InvoiceAnswer, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return InvoiceAnswer{}, err
	}
	defer release()
	rt, err := s.invoiceRuntime()
	if err != nil {
		return InvoiceAnswer{}, err
	}
	invoice, err := rt.Invoices.GetForCustomer(ctx, actor.Customer.UUID(), id.UUID())
	if err != nil {
		return InvoiceAnswer{}, err
	}
	var signature string
	if params.Signature != nil {
		signature = strings.TrimSpace(*params.Signature)
	}
	charged, err := rt.Attempts.ConfirmInvoice(ctx, invoice, actor.Principal, signature)
	return s.invoiceAnswer(ctx, rt, actor, invoice.ID, http.StatusOK, charged, false, err)
}

// GetInvoice reads the customer's own invoice.
func (s *Service) GetInvoice(ctx context.Context, actor InvoiceActor, id billing.InvoiceID) (*billing.Invoice, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rt, err := s.invoiceRuntime()
	if err != nil {
		return nil, err
	}
	invoice, err := rt.Invoices.GetForCustomer(ctx, actor.Customer.UUID(), id.UUID())
	if err != nil {
		return nil, err
	}
	return s.viewOf(ctx, rt, actor, invoice)
}

// ListInvoices pages the customer's own invoices, newest first. A list carries
// no next_action or payment options; read the invoice for them.
func (s *Service) ListInvoices(ctx context.Context, actor InvoiceActor, params billing.InvoiceListParams) (billing.ListPage[billing.Invoice], error) {
	if actor.Customer.IsZero() {
		return billing.ListPage[billing.Invoice]{}, invoices.ErrNotFound
	}
	params.CustomerID = actor.Customer
	return s.listInvoices(ctx, params, true)
}

// ListMerchantInvoices pages the merchant's invoices for staff, newest first.
func (s *Service) ListMerchantInvoices(ctx context.Context, params billing.InvoiceListParams) (billing.ListPage[billing.Invoice], error) {
	return s.listInvoices(ctx, params, false)
}

// GetMerchantInvoice reads one invoice for staff. Staff never pay, so it carries
// no next_action.
func (s *Service) GetMerchantInvoice(ctx context.Context, id billing.InvoiceID) (*billing.Invoice, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rt, err := s.invoiceRuntime()
	if err != nil {
		return nil, err
	}
	invoice, err := rt.Invoices.Get(ctx, id.UUID())
	if err != nil {
		return nil, err
	}
	view, err := invoice.View(nil, nil)
	if err != nil {
		return nil, err
	}
	return &view, s.markDelinquent(ctx, &view)
}

// listInvoices pages invoices.
func (s *Service) listInvoices(ctx context.Context, params billing.InvoiceListParams, excludeMerchantDrafts bool) (billing.ListPage[billing.Invoice], error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.ListPage[billing.Invoice]{}, err
	}
	defer release()
	rt, err := s.invoiceRuntime()
	if err != nil {
		return billing.ListPage[billing.Invoice]{}, err
	}
	if params.IDs != nil {
		ids := make([]uuid.UUID, len(params.IDs))
		for i, id := range params.IDs {
			ids[i] = id.UUID()
		}
		rows, err := rt.Invoices.ListByIDs(ctx, ids, excludeMerchantDrafts)
		if err != nil {
			return billing.ListPage[billing.Invoice]{}, err
		}
		out := billing.ListPage[billing.Invoice]{Items: make([]billing.Invoice, 0, len(rows))}
		for _, o := range rows {
			if params.CustomerID.IsZero() || o.CustomerID == params.CustomerID.UUID() {
				view, err := o.View(nil, nil)
				if err != nil {
					return billing.ListPage[billing.Invoice]{}, err
				}
				out.Items = append(out.Items, view)
			}
		}
		return out, s.markDelinquentPage(ctx, out.Items)
	}
	filter := invoices.ListFilter{ExcludeMerchantDrafts: excludeMerchantDrafts}
	if !params.CustomerID.IsZero() {
		filter.CustomerID = new(params.CustomerID.UUID())
	}
	if !params.PriceID.IsZero() {
		price, err := s.rt.PriceService.GetByPublicID(ctx, params.PriceID)
		if db.IsNotFound(err) {
			return billing.ListPage[billing.Invoice]{Items: []billing.Invoice{}}, nil
		}
		if err != nil {
			return billing.ListPage[billing.Invoice]{}, err
		}
		filter.PriceID = &price.ID
	}
	if params.Status != "" {
		filter.Status = new(string(params.Status))
	}
	if params.Origin != "" {
		filter.Origin = new(string(params.Origin))
	}
	if !params.SubscriptionID.IsZero() {
		filter.SubscriptionID = new(params.SubscriptionID.UUID())
	}
	if params.Overdue {
		filter.OverdueAt = new(s.now())
	}
	page, err := rt.Invoices.List(ctx, filter, params.PageRequest)
	if err != nil {
		return billing.ListPage[billing.Invoice]{}, err
	}
	out := billing.ListPage[billing.Invoice]{Items: make([]billing.Invoice, len(page.Items)), HasMore: page.HasMore, Next: page.Next}
	for i, o := range page.Items {
		if out.Items[i], err = o.View(nil, nil); err != nil {
			return billing.ListPage[billing.Invoice]{}, err
		}
	}
	return out, s.markDelinquentPage(ctx, out.Items)
}

// invoiceView is the invoice as its customer reads it, with the next action of a
// payment awaiting them and the options of an open invoice.
func (s *Service) invoiceView(ctx context.Context, rt *invoiceRuntime, actor InvoiceActor, id uuid.UUID) (*billing.Invoice, error) {
	invoice, err := rt.Invoices.GetForCustomer(ctx, actor.Customer.UUID(), id)
	if err != nil {
		return nil, err
	}
	return s.viewOf(ctx, rt, actor, invoice)
}

// viewOf is invoiceView of a loaded invoice.
func (s *Service) viewOf(ctx context.Context, rt *invoiceRuntime, actor InvoiceActor, invoice *invoices.Invoice) (*billing.Invoice, error) {
	var err error
	var next *billing.NextAction
	if invoice.CollectionOwner == string(billing.InvoiceCollectionEngine) && invoice.AwaitsCustomer() {
		if next, err = rt.Attempts.InvoiceNextAction(ctx, invoice, actor.Principal, s.rt.Rails); err != nil {
			return nil, err
		}
	}
	options, err := s.openInvoiceOptions(ctx, invoice, &actor)
	if err != nil {
		return nil, err
	}
	view, err := invoice.View(next, options)
	if err != nil {
		return nil, err
	}
	return &view, s.markDelinquent(ctx, &view)
}

// openInvoiceOptions are what can pay an open invoice, each with the invoice's
// failed attempts through it and merchant checkout.fallbacks applied; none for
// any other invoice.
func (s *Service) openInvoiceOptions(ctx context.Context, invoice *invoices.Invoice, actor *InvoiceActor) ([]billing.PaymentOption, error) {
	var options []billing.PaymentOption
	var err error
	switch {
	case invoice.CollectionOwner != string(billing.InvoiceCollectionEngine):
		return nil, nil
	case invoice.Status != string(billing.InvoiceOpen) || invoice.PaymentStatus == string(billing.PaymentIntentProcessing):
		return nil, nil
	case invoice.Origin == string(billing.InvoiceOriginSubscription):
		options, err = s.renewalOptions(ctx, invoice)
	case invoice.Origin == string(billing.InvoiceOriginUsage):
		options, err = s.usageOptions(ctx, invoice)
	default:
		quote, qerr := s.frozenQuote(ctx, invoice)
		if qerr != nil {
			return nil, qerr
		}
		failed, ferr := s.rt.Collector.FailedAttempts(ctx, invoice.ID)
		if ferr != nil {
			return nil, ferr
		}
		return s.invoiceOptions(ctx, invoice.CustomerID, actor, quote.prices, quote.products, failed, checkout.OptionFilter{
			Discounted: invoice.DiscountAmount > 0,
			Shipping:   invoice.ShippingAmount > 0,
			Taxed:      invoice.TaxAmount > 0,
			Credited:   invoice.CreditedAmount > 0,
		})
	}
	if err != nil || len(options) == 0 {
		return options, err
	}
	failed, err := s.rt.Collector.FailedAttempts(ctx, invoice.ID)
	if err != nil {
		return nil, err
	}
	for i := range options {
		options[i].FailedAttempts = failed[options[i].PSPID.UUID()]
	}
	return options, nil
}

type frozenLines struct {
	prices   []*models.Price
	products []*models.Product
}

// frozenQuote reads the catalog rows an invoice's lines name, for routing.
func (s *Service) frozenQuote(ctx context.Context, invoice *invoices.Invoice) (frozenLines, error) {
	var out frozenLines
	for _, l := range invoice.Lines {
		if l.PriceID == nil || l.ProductID == nil {
			return out, invoices.ErrNotPayable
		}
		if err := s.frozenLine(ctx, &out, *l.PriceID, *l.ProductID); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (s *Service) frozenLine(ctx context.Context, out *frozenLines, priceID, productID uuid.UUID) error {
	price, err := s.rt.PriceService.GetByID(ctx, priceID)
	if err != nil {
		return err
	}
	product, err := s.rt.ProductService.GetByID(ctx, productID)
	if err != nil {
		return err
	}
	out.prices, out.products = append(out.prices, price), append(out.products, product)
	return nil
}

// invoiceOptions are the PSPs that sell the lines, filtered by the merchant's
// checkout.fallbacks using failed attempts per PSP. For customer, the customer
// reading them, a CCBill option names what its page still needs (identify).
func (s *Service) invoiceOptions(ctx context.Context, customer uuid.UUID, actor *InvoiceActor, prices []*models.Price, products []*models.Product, failed map[uuid.UUID]int, filter checkout.OptionFilter) ([]billing.PaymentOption, error) {
	if page, ok := paymentpage.FromContext(ctx); ok && !page.SavedPaymentMethods {
		customer = uuid.Nil
	}
	options, err := s.rt.Collector.CustomerInvoiceOptions(ctx, customer, prices, products)
	if err != nil {
		return nil, err
	}
	options = checkout.FilterInvoiceOptions(options, filter, prices)
	out := make([]billing.PaymentOption, 0, len(options))
	keyOf := make(map[uuid.UUID]string, len(options))
	for _, o := range options {
		var saved []billing.PaymentMethodID
		for _, id := range o.SavedPaymentMethodIDs {
			saved = append(saved, billing.PaymentMethodID(id))
		}
		keyOf[o.PSPID] = o.PSPKey
		option := billing.PaymentOption{
			PSPID:                 billing.PSPID(o.PSPID),
			Rail:                  billing.Rail(o.Rail),
			Accepts:               o.Accepts(),
			SavedPaymentMethodIDs: saved,
			FailedAttempts:        failed[o.PSPID],
		}
		if actor != nil && o.Rail == string(models.RailCCBill) {
			// A hint only: paying checks again, so a directory outage
			// leaves the option without it rather than failing the read.
			user := &checkout.CustomerIdentity{ID: actor.Customer.String()}
			if err := s.identify(ctx, *actor, user); err != nil {
				s.Log.WarnContext(ctx, "ccbill option: cannot read the customer's identity", logx.Err(err), "customer_id", actor.Customer.String())
			} else {
				option.Requires = checkout.CCBillIdentityMissing(user)
			}
		}
		out = append(out, option)
	}
	fallbacks, err := s.rt.Collector.CheckoutFallbacks(ctx)
	if err != nil {
		return nil, err
	}
	if len(fallbacks) == 0 {
		return out, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	shown, err := s.rt.Merchants.BrowserPSPs(ctx, mid, PSPArmed(s.rt.RailConfigs))
	if err != nil {
		return nil, err
	}
	return checkout.FilterFallbackOptions(fallbacks, out, keyOf, shown), nil
}

// invoiceCustomerAllowed refuses every customer of a merchant whose provider
// writes are fenced.
func (s *Service) invoiceCustomerAllowed(ctx context.Context, _ billing.CustomerID) error {
	if err := s.rt.Collector.TakesInvoices(ctx); err != nil {
		if errors.Is(err, checkout.ErrProviderWritesDisabled) {
			return err
		}
		return errInvoicesFenced
	}
	return nil
}

type invoiceRuntime struct {
	Invoices    *invoices.Service
	Attempts    *checkout.Collector
	Idempotency *idempotency.Store
	DB          interface {
		Gen(context.Context) *gen.Queries
	}
}

func (s *Service) invoiceRuntime() (*invoiceRuntime, error) {
	rt, err := s.runtime()
	if err != nil {
		return nil, err
	}
	if rt.Invoices == nil || rt.Collector == nil || rt.Idempotency == nil || rt.DB == nil || rt.PriceService == nil || rt.ProductService == nil {
		return nil, errors.New("billing service: invoices unavailable")
	}
	return &invoiceRuntime{Invoices: rt.Invoices, Attempts: rt.Collector, Idempotency: rt.Idempotency, DB: rt.DB}, nil
}

// cardDisplayDigestSuffix encodes non-PCI display metadata for a direct card
// so idempotency digests distinguish different cards without ever touching PAN
// or CVV.
func cardDisplayDigestSuffix(c *billing.Card) []byte {
	if c == nil {
		return nil
	}
	month, year := c.ExpiryMonthYear()
	return []byte(fmt.Sprintf("\x00card:%s:%s:%02d:%04d", c.Brand(), c.LastFour(), month, year))
}

func invoiceDigest(v any) []byte {
	raw, _ := json.Marshal(v)
	switch p := v.(type) {
	case billing.PayParams:
		raw = append(raw, cardDisplayDigestSuffix(p.Payment.Card)...)
	case *billing.PayParams:
		if p != nil {
			raw = append(raw, cardDisplayDigestSuffix(p.Payment.Card)...)
		}
	}
	sum := sha256.Sum256(raw)
	return sum[:]
}

// RecordPayment records money the merchant received outside OpenRails for an
// invoice: part or all of what a usage invoice owes, or another invoice's total.
// created is false when the same remittance was already recorded.
func (s *Service) RecordPayment(ctx context.Context, params billing.RecordExternalPaymentParams) (payment *gen.BillingPayment, created bool, err error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	rt, err := s.invoiceRuntime()
	if err != nil {
		return nil, false, err
	}
	invoice, err := rt.Invoices.Get(ctx, params.InvoiceID.UUID())
	if err != nil {
		return nil, false, err
	}
	if invoice.CollectionOwner != string(billing.InvoiceCollectionEngine) {
		return nil, false, invoices.ErrNotPayable
	}
	remitAmount, err := moneyutil.ParseWire(invoice.Reg, invoice.Currency, params.Amount)
	if err != nil {
		return nil, false, apperr.Invalidf("amount: %v", err).WithParam("amount")
	}
	if invoice.Origin == string(billing.InvoiceOriginUsage) {
		payment, created, err = s.collector().RecordUsageRemittance(ctx, checkout.UsageRemittance{InvoiceID: invoice.ID, Amount: remitAmount, TransactionID: params.TransactionID, PaidAt: params.PaidAt})
		if errors.Is(err, checkout.ErrUsageActionNotAllowed) {
			err = errUsageActionRefused
		}
		return payment, created, err
	}
	return rt.Invoices.RecordRemittance(ctx, invoices.Remittance{InvoiceID: params.InvoiceID.UUID(), Amount: remitAmount, TransactionID: params.TransactionID, PaidAt: params.PaidAt})
}

// Merchant invoices: the merchant's backend prices lines for a customer and
// creates an unpaid invoice they pay on the merchant's own site. Merchants
// never pay: no merchant route takes a payment.

// PreviewMerchantInvoice prices lines for one customer without writing.
func (s *Service) PreviewMerchantInvoice(ctx context.Context, params billing.PreviewParams) (*billing.Preview, error) {
	if params.CustomerID.IsZero() {
		return nil, apperr.Invalidf("customer_id required").WithParam("customer_id")
	}
	return s.previewCheckout(ctx, params.CustomerID, nil, billing.PreviewMyCheckoutSessionParams{Lines: params.Lines, DiscountCode: params.DiscountCode, TaxAddress: params.TaxAddress})
}

// CreateMerchantInvoice creates an unpaid invoice for a customer, sent for
// them to pay or charged to their default card (collection_method). key is the
// request's Idempotency-Key, kept on the invoice and unique per merchant: the
// same key answers the same invoice (replayed), another body with it (another
// customer's included) is idempotency_key_reused.
func (s *Service) CreateMerchantInvoice(ctx context.Context, params billing.CreateInvoiceParams, key string) (*billing.Invoice, bool, error) {
	if field := cardguard.PANField(params); field != "" {
		return nil, false, apperr.Invalidf("a card number is accepted only in a card field").WithParam(field)
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	rt, err := s.invoiceRuntime()
	if err != nil {
		return nil, false, err
	}
	if params.CustomerID.IsZero() {
		return nil, false, apperr.Invalidf("customer_id required").WithParam("customer_id")
	}
	if err := invoices.CheckLines(params.Lines); err != nil {
		return nil, false, err
	}
	if key, err = RequireIdempotencyKey(key); err != nil {
		return nil, false, err
	}
	if err := s.invoiceCustomerAllowed(ctx, params.CustomerID); err != nil {
		return nil, false, err
	}
	digest, err := s.invoiceCreationDigest(ctx, params, params.Lines)
	if err != nil {
		return nil, false, err
	}
	scoped := "app:" + key
	existing, err := rt.Invoices.ByIdempotencyKey(ctx, scoped)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		if string(existing.RequestDigest) != string(digest) {
			return nil, false, errInvoiceKeyReused
		}
		view, err := s.merchantInvoiceView(ctx, existing)
		if err != nil {
			return nil, true, err
		}
		if view.PayURLExpiresAt != nil {
			recovered, err := paymentpage.ReplayURL(ctx, rt.DB.Gen(ctx), s.rt.CheckoutOrigin(), existing.BillingInvoice, s.now())
			if err != nil {
				return nil, true, err
			}
			if recovered != "" {
				view.PayURL = &recovered
			}
		}
		return view, true, nil
	}
	now := s.now()
	draft := params.AutoFinalize != nil && !*params.AutoFinalize
	if draft && params.PayURL != nil {
		return nil, false, apperr.Invalidf("a draft invoice cannot have a pay_url before finalization; pass pay_url to finalize").WithParam("pay_url")
	}
	// A pay URL is checked before the invoice exists; it expires on its own,
	// and the invoice stays open after it.
	var attach func(context.Context, *gen.Queries, uuid.UUID) error
	var payURL string
	if params.PayURL != nil {
		var err error
		attach, err = s.prepareMerchantPayURL(ctx, *params.PayURL, now, &payURL)
		if err != nil {
			return nil, false, err
		}
	}
	invoice, err := rt.Invoices.Create(ctx, invoices.CreateInput{
		CustomerID: params.CustomerID.UUID(), Origin: billing.InvoiceOriginMerchant, Lines: params.Lines,
		Draft: draft, Memo: params.Memo, DueAt: params.DueAt, Metadata: params.Metadata, TaxAddress: params.TaxAddress,
		IdempotencyKey: scoped, RequestDigest: digest, CollectionMethod: params.CollectionMethod, Attach: attach,
	})
	if err != nil {
		if db.IsUniqueViolation(err) {
			return nil, false, ErrIdempotencyKeyInUse
		}
		return nil, false, err
	}
	if params.PayURL != nil {
		s.schedulePaymentDomainRegistration(ctx)
	}
	view, err := s.merchantInvoiceView(ctx, invoice)
	if err == nil && payURL != "" && view.PayURLExpiresAt != nil {
		// Only creation and its authenticated retry return the capability.
		view.PayURL = &payURL
	}
	return view, false, err
}

func (s *Service) prepareMerchantPayURL(ctx context.Context, params billing.InvoicePayURLParams, now time.Time, payURL *string) (func(context.Context, *gen.Queries, uuid.UUID) error, error) {
	origin := s.rt.CheckoutOrigin()
	if origin == "" {
		return nil, apperr.New(http.StatusBadRequest, billing.CodePayURLUnavailable, "this deployment serves no checkout origin").WithParam("pay_url")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	allowed, err := s.rt.ReturnOrigins(ctx, mid)
	if err != nil {
		return nil, err
	}
	plan, err := paymentpage.Plan(params, billing.InvoiceID{}, now, allowed)
	if err != nil {
		return nil, err
	}
	if plan.Embedded {
		if _, err := s.embedOrigins(ctx); err != nil {
			if errors.Is(err, errEmbedOriginsRequired) {
				err = errEmbedOriginsRequired.WithParam("pay_url.embedded")
			}
			return nil, err
		}
	}
	return func(ctx context.Context, q *gen.Queries, id uuid.UUID) error {
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		c, err := paymentpage.Plan(params, billing.InvoiceID(id), now, allowed)
		if err != nil {
			return err
		}
		url, err := paymentpage.Attach(ctx, q, origin, mid, c, now)
		if err != nil {
			return err
		}
		*payURL = url
		return nil
	}, nil
}

func (s *Service) schedulePaymentDomainRegistration(ctx context.Context) {
	// A Stripe PSP declared before the checkout origin was served is
	// registered as its payment-method domain now.
	if mid, err := merchant.Require(ctx); err == nil {
		s.rt.Go("payment domain registration", func(ctx context.Context) {
			if err := s.rt.RegisterPaymentDomain(ctx, mid); err != nil && ctx.Err() == nil {
				s.Log.WarnContext(ctx, "payment domain: cannot queue its registration", logx.Err(err), "merchant_id", mid.String())
			}
		})
	}
}

// UpdateDraftInvoice updates lines, memo, due_at, or metadata on an editable
// draft merchant invoice. Refuses finalized invoices with 409.
func (s *Service) UpdateDraftInvoice(ctx context.Context, id billing.InvoiceID, params billing.UpdateInvoiceParams) (*billing.Invoice, error) {
	if field := cardguard.PANField(params); field != "" {
		return nil, apperr.Invalidf("a card number is accepted only in a card field").WithParam(field)
	}
	if id.IsZero() {
		return nil, apperr.Invalidf("invoice id required").WithParam("id")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rt, err := s.invoiceRuntime()
	if err != nil {
		return nil, err
	}
	invoice, err := rt.Invoices.UpdateDraft(ctx, id.UUID(), invoices.UpdateDraftInput{
		Lines:    params.Lines,
		Memo:     params.Memo,
		DueAt:    params.DueAt,
		Metadata: params.Metadata,
	})
	if err != nil {
		return nil, err
	}
	return s.merchantInvoiceView(ctx, invoice)
}

// DeleteDraftInvoice deletes an editable draft merchant invoice and its lines.
// Refuses finalized invoices with 409.
func (s *Service) DeleteDraftInvoice(ctx context.Context, id billing.InvoiceID) error {
	if id.IsZero() {
		return apperr.Invalidf("invoice id required").WithParam("id")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return err
	}
	defer release()
	rt, err := s.invoiceRuntime()
	if err != nil {
		return err
	}
	return rt.Invoices.DeleteDraft(ctx, id.UUID())
}

// FinalizeInvoice finalizes a draft merchant invoice: allocates its sequential
// invoice number, sets finalized_at, transitions to open (or paid if zero-total
// or paid from a merchant unit balance), optionally attaches a pay URL, and
// emits invoice.finalized.
func (s *Service) FinalizeInvoice(ctx context.Context, id billing.InvoiceID, params billing.FinalizeInvoiceParams) (*billing.Invoice, error) {
	if field := cardguard.PANField(params); field != "" {
		return nil, apperr.Invalidf("a card number is accepted only in a card field").WithParam(field)
	}
	if id.IsZero() {
		return nil, apperr.Invalidf("invoice id required").WithParam("id")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rt, err := s.invoiceRuntime()
	if err != nil {
		return nil, err
	}
	now := s.now()
	var attach func(context.Context, *gen.Queries, uuid.UUID) error
	var payURL string
	if params.PayURL != nil {
		attach, err = s.prepareMerchantPayURL(ctx, *params.PayURL, now, &payURL)
		if err != nil {
			return nil, err
		}
	}
	invoice, err := rt.Invoices.FinalizeDraft(ctx, id.UUID(), invoices.FinalizeInput{Attach: attach})
	if err != nil {
		return nil, err
	}
	if params.PayURL != nil {
		s.schedulePaymentDomainRegistration(ctx)
	}
	view, err := s.merchantInvoiceView(ctx, invoice)
	if err == nil && payURL != "" && view.PayURLExpiresAt != nil {
		view.PayURL = &payURL
	}
	return view, err
}

// embedOrigins are the origins the merchant registered to frame its
// embedded pay URLs: embed_origins_required without one.
func (s *Service) embedOrigins(ctx context.Context) ([]string, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if s.rt.Merchants == nil {
		return nil, errEmbedOriginsRequired
	}
	_, settings, err := s.rt.Merchants.MerchantSettings(ctx, mid)
	if err != nil {
		return nil, err
	}
	origins := merchantconfig.EmbedOrigins(settings)
	if len(origins) == 0 {
		return nil, errEmbedOriginsRequired
	}
	return origins, nil
}

var errEmbedOriginsRequired = apperr.New(http.StatusBadRequest, billing.CodeEmbedOriginsRequired,
	"an embedded pay URL needs the origins that may frame it: the merchant's settings checkout.embed_origins")

// embeddedCheckoutOrigin validates the merchant origin for a customer's embedded link.
func (s *Service) embeddedCheckoutOrigin(ctx context.Context, embedded bool) (string, error) {
	if !embedded {
		return "", apperr.Invalidf("pay_url.embedded is true: a customer's pay URL is framed by the merchant's registered origins").WithParam("pay_url.embedded")
	}
	origin := s.rt.CheckoutOrigin()
	if origin == "" {
		return "", apperr.New(http.StatusBadRequest, billing.CodePayURLUnavailable, "this deployment serves no checkout origin").WithParam("pay_url")
	}
	if _, err := s.embedOrigins(ctx); err != nil {
		return "", err
	}
	return origin, nil
}

// VoidMerchantInvoice withdraws an open invoice the merchant created.
func (s *Service) VoidMerchantInvoice(ctx context.Context, id billing.InvoiceID) (*billing.Invoice, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rt, err := s.invoiceRuntime()
	if err != nil {
		return nil, err
	}
	invoice, err := rt.Invoices.VoidMerchantInvoice(ctx, id.UUID())
	if err != nil {
		return nil, err
	}
	return s.merchantInvoiceView(ctx, invoice)
}

// merchantInvoiceView is an invoice as the merchant reads it: what can pay it,
// never a next action (only its customer pays).
func (s *Service) merchantInvoiceView(ctx context.Context, invoice *invoices.Invoice) (*billing.Invoice, error) {
	options, err := s.openInvoiceOptions(ctx, invoice, nil)
	if err != nil {
		return nil, err
	}
	view, err := invoice.View(nil, options)
	if err != nil {
		return nil, err
	}
	return &view, nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
