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
	receipt, found, err := LoadCollectedReceipt(current)
	if err != nil {
		return fmt.Errorf("invalid retained collection receipt: %w", err)
	}
	var nonexecution CollectionNonexecutionProof
	var hasNonexecution bool
	if current.IntentType == TypeInvoiceCollection || current.IntentType == subscriptions.TypeSubscriptionCollection {
		nonexecution, hasNonexecution, err = LoadCollectionNonexecution(current)
		if err != nil {
			return err
		}
		if found && hasNonexecution {
			return errors.New("qualified payment contradicts qualified nonexecution")
		}
	}
	operatorNotExecuted := current.IntentType == subscriptions.TypeSubscriptionCollection && current.Rail == "nmi" && OperatorResolutionRecord(ctx)["not_executed"] == true
	status := StatusFailedTerminal
	evidence := map[string]any{}
	reason := outcome.Reason
	if outcome.Class == OutcomeSucceeded {
		if !found {
			return errors.New("collection cannot succeed without qualified receipt custody")
		}
		status = StatusSucceeded
		reason = ""
		evidence["transaction_id"] = receipt.TransactionID()
		evidence["rail"] = current.Rail
		evidence["verified_existing"] = true
		if invoice := receipt.ExternalInvoiceID(); invoice != "" {
			evidence["external_invoice_id"] = invoice
		}
		evidence[qualifiedReceiptKey] = receipt.data
	} else {
		if found {
			return errors.New("qualified collected payment cannot become nonexecution or refusal")
		}
		if (current.IntentType == TypeInvoiceCollection || current.IntentType == subscriptions.TypeSubscriptionCollection) && outcome.Evidence["not_executed"] == true {
			var canonical map[string]json.RawMessage
			if len(current.ResultEvidence) > 0 {
				if err := json.Unmarshal(current.ResultEvidence, &canonical); err != nil {
					return err
				}
			}
			_, fenced := canonical["submitted_at"]
			if fenced && !hasNonexecution && !operatorNotExecuted {
				return errCollectionNonexecutionUnproven
			}
			if hasNonexecution {
				code, reason := nonexecution.Refusal()
				if outcome.Evidence["not_executed_code"] != code || outcome.Reason != reason {
					return errors.New("collection nonexecution contradicts sealed proof")
				}
			}
		}
		for key, value := range outcome.Evidence {
			evidence[key] = value
		}
	}
	// Operator attribution is prepared by the runner before invoking the handler.
	// A verifier finishing an earlier operator attempt retains that attribution.
	var existing map[string]json.RawMessage
	if len(current.ResultEvidence) > 0 {
		if err := json.Unmarshal(current.ResultEvidence, &existing); err != nil {
			return err
		}
	}
	if current.IntentType == subscriptions.TypeManualRebill || current.IntentType == subscriptions.TypeSubscriptionCollection {
		for _, key := range []string{rebillPreparationKey, rebillDeclineKey, stripeRecurringDeclineKey} {
			if value, ok := existing[key]; ok {
				evidence[key] = value
			}
		}
		if outcome.Class == OutcomeTerminal {
			refusal, found, err := loadRebillDecline(current)
			if err != nil {
				return err
			}
			stripeRefusal, stripeFound, err := LoadStripeRecurringDecline(current)
			if err != nil {
				return err
			}
			if stripeFound {
				if outcome.Evidence["declined"] != true || outcome.Evidence["failure_code"] != stripeRefusal.Code || outcome.Evidence["stripe_payment_intent_id"] != stripeRefusal.PaymentIntentID {
					return errors.New("Stripe terminal result contradicts canceled payment custody")
				}
			} else if found {
				if outcome.Evidence["declined"] != true || outcome.Evidence["response_code"] != refusal.ResponseCode {
					return errors.New("rebill terminal result contradicts retained refusal")
				}
			} else if (EvidenceString(current, rebillSubmittedAt) != "" && !hasNonexecution && !operatorNotExecuted) || outcome.Evidence["not_executed"] != true {
				return errors.New("submitted rebill cannot be released without a definitive refusal")
			}
		}
	}
	if current.IntentType == subscriptions.TypeSubscriptionCollection {
		for _, key := range []string{"submitted_at", SubmittedDBAtKey, "cancel_revoked_access_at", qualifiedCollectionNonexecutionKey, collectionCandidateKey} {
			if value, ok := existing[key]; ok {
				evidence[key] = value
			}
		}
	}
	if current.IntentType == TypeInvoiceCollection {
		for _, key := range []string{"submitted_at", SubmittedDBAtKey, stripeRecurringDeclineKey, qualifiedCollectionNonexecutionKey, collectionCandidateKey} {
			if value, ok := existing[key]; ok {
				evidence[key] = value
			}
		}
		if outcome.Class == OutcomeTerminal {
			stripeRefusal, stripeFound, err := LoadStripeRecurringDecline(current)
			if err != nil {
				return err
			}
			if stripeFound {
				if outcome.Evidence["declined"] != true || outcome.Evidence["failure_code"] != stripeRefusal.Code || outcome.Evidence["stripe_payment_intent_id"] != stripeRefusal.PaymentIntentID {
					return errors.New("Stripe terminal result contradicts canceled payment custody")
				}
			}
		}
	}
	if record, ok := existing["operator_resolution"]; ok {
		evidence["operator_resolution"] = record
	}
	if record, ok := ctx.Value(operatorResolutionContextKey{}).(map[string]any); ok {
		evidence["operator_resolution"] = record
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	if current.Status == StatusSucceeded || current.Status == StatusFailedTerminal {
		if current.Status != status {
			return errors.New("collection terminal result contradicts accepted completion")
		}
		// On terminal replay, compare the immutable result projection. Attribution
		// stays as committed even when a caller supplies a later observer context.
		delete(evidence, "operator_resolution")
		delete(existing, "operator_resolution")
		expected, err := json.Marshal(evidence)
		if err != nil {
			return err
		}
		actual, err := json.Marshal(existing)
		if err != nil {
			return err
		}
		var a, b any
		da := json.NewDecoder(bytes.NewReader(expected))
		da.UseNumber()
		if err := da.Decode(&a); err != nil {
			return err
		}
		db := json.NewDecoder(bytes.NewReader(actual))
		db.UseNumber()
		if err := db.Decode(&b); err != nil {
			return err
		}
		expected, _ = json.Marshal(a)
		actual, _ = json.Marshal(b)
		if !bytes.Equal(expected, actual) {
			return errors.New("collection terminal evidence contradicts accepted completion")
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
	if status != StatusSucceeded {
		if _, err := s.db.Gen(ctx).CloseActionCollection(ctx, gen.CloseActionCollectionParams{
			MerchantID: in.MerchantID, ActionID: in.ID, Status: status, Reason: textOrNil(reason), Now: &now,
		}); err != nil {
			return err
		}
	} else {
		// Safety close: if a succeeded collection settled without a payment
		// (e.g., a reversed renewal voided with payment == nil), release any
		// still-processing payment_collections row so the invoice is not wedged.
		if _, err := s.db.Gen(ctx).CloseActionCollection(ctx, gen.CloseActionCollectionParams{
			MerchantID: in.MerchantID, ActionID: in.ID, Status: StatusExpired, Reason: textOrNil(reason), Now: &now,
		}); err != nil {
			return err
		}
	}
	return nil
}
