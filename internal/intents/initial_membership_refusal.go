package intents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
)

const qualifiedInitialRefusalKey = "qualified_initial_refusal"

type InitialMembershipRefusal struct{ data initialMembershipRefusal }
type initialMembershipRefusal struct {
	Binding               receiptBinding `json:"binding"`
	Kind                  string         `json:"kind"`
	ResponseCode          int            `json:"response_code"`
	LocalizationID        string         `json:"localization_id"`
	StripePaymentIntentID string         `json:"stripe_payment_intent_id,omitempty"`
	StripeFailureCode     string         `json:"stripe_failure_code,omitempty"`
	StripeDeclineCode     string         `json:"stripe_decline_code,omitempty"`
	// The decline's advice: Stripe's advice_code and the network's advice
	// and response codes.
	AdviceCode         string `json:"advice_code,omitempty"`
	NetworkAdviceCode  string `json:"network_advice_code,omitempty"`
	NetworkDeclineCode string `json:"network_decline_code,omitempty"`
	// The gateway's answer, kept for the attempt ledger.
	TransactionID string `json:"transaction_id,omitempty"`
	AVS           string `json:"avs,omitempty"`
	CVV           string `json:"cvv,omitempty"`
	Text          string `json:"text,omitempty"`
}

func (r InitialMembershipRefusal) Validate(in gen.BillingAction) error {
	if _, err := subscriptions.DecodeInitialMembershipPayload(in); err != nil {
		return err
	}
	binding, err := collectionBinding(in)
	if err != nil || binding != r.data.Binding {
		return errors.New("initial refusal belongs to another accepted operation")
	}
	var evidence map[string]json.RawMessage
	if len(in.ResultEvidence) > 0 && json.Unmarshal(in.ResultEvidence, &evidence) != nil {
		return errors.New("invalid initial refusal custody")
	}
	if _, ok := evidence[qualifiedReceiptKey]; ok {
		return errors.New("initial refusal contradicts retained money")
	}
	if _, ok := evidence[qualifiedEnrollmentKey]; ok {
		return errors.New("initial refusal contradicts retained schedule")
	}
	switch r.data.Kind {
	case "stripe_canceled":
		if in.Rail != "stripe" || string(evidence["initial_submitted"]) != "true" || r.data.StripePaymentIntentID == "" || r.data.StripeFailureCode != "canceled" || r.data.ResponseCode != 0 {
			return errors.New("Stripe initial refusal lacks canceled payment proof")
		}
	case "provider_declined":
		if in.Rail != "nmi" {
			return errors.New("native refusal belongs to another rail")
		}
		if string(evidence["initial_submitted"]) != "true" || r.data.ResponseCode < 200 || r.data.ResponseCode >= 300 {
			return errors.New("initial decline has no exact submitted provider refusal")
		}
	case "not_dispatched":
		if string(evidence["initial_submitted"]) != "true" || r.data.ResponseCode != 0 || r.data.LocalizationID != "" {
			return errors.New("initial nonexecution has no fresh submitted fence")
		}
	case "stripe_unconfirmed":
		if in.Rail != "stripe" || string(evidence["initial_submitted"]) != "true" || r.data.StripePaymentIntentID != "" || r.data.StripeFailureCode != "" || r.data.ResponseCode != 0 || r.data.LocalizationID != "" {
			return errors.New("Stripe unconfirmed initial release contradicts submission or payment custody")
		}
		if _, hasPI := evidence["stripe_payment_intent_id"]; hasPI {
			return errors.New("Stripe unconfirmed initial release contradicts retained payment")
		}
	case "not_submitted":
		if _, present := evidence["initial_submitted"]; present || r.data.ResponseCode != 0 || r.data.LocalizationID != "" {
			return errors.New("initial unsent closure contradicts submission")
		}
	default:
		return errors.New("unsupported initial refusal custody")
	}
	return nil
}

