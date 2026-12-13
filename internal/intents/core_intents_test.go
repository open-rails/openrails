package intents

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
)

type stubRefundAdapter struct {
	rail        string
	keepAfter   bool
	verifyCalls int
	resolveOut  Outcome
}

func (s *stubRefundAdapter) Rail() string                { return s.rail }
func (s *stubRefundAdapter) KeepRelevantAfterSend() bool { return s.keepAfter }
func (s *stubRefundAdapter) BeforeFence(context.Context, gen.BillingAction, RefundPayload) (any, *Outcome) {
	return nil, nil
}
func (s *stubRefundAdapter) Send(context.Context, gen.BillingAction, RefundPayload, SendFence, any) Outcome {
	return Succeeded(nil)
}
func (s *stubRefundAdapter) Verify(context.Context, gen.BillingAction, RefundPayload) Outcome {
	s.verifyCalls++
	return Succeeded(map[string]any{"rail": s.rail})
}
func (s *stubRefundAdapter) Resolve(context.Context, gen.BillingAction, RefundPayload, Resolution) (Outcome, error) {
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
	if !h.SupportsResolve(gen.BillingAction{IntentType: TypeRefund, Rail: "nmi"}) {
		t.Fatal("expected SupportsResolve true for registered rail")
	}
	if h.SupportsResolve(gen.BillingAction{IntentType: TypeRefund, Rail: "solana"}) {
		t.Fatal("expected SupportsResolve false for unregistered rail")
	}

	sentAt := now.Format(time.RFC3339Nano)
	ev, _ := json.Marshal(map[string]any{refundSentKey: sentAt})
	in := gen.BillingAction{IntentType: TypeRefund, Rail: "ccbill", ResultEvidence: ev}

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
	out := h.Verify(t.Context(), gen.BillingAction{IntentType: TypeRefund, Rail: "nmi", Payload: payload})
	if out.Class != OutcomeSucceeded || nmiStub.verifyCalls != 1 {
		t.Fatalf("Verify(nmi) = %+v (calls=%d)", out, nmiStub.verifyCalls)
	}
	if out := h.Verify(t.Context(), gen.BillingAction{IntentType: TypeRefund, Rail: "unknown", Payload: payload}); out.Class != OutcomeTerminal {
		t.Fatalf("Verify(unknown) = %+v, want terminal", out)
	}
}

