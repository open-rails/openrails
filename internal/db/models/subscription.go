package models

import (
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
)

type SubscriptionStatus string

const (
	// Status answers the top-level lifecycle phase: active (live paid term),
	// past_due (renewal unpaid, in recovery), or ended (terminal, never rebills).
	StatusActive  SubscriptionStatus = "active"
	StatusPastDue SubscriptionStatus = "past_due"
	StatusEnded   SubscriptionStatus = "ended"
)

// Live reports whether the subscription still bills or may bill.
func (s SubscriptionStatus) Live() bool {
	return s == StatusActive || s == StatusPastDue
}

// DunningState holds the recovery phase while Status is past_due (nil otherwise).
type DunningState string

const (
	DunningStateRetrying       DunningState = "retrying"
	DunningStateAwaitingMethod DunningState = "awaiting_method"
	DunningStateResumedBacklog DunningState = "resumed_backlog"
	DunningStateIssuerDeferred DunningState = "issuer_deferred"
)

// EndReason represents why an ended or cancel_at_period_end subscription ends.
type EndReason string

const (
	EndReasonUser             EndReason = "user"              // User manually canceled
	EndReasonMerchant         EndReason = "merchant"          // Merchant manually canceled
	EndReasonDunningExhausted EndReason = "dunning_exhausted" // Renewal declined and dunning exhausted
	EndReasonUnpaidCutoff     EndReason = "unpaid_cutoff"     // Ended at the unpaid cutoff without recovery
	EndReasonProviderEnded    EndReason = "provider_ended"    // Provider confirmed it ended
	EndReasonChargeback       EndReason = "chargeback"        // Canceled due to chargeback
	EndReasonRefund           EndReason = "refund"            // Canceled due to refund
	EndReasonUpgrade          EndReason = "upgrade"           // Superseded by a tier upgrade
	EndReasonAbandoned        EndReason = "abandoned"         // First payment never completed
	EndReasonUnknown          EndReason = "unknown"           // Source recorded the end, not why
)

// CancelFinal reports an ended or period-end-canceling subscription no resume
// undoes: a merchant's cancel (account deletion included), a chargeback's or
// refund's, one its provider confirmed, a start that never paid, or a
// provider-run Stripe subscription already ended at Stripe.
func (s *Subscription) CancelFinal() bool {
	if s == nil || (s.Status != StatusEnded && !s.CancelAtPeriodEnd) {
		return false
	}
	if s.Status == StatusEnded && s.Rail == RailStripe && s.CollectionPolicy != CollectionPolicyEngine {
		return true
	}
	if s.EndReason == nil {
		return false
	}
	switch *s.EndReason {
	case EndReasonMerchant, EndReasonChargeback, EndReasonRefund, EndReasonProviderEnded, EndReasonAbandoned:
		return true
	}
	return false
}

// Terminal reports whether an end reason is final: no renewal revives it.
// Payment lapses (dunning_exhausted, unpaid_cutoff), an end of unknown reason,
// and an upgrade are not.
func (r EndReason) Terminal() bool {
	switch r {
	case EndReasonChargeback, EndReasonRefund, EndReasonUser, EndReasonMerchant, EndReasonProviderEnded, EndReasonAbandoned:
		return true
	}
	return false
}

// TerminalUnder is Terminal under every collection policy: a member's own
// cancel is final wherever the schedule is charged, so the provider's later
// charge is refunded, never a restore.
func (r EndReason) TerminalUnder(CollectionPolicy) bool {
	return r.Terminal()
}

// ProviderConfirmedNote begins the cancel reason an end its provider
// confirmed records.
const ProviderConfirmedNote = "provider-confirmed: "

// Reasoned reports an end reason that says why: every kind except an end its
// provider confirmed without a reason (provider_ended) or whose source did not
// record one (unknown).
func (r EndReason) Reasoned() bool {
	switch r {
	case "", EndReasonProviderEnded, EndReasonUnknown:
		return false
	}
	return true
}

// IsPaymentLapse reports whether the end reason reflects an unpaid renewal
// lapse (dunning exhaustion or unpaid cutoff).
func (r EndReason) IsPaymentLapse() bool {
	return r == EndReasonDunningExhausted || r == EndReasonUnpaidCutoff
}

