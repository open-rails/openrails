// Package subscriptionderive implements pure, order-independent causal
// derivation of subscription lifecycle, paid periods, dunning state, and
// level-triggered outbound intents from immutable domain facts.
//
// Zero database access, zero IO, and zero wall-clock reads live in this
// package: identical fact sets produce byte-identical derived snapshots
// regardless of arrival order or observation timestamps.
package subscriptionderive

import (
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/collection"
)

const (
	// PeriodGrace is the debounce past PaidThrough before an evidence-less
	// non-engine subscription is flagged unverified for a provider probe, and
	// the default provider wait grace window.
	PeriodGrace = 48 * time.Hour

	// NMIRebillDeadline is how long past PaidThrough NMI's scheduled rebill
	// and Query API indexing may lag before an advised card pauses collection.
	NMIRebillDeadline = 24 * time.Hour

	// DefaultAlignmentSlack is the provider day-boundary slack when period
	// bounds are unknown.
	DefaultAlignmentSlack = 24 * time.Hour

	// LongCycleLookback matches the hot transaction history lookback window
	// used to identify long-cycle NMI schedules whose last payment predates it.
	LongCycleLookback = 35 * 24 * time.Hour

	// multiCycleFloorSlack allows for month-end clamping when verifying that
	// an NMI schedule paid the cycle immediately preceding a pass-over due date.
	multiCycleFloorSlack = 3 * 24 * time.Hour
)

// AlignmentSlack is the renewal alignment window for a period: up to 24h, but
// never more than half the period so a short cycle's previous charge cannot
// pass for the next renewal.
func AlignmentSlack(start, end *time.Time) time.Duration {
	if start == nil || end == nil || !end.After(*start) {
		return DefaultAlignmentSlack
	}
	return min(DefaultAlignmentSlack, end.Sub(*start)/2)
}

// FactType identifies an immutable subscription lifecycle fact.
type FactType string

const (
	FactOpeningAgreement           FactType = "opening_agreement"
	FactImportDeclared             FactType = "import_declared"
	FactProviderReadSettled        FactType = "provider_read_settled"
	FactProviderTermsObserved      FactType = "provider_terms_observed"
	FactPlanChanged                FactType = "plan_changed"
	FactScheduledChangeSet         FactType = "scheduled_change_set"
	FactScheduledChangeCanceled    FactType = "scheduled_change_canceled"
	FactScheduledChangeApplied     FactType = "scheduled_change_applied"
	FactCancelRequested            FactType = "cancel_requested"
	FactResumeRequested            FactType = "resume_requested"
	FactReinstateRequested         FactType = "reinstate_requested"
	FactPaymentMethodUpdated       FactType = "payment_method_updated"
	FactRecurringAgreementRestored FactType = "recurring_agreement_restored"
	FactCardAdviceObserved         FactType = "card_advice_observed"
	FactRenewalSkipped             FactType = "renewal_skipped"
	FactCollectionResumed          FactType = "collection_resumed"
	FactRenewalReanchored          FactType = "renewal_reanchored"
	FactRenewalMissed              FactType = "renewal_missed"
	FactNMIPassOver                FactType = "nmi_pass_over"
	FactTakeoverCompleted          FactType = "takeover_completed"
	FactTerminalHoldRecorded       FactType = "terminal_hold_recorded"
	FactNoticeDisputed             FactType = "notice_disputed"
	FactScheduleBound              FactType = "schedule_bound"
	FactPruned                     FactType = "pruned"
)

