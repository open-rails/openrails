package service

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db/models"
	catalogmanage "github.com/open-rails/openrails/internal/modules/catalog/manage"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// The customer's draft checkout session is their cart: lines kept across the
// merchant's sites, priced on every read, frozen when they start to pay
// (CreateMyCheckoutSession with its id).

// GetDraftCheckoutSession reads the customer's draft, priced now.
func (s *Service) GetDraftCheckoutSession(ctx context.Context, actor InvoiceActor) (*billing.CheckoutSession, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	draft, err := s.rt.Checkouts.Draft(ctx, actor.Customer.UUID())
	if err != nil {
		return nil, err
	}
	return s.draftView(ctx, draft, &actor)
}

// SetDraftLine puts a price in the customer's draft, starting one, changes its
// line, or (quantity 0) removes it, and answers the draft.
func (s *Service) SetDraftLine(ctx context.Context, actor InvoiceActor, price billing.PriceID, params billing.SetDraftLineParams) (*billing.CheckoutSession, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	resolved, err := s.rt.PriceService.GetByPublicID(ctx, price)
	if err != nil {
		return nil, catalogmanage.PriceLookup(err)
	}
	id, err := s.rt.Checkouts.SetDraftLine(ctx, actor.Customer.UUID(), resolved.ID, params.Quantity, params.Amount)
	if err != nil {
		return nil, err
	}
	session, err := s.rt.Checkouts.Get(ctx, billing.CheckoutSessionID(id), actor.Customer.UUID())
	if err != nil {
		return nil, err
	}
	return s.checkoutView(ctx, session, &actor)
}

// DeleteDraftCheckoutSession deletes the customer's draft.
func (s *Service) DeleteDraftCheckoutSession(ctx context.Context, actor InvoiceActor) error {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return err
	}
	defer release()
	return s.rt.Checkouts.DeleteDraft(ctx, actor.Customer.UUID())
}

// SetDraftDiscount applies a promo code to the customer's draft checkout.
func (s *Service) SetDraftDiscount(ctx context.Context, actor InvoiceActor, code string) (*billing.CheckoutSession, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	id, err := s.rt.Checkouts.SetDraftDiscount(ctx, actor.Customer.UUID(), code)
	if err != nil {
		return nil, err
	}
	session, err := s.rt.Checkouts.Get(ctx, billing.CheckoutSessionID(id), actor.Customer.UUID())
	if err != nil {
		return nil, err
	}
	return s.checkoutView(ctx, session, &actor)
}

// SetDraftTaxAddress sets or clears (when addr == nil) the tax address on the
// customer's draft checkout.
func (s *Service) SetDraftTaxAddress(ctx context.Context, actor InvoiceActor, addr *billing.TaxAddress) (*billing.CheckoutSession, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	id, err := s.rt.Checkouts.SetDraftTaxAddress(ctx, actor.Customer.UUID(), addr)
	if err != nil {
		return nil, err
	}
	session, err := s.rt.Checkouts.Get(ctx, billing.CheckoutSessionID(id), actor.Customer.UUID())
	if err != nil {
		return nil, err
	}
	return s.checkoutView(ctx, session, &actor)
}

// UpdateDraftShipping updates shipping/billing addresses and shipping option
// selection on the customer's draft cart (PATCH /v1/me/checkout-sessions/draft).
func (s *Service) UpdateDraftShipping(ctx context.Context, actor InvoiceActor, p billing.UpdateCheckoutSessionParams) (*billing.CheckoutSession, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if field := cardguard.PANField(p); field != "" {
		return nil, apperr.Invalidf("a card number is accepted only in a card field").WithParam(field)
	}
	id, err := s.rt.Checkouts.UpdateDraftShipping(ctx, actor.Customer.UUID(), p)
	if err != nil {
		return nil, err
	}
	session, err := s.rt.Checkouts.Get(ctx, billing.CheckoutSessionID(id), actor.Customer.UUID())
	if err != nil {
		return nil, err
	}
	return s.checkoutView(ctx, session, &actor)
}

