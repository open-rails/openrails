package service

import (
	"context"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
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
		return nil, priceLookup(err)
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
	quote, err := s.rt.Checkouts.Preview(ctx, draft.CustomerID, draft.DraftLines, models.DerefStr(draft.DraftDiscountCode))
	if err != nil && draft.DraftDiscountCode != nil {
		// If a previously saved draft discount code became invalid or no longer
		// applies after cart edits, price the draft without it so the customer
		// can still view and edit their cart.
		quote, err = s.rt.Checkouts.Preview(ctx, draft.CustomerID, draft.DraftLines, "")
	}
	if err != nil {
		return nil, err
	}
	var options []billing.PaymentOption
	if actor != nil && quote.Total > 0 && !invoices.InMerchantUnit(quote.Currency) {
		if options, err = s.invoiceOptions(ctx, draft.CustomerID, actor, quote.Prices(), quote.Products(), nil, quote.DiscountAmount > 0); err != nil {
			return nil, err
		}
	}
	preview, err := quote.Preview(options)
	if err != nil {
		return nil, err
	}
	view.Currency, view.Subtotal, view.DiscountAmount, view.Total, view.Discount, view.PaymentOptions = preview.Currency, preview.Subtotal, preview.DiscountAmount, preview.Total, preview.Discount, preview.PaymentOptions
	for i, line := range preview.Lines {
		if line.PriceID.IsZero() {
			line.PriceID = draft.DraftLines[i].PriceID
		}
		view.Lines = append(view.Lines, billing.CheckoutSessionLine{
			PriceID: line.PriceID, ProductID: line.ProductID, Description: line.Description, Quantity: line.Quantity,
			UnitAmount: line.UnitAmount, Amount: line.Amount, DiscountAmount: line.DiscountAmount, BillingIntervalHours: line.BillingIntervalHours,
			BillingIntervalMonths: line.BillingIntervalMonths, AccessDurationHours: line.AccessDurationHours, Refusal: line.Refusal,
		})
	}
	return &view, nil
}
