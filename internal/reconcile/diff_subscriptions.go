package reconcile

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/shared/cadence"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// diffSubscriptions covers PS-1, PS-2 and PS-3.
func diffSubscriptions(provider Provider, snap *RemoteSnapshot, idx *localIndex, ridx *remoteIndex, traits ProviderTraits, now time.Time, opts diffOptions) []Finding {
	var findings []Finding
	planIdx := buildPlanIndex(provider, idx.prices)

	// Remote -> local: PS-1 and presence-based PS-2/PS-3.
	for psid, r := range ridx.subByPSID {
		localSub, matched := idx.byPSID[psid]
		if !matched {
			if !remoteLive(r.Status) {
				// A terminated remote subscription we never knew is historical
				// noise, not actionable drift.
				continue
			}
			findings = append(findings, makePS1(provider, r, idx, planIdx, snap, opts))
			continue
		}

		// Matched pair: status comparison.
		findings = append(findings, compareStatuses(provider, snap, localSub, r, now, opts)...)
		if f := compareScheduleTerms(provider, idx, planIdx, localSub, r); f != nil {
			findings = append(findings, *f)
		}
	}

	// Local -> remote: absence-based PS-2 (NMI's recurring report lists only
	// live subscriptions, so a locally-live linked one that is absent is dead
	// at the rail). Absence is proof only when the snapshot's own coverage
	// says the roster covered everything; the circuit breaker guards it upstream.
	if traits.AbsenceMeansCanceled && snap.Coverage.SubscriptionsExhaustive {
		for _, s := range idx.byPSID {
			if !s.IsLive() {
				continue
			}
			if _, present := ridx.subByPSID[s.RailSubscriptionID]; present {
				continue
			}
			f := Finding{
				Provider:      provider,
				Type:          FindingLocalActiveRemoteDead,
				SubjectKey:    s.ID.String(),
				Severity:      SeverityHigh,
				Status:        FindingStatusReconcileRequired,
				LocalEvidence: localSubEvidence(s),
				RemoteEvidence: map[string]any{
					"absent_from_recurring_report": true,
					"rail_subscription_id":         s.RailSubscriptionID,
				},
				RecommendedAction: "rail no longer bills this subscription; enforce cancels it locally and revokes its subscription-sourced entitlements (decider: provider-confirmed dead)",
				// absenceMeansCanceled: the provider's live-only roster is
				// exhaustive for this subject (coverage-absence proof).
				Apply: decideApply(s, snap, now, opts),
			}
			if intent := deletionIntent(s); intent != nil {
				f.IntentEvidence = intent
			}
			findings = append(findings, f)
		}
	}

	return findings
}

