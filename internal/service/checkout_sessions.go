package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/payment"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// CreateMyCheckoutSession prepares the caller's purchase.
func (s *Service) CreateMyCheckoutSession(ctx context.Context, actor InvoiceActor, p billing.CreateMyCheckoutSessionParams, key string) (*billing.CheckoutSession, bool, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	if p.Cart && len(p.Lines) > 0 {
		return nil, false, apperr.Invalidf("choose the cart or lines").WithParam("lines")
	}
	in := checkout.CreateInput{
		CustomerID: actor.Customer.UUID(), Origin: billing.CheckoutSessionOriginCustomer, Lines: p.Lines, FromCart: p.Cart,
		ExpectedTotal: p.ExpectedTotal,
	}
	if key != "" {
		in.Key = "customer:" + actor.Customer.String() + ":" + key
		if in.Digest, err = checkoutRequestDigest(p); err != nil {
			return nil, false, err
		}
	}
	if !p.Cart {
		if in.LinesDigest, err = s.invoiceLinesDigest(ctx, p.Lines); err != nil {
			return nil, false, err
		}
	}
	session, replayed, err := s.rt.Checkouts.Create(ctx, in)
	if err != nil {
		return nil, false, err
	}
	view, err := s.checkoutView(ctx, session, &actor)
	return view, replayed, err
}

// CreateMerchantCheckoutSession prepares a purchaser's checkout from the
// merchant's backend.
func (s *Service) CreateMerchantCheckoutSession(ctx context.Context, p billing.CreateCheckoutSessionParams, key string) (*billing.CheckoutSession, bool, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	if p.PayURL != nil {
		return nil, false, apperr.Invalidf("checkout pay URLs are unavailable").WithParam("pay_url")
	}
	digest, err := checkoutRequestDigest(p)
	if err != nil {
		return nil, false, err
	}
	session, replayed, err := s.rt.Checkouts.Create(ctx, checkout.CreateInput{
		CustomerID: p.CustomerID.UUID(), Origin: billing.CheckoutSessionOriginMerchant, Lines: p.Lines,
		ExpectedTotal: p.ExpectedTotal, Key: "merchant:" + key, Digest: digest,
	})
	if err != nil {
		return nil, false, err
	}
	view, err := s.checkoutView(ctx, session, nil)
	return view, replayed, err
}

func checkoutRequestDigest(p any) ([]byte, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

func (s *Service) GetCheckoutSession(ctx context.Context, actor InvoiceActor, id billing.CheckoutSessionID) (*billing.CheckoutSession, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	session, err := s.rt.Checkouts.Get(ctx, id, actor.Customer.UUID())
	if err != nil {
		return nil, err
	}
	return s.checkoutView(ctx, session, &actor)
}

func (s *Service) ExpireCheckoutSession(ctx context.Context, id billing.CheckoutSessionID, customer uuid.UUID) (*billing.CheckoutSession, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	session, err := s.rt.Checkouts.Expire(ctx, id, customer)
	if err != nil {
		return nil, err
	}
	return s.checkoutView(ctx, session, nil)
}

func (s *Service) PayCheckoutSession(ctx context.Context, actor InvoiceActor, id billing.CheckoutSessionID, p billing.PayInvoiceParams, key string) (*billing.CheckoutSession, bool, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	session, err := s.rt.Checkouts.Get(ctx, id, actor.Customer.UUID())
	if err != nil {
		return nil, false, err
	}
	if session.Total != p.ExpectedTotal {
		return nil, false, invoices.ErrTotalChanged
	}
	pay, err := readInvoicePayment(&p.Payment, p.Reusable)
	if err != nil {
		return nil, false, err
	}
	if pay.hosted == nil {
		return nil, false, invoices.ErrOptionMissing
	}
	lines, err := s.checkoutFrozenQuote(ctx, session)
	if err != nil {
		return nil, false, err
	}
	user := &payment.CustomerIdentity{ID: session.CustomerID.String(), ClientIP: actor.ClientIP}
	outcome, err := s.rt.CollectionAttemptService.PayCheckoutHosted(ctx, session, payment.InvoicePayInput{
		Hosted: pay.hosted, User: user, Key: strings.TrimSpace(key), Prices: lines.prices, Products: lines.products,
	})
	if err != nil {
		return nil, false, err
	}
	current, err := s.rt.Checkouts.Get(ctx, id, actor.Customer.UUID())
	if err != nil {
		return nil, false, err
	}
	view, err := s.checkoutView(ctx, current, &actor)
	return view, outcome.Failed, err
}

func (s *Service) ConfirmCheckoutSession(ctx context.Context, actor InvoiceActor, id billing.CheckoutSessionID) (*billing.CheckoutSession, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	session, err := s.rt.Checkouts.Get(ctx, id, actor.Customer.UUID())
	if err != nil {
		return nil, err
	}
	if session.Status == string(billing.CheckoutSessionOpen) {
		if err := s.rt.CollectionAttemptService.ConfirmCheckoutHosted(ctx, session); err != nil {
			return nil, err
		}
		session, err = s.rt.Checkouts.Get(ctx, id, actor.Customer.UUID())
		if err != nil {
			return nil, err
		}
	}
	return s.checkoutView(ctx, session, &actor)
}

func (s *Service) checkoutFrozenQuote(ctx context.Context, session *checkout.Session) (frozenLines, error) {
	var out frozenLines
	for _, line := range session.Lines {
		if err := s.frozenLine(ctx, &out, line.PriceID, line.ProductID); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (s *Service) checkoutView(ctx context.Context, session *checkout.Session, actor *InvoiceActor) (*billing.CheckoutSession, error) {
	view := session.View()
	if view.Status != billing.CheckoutSessionOpen {
		return &view, nil
	}
	if actor != nil && actor.Present && view.Payment.Status == billing.InvoicePaymentRequiresAction {
		action, err := s.rt.CollectionAttemptService.CheckoutHostedAction(ctx, session)
		if err != nil {
			return nil, err
		}
		view.Payment.NextAction = action
	}
	lines, err := s.checkoutFrozenQuote(ctx, session)
	if err != nil {
		return nil, err
	}
	options, err := s.invoiceOptions(ctx, session.CustomerID, actor, lines.prices, lines.products)
	if err != nil {
		return nil, err
	}
	for _, option := range options {
		if option.Rail != billing.RailStripe {
			continue
		}
		for _, accept := range option.Accepts {
			if accept == "redirect" {
				option.Accepts, option.SavedPaymentMethodIDs = []string{"redirect"}, nil
				view.PaymentOptions = append(view.PaymentOptions, option)
				break
			}
		}
	}
	return &view, nil
}