// Fact is one typed domain fact in a subscription's causal history.
// ObservedAt is kept for diagnostics only and never influences causal ordering.
type Fact struct {
	ID          uuid.UUID
	Type        FactType
	EffectiveAt time.Time
	ObservedAt  time.Time
	Source      string

	Opening           *OpeningAgreementPayload
	ImportDecl        *ImportDeclaredPayload
	ProviderRead      *ProviderReadPayload
	Terms             *ProviderTermsPayload
	PlanChange        *PlanChangePayload
	ScheduledChange   *ScheduledChangePayload
	Cancel            *CancelRequestPayload
	Reinstate         *ReinstatePayload
	PaymentMethod     *PaymentMethodPayload
	CardAdvice        *CardAdvicePayload
	RenewalSkipped    *RenewalSkippedPayload
	CollectionResumed *CollectionResumedPayload
	RenewalReanchored *RenewalReanchoredPayload
	RenewalMissed     *RenewalMissedPayload
	PassOver          *NMIPassOverPayload
	Takeover          *TakeoverPayload
	Hold              *TerminalHoldPayload
	NoticeDisputed    *NoticeDisputedPayload
	ScheduleBound     *ScheduleBoundPayload
	Pruned            *PrunedPayload
}

type OpeningAgreementPayload struct {
	CollectionPolicy              models.CollectionPolicy
	Rail                          models.Rail
	RailSubscriptionID            string
	PriceID                       uuid.UUID
	ProductID                     uuid.UUID
	Quantity                      *int
	PeriodStart                   *time.Time
	PeriodEnd                     *time.Time
	CalendarAnchorAt              *time.Time
	AccessDurationHoursSnapshot   *int
	ProviderAccessDefaultSnapshot bool
	PaymentMethodID               *uuid.UUID
	AwaitingMethod                bool
}

type ImportDeclaredPayload struct {
	CollectionPolicy              models.CollectionPolicy
	Rail                          models.Rail
	RailSubscriptionID            string
	PriceID                       uuid.UUID
	ProductID                     uuid.UUID
	AccessDurationHoursSnapshot   *int
	ProviderAccessDefaultSnapshot *bool
	Status                        models.SubscriptionStatus
	StartedAt                     *time.Time
	PeriodStart                   *time.Time
	PeriodEnd                     *time.Time
	CanceledAt                    *time.Time
	EndedAt                       *time.Time
	EndReason                     *models.EndReason
	CancelAtPeriodEnd             bool
}

type ProviderReadPayload struct {
	ReadAt                 time.Time
	StartedAt              *time.Time
	StartOnly              bool `json:"start_only,omitempty"`
	HasTransactionCoverage bool
	TransactionWindowSince *time.Time
}

type NoticeDisputedPayload struct {
	EndReason models.EndReason
	Reason    string
}

type ProviderTermsPayload struct {
	Source   string
	PriceID  uuid.UUID
	Amount   int64
	Currency string
	Hours    int
	Months   int
	AnchorAt time.Time
	DueAt    time.Time
}

type PlanChangePayload struct {
	PriceID                       uuid.UUID
	ProductID                     uuid.UUID
	Quantity                      *int
	CalendarAnchorAt              *time.Time
	AccessDurationHoursSnapshot   *int
	ProviderAccessDefaultSnapshot bool
	Prorated                      bool
	PeriodStart                   *time.Time
	PeriodEnd                     *time.Time
}

type ScheduledChangePayload struct {
	FromPriceID                   uuid.UUID
	PriceID                       uuid.UUID
	ProductID                     uuid.UUID
	PublicPriceID                 billing.PriceID
	Quantity                      *int
	EffectiveAt                   time.Time
	CreatedAt                     time.Time
	Source                        billing.ScheduledChangeSource
	PriceMigrationID              *uuid.UUID
	CalendarAnchorAt              *time.Time
	AccessDurationHoursSnapshot   *int
	ProviderAccessDefaultSnapshot bool
}

type CancelRequestPayload struct {
	Reason              models.EndReason
	Immediate           bool
	CancelReason        string
	ProviderPaidThrough *time.Time
	CanceledAt          *time.Time
	EndedAt             *time.Time
	ReasonOnly          bool
	OverwriteImport     bool
	HistoricalBackfill  bool
}

type ReinstatePayload struct {
	PeriodStart time.Time
	PeriodEnd   time.Time
}

