package models

// CollectionPolicy names the immutable owner of a subscription's collection.
// It belongs to the obligation, never to a replaceable payment instrument.
type CollectionPolicy string

const (
	// CollectionPolicyProvider: the provider charges and retries (Stripe and
	// CCBill mirrors).
	CollectionPolicyProvider CollectionPolicy = "provider"
	// CollectionPolicyNMISchedule: NMI charges on its schedule and never
	// retries; OpenRails dunning is the only retry.
	CollectionPolicyNMISchedule CollectionPolicy = "nmi_schedule"
	// CollectionPolicyEngine: OpenRails charges and retries.
	CollectionPolicyEngine CollectionPolicy = "engine"
)

func (p CollectionPolicy) Valid() bool {
	return p == CollectionPolicyProvider || p == CollectionPolicyNMISchedule || p == CollectionPolicyEngine
}

// ProviderRunRail reports a rail whose provider runs a subscription's
// schedule: NMI, CCBill and Stripe.
func ProviderRunRail(r Rail) bool { return r == RailNMI || r == RailCCBill || r == RailStripe }

// ProviderCollectionPolicy is the policy of a provider-scheduled subscription
// on rail: every NMI schedule is dunned by OpenRails. Solana enrolls an
// on-chain authorization, but only OpenRails collects its renewals.
func ProviderCollectionPolicy(rail string) CollectionPolicy {
	if rail == string(RailSolana) {
		return CollectionPolicyEngine
	}
	if rail == string(RailNMI) {
		return CollectionPolicyNMISchedule
	}
	return CollectionPolicyProvider
}
