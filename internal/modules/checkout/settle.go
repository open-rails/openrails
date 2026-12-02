package checkout

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Settle creates the invoice in the verified provider result's transaction.
func (s *Service) Settle(ctx context.Context, d *db.DB, id uuid.UUID, charge *invoices.Charge) (invoices.Outcome, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return "", err
	}
	q := d.Gen(ctx)
	row, err := q.GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: mid.UUID(), ID: id})
	if err != nil {
		return "", err
	}
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
		MerchantID: mid.UUID(), ID: row.CustomerID,
	}); err != nil {
		return "", err
	}
	row, err = q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: mid.UUID(), ID: id})
	if err != nil {
		return "", err
	}
	if row.Status == string(billing.CheckoutSessionComplete) && row.InvoiceID != nil {
		return s.invoices.SettleCheckoutInvoice(ctx, d, *row.InvoiceID, charge)
	}
	if row.Status != string(billing.CheckoutSessionOpen) {
		return "", fmt.Errorf("checkout %s requires late-payment handling", id)
	}
	return s.complete(ctx, d, row, charge, s.now())
}

func (s *Service) complete(ctx context.Context, d *db.DB, row gen.BillingCheckoutSession, charge *invoices.Charge, now time.Time) (invoices.Outcome, error) {
	q := d.Gen(ctx)
	id := uuidutil.NewV7()
	n, err := q.CreateCheckoutInvoice(ctx, gen.CreateCheckoutInvoiceParams{
		MerchantID: row.MerchantID, CheckoutSessionID: row.ID, InvoiceID: id, Now: now,
	})
	if err != nil {
		return "", err
	}
	if n != 1 {
		return "", fmt.Errorf("checkout %s did not create its invoice", row.ID)
	}
	if err := q.CopyCheckoutInvoiceLines(ctx, gen.CopyCheckoutInvoiceLinesParams{
		MerchantID: row.MerchantID, CheckoutSessionID: row.ID, InvoiceID: id, Now: now,
	}); err != nil {
		return "", err
	}
	if _, err := q.TransferCheckoutClaims(ctx, gen.TransferCheckoutClaimsParams{
		MerchantID: row.MerchantID, CustomerID: row.CustomerID, CheckoutSessionID: row.ID, InvoiceID: id, Now: now,
	}); err != nil {
		return "", err
	}
	outcome, err := s.invoices.SettleCheckoutInvoice(ctx, d, id, charge)
	if err != nil {
		return "", err
	}
	if outcome != invoices.OutcomePaid {
		return "", fmt.Errorf("checkout %s settlement returned %q", row.ID, outcome)
	}
	p := gen.CompleteCheckoutSessionParams{MerchantID: row.MerchantID, ID: row.ID, InvoiceID: id, Now: now}
	if charge != nil && charge.PaymentID != uuid.Nil {
		p.PaymentID = &charge.PaymentID
	}
	n, err = q.CompleteCheckoutSession(ctx, p)
	if err != nil {
		return "", err
	}
	if n != 1 {
		return "", fmt.Errorf("checkout %s did not record its completion", row.ID)
	}
	return outcome, sessionEvent(ctx, q, row, billing.HostEventCheckoutCompleted, &id, now)
}

func sessionEvent(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, kind billing.HostEventType, invoice *uuid.UUID, at time.Time) error {
	data := map[string]any{"customer_id": row.CustomerID.String()}
	if invoice != nil {
		data["invoice_id"] = billing.InvoiceID(*invoice).String()
	}
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return hostevents.Record(ctx, q, hostevents.Fact{
		MerchantID: row.MerchantID, EventType: string(kind), SubjectType: "checkout_session", SubjectID: row.ID,
		Amount: &row.Total, Currency: &row.Currency, OccurredAt: at, Data: body, DedupeKey: string(kind) + ":" + row.ID.String(),
	})
}
