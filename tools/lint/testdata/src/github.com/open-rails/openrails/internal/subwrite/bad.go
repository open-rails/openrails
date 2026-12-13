package subwrite

import "github.com/open-rails/openrails/internal/db/gen"

func Bad(q *gen.Queries) {
	_ = q.UpdateSubscription() // want "writes billing.subscriptions via gen.UpdateSubscription: route all subscription mutations through internal/subscriptionlog"
	_ = q.InsertSubscription() // want "writes billing.subscriptions via gen.InsertSubscription: route all subscription mutations through internal/subscriptionlog"
	_ = q.DeleteSubscription() // want "writes billing.subscriptions via gen.DeleteSubscription: route all subscription mutations through internal/subscriptionlog"
	_ = q.GetSubscription()
	_ = `UPDATE billing.subscriptions SET status = 'ended'` // want "raw SQL write to billing.subscriptions: route all subscription mutations through internal/subscriptionlog"
	_ = `INSERT INTO subscriptions (id) VALUES ($1)`        // want "raw SQL write to billing.subscriptions: route all subscription mutations through internal/subscriptionlog"
	_ = `DELETE FROM billing.subscriptions WHERE id = $1`   // want "raw SQL write to billing.subscriptions: route all subscription mutations through internal/subscriptionlog"
	_ = `SELECT id FROM billing.subscriptions WHERE id = $1`
}
