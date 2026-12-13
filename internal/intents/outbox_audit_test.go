package intents

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
)

func TestStripeCancelArmingAndReversibility(t *testing.T) {
	subID := uuid.New()
	pspID := uuid.New()
	mid := uuid.New()
	cid := uuid.New()
	actor := cid.String()

	revPayload, _ := json.Marshal(StripeCancelPayload{RailSubscriptionID: "sub_rev", Reversible: true})
	immPayload, _ := json.Marshal(StripeCancelPayload{RailSubscriptionID: "sub_imm", Reversible: false})

	if WaitsOnArming(gen.BillingAction{
		IntentType: TypeProviderCancel, Rail: "stripe", Origin: string(OriginSystem),
		SubscriptionID: &subID, Payload: revPayload,
	}) {
		t.Fatal("reversible Stripe cancel_at_period_end must not wait on destructive_armed")
	}
	if !WaitsOnArming(gen.BillingAction{
		IntentType: TypeProviderCancel, Rail: "stripe", Origin: string(OriginSystem),
		SubscriptionID: nil, Payload: revPayload,
	}) {
		t.Fatal("unlinked Stripe provider_cancel must wait on destructive_armed even if payload sets reversible")
	}
	if !WaitsOnArming(gen.BillingAction{
		IntentType: TypeProviderCancel, Rail: "stripe", Origin: string(OriginSystem),
		SubscriptionID: &subID, Payload: immPayload,
	}) {
		t.Fatal("immediate Stripe DELETE provider_cancel must wait on destructive_armed")
	}
	if !WaitsOnArmingForImmediateDelete(gen.BillingAction{
		IntentType: TypeProviderCancel, Rail: "stripe", Origin: string(OriginSystem),
		SubscriptionID: &subID, Payload: revPayload,
	}) {
		t.Fatal("runtime immediate DELETE for system Stripe cancel must require destructive_armed")
	}
	if WaitsOnArmingForImmediateDelete(gen.BillingAction{
		ID: uuid.New(), MerchantID: mid, IntentType: TypeProviderCancel, Rail: "stripe",
		Origin: string(OriginUser), SubscriptionID: &subID, PspID: &pspID, Actor: &actor,
	}) {
		t.Fatal("customer self-cancel must remain exempt from destructive_armed even on immediate DELETE")
	}

	// Verify local reversibility classification for Stripe subscriptions.
	endChargeback := models.EndReasonChargeback
	endMerchant := models.EndReasonMerchant
	if !isSubReversibleStripeCancel(&models.Subscription{Rail: models.RailStripe, Status: models.StatusActive, CancelAtPeriodEnd: true}) {
		t.Fatal("active cancel_at_period_end Stripe subscription should be reversible")
	}
	if isSubReversibleStripeCancel(&models.Subscription{Rail: models.RailStripe, Status: models.StatusPastDue, CancelAtPeriodEnd: true}) {
		t.Fatal("past_due Stripe subscription must NOT be classified as reversible (Stripe issues immediate DELETE)")
	}
	if !isSubReversibleStripeCancel(&models.Subscription{Rail: models.RailStripe, Status: models.StatusEnded, EndReason: &endChargeback}) {
		t.Fatal("chargeback Stripe cancel should remain reversible (cancel_at_period_end while active)")
	}
	if isSubReversibleStripeCancel(&models.Subscription{Rail: models.RailStripe, Status: models.StatusEnded, EndReason: &endMerchant}) {
		t.Fatal("already-ended merchant-revoked Stripe subscription must NOT be reversible")
	}
}

func TestNMISchedulePauseReasonCopy(t *testing.T) {
	if got := NMISchedulePauseReason(true); got != "Payment method requires update — pause NMI schedule during dunning" {
		t.Fatalf("NMISchedulePauseReason(true) = %q", got)
	}
	if got := NMISchedulePauseReason(false); got != "Payment method updated — resume NMI schedule" {
		t.Fatalf("NMISchedulePauseReason(false) = %q", got)
	}
}

func TestRetiredCredentialDeleteCodecAndBreaker(t *testing.T) {
	mid := uuid.New()
	rcID := uuid.New()
	vaultID := uuid.New()
	pspID := uuid.New()
	retActor := "openrails:automation|" + destructive.RetentionSource

	nmiPayload, _ := json.Marshal(RetiredCredentialDeletePayload{
		RetiredCredentialID: rcID,
		Custodian:           models.CustodianNMI,
		CardVaultID:         vaultID,
		PspID:               &pspID,
		RailCustomerRef:     "vault_123",
		RailMethodRef:       "bill_1",
		BillingEntryOnly:    true,
		ErasedBy:            "retention",
	})
	nmiEvidence, _ := json.Marshal(map[string]any{
		"erased":                true,
		"retired_credential_id": rcID.String(),
		"vault_id":              "vault_123",
	})
	nmiRow := gen.BillingAction{
		ID:             uuid.New(),
		MerchantID:     mid,
		Rail:           models.CustodianNMI,
		IntentType:     TypeMethodDelete,
		PspID:          &pspID,
		IdempotencyKey: RetiredCredentialDeleteKey(rcID),
		Status:         StatusSucceeded,
		Origin:         string(OriginSystem),
		Actor:          &retActor,
		Payload:        nmiPayload,
		ResultEvidence: nmiEvidence,
	}

	if !IsRetiredCredentialDelete(nmiRow) {
		t.Fatal("expected IsRetiredCredentialDelete to match retired_credential_delete key")
	}
	if err := DecodeMethodDeleteRequest(nmiRow); err != nil {
		t.Fatalf("DecodeMethodDeleteRequest(retired NMI) = %v", err)
	}
	if _, _, err := DeletedMethod(nmiRow); err != nil {
		t.Fatalf("DeletedMethod(retired NMI) = %v", err)
	}
	if !WaitsOnArming(nmiRow) {
		t.Fatal("retired credential method_delete must wait on destructive_armed")
	}
	if spend := writeSpend(nmiRow); spend.Class != destructive.CardRetention {
		t.Fatalf("retired credential writeSpend class = %q, want %q", spend.Class, destructive.CardRetention)
	}

	// Basis Theory / Platform retired credential must use card_vault_id (not psp_id).
	btPayload, _ := json.Marshal(RetiredCredentialDeletePayload{
		RetiredCredentialID: rcID,
		Custodian:           models.CustodianPlatform,
		CardVaultID:         vaultID,
		RailMethodRef:       "tok_old_1",
		ErasedBy:            "purge",
	})
	btRow := gen.BillingAction{
		ID:             uuid.New(),
		MerchantID:     mid,
		Rail:           models.CustodianPlatform,
		IntentType:     TypeMethodDelete,
		CardVaultID:    &vaultID,
		IdempotencyKey: RetiredCredentialDeleteKey(rcID),
		Status:         StatusPending,
		Origin:         string(OriginSystem),
		Actor:          ptr("openrails:automation|merchant_purge"),
		Payload:        btPayload,
	}
	if err := DecodeMethodDeleteRequest(btRow); err != nil {
		t.Fatalf("DecodeMethodDeleteRequest(retired platform) = %v", err)
	}
	if spend := writeSpend(btRow); spend.Class != destructive.CardRetention {
		t.Fatalf("merchant purge retired credential writeSpend class = %q, want %q", spend.Class, destructive.CardRetention)
	}

	// Invalid: platform retired credential with psp_id set must be rejected.
	badRow := btRow
	badRow.PspID = &pspID
	if err := DecodeMethodDeleteRequest(badRow); err == nil {
		t.Fatal("expected platform retired credential with psp_id to be rejected")
	}
}