type Subscription struct {
	CollectionPolicy     CollectionPolicy `json:"collection_policy"`
	ConsolidateWithUsage bool             `json:"consolidate_with_usage"`
	ID                   uuid.UUID        `json:"id"`
	// MerchantID is the owning merchant, so workers can pin
	// openrails.merchant_id when writing on this subscription's behalf.
	MerchantID uuid.UUID `json:"merchant_id"`
	// CustomerID is the host's subject UUID within MerchantID.
	CustomerID uuid.UUID `json:"customer_id,omitempty"`
	ProductID  uuid.UUID `json:"product_id"` // Denormalized for efficient product-based lookups
	// PriceID is uuid.Nil on a provider-run subscription whose source did
	// not know its price: it adds no MRR until the price is known.
	PriceID uuid.UUID `json:"price_id"`
	// Pending is its own pending change; nil without.
	Pending *ScheduledChange `json:"-"`
	// ScheduledChange is the change served on the wire: Pending, else a price
	// migration's move; loaded only by the readers that serve it.
	ScheduledChange *ScheduledChange `json:"-"`
	// Items are the subscription's live recurring items (primary + add-ons),
	// batch-loaded by view readers.
	Items []billing.SubscriptionItem `json:"-"`

	// Quantity is the seats each period bills: set only for a per-seat price,
	// on an engine NMI or Stripe subscription.
	Quantity *int `json:"quantity"`

	// AccessDurationHoursSnapshot is the accepted access duration for this paid phase.
	// nil has no scheduled expiry; changing price does not change past promises.
	AccessDurationHoursSnapshot   *int `json:"access_duration_hours_snapshot"`
	ProviderAccessDefaultSnapshot bool `json:"provider_access_default_snapshot"`

	Status            SubscriptionStatus `json:"status"`
	DunningState      *DunningState      `json:"dunning_state"`
	CancelAtPeriodEnd bool               `json:"cancel_at_period_end"`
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
	// CalendarAnchorAt is what an engine calendar cadence counts its periods
	// from: the start, or the renewal where the cadence began. nil otherwise.
	CalendarAnchorAt *time.Time `json:"-"`

	// Payment rail information
	Rail               Rail   `json:"rail"`                 // Rail: nmi, ccbill, solana
	RailSubscriptionID string `json:"rail_subscription_id"` // Subscription ID from rail
	// PspID is the PSP that owns this subscription.
	PspID uuid.UUID `json:"psp_id"`
	// PaymentMethodID is the subscription's own card. nil on a priced card
	// subscription follows the customer's default (subscriptions.PaymentMethodOf).
	PaymentMethodID *uuid.UUID `json:"payment_method_id"`

	// Cancellation information
	EndReason  *EndReason `json:"end_reason"` // Who/what caused the subscription to end
	CanceledAt *time.Time `json:"canceled_at"`

	// DeletionScheduledAt is set when an NMI-backed cancellation defers the
	// rail-side delete until shortly before the paid period ends. While set,
	// the cancellation is reversible; the River finalizer clears it after
	// DeleteRecurringSubscription.
	DeletionScheduledAt *time.Time `json:"deletion_scheduled_at,omitempty"`
	// ProviderReadAt is when a read of its provider last settled this row; nil
	// while it still awaits its first provider read.
	ProviderReadAt *time.Time `json:"-"`
	// ProviderTerms are the terms its provider last stated; nil without.
	ProviderTerms *ProviderTerms `json:"-"`

	// RowVersion is the row version the image was read at (row_version): a
	// write of a column UpdateSubscriptionAt writes back advances it, and a
	// write from an older image is refused.
	RowVersion int64 `json:"-"`
	// loaded is the lifecycle state as read; decision names what changed it.
	loaded             Lifecycle
	loadedDunningState DunningState
	decision           string
	historyDecision    string
	// cancelReason is a staff member's or the system's reason for the cancel
	// being saved: its cancel decision keeps it (subscription_changes.reason).
	cancelReason string

	// Relationships
	Price         *Price         `json:"price,omitempty"`
	PaymentMethod *PaymentMethod `json:"payment_method,omitempty"`

	// Product relation for description
	Product *Product `json:"product,omitempty"`

	// TierChangeReceipt is the confirmed Solana plan change that replaced it,
	// answered again to a retried confirmation; nil otherwise.
	TierChangeReceipt *SolanaTierChangeReceipt `json:"-"`

	// RailState holds rail-specific state beyond RailSubscriptionID (e.g.
	// CCBill client_subacc, Solana subscriber_wallet / plan_created_at).
	RailState map[string]any `json:"-"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// CCBillSubacc returns the CCBill subaccount recorded in RailState, or "".
func (s *Subscription) CCBillSubacc() string {
	if s == nil || s.RailState == nil {
		return ""
	}
	v, _ := s.RailState["client_subacc"].(string)
	return v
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

	s.CancelAtPeriodEnd = false
	s.EndedAt = nil
	s.EndReason = nil
	s.CanceledAt = nil
	s.PriceID = price.ID
	s.ProductID = price.ProductID // Update product when price changes (upgrade/downgrade)
	s.AccessDurationHoursSnapshot, s.ProviderAccessDefaultSnapshot = price.AccessDurationHours, price.ProviderAccessDefault
	s.Status = StatusActive
	s.DunningState = nil
	s.decision = "paid_upgrade"

	return nil
}

// IsAwaitingMethod reports whether the subscription is past_due awaiting a new payment method.
func (s *Subscription) IsAwaitingMethod() bool {
	return s != nil && s.Status == StatusPastDue && s.DunningState != nil && *s.DunningState == DunningStateAwaitingMethod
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

	return nil
}

// Lifecycle is the state only a lifecycle decision may change. A decision is
// detected by comparing it, not by a counter: a routine write leaves it as
// it was, so it never makes a staff cancel decided on it stale.
type Lifecycle struct {
	status                 SubscriptionStatus
	cancelAtPeriodEnd      bool
	periodStart, periodEnd time.Time
	endReason              EndReason
	canceledAt, endedAt    time.Time
}

// Lifecycle is s's lifecycle state.
func (s *Subscription) Lifecycle() Lifecycle {
	f := Lifecycle{status: s.Status, cancelAtPeriodEnd: s.CancelAtPeriodEnd}
	if s.CurrentPeriodStartsAt != nil {
		f.periodStart = s.CurrentPeriodStartsAt.UTC()
	}
	if s.CurrentPeriodEndsAt != nil {
		f.periodEnd = s.CurrentPeriodEndsAt.UTC()
	}
	if s.EndReason != nil {
		f.endReason = *s.EndReason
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
	s.loaded, s.decision, s.historyDecision, s.cancelReason = s.Lifecycle(), "", "", ""
	s.RememberDunningState()
}

// RememberDunningState records the derived dunning_state as observed on read or
// after a saved phase transition.
func (s *Subscription) RememberDunningState() {
	if s.DunningState != nil {
		s.loadedDunningState = *s.DunningState
	} else {
		s.loadedDunningState = ""
	}
}

// StoppedBilling reports whether the lifecycle being saved ends a
// subscription that was live and not canceling when read: it left the live
// statuses or began canceling.
func (s *Subscription) StoppedBilling() bool {
	billing := func(f Lifecycle) bool { return f.status.Live() && !f.cancelAtPeriodEnd && f.canceledAt.IsZero() }
	return billing(s.loaded) && !billing(s.Lifecycle())
}

// LoadedStatus is the status as persisted when the lifecycle was remembered.
func (s *Subscription) LoadedStatus() SubscriptionStatus { return s.loaded.status }

// LoadedDunningState is the derived dunning_state as observed when the
// subscription was loaded.
func (s *Subscription) LoadedDunningState() DunningState { return s.loadedDunningState }

// LoadedCancelAtPeriodEnd is whether cancel_at_period_end was set when the
// lifecycle was remembered.
func (s *Subscription) LoadedCancelAtPeriodEnd() bool { return s.loaded.cancelAtPeriodEnd }

// LoadedPeriodEnd is the paid-through the row was read at.
func (s *Subscription) LoadedPeriodEnd() time.Time { return s.loaded.periodEnd }

// LifecycleChanged reports whether status, paid period or cancellation
// differ from what was read.
func (s *Subscription) LifecycleChanged() bool { return s.Lifecycle() != s.loaded }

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
// subscription's seats on PriceID: Amount in Currency's native units, every
// Hours or Months, accepted under Source.
type ProviderTerms struct {
	Source        string
	PriceID       uuid.UUID
	Amount        int64
	Currency      string
	Hours, Months int
}
