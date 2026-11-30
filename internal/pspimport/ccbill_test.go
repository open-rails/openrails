package pspimport

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/stretchr/testify/require"
)

func TestCCBillAccountingEvidenceBoundsImportPriceAndReceipt(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	const subRef = "0123"
	rebill := ccbill.DataLinkExportRow{TransactionType: ccbill.DataLinkTxnRebill, Fields: []string{"REBILL", "999999", "0001", subRef, "2026-11-28", "0425", "10.00"}}
	us, eu := uuid.New(), uuid.New()
	usd := priceTerms{id: "fixture-usd-month", amount: 10_000_000, currency: "USD", hours: 720}
	eur := priceTerms{id: "fixture-eur-month", amount: 10_000_000, currency: "EUR", hours: 720}
	l := &lander{scope: merchants.PSPScope{Rail: "ccbill", ID: uuid.New()}, asOf: now}
	marshal := func(t *testing.T, v any) []byte {
		t.Helper()
		raw, err := json.Marshal(v)
		require.NoError(t, err)
		return raw
	}
	signup := ccbillSignup(ccbill.DataLinkExportRow{TransactionType: ccbill.DataLinkTxnNew,
		Fields: []string{"NEW", "999999", "0001", subRef, "20260929120000", "", "", "member", "", "", "", "", "", "", "member@example.test", "", "Y", "10.00", "30", "10.00", "30"}})
	var signupData subscriptionData
	require.NoError(t, json.Unmarshal(marshal(t, signup.data), &signupData))
	require.NotNil(t, signupData.Stated)
	require.Equal(t, "USD", signupData.Stated.AccountingCurrency)

	for _, stage := range []string{"current", "legacy"} {
		t.Run(stage, func(t *testing.T) {
			remote := reconcile.CCBillRemoteTransaction(rebill)
			stated := *signupData.Stated
			if stage == "legacy" {
				remote.AccountingCurrency, stated.AccountingCurrency = "", ""
			}
			receipt := transactionData{TransactionID: remote.TransactionID, Type: "sale", Success: true, Decimal: remote.Amount, OccurredAt: remote.OccurredAt, Remote: &remote}
			sub := gen.BillingPspImportRecord{
				Kind: string(billing.PSPImportSubscription), Ref: subRef, ID: uuid.New(),
				State: string(billing.PSPImportLinked), Data: marshal(t, signupData),
			}
			txn := gen.BillingPspImportRecord{
				Kind: string(billing.PSPImportTransaction), Ref: receipt.TransactionID, ID: uuid.New(), SubscriptionRef: new(subRef),
				State: string(billing.PSPImportLinked), Data: marshal(t, receipt),
			}
			observed := rebillsOf([]gen.BillingPspImportRecord{txn})[subRef]
			require.Equal(t, "USD", observed.accountingCurrency)
			l.pspPrices = map[uuid.UUID]priceTerms{us: usd, eu: eur}
			price, reason := l.priceOf(sub, "", nil, observed, 720*time.Hour)
			require.Empty(t, price.id)
			require.Contains(t, reason, "USD accounting amount")
			price, reason = l.priceOf(sub, "", &stated, rebills{}, 0)
			require.Empty(t, price.id)
			require.Contains(t, reason, "USD accounting amount")

			// The operator may link an independently known EUR price, but the
			// DataLink accounting amount still cannot become a booked EUR sale.
			sub.ManualPriceID = &eu
			customer := uuid.New()
			d, err := l.declare([]customerGroup{{customer: customer, records: []gen.BillingPspImportRecord{sub, txn}}}, nil)
			require.NoError(t, err)
			require.Len(t, d.book.Subscriptions, 1)
			require.Equal(t, eur.id, d.book.Subscriptions[0].Price)
			require.Empty(t, d.book.Transactions)
			require.Equal(t, billing.PSPImportBlocked, d.outcomes[txn.ID].state)
			require.Contains(t, d.outcomes[txn.ID].reason, "USD accounting amount")

			sub.ManualPriceID = nil
			l.pspPrices = map[uuid.UUID]priceTerms{us: usd}
			d, err = l.declare([]customerGroup{{customer: customer, records: []gen.BillingPspImportRecord{sub, txn}}}, nil)
			require.NoError(t, err)
			require.Len(t, d.book.Transactions, 1)
			require.EqualValues(t, "USD", d.book.Transactions[0].Currency)
			require.Equal(t, usd.amount, d.book.Transactions[0].Amount)
		})
	}
}

func TestCCBillRosterEvidenceIsReprojectedBeforeLanding(t *testing.T) {
	require.Empty(t, ccbillImportEvidence(json.RawMessage(`{"source":"ccbill_psp_import","record":{"Date":"20260105103000"}}`)))
	raw := json.RawMessage(`{"source":"ccbill_datalink_activemembers","record":{"subscription_id":"0123","subaccount":"0001","status":"Y","ignored":"fixture"}}`)
	require.JSONEq(t, `{"source":"ccbill_datalink_activemembers","record":{"subscription_id":"0123","subaccount":"0001","status":"Y"}}`, string(ccbillImportEvidence(raw)))
}
