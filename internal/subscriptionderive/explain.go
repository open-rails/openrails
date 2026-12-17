package subscriptionderive

import (
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/causalgraph"
	"github.com/open-rails/openrails/internal/modules/collection"
)

// Derive computes the complete, deterministic subscription projection from
// immutable domain facts via the direct 5-stage pipeline without constructing
// an explanation trace. Identical fact sets produce byte-identical output
// regardless of input slice ordering or Fact.ObservedAt.
func Derive(in Input) DerivedSubscription {
	out, _ := derivePipeline(in, false)
	return out
}

// DeriveWithExplanation evaluates the direct 5-stage derivation pipeline for in
// and returns both the derived subscription snapshot and its opt-in causal
// proof tree.
func DeriveWithExplanation(in Input) (DerivedSubscription, causalgraph.Explanation) {
	return derivePipeline(in, true)
}

func derivePipeline(in Input, wantExplain bool) (DerivedSubscription, causalgraph.Explanation) {
	ci := canonicalizeInput(in)
	st := resolveStage1(ci)
	rp := railPolicyFor(st.collectionPolicy, st.rail)
	s2 := resolveStage2(ci, st, rp)
	dunning := resolveStage3(ci, st, s2, rp)
	out, providerConfirmedGone := resolveStage4(ci, st, s2, dunning, rp)
	out.DesiredIntents = resolveStage5(ci, st, s2, out, rp, providerConfirmedGone)
	out.DeletionScheduledAt = computeDeletionScheduledAt(ci, st, out, rp, providerConfirmedGone)

	if !wantExplain {
		return out, causalgraph.Explanation{}
	}
	return out, buildExplanation(in, ci, st, s2, dunning, out)
}

func buildExplanation(
	in Input,
	ci canonicalInput,
	st stage1State,
	s2 stage2Result,
	dunning *DerivedDunningCase,
	out DerivedSubscription,
) causalgraph.Explanation {
	// Input leaves
	inIdentity := leafExp("identity", fmt.Sprintf("sub=%s rail=%s policy=%s rail_sub=%s",
		in.SubscriptionID, in.Rail, in.CollectionPolicy, in.RailSubscriptionID))
	inFacts := leafExp("facts", fmt.Sprintf("count=%d", len(in.Facts)))
	inObs := leafExp("schedule_observations", summarizeObservations(in.Observations))
	inInvoices := leafExp("invoices", fmt.Sprintf("count=%d", len(in.Invoices)))
	inPayments := leafExp("payments", summarizePayments(in.Payments))
	inAttempts := leafExp("attempts", summarizeAttempts(in.Attempts))
	inDisputes := leafExp("disputes", fmt.Sprintf("count=%d", len(in.Disputes)))
	inImportBook := leafExp("import_book", fmt.Sprintf("count=%d", len(in.ImportBooks)))
	inActions := leafExp("actions", fmt.Sprintf("count=%d", len(in.Actions)))
	tiers := len(in.Policy.Tiers)
	if tiers == 0 {
		tiers = len(collection.DefaultPolicy.Tiers)
	}
	inPolicy := leafExp("policy", fmt.Sprintf("tiers=%d", tiers))
	inEvidenceFloor := leafExp("evidence_floor", fmtDate(in.Controls.EvidenceFloor))
	inHistoryCursor := leafExp("history_cursor", fmtDatePtr(in.Controls.HistoryCursor))
	inControls := leafExp("controls", fmt.Sprintf("psp_stale=%t takeover=%t", in.Controls.PSPStale, in.Controls.TakeoverInFlight))
	inPriceCatalog := leafExp("price_catalog", fmt.Sprintf("price=%s cycle=%dh/%dm extra=%d",
		in.PriceCadence.PriceID, in.PriceCadence.CycleHours, in.PriceCadence.CycleMonths, len(in.PriceCadences)))
	nowStr := "<zero>"
	if !ci.now.IsZero() {
		nowStr = ci.now.Format(time.RFC3339)
	}
	inNow := leafExp("now", nowStr)

	// Stage summaries
	canSummary := fmt.Sprintf("facts=%d obs=%d invoices=%d payments=%d attempts=%d disputes=%d actions=%d",
		len(ci.facts), len(ci.observations), len(ci.invoices), len(ci.payments), len(ci.attempts), len(ci.disputes), len(ci.actions))
	planSummary := fmt.Sprintf("policy=%s rail=%s cycle=%dh/%dm started=%s provider_read=%s",
		st.collectionPolicy, st.rail, st.cycle.hours, st.cycle.months, fmtDatePtr(st.startedAt), fmtDatePtr(st.providerReadAt))
	cycSummary := fmt.Sprintf("paid_through=%s start=%s spans=%d unpaid_due=%s",
		fmtDatePtr(s2.paidThrough), fmtDatePtr(s2.periodStart), len(s2.spans), fmtDatePtr(s2.unpaidCycleDue))
	dunSummary := summarizeDunning(dunning)
	reason := "<none>"
	if out.EndReason != nil {
		reason = string(*out.EndReason)
	}
	subSummary := fmt.Sprintf("status=%s end_reason=%s unverified=%t", out.Status, reason, out.UnverifiedRisk)
	intentKinds := make([]string, len(out.DesiredIntents))
	for i, intent := range out.DesiredIntents {
		intentKinds[i] = string(intent.Kind)
	}
	outboxSummary := fmt.Sprintf("intents=[%s]", strings.Join(intentKinds, ","))

	// Primary causal spine expanded once (deepest-first), with shallow refs for diamond edges.
	canFull := derivedExp("canonical_inputs", canSummary,
		inFacts, inObs, inInvoices, inPayments, inAttempts, inDisputes, inActions)
	canRef := derivedExp("canonical_inputs", canSummary)

	planFull := derivedExp("plan_spine", planSummary,
		canFull, inIdentity, inImportBook, inControls, inPriceCatalog, inNow)
	planRef := derivedExp("plan_spine", planSummary)

	cycFull := derivedExp("cycle_ledger", cycSummary,
		planFull, canRef, inIdentity, inImportBook, inHistoryCursor, inNow)
	cycRef := derivedExp("cycle_ledger", cycSummary)

	dunFull := derivedExp("dunning_case", dunSummary,
		cycFull, planRef, canRef, inIdentity, inPolicy, inEvidenceFloor, inHistoryCursor, inNow)
	dunRef := derivedExp("dunning_case", dunSummary)

	subFull := derivedExp("subscription_state", subSummary,
		dunFull, cycRef, planRef, canRef, inIdentity, inEvidenceFloor, inControls, inNow)

	return derivedExp("desired_outbox", outboxSummary,
		subFull, dunRef, cycRef, planRef, canRef, inIdentity, inNow)
}