func (r InitialMembershipRefusal) Outcome() Outcome {
	if r.data.Kind == "not_dispatched" {
		return TerminalWithEvidence("initial payment was refused before provider dispatch", map[string]any{"not_executed": true})
	}
	if r.data.Kind == "stripe_unconfirmed" {
		return TerminalWithEvidence("operator attested release after Stripe idempotency window elapsed and Stripe shows no PaymentIntent", map[string]any{"not_executed": true, "released_unconfirmed": true})
	}
	if r.data.Kind == "stripe_canceled" {
		code := r.data.StripeDeclineCode
		if code == "" {
			code = r.data.StripeFailureCode
		}
		return TerminalWithEvidence("Stripe enrollment declined", map[string]any{"declined": true, "failure_code": code, "stripe_payment_intent_id": r.data.StripePaymentIntentID})
	}
	if r.data.Kind == "provider_declined" {
		return TerminalWithEvidence("native enrollment declined", map[string]any{"declined": true, "response_code": r.data.ResponseCode, "localization_id": r.data.LocalizationID})
	}
	return TerminalWithEvidence("native enrollment was never submitted", map[string]any{"not_executed": true})
}

// Declined is the PSP's answer when the refusal is a decline it made.
func (r InitialMembershipRefusal) Declined() (answer decline.Evidence, transactionID string, ok bool) {
	switch r.data.Kind {
	case "provider_declined":
		return decline.Evidence{Code: strconv.Itoa(r.data.ResponseCode), AVS: r.data.AVS, CVV: r.data.CVV, Text: r.data.Text}, r.data.TransactionID, true
	case "stripe_canceled":
		code := r.data.StripeDeclineCode
		if code == "" {
			code = r.data.StripeFailureCode
		}
		return decline.Evidence{Code: code, Advice: r.data.AdviceCode, NetworkAdvice: r.data.NetworkAdviceCode, IssuerCode: r.data.NetworkDeclineCode}, r.data.StripePaymentIntentID, true
	}
	return decline.Evidence{}, "", false
}

func LoadInitialMembershipRefusal(in gen.BillingAction) (InitialMembershipRefusal, bool, error) {
	var evidence map[string]json.RawMessage
	if len(in.ResultEvidence) == 0 {
		return InitialMembershipRefusal{}, false, nil
	}
	if err := json.Unmarshal(in.ResultEvidence, &evidence); err != nil {
		return InitialMembershipRefusal{}, false, err
	}
	raw, found := evidence[qualifiedInitialRefusalKey]
	if !found {
		return InitialMembershipRefusal{}, false, nil
	}
	var out InitialMembershipRefusal
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out.data); err != nil {
		return out, true, err
	}
	return out, true, out.Validate(in)
}

// RetainInitialMembershipDecline is called only with the account-bound native
// submission's structured rejection. Generic progress cannot create this key.
// response=3 errors are not promoted to proof of no provider-side effects.
func (s *Store) RetainInitialMembershipDecline(ctx context.Context, in gen.BillingAction, railReg *rails.Registry, rejection *rails.CardRefusal) error {
	if rejection == nil {
		return errors.New("initial decline requires a provider rejection")
	}
	terms, err := decodeCollectedTerms(in)
	if err != nil {
		return err
	}
	target, err := intentPSPTarget(in)
	if err != nil {
		return err
	}
	checkout, ok := rails.As[rails.CardCheckoutAdapter](railReg, target.Rail)
	if !ok {
		return errors.New("card checkout adapter is not configured")
	}
	parsed, err := checkout.ValidateNativeDecline(rejection, terms.AmountMinor, terms.Currency)
	if err != nil || parsed == nil {
		return errors.New("initial rejection is not a qualified provider decline")
	}
	code := parsed.ResponseCode
	expected, err := collectionBinding(in)
	if err != nil {
		return err
	}
	current, err := s.Get(ctx, in.ID)
	if err != nil {
		return err
	}
	binding, err := collectionBinding(current)
	if err != nil {
		return err
	}
	if binding != expected {
		return errors.New("initial decline envelope differs from canonical accepted operation")
	}
	fact := InitialMembershipRefusal{initialMembershipRefusal{Binding: binding, Kind: "provider_declined", ResponseCode: code, LocalizationID: parsed.Code,
		TransactionID: parsed.TransactionID, AVS: parsed.AVS, CVV: parsed.CVV, Text: parsed.ResponseText}}
	if err := fact.Validate(current); err != nil {
		return err
	}
	_, err = s.retainQualifiedEvidence(ctx, current, qualifiedInitialRefusalKey, fact.data)
	return err
}