type PaymentMethodPayload struct {
	PaymentMethodID    *uuid.UUID
	Replaced           bool
	Clear              bool
	ScheduleReadbackID uuid.UUID
}

type CardAdvicePayload struct {
	Reason billing.DeclineReason
}

type RenewalSkippedPayload struct {
	PeriodStart time.Time
}

type CollectionResumedPayload struct {
	PeriodStart time.Time
	Due         time.Time
	ResumedAt   *time.Time
}

type RenewalReanchoredPayload struct {
	At             time.Time
	NewPeriodStart *time.Time
	CalendarAnchor bool
}

type RenewalMissedPayload struct {
	PeriodStart time.Time
}

type NMIPassOverPayload struct {
	FromDue       time.Time
	NextBillingAt time.Time
}

type TakeoverPayload struct {
	OldRailSubscriptionID string
	NewCollectionPolicy   models.CollectionPolicy
	PaymentMethodID       *uuid.UUID
	Open                  bool
}

type TerminalHoldPayload struct {
	Reason    string
	Certainty string
	Stale     bool
}

type ScheduleBoundPayload struct {
	RailSubscriptionID string
	PspID              uuid.UUID
}

type PrunedPayload struct {
	DeletedAt time.Time
}

// ObservationStatus is the normalized provider-side schedule status.
type ObservationStatus string

const (
	ObsStatusActive   ObservationStatus = "active"
	ObsStatusTrialing ObservationStatus = "trialing"
	ObsStatusPastDue  ObservationStatus = "past_due"
	ObsStatusCanceled ObservationStatus = "canceled"
	ObsStatusExpired  ObservationStatus = "expired"
	ObsStatusAbsent   ObservationStatus = "absent"
)

// ObservationFact is a provider schedule observation from a pull, probe, or webhook.
type ObservationFact struct {
	ID                     uuid.UUID
	ObservedAt             time.Time
	Status                 ObservationStatus
	Paused                 bool
	NextBillingAt          *time.Time
	PeriodStartsAt         *time.Time
	StartedAt              *time.Time
	CanceledAt             *time.Time
	EndReason              models.EndReason
	KeepsPaidTime          bool
	IntervalDays           int
	IntervalMonths         int
	Amount                 int64
	Currency               string
	Source                 string
	ExhaustiveRoster       bool
	HasTransactionCoverage bool
	TransactionWindowSince *time.Time
	RailSubscriptionID     string
}

// InvoiceFact is a subscription invoice fact.
type InvoiceFact struct {
	ID                     uuid.UUID
	EffectiveAt            time.Time
	Status                 string
	Origin                 string
	SourceKind             string
	BillKind               string
	PeriodStartsAt         *time.Time
	PeriodEndsAt           *time.Time
	DueAt                  *time.Time
	PaidAt                 *time.Time
	AmountCents            int64
	PrepaidCreditCents     int64
	Currency               string
	Reversed               bool
	KeepCanceled           bool
	CollectionMethod       string
	DunningWait            string
	DunningResumedAt       *time.Time
	DunningRetryReason     billing.DunningRetryReason
	DunningScheduledWindow string
	NextAttemptAt          *time.Time
	PriceID                uuid.UUID
	ProductID              uuid.UUID
	Quantity               *int
}

// PaymentFact is a settled or failed payment record.
type PaymentFact struct {
	ID             uuid.UUID
	TransactionID  string
	InvoiceID      *uuid.UUID
	OccurredAt     time.Time
	AmountCents    int64
	Currency       string
	Succeeded      bool
	Reversed       bool
	PeriodStartsAt *time.Time
	PeriodEndsAt   *time.Time
	KeepCanceled   bool
	Source         string
}

