package subscriptions

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/invoices/fulfil"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	paycharge "github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// RecurringFulfilmentHandler fulfils a paid recurring invoice line inside the
// settlement transaction: creates the membership, binds checkout and observed
// ownership, seeds provider schedules, records the card mandate, attaches
// recurring discounts, and links the payment.
func RecurringFulfilmentHandler(memberships *SubscriptionLifecycleService) fulfil.Handler {
	return fulfil.HandlerFunc(func(ctx context.Context, d *db.DB, req fulfil.Request) (fulfil.Result, error) {
		if req.Charge == nil || memberships == nil {
			return fulfil.Result{}, errors.New("a recurring line needs its charge and the membership service")
		}
		invoice := req.Invoice.Row
		line := req.Line
		charge := req.Charge
		now := req.Now

		end, err := recurringFirstPeriodEnd(line, now)
		if err != nil {
			return fulfil.Result{}, err
		}
		terms := InitialMembershipTerms{
			Rail: models.Rail(charge.Rail), CollectionPolicy: models.CollectionPolicyEngine, SubscriptionID: uuidutil.NewV7(), CustomerID: invoice.CustomerID, PSPID: charge.PSPID,
			ProductID: models.DerefUUID(line.ProductID), PriceID: models.DerefUUID(line.PriceID), PaymentMethodID: charge.PaymentMethodID, OwnCard: req.OwnCard, ProductName: line.Description,
			RecurringAmount: line.Amount, Currency: invoice.Currency, AccessDurationHours: int32ToIntPtr(line.AccessDurationHours), ProviderAccessDefault: line.ProviderAccessDefault,
			RecurringIntervalHours: int32ToIntPtr(line.BillingIntervalHours),
			AcceptedAt:             now, PeriodStart: now, PeriodEnd: end, Quantity: models.DerefIntPtr(line.Quantity),
		}
		if line.BillingIntervalMonths != nil {
			terms.RecurringIntervalMonths, terms.CalendarAnchor = int32ToIntPtr(line.BillingIntervalMonths), &now
			terms.CalendarAccessDefault = line.AccessDurationHours == nil
			if terms.CalendarAccessDefault {
				terms.AccessDurationHours = new(int(end.Sub(now) / time.Hour))
			}
		}
		terms.AwaitingMethod = charge.PaymentMethodID == uuid.Nil && charge.Enrolled == nil && (charge.Rail == string(models.RailNMI) || charge.Rail == string(models.RailStripe))
		params := &CreateMembershipParams{
			Prepared: &terms, UserID: invoice.CustomerID.String(), PriceID: models.DerefUUID(line.PriceID), Rail: models.Rail(charge.Rail), PurchasedAt: &now,
			ExistingInvoiceID: &invoice.ID, PaymentMetadata: map[string]any{"invoice_id": invoice.ID.String()}, Paid: linePaid(req.Invoice, line, charge),
		}
		if e := charge.Enrolled; e != nil {
			if req.Invoice.LineCount != 1 {
				return fulfil.Result{}, errors.New("a provider enrolls an invoice of one subscription")
			}
			terms.CollectionPolicy, terms.PeriodStart, terms.PeriodEnd = models.ProviderCollectionPolicy(charge.Rail), e.PeriodStart, e.PeriodEnd
			params.RailSubscriptionID = &e.RailSubscriptionID
			if e.PriceID != nil {
				terms.PriceID, params.PriceID = *e.PriceID, *e.PriceID
			}
		}
		sub, _, err := memberships.CreateMembershipTx(db.WithPSPID(ctx, charge.PSPID), d, params)
		if err != nil {
			return fulfil.Result{}, err
		}
		q := d.Gen(ctx)
		// Its bills name the checkout that bought it.
		if invoice.Origin == string(billing.InvoiceOriginCheckout) {
			if _, err := subscriptionlog.SetCheckout(ctx, q, subscriptionlog.By(ctx, ""), gen.SetSubscriptionCheckoutParams{MerchantID: invoice.MerchantID, ID: sub.ID, InvoiceID: invoice.ID}); err != nil {
				return fulfil.Result{}, err
			}
		}
		// The engine's card agreement; a provider holds its own.
		if charge.Enrolled == nil && charge.PaymentMethodID != uuid.Nil {
			lineage := &paycharge.Mandate{
				ID:                   charge.Lineage.ID,
				Kind:                 paycharge.Agreement(charge.Lineage.Kind),
				InitialTransactionID: charge.Lineage.InitialTransactionID,
				NetworkTransactionID: charge.Lineage.NetworkTransactionID,
				TransactionLinkID:    charge.Lineage.TransactionLinkID,
			}
			if _, err := payments.CreateMandate(ctx, q, payments.MandateAgreement{MerchantID: invoice.MerchantID, CustomerID: invoice.CustomerID, PaymentMethodID: charge.PaymentMethodID, PSPID: charge.PSPID,
				Rail: charge.Rail, Kind: paycharge.AgreementRecurring, SubscriptionID: &sub.ID, Lineage: lineage, AcceptedAt: now}); err != nil {
				return fulfil.Result{}, err
			}
		}
		svc := &fulfil.ServicePeriod{Starts: terms.PeriodStart, Ends: terms.PeriodEnd}
		if line.BillingIntervalMonths != nil {
			svc.Months = int(*line.BillingIntervalMonths)
		}
		if err := q.SetInvoiceLineProduced(ctx, gen.SetInvoiceLineProducedParams{MerchantID: invoice.MerchantID, ID: line.ID, SubscriptionID: &sub.ID}); err != nil {
			return fulfil.Result{}, err
		}
		if charge.Enrolled == nil && invoice.DiscountID != nil && line.DiscountAmount > 0 && terms.CollectionPolicy == models.CollectionPolicyEngine {
			if err := discounts.AttachSubscriptionDiscount(ctx, q, invoice.MerchantID, sub.ID, *invoice, now); err != nil {
				return fulfil.Result{}, err
			}
		}
		if charge.Enrolled != nil {
			owner := string(terms.CollectionPolicy)
			n, err := q.BindObservedInvoiceOwner(ctx, gen.BindObservedInvoiceOwnerParams{MerchantID: invoice.MerchantID, InvoiceID: invoice.ID,
				CollectionOwner: owner, PspID: charge.PSPID})
			if err != nil || n != 1 {
				return fulfil.Result{}, errors.Join(err, observed.ErrConflict)
			}
			invoice.CollectionOwner, invoice.PspID = owner, &charge.PSPID
			if charge.Rail == string(models.RailNMI) || charge.Rail == string(models.RailCCBill) {
				if err := observed.SeedSchedule(ctx, d, invoice.ID, sub.ID, terms.PeriodEnd, int(*line.BillingIntervalHours), terms.RecurringAmount, now); err != nil {
					return fulfil.Result{}, err
				}
			}
		}
		if req.Invoice.LineCount == 1 && charge.PaymentID != uuid.Nil {
			if err := q.SetPaymentSubscription(ctx, gen.SetPaymentSubscriptionParams{MerchantID: invoice.MerchantID, ID: charge.PaymentID, SubscriptionID: sub.ID}); err != nil {
				return fulfil.Result{}, err
			}
		}
		return fulfil.Result{Service: svc}, nil
	})
}

func recurringFirstPeriodEnd(line gen.BillingInvoiceLine, now time.Time) (time.Time, error) {
	if line.BillingIntervalMonths != nil {
		return calendarutil.NextBoundary(now, now, int(*line.BillingIntervalMonths))
	}
	return now.Add(time.Duration(*line.BillingIntervalHours) * time.Hour), nil
}

// linePaid is what charge took for line, for its receipt: the charge when the
// invoice is the line alone, else the line's amount.
func linePaid(invoice fulfil.Invoice, line gen.BillingInvoiceLine, charge *fulfil.Charge) *Paid {
	if invoice.LineCount == 1 && charge.Amount > 0 && charge.Currency != "" {
		return &Paid{Amount: charge.Amount, Currency: charge.Currency}
	}
	return &Paid{Amount: line.Amount - line.DiscountAmount, Currency: invoice.Row.Currency}
}

func int32ToIntPtr(v *int32) *int {
	if v == nil {
		return nil
	}
	out := int(*v)
	return &out
}
