package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// SubscriptionHistory is retained evidence about one subscription, newest
// first. It does not predict the next charge or replace current recovery state.
type SubscriptionHistory struct {
	Events   ListPage[SubscriptionHistoryEntry] `json:"events"`
	Coverage SubscriptionHistoryCoverage        `json:"coverage"`
}

// SubscriptionHistoryCoverage describes what this reader can establish.
// Missing history is not evidence that an action never happened. RetentionDays
// is the pruning policy in days for subscription changes and payment attempts
// (0 means permanent, never pruned; finished operational provider writes are
// pruned after 90 days), not a guarantee of continuous coverage: imports,
// archival and late observations can leave gaps.
type SubscriptionHistoryCoverage struct {
	Sources       []string `json:"sources"`
	RetentionDays int      `json:"retention_days"`
	Gaps          []string `json:"gaps"`
}

// SubscriptionHistoryEntry contains exactly one source fact. ID is an opaque,
// source-qualified identifier, stable across reads. At is the source's recorded
// time: database observation time for transitions, provider attempt time for
// payment attempts, creation for provider operations. RecordedAt is when
// OpenRails stored the fact.
// Neither implies the original signup time of an imported subscription.
type SubscriptionHistoryEntry struct {
	ID          string                          `json:"id"`
	At          time.Time                       `json:"at"`
	RecordedAt  time.Time                       `json:"recorded_at"`
	Kind        string                          `json:"kind"`
	Transition  *SubscriptionHistoryTransition  `json:"transition,omitempty"`
	Attempt     *SubscriptionHistoryAttempt     `json:"attempt,omitempty"`
	Change      *SubscriptionHistoryChange      `json:"change,omitempty"`
	Attribution *SubscriptionHistoryAttribution `json:"attribution,omitempty"`
	Operation   *SubscriptionHistoryOperation   `json:"operation,omitempty"`
}

// SubscriptionHistoryTransition is the state actually committed. Created
// means first recorded here; an imported subscription may have begun earlier.
type SubscriptionHistoryTransition struct {
	FromStatus       *SubscriptionStatus `json:"from_status"`
	ToStatus         SubscriptionStatus  `json:"to_status"`
	FromDunningState *DunningState       `json:"from_dunning_state,omitempty"`
	ToDunningState   *DunningState       `json:"to_dunning_state,omitempty"`
	Decision         string              `json:"decision,omitempty"`
	EndReason        EndReason           `json:"end_reason,omitempty"`
	FromPeriodEnd    *time.Time          `json:"from_period_end"`
	ToPeriodEnd      *time.Time          `json:"to_period_end"`
}

// SubscriptionHistoryAttempt is a provider answer, not an execution promise.
// Outcome, DeclineCause and Reason are the decline classification. Raw provider
// messages, card data and stored-credential references are deliberately absent.
// Action is the answer's classification, not a promise to execute a retry.
type SubscriptionHistoryAttempt struct {
	ID              PaymentAttemptID     `json:"id"`
	Kind            string               `json:"kind"`
	Outcome         AttemptOutcome       `json:"outcome"`
	DeclineCause    DeclineCause         `json:"decline_cause,omitempty"`
	Reason          string               `json:"reason,omitempty"`
	Action          string               `json:"action,omitempty"`
	Source          string               `json:"source"`
	ObservedVia     string               `json:"observed_via"`
	Amount          catalog.Decimal      `json:"amount"`
	Currency        catalog.Currency     `json:"currency"`
	PSPID           PSPID                `json:"psp_id"`
	InvoiceID       *InvoiceID           `json:"invoice_id,omitempty"`
	PaymentID       *PaymentID           `json:"payment_id,omitempty"`
	RenewalID       *RenewalID           `json:"renewal_id,omitempty"`
	PaymentMethodID *PaymentMethodID     `json:"payment_method_id,omitempty"`
	OperationID     *ProviderOperationID `json:"operation_id,omitempty"`
}

// SubscriptionHistoryOperation is one write OpenRails queued for the
// subscription at a provider, as it stands now. Succeeded means the provider
// confirmed this operation at ExecutedAt (not necessarily a payment);
// unknown_needs_verify is not a decline. Reason is why its latest attempt did
// not succeed, or why it was canceled.
type SubscriptionHistoryOperation struct {
	ID         ProviderOperationID     `json:"id"`
	Kind       string                  `json:"kind"`
	Status     ProviderOperationStatus `json:"status"`
	ExecutedAt *time.Time              `json:"executed_at"`
	Reason     string                  `json:"reason,omitempty"`
}

// SubscriptionHistoryAttribution identifies the recorded initiator and executing
// path. Missing fields are unknown, not necessarily system initiated.
// OperationID is the provider operation the fact came from.
type SubscriptionHistoryAttribution struct {
	Origin      string               `json:"origin,omitempty"`
	Actor       string               `json:"actor,omitempty"`
	Executor    string               `json:"executor,omitempty"`
	OperationID *ProviderOperationID `json:"operation_id,omitempty"`
}

// SubscriptionHistoryChange records a change of the card a subscription
// renews on (card_selection, default_card; a card's own update is not one), kind price, and kind
// access: a provider read ending access a book supplied at the paid-through
// it dated (GraceEndsAt from the book's end, absent when open-ended, to the
// read's). Kind price_migration_blocked is a price migration's move that
// cannot be made: PriceMigrationID names it, From.PriceID is the price kept
// and Decision why. Kind pending_change sets (To.PriceID) or clears the
// scheduled change, Decision scheduled, canceled or applied. Kind
// reactivation is a provider reactivating a subscription OpenRails held live,
// Decision its notice. A null card selection means following the default; default_card
// describes that default's change, not confirmation that an external schedule
// has applied it.
type SubscriptionHistoryChange struct {
	Kind     string                          `json:"kind"`
	Decision string                          `json:"decision,omitempty"`
	From     SubscriptionHistoryBillingState `json:"from"`
	To       SubscriptionHistoryBillingState `json:"to"`
	// PriceMigrationID is the price migration a price change was the move
	// of, or whose move was blocked.
	PriceMigrationID *PriceMigrationID `json:"price_migration_id,omitempty"`
}

// SubscriptionHistoryBillingState is an observed price, card selection or
// access end. Each retry of a renewal is its attempt entry; the current
// schedule is the subscription's dunning, on its renewal invoice.
type SubscriptionHistoryBillingState struct {
	PriceID         *PriceID         `json:"price_id,omitempty"`
	PaymentMethodID *PaymentMethodID `json:"payment_method_id,omitempty"`
	GraceEndsAt     *time.Time       `json:"grace_ends_at,omitempty"`
}
