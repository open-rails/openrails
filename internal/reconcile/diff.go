package reconcile

import (
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/subscriptionderive"
)

// diffOptions carries per-run diff behavior switches.
type diffOptions struct {
	// Materialize (set automatically in enforce mode; advisory never writes):
	// PS-1 findings whose identity and plan both resolve unambiguously carry
	// a materialize apply action instead of going requires_review.
	Materialize bool
	// EvidenceFloor is the merchant's first-pull instant, handed to every
	// decider invocation this diff makes: a cancel resting on older evidence
	// is withheld and the row parks as `unknown`.
	EvidenceFloor time.Time
	// Dunning is the merchant's dunning policy, which decides the window of a
	// subscription OpenRails duns; unset is the built-in one.
	Dunning collection.Policy
	// ResolvePaymentAliases links PaymentIntent local records to pulled charges
	// when the rail implements PaymentAliasResolver.
	ResolvePaymentAliases func(*RemoteSnapshot, map[string]*LocalPayment) map[string]bool
	// DiffRefund applies rail-specific refund matching when the rail implements
	// RefundDiffer.
	DiffRefund func(*RemoteTransaction, map[string]*LocalPayment, time.Time) (Finding, bool)
}

// diffProvider runs every capability-gated pull-plane check for one provider
// snapshot vs local state and returns the findings, each carrying its enforce
// instruction where one is safe. Internal-plane checks (DERIVE/LIFE/CON) live
// in the Convergence Engine.
func diffProvider(provider Provider, snap *RemoteSnapshot, local *LocalState, localPayments []LocalPayment, now time.Time, opts diffOptions) []Finding {
	idx := buildLocalIndex(local)
	ridx := buildRemoteIndex(snap)
	corr := &correlator{local: idx, remote: ridx}
	traits := TraitsFor(provider)
	caps := snap.Capabilities

	paymentsByTxnID := map[string]*LocalPayment{}
	for i := range localPayments {
		p := &localPayments[i]
		paymentsByTxnID[p.TransactionID] = p
	}

	var findings []Finding

	if caps.Subscriptions {
		findings = append(findings, diffSubscriptions(provider, snap, idx, ridx, traits, now, opts)...)
		findings = append(findings, diffDuplicates(provider, idx, ridx)...)
	}
	if caps.Transactions {
		findings = append(findings, diffTransactions(provider, snap, idx, corr, paymentsByTxnID, traits, now, opts)...)
	}
	if len(snap.UnreadableBills) > 0 && !snap.ReversalsOnly {
		findings = append(findings, diffUnreadableBills(provider, snap, idx)...)
	}
	if caps.Vault {
		findings = append(findings, diffPaymentMethods(provider, local, ridx, traits)...)
	}

	// Every cancel the staleness floor withheld surfaces as its own
	// requires_review finding, raised here over the finished set so it covers
	// every decider invocation this diff makes.
	findings = append(findings, evidenceFlooredFindings(provider, findings)...)

	sort.SliceStable(findings, func(i, j int) bool {
		if findings[i].Type != findings[j].Type {
			return findings[i].Type < findings[j].Type
		}
		return findings[i].SubjectKey < findings[j].SubjectKey
	})
	return findings
}

// evidenceFlooredFindings raises the operator record for each derived change
// the staleness floor downgraded from a terminal cancel to unverified.
func evidenceFlooredFindings(provider Provider, findings []Finding) []Finding {
	var out []Finding
	for i := range findings {
		a := findings[i].Apply
		if a == nil || a.Reproject == nil || !a.Reproject.EvidenceFloored {
			continue
		}
		out = append(out, Finding{
			Provider:      provider,
			Type:          FindingEvidenceStale,
			SubjectKey:    evidenceStaleSubjectKey(provider, a.Reproject.SubscriptionID.String()),
			Severity:      SeverityHigh,
			Status:        FindingStatusRequiresReview,
			RequiresAdmin: true,
			LocalEvidence: map[string]any{
				"subscription_id": billing.SubscriptionID(a.Reproject.SubscriptionID).String(),
				"withheld_cause":  a.Reproject.Reason,
			},
			RecommendedAction: evidenceStaleAction(a.Reproject.Reason),
		})
	}
	return out
}

