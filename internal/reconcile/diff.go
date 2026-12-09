package reconcile

import (
	"sort"
	"strconv"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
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

// evidenceFlooredFindings raises the operator record for each decision the
// staleness floor downgraded from a terminal cancel to a park.
func evidenceFlooredFindings(provider Provider, findings []Finding) []Finding {
	var out []Finding
	for i := range findings {
		a := findings[i].Apply
		if a == nil || a.Decide == nil || !a.Decide.Decision.EvidenceFloored {
			continue
		}
		out = append(out, Finding{
			Provider:      provider,
			Type:          FindingEvidenceStale,
			SubjectKey:    evidenceStaleSubjectKey(provider, a.Decide.SubscriptionID.String()),
			Severity:      SeverityHigh,
			Status:        FindingStatusRequiresReview,
			RequiresAdmin: true,
			LocalEvidence: map[string]any{
				"subscription_id": billing.SubscriptionID(a.Decide.SubscriptionID).String(),
				"withheld_cause":  a.Decide.Decision.Reason,
			},
			RecommendedAction: evidenceStaleAction(a.Decide.Decision.Reason),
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

// decideApply wraps the decider transition for one local subscription,
// computed from its per-subscription snapshot slice, as the finding's apply
// action. Nil when the decider has no evidence-justified move.
func decideApply(s *LocalSubscription, snap *RemoteSnapshot, now time.Time, opts diffOptions) *ApplyAction {
	state := SubscriptionState{
		CycleHours:         s.CycleHours,
		CycleMonths:        s.CycleMonths,
		Status:             s.Status,
		SubStatus:          s.SubStatus,
		Unread:             s.IsUnread(),
		CancelAtPeriodEnd:  s.CancelAtPeriodEnd,
		Rail:               s.Rail,
		CollectionPolicy:   s.CollectionPolicy,
		RailSubscriptionID: s.RailSubscriptionID,
		PeriodStart:        s.CurrentPeriodStartsAt,
		PeriodEnd:          s.CurrentPeriodEndsAt,
		NextRetryScheduled: s.NextRetryAt != nil,
	}
	window := windowOf(policyFor(s.CollectionPolicy, opts.Dunning), s.CurrentPeriodStartsAt, s.CurrentPeriodEndsAt)
	d := Decide(state, EvidenceBundle{Snapshot: perSubscriptionSnapshot(snap, s.Rail, s.RailSubscriptionID), EvidenceFloor: opts.EvidenceFloor}, now, window)
	if d.Kind == TransitionNone {
		return nil
	}
	// The pull path never imports charges through the decider — PS-4 owns
	// charge backfill with full correlation.
	d.Backfill = nil
	return &ApplyAction{Decide: &DecideAction{SubscriptionID: s.ID, Decision: d}}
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
	if s.CancelType != "" {
		ev["cancel_type"] = s.CancelType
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