func TestRefundIntentForAndIrreversibleCatalog(t *testing.T) {
	pid := uuid.New()
	for _, rail := range []models.Rail{models.RailNMI, models.RailStripe, models.RailCCBill} {
		typ, provider, key, err := RefundIntentFor(&gen.BillingPayment{ID: pid, Rail: new(string(rail))}, "k1")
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

func TestRefundWaitsOnArming(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	daID := uuid.New()

	for _, rail := range []models.Rail{models.RailNMI, models.RailStripe, models.RailCCBill} {
		for _, origin := range []Origin{OriginAdmin, OriginSystem} {
			if !WaitsOnArming(gen.BillingAction{IntentType: TypeRefund, Rail: string(rail), Origin: string(origin)}) {
				t.Fatalf("expected %s %s refund to wait on destructive arming", rail, origin)
			}
		}
		// Admin refund with a DestructiveActionID still waits on arming (not a single-action system approval).
		if !WaitsOnArming(gen.BillingAction{
			IntentType:          TypeRefund,
			Rail:                string(rail),
			Origin:              string(OriginAdmin),
			DestructiveActionID: &daID,
		}) {
			t.Fatalf("expected %s admin refund with DestructiveActionID to wait on destructive arming", rail)
		}
		// Pre-approved system refund without destructive confirmation still waits on arming.
		if !WaitsOnArming(gen.BillingAction{
			IntentType: TypeRefund,
			Rail:       string(rail),
			Origin:     string(OriginSystem),
			ApprovedAt: &now,
		}) {
			t.Fatalf("expected %s pre-approved system refund without DestructiveActionID to wait on destructive arming", rail)
		}
		// System refund explicitly approved with single-action destructive confirmation bypasses arming.
		if WaitsOnArming(gen.BillingAction{
			IntentType:          TypeRefund,
			Rail:                string(rail),
			Origin:              string(OriginSystem),
			ApprovedAt:          &now,
			DestructiveActionID: &daID,
		}) {
			t.Fatalf("expected %s destructively-confirmed approved system refund to bypass destructive arming", rail)
		}
	}
}

type stubMethodDeleteAdapter struct {
	rails []string
}

func (s *stubMethodDeleteAdapter) Rails() []string { return s.rails }
func (*stubMethodDeleteAdapter) Refuse(context.Context, *models.PaymentMethod) error {
	return nil
}
func (*stubMethodDeleteAdapter) Admit(context.Context, *Store, payments.EraseRequest) (gen.BillingAction, error) {
	return gen.BillingAction{}, nil
}
func (*stubMethodDeleteAdapter) CheckRelevance(context.Context, gen.BillingAction) (Relevance, error) {
	return StillRelevant(), nil
}
func (*stubMethodDeleteAdapter) Execute(context.Context, gen.BillingAction) Outcome {
	return Succeeded(nil)
}
func (*stubMethodDeleteAdapter) Verify(context.Context, gen.BillingAction) Outcome {
	return Succeeded(nil)
}
func (*stubMethodDeleteAdapter) ValidateRequest(in gen.BillingAction) error {
	var p struct {
		CustomerID      uuid.UUID `json:"customer_id"`
		PaymentMethodID uuid.UUID `json:"payment_method_id"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil || p.CustomerID == uuid.Nil || p.PaymentMethodID == uuid.Nil {
		return payments.ErrPaymentMethodDeleteUnsafe
	}
	return nil
}
func (*stubMethodDeleteAdapter) MatchesCard(in gen.BillingAction, pm *models.PaymentMethod) bool {
	var p struct {
		CustomerID      uuid.UUID `json:"customer_id"`
		PaymentMethodID uuid.UUID `json:"payment_method_id"`
	}
	return json.Unmarshal(in.Payload, &p) == nil && p.PaymentMethodID == pm.ID && p.CustomerID == pm.CustomerID
}
func (*stubMethodDeleteAdapter) TargetCard(in gen.BillingAction) (uuid.UUID, uuid.UUID, bool) {
	var p struct {
		CustomerID      uuid.UUID `json:"customer_id"`
		PaymentMethodID uuid.UUID `json:"payment_method_id"`
	}
	if json.Unmarshal(in.Payload, &p) != nil || p.PaymentMethodID == uuid.Nil || p.CustomerID == uuid.Nil {
		return uuid.Nil, uuid.Nil, false
	}
	return p.PaymentMethodID, p.CustomerID, true
}
func (*stubMethodDeleteAdapter) ValidateArchived(in gen.BillingAction) (uuid.UUID, uuid.UUID, error) {
	var p struct {
		CustomerID      uuid.UUID `json:"customer_id"`
		PaymentMethodID uuid.UUID `json:"payment_method_id"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil || p.PaymentMethodID == uuid.Nil || p.CustomerID == uuid.Nil || !DeletedMethodActorMatches(in, p.CustomerID) {
		return uuid.Nil, uuid.Nil, payments.ErrPaymentMethodDeleteUnsafe
	}
	return p.PaymentMethodID, p.CustomerID, nil
}

type stubResolvableMethodDeleteAdapter struct {
	stubMethodDeleteAdapter
}

func (*stubResolvableMethodDeleteAdapter) Resolve(context.Context, gen.BillingAction, Resolution) (Outcome, error) {
	return Succeeded(nil), nil
}
func (*stubResolvableMethodDeleteAdapter) ResolveUnsent(context.Context, gen.BillingAction, Resolution) (Outcome, error) {
	return Succeeded(nil), nil
}

func TestMethodDeleteHandlerResolveSupportAndHelpers(t *testing.T) {
	nmiStub := &stubResolvableMethodDeleteAdapter{stubMethodDeleteAdapter{rails: []string{string(models.RailNMI)}}}
	platStub := &stubMethodDeleteAdapter{rails: []string{models.CustodianPlatform, models.CustodianBasisTheory}}
	hsStub := &stubMethodDeleteAdapter{rails: []string{models.CustodianHyperSwitch}}
	h := NewMethodDeleteHandler(nmiStub, hsStub, platStub)
	if h.Type() != TypeMethodDelete || TypeMethodDelete != custodians.DeleteMethod {
		t.Fatalf("Type() = %q, want %q", h.Type(), custodians.DeleteMethod)
	}

	nmiRow := gen.BillingAction{IntentType: TypeMethodDelete, Rail: string(models.RailNMI)}
	if !h.SupportsResolve(nmiRow) || !h.SupportsUnsentResolve(nmiRow) {
		t.Fatal("NMI method_delete must support both unknown and unsent operator resolution")
	}
	for _, rail := range []string{models.CustodianHyperSwitch, models.CustodianPlatform, models.CustodianBasisTheory, "unknown"} {
		row := gen.BillingAction{IntentType: TypeMethodDelete, Rail: rail}
		if h.SupportsResolve(row) || h.SupportsUnsentResolve(row) {
			t.Fatalf("rail %q method_delete must not claim operator resolution support", rail)
		}
	}

	reason := NMIDeleteOriginalVaultMissing
	if !RemovalNeedsSupport(gen.BillingAction{IntentType: TypeMethodDelete, Rail: string(models.RailNMI), Status: StatusFailedRetryable, LastFailureReason: &reason}) {
		t.Fatal("expected NMI method_delete with missing-vault reason to need support")
	}
	if RemovalNeedsSupport(gen.BillingAction{IntentType: TypeMethodDelete, Rail: models.CustodianHyperSwitch, Status: StatusFailedRetryable, LastFailureReason: &reason}) {
		t.Fatal("non-NMI method_delete must never report RemovalNeedsSupport")
	}
	unqualified := NMIDeleteVaultUnqualified
	if !RemovalNeedsSupport(gen.BillingAction{IntentType: TypeMethodDelete, Rail: string(models.RailNMI), Status: StatusPending, LastFailureReason: &unqualified}) {
		t.Fatal("expected NMI method_delete parked on an unqualified vault to need support")
	}

	// Verify DeletedMethod, DecodeMethodDeleteRequest, authority and card-matching
	// dispatch through registered MethodDeleteAdapter codecs.
	mid, cid, pmid, custID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	actor := cid.String()
	platPayload, _ := json.Marshal(map[string]any{
		"customer_id":       cid,
		"payment_method_id": pmid,
	})
	platEvidence, _ := json.Marshal(map[string]any{"verified_absent": true, "vendor_method_id": "tok_123"})
	platRow := gen.BillingAction{
		ID:             uuid.New(),
		MerchantID:     mid,
		IntentType:     TypeMethodDelete,
		Rail:           models.CustodianPlatform,
		CardVaultID:    &custID,
		Origin:         string(OriginUser),
		Actor:          &actor,
		IdempotencyKey: MethodDeleteKey(pmid),
		Status:         StatusSucceeded,
		Payload:        platPayload,
		ResultEvidence: platEvidence,
	}
	if err := DecodeMethodDeleteRequest(platRow); err != nil {
		t.Fatalf("DecodeMethodDeleteRequest(platform) = %v", err)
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

type stubCancelAdapter struct {
	rail        string
	execCalls   int
	verifyCalls int
}

func (s *stubCancelAdapter) Rail() string { return s.rail }
func (s *stubCancelAdapter) CheckRelevance(context.Context, gen.BillingAction) (Relevance, error) {
	return StillRelevant(), nil
}
func (s *stubCancelAdapter) Execute(context.Context, gen.BillingAction) Outcome {
	s.execCalls++
	return Succeeded(map[string]any{"rail": s.rail})
}
func (s *stubCancelAdapter) Verify(context.Context, gen.BillingAction) Outcome {
	s.verifyCalls++
	return Succeeded(map[string]any{"rail": s.rail})
}

func TestProviderCancelHandlerArmingAndBreaker(t *testing.T) {
	nmiStub := &stubCancelAdapter{rail: string(models.RailNMI)}
	stripeStub := &stubCancelAdapter{rail: string(models.RailStripe)}
	ccbillStub := &stubCancelAdapter{rail: string(models.RailCCBill)}
	h := NewProviderCancelHandler(nmiStub, stripeStub, ccbillStub)

	if h.Type() != TypeProviderCancel {
		t.Fatalf("Type() = %q, want %q", h.Type(), TypeProviderCancel)
	}
	if out := h.Execute(t.Context(), gen.BillingAction{IntentType: TypeProviderCancel, Rail: "stripe"}); out.Class != OutcomeSucceeded || stripeStub.execCalls != 1 {
		t.Fatalf("Execute(stripe) = %+v (calls=%d)", out, stripeStub.execCalls)
	}
	if out := h.Execute(t.Context(), gen.BillingAction{IntentType: TypeProviderCancel, Rail: "unknown"}); out.Class != OutcomeParked {
		t.Fatalf("Execute(unknown) = %+v, want parked", out)
	}
	if out := h.Verify(t.Context(), gen.BillingAction{IntentType: TypeProviderCancel, Rail: "ccbill"}); out.Class != OutcomeSucceeded || ccbillStub.verifyCalls != 1 {
		t.Fatalf("Verify(ccbill) = %+v (calls=%d)", out, ccbillStub.verifyCalls)
	}
	if out := h.Verify(t.Context(), gen.BillingAction{IntentType: TypeProviderCancel, Rail: "unknown"}); out.Class != OutcomeAmbiguous {
		t.Fatalf("Verify(unknown) = %+v, want ambiguous", out)
	}

	if !IsIrreversibleIntentType(TypeProviderCancel) {
		t.Fatal("expected provider_cancel to be irreversible")
	}
	for _, legacy := range []string{"nmi_delete_subscription", "stripe_cancel_subscription", "ccbill_cancel_subscription"} {
		if IsIrreversibleIntentType(legacy) {
			t.Fatalf("legacy cancel type %q should not be irreversible", legacy)
		}
	}

	// Destructive arming holds NMI, CCBill, unlinked Stripe, and immediate
	// Stripe cancels; only reversible Stripe cancel_at_period_end is exempt.
	subID, pspID, mid, cid := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	actor := cid.String()
	if !WaitsOnArming(gen.BillingAction{IntentType: TypeProviderCancel, Rail: "nmi", Origin: string(OriginSystem)}) {
		t.Fatal("expected NMI system provider_cancel to wait on destructive arming")
	}
	if !WaitsOnArming(gen.BillingAction{IntentType: TypeProviderCancel, Rail: "ccbill", Origin: string(OriginSystem)}) {
		t.Fatal("expected CCBill system provider_cancel to wait on destructive arming")
	}
	stripeReversiblePayload, _ := json.Marshal(StripeCancelPayload{RailSubscriptionID: "sub_rev", Reversible: true})
	if WaitsOnArming(gen.BillingAction{
		IntentType: TypeProviderCancel, Rail: "stripe", Origin: string(OriginSystem),
		SubscriptionID: &subID, Payload: stripeReversiblePayload,
	}) {
		t.Fatal("reversible Stripe cancel_at_period_end must NOT wait on destructive arming")
	}
	if !WaitsOnArming(gen.BillingAction{IntentType: TypeProviderCancel, Rail: "stripe", Origin: string(OriginSystem)}) {
		t.Fatal("unlinked Stripe provider_cancel (immediate DELETE) MUST wait on destructive arming")
	}
	stripeImmediatePayload, _ := json.Marshal(StripeCancelPayload{RailSubscriptionID: "sub_imm", Reversible: false})
	if !WaitsOnArming(gen.BillingAction{
		IntentType: TypeProviderCancel, Rail: "stripe", Origin: string(OriginSystem),
		SubscriptionID: &subID, Payload: stripeImmediatePayload,
	}) {
		t.Fatal("immediate Stripe provider_cancel (DELETE) MUST wait on destructive arming")
	}
	// Customer's own accepted cancel skips arming.
	if WaitsOnArming(gen.BillingAction{
		ID: uuid.New(), MerchantID: mid, IntentType: TypeProviderCancel, Rail: "nmi",
		Origin: string(OriginUser), SubscriptionID: &subID, PspID: &pspID, Actor: &actor,
	}) {
		t.Fatal("accepted customer provider_cancel must not wait on arming")
	}
	// Chargeback stop skips arming only for NMI provider-origin cancel with chargeback payload.
	cbPayload, _ := json.Marshal(NMIDeletePayload{RailSubscriptionID: "sub_1", Chargeback: "dsp_123"})
	if WaitsOnArming(gen.BillingAction{
		IntentType: TypeProviderCancel, Rail: "nmi", Origin: string(OriginProvider),
		SubscriptionID: &subID, Payload: cbPayload,
	}) {
		t.Fatal("NMI chargeback stop must not wait on arming")
	}
	if !WaitsOnArming(gen.BillingAction{
		IntentType: TypeProviderCancel, Rail: "ccbill", Origin: string(OriginProvider),
		SubscriptionID: &subID, Payload: cbPayload,
	}) {
		t.Fatal("non-NMI provider_cancel must not match isChargebackStop")
	}

	// Stripe schedule ordering applies only to Stripe provider_cancel and stripe_resume_subscription.
	if !stripeScheduleWrite(TypeProviderCancel, "stripe") || !stripeScheduleWrite(TypeStripeResumeSubscription, "stripe") {
		t.Fatal("expected stripe cancel and resume to take Stripe schedule ordering lock")
	}
	if stripeScheduleWrite(TypeProviderCancel, "nmi") || stripeScheduleWrite(TypeProviderCancel, "ccbill") {
		t.Fatal("non-Stripe provider_cancel must not match stripeScheduleWrite")
	}

	// Idempotency key prefixes stay stable across intent_type unification.
	if got := NMIDeleteIdempotencyKey(subID, pspID, "sub_1"); !strings.HasPrefix(got, "nmi_delete_subscription:") {
		t.Fatalf("NMIDeleteIdempotencyKey() = %q, want nmi_delete_subscription: prefix", got)
	}
	if got := CCBillCancelIdempotencyKey(subID); !strings.HasPrefix(got, "ccbill_cancel_subscription:") {
		t.Fatalf("CCBillCancelIdempotencyKey() = %q, want ccbill_cancel_subscription: prefix", got)
	}
	if got := StripeCancelIdempotencyKey(subID, nil); !strings.HasPrefix(got, "stripe_cancel_subscription:") {
		t.Fatalf("StripeCancelIdempotencyKey() = %q, want stripe_cancel_subscription: prefix", got)
	}
}

type stubTierChangeAdapter struct {
	rail            string
	commitsTerminal bool
	backoff         time.Duration
	keepPayload     bool
	keepEvidence    bool
}

func (s *stubTierChangeAdapter) Rail() string { return s.rail }
func (s *stubTierChangeAdapter) CheckRelevance(context.Context, gen.BillingAction) (Relevance, error) {
	return StillRelevant(), nil
}
func (s *stubTierChangeAdapter) Execute(context.Context, gen.BillingAction) Outcome {
	return Succeeded(map[string]any{"rail": s.rail})
}
func (s *stubTierChangeAdapter) Verify(context.Context, gen.BillingAction) Outcome {
	return Succeeded(map[string]any{"rail": s.rail})
}
func (s *stubTierChangeAdapter) Backoff(int32) time.Duration { return s.backoff }
func (s *stubTierChangeAdapter) CommitsTerminalOutcome() bool {
	return s.commitsTerminal
}
func (s *stubTierChangeAdapter) PrunePolicy() (bool, bool) {
	return s.keepPayload, s.keepEvidence
}

type stubResolvableTierAdapter struct {
	stubTierChangeAdapter
}

func (*stubResolvableTierAdapter) Resolve(context.Context, gen.BillingAction, Resolution) (Outcome, error) {
	return Succeeded(nil), nil
}

type stubUnsentResolvableTierAdapter struct {
	stubResolvableTierAdapter
}

func (*stubUnsentResolvableTierAdapter) ResolveUnsent(context.Context, gen.BillingAction, Resolution) (Outcome, error) {
	return Succeeded(nil), nil
}

func TestTierChangeHandlerCapabilitiesAndGuards(t *testing.T) {
	nmi := &stubResolvableTierAdapter{stubTierChangeAdapter{rail: "nmi", commitsTerminal: true, backoff: 30 * time.Second, keepPayload: true, keepEvidence: true}}
	stripe := &stubUnsentResolvableTierAdapter{stubResolvableTierAdapter{stubTierChangeAdapter{rail: "stripe", commitsTerminal: true, backoff: 30 * time.Second, keepPayload: true, keepEvidence: true}}}
	solana := &stubTierChangeAdapter{rail: "solana", commitsTerminal: false, backoff: 5 * time.Second, keepPayload: false, keepEvidence: false}
	h := NewTierChangeHandler(nmi, stripe, solana)

	if h.Type() != TypeTierChange {
		t.Fatalf("Type() = %q, want %q", h.Type(), TypeTierChange)
	}

	nmiRow := gen.BillingAction{IntentType: TypeTierChange, Rail: "nmi", Status: StatusPending}
	stripeRow := gen.BillingAction{IntentType: TypeTierChange, Rail: "stripe", Status: StatusPending}
	solanaRow := gen.BillingAction{IntentType: TypeTierChange, Rail: "solana", Status: StatusPending}
	unknownRow := gen.BillingAction{IntentType: TypeTierChange, Rail: "unknown", Status: StatusPending}

	if keepPayload, keepEvidence := prunePolicyFor(h, nmiRow); !keepPayload || !keepEvidence {
		t.Fatalf("PrunePolicyFor(nmi) = (%v, %v), want (true, true)", keepPayload, keepEvidence)
	}
	if keepPayload, keepEvidence := prunePolicyFor(h, stripeRow); !keepPayload || !keepEvidence {
		t.Fatalf("PrunePolicyFor(stripe) = (%v, %v), want (true, true)", keepPayload, keepEvidence)
	}
	if keepPayload, keepEvidence := prunePolicyFor(h, solanaRow); keepPayload || keepEvidence {
		t.Fatalf("PrunePolicyFor(solana) = (%v, %v), want (false, false)", keepPayload, keepEvidence)
	}
	if keepPayload, keepEvidence := prunePolicyFor(h, unknownRow); keepPayload || keepEvidence {
		t.Fatalf("PrunePolicyFor(unknown) = (%v, %v), want (false, false)", keepPayload, keepEvidence)
	}
	if got := solanasubs.ChangeKey("ref_1"); got != "solana_tier_change:ref_1" {
		t.Fatalf("solanasubs.ChangeKey() = %q, want solana_tier_change:ref_1", got)
	}

	if !commitsTerminalOutcome(h, nmiRow) || !commitsTerminalOutcome(h, stripeRow) || commitsTerminalOutcome(h, solanaRow) {
		t.Fatal("expected terminal commit ownership for NMI and Stripe only, not Solana")
	}
	if backoffFor(h, solanaRow) != 5*time.Second || backoffFor(h, nmiRow) != 30*time.Second {
		t.Fatalf("unexpected per-rail backoffs: solana=%v nmi=%v", backoffFor(h, solanaRow), backoffFor(h, nmiRow))
	}
	if !h.SupportsResolve(nmiRow) || !h.SupportsResolve(stripeRow) || h.SupportsResolve(solanaRow) {
		t.Fatal("expected SupportsResolve true for NMI & Stripe, false for Solana")
	}
	if h.SupportsUnsentResolve(nmiRow) || !h.SupportsUnsentResolve(stripeRow) || h.SupportsUnsentResolve(solanaRow) {
		t.Fatal("expected SupportsUnsentResolve true for Stripe only")
	}

	// Cancelable guard: Solana tier_change waits on never_landed; NMI & Stripe stay cancelable when unsent.
	if !Cancelable(nmiRow) || !Cancelable(stripeRow) {
		t.Fatal("pending unsent NMI and Stripe tier_change must be cancelable")
	}
	if Cancelable(solanaRow) {
		t.Fatal("pending Solana tier_change without never_landed must not be cancelable")
	}
	neverLanded, _ := json.Marshal(map[string]any{solanasubs.ChangeNeverLanded: "2026-06-01T12:00:00Z"})
	solanaExpired := solanaRow
	solanaExpired.ResultEvidence = neverLanded
	if !Cancelable(solanaExpired) {
		t.Fatal("pending Solana tier_change with never_landed must be cancelable")
	}

	// hasSubmissionEvidence unwraps proration only for NMI tier_change.
	prorationEv, _ := json.Marshal(map[string]any{"proration": map[string]any{"submitted_at": "2026-06-01T12:00:00Z"}})
	nmiSub := nmiRow
	nmiSub.ResultEvidence = prorationEv
	if submitted, err := hasSubmissionEvidence(nmiSub); err != nil || !submitted {
		t.Fatalf("hasSubmissionEvidence(nmi proration) = (%v, %v), want (true, nil)", submitted, err)
	}
	stripeSub := stripeRow
	stripeSub.ResultEvidence = prorationEv
	if submitted, err := hasSubmissionEvidence(stripeSub); err != nil || submitted {
		t.Fatalf("hasSubmissionEvidence(stripe proration) = (%v, %v), want (false, nil)", submitted, err)
	}
}