// perSubscriptionSnapshot narrows a bulk snapshot to one subscription's
// evidence slice (roster entry, linked charge events, coverage), the shape the
// decider consumes. It matches the id by its identity on the rail.
func perSubscriptionSnapshot(snap *RemoteSnapshot, rail, psid string) *RemoteSnapshot {
	out := &RemoteSnapshot{
		Provider:     snap.Provider,
		FetchedAt:    snap.FetchedAt,
		Capabilities: snap.Capabilities,
		Coverage:     snap.Coverage,
	}
	for i := range snap.Subscriptions {
		if rails.SameSubscription(rail, snap.Subscriptions[i].RailSubscriptionID, psid) {
			out.Subscriptions = append(out.Subscriptions, snap.Subscriptions[i])
		}
	}
	for i := range snap.Transactions {
		if rails.SameSubscription(rail, snap.Transactions[i].SubscriptionID, psid) {
			out.Transactions = append(out.Transactions, snap.Transactions[i])
		}
	}
	return out
}

// decideApply derives the expected subscription state from its per-subscription
// snapshot slice via subscriptionderive.Derive and returns a ReprojectAction
// when the derived state differs from the stored row. Nil when already converged.
func decideApply(s *LocalSubscription, snap *RemoteSnapshot, now time.Time, opts diffOptions) *ApplyAction {
	subSnap := perSubscriptionSnapshot(snap, s.Rail, s.RailSubscriptionID)
	in := buildDiffDeriveInput(s, subSnap, now, opts)
	derived := subscriptionderive.Derive(in)
	if !derivedDiffersFromLocal(s, derived) && !derived.EvidenceFloored {
		return nil
	}
	var readAt *time.Time
	if snap != nil && !snap.FetchedAt.IsZero() {
		t := snap.FetchedAt.UTC()
		readAt = &t
	}
	reason := string(derived.Status)
	if derived.EvidenceFloored {
		reason = "evidence_predates_first_pull"
	} else if derived.EndReason != nil && *derived.EndReason != "" {
		reason = string(*derived.EndReason)
	}
	return &ApplyAction{
		Reproject: &ReprojectAction{
			SubscriptionID:   s.ID,
			ProviderReadAt:   readAt,
			DerivedStatus:    derived.Status,
			DerivedPeriodEnd: derived.CurrentPeriodEndsAt,
			EvidenceFloored:  derived.EvidenceFloored,
			Reason:           reason,
		},
	}
}

