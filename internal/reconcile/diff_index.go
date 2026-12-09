package reconcile

import (
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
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

// mappedPrice is the one local price a provider plan maps to, nil when none
// or several do.
func mappedPrice(planIdx map[string][]planLink, plan string) *LocalPrice {
	if links := planIdx[strings.TrimSpace(plan)]; len(links) == 1 && strings.TrimSpace(plan) != "" {
		return links[0].price
	}
	return nil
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
