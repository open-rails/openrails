//go:build integration

package merchants

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

func TestMerchantPurgeIncludesCustomerDiscounts(t *testing.T) {
	idxCD := slices.Index(merchantOwnedTables, "customer_discounts")
	idxCS := slices.Index(merchantOwnedTables, "checkout_sessions")
	require.GreaterOrEqual(t, idxCD, 0, "customer_discounts must be registered in merchantOwnedTables")
	require.Less(t, idxCD, idxCS, "customer_discounts must be purged before checkout_sessions")

	_, database, _, alpha, _ := testSolanaPostgres(t)
	mctx := merchant.WithID(t.Context(), alpha)
	q := database.Gen(mctx)
	now := time.Now().UTC().Truncate(time.Microsecond)

	custID := uuid.New()
	require.NoError(t, db.EnsureCustomerRowQ(mctx, q, alpha.UUID(), custID))

	pct := int32(1000)
	disc, err := q.CreateDiscount(mctx, gen.CreateDiscountParams{
		MerchantID: alpha.UUID(),
		ID:         uuid.New(),
		Name:       "Purge Test 10%",
		Kind:       string(billing.DiscountKindPercent),
		PercentBps: &pct,
		Duration:   string(billing.DiscountDurationOnce),
		Now:        now,
	})
	require.NoError(t, err)

	_, err = q.CreateCustomerDiscount(mctx, gen.CreateCustomerDiscountParams{
		MerchantID: alpha.UUID(),
		ID:         uuid.New(),
		CustomerID: custID,
		DiscountID: disc.ID,
		Source:     string(billing.CustomerDiscountSourceStaff),
		Now:        now,
	})
	require.NoError(t, err)

	countBefore, err := countMerchantRows(mctx, q, "customer_discounts", alpha.UUID())
	require.NoError(t, err)
	require.Equal(t, int64(1), countBefore)

	require.NoError(t, purgeMerchantRows(mctx, q, "customer_discounts", alpha.UUID(), 1))

	countAfter, err := countMerchantRows(mctx, q, "customer_discounts", alpha.UUID())
	require.NoError(t, err)
	require.Equal(t, int64(0), countAfter)
}