func buildDiffDeriveInput(s *LocalSubscription, snap *RemoteSnapshot, now time.Time, opts diffOptions) subscriptionderive.Input {
	nowUTC := now.UTC()
	var priceID uuid.UUID
	if s.PriceID != nil {
		priceID = *s.PriceID
	}
	policy := policyFor(s.CollectionPolicy, opts.Dunning)
	if len(policy.Tiers) == 0 {
		policy = collection.DefaultPolicy
	}
	ctrl := subscriptionderive.MerchantControls{
		TerminalCancelsArmed: true,
		EvidenceFloor:        opts.EvidenceFloor.UTC(),
	}
	if ctrl.EvidenceFloor.IsZero() && snap != nil && !snap.FetchedAt.IsZero() {
		ctrl.EvidenceFloor = snap.FetchedAt.UTC()
	}

	openAt := nowUTC
	if s.StartedAt != nil && !s.StartedAt.IsZero() {
		openAt = s.StartedAt.UTC()
	} else if s.CurrentPeriodStartsAt != nil && !s.CurrentPeriodStartsAt.IsZero() {
		openAt = s.CurrentPeriodStartsAt.UTC()
	} else if s.CurrentPeriodEndsAt != nil && !s.CurrentPeriodEndsAt.IsZero() {
		openAt = s.CurrentPeriodEndsAt.UTC()
	}

	facts := []subscriptionderive.Fact{{
		ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("diff_open:"+s.ID.String())),
		Type:        subscriptionderive.FactOpeningAgreement,
		EffectiveAt: openAt,
		ObservedAt:  openAt,
		Source:      "system",
		Opening: &subscriptionderive.OpeningAgreementPayload{
			CollectionPolicy:              s.CollectionPolicy,
			Rail:                          models.Rail(s.Rail),
			RailSubscriptionID:            s.RailSubscriptionID,
			PriceID:                       priceID,
			ProductID:                     s.ProductID,
			PeriodStart:                   s.CurrentPeriodStartsAt,
			PeriodEnd:                     s.CurrentPeriodEndsAt,
			AccessDurationHoursSnapshot:   s.AccessDurationHoursSnapshot,
			ProviderAccessDefaultSnapshot: s.ProviderAccessDefaultSnapshot,
			PaymentMethodID:               s.PaymentMethodID,
		},
	}}
	if s.ProviderReadAt != nil && !s.ProviderReadAt.IsZero() {
		pr := s.ProviderReadAt.UTC()
		facts = append(facts, subscriptionderive.Fact{
			ID:           uuid.NewSHA1(uuid.NameSpaceOID, []byte("diff_read:"+s.ID.String())),
			Type:         subscriptionderive.FactProviderReadSettled,
			EffectiveAt:  pr,
			ObservedAt:   pr,
			Source:       "provider",
			ProviderRead: &subscriptionderive.ProviderReadPayload{ReadAt: pr, StartedAt: s.StartedAt},
		})
	}
	if s.CancelAtPeriodEnd || s.Status == string(models.StatusEnded) {
		cAt := nowUTC
		if s.CanceledAt != nil && !s.CanceledAt.IsZero() {
			cAt = s.CanceledAt.UTC()
		} else if s.EndedAt != nil && !s.EndedAt.IsZero() {
			cAt = s.EndedAt.UTC()
		}
		er := models.EndReason(s.EndReason)
		if er == "" {
			er = models.EndReasonUser
		}
		facts = append(facts, subscriptionderive.Fact{
			ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("diff_cancel:"+s.ID.String())),
			Type:        subscriptionderive.FactCancelRequested,
			EffectiveAt: cAt,
			ObservedAt:  cAt,
			Source:      "system",
			Cancel: &subscriptionderive.CancelRequestPayload{
				Reason:     er,
				Immediate:  !s.CancelAtPeriodEnd,
				CanceledAt: s.CanceledAt,
				EndedAt:    s.EndedAt,
			},
		})
	}

	var observations []subscriptionderive.ObservationFact
	var payments []subscriptionderive.PaymentFact
	var attempts []subscriptionderive.AttemptFact
	if snap != nil {
		obsAt := snap.FetchedAt.UTC()
		if obsAt.IsZero() {
			obsAt = nowUTC
		}
		for i := range snap.Subscriptions {
			rs := &snap.Subscriptions[i]
			status := subscriptionderive.ObsStatusActive
			switch rs.Status {
			case SubscriptionStatusPastDue:
				status = subscriptionderive.ObsStatusPastDue
			case SubscriptionStatusCanceled:
				status = subscriptionderive.ObsStatusCanceled
			case SubscriptionStatusExpired:
				status = subscriptionderive.ObsStatusExpired
			}
			observations = append(observations, subscriptionderive.ObservationFact{
				ID:                     uuid.NewSHA1(uuid.NameSpaceOID, []byte("diff_obs:"+rs.RailSubscriptionID+":"+strconv.Itoa(i))),
				ObservedAt:             obsAt,
				Status:                 status,
				Paused:                 rs.Paused,
				NextBillingAt:          rs.NextBillingAt,
				PeriodStartsAt:         rs.PeriodStart,
				StartedAt:              rs.StartedAt,
				CanceledAt:             rs.CanceledAt,
				EndReason:              models.EndReason(rs.EndReason),
				KeepsPaidTime:          stoppedRebillingOnly(snap.Provider, rs),
				IntervalDays:           rs.IntervalDays,
				IntervalMonths:         rs.IntervalMonths,
				Source:                 string(ObservationSourceRoster),
				ExhaustiveRoster:       snap.Coverage.SubscriptionsExhaustive,
				HasTransactionCoverage: snap.Capabilities.Transactions,
				TransactionWindowSince: snap.Coverage.TransactionWindowSince,
				RailSubscriptionID:     rs.RailSubscriptionID,
			})
		}
		if len(snap.Subscriptions) == 0 && snap.Coverage.SubscriptionsExhaustive {
			observations = append(observations, subscriptionderive.ObservationFact{
				ID:                     uuid.NewSHA1(uuid.NameSpaceOID, []byte("diff_absent:"+s.RailSubscriptionID)),
				ObservedAt:             obsAt,
				Status:                 subscriptionderive.ObsStatusAbsent,
				Source:                 string(ObservationSourceRoster),
				ExhaustiveRoster:       true,
				HasTransactionCoverage: snap.Capabilities.Transactions,
				TransactionWindowSince: snap.Coverage.TransactionWindowSince,
				RailSubscriptionID:     s.RailSubscriptionID,
			})
		}
		reversed := map[string]bool{}
		for i := range snap.Transactions {
			t := &snap.Transactions[i]
			if t.Success && (t.Type == TransactionTypeRefund || t.Type == TransactionTypeChargeback) {
				if t.OriginalTransactionID != "" {
					reversed[t.OriginalTransactionID] = true
				}
			}
		}
		for i := range snap.Transactions {
			t := &snap.Transactions[i]
			switch {
			case t.Success && (t.Type == TransactionTypeSale || t.Type == TransactionTypeSettlement):
				payments = append(payments, subscriptionderive.PaymentFact{
					ID:            uuid.NewSHA1(uuid.NameSpaceOID, []byte("diff_pay:"+t.TransactionID)),
					TransactionID: t.TransactionID,
					OccurredAt:    t.OccurredAt.UTC(),
					AmountCents:   t.AmountCents,
					Currency:      t.Currency,
					Succeeded:     true,
					Reversed:      reversed[t.TransactionID],
					Source:        "rail",
				})
			case t.Type == TransactionTypeDecline || (t.Type == TransactionTypeSale && !t.Success):
				attempts = append(attempts, subscriptionderive.AttemptFact{
					ID:            uuid.NewSHA1(uuid.NameSpaceOID, []byte("diff_att:"+t.TransactionID)),
					AttemptedAt:   t.OccurredAt.UTC(),
					Kind:          "rebill",
					Outcome:       "declined",
					Rail:          s.Rail,
					TransactionID: t.TransactionID,
					FailureCode:   t.DeclineCode,
					FailureText:   t.DeclineReason,
				})
			}
		}
	}

	return subscriptionderive.Input{
		SubscriptionID:     s.ID,
		CustomerID:         s.CustomerID,
		Rail:               models.Rail(s.Rail),
		CollectionPolicy:   s.CollectionPolicy,
		RailSubscriptionID: s.RailSubscriptionID,
		CreatedAt:          openAt,
		Now:                nowUTC,
		Policy:             policy,
		PriceCadence: subscriptionderive.PriceCadence{
			PriceID:               priceID,
			ProductID:             s.ProductID,
			CycleHours:            s.CycleHours,
			CycleMonths:           s.CycleMonths,
			AccessDurationHours:   s.AccessDurationHoursSnapshot,
			ProviderAccessDefault: s.ProviderAccessDefaultSnapshot,
		},
		Controls:     ctrl,
		Facts:        facts,
		Observations: observations,
		Payments:     payments,
		Attempts:     attempts,
	}
}

