package reconcile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/shared/cadence"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// localIndex precomputes the lookups the diff checks share.
type localIndex struct {
	byPSID              map[string]*LocalSubscription
	byID                map[uuid.UUID]*LocalSubscription
	byEmail             map[string][]*LocalSubscription
	bySubject           map[uuid.UUID][]*LocalSubscription
	pmByRailCustomerRef map[string]*LocalPaymentMethod
	pmByID              map[uuid.UUID]*LocalPaymentMethod
	prices              []LocalPrice
}

func buildLocalIndex(local *LocalState) *localIndex {
	idx := &localIndex{
		byPSID:              map[string]*LocalSubscription{},
		byID:                map[uuid.UUID]*LocalSubscription{},
		byEmail:             map[string][]*LocalSubscription{},
		bySubject:           map[uuid.UUID][]*LocalSubscription{},
		pmByRailCustomerRef: map[string]*LocalPaymentMethod{},
		pmByID:              map[uuid.UUID]*LocalPaymentMethod{},
	}
	for i := range local.Subscriptions {
		s := &local.Subscriptions[i]
		idx.byID[s.ID] = s
		idx.bySubject[s.CustomerID] = append(idx.bySubject[s.CustomerID], s)
		if s.RailSubscriptionID != "" {
			// Prefer the live row when several local rows share one rail
			// subscription id (supersede history).
			if prev, ok := idx.byPSID[s.RailSubscriptionID]; !ok || (!prev.IsLive() && s.IsLive()) {
				idx.byPSID[s.RailSubscriptionID] = s
			}
		}
		if email := strings.ToLower(strings.TrimSpace(s.CustomerEmail)); email != "" {
			idx.byEmail[email] = append(idx.byEmail[email], s)
		}
	}
	for i := range local.PaymentMethods {
		pm := &local.PaymentMethods[i]
		idx.pmByRailCustomerRef[pm.RailCustomerRef] = pm
		idx.pmByID[pm.ID] = pm
	}
	idx.prices = local.Prices
	return idx
}

// planLink is one (price, local rail name) pair whose provider link
// carries a given remote plan id.
type planLink struct {
	price    *LocalPrice
	railName string
}

// planLinkIDKeys are the provider-link config keys that hold a rail-side
// plan/price identifier (plan_pda: solana remote plan ids are the plan PDA).
var planLinkIDKeys = []string{"plan_id", "price_id", "recurring_billing_option_id", "plan_pda"}

// buildPlanIndex maps remote plan ids onto local prices via the catalog
// provider_links blobs, restricted to the provider's local rail names. Blobs
// key on the merchant's ACCOUNT key with the rail recorded in each entry —
// two accounts carrying the same plan id on one price dedup to a single link.
func buildPlanIndex(provider Provider, prices []LocalPrice) map[string][]planLink {
	idx := map[string][]planLink{}
	names := localRailNames(provider)
	for i := range prices {
		p := &prices[i]
		for _, name := range names {
			seen := map[string]struct{}{}
			for _, cfg := range models.PSPLinksOnRail(p.PSPLinks, models.Rail(name)) {
				for _, key := range planLinkIDKeys {
					id := strings.TrimSpace(cfg[key])
					if id == "" {
						continue
					}
					if _, dup := seen[id]; dup {
						continue
					}
					seen[id] = struct{}{}
					idx[id] = append(idx[id], planLink{price: p, railName: name})
				}
			}
		}
	}
	return idx
}

// remoteIndex precomputes snapshot lookups.
type remoteIndex struct {
	subByPSID               map[string]*RemoteSubscription
	subsByCust              map[string][]*RemoteSubscription
	remoteByRailCustomerRef map[string]*RemotePaymentMethod
	remoteByMethod          map[string]*RemotePaymentMethod
	liveSubByPSID           map[string]bool
}

func remoteLive(status SubscriptionStatus) bool {
	switch status {
	case SubscriptionStatusActive, SubscriptionStatusPastDue:
		return true
	}
	return false
}

func buildRemoteIndex(snap *RemoteSnapshot) *remoteIndex {
	idx := &remoteIndex{
		subByPSID:               map[string]*RemoteSubscription{},
		subsByCust:              map[string][]*RemoteSubscription{},
		remoteByRailCustomerRef: map[string]*RemotePaymentMethod{},
		remoteByMethod:          map[string]*RemotePaymentMethod{},
		liveSubByPSID:           map[string]bool{},
	}
	for i := range snap.Subscriptions {
		r := &snap.Subscriptions[i]
		if r.RailSubscriptionID == "" {
			continue
		}
		// On duplicate snapshot entries for one rail subscription id
		// (CCBill: ACTIVEMEMBERS roster + a windowed termination event), the
		// point-in-time roster entry (live) wins.
		if prev, ok := idx.subByPSID[r.RailSubscriptionID]; !ok || (!remoteLive(prev.Status) && remoteLive(r.Status)) {
			idx.subByPSID[r.RailSubscriptionID] = r
		}
		if r.CustomerID != "" {
			idx.subsByCust[r.CustomerID] = append(idx.subsByCust[r.CustomerID], r)
		}
	}
	for psid, r := range idx.subByPSID {
		idx.liveSubByPSID[psid] = remoteLive(r.Status)
	}
	for i := range snap.PaymentMethods {
		v := &snap.PaymentMethods[i]
		if v.RailCustomerRef == "" {
			continue
		}
		// The first entry of a vault is its primary card.
		if _, seen := idx.remoteByRailCustomerRef[v.RailCustomerRef]; !seen {
			idx.remoteByRailCustomerRef[v.RailCustomerRef] = v
		}
		if v.RailMethodRef != "" {
			idx.remoteByMethod[v.RailCustomerRef+"\x1f"+v.RailMethodRef] = v
		}
	}
	return idx
}

// TxnBreadcrumbs are the correlation hints fetchers preserve in
// RemoteTransaction.Raw: NMI keeps order_id / customer_vault_id / email,
// Stripe objects carry customer / invoice / charge.
type TxnBreadcrumbs struct {
	OrderID         string `json:"order_id"`
	CustomerVaultID string `json:"customer_vault_id"`
	Email           string `json:"email"`
	Customer        string `json:"customer"`
	Invoice         string `json:"invoice"`
	Charge          string `json:"charge"`
	PaymentIntent   string `json:"payment_intent"`
}

// DecodeBreadcrumbs extracts correlation hints from a raw transaction payload.
func DecodeBreadcrumbs(raw json.RawMessage) TxnBreadcrumbs {
	var bc TxnBreadcrumbs
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &bc)
	}
	return bc
}

func decodeBreadcrumbs(raw json.RawMessage) TxnBreadcrumbs {
	return DecodeBreadcrumbs(raw)
}

