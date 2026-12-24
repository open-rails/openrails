package entitlements

import (
	"context"
	"fmt"
	"time"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/invoices/fulfil"
)

// AccessFulfilmentHandler fulfils a paid non-recurring access line by pushing
// purchase access and recording product_access_id on the invoice line.
func AccessFulfilmentHandler() fulfil.Handler {
	return fulfil.HandlerFunc(func(ctx context.Context, d *db.DB, req fulfil.Request) (fulfil.Result, error) {
		invoice := req.Invoice.Row
		line := req.Line
		params := PushAccessParams{
			UserID:     invoice.CustomerID.String(),
			CustomerID: invoice.CustomerID,
			ProductID:  models.DerefUUID(line.ProductID),
			SourceType: models.AccessSourcePurchase,
			SourceID:   line.ID.String(),
		}
		if req.Charge != nil {
			paymentID := req.Charge.PaymentID
			params.PaymentID = &paymentID
		}
		if line.AccessDurationHours != nil {
			duration, ok := fulfil.AccessDuration(int(*line.AccessDurationHours), fulfil.Seats(line.Quantity))
			if !ok {
				return fulfil.Result{}, fmt.Errorf("access duration %dh x %d exceeds maximum duration", *line.AccessDurationHours, fulfil.Seats(line.Quantity))
			}
			params.Duration = &duration
		} else {
			params.Indefinite = true
		}
		access, err := NewEntitlementService(d, req.Clock).PushAccess(ctx, params)
		if err != nil {
			return fulfil.Result{}, err
		}
		if access == nil {
			return fulfil.Result{}, nil
		}
		err = d.Gen(ctx).SetInvoiceLineProduced(ctx, gen.SetInvoiceLineProducedParams{
			MerchantID:      invoice.MerchantID,
			ID:              line.ID,
			ProductAccessID: &access.ID,
		})
		return fulfil.Result{}, err
	})
}

// RenewalFulfilmentHandler rolls unused duration comps behind a settled
// renewal invoice's verified coverage windows.
func RenewalFulfilmentHandler() fulfil.RenewalHandler {
	return fulfil.RenewalHandlerFunc(func(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, now time.Time) error {
		return RollCompsPastPaidRenewal(ctx, d.Tx(), invoice, now)
	})
}
