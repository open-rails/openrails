package subscriptionlog

import "github.com/open-rails/openrails/internal/db/gen"

func Allowed(q *gen.Queries) {
	_ = q.UpdateSubscription()
	_ = q.InsertSubscription()
	_ = q.DeleteSubscription()
	_ = q.GetSubscription()
	_ = "UPDATE billing.subscriptions SET status = 'active'"
}