func derivedDiffersFromLocal(s *LocalSubscription, d subscriptionderive.DerivedSubscription) bool {
	if string(d.Status) != s.Status {
		return true
	}
	if d.CancelAtPeriodEnd != s.CancelAtPeriodEnd {
		return true
	}
	if !sameTimePtr(d.CurrentPeriodEndsAt, s.CurrentPeriodEndsAt) {
		return true
	}
	derivedDunning := ""
	if d.DunningState != nil {
		derivedDunning = string(*d.DunningState)
	}
	return derivedDunning != s.DunningState
}

func localSubEvidence(s *LocalSubscription) map[string]any {
	ev := map[string]any{
		"subscription_id":      billing.SubscriptionID(s.ID).String(),
		"customer_id":          s.CustomerID.String(),
		"status":               s.Status,
		"rail":                 s.Rail,
		"rail_subscription_id": s.RailSubscriptionID,
	}
	if s.CustomerEmail != "" {
		ev["customer_email"] = s.CustomerEmail
	}
	if s.CurrentPeriodEndsAt != nil {
		ev["current_period_ends_at"] = s.CurrentPeriodEndsAt.Format(time.RFC3339)
	}
	if s.EndReason != "" {
		ev["end_reason"] = s.EndReason
	}
	if s.DeletionScheduledAt != nil {
		ev["deletion_scheduled_at"] = s.DeletionScheduledAt.Format(time.RFC3339)
	}
	return ev
}