// draftView prices a draft as a preview: a line whose price is gone keeps its
// price id, refused. Staff (no actor) read it without payment options, as
// they read an open session.
func (s *Service) draftView(ctx context.Context, draft *checkout.Session, actor *InvoiceActor) (*billing.CheckoutSession, error) {
	view, err := draft.View()
	if err != nil {
		return nil, err
	}
	if len(draft.DraftLines) == 0 {
		return &view, nil
	}
	var custUUID uuid.UUID
	if draft.CustomerID != nil {
		custUUID = *draft.CustomerID
	}
	draftAddr := tax.ParseStoredAddress(draft.TaxAddress)
	shipOpts := invoices.QuoteShippingOptions{
		CollectShipping:       draft.CollectShipping,
		ShippingAddress:       shipping.ParseStoredAddress(draft.ShippingAddress),
		BillingAddress:        shipping.ParseStoredAddress(draft.BillingAddress),
		CachedOptions:         shipping.ParseStoredOptions(draft.ShippingOptions),
		CachedQuoteID:         draft.ShippingQuoteID,
		CachedExpiresAt:       draft.ShippingQuoteExpiresAt,
		AllowMissingAddress:   true,
		AllowMissingSelection: true,
	}
	if snap := shipping.ParseStoredSnapshot(draft.ShippingOption); snap != nil {
		shipOpts.SelectedOptionID = snap.OptionID
		shipOpts.SelectedCode = snap.Code
		shipOpts.CachedProvider = snap.Provider
	}
	quote, err := s.rt.Checkouts.PreviewDraft(ctx, custUUID, draft.DraftLines, models.DerefStr(draft.DraftDiscountCode), draftAddr, shipOpts)
	if err != nil && draft.DraftDiscountCode != nil && isDraftDiscountError(err) {
		// If a previously saved draft discount code became invalid or no longer
		// applies after cart edits, price the draft without it so the customer
		// can still view and edit their cart.
		quote, err = s.rt.Checkouts.PreviewDraft(ctx, custUUID, draft.DraftLines, "", draftAddr, shipOpts)
	}
	if err != nil {
		return nil, err
	}
	var options []billing.PaymentOption
	if actor != nil && (quote.AmountDue() > 0 || quote.HasRecurring()) && !invoices.InMerchantUnit(quote.Currency) {
		if options, err = s.invoiceOptions(ctx, custUUID, actor, quote.Prices(), quote.Products(), nil, checkout.OptionFilter{
			Discounted:    quote.DiscountAmount > 0,
			Shipping:      quote.ShippingAmount > 0,
			Taxed:         quote.TaxAmount > 0,
			Credited:      quote.CreditedAmount > 0,
			ZeroRecurring: quote.AmountDue() == 0 && quote.HasRecurring(),
		}); err != nil {
			return nil, err
		}
	}
	preview, err := quote.Preview(options)
	if err != nil {
		return nil, err
	}
	view.Currency, view.Subtotal, view.DiscountAmount = preview.Currency, preview.Subtotal, preview.DiscountAmount
	view.CollectShipping = preview.CollectShipping
	view.ShippingAddress = preview.ShippingAddress
	view.ShippingOptions = preview.ShippingOptions
	view.ShippingOption = preview.ShippingOption
	view.ShippingAmount = preview.ShippingAmount
	view.ShippingProvider = preview.ShippingProvider
	view.ShippingQuoteID = preview.ShippingQuoteID
	view.ShippingQuoteExpiresAt = preview.ShippingQuoteExpiresAt
	view.TaxAmount, view.TaxInclusiveAmount, view.TaxLines = preview.TaxAmount, preview.TaxInclusiveAmount, preview.TaxLines
	view.Total, view.CreditedAmount, view.AmountDue, view.Discount, view.PaymentOptions = preview.Total, preview.CreditedAmount, preview.AmountDue, preview.Discount, preview.PaymentOptions
	for i, line := range preview.Lines {
		if line.PriceID.IsZero() {
			line.PriceID = draft.DraftLines[i].PriceID
		}
		view.Lines = append(view.Lines, billing.CheckoutSessionLine{
			PriceID: line.PriceID, ProductID: line.ProductID, Description: line.Description, Quantity: line.Quantity,
			UnitAmount: line.UnitAmount, Amount: line.Amount, DiscountAmount: line.DiscountAmount,
			TaxAmount: line.TaxAmount, TaxInclusiveAmount: line.TaxInclusiveAmount,
			BillingIntervalHours: line.BillingIntervalHours, BillingIntervalMonths: line.BillingIntervalMonths,
			AccessDurationHours: line.AccessDurationHours, Refusal: line.Refusal,
		})
	}
	return &view, nil
}

func isDraftDiscountError(err error) bool {
	var ae *apperr.Error
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.Code {
	case billing.CodeDiscountInvalid,
		billing.CodeDiscountExpired,
		billing.CodeDiscountExhausted,
		billing.CodeDiscountNotApplicable:
		return true
	default:
		return false
	}
}
