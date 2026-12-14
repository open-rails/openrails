package subscriptionderive

import (
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
)

// resolveStage5 derives level-triggered outbound intents and causal customer
// notifications. Every IdempotencyKey is addressed solely by causal facts and
// boundaries — never by Now or row_version.
func resolveStage5(ci canonicalInput, st stage1State, s2 stage2Result, out DerivedSubscription) ([]DesiredIntent, []DesiredNotification) {
	var intents []DesiredIntent

	// 1. provider_cancel: stop the remote schedule when canceled/ended and not
	// already confirmed gone at the provider. Subscriptions imported already
	// ended are reconciled via operator drift actions, never auto-canceled.
	if (out.Status == models.StatusEnded || out.CancelAtPeriodEnd) &&
		out.RailSubscriptionID != "" &&
		out.CollectionPolicy != models.CollectionPolicyEngine &&
		!providerAlreadyGone(st) &&
		!isEndedFromImportOnly(ci, st, out) &&
		!isHistoricalBackfillEnd(ci, st, out) &&
		!isCanceledFromProviderOnly(ci, st, out) {
		anchor := cancelAnchorTime(ci, out)
		key := fmt.Sprintf("provider_cancel:%s:%s:%s", out.SubscriptionID, out.RailSubscriptionID, anchor.UTC().Format(time.RFC3339))
		if !actionSucceededByKindOrKey(ci.actions, IntentProviderCancel, key) {
			var dueAt *time.Time
			if out.DeletionScheduledAt != nil {
				dueAt = cloneTimePtr(out.DeletionScheduledAt)
			} else {
				dueAt = &anchor
			}
			reason := "subscription_canceled"
			if out.EndReason != nil {
				reason = string(*out.EndReason)
			}
			intents = append(intents, DesiredIntent{
				Kind:               IntentProviderCancel,
				IdempotencyKey:     key,
				DueAt:              dueAt,
				Reason:             reason,
				RailSubscriptionID: out.RailSubscriptionID,
			})
		}
	}

	// 2. nmi_schedule_pause (pause & resume).
	if out.Rail == models.RailNMI &&
		out.CollectionPolicy == models.CollectionPolicyNMISchedule &&
		out.RailSubscriptionID != "" &&
		out.Status.Live() && !out.CancelAtPeriodEnd {
		obsPaused := st.latestObs != nil && st.latestObs.Paused
		if out.Status == models.StatusPastDue && out.Dunning != nil && out.Dunning.Wait == collection.WaitPaymentMethod && !obsPaused {
			pauseAnchor := out.Dunning.Due.UTC().Format(time.RFC3339)
			if out.Dunning.TriggerAttemptID != nil {
				pauseAnchor = out.Dunning.TriggerAttemptID.String()
			}
			key := fmt.Sprintf("nmi_schedule_pause:pause:%s:%s:%s", out.SubscriptionID, out.RailSubscriptionID, pauseAnchor)
			if !actionSucceeded(ci.actions, IntentNMISchedulePause, key) {
				intents = append(intents, DesiredIntent{
					Kind:               IntentNMISchedulePause,
					IdempotencyKey:     key,
					Pause:              true,
					Reason:             "awaiting_payment_method",
					RailSubscriptionID: out.RailSubscriptionID,
				})
			}
		} else if obsPaused && (out.Dunning == nil || out.Dunning.Wait != collection.WaitPaymentMethod) {
			if wakeFact := latestMethodWakeupFact(ci.facts); wakeFact != nil {
				key := fmt.Sprintf("nmi_schedule_pause:resume:%s:%s:%s", out.SubscriptionID, out.RailSubscriptionID, wakeFact.ID)
				if !actionSucceeded(ci.actions, IntentNMISchedulePause, key) {
					intents = append(intents, DesiredIntent{
						Kind:               IntentNMISchedulePause,
						IdempotencyKey:     key,
						Pause:              false,
						Reason:             "payment_method_replaced",
						RailSubscriptionID: out.RailSubscriptionID,
					})
				}
			}
		}
	}

	// 3. manual_rebill: NMI dunning retry outside the 72h cutoff.
	if out.CollectionPolicy == models.CollectionPolicyNMISchedule &&
		out.Status == models.StatusPastDue &&
		!out.CancelAtPeriodEnd &&
		out.Dunning != nil && out.Dunning.Open &&
		out.Dunning.Wait == collection.WaitNone &&
		out.Dunning.NextAttemptAt != nil &&
		!out.Dunning.UnknownCycle {
		wakeSuffix := ""
		if out.Dunning.WakeFactID != nil {
			wakeSuffix = ":w" + out.Dunning.WakeFactID.String()
		}
		key := fmt.Sprintf("manual_rebill:%s:%s:d%d:t%d%s",
			out.SubscriptionID,
			out.Dunning.Due.UTC().Format(time.RFC3339),
			out.Dunning.Declines,
			out.Dunning.TransientDeclines,
			wakeSuffix,
		)
		if !actionSucceeded(ci.actions, IntentManualRebill, key) {
			intents = append(intents, DesiredIntent{
				Kind:               IntentManualRebill,
				IdempotencyKey:     key,
				DueAt:              cloneTimePtr(out.Dunning.NextAttemptAt),
				Reason:             "nmi_dunning_retry",
				RailSubscriptionID: out.RailSubscriptionID,
			})
		}
	}

	// 4. subscription_collection / solana_pull: engine renewals and retries.
	if out.CollectionPolicy == models.CollectionPolicyEngine && out.Status.Live() && !out.CancelAtPeriodEnd {
		kind := IntentSubscriptionCollection
		if out.Rail == models.RailSolana {
			kind = IntentSolanaPull
		}
		switch out.Status {
		case models.StatusActive:
			if out.CurrentPeriodEndsAt != nil && !out.CurrentPeriodEndsAt.After(ci.now) {
				due := out.CurrentPeriodEndsAt.UTC()
				key := fmt.Sprintf("%s:%s:%s:d0:t0", kind, out.SubscriptionID, due.Format(time.RFC3339))
				if !actionSucceeded(ci.actions, kind, key) {
					intents = append(intents, DesiredIntent{
						Kind:               kind,
						IdempotencyKey:     key,
						DueAt:              &due,
						Reason:             "engine_renewal_due",
						RailSubscriptionID: out.RailSubscriptionID,
					})
				}
			}
		case models.StatusPastDue:
			if out.Dunning != nil && out.Dunning.Open && out.Dunning.Wait == collection.WaitNone && out.Dunning.NextAttemptAt != nil && !out.Dunning.UnknownCycle {
				wakeSuffix := ""
				if out.Dunning.WakeFactID != nil {
					wakeSuffix = ":w" + out.Dunning.WakeFactID.String()
				}
				key := fmt.Sprintf("%s:%s:%s:d%d:t%d%s",
					kind,
					out.SubscriptionID,
					out.Dunning.Due.UTC().Format(time.RFC3339),
					out.Dunning.Declines,
					out.Dunning.TransientDeclines,
					wakeSuffix,
				)
				if !actionSucceeded(ci.actions, kind, key) {
					intents = append(intents, DesiredIntent{
						Kind:               kind,
						IdempotencyKey:     key,
						DueAt:              cloneTimePtr(out.Dunning.NextAttemptAt),
						Reason:             "engine_dunning_retry",
						RailSubscriptionID: out.RailSubscriptionID,
					})
				}
			}
		}
	}

	// 5. psp_read_probe: unverified non-engine row or unread live import.
	if out.CollectionPolicy != models.CollectionPolicyEngine && out.RailSubscriptionID != "" &&
		(out.UnverifiedRisk || (out.ProviderReadAt == nil && out.Status.Live())) {
		probeReason := "unverified_risk"
		if out.ProviderReadAt == nil {
			probeReason = "unread_import"
		} else if out.EvidenceFloored {
			probeReason = "evidence_floored"
		}
		anchor := probeAnchorTime(ci, out)
		key := fmt.Sprintf("psp_read_probe:%s:%s:%s:%s", out.SubscriptionID, out.RailSubscriptionID, anchor.UTC().Format(time.RFC3339), probeReason)
		if !actionSucceeded(ci.actions, IntentPSPReadProbe, key) {
			intents = append(intents, DesiredIntent{
				Kind:               IntentPSPReadProbe,
				IdempotencyKey:     key,
				Reason:             probeReason,
				RailSubscriptionID: out.RailSubscriptionID,
			})
		}
	}

	notifications := deriveCausalNotifications(ci, s2, out)
	return intents, notifications
}