func remoteSubEvidence(r *RemoteSubscription) map[string]any {
	ev := map[string]any{
		"rail_subscription_id": r.RailSubscriptionID,
		"status":               string(r.Status),
	}
	if r.RawStatus != "" {
		ev["raw_status"] = r.RawStatus
	}
	if r.Email != "" {
		ev["email"] = r.Email
	}
	if r.CustomerID != "" {
		ev["customer_id"] = r.CustomerID
	}
	if r.PlanID != "" {
		ev["plan_id"] = r.PlanID
	}
	if r.NextBillingAt != nil {
		ev["next_billing_at"] = r.NextBillingAt.Format(time.RFC3339)
	}
	if r.AmountCents != 0 {
		ev["amount_cents"] = strconv.FormatInt(r.AmountCents, 10)
	}
	return ev
}

// RemoteTxnEvidence returns the structured evidence map for a remote transaction.
func RemoteTxnEvidence(t *RemoteTransaction) map[string]any {
	return remoteTxnEvidence(t)
}

func remoteTxnEvidence(t *RemoteTransaction) map[string]any {
	ev := map[string]any{
		"transaction_id": t.TransactionID,
		"type":           string(t.Type),
		"success":        t.Success,
		"amount":         t.formatAmount(),
		// occurred_at drives the windowed auto-resolve of PS-4/5/6.
		"occurred_at": t.OccurredAt.UTC().Format(time.RFC3339),
	}
	if t.OriginalTransactionID != "" {
		ev["original_transaction_id"] = t.OriginalTransactionID
	}
	if t.SubscriptionID != "" {
		ev["subscription_id"] = t.SubscriptionID
	}
	if t.Currency != "" {
		ev["currency"] = t.Currency
	}
	if t.AccountingCurrency != "" {
		ev["accounting_currency"] = t.AccountingCurrency
	}
	if t.DeclineReason != "" {
		ev["decline_reason"] = t.DeclineReason
	}
	return ev
}

// txnCurrency is the currency a remote transaction is recorded in: the
// provider's when it reports one, else the matched local record's. minorIn
// checks any accounting currency before an inherited amount can be recorded.
func txnCurrency(t *RemoteTransaction, local string) (currency string, inherited bool) {
	if c := moneyutil.NormalizeCurrency(t.Currency); c != "" {
		return c, false
	}
	c := moneyutil.NormalizeCurrency(local)
	return c, c != ""
}

// deletionIntent builds the intent annotation when a local subscription
// carries a recorded-but-unexecuted rail delete marker.
func deletionIntent(s *LocalSubscription) map[string]any {
	if s.DeletionScheduledAt == nil {
		return nil
	}
	return map[string]any{
		"deletion_scheduled_at": s.DeletionScheduledAt.Format(time.RFC3339),
		"explanation":           "local cancellation recorded a deferred rail delete that has not executed yet; its provider operation replays the recorded delete",
	}
}

const deletionIntentAction = "no admin action needed: the provider intent executor replays the recorded delete (deletion_scheduled_at marker present)"
