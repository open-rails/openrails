package pspimport

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/stretchr/testify/require"
)

func TestCCBillAccountingAmountBoundsImportPrice(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	const subRef = "0123"
	us, eu := uuid.New(), uuid.New()
	usd := priceTerms{id: "fixture-usd-month", amount: 10_000_000, currency: "USD", hours: 720}
	eur := priceTerms{id: "fixture-eur-month", amount: 10_000_000, currency: "EUR", hours: 720}
	l := &lander{scope: merchants.PSPScope{Rail: "ccbill", ID: uuid.New()}, asOf: now}
	marshal := func(v any) []byte {
		raw, err := json.Marshal(v)
		require.NoError(t, err)
		return raw
	}
	signupData := SubscriptionData{
		StartedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC),
		Stated:    &StatedTerms{Decimal: "10.00", IntervalHours: 720},
	}

	remote := reconcile.RemoteTransaction{
		TransactionID:      "0425",
		SubscriptionID:     subRef,
		Type:               reconcile.TransactionTypeSale,
		Success:            true,
		Amount:             "10.00",
		AccountingCurrency: reconcile.CCBillAccountingCurrency,
		OccurredAt:         time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
	}
	require.Equal(t, "USD", remote.AccountingCurrency)
	receipt := TransactionData{TransactionID: remote.TransactionID, Type: "sale", Success: true, Decimal: remote.Amount, OccurredAt: remote.OccurredAt, Remote: &remote}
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

func TestStepStatusMapping(t *testing.T) {
	status, ok := stepStatus(StepPull)
	require.True(t, ok)
	require.Equal(t, billing.PSPImportPulling, status)

	status, ok = stepStatus(StepRelink)
	require.True(t, ok)
	require.Equal(t, billing.PSPImportPulling, status)

	status, ok = stepStatus(StepApply)
	require.True(t, ok)
	require.Equal(t, billing.PSPImportApplying, status)

	_, ok = stepStatus(Step("unknown"))
	require.False(t, ok)
}
