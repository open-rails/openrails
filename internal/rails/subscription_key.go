package rails

import "github.com/open-rails/openrails/internal/db/models"

// NormalizeRef canonicalizes a provider subscription identifier on rail.
func (r *Registry) NormalizeRef(rail models.Rail, ref string) string {
	if n, ok := As[RefNormalizer](r, rail); ok {
		return n.NormalizeRef(ref)
	}
	return ref
}

// SubscriptionKey is a provider subscription id's identity on its rail, the
// rule of billing.rail_subscription_key: a CCBill id is a number, so its
// leading zeros do not count; any other rail's id is as spelled.
func SubscriptionKey(rail, ref string) string {
	return DefaultStatic().NormalizeRef(models.Rail(rail), ref)
}

// SameSubscription reports whether two provider ids name one subscription on
// the rail.
func SameSubscription(rail, a, b string) bool {
	return a != "" && b != "" && SubscriptionKey(rail, a) == SubscriptionKey(rail, b)
}
