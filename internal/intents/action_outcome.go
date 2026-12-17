package intents

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// ActionOutcomeKind classifies the terminal or in-progress outcome represented
// by an action's stored result_evidence and custody records.
type ActionOutcomeKind string

const (
	ActionOutcomePending     ActionOutcomeKind = "pending"
	ActionOutcomePaid        ActionOutcomeKind = "paid"
	ActionOutcomeDeclined    ActionOutcomeKind = "declined"
	ActionOutcomeNotExecuted ActionOutcomeKind = "not_executed"
	ActionOutcomeRefused     ActionOutcomeKind = "refused"
	ActionOutcomeReleased    ActionOutcomeKind = "released"
)

// OperatorResolutionEvidence is the typed operator resolution block embedded in
// result_evidence when an operator resolves an unsettled action.
type OperatorResolutionEvidence struct {
	Actor       string `json:"actor"`
	Reason      string `json:"reason"`
	NotExecuted bool   `json:"not_executed"`
}

// ActionOutcome is the typed, wire-compatible representation of an action's
// stored result_evidence JSONB and validated custody artifacts.
type ActionOutcome struct {
	Kind ActionOutcomeKind

	// Validated custody records bound to the action.
	HasReceipt      bool
	Receipt         CollectedReceipt
	HasNonexecution bool
	Nonexecution    CollectionNonexecutionProof

	// Raw field presence for submission fence checks.
	HasSubmittedAt bool
	RawFields      map[string]json.RawMessage

	// Typed projection fields from result_evidence JSONB.
	SubmittedAt            string                     `json:"submitted_at"`
	InitialSubmitted       bool                       `json:"initial_submitted"`
	SaleSubmitted          bool                       `json:"sale_submitted"`
	TransactionID          string                     `json:"transaction_id"`
	PaymentID              uuid.UUID                  `json:"payment_id"`
	SubscriptionID         uuid.UUID                  `json:"subscription_id"`
	ProviderSubscriptionID string                     `json:"provider_subscription_id"`
	Status                 string                     `json:"status"`
	DelayedStart           string                     `json:"delayed_start"`
	Declined               bool                       `json:"declined"`
	NotExecuted            bool                       `json:"not_executed"`
	NotExecutedCode        string                     `json:"not_executed_code"`
	RequestRefused         bool                       `json:"request_refused"`
	ReleasedUnconfirmed    bool                       `json:"released_unconfirmed"`
	ResponseCode           int                        `json:"response_code"`
	LocalizationID         string                     `json:"localization_id"`
	StripePaymentIntentID  string                     `json:"stripe_payment_intent_id"`
	FailureCode            string                     `json:"failure_code"`
	AnswerBooked           bool                       `json:"answer_booked"`
	AnswerChecked          string                     `json:"answer_checked"`
	OperatorResolution     OperatorResolutionEvidence `json:"operator_resolution"`
}

// HasAnyRefusal reports whether any refusal or nonexecution projection flag is set.
func (o ActionOutcome) HasAnyRefusal() bool {
	return o.Declined || o.NotExecuted || o.RequestRefused || o.ReleasedUnconfirmed
}

// ParseActionOutcome decodes in.ResultEvidence once into a typed ActionOutcome,
// validates its bound receipt (and collection nonexecution proof when
// applicable), and rejects mutually contradictory outcome states.
func ParseActionOutcome(in gen.BillingAction) (ActionOutcome, error) {
	var out ActionOutcome
	if len(in.ResultEvidence) > 0 {
		if err := json.Unmarshal(in.ResultEvidence, &out); err != nil {
			return ActionOutcome{}, err
		}
		if err := json.Unmarshal(in.ResultEvidence, &out.RawFields); err != nil {
			return ActionOutcome{}, err
		}
		_, out.HasSubmittedAt = out.RawFields["submitted_at"]
	}

	receipt, paid, err := LoadCollectedReceipt(in)
	if err != nil {
		return ActionOutcome{}, fmt.Errorf("invalid retained collection receipt: %w", err)
	}
	out.HasReceipt = paid
	out.Receipt = receipt

	if in.IntentType == TypeInvoiceCollection || in.IntentType == subscriptions.TypeSubscriptionCollection {
		proof, hasProof, err := LoadCollectionNonexecution(in)
		if err != nil {
			return ActionOutcome{}, err
		}
		out.HasNonexecution = hasProof
		out.Nonexecution = proof
		if out.HasReceipt && out.HasNonexecution {
			return ActionOutcome{}, errors.New("qualified payment contradicts qualified nonexecution")
		}
	}

	out.Kind = classifyActionOutcome(out)
	return out, nil
}

