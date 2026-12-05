//go:build integration

package critical_test

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/stretchr/testify/require"
)

func TestRefundBoundaryContract(t *testing.T) {
	t.Run("OR-J20-S04/foreign-account-and-off-rail-refunds-have-no-effect", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		input := saleInput(t, a, p)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "owned-refund-boundary"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.NotNil(t, invoice.Payment.PaymentID)
		paymentID := *invoice.Payment.PaymentID
		before, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Limit: 100})
		require.NoError(t, err)
		_, err = a.beta.Payments().Refund(t.Context(), paymentID, billing.RefundPaymentParams{Full: true}, openrails.WithIdempotencyKey("foreign-refund"))
		require.ErrorIs(t, err, billing.ErrNotFound)
		charge, err := a.alpha.Payments().Get(t.Context(), paymentID)
		require.NoError(t, err)
		require.Equal(t, catalog.Currency("USD"), charge.Currency)
		require.EqualValues(t, 30_000_000, parseUSD(t, charge.Amount))
		require.Zero(t, parseUSD(t, charge.AmountRefunded))
		require.Empty(t, charge.Refunds)
		require.Equal(t, billing.PaymentSucceeded, charge.Status)
		after, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Cursor: before.NextCursor, Limit: 100})
		require.NoError(t, err)
		require.Empty(t, after.Data)
		require.Len(t, p.effects(t), 1)
		require.EqualValues(t, 3000, p.effects(t)[0].Amount)

		manualInvoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Lines: input.Lines}, openrails.WithIdempotencyKey("off-rail-refund-boundary"))
		require.NoError(t, err)
		manual, err := invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: manualInvoice.ID, Amount: decUSD(30_000_000), TransactionID: "wire-not-card-refund"})
		require.NoError(t, err)
		before, err = invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Limit: 100})
		require.NoError(t, err)
		_, err = a.alpha.Payments().Refund(t.Context(), manual.ID, billing.RefundPaymentParams{Full: true}, openrails.WithIdempotencyKey("unsupported-refund"))
		require.ErrorIs(t, err, billing.ErrRefundUnsupported)
		retained, err := a.alpha.Payments().Get(t.Context(), manual.ID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, retained.Status)
		require.Zero(t, parseUSD(t, retained.AmountRefunded))
		require.Empty(t, retained.Refunds)
		after, err = invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Cursor: before.NextCursor, Limit: 100})
		require.NoError(t, err)
		require.Empty(t, after.Data)
		require.Len(t, p.effects(t), 1, "neither refusal can issue an external refund")
	})
}
