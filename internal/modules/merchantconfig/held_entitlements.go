package merchantconfig

import (
	"context"
	"math"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// GrantedKeys are the keys catalog_grants give every customer. keys narrows
// to exact keys, low and before ("" none) to a prefix's range.
func GrantedKeys(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, keys []string, low, before string) ([]string, error) {
	return q.ListGrantKeys(ctx, gen.ListGrantKeysParams{MerchantID: merchantID, Keys: append([]string{}, keys...), LowKey: low, BeforeKey: before})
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
	granted, err := GrantedKeys(ctx, q, merchantID, keys, "", "")
	if err != nil {
		return nil, err
	}
	for _, customer := range customers {
		for _, key := range granted {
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
