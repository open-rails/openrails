package reconcile

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCCBillReconciliationKeepsAccountingCurrency(t *testing.T) {
	const subRef = "0123"
	rebill := RemoteTransaction{
		TransactionID:      "0425",
		SubscriptionID:     subRef,
		Type:               TransactionTypeSale,
		Success:            true,
		Amount:             "10.00",
		AccountingCurrency: CCBillAccountingCurrency,
		OccurredAt:         time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
	}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	snap := &RemoteSnapshot{
		Provider: ProviderCCBill, Transactions: []RemoteTransaction{rebill},
		Capabilities: Capabilities{Transactions: true},
	}
	local := &LocalState{Subscriptions: []LocalSubscription{{
		ID: uuid.New(), CustomerID: uuid.New(), PriceID: new(uuid.New()), Rail: "ccbill",
		RailSubscriptionID: subRef, Status: "canceled", PriceCurrency: "EUR",
	}}}
	findings := diffProvider(ProviderCCBill, snap, local, nil, now, diffOptions{})
	require.Len(t, findings, 1)
	require.Equal(t, FindingChargeMissingLocal, findings[0].Type)
	require.Equal(t, FindingStatusAdminRequired, findings[0].Status)
	require.Nil(t, findings[0].Apply)
	require.Equal(t, "USD", findings[0].RemoteEvidence["accounting_currency"])

	local.Subscriptions[0].PriceCurrency = "USD"
	findings = diffProvider(ProviderCCBill, snap, local, nil, now, diffOptions{})
	require.Len(t, findings, 1)
	require.NotNil(t, findings[0].Apply)
	action := findings[0].Apply.BackfillPayment
	require.NotNil(t, action)
	require.Equal(t, "USD", action.Currency)
	require.EqualValues(t, 1000, action.AmountCents)
	require.Equal(t, "USD", action.Metadata["accounting_currency"])
}