// parseRebillOrderID extracts the local subscription uuid from the dunning
// worker's order_id breadcrumb `rebill-<subscriptionID>-<unixPeriodEnd>`, or
// from a bare local-subscription-uuid order id (purchase signup shape).
func parseRebillOrderID(orderID string) (uuid.UUID, bool) {
	orderID = strings.TrimSpace(orderID)
	if orderID == "" {
		return uuid.Nil, false
	}
	if rest, ok := strings.CutPrefix(orderID, "rebill-"); ok {
		if i := strings.LastIndex(rest, "-"); i > 0 {
			if id, err := uuid.Parse(rest[:i]); err == nil {
				return id, true
			}
		}
		return uuid.Nil, false
	}
	if id, err := uuid.Parse(orderID); err == nil {
		return id, true
	}
	return uuid.Nil, false
}

// correlator resolves a remote transaction to a local subscription, never
// guessing: zero or multiple candidates surface as ambiguous.
type correlator struct {
	local  *localIndex
	remote *remoteIndex
}

// subForTxn resolves the local subscription a remote transaction belongs to.
// how documents the successful path; ambiguous=true means candidates existed
// but identity could not be pinned to exactly one subscription.
func (c *correlator) subForTxn(provider Provider, t *RemoteTransaction) (sub *LocalSubscription, how string, ambiguous bool) {
	if t.ProviderBill != nil {
		if s := c.local.byPSID[t.ProviderBill.BillSubscriptionID()]; s != nil && s.CollectionPolicy == models.CollectionPolicyProvider {
			return s, "verified_invoice", false
		}
	}
	if TraitsFor(provider).CorrelatesByScheduleVaultOrder {
		return c.nmiSubForTxn(t)
	}
	// 1. Direct rail subscription id (CCBill, Solana).
	if t.SubscriptionID != "" {
		if s, ok := c.local.byPSID[t.SubscriptionID]; ok && s.CollectionPolicy != models.CollectionPolicyEngine {
			return s, "rail_subscription_id", false
		}
	}

	bc := decodeBreadcrumbs(t.Raw)

	// 2. NMI order_id breadcrumb (`rebill-<subID>-<unix>` or the local
	// subscription uuid set at signup).
	if id, ok := parseRebillOrderID(bc.OrderID); ok {
		if s, ok := c.local.byID[id]; ok && s.CollectionPolicy != models.CollectionPolicyEngine {
			return s, "order_id", false
		}
	}

	// 3. Vault/customer id -> local payment method -> that subject's
	// subscriptions; unique match only.
	for _, railCustomerRef := range []string{bc.CustomerVaultID, bc.Customer} {
		if railCustomerRef == "" {
			continue
		}
		if pm, ok := c.local.pmByRailCustomerRef[railCustomerRef]; ok {
			// Only the subject's subscriptions billing this vault: a customer's
			// other membership (another vault, or engine-billed) never absorbs
			// a charge on it.
			var subs []*LocalSubscription
			for _, s := range c.local.bySubject[pm.CustomerID] {
				if s.CollectionPolicy == models.CollectionPolicyEngine {
					continue
				}
				if s.PaymentMethodID != nil {
					if billed := c.local.pmByID[*s.PaymentMethodID]; billed != nil && billed.RailCustomerRef == railCustomerRef {
						subs = append(subs, s)
					}
				}
			}
			if s, ok := uniqueSub(subs); ok {
				return s, "vault_id", false
			}
			if len(subs) > 1 {
				ambiguous = true
			}
		}
		// 4. Same customer id on a remote subscription whose rail
		// subscription id matches locally (Stripe charges: customer ->
		// subscription roster -> local).
		var candidates []*LocalSubscription
		for _, r := range c.remote.subsByCust[railCustomerRef] {
			if s, ok := c.local.byPSID[r.RailSubscriptionID]; ok && s.CollectionPolicy != models.CollectionPolicyEngine {
				candidates = append(candidates, s)
			}
		}
		if s, ok := uniqueSub(candidates); ok {
			return s, "customer_id", false
		}
		if len(candidates) > 1 {
			ambiguous = true
		}
	}

	// 5. Email fallback; unique match only.
	if email := strings.ToLower(strings.TrimSpace(bc.Email)); email != "" {
		var subs []*LocalSubscription
		for _, sub := range c.local.byEmail[email] {
			if sub.CollectionPolicy != models.CollectionPolicyEngine {
				subs = append(subs, sub)
			}
		}
		if s, ok := uniqueSub(subs); ok {
			return s, "email", false
		}
		if len(subs) > 1 {
			ambiguous = true
		}
	}

	return nil, "", ambiguous
}

// NMI API sales can be invoices, engine collections, or unrelated purchases on
// the same vault. They are not provider-scheduled subscription payments merely
// because one local subscription shares that customer's card or email.
func (c *correlator) nmiSubForTxn(t *RemoteTransaction) (*LocalSubscription, string, bool) {
	providerOwned := func(s *LocalSubscription) bool {
		return s != nil && s.CollectionPolicy == models.CollectionPolicyNMISchedule && s.RailSubscriptionID != ""
	}
	if t.SubscriptionID != "" {
		if sub := c.local.byPSID[t.SubscriptionID]; providerOwned(sub) {
			return sub, "rail_subscription_id", false
		}
		return nil, "canonical_operation_required", false
	}
	bc := decodeBreadcrumbs(t.Raw)
	if id, ok := parseRebillOrderID(bc.OrderID); ok {
		if sub := c.local.byID[id]; sub != nil {
			if providerOwned(sub) {
				return sub, "order_id", false
			}
			return nil, "canonical_operation_required", false
		}
	}
	if !nmiRecurringTransaction(t) {
		return nil, "canonical_operation_required", false
	}
	remote := c.remote.subsByCust[bc.CustomerVaultID]
	if bc.CustomerVaultID == "" || len(remote) != 1 {
		return nil, "", len(remote) > 1
	}
	// Only the recurring module's own sale can fall back to its unique saved
	// vault relationship. Ambiguous historical/live schedules stay unresolved.
	var candidates []*LocalSubscription
	if bc.CustomerVaultID != "" {
		for _, sub := range c.local.byID {
			if !providerOwned(sub) || sub.PaymentMethodID == nil {
				continue
			}
			if method := c.local.pmByID[*sub.PaymentMethodID]; method != nil && method.RailCustomerRef == bc.CustomerVaultID {
				candidates = append(candidates, sub)
			}
		}
	}
	if len(candidates) == 1 && candidates[0].RailSubscriptionID == remote[0].RailSubscriptionID {
		return candidates[0], "vault_id", false
	}
	return nil, "", len(candidates) > 1
}

