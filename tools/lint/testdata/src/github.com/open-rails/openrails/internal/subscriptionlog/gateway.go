package subscriptionlog

import "github.com/open-rails/openrails/internal/db/gen"

func Allowed(q *gen.Queries) {
	_ = q.UpdateMetadataOnly()
	_ = q.InsertSubscription()
	_ = q.DeleteSubscription()
	_ = q.GetSubscription()
	_ = "UPDATE billing.subscriptions SET status = 'active'"
}

func DisallowedDerivedOutsideReproject(q *gen.Queries) {
	_ = q.UpdateSubscriptionAt()          // want "updates derived billing.subscriptions columns \\(current_period_ends_at, status\\) via gen.UpdateSubscriptionAt outside internal/subscriptionlog/reproject.go: route derived writes through ReprojectInTx"
	_ = q.UpdateSubscription()            // want "updates derived billing.subscriptions columns \\(status\\) via gen.UpdateSubscription outside internal/subscriptionlog/reproject.go: route derived writes through ReprojectInTx"
	_ = q.TakeoverSubscriptionToEngine()  // want "updates derived billing.subscriptions columns \\(collection_policy\\) via gen.TakeoverSubscriptionToEngine outside internal/subscriptionlog/reproject.go: route derived writes through ReprojectInTx"
	_ = q.EndCanceledSubscriptionAccess() // want "updates derived billing.subscriptions columns \\(cancel_at_period_end, end_reason, ended_at, status\\) via gen.EndCanceledSubscriptionAccess outside internal/subscriptionlog/reproject.go: route derived writes through ReprojectInTx"
	_ = q.UpdatePendingCTE()              // want "updates derived billing.subscriptions columns \\(pending_effective_at, pending_price_id\\) via gen.UpdatePendingCTE outside internal/subscriptionlog/reproject.go: route derived writes through ReprojectInTx"
}
