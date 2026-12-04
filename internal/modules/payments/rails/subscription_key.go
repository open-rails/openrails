package rails

import corerails "github.com/open-rails/openrails/internal/rails"

// SubscriptionKey is a provider subscription id's identity on its rail.
func SubscriptionKey(rail, ref string) string { return corerails.SubscriptionKey(rail, ref) }

// SameSubscription reports whether two provider ids name one subscription on
// the rail.
func SameSubscription(rail, a, b string) bool { return corerails.SameSubscription(rail, a, b) }
