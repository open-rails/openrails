package reconcile

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/stretchr/testify/require"
)

func TestCCBillReconciliationKeepsAccountingCurrency(t *testing.T) {
	const subRef = "0123"
	row := ccbill.DataLinkExportRow{TransactionType: ccbill.DataLinkTxnRebill, Fields: []string{"REBILL", "999999", "0001", subRef, "2026-11-28", "0425", "10.00"}}
	rebill := CCBillRemoteTransaction(row)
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

func TestCCBillStoredCurrencylessBackfillCannotBookEUR(t *testing.T) {
	writer := &PGLocalWriter{}
	changed, err := writer.BackfillPayment(t.Context(), BackfillPaymentAction{
		Rail: "ccbill", Currency: "EUR", Metadata: map[string]any{"currency_provenance": "inherited_from_subscription_price"},
	})
	require.False(t, changed)
	require.ErrorContains(t, err, "USD accounting amount")
}
