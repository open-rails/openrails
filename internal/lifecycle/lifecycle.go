// Package lifecycle is the subscription state machine: one pure function from
// (snapshot, event) to (next snapshot, effects). Nothing here reads a clock,
// a database or a provider. Callers load the row under its lock, apply one
// event, persist the next snapshot and carry out the effects in the same
// transaction.
//
// Rules the table encodes:
//   - only a payment fact extends the paid period or restores an unpaid one;
//     a subscription no source dated takes its first one from its provider's
//     read;
//   - only a decline fact, proof that NMI's schedule skipped the period, or
//     a provider read finding a renewal missed during a pause unpaid, opens
//     dunning;
//   - a clock reading alone moves a row to unverified, never further;
//   - access is kept through dunning and verification (the default policy);
//     only a confirmed outcome ends it.
package lifecycle

import (
	"errors"
	"fmt"
	"time"
)

// Status is a subscription's top-level lifecycle state.
type Status string

const (
	Active  Status = "active"
	PastDue Status = "past_due"
	Ended   Status = "ended"
)

// Live reports whether the subscription still bills or may bill.
func (s Status) Live() bool {
	return s == Active || s == PastDue
}

// SubStatus is the granular detail within Status (empty on Active).
type SubStatus string

const (
	SubRetrying         SubStatus = "retrying"
	SubAwaitingMethod   SubStatus = "awaiting_method"
	SubResumedBacklog   SubStatus = "resumed_backlog"
	SubIssuerDeferred   SubStatus = "issuer_deferred"
	SubUserCancel       SubStatus = "user_cancel"
	SubMerchantCancel   SubStatus = "merchant_cancel"
	SubDunningExhausted SubStatus = "dunning_exhausted"
	SubUnpaidCutoff     SubStatus = "unpaid_cutoff"
	SubProviderEnded    SubStatus = "provider_ended"
	SubChargeback       SubStatus = "chargeback"
	SubRefund           SubStatus = "refund"
	SubUpgrade          SubStatus = "upgrade"
	SubLegacyUnknown    SubStatus = "legacy_unknown"
)

// EndedSubStatus maps a CancelKind onto its canonical ended SubStatus.
func EndedSubStatus(k CancelKind) SubStatus {
	switch k {
	case CancelUser:
		return SubUserCancel
	case CancelMerchant:
		return SubMerchantCancel
	case CancelExpired:
		return SubDunningExhausted
	case CancelChargeback:
		return SubChargeback
	case CancelProvider:
		return SubProviderEnded
	case CancelKind("upgrade"):
		return SubUpgrade
	default:
		return SubLegacyUnknown
	}
}

// SyncStatus is whether OpenRails has confirmed the subscription against its PSP.
type SyncStatus string

const (
	SyncVerified    SyncStatus = "verified"
	SyncUnverified  SyncStatus = "unverified"
	SyncUnconfirmed SyncStatus = "unconfirmed"
)

func (s SyncStatus) verified() bool {
	return s == "" || s == SyncVerified
}

// Owner is who charges renewals and who retries declines.
type Owner string

const (
	// Engine: OpenRails charges and duns.
	Engine Owner = "engine"
	// NMISchedule: NMI's schedule charges; OpenRails duns every decline.
	NMISchedule Owner = "nmi_schedule"
	// Provider: Stripe Billing or CCBill charge and retry; OpenRails mirrors.
	Provider Owner = "provider"
)

// Snapshot is the part of a subscription the machine decides on.
type Snapshot struct {
	Status     Status
	SubStatus  SubStatus
	SyncStatus SyncStatus
	Owner      Owner
	// CancelAtPeriodEnd: a period-end cancellation is scheduled while the
	// subscription remains Active through PaidThrough; EndedAt is zero until
	// the period ends and PeriodEnded transitions it to Ended.
	CancelAtPeriodEnd bool
	// PaidThrough is the end of the last paid period (current_period_ends_at).
	PaidThrough time.Time
	// EndedAt is when an Ended subscription ended (zero while live or
	// awaiting period-end finalization).
	EndedAt time.Time
	// CancelKind records why an ended or period-end-canceling subscription
	// ends.
	CancelKind CancelKind
	// ProviderEnded: OpenRails ended the cancel at its provider (a final
	// cancel): no later charge restores it.
	ProviderEnded bool
}

