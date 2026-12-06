package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// PendingActionBlocker is one of the merchant's controls that holds a
// staged action: the cause it waits on (readonly as writes_readonly, limited
// as writes_limited, rebills_held, destructive_disarmed), as its controls
// stand now.
type PendingActionBlocker string

const (
	// BlockerReadonly: the merchant's writes are readonly (or book is disarmed); nothing runs.
	BlockerReadonly PendingActionBlocker = "writes_readonly"
	// BlockerLimited: writes are limited, and the action is the system's,
	// not a person's request or pre-approved.
	BlockerLimited PendingActionBlocker = "writes_limited"
	// BlockerRebillsHeld: rebills are held, and the action is a charge
	// OpenRails initiates.
	BlockerRebillsHeld PendingActionBlocker = "rebills_held"
	// BlockerDestructiveDisarmed: destructive actions are disarmed, and the
	// action is destructive (a provider schedule's stop, a card's delete,
	// a local subscription end, a reconcile retraction).
	BlockerDestructiveDisarmed PendingActionBlocker = "destructive_disarmed"
)

// PendingActionCategory classifies a staged pending action for operators.
type PendingActionCategory string

const (
	// PendingActionCharge moves a customer's money: a renewal, retry,
	// recovery, usage/merchant invoice collection, or on-chain pull.
	PendingActionCharge PendingActionCategory = "charge"
	// PendingActionEnd ends a subscription locally (dunning expiry,
	// policy spent, awaiting-method expiry, or period-end cancel).
	PendingActionEnd PendingActionCategory = "end"
	// PendingActionReconcile applies a held reconciliation overwrite,
	// convergence retraction, or provider-confirmed ending.
	PendingActionReconcile PendingActionCategory = "reconcile"
	// PendingActionProviderWrite changes state at a provider or custodian
	// without charging (schedule cancel/pause, card vault, account updater, refund).
	PendingActionProviderWrite PendingActionCategory = "provider_write"
	// PendingActionWebhook delivers an outbound webhook while writes are readonly.
	PendingActionWebhook PendingActionCategory = "webhook"
	// PendingActionMessage delivers a customer notice while writes are readonly.
	PendingActionMessage PendingActionCategory = "message"
)

// PendingActionCategories are the categories in display order.
func PendingActionCategories() []PendingActionCategory {
	return []PendingActionCategory{
		PendingActionCharge,
		PendingActionEnd,
		PendingActionReconcile,
		PendingActionProviderWrite,
		PendingActionWebhook,
		PendingActionMessage,
	}
}

// PendingActionSource identifies which durable table backs a pending action.
type PendingActionSource string

const (
	// PendingActionSourceAction is a live/held row in billing.actions.
	PendingActionSourceAction PendingActionSource = "action"
	// PendingActionSourceWebhook is a pending row in billing.webhook_deliveries held by ReadOnly.
	PendingActionSourceWebhook PendingActionSource = "webhook"
	// PendingActionSourceMessage is a scheduled openrails.customer_notice River job held by ReadOnly.
	PendingActionSourceMessage PendingActionSource = "message"
)

// PendingActionsParams filters GET /v1/pending-actions.
type PendingActionsParams struct {
	Category *PendingActionCategory `form:"category"`
}

// PendingActionControls are the merchant's current operator controls.
// BookArmed false indicates a copy of the billing book, which executes nothing
// regardless of merchant controls.
type PendingActionControls struct {
	Writes           string `json:"writes"`
	RebillsHeld      bool   `json:"rebills_held"`
	DestructiveArmed bool   `json:"destructive_armed"`
	BookArmed        bool   `json:"book_armed"`
}

// PendingActionPaymentMethod summarizes the card or wallet referenced by a staged action.
type PendingActionPaymentMethod struct {
	ID     *PaymentMethodID `json:"id"`
	Brand  *string          `json:"brand"`
	Last4  *string          `json:"last4"`
	Wallet *string          `json:"wallet"`
}