func makePS1(provider Provider, r *RemoteSubscription, idx *localIndex, planIdx map[string][]planLink, snap *RemoteSnapshot, opts diffOptions) Finding {
	remoteEv := remoteSubEvidence(r)
	if len(r.Raw) > 0 {
		var raw any
		if err := json.Unmarshal(r.Raw, &raw); err == nil {
			remoteEv["raw"] = raw
		}
	}
	f := Finding{
		Provider:          provider,
		Type:              FindingRemoteSubMissingLocal,
		SubjectKey:        r.RailSubscriptionID,
		Severity:          SeverityCritical,
		Status:            FindingStatusAdminRequired,
		RequiresAdmin:     true,
		LocalEvidence:     map[string]any{"drift_class": string(DriftClassUnlinkedProviderSchedule)},
		RemoteEvidence:    remoteEv,
		RecommendedAction: "the rail is billing a subscription OpenRails does not know; adopt it locally (adopt_or_revive), stop it at the provider (cancel_provider_schedule), or dismiss this record",
	}
	recommend.NewOffers(recommend.ActionAdoptOrRevive, map[string]recommend.ActionOffer{
		recommend.ActionAdoptOrRevive:          recommend.AdoptOrReviveParams(billing.SubscriptionID{}, billing.PSPID{}, r.RailSubscriptionID),
		recommend.ActionCancelProviderSchedule: recommend.CancelProviderScheduleParams(billing.PSPID{}, r.RailSubscriptionID, billing.SubscriptionID{}),
	}).Apply(f.LocalEvidence)
	// Email fallback: surface candidates so the admin sees the likely owner,
	// but never auto-link (zero or multiple matches = human decision).
	if email := strings.ToLower(strings.TrimSpace(r.Email)); email != "" {
		if candidates := idx.byEmail[email]; len(candidates) > 0 {
			matches := make([]map[string]any, 0, len(candidates))
			for _, c := range candidates {
				matches = append(matches, map[string]any{
					"subscription_id":      billing.SubscriptionID(c.ID).String(),
					"customer_id":          c.CustomerID.String(),
					"status":               c.Status,
					"rail_subscription_id": c.RailSubscriptionID,
				})
			}
			f.LocalEvidence["email_candidates"] = matches
			if len(candidates) == 1 {
				f.RecommendedAction = "the rail bills a subscription unknown locally, but exactly one local subscription shares its email (see local_evidence); verify and link/import manually, or re-run fix (enforce materializes resolvable PS-1s)"
			}
		}
	}
	// Materialization: proposed (and, in enforce, applied) only when both
	// identity and plan resolve unambiguously; anything else stays
	// requires_review with the blocker documented.
	subjectID, identityVia, identityNote := resolvePS1Identity(r, idx)
	link, planNote := resolvePS1Plan(r, planIdx)
	var blockers []string
	if TraitsFor(provider).BlocksRemoteMaterialization {
		blockers = append(blockers, "Solana billing and access require the accepted purchase or pull agreement and its matching positive chain receipt; account dates and current catalog terms are not a settlement")
	}
	if identityNote != "" {
		blockers = append(blockers, identityNote)
	}
	if planNote != "" {
		blockers = append(blockers, planNote)
	}
	if r.Status == SubscriptionStatusPastDue && r.NextBillingAt == nil {
		// Local past_due requires a period end (subscriptions_past_due_has_period_end_check).
		blockers = append(blockers, "remote is past_due without a next billing date; local past_due requires a period end")
	}
	if link.price != nil && link.price.ProviderAccessDefault && r.NextBillingAt == nil {
		blockers = append(blockers, "provider-default access requires a verified service period end")
	}
	localStatus, materializable := LocalMaterializeStatus(r.Status)
	if !materializable {
		// The local lifecycle has no state meaning "the provider's date
		// passed". Only a live remote subscription is minted locally.
		blockers = append(blockers, fmt.Sprintf("remote status %q has no canonical local lifecycle state; only a live remote subscription is materialized", r.Status))
	}
	if discoveredNotLocalRaw(r.Raw) {
		// Chain-scan discoveries (permissionless `subscribe`) never
		// auto-create local billing state: operator decision only.
		blockers = append(blockers, "subscription was discovered on-chain with no local purchase trail; creating billing state from chain data alone is an operator decision")
	}
	if len(blockers) > 0 {
		if opts.Materialize {
			remoteEv["materialize_blocked"] = strings.Join(blockers, "; ")
		}
		return f
	}

	action := &MaterializeSubscriptionAction{
		Provider:           provider,
		Rail:               link.railName,
		RailSubscriptionID: r.RailSubscriptionID,
		CustomerID:         subjectID,
		PriceID:            link.price.ID,
		ProductID:          link.price.ProductID,
		Status:             localStatus,
		PeriodEndsAt:       r.NextBillingAt,
		CustomerEmail:      strings.TrimSpace(r.Email),
		IdentityVia:        identityVia,
	}
	cycle := billingCycle{hours: r.IntervalDays * 24, months: r.IntervalMonths}
	if !cycle.known() && link.price != nil {
		if link.price.BillingIntervalMonths != nil && *link.price.BillingIntervalMonths > 0 {
			cycle.months = *link.price.BillingIntervalMonths
		} else if link.price.BillingCycleDays != nil && *link.price.BillingCycleDays > 0 {
			cycle.hours = *link.price.BillingCycleDays * 24
		}
	}
	// The start is the provider's own statement of it; the current period's
	// start (Stripe's) is no start. A future delayed-start date (e.g. NMI
	// Recurring v5 start_date) is never stored as started_at: fall back to the
	// earliest recorded charge, else one billing cycle before start_date clamped
	// to snap.FetchedAt.
	if r.StartedAt != nil && (snap.FetchedAt.IsZero() || !r.StartedAt.After(snap.FetchedAt)) {
		action.StartedAt, action.StartStated = r.StartedAt.UTC(), true
	} else {
		action.StartedAt = remoteEarliest(snap, r)
		if r.StartedAt != nil && !snap.FetchedAt.IsZero() && r.StartedAt.After(snap.FetchedAt) && !action.StartedAt.Before(snap.FetchedAt) {
			if cycle.known() {
				if origin := cycle.add(r.StartedAt.UTC(), -1); !origin.After(snap.FetchedAt) {
					action.StartedAt = origin
				}
			}
		}
	}
	latestCharge := latestChargeForRemoteSub(snap, r)
	// subscriptions_valid_period_check: only carry the period start when it precedes the end.
	if r.LastBilledAt != nil && (r.NextBillingAt == nil || r.LastBilledAt.Before(*r.NextBillingAt)) {
		action.PeriodStartsAt = r.LastBilledAt
	} else if latestCharge != nil && !latestCharge.OccurredAt.IsZero() {
		cand := latestCharge.OccurredAt.UTC()
		if r.NextBillingAt == nil || (cand.Before(*r.NextBillingAt) && (!cycle.known() || !cand.Before(cycle.add(r.NextBillingAt.UTC(), -1).Add(-boundarySlack)))) {
			action.PeriodStartsAt = &cand
		}
	}
	if action.PeriodStartsAt == nil && r.NextBillingAt != nil && cycle.known() {
		end := r.NextBillingAt.UTC()
		cand := cycle.add(end, -1).UTC()
		if !action.StartedAt.IsZero() && action.StartedAt.UTC().After(cand) && action.StartedAt.UTC().Before(end) {
			cand = action.StartedAt.UTC()
		}
		if !snap.FetchedAt.IsZero() && cand.After(snap.FetchedAt.UTC()) {
			cand = snap.FetchedAt.UTC()
		}
		if cand.Before(end) {
			action.PeriodStartsAt = &cand
		}
	}
	unreadableCharges := unreadableBillChargeSet(snap)
	if t := latestCharge; t != nil {
		if unreadableCharges[t.TransactionID] {
			remoteEv["backfill_blocked"] = "provider invoice for latest charge could not be read"
		} else {
			currency, inherited := txnCurrency(t, link.price.Currency)
			if minor, err := t.minorIn(currency); err != nil {
				remoteEv["backfill_blocked"] = err.Error()
			} else {
				action.Backfill = &BackfillPaymentAction{
					Rail:          link.railName,
					TransactionID: t.TransactionID,
					ProviderBill:  t.ProviderBill,
					NextBillingAt: r.NextBillingAt,
					AmountCents:   int64(minor),
					Currency:      currency,
					PurchasedAt:   t.OccurredAt,
					PriceID:       link.price.ID,
					CustomerID:    subjectID,
					Metadata: map[string]any{
						"reconcile_backfill":    true,
						"reconcile_materialize": true,
						"provider":              string(provider),
					},
				}
				t.recordCurrencyProvenance(action.Backfill.Metadata, inherited, "inherited_from_subscription_price")
			}
		}
	}

	if !opts.Materialize {
		return f
	}
	f.Status = FindingStatusReconcileRequired
	f.RequiresAdmin = false
	f.Apply = &ApplyAction{Materialize: action}
	f.RecommendedAction = fmt.Sprintf(
		"materialize: identity resolved via %s and plan %q maps to exactly one local price; enforce creates the local subscription (status %s) with the remote periods%s",
		identityVia, r.PlanID, r.Status,
		map[bool]string{true: " and backfills the snapshot's latest charge", false: ""}[action.Backfill != nil])
	if f.LocalEvidence == nil {
		f.LocalEvidence = map[string]any{}
	}
	f.LocalEvidence["materialize_identity_via"] = identityVia
	f.LocalEvidence["materialize_customer_id"] = subjectID.String()
	f.LocalEvidence["materialize_price_id"] = link.price.ID.String()
	f.LocalEvidence["materialize_rail"] = link.railName
	return f
}