// Bucket is the decline doctrine's answer (decline.Action).
type Bucket int

const (
	// Retry: ours or transient; keep the dunning schedule.
	Retry Bucket = iota
	// FixMethod: the customer's card needs fixing; stop charging until a new
	// one arrives, within the dunning window.
	FixMethod
	// NonRecoverable: the mandate is gone; cancel at the rail.
	NonRecoverable
)

// CancelKind is the recorded reason a subscription was canceled.
type CancelKind string

const (
	CancelUser       CancelKind = "user"
	CancelMerchant   CancelKind = "merchant"
	CancelChargeback CancelKind = "chargeback"
	CancelExpired    CancelKind = "expired"
	CancelProvider   CancelKind = "provider"
	CancelAbandoned  CancelKind = "abandoned"
	// CancelUnknown: the source recorded the end, not why. Like a lapse, a
	// later charge of its provider restores it.
	CancelUnknown CancelKind = "unknown"
)

// Event is one fact or command applied to a subscription.
type Event interface{ event() string }

// RenewalPaid is a payment fact for the period [PeriodStart, PeriodEnd).
type RenewalPaid struct {
	PeriodStart, PeriodEnd time.Time
	// KeepCanceled applies an accepted engine charge after a period-end cancel.
	KeepCanceled bool
}

// RenewalDeclined is a decline fact, observed at At, for the period starting
// at PeriodStart.
type RenewalDeclined struct {
	PeriodStart time.Time
	Bucket      Bucket
	At          time.Time
}

// RenewalSkipped is proof from NMI's records that its schedule passed the
// period starting at PeriodStart without charging it: OpenRails collects the
// period instead.
type RenewalSkipped struct{ PeriodStart time.Time }

// CollectionResumed is a renewal missed while OpenRails was not collecting,
// which a provider read newer than the pause found unpaid on a live
// schedule: the periods from PeriodStart to Due are passed over unbilled,
// and OpenRails collects the renewal due at Due.
type CollectionResumed struct{ PeriodStart, Due time.Time }

// Reinstate reactivates a canceled subscription with a paid period on an
// explicit decision (an operator override, a won dispute).
type Reinstate struct{ PeriodStart, PeriodEnd time.Time }

// MethodReplaced is the customer replacing the card of an awaiting subscription.
type MethodReplaced struct{}

// RecurringAgreementRestored confirms the existing card without replacing it.
type RecurringAgreementRestored struct{}

// DunningExhausted is the dunning schedule spent after real declines.
type DunningExhausted struct{ At time.Time }

// TerminalHeld is a terminal outcome (a non-recoverable decline or a spent
// schedule) the operator's kill switch or a missing certainty leg refused:
// nothing more is charged, nothing is canceled, access is kept.
type TerminalHeld struct{}

// ProviderConfirmedCurrent is the provider confirming an unverified
// subscription is alive while its paid period is still running. It restores
// the state and extends nothing.
type ProviderConfirmedCurrent struct{ At time.Time }

// PeriodStated is a provider read stating the period a subscription no
// source dated is in (an import's first read): its live schedule's current
// period, its last attempt approved. It grants the period and the row is
// active; a row with a paid period ignores it.
type PeriodStated struct{ PeriodStart, PeriodEnd time.Time }

// DunningStale is a dunning case whose window closed with no payment and no
// spent schedule (the charges could not run). Nothing is known, so the row is
// verified at the provider; access is kept.
type DunningStale struct{}

// RenewalOverdue is the clock passing PaidThrough with no fact for the next
// period. It is not evidence; it only asks the provider.
type RenewalOverdue struct{}

// NoticeDisputed is a provider's notice that newer evidence OpenRails holds
// contradicts, on clocks it cannot compare (a CCBill cancel dated before a
// reactivation it recorded). Nothing is known, so the row is verified at the
// provider and its answer decides; access is kept.
type NoticeDisputed struct{}

