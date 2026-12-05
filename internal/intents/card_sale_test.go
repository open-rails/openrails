package intents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func testCardSaleIntent(t *testing.T, intentType, rail string) (gen.BillingProviderIntent, payments.NMISalePayload) {
	t.Helper()
	mid := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f0001")
	pspID := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f0002")
	opID := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f0003")
	customerID := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f0004")
	invoiceID := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f0005")
	paymentID := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f0006")
	methodID := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f0007")
	acceptedAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	fpSum := sha256.Sum256([]byte("test-card-sale-request"))
	amount := int64(10_000_000) // $10.00 in native scale
	currency := "USD"

	custodian := models.CustodianNMI
	customerRef, methodRef := "vault_123", "bill_456"
	if rail == "stripe" {
		custodian = models.CustodianStripe
		customerRef, methodRef = "cus_123", "pm_456"
	}
	payload := payments.NMISalePayload{
		RequestFingerprint: hex.EncodeToString(fpSum[:]),
		Provider:           rail,
		PSP:                "primary",
		Amount:             amount,
		Currency:           currency,
		Description:        "Invoice test",
		UserID:             customerID.String(),
		PaymentMethodID:    methodID,
		Instrument: payments.FrozenInstrument{
			Custodian:       custodian,
			CustodianID:     pspID,
			PSPID:           pspID,
			RailCustomerRef: customerRef,
			RailMethodRef:   methodRef,
		},
		PaymentID:  paymentID,
		AcceptedAt: acceptedAt,
		InvoiceID:  invoiceID,
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)

	return gen.BillingProviderIntent{
		ID:         opID,
		MerchantID: mid,
		Rail:       rail,
		IntentType: intentType,
		PspID:      &pspID,
		CustomerID: &customerID,
		InvoiceID:  &invoiceID,
		Amount:     &amount,
		Currency:   &currency,
		Payload:    raw,
	}, payload
}

func TestCardSaleAndLegacyNMISaleReceiptBindingAndValidation(t *testing.T) {
	cardRow, payload := testCardSaleIntent(t, payments.TypeCardSale, "nmi")
	legacyRow, _ := testCardSaleIntent(t, payments.TypeNMISale, "nmi")

	// Both canonical card_sale and legacy nmi_sale decode cleanly.
	_, err := payments.DecodeNMISalePayload(cardRow)
	require.NoError(t, err)
	_, err = payments.DecodeNMISalePayload(legacyRow)
	require.NoError(t, err)

	// CollectionBinding preserves each row's exact IntentType so historical
	// nmi_sale rows keep their original binding kind and payload digest.
	cardBinding, err := CollectionBinding(cardRow)
	require.NoError(t, err)
	legacyBinding, err := CollectionBinding(legacyRow)
	require.NoError(t, err)
	require.Equal(t, payments.TypeCardSale, cardBinding.Kind)
	require.Equal(t, payments.TypeNMISale, legacyBinding.Kind)
	require.Equal(t, cardBinding.PayloadSHA256, legacyBinding.PayloadSHA256)

	minor, err := moneyutil.NativeToRailMinorExact(payload.Currency, payload.Amount)
	require.NoError(t, err)
	evidence := rails.SaleEvidence{
		VaultBillingID:  payload.Instrument.RailMethodRef,
		TransactionID:   "txn_999",
		OrderReference:  payments.NMISaleOrderReference(cardRow.ID, payload.E2ERunID),
		CustomerVaultID: payload.Instrument.RailCustomerRef,
		Amount:          minor,
		Currency:        payload.Currency,
		Approved:        true,
	}

	// Qualify and validate receipts for both canonical card_sale and legacy nmi_sale.
	cardReceipt, err := QualifyNMICollectionReceipt(cardRow, evidence)
	require.NoError(t, err)
	require.NoError(t, cardReceipt.Validate(cardRow))

	legacyReceipt, err := QualifyNMICollectionReceipt(legacyRow, evidence)
	require.NoError(t, err)
	require.NoError(t, legacyReceipt.Validate(legacyRow))

	// Mutating a legacy nmi_sale row's IntentType to card_sale MUST fail
	// receipt validation (confirming historical rows cannot be rewritten in place).
	mutated := legacyRow
	mutated.IntentType = payments.TypeCardSale
	require.Error(t, legacyReceipt.Validate(mutated))

	// ValidateNMISaleTerminal succeeds for both canonical card_sale and legacy nmi_sale.
	for _, tc := range []struct {
		name    string
		row     gen.BillingProviderIntent
		receipt CollectedReceipt
	}{
		{"card_sale", cardRow, cardReceipt},
		{"legacy nmi_sale", legacyRow, legacyReceipt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receiptJSON, err := json.Marshal(tc.receipt.data)
			require.NoError(t, err)
			resEv, err := json.Marshal(map[string]any{
				"sale_submitted":    true,
				"transaction_id":    "txn_999",
				"payment_id":        payload.PaymentID,
				"qualified_receipt": json.RawMessage(receiptJSON),
			})
			require.NoError(t, err)

			succeeded := tc.row
			succeeded.Status = StatusSucceeded
			succeeded.ResultEvidence = resEv
			require.NoError(t, ValidateNMISaleTerminal(succeeded))

			submitted, err := hasSubmissionEvidence(succeeded)
			require.NoError(t, err)
			require.True(t, submitted)
		})
	}
}

func TestCardSaleAndLegacyNMISaleStripeEngineParams(t *testing.T) {
	for _, intentType := range []string{payments.TypeCardSale, payments.TypeNMISale} {
		t.Run(intentType, func(t *testing.T) {
			row, payload := testCardSaleIntent(t, intentType, "stripe")
			params, err := StripeEngineParams(row)
			require.NoError(t, err)
			require.Equal(t, row.ID, params.OperationID)
			require.Equal(t, row.MerchantID, params.MerchantID)
			require.Equal(t, *row.PspID, params.PSPID)
			require.Equal(t, payload.Instrument.RailCustomerRef, params.Instrument.RailCustomerRef)
			require.Equal(t, payload.Instrument.RailMethodRef, params.Instrument.RailMethodRef)
			require.True(t, params.OneTime)
		})
	}
}

type stubAliasHandler struct{ typ string }

func (s *stubAliasHandler) Type() string { return s.typ }
func (s *stubAliasHandler) CheckRelevance(context.Context, gen.BillingProviderIntent) (Relevance, error) {
	return StillRelevant(), nil
}
func (s *stubAliasHandler) Execute(context.Context, gen.BillingProviderIntent) Outcome {
	return Succeeded(nil)
}
func (s *stubAliasHandler) Verify(context.Context, gen.BillingProviderIntent) Outcome {
	return Succeeded(nil)
}
func (s *stubAliasHandler) Backoff(int32) time.Duration { return time.Second }

func TestRegistryRegisterAlias(t *testing.T) {
	h := &stubAliasHandler{typ: payments.TypeCardSale}
	reg := NewRegistry(h)
	reg.RegisterAlias(payments.TypeNMISale, h)

	require.Same(t, h, reg.Lookup(payments.TypeCardSale))
	require.Same(t, h, reg.Lookup(payments.TypeNMISale))
	require.Contains(t, reg.Types(), payments.TypeCardSale)
	require.Contains(t, reg.Types(), payments.TypeNMISale)
	require.Panics(t, func() { reg.RegisterAlias(payments.TypeNMISale, h) })
}