// discoveredNotLocalRaw reports the program-scan marker: the remote
// subscription exists on-chain with no local mirror row.
func discoveredNotLocalRaw(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var wrap struct {
		D bool `json:"discovered_not_local"`
	}
	_ = json.Unmarshal(raw, &wrap)
	return wrap.D
}

// compareStatuses diffs one matched (local, remote) subscription pair into
// PS-2/PS-3 findings; the enforce instruction is a decider invocation.
func compareStatuses(provider Provider, snap *RemoteSnapshot, s *LocalSubscription, r *RemoteSubscription, now time.Time, opts diffOptions) []Finding {
	if r.Status == SubscriptionStatusUnknown {
		return nil // the provider declared nothing comparable
	}

	localLive := s.IsLive()
	remoteDead := r.Status == SubscriptionStatusCanceled || r.Status == SubscriptionStatusExpired
	if !localLive && s.IsUnread() {
		// An unread row awaits its provider and is never ended: the
		// provider's own end decides it, as a read of it does; a live record
		// leaves it to its read.
		if !remoteDead {
			return nil
		}
		localLive = true
	}

	switch {
	case localLive && remoteDead:
		// PS-2: rail terminated it, local still bills/grants. Decider:
		// provider-confirmed dead → cancel-with-certainty.
		localEv := localSubEvidence(s)
		localEv["drift_class"] = string(DriftClassProviderEnded)
		recommend.Single(recommend.ActionAdoptOrRevive, recommend.AdoptOrReviveParams(
			billing.SubscriptionID(s.ID), billing.PSPID{}, s.RailSubscriptionID,
		)).Apply(localEv)
		f := Finding{
			Provider:          provider,
			Type:              FindingLocalActiveRemoteDead,
			SubjectKey:        s.ID.String(),
			Severity:          SeverityHigh,
			Status:            FindingStatusReconcileRequired,
			LocalEvidence:     localEv,
			RemoteEvidence:    remoteSubEvidence(r),
			RecommendedAction: "rail reports this subscription " + string(r.Status) + "; enforce cancels it locally and revokes its subscription-sourced entitlements",
			Apply:             decideApply(s, snap, now, opts),
		}
		if stoppedRebillingOnly(provider, r) {
			f.RecommendedAction = "rail stopped rebilling this subscription; enforce cancels it locally at its period end, keeping the time paid for"
		}
		if intent := deletionIntent(s); intent != nil {
			f.IntentEvidence = intent
		}
		return []Finding{f}

	case !localLive && remoteLive(r.Status) && TraitsFor(provider).BillsOnlyWhenPulled:
		return nil

	case !localLive && remoteLive(r.Status):
		// PS-3 (inverse direction): local says dead, rail still bills.
		// Never auto-resurrect a locally-terminated subscription; operator
		// chooses Match PSP (adopt_or_revive) or Match Local (cancel_provider_schedule).
		localEv := localSubEvidence(s)
		localEv["drift_class"] = string(DriftClassStillBillingCanceledSolo)
		subID := billing.SubscriptionID(s.ID)
		recommend.NewOffers(recommend.ActionCancelProviderSchedule, map[string]recommend.ActionOffer{
			recommend.ActionAdoptOrRevive:          recommend.AdoptOrReviveParams(subID, billing.PSPID{}, s.RailSubscriptionID),
			recommend.ActionCancelProviderSchedule: recommend.CancelProviderScheduleParams(billing.PSPID{}, s.RailSubscriptionID, subID),
		}).Apply(localEv)
		f := Finding{
			Provider:          provider,
			Type:              FindingOrphanedSchedule,
			SubjectKey:        s.ID.String(),
			Severity:          SeverityHigh,
			Status:            FindingStatusAdminRequired,
			RequiresAdmin:     true,
			LocalEvidence:     localEv,
			RemoteEvidence:    remoteSubEvidence(r),
			RecommendedAction: "subscription is terminated locally but the rail still bills it; stop it at the provider (cancel_provider_schedule) or revive it locally (adopt_or_revive)",
		}
		switch intent := deletionIntent(s); {
		case intent != nil:
			f.IntentEvidence = intent
			f.Status = FindingStatusReconcileRequired
			f.RequiresAdmin = false
			f.RecommendedAction = deletionIntentAction
		case s.CollectionPolicy != models.CollectionPolicyProvider:
			// OpenRails owns this schedule: a person stops it at the rail.
			f.Type = FindingOrphanedSchedule
			f.RecommendedAction = "subscription ended locally but its OpenRails-owned schedule still bills at the rail; cancel_provider_schedule stops it or adopt_or_revive revives it locally"
		case ccbillLapseInDoubt(provider, s, now):
			// Possibly a forged CCBill callback; alert only.
			f.Severity = SeverityCritical
			f.RecommendedAction = "CCBill's roster lists this member active, but a CCBill cancel or expiry cut its access short or ended it two days ago; check the member in CCBill's admin before restoring access by hand"
		}
		return []Finding{f}

	case localLive && remoteLive(r.Status) && string(r.Status) != s.Status:
		// PS-3: both live, different flavor (active vs past_due). The decider
		// chooses the transition: roster alive w/ future boundary → adopt the
		// period END only; verified charge → renew; declared failure →
		// dunning within the window, cancel-with-certainty beyond. A pending
		// local row has no decider transition (the signup/confirm path owns
		// it) — the divergence is still surfaced.
		f := Finding{
			Provider:          provider,
			Type:              FindingStatusMismatch,
			SubjectKey:        s.ID.String(),
			Severity:          SeverityMedium,
			Status:            FindingStatusReconcileRequired,
			LocalEvidence:     localSubEvidence(s),
			RemoteEvidence:    remoteSubEvidence(r),
			RecommendedAction: fmt.Sprintf("rail status %q vs local %q; enforce applies the evidence-gated transition", r.Status, s.Status),
			Apply:             decideApply(s, snap, now, opts),
		}
		if intent := deletionIntent(s); intent != nil {
			f.IntentEvidence = intent
		}
		return []Finding{f}

	case localLive && remoteLive(r.Status):
		// Same status: check period drift.
		if r.NextBillingAt != nil && s.CurrentPeriodEndsAt != nil {
			drift := r.NextBillingAt.Sub(*s.CurrentPeriodEndsAt)
			if drift < 0 {
				drift = -drift
			}
			if drift > 48*time.Hour {
				return []Finding{{
					Provider:          provider,
					Type:              FindingStatusMismatch,
					SubjectKey:        s.ID.String(),
					Severity:          SeverityMedium,
					Status:            FindingStatusReconcileRequired,
					LocalEvidence:     localSubEvidence(s),
					RemoteEvidence:    remoteSubEvidence(r),
					RecommendedAction: fmt.Sprintf("period end drifts %s from the rail's next billing date; enforce re-anchors the period END from provider truth (a verified charge renews; adoption never grants access)", cadence.FormatRemaining(drift)),
					Apply:             decideApply(s, snap, now, opts),
				}}
			}
		}
	}
	return nil
}