// ProviderCanceled is the provider confirming the subscription ended.
// PaidThrough is the end of the time paid for when the provider states it (a
// CCBill cancellation's expiry); zero when it states none. Lapse is an end
// that only stopped rebilling: its reactivation or next rebill restores it.
// Kind, when set, is the reason a host's book recorded for the end.
type ProviderCanceled struct {
	At, PaidThrough time.Time
	Lapse           bool
	Kind            CancelKind
}

// Cancel is a user, merchant or chargeback cancellation.
type Cancel struct {
	Kind CancelKind
	// Immediate ends access at At; otherwise access runs to PaidThrough.
	Immediate bool
	At        time.Time
}

// Resume reverses a period-end user or merchant cancellation (or lapse) inside
// the paid period. API resumes remain gated by subscriptions.Resumable;
// CCBill's UserReactivation uses Resume directly so a customer reactivation
// inside a paid period revives a staff (merchant) cancel as well.
type Resume struct{ At time.Time }

// PeriodEnded finalizes a scheduled period-end cancellation once PaidThrough
// has arrived.
type PeriodEnded struct{ At time.Time }

func (RenewalPaid) event() string      { return "renewal_paid" }
func (RenewalDeclined) event() string  { return "renewal_declined" }
func (RenewalSkipped) event() string   { return "renewal_skipped" }
func (MethodReplaced) event() string   { return "method_replaced" }
func (Reinstate) event() string        { return "reinstate" }
func (DunningExhausted) event() string { return "dunning_exhausted" }
func (TerminalHeld) event() string     { return "terminal_held" }
func (DunningStale) event() string     { return "dunning_stale" }
func (ProviderConfirmedCurrent) event() string {
	return "provider_confirmed_current"
}
func (PeriodStated) event() string     { return "period_stated" }
func (RenewalOverdue) event() string   { return "renewal_overdue" }
func (NoticeDisputed) event() string   { return "notice_disputed" }
func (ProviderCanceled) event() string { return "provider_canceled" }
func (Cancel) event() string           { return "cancel" }
func (Resume) event() string           { return "resume" }
func (PeriodEnded) event() string      { return "period_ended" }

func (RecurringAgreementRestored) event() string { return "recurring_agreement_restored" }

func (CollectionResumed) event() string { return "collection_resumed" }

// Name is the event's stable name for the transition log.
func Name(e Event) string { return e.event() }

// Effect is work the caller performs in the transition's transaction.
type Effect interface{ effect() string }

// GrantPeriod records paid access for the period; a zero Start is one no
// evidence dates.
type GrantPeriod struct{ Start, End time.Time }

// EndAccess ends renewal grace. Revoke also ends paid access, only for an
// explicit access revocation or reversal. Stopping billing preserves purchases.
type EndAccess struct {
	At     time.Time
	Revoke bool
}

// OpenDunning starts the dunning case for the unpaid period.
type OpenDunning struct{ PeriodStart time.Time }

// CloseDunning ends any dunning case (paid, canceled, awaiting the customer).
type CloseDunning struct{}

// QueueProviderCancel asks the provider to stop its schedule (durable intent).
type QueueProviderCancel struct{}

// ReopenAccess reopens access a period-end cancellation had bounded.
type ReopenAccess struct{}

// ProbeProvider reads the provider now to resolve an unverified row.
type ProbeProvider struct{}

// Notify tells the customer.
type Notify struct{ Kind NoticeKind }

// NoticeKind names a customer notification.
type NoticeKind string

const (
	NoticeStarted       NoticeKind = "subscription_started"
	NoticeRenewed       NoticeKind = "subscription_renewed"
	NoticePaymentFailed NoticeKind = "payment_method_failed"
	NoticeUpdateMethod  NoticeKind = "payment_method_update_required"
	NoticeCanceled      NoticeKind = "subscription_canceled"
	NoticeEnded         NoticeKind = "subscription_ended"
)

func (GrantPeriod) effect() string         { return "grant_period" }
func (EndAccess) effect() string           { return "end_access" }
func (OpenDunning) effect() string         { return "open_dunning" }
func (CloseDunning) effect() string        { return "close_dunning" }
func (QueueProviderCancel) effect() string { return "queue_provider_cancel" }
func (ReopenAccess) effect() string        { return "reopen_access" }
func (ProbeProvider) effect() string       { return "probe_provider" }
func (Notify) effect() string              { return "notify" }

