package subscriptionlog

import "github.com/open-rails/openrails/internal/db/gen"

func ReprojectAllowed(q *gen.Queries) {
	_ = q.UpdateSubscription()
	_ = q.UpdateSubscriptionAt()
	_ = q.TakeoverSubscriptionToEngine()
	_ = q.EndCanceledSubscriptionAccess()
	_ = q.UpdatePendingCTE()
	_ = q.UpdateMetadataOnly()
}