func nmiRecurringTransaction(t *RemoteTransaction) bool {
	var evidence struct {
		Action struct {
			Source string `json:"source"`
		} `json:"action"`
	}
	return json.Unmarshal(t.Raw, &evidence) == nil && strings.EqualFold(strings.TrimSpace(evidence.Action.Source), "recurring")
}

// uniqueSub returns the single subscription of a candidate set, preferring a
// single LIVE one when the set mixes a live row with its dead predecessors.
func uniqueSub(subs []*LocalSubscription) (*LocalSubscription, bool) {
	if len(subs) == 1 {
		return subs[0], true
	}
	var live []*LocalSubscription
	for _, s := range subs {
		if s.IsLive() {
			live = append(live, s)
		}
	}
	if len(live) == 1 {
		return live[0], true
	}
	return nil, false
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
	// says the roster covered everything; the circuit breaker and the
	// cancellation cap guard it upstream.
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
		RemoteEvidence:    remoteEv,
		RecommendedAction: "the rail is billing a subscription OpenRails does not know; investigate and either import it locally or cancel it at the rail (remote action, admin-only). Advisory runs never auto-create",
	}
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
			f.LocalEvidence = map[string]any{"email_candidates": matches}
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
	// The start is the provider's own statement of it; the current period's
	// start (Stripe's) is no start. Without one it is the earliest evidence.
	if r.StartedAt != nil {
		action.StartedAt, action.StartStated = r.StartedAt.UTC(), true
	} else {
		action.StartedAt = remoteEarliest(snap, r)
	}
	// subscriptions_valid_period_check: only carry the period start when it precedes the end.
	if r.LastBilledAt != nil && (r.NextBillingAt == nil || r.LastBilledAt.Before(*r.NextBillingAt)) {
		action.PeriodStartsAt = r.LastBilledAt
	}
	unreadableCharges := unreadableBillChargeSet(snap)
	if t := latestChargeForRemoteSub(snap, r); t != nil {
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

// resolvePS1Identity resolves the remote subscription's owner through the
// engine's existing matcher surfaces: the vault/customer id against local
// payment methods, then the email against local subscriptions. Exactly one
// DISTINCT subject across both is a resolution; zero or multiple is not
// (never guess).
func resolvePS1Identity(r *RemoteSubscription, idx *localIndex) (uuid.UUID, string, string) {
	subjects := map[uuid.UUID]string{} // subject -> how it matched (vault wins)
	if r.CustomerID != "" {
		if pm, ok := idx.pmByRailCustomerRef[r.CustomerID]; ok {
			subjects[pm.CustomerID] = "vault_id"
		}
	}
	if email := strings.ToLower(strings.TrimSpace(r.Email)); email != "" {
		for _, s := range idx.byEmail[email] {
			if _, ok := subjects[s.CustomerID]; !ok {
				subjects[s.CustomerID] = "email"
			}
		}
	}
	switch len(subjects) {
	case 0:
		return uuid.Nil, "", "identity unresolved: no local vault/email match"
	case 1:
		for id, via := range subjects {
			return id, via, ""
		}
	}
	return uuid.Nil, "", fmt.Sprintf("identity ambiguous: %d candidate subjects", len(subjects))
}

// resolvePS1Plan maps the remote plan id onto exactly one local price via the
// catalog provider_links.
func resolvePS1Plan(r *RemoteSubscription, planIdx map[string][]planLink) (planLink, string) {
	planID := strings.TrimSpace(r.PlanID)
	if planID == "" {
		return planLink{}, "plan unresolved: remote record carries no plan id"
	}
	if r.Items > 1 {
		return planLink{}, fmt.Sprintf("plan unresolved: the provider bills it as %d prices, and a subscription is held on one", r.Items)
	}
	links := planIdx[planID]
	switch len(links) {
	case 0:
		return planLink{}, fmt.Sprintf("plan unresolved: no local price carries a provider link for plan %q", planID)
	case 1:
		return links[0], ""
	}
	return planLink{}, fmt.Sprintf("plan ambiguous: %d local prices carry provider links for plan %q", len(links), planID)
}

// latestChargeForRemoteSub finds the snapshot's most recent successful sale
// attributable to the remote subscription (direct subscription linkage, or a
// matching vault/customer breadcrumb).
func latestChargeForRemoteSub(snap *RemoteSnapshot, r *RemoteSubscription) *RemoteTransaction {
	var best *RemoteTransaction
	for _, t := range chargesForRemoteSub(snap, r) {
		if best == nil || t.OccurredAt.After(best.OccurredAt) {
			best = t
		}
	}
	return best
}

// remoteEarliest is the earliest evidence a remote subscription had begun:
// its earliest approved charge in the read, else the read itself.
func remoteEarliest(snap *RemoteSnapshot, r *RemoteSubscription) time.Time {
	at := snap.FetchedAt.UTC()
	for _, t := range chargesForRemoteSub(snap, r) {
		if t.OccurredAt.Before(at) {
			at = t.OccurredAt.UTC()
		}
	}
	return at
}

// chargesForRemoteSub are the read's approved charges of a remote
// subscription: those naming it, else those of its sole customer.
func chargesForRemoteSub(snap *RemoteSnapshot, r *RemoteSubscription) []*RemoteTransaction {
	var out []*RemoteTransaction
	for i := range snap.Transactions {
		t := &snap.Transactions[i]
		if t.Type != TransactionTypeSale || !t.Success || t.TransactionID == "" || !t.positive() {
			continue
		}
		matched := t.SubscriptionID != "" && t.SubscriptionID == r.RailSubscriptionID
		if !matched && r.CustomerID != "" {
			if TraitsFor(snap.Provider).VaultChargeRequiresRecurring {
				if !nmiRecurringTransaction(t) {
					continue
				}
				candidates := 0
				for _, candidate := range snap.Subscriptions {
					if candidate.CustomerID == r.CustomerID {
						candidates++
					}
				}
				if candidates != 1 {
					continue
				}
			}
			bc := decodeBreadcrumbs(t.Raw)
			matched = bc.CustomerVaultID == r.CustomerID || bc.Customer == r.CustomerID
		}
		if matched {
			out = append(out, t)
		}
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
		SyncStatus:         s.SyncStatus,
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

// compareStatuses diffs one matched (local, remote) subscription pair into
// PS-2/PS-3 findings; the enforce instruction is a decider invocation.
func compareStatuses(provider Provider, snap *RemoteSnapshot, s *LocalSubscription, r *RemoteSubscription, now time.Time, opts diffOptions) []Finding {
	if r.Status == SubscriptionStatusUnknown {
		return nil // the provider declared nothing comparable
	}

	localLive := s.IsLive()
	remoteDead := r.Status == SubscriptionStatusCanceled || r.Status == SubscriptionStatusExpired
	if !localLive && s.IsUnverified() {
		// An unverified row awaits its provider and is never ended: the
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
		f := Finding{
			Provider:          provider,
			Type:              FindingLocalActiveRemoteDead,
			SubjectKey:        s.ID.String(),
			Severity:          SeverityHigh,
			Status:            FindingStatusReconcileRequired,
			LocalEvidence:     localSubEvidence(s),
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
		// Never auto-resurrect a locally-terminated subscription; this is
		// either a recorded-but-unexecuted delete (intent annotation) or an
		// orphan the admin must cancel AT the rail.
		f := Finding{
			Provider:          provider,
			Type:              FindingStatusMismatch,
			SubjectKey:        s.ID.String(),
			Severity:          SeverityMedium,
			Status:            FindingStatusAdminRequired,
			RequiresAdmin:     true,
			LocalEvidence:     localSubEvidence(s),
			RemoteEvidence:    remoteSubEvidence(r),
			RecommendedAction: "subscription is terminated locally but the rail still bills it; cancel it AT the rail (remote action, admin-only)",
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
			f.RecommendedAction = "subscription ended locally but its OpenRails-owned schedule still bills at the rail; cancel_provider_schedule stops it"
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
	return &Finding{
		Provider:          provider,
		Type:              FindingProviderScheduleDrift,
		SubjectKey:        s.ID.String(),
		Severity:          SeverityHigh,
		Status:            FindingStatusRequiresReview,
		LocalEvidence:     localSubEvidence(s),
		RemoteEvidence:    remote,
		RecommendedAction: "the provider-owned schedule changed at the provider (" + strings.Join(driftFields(drift), ", ") + "); confirm the change with the customer and correct the catalog or the schedule — OpenRails never edits a provider-owned schedule on its own",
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

// unresolvedAliases are the successful sales naming a PaymentIntent that no
// local payment records by their own id: without the rail's resolver, whether
// one is the PaymentIntent's recorded payment is unknown.
func unresolvedAliases(snap *RemoteSnapshot, payments map[string]*LocalPayment) map[string]bool {
	out := map[string]bool{}
	for _, t := range snap.Transactions {
		if t.Type == TransactionTypeSale && t.Success && payments[t.TransactionID] == nil && decodeBreadcrumbs(t.Raw).PaymentIntent != "" {
			out[t.TransactionID] = true
		}
	}
	return out
}

// diffTransactions covers PS-4 (missing charge), PS-5 (unrecorded refund) and
// PS-6 (chargeback vs live subscription).
func diffTransactions(provider Provider, snap *RemoteSnapshot, idx *localIndex, corr *correlator, paymentsByTxnID map[string]*LocalPayment, traits ProviderTraits, now time.Time, opts diffOptions) []Finding {
	caps := snap.Capabilities
	var findings []Finding
	unreadableCharges := unreadableBillChargeSet(snap)

	var conflicts map[string]bool
	conflict := "Stripe charge contradicts its retained PaymentIntent allocation"
	switch {
	case opts.ResolvePaymentAliases != nil:
		conflicts = opts.ResolvePaymentAliases(snap, paymentsByTxnID)
	case traits.UsesPaymentIntentAliases:
		conflicts, conflict = unresolvedAliases(snap, paymentsByTxnID), "the charge's PaymentIntent allocation could not be resolved; review it before recording it"
	}

	for i := range snap.Transactions {
		t := &snap.Transactions[i]
		if len(conflicts) > 0 {
			bc := decodeBreadcrumbs(t.Raw)
			if conflicts[t.TransactionID] || conflicts[bc.PaymentIntent] || conflicts[bc.Charge] {
				kind := FindingChargeMissingLocal
				if t.Type == TransactionTypeRefund {
					kind = FindingRefundUnrecorded
				}
				findings = append(findings, Finding{Provider: provider, Type: kind, SubjectKey: t.TransactionID, Severity: SeverityHigh, Status: FindingStatusRequiresReview, RequiresAdmin: true, RemoteEvidence: remoteTxnEvidence(t), RecommendedAction: conflict})
				continue
			}
		}

		switch t.Type {
		case TransactionTypeVoid:
			if !t.Success || t.TransactionID == "" || t.AmountCents <= 0 {
				continue
			}
			known := paymentsByTxnID[t.TransactionID]
			finding := Finding{Provider: provider, Type: FindingReversalUnlinked, SubjectKey: t.TransactionID, Severity: SeverityHigh, Status: FindingStatusRequiresReview, RequiresAdmin: true,
				RemoteEvidence: remoteTxnEvidence(t), RecommendedAction: "provider reports a voided sale; reconcile its retained or missing billing allocation before collection resumes; observation does not create a refund"}
			if known != nil {
				finding.LocalEvidence = map[string]any{"payment_id": known.ID.String(), "status": known.Status, "amount_cents": strconv.FormatInt(known.AmountCents, 10), "currency": known.Currency}
				if known.UsageInvoiceID != nil {
					finding.LocalEvidence["invoice_id"] = known.UsageInvoiceID.String()
				}
			}
			findings = append(findings, finding)
		case TransactionTypeSale:
			if !t.Success || t.TransactionID == "" || snap.ReversalsOnly {
				continue
			}
			if payment, ok := paymentsByTxnID[t.TransactionID]; ok {
				if payment.UsageInvoiceID != nil && (payment.AmountCents != t.AmountCents || !strings.EqualFold(payment.Currency, t.Currency)) {
					findings = append(findings, Finding{Provider: provider, Type: FindingChargeMissingLocal, SubjectKey: t.TransactionID, Severity: SeverityHigh, Status: FindingStatusRequiresReview, RequiresAdmin: true,
						LocalEvidence: map[string]any{"invoice_id": payment.UsageInvoiceID.String(), "amount_cents": strconv.FormatInt(payment.AmountCents, 10), "currency": payment.Currency}, RemoteEvidence: remoteTxnEvidence(t),
						RecommendedAction: "provider charge contradicts the usage invoice's canonical receipt; reconcile the exact operation before collection resumes"})
				}
				continue
			}
			// Wallet-scan discoveries route on their verdict envelope (before
			// the amount gate: unpriced discoveries must still park).
			if f, ok := makeSolanaDiscoveryPS4(provider, t); ok {
				findings = append(findings, f)
				continue
			}
			if !t.positive() {
				continue
			}
			if unreadableCharges[t.TransactionID] {
				// The invoice behind this charge could not be read and is
				// already surfaced as pull.bill.unresolved; do not queue a
				// doomed backfill apply without verified bill evidence.
				continue
			}
			findings = append(findings, makePS4(provider, t, corr, now, opts.Materialize)...)

		case TransactionTypeRefund:
			if !caps.Refunds || !t.Success || t.TransactionID == "" {
				continue
			}
			if f, ok := makePS5(provider, t, corr, paymentsByTxnID, traits, now, opts); ok {
				findings = append(findings, f)
			}

		case TransactionTypeChargeback:
			if !caps.Chargebacks {
				continue
			}
			if f, ok := makePS6(provider, t, corr, paymentsByTxnID, traits); ok {
				findings = append(findings, f)
			}
		}
	}
	return findings
}

func unreadableBillChargeSet(snap *RemoteSnapshot) map[string]bool {
	if snap == nil || len(snap.UnreadableBills) == 0 {
		return nil
	}
	out := map[string]bool{}
	for _, b := range snap.UnreadableBills {
		for _, ch := range b.ChargeIDs {
			if ch != "" {
				out[ch] = true
			}
		}
	}
	return out
}

func unreadableBillSubject(b UnreadableBill) string {
	if id := strings.TrimSpace(b.InvoiceID); id != "" {
		return "invoice:" + id
	}
	if len(b.ChargeIDs) > 0 && strings.TrimSpace(b.ChargeIDs[0]) != "" {
		return receiptSubject(strings.TrimSpace(b.ChargeIDs[0]))
	}
	sum := sha256.Sum256([]byte(b.SubscriptionID + "\x00" + b.Reason))
	return "invoice:unknown:" + hex.EncodeToString(sum[:6])
}

func diffUnreadableBills(provider Provider, snap *RemoteSnapshot, idx *localIndex) []Finding {
	findings := make([]Finding, 0, len(snap.UnreadableBills))
	for _, b := range snap.UnreadableBills {
		remoteEv := map[string]any{"error": b.Reason}
		if b.InvoiceID != "" {
			remoteEv["invoice_id"] = b.InvoiceID
		}
		if b.SubscriptionID != "" {
			remoteEv["subscription_id"] = b.SubscriptionID
		}
		if len(b.ChargeIDs) > 0 {
			remoteEv["charge_ids"] = slices.Clone(b.ChargeIDs)
		}
		var localEv map[string]any
		if b.SubscriptionID != "" {
			if sub := idx.byPSID[b.SubscriptionID]; sub != nil {
				localEv = localSubEvidence(sub)
			}
		}
		findings = append(findings, Finding{
			Provider:          provider,
			Type:              FindingType(FindingBillUnresolved),
			SubjectKey:        unreadableBillSubject(b),
			Severity:          SeverityHigh,
			Status:            FindingStatusRequiresReview,
			RequiresAdmin:     true,
			LocalEvidence:     localEv,
			RemoteEvidence:    remoteEv,
			RecommendedAction: "provider invoice could not be read or verified (" + b.Reason + "); inspect it at the provider and replay once corrected",
		})
	}
	return findings
}

// finalCancelForRefund reports a cancellation reason that stands even if the
// provider bills again (unlike expired/lapsed ends, which a renewal refutes).
func finalCancelForRefund(cancelType string) bool {
	switch models.CancelType(cancelType) {
	case models.CancelTypeUser, models.CancelTypeMerchant, models.CancelTypeChargeback, models.CancelTypeUpgrade:
		return true
	}
	return false
}

// chargedAfterCancel: the provider charged a subscription after OpenRails
// canceled it for good, within the actionable refundability window. An expired
// cancel is excluded: a later provider charge proves that membership alive
// again. A dirty legacy canceled_at predating started_at is ignored in favor
// of ended_at.
func chargedAfterCancel(status string, cancelAtPeriodEnd bool, cancelType string, startedAt, canceledAt, endedAt *time.Time, at, now time.Time) bool {
	if (status != string(models.StatusEnded) && !cancelAtPeriodEnd) || !finalCancelForRefund(cancelType) {
		return false
	}
	canceled := incidents.EffectiveCancelAt(status == string(models.StatusEnded), startedAt, canceledAt, endedAt)
	if canceled == nil || !at.After(*canceled) {
		return false
	}
	return incidents.WithinRefundWindow(at, now)
}

func makePS4(provider Provider, t *RemoteTransaction, corr *correlator, now time.Time, materialize bool) []Finding {
	sub, how, ambiguous := corr.subForTxn(provider, t)
	f := Finding{
		Provider:       provider,
		Type:           FindingChargeMissingLocal,
		SubjectKey:     t.TransactionID,
		Severity:       SeverityHigh,
		Status:         FindingStatusReconcileRequired,
		RemoteEvidence: remoteTxnEvidence(t),
	}
	switch {
	case sub == nil:
		f.Status = FindingStatusAdminRequired
		f.RequiresAdmin = true
		if how == "canonical_operation_required" {
			f.RemoteEvidence["recovery_blocked"] = how
			f.RecommendedAction = "NMI API charge cannot be assigned by vault or email; reconcile its exact accepted operation and receipt, or resolve missing operation identity before collection resumes"
		} else if ambiguous {
			f.RecommendedAction = "rail charge has no local payment and its identity matches MULTIPLE local candidates; resolve manually (never guess)"
		} else {
			f.RecommendedAction = "rail charge has no local payment and no local identity could be resolved; investigate manually"
		}
		return []Finding{f}
	case sub.PriceID == nil:
		f.Status = FindingStatusAdminRequired
		f.RequiresAdmin = true
		f.LocalEvidence = localSubEvidence(sub)
		f.RecommendedAction = "rail charge correlates to a local subscription without a price; backfill manually"
		return []Finding{f}
	default:
		f.LocalEvidence = localSubEvidence(sub)
		f.LocalEvidence["correlated_via"] = how
		currency, inherited := txnCurrency(t, sub.PriceCurrency)
		minor, err := t.minorIn(currency)
		if err != nil {
			f.Status = FindingStatusAdminRequired
			f.RequiresAdmin = true
			f.RecommendedAction = "rail charge has no local payment and its amount is not exact in the currency it is recorded in (" + err.Error() + "); backfill manually"
			return []Finding{f}
		}
		f.RecommendedAction = "enforce backfills the missing billing.payments row (deduped on rail+transaction_id)"
		subID := sub.ID
		action := &BackfillPaymentAction{
			Rail:           sub.Rail,
			TransactionID:  t.TransactionID,
			ProviderBill:   t.ProviderBill,
			NextBillingAt:  t.NextBillingAt,
			AmountCents:    int64(minor),
			Currency:       currency,
			PurchasedAt:    t.OccurredAt,
			PriceID:        *sub.PriceID,
			SubscriptionID: &subID,
			CustomerID:     sub.CustomerID,
			Metadata: map[string]any{
				"reconcile_backfill": true,
				"correlated_via":     how,
				"provider":           string(provider),
			},
		}
		if remote := corr.remote.subByPSID[sub.RailSubscriptionID]; action.NextBillingAt == nil && remote != nil {
			action.NextBillingAt = remote.NextBillingAt
		}
		t.recordCurrencyProvenance(action.Metadata, inherited, "inherited_from_subscription_price")
		if chargedAfterCancel(sub.Status, sub.CancelAtPeriodEnd, sub.CancelType, sub.StartedAt, sub.CanceledAt, sub.EndedAt, t.OccurredAt, now) {
			action.Metadata["refund_review"] = "charged after cancellation"
			f.Severity = SeverityCritical
			// A charge this pass does not record waits for a person, and
			// alerts; a recorded one raises its refund (BackfillPayment).
			if !materialize {
				f.Status = FindingStatusRequiresReview
			}
			f.RecommendedAction += "; the charge landed after the subscription was canceled: once it is recorded, its refund is a person's (refund_charge)"
		}
		// Restore the paid access promise independently of its billing cadence;
		// a provider default without its verified service end grants nothing.
		if sub.IsLive() && (!sub.ProviderAccessDefaultSnapshot || sub.CurrentPeriodEndsAt != nil) {
			// From the period's start; a period of unknown start, from the
			// charge that paid it, never from the subscription's start.
			start := t.OccurredAt
			switch {
			case sub.CurrentPeriodStartsAt != nil:
				start = *sub.CurrentPeriodStartsAt
			case sub.CurrentPeriodEndsAt == nil && sub.StartedAt != nil:
				start = *sub.StartedAt
			}
			var accessEnd *time.Time
			if sub.ProviderAccessDefaultSnapshot {
				accessEnd = sub.CurrentPeriodEndsAt
			} else if sub.AccessDurationHoursSnapshot != nil {
				end := start.Add(time.Duration(*sub.AccessDurationHoursSnapshot) * time.Hour)
				accessEnd = &end
			}
			action.Grant = &GrantAccessAction{
				SubscriptionID: sub.ID,
				CustomerID:     sub.CustomerID,
				ProductID:      sub.ProductID,
				StartsAt:       &start,
				EndsAt:         accessEnd,
			}
			f.RecommendedAction += "; missing subscription access is restored from the accepted access duration"
		}
		f.Apply = &ApplyAction{BackfillPayment: action}
	}
	return []Finding{f}
}

// Wallet-scan discovery kinds — from tx shape, never from the memo.
const (
	SolanaDiscoveryKindOneOff = "one_off"
	SolanaDiscoveryKindPull   = "pull"
)

// SolanaDiscovery is the wallet-scan verdict envelope carried in
// RemoteTransaction.Raw under "solana_discovery".
type SolanaDiscovery struct {
	Verdict       string `json:"verdict"` // "clean" | "park"
	ParkReason    string `json:"park_reason,omitempty"`
	Kind          string `json:"kind"` // one_off | pull
	MemoLocalID   string `json:"memo_local_id"`
	LocalKind     string `json:"local_kind"` // pull_intent | none
	CustomerID    string `json:"customer_id,omitempty"`
	PriceID       string `json:"price_id,omitempty"`
	PublicPriceID string `json:"public_price_id,omitempty"`
}

// decodeSolanaDiscovery extracts the wallet-scan verdict envelope from a
// transaction's Raw; nil when the transaction is not a wallet-scan discovery.
func decodeSolanaDiscovery(raw json.RawMessage) *SolanaDiscovery {
	if len(raw) == 0 {
		return nil
	}
	var wrap struct {
		D *SolanaDiscovery `json:"solana_discovery"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return nil
	}
	return wrap.D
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

// makeSolanaDiscoveryPS4 routes a wallet-scan discovery (memo-recognized
// merchant-wallet charge with no local payment). Verify-not-decline:
//   - fetcher verdict "park" (any memo/local-record/transfer disagreement,
//     duplicate local-id) => requires_review, never applied;
//   - clean but unpriced (asset is not a registry USD stablecoin) => parked
//     too: the payments mirror is fiat, so the operator prices it manually;
//   - clean one-off with resolved purchase identity => backfill via the same
//     idempotent payment lane the other rails use, money from the on-chain
//     transfer only;
//   - clean pull => ok=false, the generic correlator lane owns it (matches by
//     subscription PDA; unknown subscriptions park there).
func makeSolanaDiscoveryPS4(provider Provider, t *RemoteTransaction) (Finding, bool) {
	d := decodeSolanaDiscovery(t.Raw)
	if d == nil {
		return Finding{}, false
	}
	if d.Verdict == "clean" && d.Kind == SolanaDiscoveryKindPull {
		return Finding{}, false
	}

	ev := remoteTxnEvidence(t)
	ev["memo_local_id"] = d.MemoLocalID
	ev["discovered_via"] = "wallet_scan"
	f := Finding{
		Provider:       provider,
		Type:           FindingChargeMissingLocal,
		SubjectKey:     t.TransactionID,
		Severity:       SeverityHigh,
		Status:         FindingStatusReconcileRequired,
		RemoteEvidence: ev,
	}

	park := func(reason string) (Finding, bool) {
		ev["park_reason"] = reason
		f.Status = FindingStatusAdminRequired
		f.RequiresAdmin = true
		f.RecommendedAction = "memo-recognized on-chain payment failed verification (" + reason + "); operator triage — recovery never auto-lands on a mismatch (verify-not-decline)"
		return f, true
	}

	if d.Verdict != "clean" {
		return park(d.ParkReason)
	}
	// Clean one-off.
	if t.AmountCents <= 0 {
		return park("recognized purchase is unpriced (transfer asset is not a registry USD stablecoin); price it from the Raw transfer truth and import manually")
	}
	customerID, err := uuid.Parse(d.CustomerID)
	if err != nil {
		return park("discovery envelope carries no resolved customer identity")
	}
	priceID, err := uuid.Parse(d.PriceID)
	if err != nil {
		return park("discovery envelope carries no resolved price identity")
	}

	f.LocalEvidence = map[string]any{
		"operation_id":   operationRef(d.MemoLocalID),
		"customer_id":    customerID.String(),
		"price_id":       d.PublicPriceID,
		"correlated_via": "purchase_memo",
	}
	f.RecommendedAction = "memo-recognized one-off purchase verified against its collection (recipient, mint and amount agree); enforce backfills the missing billing.payments row with money from the on-chain transfer"
	f.Apply = &ApplyAction{BackfillPayment: &BackfillPaymentAction{
		Rail:          string(provider),
		TransactionID: t.TransactionID,
		AmountCents:   t.AmountCents,
		Currency:      moneyutil.NormalizeCurrency(t.Currency),
		PurchasedAt:   t.OccurredAt,
		PriceID:       priceID,
		CustomerID:    customerID,
		Metadata: map[string]any{
			"reconcile_backfill": true,
			"correlated_via":     "purchase_memo",
			"discovered_via":     "wallet_scan",
			"operation_id":       operationRef(d.MemoLocalID),
			"provider":           string(provider),
		},
	}}
	return f, true
}

func makePS5(provider Provider, t *RemoteTransaction, corr *correlator, paymentsByTxnID map[string]*LocalPayment, traits ProviderTraits, now time.Time, opts diffOptions) (Finding, bool) {
	if opts.DiffRefund != nil {
		return opts.DiffRefund(t, paymentsByTxnID, now)
	}
	bc := decodeBreadcrumbs(t.Raw)

	// Identify the local original payment from the provider's charge link.
	var original *LocalPayment
	if bc.Charge != "" {
		original = paymentsByTxnID[bc.Charge]
	}
	if original == nil && traits.UsesPaymentIntentAliases && bc.PaymentIntent != "" {
		original = paymentsByTxnID[bc.PaymentIntent]
	}

	sameID := paymentsByTxnID[t.TransactionID]
	if original == nil && sameID != nil {
		original = sameID
	}

	// Already recorded? A refund row exists under the refund's own
	// transaction id (negative amount / refunded link).
	if sameID != nil && (sameID.AmountCents < 0 || sameID.RefundedPaymentID != nil) {
		return Finding{}, false
	}
	if sameID != nil && sameID != original {
		// The refund's transaction id exists locally as something else
		// entirely — treat as recorded to avoid double-counting.
		return Finding{}, false
	}
	f := Finding{
		Provider:       provider,
		Type:           FindingRefundUnrecorded,
		SubjectKey:     t.TransactionID,
		Severity:       SeverityHigh,
		Status:         FindingStatusReconcileRequired,
		RemoteEvidence: remoteTxnEvidence(t),
	}

	if original != nil && original.UsageInvoiceID != nil {
		f.Status, f.RequiresAdmin = FindingStatusRequiresReview, true
		f.LocalEvidence = map[string]any{"invoice_id": original.UsageInvoiceID.String(), "transaction_id": original.TransactionID}
		f.RecommendedAction = "refund belongs to a usage invoice's collection; reconcile its invoice and ledger rather than creating a subscription refund"
		return f, true
	}
	if original == nil {
		f.Status = FindingStatusAdminRequired
		f.RequiresAdmin = true
		f.RecommendedAction = "rail refund references no locally-known payment; investigate manually"
		return f, true
	}

	f.LocalEvidence = map[string]any{
		"payment_id":     billing.PaymentID(original.ID).String(),
		"customer_id":    original.CustomerID.String(),
		"transaction_id": original.TransactionID,
		"amount_cents":   strconv.FormatInt(original.AmountCents, 10),
		"status":         original.Status,
	}
	f.RecommendedAction = "enforce records the refund locally (negative payment row + original marked refunded). Revoking any entitlement the refunded payment granted is a human decision — review in the admin queue if warranted"

	currency, inherited := txnCurrency(t, original.Currency)
	minor, err := t.minorIn(currency)
	if err != nil {
		f.Status = FindingStatusAdminRequired
		f.RequiresAdmin = true
		f.RecommendedAction = "rail refund amount is not exact in the currency it is recorded in (" + err.Error() + "); record it manually"
		return f, true
	}
	originalID := original.ID
	action := &RecordRefundAction{
		Rail:              original.Rail,
		TransactionID:     t.TransactionID,
		AmountCents:       int64(minor),
		Currency:          currency,
		PurchasedAt:       t.OccurredAt,
		RefundedPaymentID: &originalID,
		SubscriptionID:    original.SubscriptionID,
		CustomerID:        original.CustomerID,
		Metadata: map[string]any{
			"reconcile_refund_backfill": true,
			"provider":                  string(provider),
		},
	}
	t.recordCurrencyProvenance(action.Metadata, inherited, "inherited_from_refunded_payment")
	if sub := original.SubscriptionID; sub != nil {
		if s, ok := corr.local.byID[*sub]; ok && s.PriceID != nil {
			action.PriceID = *s.PriceID
		}
	}

	if traits.RailRefundRule {
		// The rail's own rule qualifies its refunds; this pass has none.
		f.Status, f.RequiresAdmin = FindingStatusRequiresReview, true
		f.RecommendedAction = "the provider's refund rule is unavailable to this pass; review the refund before recording it"
		return f, true
	}
	f.Apply = &ApplyAction{RecordRefund: action}
	return f, true
}

func makePS6(provider Provider, t *RemoteTransaction, corr *correlator, paymentsByTxnID map[string]*LocalPayment, traits ProviderTraits) (Finding, bool) {
	if traits.IgnoresWonDisputes {
		var dispute struct {
			Status string `json:"status"`
		}
		if json.Unmarshal(t.Raw, &dispute) == nil && dispute.Status == "won" {
			return Finding{}, false
		}
	}
	sub, how, _ := corr.subForTxn(provider, t)
	if sub == nil {
		// Try via the disputed charge's local payment.
		bc := decodeBreadcrumbs(t.Raw)
		if bc.Charge != "" {
			if p := paymentsByTxnID[bc.Charge]; p != nil && p.SubscriptionID != nil {
				if s, ok := corr.local.byID[*p.SubscriptionID]; ok {
					sub, how = s, "disputed_charge"
				}
			}
		}
	}
	if sub == nil || !sub.IsLive() {
		return Finding{}, false // chargeback against a dead/unknown subscription is history, not drift
	}
	localEv := localSubEvidence(sub)
	localEv["correlated_via"] = how
	f := Finding{
		Provider:          provider,
		Type:              FindingChargebackActiveSub,
		SubjectKey:        t.TransactionID,
		Severity:          SeverityCritical,
		Status:            FindingStatusAdminRequired,
		RequiresAdmin:     true,
		LocalEvidence:     localEv,
		RemoteEvidence:    remoteTxnEvidence(t),
		RecommendedAction: "chargeback received while the subscription is still active; revoke_access ends its access, or fight the dispute at the provider and dismiss",
	}
	f.LocalEvidence[recommend.EvidenceKey] = recommend.RevokeSubscriptionAccessRec(billing.SubscriptionID(sub.ID), billing.CustomerID(sub.CustomerID)).Map()
	return f, true
}

// diffPaymentMethods covers PS-7.
func diffPaymentMethods(provider Provider, local *LocalState, ridx *remoteIndex, traits ProviderTraits) []Finding {
	var findings []Finding
	for i := range local.PaymentMethods {
		pm := &local.PaymentMethods[i]
		if pm.ErasedAt != nil || pm.RailCustomerRef == "" {
			continue
		}
		remote, ok := ridx.remoteByRailCustomerRef[pm.RailCustomerRef]
		if ok && pm.RailMethodRef != "" && remote.RailMethodRef != "" {
			// A multi-card vault: compare this card, not the vault's primary.
			remote, ok = ridx.remoteByMethod[pm.RailCustomerRef+"\x1f"+pm.RailMethodRef]
		}
		if !ok {
			if !traits.PaymentMethodsExhaustive {
				continue // partial vault listing: absence proves nothing
			}
			findings = append(findings, Finding{
				Provider:   provider,
				Type:       FindingPaymentMethodMismatch,
				SubjectKey: pm.RailCustomerRef,
				Severity:   SeverityMedium,
				Status:     FindingStatusReconcileRequired,
				LocalEvidence: map[string]any{
					"payment_method_id": billing.PaymentMethodID(pm.ID).String(),
					"customer_id":       pm.CustomerID.String(),
					"vault_id":          pm.RailCustomerRef,
					"card":              pm.Card.Details(),
				},
				RemoteEvidence:    map[string]any{"absent_from_vault": true},
				RecommendedAction: "stored payment method no longer exists in the rail vault; future charges with it will fail — re-collect the card or remove the method (manual)",
			})
			continue
		}
		remoteCard := models.ParseCard("", remote.CardLast4, remote.CardExpiry)
		last4Differs := remoteCard.Last4 != "" && pm.Card.Last4 != "" && remoteCard.Last4 != pm.Card.Last4
		expDiffers := remoteCard.ExpYear != 0 && pm.Card.ExpYear != 0 && (remoteCard.ExpMonth != pm.Card.ExpMonth || remoteCard.ExpYear != pm.Card.ExpYear)
		missingLocal := (pm.Card.Last4 == "" && remoteCard.Last4 != "") || (pm.Card.ExpYear == 0 && remoteCard.ExpYear != 0)
		if !last4Differs && !expDiffers && !missingLocal {
			continue
		}
		findings = append(findings, Finding{
			Provider:   provider,
			Type:       FindingPaymentMethodMismatch,
			SubjectKey: pm.RailCustomerRef,
			Severity:   SeverityMedium,
			Status:     FindingStatusReconcileRequired,
			LocalEvidence: map[string]any{
				"payment_method_id": billing.PaymentMethodID(pm.ID).String(),
				"customer_id":       pm.CustomerID.String(),
				"vault_id":          pm.RailCustomerRef,
				"card":              pm.Card.Details(),
			},
			RemoteEvidence: map[string]any{
				"card_last4":  remote.CardLast4,
				"card_expiry": remote.CardExpiry,
				"email":       remote.Email,
			},
			RecommendedAction: "stored card metadata disagrees with the rail vault (likely an account-updater change); enforce adopts the rail record",
			Apply: &ApplyAction{AdoptPaymentMethod: &AdoptPaymentMethodAction{
				PaymentMethodID: pm.ID,
				Card:            remoteCard,
				FillMissingOnly: !last4Differs && !expDiffers,
			}},
		})
	}
	return findings
}

// operationRef spells a purchase memo's local id, a collection's UUID, as its
// wire id; a memo that is not a UUID stays verbatim.
func operationRef(memoLocalID string) string {
	if u, err := uuid.Parse(memoLocalID); err == nil {
		return billing.ProviderOperationID(u).String()
	}
	return memoLocalID
}

// mappedPrice is the one local price a provider plan maps to, nil when none
// or several do.
func mappedPrice(planIdx map[string][]planLink, plan string) *LocalPrice {
	if links := planIdx[strings.TrimSpace(plan)]; len(links) == 1 && strings.TrimSpace(plan) != "" {
		return links[0].price
	}
	return nil
}

// ccbillLapseInDoubt reports a local end, a lapse or its member's cancel,
// the roster contradicts: it cut paid access short, or the roster still lists
// the member 48 hours after it.
func ccbillLapseInDoubt(provider Provider, s *LocalSubscription, now time.Time) bool {
	if !TraitsFor(provider).ChecksLapseInDoubt ||
		(s.Status != string(models.StatusEnded) && !s.CancelAtPeriodEnd) ||
		s.CancelType != string(models.CancelTypeExpired) && s.CancelType != string(models.CancelTypeUser) && s.CancelType != string(models.CancelTypeUnknown) {
		return false
	}
	end := s.EndedAt
	if end == nil && s.CancelAtPeriodEnd {
		end = s.CurrentPeriodEndsAt
	}
	if end == nil {
		return false
	}
	cutShort := s.CurrentPeriodEndsAt != nil && end.Before(*s.CurrentPeriodEndsAt)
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

// unreversedSales is txns less each sale a refund or chargeback among them
// reverses.
func unreversedSales(txns []RemoteTransaction) []RemoteTransaction {
	reversed := map[int]bool{}
	for _, r := range txns {
		if !r.Success || r.Type != TransactionTypeRefund && r.Type != TransactionTypeChargeback {
			continue
		}
		match := -1
		for i, s := range txns {
			if reversed[i] || !s.Success || s.Type != TransactionTypeSale && s.Type != TransactionTypeSettlement ||
				s.OccurredAt.After(r.OccurredAt) || !sameAmount(s, r) {
				continue
			}
			if match < 0 || s.OccurredAt.After(txns[match].OccurredAt) {
				match = i
			}
		}
		if match >= 0 {
			reversed[match] = true
		}
	}
	out := make([]RemoteTransaction, 0, len(txns))
	for i, t := range txns {
		if !reversed[i] {
			out = append(out, t)
		}
	}
	return out
}

// sameAmount reports whether a reversal is of the sale's whole amount;
// true when either names none.
func sameAmount(sale, reversal RemoteTransaction) bool {
	a, okA := new(big.Rat).SetString(strings.TrimSpace(sale.Amount))
	b, okB := new(big.Rat).SetString(strings.TrimSpace(reversal.Amount))
	switch {
	case okA && okB:
		return a.Abs(a).Cmp(b.Abs(b)) == 0
	case sale.AmountCents != 0 && reversal.AmountCents != 0:
		return abs(sale.AmountCents) == abs(reversal.AmountCents)
	}
	return true
}

func abs(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

// renewedSince reports a successful sale at or after cutoff.
func renewedSince(txns []RemoteTransaction, cutoff time.Time) bool {
	for _, t := range txns {
		if (t.Type == TransactionTypeSale || t.Type == TransactionTypeSettlement) && t.Success && !t.OccurredAt.Before(cutoff) {
			return true
		}
	}
	return false
}
