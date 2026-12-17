package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/paymentpage"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// PreviewCheckoutSession prices the given lines for the customer.
func (s *Service) PreviewCheckoutSession(ctx context.Context, actor InvoiceActor, p billing.PreviewMyCheckoutSessionParams) (*billing.Preview, error) {
	return s.previewCheckout(ctx, actor.Customer, &actor, p)
}

// PreviewMerchantCheckoutSession prices a checkout for the merchant's customer
// (or pre-login when CustomerID is omitted).
func (s *Service) PreviewMerchantCheckoutSession(ctx context.Context, p billing.PreviewParams) (*billing.Preview, error) {
	return s.previewCheckout(ctx, p.CustomerID, nil, billing.PreviewMyCheckoutSessionParams{
		Lines:              p.Lines,
		DiscountCode:       p.DiscountCode,
		TaxAddress:         p.TaxAddress,
		CollectShipping:    p.CollectShipping,
		ShippingAddress:    p.ShippingAddress,
		ShippingAddressID:  p.ShippingAddressID,
		ShippingOptionID:   p.ShippingOptionID,
		ShippingOptionCode: p.ShippingOptionCode,
	})
}

func (s *Service) previewCheckout(ctx context.Context, customer billing.CustomerID, actor *InvoiceActor, p billing.PreviewMyCheckoutSessionParams) (*billing.Preview, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if _, err := s.invoiceRuntime(); err != nil {
		return nil, err
	}
	shipOpts := invoices.QuoteShippingOptions{
		CollectShipping:       p.CollectShipping,
		ShippingAddress:       p.ShippingAddress,
		ShippingAddressID:     p.ShippingAddressID.UUID(),
		SelectedOptionID:      p.ShippingOptionID,
		SelectedCode:          p.ShippingOptionCode,
		AllowMissingAddress:   true,
		AllowMissingSelection: true,
	}
	quote, err := s.rt.Checkouts.Preview(ctx, customer.UUID(), p.Lines, p.DiscountCode, p.TaxAddress, shipOpts)
	if err != nil {
		return nil, err
	}
	var options []billing.PaymentOption
	if (quote.AmountDue() > 0 || quote.HasRecurring()) && !invoices.InMerchantUnit(quote.Currency) {
		options, err = s.invoiceOptions(ctx, customer.UUID(), actor, quote.Prices(), quote.Products(), nil, checkout.OptionFilter{
			Discounted:    quote.DiscountAmount > 0,
			Shipping:      quote.ShippingAmount > 0,
			Taxed:         quote.TaxAmount > 0,
			Credited:      quote.CreditedAmount > 0,
			ZeroRecurring: quote.AmountDue() == 0 && quote.HasRecurring(),
		})
		if err != nil {
			return nil, err
		}
	}
	view, err := quote.Preview(options)
	if err != nil {
		return nil, err
	}
	return &view, nil
}

