package service

import (
	"context"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/reconcile"
)

// FindingPayPageUnreachable records customers' pages that could not load the checkout origin.
const FindingPayPageUnreachable reconcile.FindingType = "life.payment_page.unreachable"

// ReportPayURLFailure records that the customer's page could not frame their
// invoice's pay URL. One open finding per merchant collects the reports, and
// the operator is alerted once per episode.
func (s *Service) ReportPayURLFailure(ctx context.Context, actor InvoiceActor, id billing.InvoiceID) error {
	invoice, err := s.GetInvoice(ctx, actor, id)
	if err != nil {
		return err
	}
	return s.raisePayURLFailure(ctx, "invoice_id", invoice.ID.String(), invoice.CustomerID)
}

// ReportCheckoutPayURLFailure records a frame failure for the caller's checkout.
func (s *Service) ReportCheckoutPayURLFailure(ctx context.Context, actor InvoiceActor, id billing.CheckoutSessionID) error {
	session, err := s.rt.Checkouts.Get(ctx, id, actor.Customer.UUID())
	if err != nil {
		return err
	}
	return s.raisePayURLFailure(ctx, "checkout_session_id", id.String(), billing.CustomerID(session.CustomerID))
}

func (s *Service) raisePayURLFailure(ctx context.Context, idField, id string, customer billing.CustomerID) error {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return err
	}
	defer release()
	rt, err := s.runtime()
	if err != nil {
		return err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	s.Log.WarnContext(ctx, "payment page: the customer's page could not load its pay URL", "merchant_id", mid.String(), idField, id, "customer_id", customer.String())
	_, err = (&reconcile.PGStore{DB: rt.DB}).RaiseFinding(ctx, reconcile.RaisedFinding{
		Type: FindingPayPageUnreachable, SubjectKey: "payment_page",
		RecommendedAction: "Customers' pages could not load the payment page. Check the checkout origin's DNS, TLS certificate and server.",
		Evidence:          map[string]any{idField: id, "customer_id": customer.String(), "reported_at": s.now().UTC().Format(time.RFC3339)},
	})
	return err
}
