package models

import (
	"fmt"
	"time"

	"github.com/google/uuid"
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

// SubscriptionSubStatus holds granular detail within Status (nil on active).
type SubscriptionSubStatus string

const (
	SubStatusRetrying         SubscriptionSubStatus = "retrying"
	SubStatusAwaitingMethod   SubscriptionSubStatus = "awaiting_method"
	SubStatusResumedBacklog   SubscriptionSubStatus = "resumed_backlog"
	SubStatusIssuerDeferred   SubscriptionSubStatus = "issuer_deferred"
	SubStatusUserCancel       SubscriptionSubStatus = "user_cancel"
	SubStatusMerchantCancel   SubscriptionSubStatus = "merchant_cancel"
	SubStatusDunningExhausted SubscriptionSubStatus = "dunning_exhausted"
	SubStatusUnpaidCutoff     SubscriptionSubStatus = "unpaid_cutoff"
	SubStatusProviderEnded    SubscriptionSubStatus = "provider_ended"
	SubStatusChargeback       SubscriptionSubStatus = "chargeback"
	SubStatusRefund           SubscriptionSubStatus = "refund"
	SubStatusUpgrade          SubscriptionSubStatus = "upgrade"
	SubStatusLegacyUnknown    SubscriptionSubStatus = "legacy_unknown"
)

// EndedSubStatusForCancelType maps a CancelType onto its canonical ended sub_status.
func EndedSubStatusForCancelType(ct CancelType) SubscriptionSubStatus {
	switch ct {
	case CancelTypeUser:
		return SubStatusUserCancel
	case CancelTypeMerchant:
		return SubStatusMerchantCancel
	case CancelTypeExpired:
		return SubStatusDunningExhausted
	case CancelTypeChargeback:
		return SubStatusChargeback
	case CancelTypeUpgrade:
		return SubStatusUpgrade
	case CancelTypeProvider:
		return SubStatusProviderEnded
	default:
		return SubStatusLegacyUnknown
	}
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

// CancelFinal reports a canceled or period-end-canceling subscription no resume
// undoes: a merchant's cancel (account deletion included), a chargeback's, one
// its provider confirmed, a start that never paid, or one OpenRails ended at
// its provider.
func (s *Subscription) CancelFinal() bool {
	if s == nil || (s.Status != StatusEnded && !s.CancelAtPeriodEnd) {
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

// ProviderConfirmedNote begins the cancel reason an end its provider
// confirmed records.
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
	// Pending is its own pending change; nil without.
	Pending *ScheduledChange `json:"-"`
	// ScheduledChange is the change served on the wire: Pending, else a price
	// migration's move; loaded only by the readers that serve it.
	ScheduledChange *ScheduledChange `json:"-"`
	// Items are the subscription's live recurring items (primary + add-ons),
	// batch-loaded by view readers.
	Items []SubscriptionItem `json:"-"`

	// Quantity is the seats each period bills: set only for a per-seat price,
	// on an engine NMI or Stripe subscription.
	Quantity *int `json:"quantity"`

	// AccessDurationHoursSnapshot is the accepted access duration for this paid phase.
	// nil has no scheduled expiry; changing price does not change past promises.
	AccessDurationHoursSnapshot   *int `json:"access_duration_hours_snapshot"`
	ProviderAccessDefaultSnapshot bool `json:"provider_access_default_snapshot"`

	Status            SubscriptionStatus     `json:"status"`
	SubStatus         *SubscriptionSubStatus `json:"sub_status"`
	SyncStatus        SyncStatus             `json:"sync_status"`
	CancelAtPeriodEnd bool                   `json:"cancel_at_period_end"`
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
	CancelType *CancelType `json:"cancel_type"` // Who/what caused cancellation
	CanceledAt *time.Time  `json:"canceled_at"`

	// DeletionScheduledAt is set when an NMI-backed cancellation defers the
	// rail-side delete until shortly before the paid period ends. While set,
	// the cancellation is reversible; the River finalizer clears it after
	// DeleteRecurringSubscription.
	DeletionScheduledAt *time.Time `json:"deletion_scheduled_at,omitempty"`
	// ProviderEndedAt is when OpenRails ended the subscription at its provider
	// ahead of its paid period's end: set, the cancel is final. Written only by
	// MarkSubscriptionProviderEnded; a row leaving canceled drops it.
	ProviderEndedAt *time.Time `json:"provider_ended_at,omitempty"`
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
	loaded          Lifecycle
	decision        string
	historyDecision string
	// cancelReason is a staff member's or the system's reason for the cancel
	// being saved: its cancel decision keeps it (mrr_log).
	cancelReason string

	// Relationships
	Price         *Price         `json:"price,omitempty"`
	PaymentMethod *PaymentMethod `json:"payment_method,omitempty"`

	// Product relation for description
	Product *Product `json:"product,omitempty"`

	// ProviderOrderRef is the order the first sale of an NMI schedule
	// OpenRails enrolled carried; "" for any other subscription.
	ProviderOrderRef string `json:"-"`
	// TierChangeReceipt is the confirmed Solana plan change that replaced it,
	// answered again to a retried confirmation; nil otherwise.
	TierChangeReceipt *SolanaTierChangeReceipt `json:"-"`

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

	s.CancelAtPeriodEnd = false
	s.EndedAt = nil
	s.CancelType = nil
	s.CanceledAt = nil
	s.ProviderEndedAt = nil
	s.PriceID = price.ID
	s.ProductID = price.ProductID // Update product when price changes (upgrade/downgrade)
	s.AccessDurationHoursSnapshot, s.ProviderAccessDefaultSnapshot = price.AccessDurationHours, price.ProviderAccessDefault
	s.Status = StatusActive
	s.SubStatus = nil
	s.SyncStatus = SyncStatusVerified
	s.decision = "paid_upgrade"

	return nil
}

// IsAwaitingMethod reports whether the subscription is past_due awaiting a new payment method.
func (s *Subscription) IsAwaitingMethod() bool {
	return s != nil && s.Status == StatusPastDue && s.SubStatus != nil && *s.SubStatus == SubStatusAwaitingMethod
}

// IsUnverified reports whether the subscription is not yet verified against its provider.
func (s *Subscription) IsUnverified() bool {
	return s != nil && s.SyncStatus != "" && s.SyncStatus != SyncStatusVerified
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
	subStatus              SubscriptionSubStatus
	syncStatus             SyncStatus
	cancelAtPeriodEnd      bool
	periodStart, periodEnd time.Time
	cancelType             CancelType
	canceledAt, endedAt    time.Time
}

// Lifecycle is s's lifecycle state.
func (s *Subscription) Lifecycle() Lifecycle {
	syncStatus := s.SyncStatus
	if syncStatus == "" {
		syncStatus = SyncStatusVerified
	}
	f := Lifecycle{status: s.Status, syncStatus: syncStatus, cancelAtPeriodEnd: s.CancelAtPeriodEnd}
	if s.SubStatus != nil {
		f.subStatus = *s.SubStatus
	}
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
	s.loaded, s.decision, s.historyDecision, s.cancelReason = s.Lifecycle(), "", "", ""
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

// LoadedSubStatus is the sub_status as persisted when the lifecycle was remembered.
func (s *Subscription) LoadedSubStatus() SubscriptionSubStatus { return s.loaded.subStatus }

// LoadedSyncStatus is the sync_status as persisted when the lifecycle was remembered.
func (s *Subscription) LoadedSyncStatus() SyncStatus { return s.loaded.syncStatus }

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