// CreateMyCheckoutSession prepares the caller's purchase.
func (s *Service) CreateMyCheckoutSession(ctx context.Context, actor InvoiceActor, p billing.CreateMyCheckoutSessionParams, key string) (*billing.CheckoutSession, bool, bool, error) {
	if p.Payment != nil {
		defer p.Payment.Card.Zero()
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, false, err
	}
	defer release()
	if p.Payment != nil && p.Payment.Card != nil && (s.rt == nil || !config.DirectCardEnabled(s.rt.EffectiveConfig())) {
		return nil, false, false, payments.ErrDirectCardNotEnabled
	}
	if err := s.invoiceCustomerAllowed(ctx, actor.Customer); err != nil {
		return nil, false, false, err
	}
	var pay invoicePayment
	if p.Payment != nil {
		switch {
		case p.PayURL != nil:
			return nil, false, false, apperr.Invalidf("pay_url and payment are exclusive").WithParam("pay_url")
		case p.ExpectedTotal == nil:
			return nil, false, false, apperr.Invalidf("expected_total is required with a payment").WithParam("expected_total")
		case key == "":
			return nil, false, false, apperr.New(http.StatusBadRequest, billing.CodeIdempotencyKeyRequired, "Idempotency-Key header is required with a payment.")
		}
		pay, err = readInvoicePayment(p.Payment, p.Reusable, p.KeepDefault)
		if err != nil {
			return nil, false, false, err
		}
	}
	switch {
	case !p.DraftID.IsZero() && len(p.Lines) > 0:
		return nil, false, false, apperr.Invalidf("send lines or draft_id, not both").WithParam("lines")
	case !p.DraftID.IsZero() && p.ExpectedRevision == nil:
		return nil, false, false, apperr.Invalidf("expected_revision is required with draft_id: the draft's revision its customer saw").WithParam("expected_revision")
	case p.DraftID.IsZero() && p.ExpectedRevision != nil:
		return nil, false, false, apperr.Invalidf("expected_revision names a draft's revision; send it with draft_id").WithParam("expected_revision")
	}
	if strings.TrimSpace(p.Brand) != "" {
		if err := billing.ValidateMerchantSlug(p.Brand); err != nil {
			return nil, false, false, apperr.Invalidf("brand must use lowercase a-z0-9 and hyphens, <=63 chars").WithParam("brand")
		}
	}
	facts := actor.checkout()
	// Host-resolved brand (Routes.Brand) takes precedence over client-supplied brand.
	if invoices.Brand(facts.Brand) == "" {
		facts.Brand = invoices.Brand(p.Brand)
	}
	facts.Attribution = s.attribution(ctx, p.Attribution)
	in := checkout.CreateInput{
		CustomerID: actor.Customer.UUID(), Origin: billing.CheckoutSessionOriginCustomer, Lines: p.Lines, Draft: p.DraftID.UUID(),
		DiscountCode: p.DiscountCode, TaxAddress: p.TaxAddress,
		CollectShipping: p.CollectShipping, ShippingAddress: p.ShippingAddress, ShippingAddressID: p.ShippingAddressID.UUID(),
		BillingAddress: p.BillingAddress, ShippingOptionID: p.ShippingOptionID, ShippingOptionCode: p.ShippingOptionCode,
		ExpectedTotal: p.ExpectedTotal, Facts: facts,
	}
	if p.ExpectedRevision != nil {
		in.DraftRevision = *p.ExpectedRevision
	}
	if p.Payment != nil {
		in.CheckPayment = func(ctx context.Context, quote *invoices.Quote) error {
			return s.checkoutPaymentUsable(ctx, quote, pay, actor.Customer)
		}
	}
	if key != "" {
		in.Key = "customer:" + actor.Customer.String() + ":" + key
		if in.Digest, err = checkoutRequestDigest(p); err != nil {
			return nil, false, false, err
		}
	}
	if p.DraftID.IsZero() && key == "" {
		if in.LinesDigest, err = s.invoiceLinesDigest(ctx, p.Lines); err != nil {
			return nil, false, false, err
		}
		if code := strings.ToUpper(strings.TrimSpace(p.DiscountCode)); code != "" && len(in.LinesDigest) > 0 {
			h := sha256.New()
			h.Write(in.LinesDigest)
			h.Write([]byte("|discount:"))
			h.Write([]byte(code))
			in.LinesDigest = h.Sum(nil)
		}
		if p.TaxAddress != nil && len(in.LinesDigest) > 0 {
			norm, err := tax.NormalizeAddress(p.TaxAddress, "tax_address")
			if err != nil {
				return nil, false, false, err
			}
			raw, err := json.Marshal(norm)
			if err != nil {
				return nil, false, false, err
			}
			h := sha256.New()
			h.Write(in.LinesDigest)
			h.Write([]byte("|tax_address:"))
			h.Write(raw)
			in.LinesDigest = h.Sum(nil)
		}
		if (p.CollectShipping || p.ShippingAddress != nil || !p.ShippingAddressID.IsZero() || p.ShippingOptionID != "" || p.ShippingOptionCode != "") && len(in.LinesDigest) > 0 {
			raw, err := json.Marshal(struct {
				Collect bool                     `json:"c,omitempty"`
				Addr    *billing.ShippingAddress `json:"a,omitempty"`
				AddrID  billing.AddressID        `json:"aid,omitzero"`
				OptID   string                   `json:"oid,omitempty"`
				OptCode string                   `json:"oc,omitempty"`
			}{
				Collect: p.CollectShipping,
				Addr:    p.ShippingAddress,
				AddrID:  p.ShippingAddressID,
				OptID:   p.ShippingOptionID,
				OptCode: p.ShippingOptionCode,
			})
			if err != nil {
				return nil, false, false, err
			}
			h := sha256.New()
			h.Write(in.LinesDigest)
			h.Write([]byte("|shipping:"))
			h.Write(raw)
			in.LinesDigest = h.Sum(nil)
		}
	}
	var url string
	if p.PayURL != nil {
		payOrigin, err := s.embeddedCheckoutOrigin(ctx, p.PayURL.Embedded)
		if err != nil {
			return nil, false, false, err
		}
		in.Attach = func(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, replay bool, now time.Time) error {
			var err error
			url, err = paymentpage.AttachCheckout(ctx, q, payOrigin, row, paymentpage.PayURL{Embedded: true, SavedPaymentMethods: true}, replay, now)
			return err
		}
	}
	session, replayed, err := s.rt.Checkouts.Create(ctx, in)
	if err != nil {
		return nil, false, false, err
	}
	if p.Payment != nil {
		if actor.Present && session.OpenedAt == nil {
			if err := s.rt.Checkouts.MarkOpened(ctx, session, actor.checkout()); err != nil {
				s.Log.WarnContext(ctx, "checkout: cannot record that its payment page opened", logx.Err(err), "checkout_session_id", session.ID.String())
			}
		}
		view, failed, err := s.PayCheckoutSession(ctx, actor, billing.CheckoutSessionID(session.ID), billing.PayParams{
			Payment: *p.Payment, ExpectedTotal: *p.ExpectedTotal, Reusable: p.Reusable, KeepDefault: p.KeepDefault,
		}, key)
		return view, replayed, failed, err
	}
	view, err := s.checkoutView(ctx, session, &actor)
	s.showNewCheckoutURL(ctx, view, url)
	return view, replayed, false, err
}