// PendingActionItem is one concrete durable action waiting to execute or in flight.
type PendingActionItem struct {
	ID                         string                      `json:"id"`
	Source                     PendingActionSource         `json:"source"`
	Category                   PendingActionCategory       `json:"category"`
	Kind                       string                      `json:"kind"`
	Status                     string                      `json:"status"`
	Origin                     string                      `json:"origin"`
	Reason                     string                      `json:"reason"`
	At                         time.Time                   `json:"at"`
	NextAttemptAt              *time.Time                  `json:"next_attempt_at"`
	CustomerID                 *CustomerID                 `json:"customer_id"`
	SubscriptionID             *SubscriptionID             `json:"subscription_id"`
	InvoiceID                  *InvoiceID                  `json:"invoice_id"`
	PSPID                      *PSPID                      `json:"psp_id"`
	Rail                       *Rail                       `json:"rail"`
	Amount                     *catalog.Decimal            `json:"amount"`
	Currency                   *catalog.Currency           `json:"currency"`
	PaymentMethodID            *PaymentMethodID            `json:"payment_method_id"`
	PaymentMethod              *PendingActionPaymentMethod `json:"payment_method"`
	Approved                   bool                        `json:"approved"`
	ApprovedAt                 *time.Time                  `json:"approved_at"`
	ApprovedBy                 *string                     `json:"approved_by"`
	BlockedBy                  *IncidentID                 `json:"blocked_by"`
	Blockers                   []PendingActionBlocker      `json:"blockers"`
	CanApprove                 bool                        `json:"can_approve"`
	CanDiscard                 bool                        `json:"can_discard"`
	RequiresDestructiveConfirm bool                        `json:"requires_destructive_confirm"`
}

// PendingActionTotal counts pending items per category; charges are grouped per currency with total amount.
type PendingActionTotal struct {
	Category PendingActionCategory `json:"category"`
	Count    int                   `json:"count"`
	Currency *catalog.Currency     `json:"currency"`
	Amount   *catalog.Decimal      `json:"amount"`
}

// PendingActions is the merchant's live/held staged action queue across
// billing.actions, held outbound webhook deliveries, and held customer notices.
type PendingActions struct {
	At       time.Time             `json:"at"`
	Controls PendingActionControls `json:"controls"`
	Items    []PendingActionItem   `json:"items"`
	Totals   []PendingActionTotal  `json:"totals"`
}

// PendingActionRef identifies one staged pending action by its ID and backing source.
type PendingActionRef struct {
	ID     string              `json:"id"`
	Source PendingActionSource `json:"source"`
}

// PendingActionSkip reports one requested item that approve or discard left unchanged and why.
type PendingActionSkip struct {
	ID     string              `json:"id"`
	Source PendingActionSource `json:"source"`
	Reason string              `json:"reason"`
}

// ApprovePendingActionsParams approves one or more waiting system actions.
// Per-action approval NEVER bypasses ReadOnly or BookArmed=false; under
// ReadOnly it records pre-approval only. Under Limited it wakes only the
// approved actions immediately (and with DestructiveConfirmed=true records a
// single-action destructive admission to clear disarmed for that action alone).
type ApprovePendingActionsParams struct {
	IDs                  []ProviderOperationID `json:"ids"`
	Reason               string                `json:"reason"`
	DestructiveConfirmed bool                  `json:"destructive_confirmed,omitempty"`
}

// ApprovePendingActionsResult reports which actions were approved and which were skipped.
type ApprovePendingActionsResult struct {
	Approved []ProviderOperationID `json:"approved"`
	Skipped  []PendingActionSkip   `json:"skipped"`
}

// DiscardPendingActionsParams permanently discards one or more unsubmitted staged
// actions, held webhook deliveries, or held customer notice jobs. Works under
// any write posture including ReadOnly.
type DiscardPendingActionsParams struct {
	IDs    []string            `json:"ids,omitempty"`
	Source PendingActionSource `json:"source,omitempty"`
	Items  []PendingActionRef  `json:"items,omitempty"`
	Reason string              `json:"reason"`
}

// DiscardPendingActionsResult reports which items were discarded and which were skipped.
type DiscardPendingActionsResult struct {
	Discarded []PendingActionRef  `json:"discarded"`
	Skipped   []PendingActionSkip `json:"skipped"`
}