// AttemptFact is a charge attempt recorded for the subscription.
type AttemptFact struct {
	ID                   uuid.UUID
	InvoiceID            *uuid.UUID
	AttemptedAt          time.Time
	Kind                 string
	Outcome              string
	Rail                 string
	TransactionID        string
	FailureCode          string
	FailureText          string
	IssuerCode           string
	IssuerText           string
	AVS                  string
	CVV                  string
	Advice               string
	NetworkAdvice        string
	Classified           *decline.Result
	ActionOverride       decline.Action
	RetryAfter           time.Duration
	AuthorizationRetryAt time.Time
	CustomerAttempt      bool
	ProviderSchedule     bool
	Terminal             bool
	// Unrecorded marks an attempt skipped for missing data rather than a real
	// processor refusal; skipped attempts never confer exhaustion certainty.
	Unrecorded     bool
	PeriodStartsAt *time.Time
	PeriodEndsAt   *time.Time
}

// DisputeFact records a payment dispute or chargeback.
type DisputeFact struct {
	ID         uuid.UUID
	PaymentID  *uuid.UUID
	OccurredAt time.Time
	Status     string
	WonAt      *time.Time
}

// ImportBookFact is a host-book import declaration for a subscription.
type ImportBookFact struct {
	ID                uuid.UUID
	DeclaredAt        time.Time
	FirstActiveAsOf   *time.Time
	BookAccessEnd     *time.Time
	Status            models.SubscriptionStatus
	StartedAt         *time.Time
	PeriodStartsAt    *time.Time
	PeriodEndsAt      *time.Time
	CanceledAt        *time.Time
	EndedAt           *time.Time
	EndReason         *models.EndReason
	CancelAtPeriodEnd bool
}

// ActionFact is an already-recorded outbound intent/action execution state.
type ActionFact struct {
	ID                 uuid.UUID
	Kind               DesiredIntentKind
	IdempotencyKey     string
	Status             string
	Origin             string
	SentAttempt        *int32
	ClaimToken         int32
	RailSubscriptionID string
	Submitted          bool
	CreatedAt          time.Time
	NextAttemptAt      *time.Time
	CompletedAt        *time.Time
	Pause              bool

	RenewalHandoffAt    time.Time
	RenewalHandoffDueAt time.Time

	AuthorizationDeferredAt time.Time
	AuthorizationRetryAt    time.Time
	AuthorizationDueAt      time.Time
}

// PriceCadence holds the recurring cadence and access defaults for a price.
type PriceCadence struct {
	PriceID               uuid.UUID
	ProductID             uuid.UUID
	CycleHours            int
	CycleMonths           int
	AccessDurationHours   *int
	ProviderAccessDefault bool
}

// MerchantControls captures the freshness and certainty inputs for projection.
type MerchantControls struct {
	PSPStale                 bool
	EvidenceFloor            time.Time
	HistoryCursor            *time.Time
	TakeoverInFlight         bool
	DeferredDeleteCoolingOff time.Duration
}

// Input is the complete pure-function input for Derive.
type Input struct {
	SubscriptionID     uuid.UUID
	MerchantID         uuid.UUID
	CustomerID         uuid.UUID
	PspID              uuid.UUID
	Rail               models.Rail
	CollectionPolicy   models.CollectionPolicy
	RailSubscriptionID string
	CreatedAt          time.Time
	Now                time.Time
	Policy             collection.Policy
	RetryTimezone      string
	PriceCadence       PriceCadence
	PriceCadences      map[uuid.UUID]PriceCadence
	Controls           MerchantControls

	Facts        []Fact
	Observations []ObservationFact
	Invoices     []InvoiceFact
	Payments     []PaymentFact
	Attempts     []AttemptFact
	Disputes     []DisputeFact
	ImportBooks  []ImportBookFact
	Actions      []ActionFact
}

// PaidSpan is a single proven paid service interval.
// Invariant: Start == nil || Start.Before(End).
type PaidSpan struct {
	Start        *time.Time
	End          time.Time
	Source       string
	EvidenceAt   time.Time
	PaymentID    *uuid.UUID
	InvoiceID    *uuid.UUID
	KeepCanceled bool
	FromPayment  bool
}

