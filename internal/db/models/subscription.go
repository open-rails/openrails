package models

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

type SubscriptionStatus string

const (
	// Status answers "will we attempt to rebill?": past_due keeps retrying;
	// canceled never rebills again.

	StatusPending  SubscriptionStatus = "pending"  // Subscription created, waiting for initial payment confirmation
	StatusActive   SubscriptionStatus = "active"   // Normal good-standing, successful payments, rebill scheduled
	StatusPastDue  SubscriptionStatus = "past_due" // Payment failed but we're still attempting rebills (will retry)
	StatusCanceled SubscriptionStatus = "canceled" // Will never rebill again (user canceled, max retries, admin canceled, expired)
	// StatusAwaitingMethod: a renewal was declined because the card needs the
	// customer's attention. Charging stops, access is kept, and a replacement
	// method resumes dunning.
	StatusAwaitingMethod SubscriptionStatus = "awaiting_method"
	// StatusUnverified: OpenRails cannot tell whether the period was paid. It
	// is resolved at once from the provider; access is kept meanwhile.
	StatusUnverified SubscriptionStatus = "unverified"
)

// Live reports whether the subscription still bills or may bill: every state
// but pending and canceled.
func (s SubscriptionStatus) Live() bool {
	return s == StatusActive || s == StatusPastDue || s == StatusAwaitingMethod || s == StatusUnverified
}

// CancelType represents who/what caused the cancellation
type CancelType string

const (
	CancelTypeUser       CancelType = "user"       // User manually canceled
	CancelTypeMerchant   CancelType = "merchant"   // We manually canceled for them
	CancelTypeExpired    CancelType = "expired"    // User failed to rebill
	CancelTypeChargeback CancelType = "chargeback" // Canceled due to chargeback
	CancelTypeUpgrade    CancelType = "upgrade"    // Superseded by a tier upgrade
	CancelTypeProvider   CancelType = "provider"   // The provider confirmed it ended
	CancelTypeAbandoned  CancelType = "abandoned"  // Its first payment never completed
	CancelTypeUnknown    CancelType = "unknown"    // Its source recorded the end, not why
)

// CancelFinal reports a canceled subscription no resume undoes: a merchant's
// cancel (account deletion included), a chargeback's, one its provider
// confirmed, a start that never paid, or one OpenRails ended at its provider.
func (s *Subscription) CancelFinal() bool {
	if s == nil || s.Status != StatusCanceled {
		return false
	}
	if s.ProviderEndedAt != nil {
		return true
	}
	if s.CancelType == nil {
		return false
	}
	switch *s.CancelType {
	case CancelTypeMerchant, CancelTypeChargeback, CancelTypeProvider, CancelTypeAbandoned:
		return true
	}
	return false
}

// Terminal reports whether a cancel of this kind is final: no renewal
// revives it. A lapse (expired), an end of unknown reason and an upgrade are
// not.
func (c CancelType) Terminal() bool {
	switch c {
	case CancelTypeChargeback, CancelTypeUser, CancelTypeMerchant, CancelTypeProvider, CancelTypeAbandoned:
		return true
	}
	return false
}

// TerminalUnder is Terminal under every collection policy: a member's own
// cancel is final wherever the schedule is charged, so the provider's later
// charge is refunded, never a restore.
func (c CancelType) TerminalUnder(CollectionPolicy) bool {
	return c.Terminal()
}

// ProviderConfirmedNote begins the note an end its provider confirmed leaves
// in cancel_feedback: OpenRails' words, never the customer's feedback.
const ProviderConfirmedNote = "provider-confirmed: "

// Reasoned reports a cancel that says why: every kind but an end its
// provider confirmed without a reason (provider) or whose source did not
// record one (unknown).
func (c CancelType) Reasoned() bool {
	switch c {
	case "", CancelTypeProvider, CancelTypeUnknown:
		return false
	}
	return true
}