// RetainUnsubmittedInitialMembership runs under the canonical completion lock;
// SQL also checks the fence and claim token so a concurrent submission or a
// lapsed claim cannot turn into absence.
func (s *Store) RetainUnsubmittedInitialMembership(ctx context.Context, in gen.BillingAction) error {
	binding, err := collectionBinding(in)
	if err != nil {
		return err
	}
	token, err := ClaimTokenForRow(ctx, in)
	if err != nil {
		return err
	}
	fact := InitialMembershipRefusal{initialMembershipRefusal{Binding: binding, Kind: "not_submitted"}}
	if err := fact.Validate(in); err != nil {
		return err
	}
	_, err = s.retainClaimedEvidence(ctx, in, qualifiedInitialRefusalKey, fact.data, &token)
	return err
}

// RetainInitialStripeDecline reads the canceled exact accepted PI before sealing
// terminal refusal. A recoverable PI with a client secret cannot release the
// enrollment duplicate fence until Stripe confirms it can no longer be paid.
func (s *Store) RetainInitialStripeDecline(ctx context.Context, in gen.BillingAction, railReg *rails.Registry, reference string) error {
	if in.IntentType != subscriptions.TypeInitialMembership {
		return errors.New("not initial Stripe enrollment")
	}
	params, err := StripeEngineParams(in)
	if err != nil {
		return err
	}
	target, err := intentPSPTarget(in)
	if err != nil {
		return err
	}
	engine, ok := rails.As[rails.CardEngineAdapter](railReg, target.Rail)
	if !ok {
		return errors.New("Stripe engine adapter unavailable")
	}
	result, found, err := engine.ReadEnginePayment(ctx, target, params, reference)
	if err != nil {
		return err
	}
	if !found || result.State != rails.EnginePaymentDeclined || result.FailureCode != "canceled" {
		return errors.New("Stripe decline is still executable")
	}
	if result.DeclineCode == "" {
		result = s.retainedDecline(ctx, in, result)
	}
	binding, err := collectionBinding(in)
	if err != nil {
		return err
	}
	current, err := s.Get(ctx, in.ID)
	if err != nil {
		return err
	}
	fact := InitialMembershipRefusal{data: initialMembershipRefusal{Binding: binding, Kind: "stripe_canceled", StripePaymentIntentID: result.PaymentIntentID, StripeFailureCode: result.FailureCode, StripeDeclineCode: result.DeclineCode,
		AdviceCode: result.AdviceCode, NetworkAdviceCode: result.NetworkAdviceCode, NetworkDeclineCode: result.NetworkDeclineCode}}
	if err := fact.Validate(current); err != nil {
		return err
	}
	_, err = s.retainQualifiedEvidence(ctx, current, qualifiedInitialRefusalKey, fact.data)
	return err
}

