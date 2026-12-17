package subscriptionderive

import (
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
)

// resolveStage5 derives level-triggered outbound intents. Every IdempotencyKey
// is addressed solely by causal facts and boundaries — never by Now or
// row_version.
func resolveStage5(
	ci canonicalInput,
	st stage1State,
	_ stage2Result,
	out DerivedSubscription,
	rp railPolicy,
	providerConfirmedGone bool,
) []DesiredIntent {
	var intents []DesiredIntent

	// 1. provider_cancel: stop the remote schedule when canceled/ended.
	// A book never cancels at a provider. Staff triage book-only ends.
	if intent := deriveProviderCancelIntent(ci, st, out, rp, providerConfirmedGone); intent != nil {
		intents = append(intents, *intent)
	}

	// 2–4. Rail/policy-specific collection, pause, resume, and retry intents.
	intents = append(intents, rp.emitCollectionIntents(ci, st, out)...)

	// 5. psp_read_probe: unverified non-engine row or unread live import.
	if intent := derivePSPReadProbeIntent(ci, out, rp); intent != nil {
		intents = append(intents, *intent)
	}

	return intents
}

func deriveProviderCancelIntent(
	ci canonicalInput,
	st stage1State,
	out DerivedSubscription,
	rp railPolicy,
	providerConfirmedGone bool,
) *DesiredIntent {
	if (out.Status != models.StatusEnded && !out.CancelAtPeriodEnd) ||
		out.RailSubscriptionID == "" ||
		rp.isEngine() ||
		providerAlreadyGone(st) ||
		out.BookOnlyEnd ||
		isHistoricalBackfillEnd(ci, st, out) ||
		isCanceledFromProviderOnly(ci, st, out) ||
		isUnknownEndObservedActive(st, out) {
		return nil
	}
	anchor := cancelAnchorTime(ci, out)
	key := fmt.Sprintf("provider_cancel:%s:%s:%s", out.SubscriptionID, out.RailSubscriptionID, anchor.UTC().Format(time.RFC3339))
	if actionSucceededByKindOrKey(ci.actions, IntentProviderCancel, key) {
		return nil
	}
	dueAt := rp.deletionAnchor(ci, st, out, providerConfirmedGone)
	if dueAt == nil {
		dueAt = &anchor
	}
	reason := "subscription_canceled"
	if out.EndReason != nil {
		reason = string(*out.EndReason)
	}
	return &DesiredIntent{
		Kind:               IntentProviderCancel,
		IdempotencyKey:     key,
		DueAt:              dueAt,
		Reason:             reason,
		RailSubscriptionID: out.RailSubscriptionID,
	}
}

func derivePSPReadProbeIntent(ci canonicalInput, out DerivedSubscription, rp railPolicy) *DesiredIntent {
	if rp.isEngine() || out.RailSubscriptionID == "" ||
		(!out.UnverifiedRisk && (out.ProviderReadAt != nil || !out.Status.Live())) {
		return nil
	}
	probeReason := "unverified_risk"
	if out.ProviderReadAt == nil {
		probeReason = "unread_import"
	} else if out.EvidenceFloored {
		probeReason = "evidence_floored"
	}
	anchor := probeAnchorTime(ci, out)
	key := fmt.Sprintf("psp_read_probe:%s:%s:%s:%s", out.SubscriptionID, out.RailSubscriptionID, anchor.UTC().Format(time.RFC3339), probeReason)
	if actionSucceeded(ci.actions, IntentPSPReadProbe, key) {
		return nil
	}
	return &DesiredIntent{
		Kind:               IntentPSPReadProbe,
		IdempotencyKey:     key,
		Reason:             probeReason,
		RailSubscriptionID: out.RailSubscriptionID,
	}
}

func retryIntentKey(kind DesiredIntentKind, subID uuid.UUID, dunning *DerivedDunningCase) string {
	wakeSuffix := ""
	if dunning.WakeFactID != nil {
		wakeSuffix = ":w" + dunning.WakeFactID.String()
	}
	return fmt.Sprintf("%s:%s:%s:d%d:t%d%s",
		kind,
		subID,
		dunning.Due.UTC().Format(time.RFC3339),
		dunning.Declines,
		dunning.TransientDeclines,
		wakeSuffix,
	)
}

func providerAlreadyGone(st stage1State) bool {
	if st.latestObs == nil {
		return false
	}
	o := st.latestObs
	return o.Status == ObsStatusCanceled || o.Status == ObsStatusExpired || (o.Status == ObsStatusAbsent && o.ExhaustiveRoster)
}