type Subscription struct {
	CollectionPolicy CollectionPolicy `json:"collection_policy"`
	ID               uuid.UUID        `json:"id"`
	// MerchantID is the owning merchant, so workers can pin
	// openrails.merchant_id when writing on this subscription's behalf.
	MerchantID uuid.UUID `json:"merchant_id"`
	// CustomerID is the host's subject UUID within MerchantID.
	CustomerID uuid.UUID `json:"customer_id,omitempty"`
	ProductID  uuid.UUID `json:"product_id"` // Denormalized for efficient product-based lookups
	// PriceID is uuid.Nil on a provider-run subscription whose source did
	// not know its price: it adds no MRR until the price is known.
	PriceID uuid.UUID `json:"price_id"`
	// ScheduledChange is the pending change, loaded only by the readers that
	// serve the subscription on the wire; it is not a column.
	ScheduledChange *ScheduledChange `json:"-"`

	// Quantity is the seats each period bills: set only for a per-seat price,
	// on an engine NMI or Stripe subscription.
	Quantity *int `json:"quantity"`

	// AccessDurationHoursSnapshot is the accepted access duration for this paid phase.
	// nil has no scheduled expiry; changing price does not change past promises.
	AccessDurationHoursSnapshot   *int `json:"access_duration_hours_snapshot"`
	ProviderAccessDefaultSnapshot bool `json:"provider_access_default_snapshot"`

	Status SubscriptionStatus `json:"status"`
	// StartedAt is when it began: as its provider states it, else the
	// earliest evidence OpenRails holds. nil only until a read of its
	// provider settles it (an import awaiting its first read).
	StartedAt *time.Time `json:"started_at"`
	// EndedAt is when it ended or ends: as stated, else the last evidence that
	// it was live. nil on a canceled row only until a read settles it.
	EndedAt *time.Time `json:"ended_at"`
	// CurrentPeriodStartsAt is nil with CurrentPeriodEndsAt set when no source
	// recorded when the period began: its cycle is its price's.
	CurrentPeriodStartsAt *time.Time `json:"current_period_starts_at"`
	CurrentPeriodEndsAt   *time.Time `json:"current_period_ends_at"`

	// Payment rail information
	Rail               Rail   `json:"rail"`                 // Rail: nmi, ccbill, solana
	RailSubscriptionID string `json:"rail_subscription_id"` // Subscription ID from rail
	// PspID is the PSP that owns this subscription.
	PspID uuid.UUID `json:"psp_id"`
	// PaymentMethodID is the subscription's own card. nil on a card
	// subscription follows the customer's default for its currency
	// (subscriptions.PaymentMethodOf).
	PaymentMethodID *uuid.UUID `json:"payment_method_id"`

	// Manual rebill attempt fields for NMI
	LastRetryAt   *time.Time `json:"last_retry_at"`  // Date of last rebill attempt
	RetryAttempts *int       `json:"retry_attempts"` // Number of retry attempts (nullable for new subscriptions)
	// TransientRetries counts quick retries after processor try-again answers
	// in the current dunning case; they are not dunning failures.
	TransientRetries int        `json:"transient_retries"`
	NextRetryAt      *time.Time `json:"next_retry_at"` // When to try next rebill
	GraceEndsAt      *time.Time `json:"grace_ends_at"` // Optional grace window end during dunning (rail-specific)
	// RetryAdvisedAt is the earliest retry the network's advice allowed, when
	// that advice set the scheduled retry. At or past the next renewal it
	// deferred every retry: none is scheduled and the case ends at GraceEndsAt.
	RetryAdvisedAt *time.Time `json:"retry_advised_at"`

	// Cancellation information
	CancelFeedback *string     `json:"cancel_feedback"` // User's cancellation message
	CancelType     *CancelType `json:"cancel_type"`     // Who/what caused cancellation
	CanceledAt     *time.Time  `json:"canceled_at"`
	// UnverifiedReason is why an unverified row is (awaiting_provider or
	// unconfirmed), kept by the database; nil otherwise.
	UnverifiedReason *string `json:"unverified_reason"`

	// DeletionScheduledAt is set when an NMI-backed cancellation defers the
	// rail-side delete until shortly before the paid period ends. While set,
	// the cancellation is reversible; the River finalizer clears it after
	// DeleteRecurringSubscription.
	DeletionScheduledAt *time.Time `json:"deletion_scheduled_at,omitempty"`
	// ProviderEndedAt is when OpenRails ended the subscription at its provider
	// ahead of its paid period's end: set, the cancel is final. Written only by
	// MarkSubscriptionProviderEnded; a row leaving canceled drops it.
	ProviderEndedAt *time.Time `json:"provider_ended_at,omitempty"`
	// ProviderTerms are its provider terms now (the version of its provider
	// schedule in force, on its price), set by subscriptions.LoadProviderTerms;
	// nil without. Read only here.
	ProviderTerms *ProviderTerms `json:"-"`

	// LifecycleRev is the lifecycle revision the row was read at; a lifecycle
	// decision advances it by one against this value.
	LifecycleRev int64 `json:"-"`
	// RowVersion is the row version the image was read at; every update
	// advances it, and a write from an older image is refused.
	RowVersion int64 `json:"-"`
	// DunningPolicy is the merchant's policy recorded when the current
	// dunning case opened; nil outside a case.
	DunningPolicy []byte `json:"-"`
	// ResumedAt marks a resumed dunning case (a renewal missed while
	// OpenRails was not collecting): its window runs from here, the case's
	// first own attempt once it is admitted. nil for a case opened on time.
	ResumedAt *time.Time `json:"-"`
	// loaded is the lifecycle state as read; decision names what changed it.
	loaded          lifecycleFields
	decision        string
	historyDecision string
	// cancelReason is a staff member's or the system's reason for the cancel
	// being saved: its cancel decision keeps it (mrr_log), never
	// CancelFeedback, which is the customer's own words.
	cancelReason string

	// Relationships
	Price         *Price         `json:"price,omitempty"`
	PaymentMethod *PaymentMethod `json:"payment_method,omitempty"`

	// Product relation for description
	Product *Product `json:"product,omitempty"`

	Metadata json.RawMessage `json:"gateway_response,omitempty"` // arbitrary subscription metadata

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// updateCurrentPeriods starts the next period where the current one ends (or
// now) and makes it exactly one billing cycle long.
func (s *Subscription) updateCurrentPeriods(billingCycle time.Duration) {
	periodStartsAt := time.Now()
	if s.CurrentPeriodEndsAt != nil && !s.CurrentPeriodEndsAt.IsZero() {
		periodStartsAt = *s.CurrentPeriodEndsAt
	}
	periodEndsAt := periodStartsAt.Add(billingCycle)
	s.CurrentPeriodStartsAt = &periodStartsAt
	s.CurrentPeriodEndsAt = &periodEndsAt
}

func (s *Subscription) ActivateWithPrice(price *Price) error {
	cycleHours := price.RecurringCycleHours()
	if cycleHours == nil || *cycleHours <= 0 {
		return fmt.Errorf("recurring price billing cycle is required")
	}
	s.updateCurrentPeriods(time.Duration(*cycleHours) * time.Hour)

	s.EndedAt = nil
	s.CancelType = nil
	s.CanceledAt = nil
	s.ProviderEndedAt = nil
	s.PriceID = price.ID
	s.ProductID = price.ProductID // Update product when price changes (upgrade/downgrade)
	s.CancelFeedback = nil
	s.Status = StatusActive
	s.decision = "paid_upgrade"

	return nil
}

func (s *Subscription) ClearRetrySchedule() {
	s.LastRetryAt = nil
	s.RetryAttempts = nil
	s.TransientRetries = 0
	s.NextRetryAt = nil
	s.GraceEndsAt = nil
	s.RetryAdvisedAt = nil
	s.ResumedAt = nil
}

// AdviceDeferred reports a dunning case the network's advice deferred to the
// next renewal: no retry runs, and the case ends at GraceEndsAt.
func (s *Subscription) AdviceDeferred() bool {
	return s.Status == StatusPastDue && s.NextRetryAt == nil && s.RetryAdvisedAt != nil && s.GraceEndsAt != nil
}

// TerminalHeld reports an engine case whose grace ended when its terminal outcome was held.
func (s *Subscription) TerminalHeld() bool {
	return s.CollectionPolicy == CollectionPolicyEngine && s.Status == StatusPastDue && s.NextRetryAt == nil && s.RetryAdvisedAt == nil && s.GraceEndsAt != nil
}

// Validate checks activation preconditions. amountCents is integer minor
// units; money is never a float.
func (s *Subscription) Validate(amountCents int64, now time.Time) error {
	if s.CurrentPeriodEndsAt != nil && s.CurrentPeriodEndsAt.Before(now) {
		if s.Status == StatusActive {
			return fmt.Errorf("cannot activate expired subscription without proper renewal")
		}
	}

	if s.Status == StatusActive && amountCents <= 0 {
		return fmt.Errorf("cannot activate subscription with invalid amount: %d cents", amountCents)
	}

	if s.Status == StatusPastDue {
		if s.RetryAttempts != nil && *s.RetryAttempts >= 5 {
			return fmt.Errorf("subscription has exceeded maximum dunning attempts, should be canceled")
		}
	}

	return nil
}

// lifecycleFields are the columns only a lifecycle decision may change.
type lifecycleFields struct {
	status                 SubscriptionStatus
	periodStart, periodEnd time.Time
	cancelType             CancelType
	canceledAt, endedAt    time.Time
}

func (s *Subscription) lifecycle() lifecycleFields {
	f := lifecycleFields{status: s.Status}
	if s.CurrentPeriodStartsAt != nil {
		f.periodStart = s.CurrentPeriodStartsAt.UTC()
	}
	if s.CurrentPeriodEndsAt != nil {
		f.periodEnd = s.CurrentPeriodEndsAt.UTC()
	}
	if s.CancelType != nil {
		f.cancelType = *s.CancelType
	}
	if s.CanceledAt != nil {
		f.canceledAt = s.CanceledAt.UTC()
	}
	if s.EndedAt != nil {
		f.endedAt = s.EndedAt.UTC()
	}
	return f
}

// RememberLifecycle records the lifecycle state as persisted: after a read,
// an insert or a saved decision.
func (s *Subscription) RememberLifecycle() {
	s.loaded, s.decision, s.historyDecision, s.cancelReason = s.lifecycle(), "", "", ""
}

// StoppedBilling reports whether the lifecycle being saved ends a
// subscription that was live and not canceling when read: it left the live
// statuses or began canceling.
func (s *Subscription) StoppedBilling() bool {
	billing := func(f lifecycleFields) bool { return f.status.Live() && f.canceledAt.IsZero() }
	return billing(s.loaded) && !billing(s.lifecycle())
}

// LoadedStatus is the status as persisted when the lifecycle was remembered.
func (s *Subscription) LoadedStatus() SubscriptionStatus { return s.loaded.status }

// LifecycleChanged reports whether status, paid period or cancellation
// differ from what was read.
func (s *Subscription) LifecycleChanged() bool { return s.lifecycle() != s.loaded }

// MarkLifecycleDecision names the decision that changed the lifecycle
// fields. Only the lifecycle state machine and a short allowlist of explicit
// operator/plan-change paths call it (guarded by TestLifecycleDecisionWriters).
func (s *Subscription) MarkLifecycleDecision(name string) { s.decision = name }

// LifecycleDecision is the decision pending on this row, or "".
func (s *Subscription) LifecycleDecision() string { return s.decision }

// RecordHistoryDecision names an observed billing change without deciding lifecycle state.
func (s *Subscription) RecordHistoryDecision(name string) { s.historyDecision = name }

// SetCancelReason names a staff member's or the system's reason for the
// cancel being saved.
func (s *Subscription) SetCancelReason(reason string) { s.cancelReason = reason }

// CancelReason is the reason SetCancelReason named.
func (s *Subscription) CancelReason() string { return s.cancelReason }

func (s *Subscription) HistoryDecision() string {
	if s.decision != "" {
		return s.decision
	}
	return s.historyDecision
}

// ProviderTerms are what a provider charges each cycle for all a
// subscription's seats: Amount in Currency's native units, over exactly one
// of IntervalMonths and IntervalHours.
type ProviderTerms struct {
	Amount         int64
	Currency       string
	IntervalMonths *int
	IntervalHours  *int
}
