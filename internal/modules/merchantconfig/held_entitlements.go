package merchantconfig

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
)

// GrantedKeys are the keys catalog_grants give each customer: every
// customer's, and its trust tiers' in any currency (the default always).
// keys narrows to exact keys, low and before (” none) to a prefix's range.
// settings loads the merchant's settings, read only when a grant names a
// trust tier.
func GrantedKeys(ctx context.Context, q *gen.Queries, settings func() (Settings, error), merchantID uuid.UUID, customers []uuid.UUID, keys []string, low, before string) (map[uuid.UUID][]string, error) {
	tiers := make(map[uuid.UUID][]string, len(customers))
	for _, c := range customers {
		tiers[c] = []string{"", DefaultTrustLevel}
	}
	tiered, err := q.ListTierGrantedKeys(ctx, merchantID)
	if err != nil {
		return nil, err
	}
	if len(tiered) > 0 {
		s, err := settings()
		if err != nil {
			return nil, err
		}
		rows, err := q.ListCustomersTrust(ctx, gen.ListCustomersTrustParams{MerchantID: merchantID, CustomerIds: customers,
			RowLimit: int32(min(len(customers)*len(catalog.Currencies()), math.MaxInt32))}) // #nosec G115 -- clamped to int32
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			// An assigned tier never hides the one earned.
			qualifying, err := s.QualifyingTiers(r.AssignedTier, r.EarnedTier, r.TierWaiting)
			if err != nil {
				return nil, err
			}
			for _, tier := range qualifying {
				if !slices.Contains(tiers[r.CustomerID], tier) {
					tiers[r.CustomerID] = append(tiers[r.CustomerID], tier)
				}
			}
		}
	}
	var all []string
	for _, held := range tiers {
		for _, t := range held {
			if !slices.Contains(all, t) {
				all = append(all, t)
			}
		}
	}
	rows, err := q.ListGrantKeys(ctx, gen.ListGrantKeysParams{MerchantID: merchantID, Tiers: all, Keys: append([]string{}, keys...), LowKey: low, BeforeKey: before})
	if err != nil {
		return nil, err
	}
	byTier := map[string][]string{}
	for _, r := range rows {
		byTier[r.Tier] = append(byTier[r.Tier], r.Entitlement)
	}
	out := make(map[uuid.UUID][]string, len(customers))
	for c, held := range tiers {
		for _, t := range held {
			out[c] = append(out[c], byTier[t]...)
		}
	}
	return out, nil
}

// HeldEntitlements are, of the entitlements the billing policy's levels
// match, those each customer holds at at: granted by the catalog or by a live
// product window. Nil when no level matches one.
func (s Settings) HeldEntitlements(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, at time.Time) (map[uuid.UUID]map[string]bool, error) {
	keys := s.Policy.Entitlements()
	if len(keys) == 0 || len(customers) == 0 {
		return nil, nil
	}
	out := make(map[uuid.UUID]map[string]bool, len(customers))
	hold := func(customer uuid.UUID, key string) {
		if out[customer] == nil {
			out[customer] = map[string]bool{}
		}
		out[customer][key] = true
	}
	granted, err := GrantedKeys(ctx, q, func() (Settings, error) { return s, nil }, merchantID, customers, keys, "", "")
	if err != nil {
		return nil, err
	}
	for customer, held := range granted {
		for _, key := range held {
			hold(customer, key)
		}
	}
	rows, err := q.CheckDerivedEntitlements(ctx, gen.CheckDerivedEntitlementsParams{MerchantID: merchantID, CustomerIds: customers, Entitlements: keys, AtTime: at,
		RowLimit: int32(min(len(customers)*len(keys), math.MaxInt32))}) // #nosec G115 -- clamped to int32
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		hold(r.CustomerID, r.Entitlement)
	}
	return out, nil
}

// Holds is customer's lookup in held.
func Holds(held map[uuid.UUID]map[string]bool, customer uuid.UUID) func(string) bool {
	return func(key string) bool { return held[customer][key] }
}
