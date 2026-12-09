package reconcile

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
)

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