var (
	// ErrIllegal is an event the state does not accept.
	ErrIllegal = errors.New("lifecycle: illegal transition")
	// ErrTerminal is a payment for a canceled subscription: record the money,
	// never reactivate; the charge goes to refund review.
	ErrTerminal = errors.New("lifecycle: payment for a canceled subscription")
	// ErrInvalid is an event with contradictory fields.
	ErrInvalid = errors.New("lifecycle: invalid event")
)

// Apply decides one event. A fact about a period that is already settled
// (stale or replayed) returns the snapshot unchanged with no effects.
func Apply(s Snapshot, e Event) (Snapshot, []Effect, error) {
	if s.SyncStatus == "" {
		s.SyncStatus = SyncVerified
	}
	switch ev := e.(type) {
	case RenewalPaid:
		if !ev.PeriodEnd.After(ev.PeriodStart) {
			return s, nil, invalid(e, "empty period")
		}
		if !ev.PeriodEnd.After(s.PaidThrough) {
			return s, nil, nil // already paid through this period
		}
		if s.Status == Ended || s.CancelAtPeriodEnd {
			if ev.KeepCanceled && s.Owner == Engine && (s.CancelKind == CancelUser || s.CancelKind == CancelMerchant) && (s.CancelAtPeriodEnd || !s.EndedAt.Before(s.PaidThrough)) {
				s.PaidThrough = ev.PeriodEnd
				s.SyncStatus = SyncVerified
				if s.Status == Ended && ev.PeriodEnd.After(s.EndedAt) {
					s.EndedAt = ev.PeriodEnd
				}
				return s, []Effect{GrantPeriod{ev.PeriodStart, ev.PeriodEnd}, CloseDunning{}, Notify{NoticeRenewed}}, nil
			}
			if s.CancelKind != CancelExpired && s.CancelKind != CancelUnknown && (s.Owner != Provider || s.CancelKind != CancelUser || s.ProviderEnded) {
				return s, nil, ErrTerminal
			}
			// A lapsed end, one no one recorded a reason for, or a member's
			// cancel at a provider that owns the schedule (a CCBill
			// reactivation), that the provider billed anyway: the payment
			// restores the subscription.
			s.Status, s.SubStatus, s.SyncStatus, s.CancelAtPeriodEnd, s.CancelKind, s.EndedAt, s.PaidThrough = Active, "", SyncVerified, false, "", time.Time{}, ev.PeriodEnd
			return s, []Effect{GrantPeriod{ev.PeriodStart, ev.PeriodEnd}, ReopenAccess{}, Notify{NoticeRenewed}}, nil
		}
		if !s.Status.Live() {
			return s, nil, illegal(s, e)
		}
		wasDunning := s.Status == PastDue || !s.SyncStatus.verified()
		s.Status, s.SubStatus, s.SyncStatus, s.PaidThrough = Active, "", SyncVerified, ev.PeriodEnd
		effects := []Effect{GrantPeriod{ev.PeriodStart, ev.PeriodEnd}}
		if wasDunning {
			effects = append(effects, CloseDunning{})
		}
		return s, append(effects, Notify{NoticeRenewed}), nil

	case RenewalDeclined:
		if !s.Status.Live() || s.CancelAtPeriodEnd {
			return s, nil, nil // a late decline never touches an ended or canceling row
		}
		if !ev.PeriodStart.Equal(s.PaidThrough) {
			return s, nil, nil // a decline for a period already paid or not yet due
		}
		if s.Owner == Provider {
			// The provider retries; the mirror only opens the dunning window
			// the access policy reads.
			var effects []Effect
			if s.Status != PastDue {
				effects = []Effect{OpenDunning{ev.PeriodStart}}
			}
			s.Status, s.SubStatus, s.SyncStatus = PastDue, SubRetrying, SyncVerified
			return s, effects, nil
		}
		switch ev.Bucket {
		case FixMethod:
			// Charging stops until the member adds a card; the dunning window
			// stays open, so the wait ends at exhaustion like any decline.
			if s.Status == PastDue && s.SubStatus == SubAwaitingMethod {
				return s, nil, nil
			}
			effects := []Effect{Notify{NoticeUpdateMethod}}
			if s.Status != PastDue {
				effects = append([]Effect{OpenDunning{ev.PeriodStart}}, effects...)
			}
			s.Status, s.SubStatus, s.SyncStatus = PastDue, SubAwaitingMethod, SyncVerified
			return s, effects, nil
		case NonRecoverable:
			end := s.PaidThrough
			if ev.At.After(end) {
				end = ev.At
			}
			s.Status, s.SubStatus, s.SyncStatus, s.CancelAtPeriodEnd, s.CancelKind, s.EndedAt = Ended, SubDunningExhausted, SyncVerified, false, CancelExpired, end
			return s, []Effect{CloseDunning{}, EndAccess{At: end}, QueueProviderCancel{}, Notify{NoticeEnded}}, nil
		default:
			effects := []Effect{Notify{NoticePaymentFailed}}
			if s.Status != PastDue {
				effects = append([]Effect{OpenDunning{ev.PeriodStart}}, effects...)
			}
			s.Status, s.SubStatus, s.SyncStatus = PastDue, SubRetrying, SyncVerified
			return s, effects, nil
		}

	case RenewalSkipped:
		// The period is due and unpaid, with no decline to tell the member of.
		if s.Owner != NMISchedule || s.CancelAtPeriodEnd || s.Status != Active || !ev.PeriodStart.Equal(s.PaidThrough) {
			return s, nil, nil
		}
		s.Status, s.SubStatus, s.SyncStatus = PastDue, SubRetrying, SyncVerified
		return s, []Effect{OpenDunning{ev.PeriodStart}}, nil

	case CollectionResumed:
		// Nothing was charged for the passed-over periods: the paid-through
		// moves to the renewal collected, with no paid period granted.
		if s.Owner == Provider || s.CancelAtPeriodEnd || s.Status != Active || !ev.PeriodStart.Equal(s.PaidThrough) || ev.Due.Before(s.PaidThrough) {
			return s, nil, nil
		}
		s.Status, s.SubStatus, s.SyncStatus, s.PaidThrough = PastDue, SubResumedBacklog, SyncVerified, ev.Due
		return s, []Effect{OpenDunning{ev.Due}}, nil

	case Reinstate:
		if (s.Status != Ended && !s.Status.Live()) || !ev.PeriodEnd.After(ev.PeriodStart) {
			return s, nil, illegal(s, e)
		}
		s.Status, s.SubStatus, s.SyncStatus, s.CancelAtPeriodEnd, s.CancelKind, s.EndedAt = Active, "", SyncVerified, false, "", time.Time{}
		if ev.PeriodEnd.After(s.PaidThrough) {
			s.PaidThrough = ev.PeriodEnd
		}
		return s, []Effect{GrantPeriod{ev.PeriodStart, ev.PeriodEnd}, ReopenAccess{}}, nil

	case MethodReplaced, RecurringAgreementRestored:
		if s.Status != PastDue || s.SubStatus != SubAwaitingMethod {
			return s, nil, nil
		}
		s.Status, s.SubStatus, s.SyncStatus = PastDue, SubRetrying, SyncVerified
		return s, []Effect{OpenDunning{s.PaidThrough}}, nil

	case DunningExhausted:
		if s.CancelAtPeriodEnd {
			return s, nil, nil // a scheduled period-end cancel keeps its decided cancel kind until period end
		}
		if !s.Status.Live() {
			return s, nil, illegal(s, e)
		}
		s.Status, s.SubStatus, s.SyncStatus, s.CancelAtPeriodEnd, s.CancelKind, s.EndedAt = Ended, SubDunningExhausted, SyncVerified, false, CancelExpired, ev.At
		return s, []Effect{CloseDunning{}, EndAccess{At: ev.At}, QueueProviderCancel{}, Notify{NoticeEnded}}, nil

	case TerminalHeld:
		if s.CancelAtPeriodEnd || !s.Status.Live() {
			return s, nil, nil
		}
		if s.Owner == Engine {
			if s.Status != PastDue {
				s.Status, s.SubStatus = PastDue, SubRetrying
			}
			s.SyncStatus = SyncVerified
			return s, []Effect{CloseDunning{}}, nil
		}
		s.SyncStatus = SyncUnverified
		return s, []Effect{CloseDunning{}, ProbeProvider{}}, nil

	case ProviderConfirmedCurrent:
		if s.SyncStatus.verified() || !s.Status.Live() || !s.PaidThrough.After(ev.At) {
			return s, nil, nil
		}
		s.Status, s.SubStatus, s.SyncStatus = Active, "", SyncVerified
		return s, nil, nil

	case PeriodStated:
		if !ev.PeriodEnd.After(ev.PeriodStart) {
			return s, nil, invalid(e, "empty period")
		}
		if s.Status != Active || !s.PaidThrough.IsZero() {
			return s, nil, nil
		}
		s.Status, s.SubStatus, s.SyncStatus, s.PaidThrough = Active, "", SyncVerified, ev.PeriodEnd
		return s, []Effect{GrantPeriod{ev.PeriodStart, ev.PeriodEnd}}, nil

	case DunningStale:
		if !s.Status.Live() || s.SubStatus == SubAwaitingMethod || !s.SyncStatus.verified() || s.CancelAtPeriodEnd {
			return s, nil, nil
		}
		if s.Owner == Engine {
			return s, nil, nil // the engine's own obligation stays with its due pass
		}
		s.SyncStatus = SyncUnverified
		return s, []Effect{CloseDunning{}, ProbeProvider{}}, nil

	case NoticeDisputed:
		if !s.Status.Live() || !s.SyncStatus.verified() || s.CancelAtPeriodEnd || s.Owner == Engine {
			return s, nil, nil // unverified already waits on its read; a decided period-end cancel stands
		}
		s.SyncStatus = SyncUnverified
		return s, []Effect{CloseDunning{}, ProbeProvider{}}, nil

	case RenewalOverdue:
		if s.Status != Active || !s.SyncStatus.verified() || s.CancelAtPeriodEnd || s.Owner == Engine {
			return s, nil, nil // the engine's due pass owns its own renewals
		}
		s.SyncStatus = SyncUnverified
		return s, []Effect{ProbeProvider{}}, nil

	case ProviderCanceled:
		if !s.Status.Live() {
			return s, nil, nil
		}
		var effects []Effect
		if ev.PaidThrough.After(s.PaidThrough) && ev.PaidThrough.After(ev.At) {
			// The provider sold time this row has not recorded: it is kept.
			start := s.PaidThrough
			if start.IsZero() {
				start = ev.At
			}
			effects = append(effects, GrantPeriod{start, ev.PaidThrough})
			s.PaidThrough = ev.PaidThrough
		}
		end := ev.At
		if s.PaidThrough.After(end) {
			end = s.PaidThrough // what was paid for is kept
		}
		kind := CancelProvider
		if ev.Lapse {
			kind = CancelExpired
		}
		if ev.Kind != "" {
			kind = ev.Kind
		} else if s.CancelAtPeriodEnd && s.CancelKind != "" && s.CancelKind != CancelProvider && s.CancelKind != CancelUnknown {
			// Preserve the previously decided cancel kind (e.g. user/merchant)
			// when the provider confirms the scheduled period-end cancellation.
			kind = s.CancelKind
		}
		s.Status, s.SubStatus, s.SyncStatus, s.CancelAtPeriodEnd, s.CancelKind, s.EndedAt = Ended, EndedSubStatus(kind), SyncVerified, false, kind, end
		return s, append(effects, CloseDunning{}, EndAccess{At: end}, Notify{NoticeEnded}), nil

	case Cancel:
		if ev.Kind == "" {
			return s, nil, invalid(e, "cancel kind required")
		}
		if s.Status == Ended {
			// A later immediate cancel (a chargeback, a merchant revoke) ends
			// paid access now; otherwise the first decided cancel stands. Its
			// kind replaces the recorded one unless it is a lapse, which would
			// make a decided end revivable, or the end is a chargeback's.
			if ev.Immediate || ev.Kind == CancelChargeback {
				if ev.Kind != CancelExpired && s.CancelKind != CancelChargeback {
					s.CancelKind = ev.Kind
					s.SubStatus = EndedSubStatus(ev.Kind)
				}
				if s.EndedAt.After(ev.At) {
					s.EndedAt = ev.At
				}
				s.SyncStatus = SyncVerified
				return s, []Effect{EndAccess{At: ev.At, Revoke: true}}, nil
			}
			return s, nil, nil
		}
		if !s.Status.Live() {
			return s, nil, illegal(s, e)
		}
		if s.CancelAtPeriodEnd {
			// Already scheduled to cancel at period end. An immediate revoke
			// or chargeback ends it now; otherwise the first decided cancel
			// stands.
			if ev.Immediate || ev.Kind == CancelChargeback {
				if ev.Kind != CancelExpired && s.CancelKind != CancelChargeback {
					s.CancelKind = ev.Kind
				}
				s.Status, s.SubStatus, s.SyncStatus, s.CancelAtPeriodEnd, s.EndedAt = Ended, EndedSubStatus(s.CancelKind), SyncVerified, false, ev.At
				return s, []Effect{CloseDunning{}, EndAccess{At: ev.At, Revoke: true}, QueueProviderCancel{}, Notify{NoticeEnded}}, nil
			}
			return s, nil, nil
		}
		if s.Status == Active && s.SyncStatus.verified() && !ev.Immediate && ev.Kind != CancelChargeback && s.PaidThrough.After(ev.At) {
			// Period-end cancellation of an active subscription: stays active
			// with cancel_at_period_end = true until PaidThrough. EndedAt
			// remains unset and NoticeEnded is deferred until PeriodEnded.
			s.Status, s.SubStatus, s.SyncStatus, s.CancelAtPeriodEnd, s.CancelKind, s.EndedAt = Active, "", SyncVerified, true, ev.Kind, time.Time{}
			return s, []Effect{CloseDunning{}, EndAccess{At: s.PaidThrough, Revoke: false}, QueueProviderCancel{}, Notify{NoticeCanceled}}, nil
		}
		end := ev.At
		if !ev.Immediate && ev.Kind != CancelChargeback && s.PaidThrough.After(end) {
			end = s.PaidThrough
		}
		s.Status, s.SubStatus, s.SyncStatus, s.CancelAtPeriodEnd, s.CancelKind, s.EndedAt = Ended, EndedSubStatus(ev.Kind), SyncVerified, false, ev.Kind, end
		return s, []Effect{CloseDunning{}, EndAccess{At: end, Revoke: ev.Immediate || ev.Kind == CancelChargeback}, QueueProviderCancel{}, Notify{NoticeEnded}}, nil

	case Resume:
		resumable := s.CancelKind == CancelUser || s.CancelKind == CancelMerchant || s.CancelKind == CancelExpired || s.CancelKind == CancelUnknown
		if ((s.Status == Active && s.CancelAtPeriodEnd) || (s.Status == Ended && !s.EndedAt.Before(s.PaidThrough))) &&
			resumable && s.PaidThrough.After(ev.At) {
			s.Status, s.SubStatus, s.SyncStatus, s.CancelAtPeriodEnd, s.CancelKind, s.EndedAt = Active, "", SyncVerified, false, "", time.Time{}
			return s, []Effect{ReopenAccess{}}, nil
		}
		return s, nil, illegal(s, e)

	case PeriodEnded:
		if ev.At.IsZero() {
			return s, nil, invalid(e, "decision instant required")
		}
		if !s.CancelAtPeriodEnd || s.Status != Active {
			return s, nil, nil
		}
		if s.PaidThrough.IsZero() || s.PaidThrough.After(ev.At) {
			return s, nil, nil
		}
		end := s.PaidThrough
		s.Status, s.SubStatus, s.SyncStatus, s.CancelAtPeriodEnd, s.EndedAt = Ended, EndedSubStatus(s.CancelKind), SyncVerified, false, end
		return s, []Effect{CloseDunning{}, EndAccess{At: end, Revoke: false}, Notify{NoticeEnded}}, nil
	}
	return s, nil, fmt.Errorf("%w: unknown event %T", ErrInvalid, e)
}

func illegal(s Snapshot, e Event) error {
	return fmt.Errorf("%w: %s from %s", ErrIllegal, e.event(), s.Status)
}

func invalid(e Event, why string) error {
	return fmt.Errorf("%w: %s: %s", ErrInvalid, e.event(), why)
}