func classifyActionOutcome(o ActionOutcome) ActionOutcomeKind {
	switch {
	case o.HasReceipt:
		return ActionOutcomePaid
	case o.Declined:
		return ActionOutcomeDeclined
	case o.NotExecuted || o.HasNonexecution:
		return ActionOutcomeNotExecuted
	case o.RequestRefused:
		return ActionOutcomeRefused
	case o.ReleasedUnconfirmed:
		return ActionOutcomeReleased
	default:
		return ActionOutcomePending
	}
}

// ValidateCollectionCompletion checks that a proposed terminal collection
// Outcome agrees with the action's typed custody records and submission fence.
func ValidateCollectionCompletion(current gen.BillingAction, parsed ActionOutcome, outcome Outcome, operatorNotExecuted bool) error {
	if outcome.Class == OutcomeSucceeded {
		if !parsed.HasReceipt {
			return errors.New("collection cannot succeed without qualified receipt custody")
		}
		return nil
	}
	if parsed.HasReceipt {
		return errors.New("qualified collected payment cannot become nonexecution or refusal")
	}

	if (current.IntentType == TypeInvoiceCollection || current.IntentType == subscriptions.TypeSubscriptionCollection) && outcome.Evidence["not_executed"] == true {
		if parsed.HasSubmittedAt && !parsed.HasNonexecution && !operatorNotExecuted {
			return errCollectionNonexecutionUnproven
		}
		if parsed.HasNonexecution {
			code, reason := parsed.Nonexecution.Refusal()
			if outcome.Evidence["not_executed_code"] != code || outcome.Reason != reason {
				return errors.New("collection nonexecution contradicts sealed proof")
			}
		}
	}

	switch current.IntentType {
	case subscriptions.TypeManualRebill, subscriptions.TypeSubscriptionCollection:
		return validateRecurringDeclineOutcome(current, parsed, outcome, operatorNotExecuted)
	case TypeInvoiceCollection:
		return validateStripeDeclineIfPresent(current, outcome)
	default:
		return nil
	}
}

func validateRecurringDeclineOutcome(current gen.BillingAction, parsed ActionOutcome, outcome Outcome, operatorNotExecuted bool) error {
	refusal, found, err := loadRebillDecline(current)
	if err != nil {
		return err
	}
	stripeRefusal, stripeFound, err := LoadStripeRecurringDecline(current)
	if err != nil {
		return err
	}
	switch {
	case stripeFound:
		if outcome.Evidence["declined"] != true || outcome.Evidence["failure_code"] != stripeRefusal.Code || outcome.Evidence["stripe_payment_intent_id"] != stripeRefusal.PaymentIntentID {
			return errors.New("Stripe terminal result contradicts canceled payment custody")
		}
	case found:
		if outcome.Evidence["declined"] != true || outcome.Evidence["response_code"] != refusal.ResponseCode {
			return errors.New("rebill terminal result contradicts retained refusal")
		}
	case (parsed.SubmittedAt != "" && !parsed.HasNonexecution && !operatorNotExecuted) || outcome.Evidence["not_executed"] != true:
		return errors.New("submitted rebill cannot be released without a definitive refusal")
	}
	return nil
}

func validateStripeDeclineIfPresent(current gen.BillingAction, outcome Outcome) error {
	stripeRefusal, stripeFound, err := LoadStripeRecurringDecline(current)
	if err != nil {
		return err
	}
	if stripeFound {
		if outcome.Evidence["declined"] != true || outcome.Evidence["failure_code"] != stripeRefusal.Code || outcome.Evidence["stripe_payment_intent_id"] != stripeRefusal.PaymentIntentID {
			return errors.New("Stripe terminal result contradicts canceled payment custody")
		}
	}
	return nil
}
