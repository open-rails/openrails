package intents

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
)

type stubRefundAdapter struct {
	rail        string
	keepAfter   bool
	verifyCalls int
	resolveOut  Outcome
}

func (s *stubRefundAdapter) Rail() string                { return s.rail }
func (s *stubRefundAdapter) KeepRelevantAfterSend() bool { return s.keepAfter }
func (s *stubRefundAdapter) BeforeFence(context.Context, gen.BillingProviderIntent, RefundPayload) (any, *Outcome) {
	return nil, nil
}
func (s *stubRefundAdapter) Send(context.Context, gen.BillingProviderIntent, RefundPayload, sendFence, any) Outcome {
	return Succeeded(nil)
}
func (s *stubRefundAdapter) Verify(context.Context, gen.BillingProviderIntent, RefundPayload) Outcome {
	s.verifyCalls++
	return Succeeded(map[string]any{"rail": s.rail})
}
func (s *stubRefundAdapter) Resolve(context.Context, gen.BillingProviderIntent, RefundPayload, Resolution) (Outcome, error) {
	return s.resolveOut, nil
}

func TestRefundHandlerDispatchAndCapabilities(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nmiStub := &stubRefundAdapter{rail: string(models.RailNMI)}
	ccbillStub := &stubRefundAdapter{rail: string(models.RailCCBill), keepAfter: true}
	h := NewRefundHandler(nil, clockwork.NewFakeClockAt(now), nmiStub, ccbillStub)

	if h.Type() != TypeRefund {
		t.Fatalf("Type() = %q, want %q", h.Type(), TypeRefund)
	}
	if keepPayload, keepEvidence := h.PrunePolicy(); !keepPayload || keepEvidence {
		t.Fatalf("PrunePolicy() = (%v, %v), want (true, false)", keepPayload, keepEvidence)
	}
	if !h.SupportsResolve(gen.BillingProviderIntent{IntentType: TypeRefund, Rail: "nmi"}) {
		t.Fatal("expected SupportsResolve true for registered rail")
	}
	if h.SupportsResolve(gen.BillingProviderIntent{IntentType: TypeRefund, Rail: "solana"}) {
		t.Fatal("expected SupportsResolve false for unregistered rail")
	}

	sentAt := now.Format(time.RFC3339Nano)
	ev, _ := json.Marshal(map[string]any{refundSentKey: sentAt})
	in := gen.BillingProviderIntent{IntentType: TypeRefund, Rail: "ccbill", ResultEvidence: ev}

	if got, ok := h.SubmittedAt(in); !ok || !got.Equal(now) {
		t.Fatalf("SubmittedAt() = (%v, %v), want (%v, true)", got, ok, now)
	}
	if submitted, err := hasSubmissionEvidence(in); err != nil || !submitted {
		t.Fatalf("hasSubmissionEvidence() = (%v, %v), want (true, nil)", submitted, err)
	}
	rel, err := h.CheckRelevance(t.Context(), in)
	if err != nil || !rel.Applicable {
		t.Fatalf("CheckRelevance(sent ccbill) = (%+v, %v), want Applicable=true", rel, err)
	}

	payload, _ := json.Marshal(RefundPayload{
		OriginalPaymentID: uuid.New(),
		ReservationID:     uuid.New(),
		AmountCents:       500,
		Currency:          "USD",
		ProviderTarget:    "txn_1",
	})
	out := h.Verify(t.Context(), gen.BillingProviderIntent{IntentType: TypeRefund, Rail: "nmi", Payload: payload})
	if out.Class != OutcomeSucceeded || nmiStub.verifyCalls != 1 {
		t.Fatalf("Verify(nmi) = %+v (calls=%d)", out, nmiStub.verifyCalls)
	}
	if out := h.Verify(t.Context(), gen.BillingProviderIntent{IntentType: TypeRefund, Rail: "unknown", Payload: payload}); out.Class != OutcomeTerminal {
		t.Fatalf("Verify(unknown) = %+v, want terminal", out)
	}
}

