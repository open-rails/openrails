package reconcile

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
)

func TestStampPaymentCard(t *testing.T) {
	t.Run("normalizes_brand_and_validates_last4", func(t *testing.T) {
		p := &gen.BillingPayment{}
		stampPaymentCard(p, decline.Evidence{CardBrand: "  VISA ", CardLast4: " 4242 "})
		require.NotNil(t, p.CardBrand)
		require.Equal(t, "visa", *p.CardBrand)
		require.NotNil(t, p.CardLast4)
		require.Equal(t, "4242", *p.CardLast4)
	})

	t.Run("ignores_empty_brand_and_malformed_last4", func(t *testing.T) {
		for _, bad := range []string{"", "123", "12345", "abcd", "42-42"} {
			p := &gen.BillingPayment{}
			stampPaymentCard(p, decline.Evidence{CardBrand: "   ", CardLast4: bad})
			require.Nil(t, p.CardBrand)
			require.Nil(t, p.CardLast4, "last4=%q must be rejected", bad)
		}
	})

	t.Run("preserves_existing_values", func(t *testing.T) {
		brand, last4 := "mastercard", "8888"
		p := &gen.BillingPayment{CardBrand: &brand, CardLast4: &last4}
		stampPaymentCard(p, decline.Evidence{CardBrand: "visa", CardLast4: "4242"})
		require.Equal(t, "mastercard", *p.CardBrand)
		require.Equal(t, "8888", *p.CardLast4)
	})

	t.Run("nil_payment_is_safe", func(t *testing.T) {
		stampPaymentCard(nil, decline.Evidence{CardBrand: "visa", CardLast4: "4242"})
	})
}

func TestIsBackfillInitialBill(t *testing.T) {
	require.True(t, isBackfillInitialBill(observed.Bill{Kind: "initial"}, RemoteTransaction{}))
	require.True(t, isBackfillInitialBill(
		observed.Bill{Kind: observed.KindUnknown},
		RemoteTransaction{PaymentMetadata: map[string]any{"nmi_attribution": "day0_standalone_sale"}},
	))
	require.False(t, isBackfillInitialBill(observed.Bill{Kind: observed.KindUnknown}, RemoteTransaction{}))
	require.False(t, isBackfillInitialBill(observed.Bill{Kind: "renewal"}, RemoteTransaction{}))
	require.False(t, isBackfillInitialBill(observed.Bill{Kind: "adjustment"}, RemoteTransaction{}))
}

func TestSortBackfillOrderChargesBeforeReversalsAtSameTimestamp(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	txns := []RemoteTransaction{
		{TransactionID: "12829570369", Type: TransactionTypeRefund, Success: true, OccurredAt: at},
		{TransactionID: "12829570369", Type: TransactionTypeSale, Success: true, OccurredAt: at},
		{TransactionID: "12829570360", Type: TransactionTypeSale, Success: true, OccurredAt: at.Add(-time.Hour)},
	}
	order := sortBackfillOrder(txns)
	require.Equal(t, []int{2, 1, 0}, order)
}

func TestReversalHelpers(t *testing.T) {
	kind, ok := reversalKindFor(TransactionTypeRefund)
	require.True(t, ok)
	require.Equal(t, payments.ReversalRefund, kind)

	kind, ok = reversalKindFor(TransactionTypeChargeback)
	require.True(t, ok)
	require.Equal(t, payments.ReversalChargeback, kind)

	_, ok = reversalKindFor(TransactionTypeSale)
	require.False(t, ok)

	amtNegCents, err := reversalAmountIn(RemoteTransaction{AmountCents: -2300, Currency: "USD"}, "USD")
	require.NoError(t, err)
	require.Equal(t, int64(23_000_000), amtNegCents)

	amtNegDecimal, err := reversalAmountIn(RemoteTransaction{Amount: "-23.00"}, "USD")
	require.NoError(t, err)
	require.Equal(t, int64(23_000_000), amtNegDecimal)

	amtPos, err := reversalAmountIn(RemoteTransaction{AmountCents: 2300, Currency: "USD"}, "USD")
	require.NoError(t, err)
	require.Equal(t, int64(23_000_000), amtPos)

	_, err = reversalAmountIn(RemoteTransaction{AmountCents: 0, Currency: "USD"}, "USD")
	require.Error(t, err)

	require.Equal(t, "ref_999", reversalKey("ref_999", "sale_100", payments.ReversalRefund))
	require.Equal(t, "refund:sale_100", reversalKey("sale_100", "sale_100", payments.ReversalRefund))
	require.Equal(t, "chargeback:sale_100", reversalKey("sale_100", "sale_100", payments.ReversalChargeback))

	pspID, custID, subID, otherSubID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	sub := &models.Subscription{ID: subID, PspID: pspID, CustomerID: custID, Rail: models.RailNMI}
	saleAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	charge := &gen.BillingPayment{
		ID:             uuid.New(),
		PspID:          &pspID,
		CustomerID:     custID,
		SubscriptionID: &subID,
		Amount:         23_000_000,
		Currency:       "USD",
		OccurredAt:     saleAt,
	}

	// Exact match and equal timestamp (inline refund) are eligible.
	require.True(t, eligibleReversalOriginal(charge, sub, "USD", saleAt, true))
	require.True(t, eligibleReversalOriginal(charge, sub, "", saleAt.Add(time.Hour), true))

	// Reversal before sale is ineligible.
	require.False(t, eligibleReversalOriginal(charge, sub, "USD", saleAt.Add(-time.Second), true))

	// Currency mismatch is ineligible.
	require.False(t, eligibleReversalOriginal(charge, sub, "EUR", saleAt.Add(time.Hour), true))

	// Standalone/different-sub charge is eligible when requireSub=false (explicit OriginalTransactionID),
	// and ineligible when requireSub=true (fallback search).
	otherCharge := *charge
	otherCharge.SubscriptionID = &otherSubID
	require.True(t, eligibleReversalOriginal(&otherCharge, sub, "USD", saleAt, false))
	require.False(t, eligibleReversalOriginal(&otherCharge, sub, "USD", saleAt, true))

	// Existing reversal row is never eligible as an original charge.
	revKind := payments.ReversalRefund
	revRow := *charge
	revRow.ReversalKind = &revKind
	require.False(t, eligibleReversalOriginal(&revRow, sub, "USD", saleAt, false))
}