// DerivedDunningCase is the pure replayed dunning state for the current unpaid cycle.
type DerivedDunningCase struct {
	Open               bool
	Due                time.Time
	PeriodStart        time.Time
	PeriodEnd          time.Time
	Method             string
	Declines           int
	TransientDeclines  int
	DeclinedAt         *time.Time
	AdvisedAt          *time.Time
	NextAttemptAt      *time.Time
	Wait               collection.Wait
	EndsAt             *time.Time
	ResumedAt          *time.Time
	RetryReason        billing.DunningRetryReason
	ScheduledWindow    string
	State              *models.DunningState
	TerminalOutcome    collection.Outcome
	TerminalAt         *time.Time
	TerminalCertainty  string
	ConfirmedFailureAt *time.Time
	IssuerDeferred     bool
	TriggerAttemptID   *uuid.UUID
	TriggerAttempt     *AttemptFact
	AdviceReason       billing.DeclineReason
	WakeFactID         *uuid.UUID
	UnknownCycle       bool

	RetryHandoffResolved bool
}

// DerivedTerminalHold records the evidence missing for a terminal outcome.
type DerivedTerminalHold struct {
	Held      bool
	Reason    string
	Certainty string
	Stale     bool
}

// DesiredIntentKind names a level-triggered outbound command.
type DesiredIntentKind string

const (
	IntentProviderCancel         DesiredIntentKind = "provider_cancel"
	IntentNMISchedulePause       DesiredIntentKind = "nmi_schedule_pause"
	IntentManualRebill           DesiredIntentKind = "manual_rebill"
	IntentSubscriptionCollection DesiredIntentKind = "subscription_collection"
	IntentSolanaPull             DesiredIntentKind = "solana_pull"
	IntentPSPReadProbe           DesiredIntentKind = "psp_read_probe"
)

// DesiredIntent is a level-triggered outbound command derived from current
// causal state with a deterministic, fact-addressed IdempotencyKey.
type DesiredIntent struct {
	Kind               DesiredIntentKind
	IdempotencyKey     string
	DueAt              *time.Time
	Pause              bool
	Reason             string
	RailSubscriptionID string
}

// DerivedSubscription is the complete projection derived from Input.
type DerivedSubscription struct {
	SubscriptionID                uuid.UUID
	MerchantID                    uuid.UUID
	CustomerID                    uuid.UUID
	PspID                         uuid.UUID
	Rail                          models.Rail
	CollectionPolicy              models.CollectionPolicy
	RailSubscriptionID            string
	PriceID                       uuid.UUID
	ProductID                     uuid.UUID
	Quantity                      *int
	PaymentMethodID               *uuid.UUID
	CalendarAnchorAt              *time.Time
	AccessDurationHoursSnapshot   *int
	ProviderAccessDefaultSnapshot bool
	Pending                       *models.ScheduledChange
	ProviderTerms                 *models.ProviderTerms

	Status                models.SubscriptionStatus
	DunningState          *models.DunningState
	CancelAtPeriodEnd     bool
	StartedAt             *time.Time
	CurrentPeriodStartsAt *time.Time
	CurrentPeriodEndsAt   *time.Time
	GraceCutoffAt         *time.Time
	UnpaidCycleDue        *time.Time
	CanceledAt            *time.Time
	EndedAt               *time.Time
	EndReason             *models.EndReason
	CancelReason          string
	DeletionScheduledAt   *time.Time
	ProviderReadAt        *time.Time
	DeletedAt             *time.Time

	UnverifiedRisk       bool
	EvidenceFloored      bool
	TerminalHold         *DerivedTerminalHold
	Dunning              *DerivedDunningCase
	PaidSpans            []PaidSpan
	ChargeAfterCancelIDs []uuid.UUID
	DesiredIntents       []DesiredIntent
	BookOnlyEnd          bool // The current end comes from the import book.

	// Explicit field-clear and pending-change provenance computed during Stage 1
	// so shadow-row projection never re-sorts or re-scans Input.Facts.
	PaymentMethodCleared bool
	QuantityCleared      bool
	PendingClearDecision string
}
