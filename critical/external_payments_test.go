//go:build integration

package critical_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/stretchr/testify/require"
)

func unpaidSale(t *testing.T, a *authorityWorld, p *providerLedger, customer billing.CustomerID, key string) *billing.Invoice {
	t.Helper()
	input := saleInput(t, a, p)
	invoice, err := a.alpha.CreateInvoice(t.Context(), key, billing.CreateInvoiceParams{CustomerID: customer, Lines: input.Lines})
	require.NoError(t, err)
	require.Equal(t, billing.InvoiceOpen, invoice.Status)
	require.Empty(t, p.effects(t))
	return invoice
}

func TestExternalPayments(t *testing.T) {
	t.Run("OR-J21-S01/record-confirmed-external-money-without-provider-charge", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		invoice := unpaidSale(t, a, p, customer, "external-invoice")
		payment, err := a.alpha.RecordExternalPayment(t.Context(), billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: 30_000_000, TransactionID: "bank-receipt-0001"})
		require.NoError(t, err)
		require.Equal(t, billing.ChannelManual, payment.Channel)
		require.Equal(t, billing.PaymentSucceeded, payment.Status)
		require.Nil(t, payment.Rail)
		require.EqualValues(t, 30_000_000, payment.Amount)
		require.Equal(t, customer, payment.CustomerID)
		after, err := a.alpha.GetInvoice(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceComplete, after.Status)
		require.Equal(t, payment.ID, *after.Payment.PaymentID)
		access, err := a.alpha.CheckEntitlements(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"sale:owned"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["sale:owned"])
		_, err = a.alpha.RefundPayment(t.Context(), "manual-refund", payment.ID, billing.RefundPaymentParams{Full: true, Reason: "Must refund outside the rail"})
		require.ErrorIs(t, err, billing.ErrRefundUnsupported)
		require.Empty(t, p.effects(t), "recording an external receipt never calls a provider to move money")
	})
	t.Run("OR-J21-S02/external-receipt-replay-is-one-payment", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		invoice := unpaidSale(t, a, p, customer, "external-replay-invoice")
		request := billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: 30_000_000, TransactionID: "stable-bank-receipt"}
		first, err := a.alpha.RecordExternalPayment(t.Context(), request)
		require.NoError(t, err)
		replay, err := a.alpha.RecordExternalPayment(t.Context(), request)
		require.NoError(t, err)
		require.Equal(t, first.ID, replay.ID)
		rows, err := a.alpha.ListPayments(t.Context(), billing.PaymentListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, rows.Items, 1)
		require.Equal(t, first.ID, rows.Items[0].ID)
		require.Empty(t, p.effects(t))
	})
	t.Run("OR-J21-S03/receipt-cannot-be-relinked-to-another-customer-or-merchant", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		bob := billing.CustomerID(uuid.MustParse(a.bob.ID))
		firstInvoice := unpaidSale(t, a, p, alice, "external-alice")
		first, err := a.alpha.RecordExternalPayment(t.Context(), billing.RecordExternalPaymentParams{InvoiceID: firstInvoice.ID, Amount: 30_000_000, TransactionID: "owned-bank-receipt"})
		require.NoError(t, err)
		second, err := a.alpha.CreateInvoice(t.Context(), "external-bob", billing.CreateInvoiceParams{CustomerID: bob, Lines: []billing.InvoiceLineParams{{PriceID: *firstInvoice.Lines[0].PriceID}}})
		require.NoError(t, err)
		_, err = a.alpha.RecordExternalPayment(t.Context(), billing.RecordExternalPaymentParams{InvoiceID: second.ID, Amount: 30_000_000, TransactionID: "owned-bank-receipt"})
		require.ErrorIs(t, err, billing.ErrIdempotencyKeyReused)
		_, err = a.beta.RecordExternalPayment(t.Context(), billing.RecordExternalPaymentParams{InvoiceID: firstInvoice.ID, Amount: 30_000_000, TransactionID: "owned-bank-receipt"})
		require.ErrorIs(t, err, billing.ErrNotFound)
		retained, err := a.alpha.GetPayment(t.Context(), first.ID)
		require.NoError(t, err)
		require.Equal(t, alice, retained.CustomerID)
		require.Equal(t, firstInvoice.ID, *retained.InvoiceID)
		unpaid, err := a.alpha.GetInvoice(t.Context(), second.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, unpaid.Status)
		other, err := a.beta.ListPayments(t.Context(), billing.PaymentListParams{})
		require.NoError(t, err)
		require.Empty(t, other.Items)
		require.Empty(t, p.effects(t))
	})
}