// RetainInitialStripeUnconfirmed releases a submitted Stripe initial membership
// or engine upgrade after Stripe's 24h idempotency window has elapsed and a
// fresh readback confirms Stripe holds no PaymentIntent for the operation.
func (s *Store) RetainInitialStripeUnconfirmed(ctx context.Context, in gen.BillingAction, railReg *rails.Registry, now time.Time) error {
	if in.IntentType != subscriptions.TypeInitialMembership || in.Rail != "stripe" {
		return RejectResolution("not a Stripe initial enrollment")
	}
	if OperatorResolutionRecord(ctx)["not_executed"] != true {
		return RejectResolution("operator attestation is required to release an unconfirmed Stripe enrollment")
	}
	current, err := s.Get(ctx, in.ID)
	if err != nil {
		return err
	}
	if _, paid, err := LoadCollectedReceipt(current); err != nil {
		return RejectResolution("cannot read retained enrollment receipt: %v", err)
	} else if paid {
		return RejectResolution("paid enrollment cannot be released")
	}
	if EvidenceString(current, "stripe_payment_intent_id") != "" {
		return RejectResolution("enrollment already has a Stripe payment; wait for readback or resolve with its receipt")
	}
	if history, err := LoadSubmissionHistory(current); err == nil && history.StripeReplaySafe(now) {
		return RejectResolution("Stripe idempotency retention window has not elapsed; automatic resend resolves it")
	}
	params, err := StripeEngineParams(current)
	if err != nil {
		return err
	}
	target, err := intentPSPTarget(current)
	if err != nil {
		return err
	}
	engine, ok := rails.As[rails.CardEngineAdapter](railReg, target.Rail)
	if !ok {
		return errors.New("Stripe engine adapter unavailable")
	}
	result, found, err := engine.ReadEnginePayment(ctx, target, params, "")
	if err != nil {
		return RejectResolution("Stripe payment lookup is unavailable: %v", err)
	}
	if found {
		return RejectResolution("Stripe holds PaymentIntent %s for this enrollment; resolve with its receipt or wait for verification", result.PaymentIntentID)
	}
	binding, err := collectionBinding(current)
	if err != nil {
		return err
	}
	token, err := ClaimTokenForRow(ctx, in)
	if err != nil {
		return err
	}
	fact := InitialMembershipRefusal{data: initialMembershipRefusal{Binding: binding, Kind: "stripe_unconfirmed"}}
	if err := fact.Validate(current); err != nil {
		return err
	}
	_, err = s.retainClaimedEvidence(ctx, current, qualifiedInitialRefusalKey, fact.data, &token)
	return err
}

// InitialMembershipNonexecutionProof exists only in the unique fresh sender's
// stack. Reloading an operation never recreates authority to declare nonexecution.
type InitialMembershipNonexecutionProof struct {
	binding receiptBinding
	claim   int32
}

func (s *Store) BeginInitialMembershipPayment(ctx context.Context, in gen.BillingAction, now time.Time) (InitialMembershipNonexecutionProof, bool, error) {
	if in.IntentType != subscriptions.TypeInitialMembership {
		return InitialMembershipNonexecutionProof{}, false, errors.New("not an initial membership")
	}
	binding, err := collectionBinding(in)
	if err != nil {
		return InitialMembershipNonexecutionProof{}, false, err
	}
	status, token, err := claimForRow(ctx, in)
	if err != nil {
		return InitialMembershipNonexecutionProof{}, false, err
	}
	if _, err := s.recordProgressIfAbsentWithClaim(ctx, in.ID, status, token, "submitted_at", now.UTC().Format(time.RFC3339Nano)); err != nil {
		return InitialMembershipNonexecutionProof{}, false, err
	}
	first, err := s.recordProgressIfAbsentWithClaim(ctx, in.ID, status, token, "initial_submitted", true)
	if err != nil || !first {
		return InitialMembershipNonexecutionProof{}, first, err
	}
	return InitialMembershipNonexecutionProof{binding: binding, claim: token}, true, nil
}
func (s *Store) RetainInitialMembershipNonexecution(ctx context.Context, in gen.BillingAction, proof InitialMembershipNonexecutionProof) error {
	binding, err := collectionBinding(in)
	if err != nil {
		return err
	}
	if proof.binding != binding {
		return errors.New("initial nonexecution requires the unique fresh sender")
	}
	token, err := ClaimTokenForRow(ctx, in)
	if err != nil {
		return err
	}
	if proof.claim != 0 && proof.claim != token {
		return ErrClaimLost
	}
	current, err := s.Get(ctx, in.ID)
	if err != nil {
		return err
	}
	fact := InitialMembershipRefusal{data: initialMembershipRefusal{Binding: binding, Kind: "not_dispatched"}}
	if err := fact.Validate(current); err != nil {
		return err
	}
	_, err = s.retainClaimedEvidence(ctx, in, qualifiedInitialRefusalKey, fact.data, &token)
	return err
}
