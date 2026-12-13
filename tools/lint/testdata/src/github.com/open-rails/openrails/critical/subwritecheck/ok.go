package subwritecheck

import "github.com/open-rails/openrails/internal/db/gen"

func AllowedInCritical(q *gen.Queries) {
	_ = q.UpdateSubscription()
	_ = `UPDATE billing.subscriptions SET status = 'ended'`
}
