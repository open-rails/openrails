package intents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/open-rails/openrails/internal/modules/subscriptions"

	"github.com/open-rails/openrails/internal/db/gen"
)

var errCollectionNonexecutionUnproven = errors.New("fenced collection has no qualified nonexecution proof")

// CompleteInvoiceCollection is called at the end of the domain transaction,
// after its customer/invoice/attempt locks. It is deliberately collection-specific:
// a successful state requires retained, validated provider receipt custody.
func (s *Store) CompleteInvoiceCollection(ctx context.Context, in gen.BillingAction, outcome Outcome, now time.Time) error {
	if in.IntentType != TypeInvoiceCollection {
		return errors.New("invoice collection completion received another operation kind")
	}
	return s.completeCollectedPayment(ctx, in, outcome, now)
}

func (s *Store) CompleteManualRebill(ctx context.Context, in gen.BillingAction, outcome Outcome, now time.Time) error {
	if in.IntentType != subscriptions.TypeManualRebill {
		return errors.New("rebill completion received another operation kind")
	}
	return s.completeCollectedPayment(ctx, in, outcome, now)
}

func (s *Store) CompleteSubscriptionCollection(ctx context.Context, in gen.BillingAction, outcome Outcome, now time.Time) error {
	if in.IntentType != subscriptions.TypeSubscriptionCollection {
		return errors.New("subscription completion received another operation kind")
	}
	return s.completeCollectedPayment(ctx, in, outcome, now)
}

func (s *Store) completeCollectedPayment(ctx context.Context, in gen.BillingAction, outcome Outcome, now time.Time) error {
	if s == nil || s.db == nil || s.db.Pool() != nil {
		return errors.New("collection completion requires a transaction-bound database")
	}
	binding, err := collectionBinding(in)
	if err != nil {
		return err
	}
	if outcome.Class != OutcomeSucceeded && outcome.Class != OutcomeTerminal {
		return errors.New("collection completion requires a terminal outcome")
	}
	if err := refuseCustodyKeys(outcome.Evidence); err != nil {
		return err
	}
	current, err := s.db.Gen(ctx).LockActionForCollectionCompletion(ctx, gen.LockActionForCollectionCompletionParams{ID: in.ID, MerchantID: in.MerchantID})
	if err != nil {
		return err
	}
	accepted, err := collectionBinding(current)
	if err != nil {
		return err
	}
	if binding != accepted {
		return errors.New("collection completion no longer names the accepted operation")
	}
	parsed, err := ParseActionOutcome(current)
	if err != nil {
		return err
	}
	operatorNotExecuted := current.IntentType == subscriptions.TypeSubscriptionCollection && current.Rail == "nmi" && OperatorResolutionRecord(ctx)["not_executed"] == true
	if err := ValidateCollectionCompletion(current, parsed, outcome, operatorNotExecuted); err != nil {
		return err
	}

	status, reason, evidence := buildCollectionEvidence(ctx, current, parsed, outcome)
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	if current.Status == StatusSucceeded || current.Status == StatusFailedTerminal {
		if current.Status != status {
			return errors.New("collection terminal result contradicts accepted completion")
		}
		if err := compareTerminalReplayEvidence(evidence, parsed.RawFields); err != nil {
			return err
		}
		return nil
	}
	if current.Status != StatusInFlight && current.Status != StatusUnknownNeedsVerify {
		return errors.New("collection operation is not completing an active attempt")
	}
	token, err := ClaimTokenForRow(ctx, in)
	if err != nil {
		return err
	}
	if current.ClaimToken != token {
		return ErrClaimLost
	}
	result, err := s.db.Gen(ctx).CompleteActionCollection(ctx, gen.CompleteActionCollectionParams{ID: in.ID, MerchantID: in.MerchantID, ClaimToken: token, Status: status, Evidence: raw, Reason: reason, Now: now})
	if err != nil {
		return err
	}
	if result != 1 {
		return fmt.Errorf("collection terminal write did not update its accepted operation: %w", ErrClaimLost)
	}
	return nil
}

func buildCollectionEvidence(ctx context.Context, current gen.BillingAction, parsed ActionOutcome, outcome Outcome) (status, reason string, evidence map[string]any) {
	status = StatusFailedTerminal
	reason = outcome.Reason
	evidence = map[string]any{}
	if outcome.Class == OutcomeSucceeded {
		status = StatusSucceeded
		reason = ""
		evidence["transaction_id"] = parsed.Receipt.TransactionID()
		evidence["rail"] = current.Rail
		evidence["verified_existing"] = true
		evidence[qualifiedReceiptKey] = parsed.Receipt.data
	} else {
		for key, value := range outcome.Evidence {
			evidence[key] = value
		}
	}
	for _, key := range preservedCollectionEvidenceKeys(current.IntentType) {
		if value, ok := parsed.RawFields[key]; ok {
			evidence[key] = value
		}
	}
	// Operator attribution is prepared by the runner before invoking the handler.
	// A verifier finishing an earlier operator attempt retains that attribution.
	if record, ok := parsed.RawFields["operator_resolution"]; ok {
		evidence["operator_resolution"] = record
	}
	if record, ok := ctx.Value(operatorResolutionContextKey{}).(map[string]any); ok {
		evidence["operator_resolution"] = record
	}
	return status, reason, evidence
}

func preservedCollectionEvidenceKeys(intentType string) []string {
	switch intentType {
	case subscriptions.TypeManualRebill:
		return []string{rebillPreparationKey, rebillDeclineKey, stripeRecurringDeclineKey}
	case subscriptions.TypeSubscriptionCollection:
		return []string{
			rebillPreparationKey, rebillDeclineKey, stripeRecurringDeclineKey,
			"submitted_at", SubmittedDBAtKey, "cancel_revoked_access_at",
			"authorization_retry_at", "authorization_deferred_at", resentKey(1),
			qualifiedCollectionNonexecutionKey, collectionCandidateKey,
		}
	case TypeInvoiceCollection:
		return []string{
			"submitted_at", SubmittedDBAtKey, stripeRecurringDeclineKey, resentKey(1),
			qualifiedCollectionNonexecutionKey, collectionCandidateKey,
		}
	default:
		return nil
	}
}

// compareTerminalReplayEvidence compares the immutable result projection on
// terminal replay. Attribution stays as committed even when a caller supplies
// a later observer context.
func compareTerminalReplayEvidence(evidence map[string]any, existing map[string]json.RawMessage) error {
	expectedMap := make(map[string]any, len(evidence))
	for k, v := range evidence {
		if k != "operator_resolution" {
			expectedMap[k] = v
		}
	}
	actualMap := make(map[string]json.RawMessage, len(existing))
	for k, v := range existing {
		if k != "operator_resolution" {
			actualMap[k] = v
		}
	}
	expected, err := canonicalJSON(expectedMap)
	if err != nil {
		return err
	}
	actual, err := canonicalJSON(actualMap)
	if err != nil {
		return err
	}
	if !bytes.Equal(expected, actual) {
		return errors.New("collection terminal evidence contradicts accepted completion")
	}
	return nil
}

func canonicalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var normalized any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&normalized); err != nil {
		return nil, err
	}
	return json.Marshal(normalized)
}
