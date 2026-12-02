//go:build integration

package critical_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/stretchr/testify/require"
)

func TestImportPreviewBrowser(t *testing.T) {
	t.Run("OR-J61-S37/console-previews-a-book-and-applies-the-reviewed-file", func(t *testing.T) {
		c := newClaimWorld(t)
		member := c.schedule(t, c.now.Add(-claimDay), c.now.Add(claimDay))
		refused := c.subscription(member, "needs-price", nil)
		refused.RailSubscriptionID = "8000990001"
		missing, err := billing.NewPriceID("nmi-membership", "unmapped", 1)
		require.NoError(t, err)
		refused.Price = missing
		book := billing.DeclaredBilling{
			AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(member, "member", nil), refused},
		}
		require.NoError(t, c.p.persist(t.Context()))

		counts := consoleBrowser(t, c.a, map[string]any{
			"tokens": map[string]string{"staff": consoleOperator(t, c.a)},
			"book":   book,
		}, map[string]consoleAction{
			"assert-preview-rolled-back": func(ctx context.Context) (any, error) {
				var n int
				err := c.a.pool.QueryRow(ctx, "SELECT count(*) FROM "+
					pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+
					" WHERE merchant_id = $1 AND rail_subscription_id = $2", c.a.alpha.MerchantID().UUID(), member.schedule).Scan(&n)
				if err != nil {
					return nil, err
				}
				if n != 0 {
					return nil, errors.New("preview committed a subscription")
				}
				return n, nil
			},
		}, "console-previews-a-book-and-applies-the-reviewed-file")
		require.Equal(t, 1, counts["POST /v1/merchant/billing-import/preview"])
		require.Equal(t, 1, counts["POST /v1/merchant/billing-import"])
		require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2", member.schedule))
		require.Zero(t, c.count(t, "subscriptions", "rail_subscription_id = $2", refused.RailSubscriptionID))
		require.Empty(t, c.p.core.Calls(), "neither step writes to NMI")
	})
}
