package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// PendingActionBlocker is one of the merchant's controls that holds a
// waiting provider operation: the cause it waits on (merchant.readonly as
// writes_readonly, merchant.limited as writes_limited, merchant.rebills,
// merchant.destructive), as its controls stand now.
type PendingActionBlocker string

const (
	// BlockerReadonly: the merchant's writes are readonly; nothing runs.
	BlockerReadonly PendingActionBlocker = "writes_readonly"
	// BlockerLimited: writes are limited, and the operation is the system's,
	// not a person's request.
	BlockerLimited PendingActionBlocker = "writes_limited"
	// BlockerRebillsHeld: rebills are held, and the operation is a charge
	// OpenRails initiates.
	BlockerRebillsHeld PendingActionBlocker = "rebills_held"
	// BlockerDestructiveDisarmed: destructive actions are disarmed, and the
	// operation is destructive (a provider schedule's stop, a card's delete,
	// a refund).
	BlockerDestructiveDisarmed PendingActionBlocker = "destructive_disarmed"
)

// PendingAction is one provider operation OpenRails queued that has not run:
// waiting, held for a read before any send, or running (in flight). Its
// Blockers are the controls that hold it. A person approves a waiting system
// operation (Approvable), which then runs as their request once writes are
// above readonly and names who, when and why (ApprovedBy, ApprovedAt,
// ApprovalReason), or denies one that never reached its provider (Deniable).
type PendingAction struct {
	ProviderIntent
	Category       ForecastCategory       `json:"category"`
	CustomerID     *CustomerID            `json:"customer_id"`
	Amount         *int64                 `json:"amount,string"`
	Currency       *catalog.Currency      `json:"currency"`
	NextAttemptAt  time.Time              `json:"next_attempt_at"`
	ExpiresAt      *time.Time             `json:"expires_at"`
	Blockers       []PendingActionBlocker `json:"blockers"`
	ApprovedBy     *string                `json:"approved_by"`
	ApprovedAt     *time.Time             `json:"approved_at"`
	ApprovalReason *string                `json:"approval_reason"`
	Approvable     bool                   `json:"approvable"`
	Deniable       bool                   `json:"deniable"`
}

// PendingActionFilter narrows the merchant's pending actions: every field
// given must match. Approved true is the approved ones, false the others.
type PendingActionFilter struct {
	Type           string               `json:"type" form:"type"`
	Rail           Rail                 `json:"rail" form:"rail"`
	Origin         ProviderIntentOrigin `json:"origin" form:"origin"`
	OriginReason   string               `json:"origin_reason" form:"origin_reason"`
	Blocker        PendingActionBlocker `json:"blocker" form:"blocker"`
	SubscriptionID SubscriptionID       `json:"subscription_id" form:"subscription_id"`
	Approved       *bool                `json:"approved" form:"approved"`
}

// PendingActionListParams pages the merchant's pending actions, oldest
// first.
type PendingActionListParams struct {
	PageRequest
	PendingActionFilter
}

// PendingActionDecisionParams names the pending actions a person approves or
// denies: 1 to MaxBatchItems IDs, or every one Filter names that the decision
// applies to, which must number Expect, and 1 to MaxBatchItems Proposals
// (an access report's ends and access changes among them). Reason is
// required. DryRun reports what it would decide of the provider operations
// (and so the number to expect) and changes nothing; it decides no proposal.
type PendingActionDecisionParams struct {
	IDs       []ProviderIntentID   `json:"ids"`
	Filter    *PendingActionFilter `json:"filter"`
	Expect    *int                 `json:"expect"`
	Proposals []FindingID          `json:"proposals"`
	Reason    string               `json:"reason"`
	DryRun    bool                 `json:"dry_run"`
}

// PendingActionDecision is what an approval or a denial did: the actions it
// approved or denied, and the named ones it left (not waiting, not the
// system's, approved before, or past their provider); and each proposal's
// outcome, as ApproveProposals and DismissProposals answer it.
type PendingActionDecision struct {
	Decided   []PendingAction  `json:"decided"`
	Skipped   []PendingAction  `json:"skipped"`
	Proposals []ProposalResult `json:"proposals"`
}

// CodeExpectedCountMismatch: a filtered decision names a different number of
// pending actions than its expect.
const CodeExpectedCountMismatch ErrorCode = "expected_count_mismatch"
