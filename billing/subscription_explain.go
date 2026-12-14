package billing

import "time"

// CausalExplanationNode is one node in a causal proof tree explaining how a
// derived value was computed from its parent inputs and intermediate nodes.
type CausalExplanationNode struct {
	Node      string                  `json:"node"`
	Kind      string                  `json:"kind"`
	Summary   string                  `json:"summary"`
	EvalCount int                     `json:"eval_count"`
	Parents   []CausalExplanationNode `json:"parents,omitempty"`
}

// SubscriptionExplanationDesiredIntent is one level-triggered outbound command
// derived from a subscription's current causal state.
type SubscriptionExplanationDesiredIntent struct {
	Kind           string     `json:"kind"`
	IdempotencyKey string     `json:"idempotency_key"`
	DueAt          *time.Time `json:"due_at,omitempty"`
	Reason         string     `json:"reason,omitempty"`
}

// SubscriptionExplanation is a read-only causal derivation report comparing a
// subscription's stored state against the state derived from primary facts,
// alongside its causal proof tree and desired outbound intents.
type SubscriptionExplanation struct {
	SubscriptionID SubscriptionID                         `json:"subscription_id"`
	EvaluatedAt    time.Time                              `json:"evaluated_at"`
	StoredStatus   SubscriptionStatus                     `json:"stored_status"`
	DerivedStatus  SubscriptionStatus                     `json:"derived_status"`
	DunningState   *DunningState                          `json:"dunning_state,omitempty"`
	UnverifiedRisk bool                                   `json:"unverified_risk"`
	InSync         bool                                   `json:"in_sync"`
	InvariantError string                                 `json:"invariant_error,omitempty"`
	DesiredIntents []SubscriptionExplanationDesiredIntent `json:"desired_intents"`
	Explanation    CausalExplanationNode                  `json:"explanation"`
	FormattedTree  string                                 `json:"formatted_tree"`
}