func TestRefundIntentForAndIrreversibleCatalog(t *testing.T) {
	pid := uuid.New()
	for _, rail := range []models.Rail{models.RailNMI, models.RailStripe, models.RailCCBill} {
		typ, provider, key, err := RefundIntentFor(&models.Payment{ID: pid, Rail: rail}, "k1")
		if err != nil {
			t.Fatalf("RefundIntentFor(%s): %v", rail, err)
		}
		if typ != TypeRefund || provider != string(rail) || key != RefundIdempotencyKey(pid, "k1") {
			t.Fatalf("RefundIntentFor(%s) = (%q, %q, %q)", rail, typ, provider, key)
		}
	}
	if !IsIrreversibleIntentType(TypeRefund) || !IsIrreversibleIntentType(TypeMethodDelete) {
		t.Fatal("expected refund and method_delete to be irreversible")
	}
	for _, legacy := range []string{"nmi_refund", "stripe_refund", "ccbill_refund", "nmi_vault_delete", "hyperswitch_method_delete", "platform_method_delete"} {
		if IsIrreversibleIntentType(legacy) {
			t.Fatalf("legacy intent type %q should not be in irreversibleIntentTypes", legacy)
		}
	}
}

func TestMethodDeleteHandlerResolveSupportAndHelpers(t *testing.T) {
	h := NewMethodDeleteHandler(nil, nil, nil, clockwork.NewFakeClock())
	if h.Type() != TypeMethodDelete || TypeMethodDelete != custodians.DeleteMethod {
		t.Fatalf("Type() = %q, want %q", h.Type(), custodians.DeleteMethod)
	}
	if got := ManualPaymentMethodDeleteTypes(); len(got) != 1 || got[0] != TypeMethodDelete {
		t.Fatalf("ManualPaymentMethodDeleteTypes() = %v, want [%s]", got, TypeMethodDelete)
	}

	nmiRow := gen.BillingProviderIntent{IntentType: TypeMethodDelete, Rail: string(models.RailNMI)}
	if !h.SupportsResolve(nmiRow) || !h.SupportsUnsentResolve(nmiRow) {
		t.Fatal("NMI method_delete must support both unknown and unsent operator resolution")
	}
	for _, rail := range []string{models.CustodianHyperSwitch, models.CustodianPlatform, models.CustodianBasisTheory, "unknown"} {
		row := gen.BillingProviderIntent{IntentType: TypeMethodDelete, Rail: rail}
		if h.SupportsResolve(row) || h.SupportsUnsentResolve(row) {
			t.Fatalf("rail %q method_delete must not claim operator resolution support", rail)
		}
	}

	reason := nmiDeleteOriginalVaultMissing
	if !RemovalNeedsSupport(gen.BillingProviderIntent{IntentType: TypeMethodDelete, Rail: string(models.RailNMI), Status: StatusFailedRetryable, LastFailureReason: &reason}) {
		t.Fatal("expected NMI method_delete with missing-vault reason to need support")
	}
	if RemovalNeedsSupport(gen.BillingProviderIntent{IntentType: TypeMethodDelete, Rail: models.CustodianHyperSwitch, Status: StatusFailedRetryable, LastFailureReason: &reason}) {
		t.Fatal("non-NMI method_delete must never report RemovalNeedsSupport")
	}

	// Verify DeletedMethod validates platform/basis_theory, hyperswitch, and nmi under TypeMethodDelete.
	mid, cid, pmid, custID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	actor := cid.String()
	platPayload, _ := json.Marshal(PlatformMethodDeletePayload{
		CustomerID:      cid,
		PaymentMethodID: pmid,
		Instrument: charge.FrozenInstrument{
			Custodian:     models.CustodianPlatform,
			CustodianID:   custID,
			RailMethodRef: "tok_123",
		},
		TenantID:    "tenant_1",
		Environment: "test",
	})
	platEvidence, _ := json.Marshal(map[string]any{"verified_absent": true, "vendor_method_id": "tok_123"})
	platRow := gen.BillingProviderIntent{
		ID:             uuid.New(),
		MerchantID:     mid,
		IntentType:     TypeMethodDelete,
		Rail:           models.CustodianPlatform,
		CustodianID:    &custID,
		Origin:         string(OriginUser),
		Actor:          &actor,
		IdempotencyKey: MethodDeleteKey(pmid),
		Status:         StatusSucceeded,
		Payload:        platPayload,
		ResultEvidence: platEvidence,
	}
	gotPM, gotCust, err := DeletedMethod(platRow)
	if err != nil || gotPM != pmid || gotCust != cid {
		t.Fatalf("DeletedMethod(platform) = (%s, %s, %v)", gotPM, gotCust, err)
	}
	if !isSelfServicePaymentMethodDelete(platRow) {
		t.Fatal("expected platform row to match isSelfServicePaymentMethodDelete")
	}
	if !deleteRecordMatches(platRow, &models.PaymentMethod{ID: pmid, CustomerID: cid}) {
		t.Fatal("expected platform row to match deleteRecordMatches")
	}
}
