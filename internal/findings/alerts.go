package findings

import (
	"time"

	"github.com/open-rails/openrails/internal/db/gen"
)

// DigestWindow is how long an episode's alert waits once pending, gathering
// its records: a pass that finds a thousand records of one cause sends one
// alert naming them all.
const DigestWindow = 2 * time.Minute

// AlertDecision is what the alert sweep does with a finding whose alert is
// due.
type AlertDecision struct {
	// Send queues the episode's alert to Channel.
	Send    bool
	Channel Alert
	// Claim records the episode (and its severity) as alerted, sent or not.
	Claim bool
	// CarryAck acknowledges the episode as its flapped predecessor was.
	CarryAck bool
	// PendingAt keeps the alert pending until then (a snooze's end); nil
	// settles it.
	PendingAt *time.Time
}

// DecideAlert decides a finding's pending alert at now: an open finding that
// needs a person alerts once per episode, and again only when its severity
// grows; an acknowledged episode, a quiet channel and a flap (an episode
// opening within its type's Hold of the end of one that alerted) claim it
// silently; a snoozed one waits for its snooze to end. Findings of one
// subject alert once per group (type and PSP) while one stays open:
// groupSeverity is the gravest another open one of the group claimed its
// episode at ("" when none did), and only a graver one alerts again.
func DecideAlert(f gen.BillingReconciliationFinding, groupSeverity string, now time.Time) AlertDecision {
	spec, ok := Lookup(f.FindingType)
	if !ok || spec.Class == ClassInfo || f.Status != StatusRequiresReview {
		return AlertDecision{}
	}
	if f.NotifiedEpisode != nil && *f.NotifiedEpisode == f.Episode &&
		(f.NotifiedSeverity == nil || SeverityRank(f.Severity) >= SeverityRank(*f.NotifiedSeverity)) {
		return AlertDecision{}
	}
	if Snoozed(f, now) {
		until := *f.SnoozedUntil
		return AlertDecision{PendingAt: &until}
	}
	if f.AcknowledgedEpisode != nil && *f.AcknowledgedEpisode == f.Episode {
		return AlertDecision{Claim: true}
	}
	if spec.Hold > 0 && f.PreviousResolvedAt != nil && f.NotifiedEpisode != nil && *f.NotifiedEpisode == f.Episode-1 &&
		f.OpenedAt.Sub(*f.PreviousResolvedAt) < spec.Hold {
		return AlertDecision{Claim: true, CarryAck: f.AcknowledgedEpisode != nil && *f.AcknowledgedEpisode == f.Episode-1}
	}
	if spec.Alert == AlertNone || spec.Cause == CauseSubject && groupSeverity != "" && SeverityRank(f.Severity) >= SeverityRank(groupSeverity) {
		return AlertDecision{Claim: true}
	}
	return AlertDecision{Send: true, Channel: spec.Alert, Claim: true}
}

// Snoozed reports whether f's episode is snoozed at now: until its snooze
// ends, unless the episode grew graver than it was when snoozed.
func Snoozed(f gen.BillingReconciliationFinding, now time.Time) bool {
	return f.SnoozedUntil != nil && f.SnoozedUntil.After(now) && f.SnoozedEpisode != nil && *f.SnoozedEpisode == f.Episode &&
		(f.SnoozedSeverity == nil || SeverityRank(f.Severity) >= SeverityRank(*f.SnoozedSeverity))
}

// Acknowledged reports whether f's current episode is acknowledged.
func Acknowledged(f gen.BillingReconciliationFinding) bool {
	return f.AcknowledgedEpisode != nil && *f.AcknowledgedEpisode == f.Episode
}
