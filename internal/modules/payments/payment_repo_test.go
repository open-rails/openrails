package payments

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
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

func TestObservedMovementChecksOriginalPrincipal(t *testing.T) {
	id := uuid.New()
	sale := &gen.BillingPayment{Amount: 100_000_000, Currency: "USD", PspID: &id, Channel: "rail"}
	require.NoError(t, validateMovement(sale, 100_000_000, ReversalChargeback, "usd", "debit"))
	require.ErrorIs(t, validateMovement(sale, 100_010_000, ReversalChargeback, "USD", "debit"), ErrMovementMismatch)
	require.ErrorIs(t, validateMovement(sale, 100_000_000, ReversalChargeback, "EUR", "debit"), ErrMovementMismatch)
	require.ErrorIs(t, validateMovement(sale, 0, ReversalChargeback, "USD", "debit"), ErrMovementMismatch)
	require.ErrorIs(t, validateMovement(sale, 100_010_000, ReversalRefund, "USD", "refund"), ErrRefundExceedsPayment)
	credit := *sale
	credit.ReversalKind = new(ReversalDisputeReversal)
	require.ErrorIs(t, validateMovement(&credit, 30_000_000, ReversalChargeback, "USD", "debit"), ErrMovementMismatch)
}

func TestObservedRefundTotal(t *testing.T) {
	reversals := []gen.BillingPayment{
		{ReversalKind: new(ReversalChargeback), Status: new(PaymentStatusSucceededValue), Amount: -100},
		{ReversalKind: new(ReversalRefund), Status: new(PaymentStatusFailedValue), Amount: -40},
	}
	require.NoError(t, validateObservedRefundTotal(100, 30, reversals))
	reversals = append(reversals,
		gen.BillingPayment{ReversalKind: new(ReversalRefund), Status: new(PaymentStatusSucceededValue), Amount: -30},
		gen.BillingPayment{ReversalKind: new(ReversalRefund), Status: new(PaymentStatusPendingValue), Amount: -40},
	)
	require.NoError(t, validateObservedRefundTotal(100, 30, reversals))
	require.ErrorIs(t, validateObservedRefundTotal(100, 31, reversals), ErrRefundExceedsPayment)
	require.ErrorIs(t, validateObservedRefundTotal(100, 40, reversals), ErrRefundReservationPending)
}

func TestChargebackTotal(t *testing.T) {
	debit := gen.BillingPayment{ID: uuid.New(), ReversalKind: new(ReversalChargeback), Status: new(PaymentStatusSucceededValue), Amount: -100}
	refund := gen.BillingPayment{ReversalKind: new(ReversalRefund), Status: new(PaymentStatusSucceededValue), Amount: -30}
	require.NoError(t, validateChargebackTotal(100, 100, []gen.BillingPayment{refund}))
	reversals := []gen.BillingPayment{debit, refund}
	require.ErrorIs(t, validateChargebackTotal(100, 100, reversals), ErrMovementMismatch)

	credit := gen.BillingPayment{ReversalKind: new(ReversalDisputeReversal), Status: new(PaymentStatusSucceededValue), Amount: 30}
	require.ErrorIs(t, validateChargebackTotal(100, 1, append(reversals, credit)), ErrMovementMismatch)
	credit.ChargebackPaymentID = &debit.ID
	reversals = append(reversals, credit)
	require.NoError(t, validateChargebackTotal(100, 30, reversals))
	require.ErrorIs(t, validateChargebackTotal(100, 31, reversals), ErrMovementMismatch)
}

func TestValidateRefundUsesClampedRoom(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	sale := &gen.BillingPayment{ID: uuid.New(), MerchantID: mid.UUID(), Amount: 100, Channel: "rail"}
	svc := NewPaymentService(db.NewWithPgxTx(nil, fullyChargedBackTx{charge: sale.ID}))
	ctx := merchant.WithID(t.Context(), mid)
	require.ErrorIs(t, svc.ValidateRefund(ctx, sale, 30), ErrRefundExceedsPayment)
}

type fullyChargedBackTx struct {
	pgx.Tx
	charge uuid.UUID
}

func (tx fullyChargedBackTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return &fullyChargedBackRows{charge: tx.charge}, nil
}

type fullyChargedBackRows struct {
	pgx.Rows
	charge uuid.UUID
}

func (*fullyChargedBackRows) Close()     {}
func (*fullyChargedBackRows) Err() error { return nil }
func (r *fullyChargedBackRows) Next() bool {
	return r.charge != uuid.Nil
}

func (r *fullyChargedBackRows) Scan(fields ...any) error {
	*fields[0].(*uuid.UUID) = r.charge
	*fields[1].(*int64) = 100
	*fields[2].(*int64) = 0
	*fields[3].(*bool) = true
	r.charge = uuid.Nil
	return nil
}