// compareScheduleTerms reports a matched, live NMI schedule that no longer
// bills what the local subscription records: another amount on an unmapped
// plan, another vault, or paused at the provider. The provider owns that
// schedule, so the finding asks for review and nothing is changed
// automatically.
func compareScheduleTerms(provider Provider, idx *localIndex, planIdx map[string][]planLink, s *LocalSubscription, r *RemoteSubscription) *Finding {
	if !TraitsFor(provider).ChecksScheduleTermsDrift || !s.IsLive() || (!remoteLive(r.Status) && !r.Paused) || s.TierChangePending {
		return nil
	}
	drift := map[string]any{}
	// NMI bills the price OpenRails expects next: a scheduled change was
	// already applied to the schedule when it was accepted.
	billed := s.PriceID
	if s.ScheduledPriceID != nil {
		billed = s.ScheduledPriceID
	}
	var price *LocalPrice
	if billed != nil {
		for i := range idx.prices {
			if idx.prices[i].ID == *billed {
				price = &idx.prices[i]
			}
		}
	}
	if mapped := mappedPrice(planIdx, r.PlanID); mapped != nil && price != nil && mapped.ID != price.ID {
		price = nil
	}
	if price != nil {
		// NMI's schedule names no currency: its amount is read in the
		// price's, and one not exact there is drift, not a rounding.
		if r.Amount != "" {
			remote, err := moneyutil.DecimalToRailMinor(price.Currency, r.Amount)
			local, lerr := moneyutil.NativeToRailMinorExact(price.Currency, price.Amount)
			if lerr == nil && (err != nil || (remote > 0 && remote != local)) {
				drift["local_amount"] = moneyutil.FormatAmount(price.Amount, price.Currency)
				drift["remote_amount"] = fmt.Sprintf("%s %s", r.Amount, moneyutil.NormalizeCurrency(price.Currency))
			}
		}
		// A schedule whose amount OpenRails changed in place keeps its original
		// plan id; the plan matters only when the billed amount is not the
		// expected one.
		if r.PlanID != "" && len(drift) > 0 {
			linked := false
			for _, name := range localRailNames(provider) {
				for _, cfg := range models.PSPLinksOnRail(price.PSPLinks, models.Rail(name)) {
					linked = linked || strings.TrimSpace(cfg["plan_id"]) == r.PlanID
				}
			}
			if !linked {
				drift["plan_id"] = map[string]any{"remote": r.PlanID}
			}
		}
	}
	if s.PaymentMethodID != nil && r.CustomerID != "" {
		if pm := idx.pmByID[*s.PaymentMethodID]; pm != nil && pm.RailCustomerRef != r.CustomerID {
			drift["customer_vault_id"] = map[string]any{"local": pm.RailCustomerRef, "remote": r.CustomerID}
		}
	}
	if r.Paused {
		drift["paused"] = true
	}
	if len(drift) == 0 {
		return nil
	}
	remote := remoteSubEvidence(r)
	remote["drift"] = drift
	localEv := localSubEvidence(s)
	localEv["drift_class"] = string(DriftClassTermsMismatch)
	subID := billing.SubscriptionID(s.ID)
	recommend.NewOffers(recommend.ActionAdoptOrRevive, map[string]recommend.ActionOffer{
		recommend.ActionAdoptOrRevive:          recommend.AdoptOrReviveParams(subID, billing.PSPID{}, s.RailSubscriptionID),
		recommend.ActionCancelProviderSchedule: recommend.CancelProviderScheduleParams(billing.PSPID{}, s.RailSubscriptionID, subID),
	}).Apply(localEv)
	return &Finding{
		Provider:          provider,
		Type:              FindingProviderScheduleDrift,
		SubjectKey:        s.ID.String(),
		Severity:          SeverityHigh,
		Status:            FindingStatusRequiresReview,
		LocalEvidence:     localEv,
		RemoteEvidence:    remote,
		RecommendedAction: "the provider-owned schedule changed at the provider (" + strings.Join(driftFields(drift), ", ") + "); adopt the provider's terms locally (adopt_or_revive), stop the schedule (cancel_provider_schedule), or dismiss",
	}
}

