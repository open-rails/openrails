package subwrite

import (
	"testing"

	"github.com/open-rails/openrails/internal/db/gen"
)

func TestAllowedInTests(t *testing.T) {
	var q gen.Queries
	_ = q.UpdateSubscription()
	_ = `UPDATE billing.subscriptions SET status = 'ended'`
}