func isHistoricalBackfillEnd(ci canonicalInput, st stage1State, out DerivedSubscription) bool {
	if out.Status != models.StatusEnded || out.CancelAtPeriodEnd {
		return false
	}
	if out.Dunning != nil && out.Dunning.TerminalOutcome != 0 {
		return false
	}
	if st.latestObs != nil {
		switch st.latestObs.Status {
		case ObsStatusActive, ObsStatusTrialing, ObsStatusPastDue:
			return false
		}
	}
	for _, a := range ci.actions {
		if a.Kind == IntentProviderCancel {
			return false
		}
	}
	hasBackfill := false
	for _, f := range ci.facts {
		switch f.Type {
		case FactCancelRequested:
			if f.Cancel != nil && f.Cancel.HistoricalBackfill {
				hasBackfill = true
			} else if f.Cancel == nil || !f.Cancel.ReasonOnly {
				return false
			}
		case FactReinstateRequested, FactResumeRequested:
			return false
		}
	}
	return hasBackfill
}

func isCanceledFromProviderOnly(ci canonicalInput, _ stage1State, out DerivedSubscription) bool {
	if out.CollectionPolicy != models.CollectionPolicyProvider {
		return false
	}
	if !out.CancelAtPeriodEnd && out.Status != models.StatusEnded {
		return false
	}
	if out.Dunning != nil && out.Dunning.TerminalOutcome != 0 {
		return false
	}
	if out.EndReason != nil && *out.EndReason == models.EndReasonChargeback {
		return false
	}
	for i := len(ci.facts) - 1; i >= 0; i-- {
		f := ci.facts[i]
		switch f.Type {
		case FactResumeRequested, FactReinstateRequested:
			return false
		case FactCancelRequested:
			switch f.Source {
			case "provider", "webhook", "roster", "probe", "history":
				return true
			default:
				return false
			}
		}
	}
	return false
}

// isUnknownEndObservedActive suppresses automatic provider_cancel (and
// deletion_scheduled_at) when a subscription ended with end_reason=unknown is
// observed actively billing (not paused) at the provider. Active remote
// schedules on unreasoned local ends require operator triage via
// drift.still_billing_canceled rather than automatic remote deletion; paused
// schedules are still cleaned up.
func isUnknownEndObservedActive(st stage1State, out DerivedSubscription) bool {
	if out.Status != models.StatusEnded || out.CancelAtPeriodEnd {
		return false
	}
	if out.EndReason != nil && *out.EndReason != models.EndReasonUnknown {
		return false
	}
	return st.latestObs != nil &&
		!st.latestObs.Paused &&
		(st.latestObs.Status == ObsStatusActive || st.latestObs.Status == ObsStatusTrialing || st.latestObs.Status == ObsStatusPastDue)
}

func actionSucceeded(actions []ActionFact, kind DesiredIntentKind, key string) bool {
	for _, a := range actions {
		if a.Kind == kind && a.IdempotencyKey == key && a.Status == "succeeded" {
			return true
		}
	}
	return false
}

func actionSucceededByKindOrKey(actions []ActionFact, kind DesiredIntentKind, key string) bool {
	for _, a := range actions {
		if a.Kind == kind && a.Status == "succeeded" && (a.IdempotencyKey == key || kind == IntentProviderCancel) {
			return true
		}
	}
	return false
}

func latestMethodWakeupFact(facts []Fact) *Fact {
	for i := len(facts) - 1; i >= 0; i-- {
		f := &facts[i]
		if (f.Type == FactPaymentMethodUpdated && f.PaymentMethod != nil && f.PaymentMethod.Replaced) ||
			f.Type == FactRecurringAgreementRestored {
			return f
		}
	}
	return nil
}

func cancelAnchorTime(ci canonicalInput, out DerivedSubscription) time.Time {
	if out.CanceledAt != nil && !out.CanceledAt.IsZero() {
		return out.CanceledAt.UTC()
	}
	if out.EndedAt != nil && !out.EndedAt.IsZero() {
		return out.EndedAt.UTC()
	}
	if out.CurrentPeriodEndsAt != nil && !out.CurrentPeriodEndsAt.IsZero() {
		return out.CurrentPeriodEndsAt.UTC()
	}
	return ci.in.CreatedAt.UTC()
}

func probeAnchorTime(ci canonicalInput, out DerivedSubscription) time.Time {
	if out.CurrentPeriodEndsAt != nil && !out.CurrentPeriodEndsAt.IsZero() {
		return out.CurrentPeriodEndsAt.UTC()
	}
	if out.ProviderReadAt != nil && !out.ProviderReadAt.IsZero() {
		return out.ProviderReadAt.UTC()
	}
	if out.StartedAt != nil && !out.StartedAt.IsZero() {
		return out.StartedAt.UTC()
	}
	return ci.in.CreatedAt.UTC()
}