// checkoutPaymentUsable verifies that the supplied payment can collect the
// quote before its session is written or another session's claim is replaced.
func (s *Service) checkoutPaymentUsable(ctx context.Context, quote *invoices.Quote, pay invoicePayment, customer billing.CustomerID) error {
	_, inexact := moneyutil.NativeToRailMinorExact(quote.Currency, quote.AmountDue())
	if pay.solana == nil && pay.hosted == nil && inexact != nil {
		return invoices.ErrOptionMissing
	}
	zeroRecurring := quote.AmountDue() == 0 && quote.HasRecurring()
	if zeroRecurring && (pay.solana != nil || pay.hosted != nil) {
		return invoices.ErrOptionMissing
	}
	options, err := s.rt.Collector.CustomerInvoiceOptions(ctx, customer.UUID(), quote.Prices(), quote.Products())
	if err != nil {
		return err
	}
	options = checkout.FilterInvoiceOptions(options, checkout.OptionFilter{
		Discounted:    quote.DiscountAmount > 0,
		Shipping:      quote.ShippingAmount > 0,
		Taxed:         quote.TaxAmount > 0,
		Credited:      quote.CreditedAmount > 0,
		ZeroRecurring: zeroRecurring,
	}, quote.Prices())
	switch {
	case pay.card != nil:
		option, err := checkout.NewCardOption(options, pay.card.PSPID)
		if err != nil {
			return err
		}
		if pay.card.Card != nil {
			if err := s.rt.Collector.CheckDirectCardOption(*option); err != nil {
				return err
			}
		}
		_, err = s.rt.Collector.NewCardBilling(ctx, *option, pay.card.Billing)
		return err
	case pay.solana != nil:
		_, err := checkout.SolanaOption(options, pay.solana.PSPID)
		return err
	case pay.hosted != nil:
		if err := s.rt.Collector.CheckReturnURL(ctx, pay.hosted.ReturnURL); err != nil {
			return err
		}
		if _, err := checkout.HostedOption(options, pay.hosted.PSPID); err != nil {
			return err
		}
		if inexact != nil {
			return invoices.ErrOptionMissing
		}
		return nil
	}
	pm, err := payments.NewPaymentMethodRepo(s.rt.DB).ValidatePaymentMethodOperation(ctx, pay.method, customer.String())
	if err != nil {
		return fmt.Errorf("%w: %w", checkout.ErrPaymentMethodStale, err)
	}
	if pm.Status != payments.CardStatusActive {
		return fmt.Errorf("%w: the card is %s", checkout.ErrPaymentMethodStale, pm.Status)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	var refused error = invoices.ErrOptionMissing
	pmDesc, _ := custodians.DescriptorOf(pm.Custodian)
	for _, o := range options {
		if pmDesc.CaptureMode == custodians.CaptureTokenIntent {
			if slices.Contains(o.SavedPaymentMethodIDs, pay.method) {
				return nil
			}
			continue
		}
		if !strings.EqualFold(string(pm.Rail), o.Rail) {
			continue
		}
		err := payments.MayChargeCard(ctx, s.rt.DB.Gen(ctx), mid.UUID(), pm, o.PSPID)
		if err == nil {
			return nil
		}
		if !errors.Is(err, payments.ErrPSPCannotCharge) {
			return err
		}
		refused = err
	}
	return refused
}

// CreateMerchantCheckoutSession prepares a purchaser's checkout from the
// merchant's backend.
func (s *Service) CreateMerchantCheckoutSession(ctx context.Context, p billing.CreateCheckoutSessionParams, key string) (*billing.CheckoutSession, bool, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	// Attribution drops a card number field by field; it never refuses a sale.
	scanned := p
	scanned.Attribution = nil
	if field := cardguard.PANField(scanned); field != "" {
		return nil, false, apperr.Invalidf("a card number is accepted only in a card field").WithParam(field)
	}
	if key, err = RequireIdempotencyKey(key); err != nil {
		return nil, false, err
	}
	if !p.CustomerID.IsZero() {
		if err := s.invoiceCustomerAllowed(ctx, p.CustomerID); err != nil {
			return nil, false, err
		}
	}
	if strings.TrimSpace(p.Brand) != "" {
		if err := billing.ValidateMerchantSlug(p.Brand); err != nil {
			return nil, false, apperr.Invalidf("brand must use lowercase a-z0-9 and hyphens, <=63 chars").WithParam("brand")
		}
	}
	digest, err := checkoutRequestDigest(p)
	if err != nil {
		return nil, false, err
	}
	in := checkout.CreateInput{
		CustomerID: p.CustomerID.UUID(), Origin: billing.CheckoutSessionOriginMerchant, Lines: p.Lines,
		DiscountCode: p.DiscountCode, TaxAddress: p.TaxAddress,
		CollectShipping: p.CollectShipping, ShippingAddress: p.ShippingAddress, ShippingAddressID: p.ShippingAddressID.UUID(),
		BillingAddress: p.BillingAddress, ShippingOptionID: p.ShippingOptionID, ShippingOptionCode: p.ShippingOptionCode,
		ExpectedTotal: p.ExpectedTotal, Key: "merchant:" + key, Digest: digest,
		Facts: invoices.RequestFacts{Brand: invoices.Brand(p.Brand), Attribution: s.attribution(ctx, p.Attribution)},
	}
	var url string
	if p.PayURL != nil {
		origin := s.rt.CheckoutOrigin()
		if origin == "" {
			return nil, false, apperr.New(http.StatusBadRequest, billing.CodePayURLUnavailable, "this deployment serves no checkout origin").WithParam("pay_url")
		}
		mid, err := merchant.Require(ctx)
		if err != nil {
			return nil, false, err
		}
		allowed, err := s.rt.ReturnOrigins(ctx, mid)
		if err != nil {
			return nil, false, err
		}
		if _, err := paymentpage.PlanCheckout(*p.PayURL, billing.CheckoutSessionID{}, allowed); err != nil {
			return nil, false, err
		}
		if p.PayURL.Embedded {
			if _, err := s.embedOrigins(ctx); err != nil {
				if errors.Is(err, errEmbedOriginsRequired) {
					err = errEmbedOriginsRequired.WithParam("pay_url.embedded")
				}
				return nil, false, err
			}
		}
		in.Attach = func(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, replay bool, now time.Time) error {
			plan, err := paymentpage.PlanCheckout(*p.PayURL, billing.CheckoutSessionID(row.ID), allowed)
			if err != nil {
				return err
			}
			url, err = paymentpage.AttachCheckout(ctx, q, origin, row, plan, replay, now)
			return err
		}
	}
	session, replayed, err := s.rt.Checkouts.Create(ctx, in)
	if err != nil {
		return nil, false, err
	}
	view, err := s.checkoutView(ctx, session, nil)
	if err == nil {
		view.Facts = session.Facts()
	}
	s.showNewCheckoutURL(ctx, view, url)
	return view, replayed, err
}

func (s *Service) showNewCheckoutURL(ctx context.Context, view *billing.CheckoutSession, url string) {
	if view == nil || view.Status != billing.CheckoutSessionOpen || url == "" {
		return
	}
	view.PayURL = &url
	mid, err := merchant.Require(ctx)
	if err != nil {
		return
	}
	s.rt.Go("payment domain registration", func(ctx context.Context) {
		if err := s.rt.RegisterPaymentDomain(ctx, mid); err != nil && ctx.Err() == nil {
			s.Log.WarnContext(ctx, "payment domain: cannot queue its registration", logx.Err(err), "merchant_id", mid.String())
		}
	})
}

func checkoutRequestDigest(p any) ([]byte, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	switch v := p.(type) {
	case billing.CreateMyCheckoutSessionParams:
		if v.Payment != nil {
			raw = append(raw, cardDisplayDigestSuffix(v.Payment.Card)...)
		}
	case *billing.CreateMyCheckoutSessionParams:
		if v != nil && v.Payment != nil {
			raw = append(raw, cardDisplayDigestSuffix(v.Payment.Card)...)
		}
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

// UpdateMyCheckoutSession updates shipping/billing addresses and shipping
// option selection on an open checkout session (PATCH /v1/me/checkout-sessions/{id}).
func (s *Service) UpdateMyCheckoutSession(ctx context.Context, actor InvoiceActor, id billing.CheckoutSessionID, p billing.UpdateCheckoutSessionParams) (*billing.CheckoutSession, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if field := cardguard.PANField(p); field != "" {
		return nil, apperr.Invalidf("a card number is accepted only in a card field").WithParam(field)
	}
	allowUnbound := false
	if actor.Customer.IsZero() {
		if page, ok := paymentpage.FromContext(ctx); ok && page.CheckoutSessionID == id {
			allowUnbound = true
		}
	}
	session, err := s.rt.Checkouts.UpdateSession(ctx, checkout.UpdateSessionInput{
		ID:                 id,
		CustomerScope:      actor.Customer.UUID(),
		AllowUnbound:       allowUnbound,
		ShippingAddress:    p.ShippingAddress,
		ShippingAddressID:  p.ShippingAddressID.UUID(),
		BillingAddress:     p.BillingAddress,
		ShippingOptionID:   p.ShippingOptionID,
		ShippingOptionCode: p.ShippingOptionCode,
	})
	if err != nil {
		return nil, err
	}
	return s.checkoutView(ctx, session, &actor)
}

// UpdateMerchantCheckoutSession binds a customer onto a pre-login merchant
// checkout session and/or updates its shipping/billing addresses and shipping
// option (PATCH /v1/checkout-sessions/{id}).
func (s *Service) UpdateMerchantCheckoutSession(ctx context.Context, id billing.CheckoutSessionID, p billing.UpdateMerchantCheckoutSessionParams) (*billing.CheckoutSession, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if field := cardguard.PANField(p); field != "" {
		return nil, apperr.Invalidf("a card number is accepted only in a card field").WithParam(field)
	}
	if !p.CustomerID.IsZero() {
		if err := s.invoiceCustomerAllowed(ctx, p.CustomerID); err != nil {
			return nil, err
		}
	}
	session, err := s.rt.Checkouts.UpdateSession(ctx, checkout.UpdateSessionInput{
		ID:                 id,
		AllowUnbound:       true,
		BindCustomerID:     p.CustomerID.UUID(),
		ShippingAddress:    p.ShippingAddress,
		ShippingAddressID:  p.ShippingAddressID.UUID(),
		BillingAddress:     p.BillingAddress,
		ShippingOptionID:   p.ShippingOptionID,
		ShippingOptionCode: p.ShippingOptionCode,
	})
	if err != nil {
		return nil, err
	}
	view, err := s.checkoutView(ctx, session, nil)
	if err == nil {
		view.Facts = session.Facts()
	}
	return view, err
}

// GetMerchantCheckoutSession reads one of the merchant's checkouts with its
// customer's contact.
func (s *Service) GetMerchantCheckoutSession(ctx context.Context, id billing.CheckoutSessionID) (*billing.CheckoutSession, error) {
	session, err := s.GetCheckoutSession(ctx, InvoiceActor{}, id)
	if err != nil {
		return nil, err
	}
	if !session.CustomerID.IsZero() {
		session.CustomerContact = s.CustomerContacts(ctx, []billing.CustomerID{session.CustomerID})[session.CustomerID]
	}
	return session, nil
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
	if actor.Customer.IsZero() {
		// PayURL capability for an unbound pre-login checkout session acts as a
		// buyer reading the checkout page, not staff.
		if page, ok := paymentpage.FromContext(ctx); ok && page.CheckoutSessionID == id {
			return s.checkoutView(ctx, session, &actor)
		}
		if session.IsDraft() {
			return s.draftView(ctx, session, nil)
		}
		view, err := session.View()
		if err != nil {
			return nil, err
		}
		view.Facts = session.Facts()
		return &view, nil
	}
	if actor.Present && session.OpenedAt == nil && session.Status == string(billing.CheckoutSessionOpen) {
		if err := s.rt.Checkouts.MarkOpened(ctx, session, actor.checkout()); err != nil {
			s.Log.WarnContext(ctx, "checkout: cannot record that its payment page opened", logx.Err(err), "checkout_session_id", id.String())
		}
	}
	return s.checkoutView(ctx, session, &actor)
}

// ListCheckoutSessions pages the customer's purchases, or staff's merchant scope.
func (s *Service) ListCheckoutSessions(ctx context.Context, customer billing.CustomerID, p billing.CheckoutSessionListParams) (billing.ListPage[billing.CheckoutSession], error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.ListPage[billing.CheckoutSession]{}, err
	}
	defer release()
	if !customer.IsZero() {
		p.CustomerID = customer
	}
	switch p.Status {
	case "", billing.CheckoutSessionOpen, billing.CheckoutSessionExpired, billing.CheckoutSessionComplete:
	case billing.CheckoutSessionDraft:
		return billing.ListPage[billing.CheckoutSession]{}, apperr.Invalidf("a list pages purchases; GET /v1/me/checkout-sessions/draft reads the customer's draft").WithParam("status")
	default:
		return billing.ListPage[billing.CheckoutSession]{}, apperr.Invalidf("unknown checkout status").WithParam("status")
	}
	switch p.Origin {
	case "", billing.CheckoutSessionOriginCustomer, billing.CheckoutSessionOriginMerchant:
	default:
		return billing.ListPage[billing.CheckoutSession]{}, apperr.Invalidf("unknown checkout origin").WithParam("origin")
	}
	return s.rt.Checkouts.List(ctx, p, customer.IsZero())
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

func (s *Service) PayCheckoutSession(ctx context.Context, actor InvoiceActor, id billing.CheckoutSessionID, p billing.PayParams, key string) (*billing.CheckoutSession, bool, error) {
	defer p.Payment.Card.Zero()
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	if p.Payment.Card != nil && (s.rt == nil || !config.DirectCardEnabled(s.rt.EffectiveConfig())) {
		return nil, false, payments.ErrDirectCardNotEnabled
	}
	session, err := s.rt.Checkouts.Get(ctx, id, actor.Customer.UUID())
	if err != nil {
		return nil, false, err
	}
	if session.IsDraft() {
		// A draft is paid once frozen: CreateMyCheckoutSession with its id.
		return nil, false, checkout.ErrNotPayable
	}
	if session.CustomerID == nil || *session.CustomerID == uuid.Nil || actor.Customer.IsZero() {
		return nil, false, apperr.New(http.StatusConflict, billing.CodeCheckoutSessionNotPayable, "A customer must be bound to the checkout session before payment.")
	}
	if err := s.invoiceCustomerAllowed(ctx, actor.Customer); err != nil {
		return nil, false, err
	}
	lines, err := s.checkoutFrozenQuote(ctx, session)
	if err != nil {
		return nil, false, err
	}
	hasShippable := slices.ContainsFunc(lines.products, func(prod *models.Product) bool {
		return prod != nil && prod.ShippingProfile != nil && strings.TrimSpace(*prod.ShippingProfile) != ""
	})
	if session.CollectShipping || hasShippable {
		if shipping.ParseStoredAddress(session.ShippingAddress) == nil {
			return nil, false, apperr.New(http.StatusBadRequest, billing.CodeShippingAddressRequired, "A shipping address is required before payment.").WithParam("shipping_address")
		}
		if hasShippable && shipping.ParseStoredSnapshot(session.ShippingOption) == nil {
			return nil, false, apperr.New(http.StatusBadRequest, billing.CodeShippingOptionRequired, "A shipping option must be selected before payment.").WithParam("shipping_option_id")
		}
	}
	// Quote expiry drift guard: if shipping_quote_expires_at elapsed, re-quote
	// outside TX. If total is unchanged, silently proceed; if total changed,
	// persist refreshed options/totals (incrementing revision) and return 409
	// total_changed with the refreshed session.
	if hasShippable && session.ShippingQuoteExpiresAt != nil && !session.ShippingQuoteExpiresAt.After(s.now()) {
		refreshed, changed, rerr := s.rt.Checkouts.RefreshExpiredShippingQuote(ctx, session)
		if rerr != nil {
			return nil, false, rerr
		}
		session = refreshed
		if changed {
			refreshedView, verr := s.checkoutView(ctx, refreshed, &actor)
			if verr != nil {
				return nil, false, verr
			}
			return nil, false, &checkout.TotalChangedError{
				Session: refreshedView,
				Message: "Shipping quote expired and the checkout total changed. Review the updated shipping options and total before paying.",
			}
		}
	}
	refreshed, changed, err := s.rt.Checkouts.RequoteCredit(ctx, session)
	if err != nil {
		return nil, false, err
	}
	session = refreshed
	if changed {
		view, err := s.checkoutView(ctx, refreshed, &actor)
		if err != nil {
			return nil, false, invoices.ErrTotalChanged
		}
		return nil, false, &checkout.TotalChangedError{
			Session: view,
			Message: "Your credit balance changed since this checkout was opened. Review the amount due before paying.",
		}
	}
	expectedTotal, err := moneyutil.ParseWire(session.Reg, models.DerefStr(session.Currency), p.ExpectedTotal)
	if err != nil || session.AmountDue() != expectedTotal {
		currentView, verr := s.checkoutView(ctx, session, &actor)
		if verr == nil {
			return nil, false, &checkout.TotalChangedError{Session: currentView}
		}
		return nil, false, invoices.ErrTotalChanged
	}
	payment := &p.Payment
	if p.Payment == (billing.PaymentParams{}) && expectedTotal == 0 {
		payment = nil
	}
	pay, err := readInvoicePayment(payment, p.Reusable, p.KeepDefault)
	if err != nil {
		return nil, false, err
	}
	var country string
	if pay.card != nil && pay.card.Billing != nil && pay.card.Billing.Address != nil && pay.card.Billing.Address.Country != nil {
		country = *pay.card.Billing.Address.Country
	}
	if actor.Present && (session.SubmittedAt == nil || country != "" || pay.method != uuid.Nil) {
		if err := s.rt.Checkouts.MarkSubmitted(ctx, actor.Customer, id, actor.checkout(), country, pay.method, s.now()); err != nil {
			s.Log.WarnContext(ctx, "checkout: cannot record its submission", logx.Err(err), "checkout_session_id", id.String())
		}
	}
	key = "pay:" + strings.TrimSpace(key)
	if err := s.reconsentPaying(ctx, actor.Customer.UUID(), pay.method, key); err != nil {
		return nil, false, err
	}
	user := &checkout.CustomerIdentity{ID: session.CustomerID.String(), ClientIP: actor.ClientIP}
	identify := func(ctx context.Context, user *checkout.CustomerIdentity) error { return s.identify(ctx, actor, user) }
	var outcome checkout.InvoiceCharge
	if payment == nil {
		err = s.rt.Checkouts.PayFromCredit(ctx, session)
	} else {
		outcome, err = s.rt.Collector.PayCheckout(ctx, session, checkout.InvoicePayInput{
			PaymentMethodID: pay.method, Card: pay.card, Hosted: pay.hosted, Solana: pay.solana, KeepDefault: pay.keepDefault,
			User: user, Identify: identify, Key: key, Prices: lines.prices, Products: lines.products,
		})
	}
	if errors.Is(err, invoices.ErrTotalChanged) {
		current, _, rerr := s.rt.Checkouts.RequoteCredit(ctx, session)
		if rerr != nil {
			return nil, false, rerr
		}
		view, rerr := s.checkoutView(ctx, current, &actor)
		if rerr != nil {
			return nil, false, rerr
		}
		return nil, false, &checkout.TotalChangedError{Session: view}
	}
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

func (s *Service) ConfirmCheckoutSession(ctx context.Context, actor InvoiceActor, id billing.CheckoutSessionID, p billing.ConfirmParams) (*billing.CheckoutSession, bool, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	session, err := s.rt.Checkouts.Get(ctx, id, actor.Customer.UUID())
	if err != nil {
		return nil, false, err
	}
	session, err = s.rt.Checkouts.ExpireIfDue(ctx, session)
	if err != nil {
		return nil, false, err
	}
	var failed bool
	if session.Status == string(billing.CheckoutSessionOpen) {
		var signature string
		if p.Signature != nil {
			signature = strings.TrimSpace(*p.Signature)
		}
		outcome, err := s.rt.Collector.ConfirmCheckout(ctx, session, actor.Principal, signature)
		if err != nil {
			return nil, false, err
		}
		failed = outcome.Failed
		session, err = s.rt.Checkouts.Get(ctx, id, actor.Customer.UUID())
		if err != nil {
			return nil, false, err
		}
	}
	view, err := s.checkoutView(ctx, session, &actor)
	return view, failed && view != nil && view.Payment.LastPaymentError != nil, err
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
	if session.IsDraft() {
		return s.draftView(ctx, session, actor)
	}
	view, err := session.View()
	if err != nil {
		return nil, err
	}
	if view.Status != billing.CheckoutSessionOpen {
		return &view, nil
	}
	if actor != nil && actor.Present && view.Payment.Status == billing.PaymentIntentRequiresAction {
		action, err := s.rt.Collector.CheckoutNextAction(ctx, session, actor.Principal, s.rt.Rails)
		if err != nil {
			return nil, err
		}
		view.Payment.NextAction = action
	}
	if view.Payment.Status != billing.PaymentIntentProcessing {
		lines, err := s.checkoutFrozenQuote(ctx, session)
		if err != nil {
			return nil, err
		}
		failed, err := s.rt.Collector.CheckoutFailedAttempts(ctx, session.ID)
		if err != nil {
			return nil, err
		}
		var custUUID uuid.UUID
		if session.CustomerID != nil {
			custUUID = *session.CustomerID
		}
		hasRecurring := slices.ContainsFunc(session.Lines, func(l gen.BillingCheckoutSessionLine) bool {
			return l.BillingIntervalHours != nil || l.BillingIntervalMonths != nil
		})
		options, err := s.invoiceOptions(ctx, custUUID, actor, lines.prices, lines.products, failed, checkout.OptionFilter{
			Discounted:    models.DerefInt64(session.DiscountAmount) > 0,
			Shipping:      session.ShippingAmount > 0,
			Taxed:         models.DerefInt64(session.TaxAmount) > 0,
			Credited:      session.CreditedAmount > 0,
			ZeroRecurring: session.AmountDue() == 0 && hasRecurring,
		})
		if err != nil {
			return nil, err
		}
		view.PaymentOptions = append(view.PaymentOptions, options...)
	}
	return &view, nil
}