func leafExp(name, summary string) causalgraph.Explanation {
	return causalgraph.Explanation{
		Node:      name,
		Kind:      "input",
		Summary:   summary,
		EvalCount: 1,
	}
}

func derivedExp(name, summary string, parents ...causalgraph.Explanation) causalgraph.Explanation {
	return causalgraph.Explanation{
		Node:      name,
		Kind:      "derived",
		Summary:   summary,
		EvalCount: 1,
		Parents:   parents,
	}
}

func summarizeObservations(v []ObservationFact) string {
	if len(v) == 0 {
		return "count=0"
	}
	last := v[len(v)-1]
	return fmt.Sprintf("count=%d latest=%s next=%s paused=%t", len(v), last.Status, fmtDatePtr(last.NextBillingAt), last.Paused)
}

func summarizePayments(v []PaymentFact) string {
	settled := 0
	for _, p := range v {
		if p.Succeeded && !p.Reversed {
			settled++
		}
	}
	return fmt.Sprintf("count=%d settled=%d", len(v), settled)
}

func summarizeAttempts(v []AttemptFact) string {
	declined := 0
	for _, a := range v {
		if a.Kind != "verify" && a.Outcome != "approved" {
			declined++
		}
	}
	return fmt.Sprintf("count=%d declined=%d", len(v), declined)
}

func summarizeDunning(v *DerivedDunningCase) string {
	if v == nil {
		return "state=<none> declines=0"
	}
	state := "<none>"
	if v.State != nil {
		state = string(*v.State)
	}
	return fmt.Sprintf("state=%s declines=%d next=%s", state, v.Declines, fmtDatePtr(v.NextAttemptAt))
}

func equalTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func fmtDate(t time.Time) string {
	if t.IsZero() {
		return "<none>"
	}
	return t.UTC().Format("2006-01-02")
}

func fmtDatePtr(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "<none>"
	}
	return t.UTC().Format("2006-01-02")
}