func driftFields(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// diffDuplicates covers PS-8: one subject carrying multiple live
// subscriptions at the rail (same tier locally, or several unmatched
// remote subscriptions on the same identity).
func diffDuplicates(provider Provider, idx *localIndex, ridx *remoteIndex) []Finding {
	type group struct {
		key   string
		subs  []*RemoteSubscription
		local []*LocalSubscription
	}
	groups := map[string]*group{}

	addGroup := func(key string, r *RemoteSubscription, l *LocalSubscription) {
		g, ok := groups[key]
		if !ok {
			g = &group{key: key}
			groups[key] = g
		}
		g.subs = append(g.subs, r)
		if l != nil {
			g.local = append(g.local, l)
		}
	}

	for _, r := range ridx.subByPSID {
		if !remoteLive(r.Status) {
			continue
		}
		if l, ok := idx.byPSID[r.RailSubscriptionID]; ok {
			// A tier group makes products mutually exclusive. Without one,
			// independent products may legitimately bill the same customer.
			scope := "tier:" + l.TierGroup
			if l.TierGroup == "" {
				scope = "product:" + l.ProductID.String()
			}
			addGroup("subject:"+l.CustomerID.String()+"|"+scope, r, l)
			continue
		}
		// Unmatched: duplicates on the same rail-side identity + plan.
		ident := strings.ToLower(strings.TrimSpace(r.Email))
		if ident == "" {
			ident = r.CustomerID
		}
		if ident == "" {
			continue
		}
		addGroup("remote:"+ident+"|plan:"+r.PlanID, r, nil)
	}

	var findings []Finding
	for _, g := range groups {
		if len(g.subs) < 2 {
			continue
		}
		remoteEv := map[string]any{"live_remote_subscriptions": len(g.subs)}
		var subEv []map[string]any
		for _, r := range g.subs {
			subEv = append(subEv, remoteSubEvidence(r))
		}
		remoteEv["subscriptions"] = subEv
		var localEv map[string]any
		if len(g.local) > 0 {
			var l []map[string]any
			for _, s := range g.local {
				l = append(l, localSubEvidence(s))
			}
			localEv = map[string]any{"matched_subscriptions": l}
		}
		findings = append(findings, Finding{
			Provider:          provider,
			Type:              FindingDuplicateSubscriptions,
			SubjectKey:        g.key,
			Severity:          SeverityHigh,
			Status:            FindingStatusAdminRequired,
			RequiresAdmin:     true,
			LocalEvidence:     localEv,
			RemoteEvidence:    remoteEv,
			RecommendedAction: "one subject is billed by multiple live rail subscriptions; pick the keeper, cancel the duplicate AT the rail and refund the double charge (remote action, admin-only)",
		})
	}
	sort.Slice(findings, func(i, j int) bool { return findings[i].SubjectKey < findings[j].SubjectKey })
	return findings
}

// ccbillLapseInDoubt reports a local end, a lapse or its member's cancel,
// the roster contradicts: it cut paid access short, or the roster still lists
// the member 48 hours after it.
func ccbillLapseInDoubt(provider Provider, s *LocalSubscription, now time.Time) bool {
	if !TraitsFor(provider).ChecksLapseInDoubt ||
		(s.Status != string(models.StatusEnded) && !s.CancelAtPeriodEnd) ||
		s.EndReason != string(models.EndReasonDunningExhausted) && s.EndReason != string(models.EndReasonUnpaidCutoff) && s.EndReason != string(models.EndReasonUser) && s.EndReason != string(models.EndReasonUnknown) {
		return false
	}
	end := s.EndedAt
	if end == nil && s.CancelAtPeriodEnd {
		end = s.CurrentPeriodEndsAt
	}
	if end == nil {
		return false
	}
	// The paid bill keeps its original boundary when the cancel truncates access.
	cutShort := s.PaidPeriodEndsAt != nil && end.Before(*s.PaidPeriodEndsAt)
	return cutShort || now.Sub(*end) > 48*time.Hour
}

// stoppedRebillingOnly reports a canceled remote whose provider only stopped
// rebilling, its member keeping the time paid for.
func stoppedRebillingOnly(provider Provider, r *RemoteSubscription) bool {
	if r == nil || r.Status != SubscriptionStatusCanceled {
		return false
	}
	return slices.Contains(TraitsFor(provider).StoppedRebillingOnlyRawStatuses, r.RawStatus)
}
