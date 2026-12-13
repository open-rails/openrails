package payments

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

func TestFilterPaymentsByCustomerPreventsCrossCustomerIDOR(t *testing.T) {
	alice := uuid.New()
	bob := uuid.New()
	pAlice := gen.BillingPayment{ID: uuid.New(), CustomerID: alice}
	pBob := gen.BillingPayment{ID: uuid.New(), CustomerID: bob}
	rows := []gen.BillingPayment{pAlice, pBob}

	// Unscoped (zero CustomerID): returns all requested rows.
	all := filterPaymentsByCustomer(rows, billing.CustomerID{})
	require.Len(t, all, 2)

	// Scoped to Alice: Bob's payment is stripped out even if its ID was requested.
	onlyAlice := filterPaymentsByCustomer(rows, billing.CustomerID(alice))
	require.Len(t, onlyAlice, 1)
	require.Equal(t, pAlice.ID, onlyAlice[0].ID)

	// Scoped to a third customer: returns empty slice.
	none := filterPaymentsByCustomer(rows, billing.CustomerID(uuid.New()))
	require.Empty(t, none)
}

func TestSettledRefundTotalExcludesPendingAndFailed(t *testing.T) {
	rows := []refundTotalRow{
		{Amount: -10_000_000, Status: PaymentStatusPendingValue},
		{Amount: -20_000_000, Status: PaymentStatusSucceededValue},
	}
	require.Equal(t, int64(30_000_000), effectiveRefundTotalFromLinkedRows(rows), "ceiling includes pending reservations")
	require.Equal(t, int64(20_000_000), settledRefundTotalFromLinkedRows(rows), "settled total excludes pending reservations")

	withFailed := []refundTotalRow{
		{Amount: -10_000_000, Status: PaymentStatusFailedValue},
		{Amount: -20_000_000, Status: PaymentStatusSucceededValue},
	}
	require.Equal(t, int64(20_000_000), effectiveRefundTotalFromLinkedRows(withFailed))
	require.Equal(t, int64(20_000_000), settledRefundTotalFromLinkedRows(withFailed))

	wonDispute := []refundTotalRow{
		{Amount: -30_000_000, Status: PaymentStatusSucceededValue},
		{Amount: 30_000_000, Status: PaymentStatusSucceededValue},
	}
	require.Equal(t, int64(0), effectiveRefundTotalFromLinkedRows(wonDispute))
	require.Equal(t, int64(0), settledRefundTotalFromLinkedRows(wonDispute))
}