func deriveCausalNotifications(ci canonicalInput, s2 stage2Result, out DerivedSubscription) []DesiredNotification {
	var notices []DesiredNotification

	if out.StartedAt != nil && hasFactType(ci.facts, FactOpeningAgreement) {
		notices = append(notices, DesiredNotification{
			EventType:      models.NotificationSubscriptionStarted,
			IdempotencyKey: fmt.Sprintf("notify:%s:%s:%s", models.NotificationSubscriptionStarted, out.SubscriptionID, out.StartedAt.UTC().Format(time.RFC3339)),
			OccurredAt:     out.StartedAt.UTC(),
			Reason:         "opening_agreement",
		})
	}

	// Latest renewal notification for payment-backed spans past the initial period.
	var latestRenewal *PaidSpan
	paymentSpanCount := 0
	for i := range s2.spans {
		sp := &s2.spans[i]
		if sp.FromPayment {
			paymentSpanCount++
			if paymentSpanCount > 1 {
				latestRenewal = sp
			}
		}
	}
	if latestRenewal != nil && out.Status.Live() {
		notices = append(notices, DesiredNotification{
			EventType:      models.NotificationSubscriptionRenewed,
			IdempotencyKey: fmt.Sprintf("notify:%s:%s:%s", models.NotificationSubscriptionRenewed, out.SubscriptionID, latestRenewal.End.UTC().Format(time.RFC3339)),
			OccurredAt:     latestRenewal.EvidenceAt.UTC(),
			Reason:         latestRenewal.Source,
		})
	}

	switch {
	case out.Status == models.StatusPastDue && out.Dunning != nil && out.Dunning.Wait == collection.WaitPaymentMethod:
		at := out.Dunning.Due
		if out.Dunning.DeclinedAt != nil {
			at = *out.Dunning.DeclinedAt
		}
		notices = append(notices, DesiredNotification{
			EventType:      models.NotificationPaymentMethodUpdateRequired,
			IdempotencyKey: fmt.Sprintf("notify:%s:%s:%s", models.NotificationPaymentMethodUpdateRequired, out.SubscriptionID, out.Dunning.Due.UTC().Format(time.RFC3339)),
			OccurredAt:     at.UTC(),
			Reason:         "awaiting_method",
		})
	case out.Status == models.StatusPastDue && out.Dunning != nil && out.Dunning.Declines > 0 && out.Dunning.DeclinedAt != nil:
		notices = append(notices, DesiredNotification{
			EventType:      models.NotificationPaymentMethodFailed,
			IdempotencyKey: fmt.Sprintf("notify:%s:%s:%s:d%d", models.NotificationPaymentMethodFailed, out.SubscriptionID, out.Dunning.Due.UTC().Format(time.RFC3339), out.Dunning.Declines),
			OccurredAt:     out.Dunning.DeclinedAt.UTC(),
			Reason:         "renewal_declined",
		})
	case out.Status == models.StatusActive && out.CancelAtPeriodEnd && out.CanceledAt != nil:
		reason := ""
		if out.EndReason != nil {
			reason = string(*out.EndReason)
		}
		notices = append(notices, DesiredNotification{
			EventType:      models.NotificationSubscriptionCanceled,
			IdempotencyKey: fmt.Sprintf("notify:%s:%s:%s", models.NotificationSubscriptionCanceled, out.SubscriptionID, out.CanceledAt.UTC().Format(time.RFC3339)),
			OccurredAt:     out.CanceledAt.UTC(),
			Reason:         reason,
		})
	case out.Status == models.StatusEnded && out.EndedAt != nil:
		reason := ""
		if out.EndReason != nil {
			reason = string(*out.EndReason)
		}
		notices = append(notices, DesiredNotification{
			EventType:      models.NotificationSubscriptionEnded,
			IdempotencyKey: fmt.Sprintf("notify:%s:%s:%s", models.NotificationSubscriptionEnded, out.SubscriptionID, out.EndedAt.UTC().Format(time.RFC3339)),
			OccurredAt:     out.EndedAt.UTC(),
			Reason:         reason,
		})
	}

	return notices
}

func providerAlreadyGone(st stage1State) bool {
	if st.latestObs == nil {
		return false
	}
	o := st.latestObs
	return o.Status == ObsStatusCanceled || o.Status == ObsStatusExpired || (o.Status == ObsStatusAbsent && o.ExhaustiveRoster)
}

func isEndedFromImportOnly(ci canonicalInput, st stage1State, out DerivedSubscription) bool {
	if out.Status != models.StatusEnded || out.CancelAtPeriodEnd || !st.hasImport || st.importStatus != models.StatusEnded {
		return false
	}
	if out.Dunning != nil && out.Dunning.TerminalOutcome != 0 {
		return false
	}
	for _, f := range ci.facts {
		switch f.Type {
		case FactCancelRequested, FactReinstateRequested, FactResumeRequested:
			return false
		}
	}
	return true
}

// isHistoricalBackfillEnd reports whether a pre-0009 ended subscription has no
// live provider schedule observation, no post-migration lifecycle facts, and no
// existing provider_cancel action — so reprojection must not fabricate a new
// remote cancel or deletion schedule for historical already-ended rows.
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

// Compile-time guard that uuid is used cleanly.
var _ = uuid.Nil
