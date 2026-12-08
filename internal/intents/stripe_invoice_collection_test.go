package intents

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func stripeInvoiceCollectionAction(t *testing.T, railCustomerRef, providerCustomerRef string, mandate *charge.Mandate) (gen.BillingAction, InvoiceCollectionPayload) {
	t.Helper()
	mid := uuid.New()
	psp := uuid.New()
	cust := uuid.New()
	inv := uuid.New()
	pay := uuid.New()
	pm := uuid.New()
	op := uuid.New()
	payload := InvoiceCollectionPayload{
		Initiator:       charge.InitiatorMerchant,
		InvoiceID:       inv,
		CustomerID:      cust,
		PaymentID:       pay,
		PaymentMethodID: pm,
		Rail:            "stripe",
		Instrument: payments.FrozenInstrument{
			PSPID:           psp,
			Custodian:       models.CustodianStripe,
			CustodianID:     uuid.New(),
			RailCustomerRef: railCustomerRef,
			RailMethodRef:   "pm_invoice123",
			Mandate:         mandate,
		},
		Currency:            "USD",
		Amount:              30_000_000,
		AmountMinor:         moneyutil.Cents(3000),
		ProviderCustomerRef: providerCustomerRef,
		Description:         "invoice " + inv.String(),
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	return gen.BillingAction{
		ID:             op,
		MerchantID:     mid,
		Rail:           "stripe",
		PspID:          &psp,
		IntentType:     TypeInvoiceCollection,
		IdempotencyKey: TypeInvoiceCollection + ":" + inv.String() + ":attempt:0",
		Payload:        raw,
	}, payload
}

func TestStripeEngineParamsInvoiceCollection(t *testing.T) {
	mandate := &charge.Mandate{
		ID:                   uuid.New(),
		Kind:                 charge.AgreementUnscheduled,
		InitialTransactionID: "seti_abc123",
	}

	t.Run("derives unscheduled engine params and falls back to provider customer ref", func(t *testing.T) {
		in, p := stripeInvoiceCollectionAction(t, "", "cus_usage123", mandate)
		params, err := StripeEngineParams(in)
		require.NoError(t, err)
		require.NoError(t, params.Validate())
		require.True(t, params.Unscheduled)
		require.False(t, params.CustomerInitiated)
		require.False(t, params.Initial)
		require.False(t, params.OneTime)
		require.Equal(t, p.CustomerID, params.CustomerID)
		require.Equal(t, "cus_usage123", params.Instrument.RailCustomerRef)
		require.Equal(t, "pm_invoice123", params.Instrument.RailMethodRef)
		require.Equal(t, moneyutil.Cents(3000), params.AmountMinor)

		flow := params.Flow()
		require.Equal(t, charge.InitiatorMerchant, flow.Initiator)
		require.Equal(t, charge.AgreementUnscheduled, flow.Agreement)
		require.Equal(t, mandate, flow.Cites)
	})

	t.Run("refuses conflicting customer ref", func(t *testing.T) {
		in, _ := stripeInvoiceCollectionAction(t, "cus_other", "cus_usage123", mandate)
		_, err := StripeEngineParams(in)
		require.ErrorContains(t, err, "contradicts frozen instrument")
	})

	t.Run("refuses missing mandate for merchant-initiated invoice collection", func(t *testing.T) {
		in, _ := stripeInvoiceCollectionAction(t, "cus_usage123", "cus_usage123", nil)
		params, err := StripeEngineParams(in)
		require.NoError(t, err)
		require.ErrorContains(t, params.Validate(), "lacks a qualified recurring agreement")
	})
}

func TestCollectedReceiptValidateStripeInvoiceCollectionBothFamilies(t *testing.T) {
	mandate := &charge.Mandate{
		ID:                   uuid.New(),
		Kind:                 charge.AgreementUnscheduled,
		InitialTransactionID: "seti_abc123",
	}
	in, p := stripeInvoiceCollectionAction(t, "cus_usage123", "cus_usage123", mandate)
	binding, err := collectionBinding(in)
	require.NoError(t, err)

	engineReceipt := &rails.EngineReceipt{
		PaymentIntentID: "pi_usage123",
		ChargeID:        "ch_usage123",
		CustomerRef:     "cus_usage123",
		MethodRef:       "pm_invoice123",
		AmountMinor:     p.AmountMinor,
		Currency:        p.Currency,
		MerchantID:      in.MerchantID,
		PSPID:           *in.PspID,
		CustomerID:      p.CustomerID,
		OperationID:     in.ID,
	}
	legacyReceipt := &rails.StripeCollectionReceipt{
		InvoiceID:             "in_legacy123",
		Status:                "paid",
		CustomerID:            "cus_usage123",
		PaymentMethodID:       "pm_invoice123",
		AmountPaid:            int64(p.AmountMinor),
		Currency:              p.Currency,
		ChargeID:              "ch_legacy123",
		PaymentIntentID:       "pi_legacy123",
		CollectionKey:         in.ID.String(),
		ChargedAmount:         int64(p.AmountMinor),
		ChargeCurrency:        p.Currency,
		ChargeCustomerID:      "cus_usage123",
		ChargePaid:            true,
		ChargeCaptured:        true,
		ChargeStatus:          "succeeded",
		ChargeInvoiceID:       "in_legacy123",
		ChargePaymentIntentID: "pi_legacy123",
	}

	rEngine := CollectedReceipt{data: collectedReceipt{Version: 1, Family: "collected_payment", Binding: binding, StripeEngine: engineReceipt}}
	require.NoError(t, rEngine.Validate(in))
	require.Equal(t, "ch_usage123", rEngine.TransactionID())
	require.Equal(t, "pi_usage123", rEngine.StripeEnginePaymentIntentID())
	require.Empty(t, rEngine.ExternalInvoiceID())

	rLegacy := CollectedReceipt{data: collectedReceipt{Version: 1, Family: "collected_payment", Binding: binding, Stripe: legacyReceipt}}
	require.NoError(t, rLegacy.Validate(in))
	require.Equal(t, "ch_legacy123", rLegacy.TransactionID())
	require.Equal(t, "in_legacy123", rLegacy.ExternalInvoiceID())

	rBoth := CollectedReceipt{data: collectedReceipt{Version: 1, Family: "collected_payment", Binding: binding, StripeEngine: engineReceipt, Stripe: legacyReceipt}}
	require.Error(t, rBoth.Validate(in))
}

func TestLoadStripeRecurringDeclineInvoiceCollection(t *testing.T) {
	mandate := &charge.Mandate{
		ID:                   uuid.New(),
		Kind:                 charge.AgreementUnscheduled,
		InitialTransactionID: "seti_abc123",
	}
	in, _ := stripeInvoiceCollectionAction(t, "cus_usage123", "cus_usage123", mandate)
	binding, err := collectionBinding(in)
	require.NoError(t, err)

	ev, err := json.Marshal(map[string]any{
		"submitted_at": "2026-12-08T00:00:00Z",
		stripeRecurringDeclineKey: stripeRecurringDecline{
			Binding:         binding,
			FailureCode:     "canceled",
			DeclineCode:     "insufficient_funds",
			PaymentIntentID: "pi_declined123",
		},
	})
	require.NoError(t, err)
	in.ResultEvidence = ev

	decl, found, err := LoadStripeRecurringDecline(in)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "insufficient_funds", decl.Code)
	require.Equal(t, "pi_declined123", decl.PaymentIntentID)
}
