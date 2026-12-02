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

func TestCCBillAccountingAmountBoundsImportPrice(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	const subRef = "0123"
	rebill := ccbill.DataLinkExportRow{TransactionType: ccbill.DataLinkTxnRebill, Fields: []string{"REBILL", "999999", "0001", subRef, "2026-11-28", "0425", "10.00"}}
	us, eu := uuid.New(), uuid.New()
	usd := priceTerms{id: "fixture-usd-month", amount: 10_000_000, currency: "USD", hours: 720}
	eur := priceTerms{id: "fixture-eur-month", amount: 10_000_000, currency: "EUR", hours: 720}
	l := &lander{scope: merchants.PSPScope{Rail: "ccbill", ID: uuid.New()}, asOf: now}
	marshal := func(v any) []byte {
		raw, err := json.Marshal(v)
		require.NoError(t, err)
		return raw
	}
	signup := ccbillSignup(ccbill.DataLinkExportRow{TransactionType: ccbill.DataLinkTxnNew,
		Fields: []string{"NEW", "999999", "0001", subRef, "20260929120000", "", "", "member", "", "", "", "", "", "", "member@example.test", "", "Y", "10.00", "30", "10.00", "30"}})
	var signupData subscriptionData
	require.NoError(t, json.Unmarshal(marshal(signup.data), &signupData))
	require.NotNil(t, signupData.Stated)

	remote := reconcile.CCBillRemoteTransaction(rebill)
	require.Equal(t, "USD", remote.AccountingCurrency)
	receipt := transactionData{TransactionID: remote.TransactionID, Type: "sale", Success: true, Decimal: remote.Amount, OccurredAt: remote.OccurredAt, Remote: &remote}
	sub := gen.BillingImportRecord{
		Kind: string(billing.PSPImportSubscription), ProviderRef: new(subRef), SourceID: "psp:" + subRef, ID: uuid.New(),
		State: string(billing.PSPImportLinked), Data: marshal(signupData),
	}
	txn := gen.BillingImportRecord{
		Kind: string(billing.PSPImportTransaction), ProviderRef: new(receipt.TransactionID), ID: uuid.New(), SubscriptionRef: new(subRef),
		State: string(billing.PSPImportLinked), Data: marshal(receipt),
	}
	observed := rebillsOf("ccbill", []gen.BillingImportRecord{txn})["123"]

	// USD digits never select a EUR price, from a rebill or a signup.
	l.pspPrices = map[uuid.UUID]priceTerms{us: usd, eu: eur}
	price, reason := l.priceOf(sub, "", nil, observed, 720*time.Hour)
	require.Empty(t, price.id)
	require.Contains(t, reason, "USD accounting amount")
	price, reason = l.priceOf(sub, "", signupData.Stated, rebills{}, 0)
	require.Empty(t, price.id)
	require.Contains(t, reason, "USD accounting amount")

	// A EUR price picked by hand lands the subscription; the USD accounting
	// amount is no EUR sale, and the book records no money.
	sub.ManualPriceID = &eu
	customer := uuid.New()
	book, _, blocked, err := l.declare([]customerGroup{{customer: customer, records: []gen.BillingImportRecord{sub, txn}}})
	require.NoError(t, err)
	require.Empty(t, blocked)
	require.Len(t, book.Subscriptions, 1)
	require.Equal(t, eur.id, book.Subscriptions[0].Price)
}
