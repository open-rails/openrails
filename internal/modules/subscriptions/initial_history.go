package subscriptions

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments"
)

// validateSolanaEnrollmentInvoice proves the first wallet payment from the
// immutable paid invoice; membership fulfillment must not record it twice.
func validateSolanaEnrollmentInvoice(ctx context.Context, q *gen.Queries, mid uuid.UUID, t InitialMembershipTerms, invoiceID *uuid.UUID, providerRef string) error {
	if invoiceID == nil || t.Amount != 0 || t.PaymentID != uuid.Nil {
		return errors.New("Solana enrollment requires its already paid invoice")
	}
	o, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid, ID: *invoiceID})
	if err != nil {
		return err
	}
	if o.CustomerID != t.CustomerID || o.Status != "paid" || o.PaymentStatus != "succeeded" || o.PaymentID == nil ||
		o.DiscountAmount != 0 || o.ShippingAmount != 0 || o.CreditedAmount != 0 || o.Total != t.RecurringAmount+o.TaxAmount || o.Currency != t.Currency {
		return errors.New("Solana enrollment contradicts its paid invoice")
	}
	p, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid, ID: *o.PaymentID})
	if err != nil {
		return err
	}
	if p.CustomerID != t.CustomerID || p.InvoiceID == nil || *p.InvoiceID != o.ID || p.PspID == nil || *p.PspID != t.PSPID || models.DerefStr(p.Rail) != string(models.RailSolana) || p.TransactionID == "" || p.Amount != o.Total || p.Currency != o.Currency || p.ReversalKind != nil {
		return errors.New("Solana enrollment has no matching successful wallet payment")
	}
	var receipt struct {
		SubscriptionPDA string `json:"solana_subscription_pda"`
	}
	if json.Unmarshal(p.Metadata, &receipt) != nil || providerRef == "" || receipt.SubscriptionPDA != providerRef || !p.OccurredAt.Equal(t.PeriodStart) {
		return errors.New("Solana enrollment contradicts its verified subscription receipt")
	}
	lines, err := q.ListInvoiceLines(ctx, gen.ListInvoiceLinesParams{MerchantID: mid, InvoiceIds: []uuid.UUID{o.ID}})
	if err != nil {
		return err
	}
	if len(lines) != 1 || lines[0].PriceID == nil || *lines[0].PriceID != t.PriceID || lines[0].ProductID == nil || *lines[0].ProductID != t.ProductID || lines[0].Amount != t.RecurringAmount || lines[0].BillingIntervalHours == nil || t.RecurringIntervalHours == nil || int(*lines[0].BillingIntervalHours) != *t.RecurringIntervalHours {
		return errors.New("Solana enrollment contradicts its accepted invoice line")
	}
	return nil
}

func (t InitialMembershipTerms) ValidateSubscriptionIdentity(sub *models.Subscription, rail models.Rail, providerRef string) error {
	if sub == nil || sub.ID != t.SubscriptionID || sub.CustomerID != t.CustomerID || sub.PspID != t.PSPID || sub.CollectionPolicy != t.CollectionPolicy || sub.Rail != rail || sub.RailSubscriptionID != providerRef {
		return errors.New("existing membership belongs to another accepted enrollment")
	}
	return nil
}

// ValidateInitialMembershipPayment checks original paid facts, not a current
// catalog projection. Later membership changes cannot change this payment.
func ValidateInitialMembershipPayment(t InitialMembershipTerms, p *gen.BillingPayment, rail models.Rail, transaction string) error {
	if p == nil || p.ID != t.PaymentID || p.CustomerID != t.CustomerID || p.PspID == nil || *p.PspID != t.PSPID || p.SubscriptionID == nil || *p.SubscriptionID != t.SubscriptionID || payments.RailOf(p) != rail || p.TransactionID != transaction || p.Amount != t.Amount || p.Currency != t.Currency || !payments.IsCharge(p) {
		return errors.New("existing initial payment contradicts accepted enrollment")
	}
	return nil
}
