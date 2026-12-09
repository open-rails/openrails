package reconcile

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestDiffPaymentMethodsSkipsErasedRows(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	local := &LocalState{
		PaymentMethods: []LocalPaymentMethod{
			{
				ID:              uuid.New(),
				CustomerID:      uuid.New(),
				Rail:            "nmi",
				RailCustomerRef: "vault_erased",
				ErasedAt:        &now,
			},
			{
				ID:              uuid.New(),
				CustomerID:      uuid.New(),
				Rail:            "nmi",
				RailCustomerRef: "vault_missing_live",
			},
		},
	}
	ridx := &remoteIndex{
		remoteByRailCustomerRef: map[string]*RemotePaymentMethod{},
		remoteByMethod:          map[string]*RemotePaymentMethod{},
	}
	findings := diffPaymentMethods(ProviderNMI, local, ridx, ProviderTraits{PaymentMethodsExhaustive: true})
	require.Len(t, findings, 1, "erased card must not raise absent_from_vault")
	require.Equal(t, "vault_missing_live", findings[0].SubjectKey)
	require.Equal(t, FindingPaymentMethodMismatch, findings[0].Type)
}
