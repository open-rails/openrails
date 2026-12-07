package stripe

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/stripemock"
)

func TestParseStripeLivenessSubscription_MultiItem(t *testing.T) {
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	end := now.AddDate(0, 1, 0)
	body, err := json.Marshal(map[string]any{
		"id":                   "sub_multi_1",
		"status":               "active",
		"customer":             "cus_1",
		"cancel_at_period_end": false,
		"start_date":           now.Unix(),
		"items": map[string]any{
			"has_more": false,
			"data": []map[string]any{
				{
					"id":                   "si_base",
					"quantity":             1,
					"current_period_start": now.Unix(),
					"current_period_end":   end.Unix(),
					"price":                map[string]any{"id": "price_base", "unit_amount": 5000, "currency": "usd"},
				},
				{
					"id":                   "si_addon",
					"quantity":             1,
					"current_period_start": now.Unix(),
					"current_period_end":   end.Unix(),
					"price":                map[string]any{"id": "price_addon", "unit_amount": 2000, "currency": "usd"},
				},
				{
					"id":                   "si_seats",
					"quantity":             3,
					"current_period_start": now.Unix(),
					"current_period_end":   end.Unix(),
					"price":                map[string]any{"id": "price_seats", "unit_amount": 1000, "currency": "usd"},
				},
			},
		},
	})
	require.NoError(t, err)

	rec, err := parseStripeLivenessSubscription(body)
	require.NoError(t, err)
	require.True(t, rec.Found)
	require.Len(t, rec.Items, 3)
	require.Equal(t, "price_base", rec.PriceID)
	require.Equal(t, "si_base", rec.Items[0].ID)
	require.Equal(t, "si_addon", rec.Items[1].ID)
	require.Equal(t, "si_seats", rec.Items[2].ID)
	require.NotNil(t, rec.Items[2].Quantity)
	require.Equal(t, 3, *rec.Items[2].Quantity)
	require.True(t, now.Equal(rec.CurrentPeriodStart))
	require.True(t, end.Equal(rec.CurrentPeriodEnd))
}

func TestParseStripeBillLine_SubscriptionItemID(t *testing.T) {
	t.Run("pinned parent subscription_item_details", func(t *testing.T) {
		raw := json.RawMessage(`{
			"id": "il_1",
			"description": "Add-on",
			"amount": 2000,
			"quantity": 2,
			"pricing": {"price_details": {"price": "price_addon"}},
			"parent": {"subscription_item_details": {"subscription_item": "si_addon_1"}},
			"period": {"start": 1777593600, "end": 1780272000}
		}`)
		line, err := parseStripeBillLine(raw)
		require.NoError(t, err)
		require.Equal(t, "il_1", line.ID)
		require.Equal(t, "price_addon", line.PriceID)
		require.Equal(t, "si_addon_1", line.SubscriptionItemID)
		require.NotNil(t, line.Quantity)
		require.Equal(t, 2, *line.Quantity)
	})

	t.Run("legacy top-level subscription_item fallback", func(t *testing.T) {
		raw := json.RawMessage(`{
			"id": "il_2",
			"description": "Legacy",
			"amount": 1000,
			"price": {"id": "price_legacy"},
			"subscription_item": "si_legacy_1",
			"period": {"start": 1777593600, "end": 1780272000}
		}`)
		line, err := parseStripeBillLine(raw)
		require.NoError(t, err)
		require.Equal(t, "price_legacy", line.PriceID)
		require.Equal(t, "si_legacy_1", line.SubscriptionItemID)
	})
}

func TestOrderResolvedItemsForSubscription_DeterministicPrimary(t *testing.T) {
	p1, p2, p3 := uuid.New(), uuid.New(), uuid.New()
	items := []resolvedStripeItem{
		{StripeItemID: "si_1", Price: &models.Price{ID: p1}},
		{StripeItemID: "si_2", Price: &models.Price{ID: p2}},
		{StripeItemID: "si_3", Price: &models.Price{ID: p3}},
	}

	t.Run("matches existing primary rail_item_id", func(t *testing.T) {
		si2 := "si_2"
		ordered := orderResolvedItemsForSubscription(items, &models.Subscription{PriceID: p1}, []gen.BillingSubscriptionItem{
			{IsPrimary: true, RailItemID: &si2, PriceID: &p2},
		})
		require.Equal(t, "si_2", ordered[0].StripeItemID)
		require.Equal(t, "si_1", ordered[1].StripeItemID)
		require.Equal(t, "si_3", ordered[2].StripeItemID)
	})

	t.Run("falls back to existing primary price_id", func(t *testing.T) {
		ordered := orderResolvedItemsForSubscription(items, &models.Subscription{PriceID: p1}, []gen.BillingSubscriptionItem{
			{IsPrimary: true, PriceID: &p3},
		})
		require.Equal(t, "si_3", ordered[0].StripeItemID)
	})

	t.Run("falls back to sub.PriceID", func(t *testing.T) {
		ordered := orderResolvedItemsForSubscription(items, &models.Subscription{PriceID: p2}, nil)
		require.Equal(t, "si_2", ordered[0].StripeItemID)
	})

	t.Run("defaults to items[0]", func(t *testing.T) {
		ordered := orderResolvedItemsForSubscription(items, nil, nil)
		require.Equal(t, "si_1", ordered[0].StripeItemID)
	})
}

func TestMatchStripeBillSubscriptionItem_Priority(t *testing.T) {
	live1ID, live2ID, removedID := uuid.New(), uuid.New(), uuid.New()
	p1, p2 := uuid.New(), uuid.New()
	prod1, prod2 := uuid.New(), uuid.New()
	si1, si2, siOld := "si_1", "si_2", "si_old"
	now := time.Now().UTC()

	items := []gen.BillingSubscriptionItem{
		{ID: live1ID, IsPrimary: true, RailItemID: &si1, PriceID: &p1, ProductID: prod1},
		{ID: live2ID, IsPrimary: false, RailItemID: &si2, PriceID: &p2, ProductID: prod2},
		{ID: removedID, IsPrimary: false, RailItemID: &siOld, PriceID: &p2, ProductID: prod2, RemovedAt: &now},
	}

	// Exact rail_item_id match wins even for a removed item.
	got := matchStripeBillSubscriptionItem(items, "si_old", p2, prod2)
	require.NotNil(t, got)
	require.Equal(t, removedID, got.ID)

	// Without rail_item_id, live item wins over removed item with same price_id.
	got = matchStripeBillSubscriptionItem(items, "", p2, prod2)
	require.NotNil(t, got)
	require.Equal(t, live2ID, got.ID)
}

func TestStripeService_SubscriptionItemsAPI(t *testing.T) {
	mock := stripemock.NewUnstarted(stripemock.Options{})

	mock.AddProduct("prod_base", "Base")
	mock.AddPrice(stripemock.Price{ID: "price_base", Product: "prod_base", Amount: 5000, Interval: "month"})
	mock.AddProduct("prod_addon", "Addon")
	mock.AddPrice(stripemock.Price{ID: "price_addon", Product: "prod_addon", Amount: 2000, Interval: "month"})
	mock.AddPrice(stripemock.Price{ID: "price_addon_v2", Product: "prod_addon", Amount: 2500, Interval: "month"})

	start := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	cus := mock.AddCustomer("alice@example.com", "Alice", nil)
	subID := mock.AddSubscription(cus, "pm_1", "price_base", 5000, start, start.AddDate(0, 1, 0))

	mid, psp := uuid.New(), uuid.New()
	name := "items"
	key := "sk_test_acct_" + name
	acct := "acct_" + name
	svc := NewAccountStripeService(mid, psp, acct, key)
	svc.StripeClients = stripeapi.NewWiredFactory(mock, controls.Fixed(controls.Full))
	svc.StripeClients.RegisterPosture("items/test", mid, psp, acct, key)

	ctx := merchant.WithID(context.Background(), billing.MerchantID(mid))
	qty2 := 2
	created, err := svc.CreateSubscriptionItem(ctx, rails.StripeCreateSubscriptionItemParams{
		SubscriptionID:    subID,
		StripePriceID:     "price_addon",
		Quantity:          &qty2,
		ProrationBehavior: "none",
		IdempotencyKey:    "item-create-1",
	})
	require.NoError(t, err)
	require.NotEmpty(t, created.ID)
	require.Equal(t, "price_addon", created.PriceID)
	require.NotNil(t, created.Quantity)
	require.Equal(t, 2, *created.Quantity)

	qty4 := 4
	updated, err := svc.UpdateSubscriptionItem(ctx, rails.StripeUpdateSubscriptionItemParams{
		ItemID:            created.ID,
		StripePriceID:     "price_addon_v2",
		Quantity:          &qty4,
		ProrationBehavior: "create_prorations",
		IdempotencyKey:    "item-update-1",
	})
	require.NoError(t, err)
	require.Equal(t, created.ID, updated.ID)
	require.Equal(t, "price_addon_v2", updated.PriceID)
	require.NotNil(t, updated.Quantity)
	require.Equal(t, 4, *updated.Quantity)

	state, found, err := svc.GetSubscriptionState(ctx, subID)
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, state.Items, 2)
	require.Equal(t, "price_base", state.Items[0].PriceID)
	require.Equal(t, created.ID, state.Items[1].ID)
	require.Equal(t, "price_addon_v2", state.Items[1].PriceID)
	require.Equal(t, 4, *state.Items[1].Quantity)

	deleted, err := svc.DeleteSubscriptionItem(ctx, rails.StripeDeleteSubscriptionItemParams{
		ItemID:            created.ID,
		ProrationBehavior: "none",
		IdempotencyKey:    "item-delete-1",
	})
	require.NoError(t, err)
	require.True(t, deleted.Deleted)

	// Re-deleting an already deleted item (404 resource_missing) succeeds idempotently.
	deletedAgain, err := svc.DeleteSubscriptionItem(ctx, rails.StripeDeleteSubscriptionItemParams{
		ItemID:            created.ID,
		ProrationBehavior: "none",
		IdempotencyKey:    "item-delete-2",
	})
	require.NoError(t, err)
	require.True(t, deletedAgain.Deleted)
}

func TestStripeService_GetSubscriptionState_PaginatesHasMore(t *testing.T) {
	mock := stripemock.NewUnstarted(stripemock.Options{})
	var listCalls int
	mock.Intercept(func(r *http.Request) bool {
		return r.Method == http.MethodGet && (r.URL.Path == "/v1/subscriptions/sub_paged" || r.URL.Path == "/v1/subscription_items")
	}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
		jsonResp := func(body string) *http.Response {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    r,
			}
		}
		if r.URL.Path == "/v1/subscriptions/sub_paged" {
			return jsonResp(`{
				"id": "sub_paged",
				"status": "active",
				"items": {
					"object": "list",
					"has_more": true,
					"data": [
						{"id": "si_01", "price": {"id": "price_01"}, "quantity": 1, "current_period_start": 1700000000, "current_period_end": 1702592000},
						{"id": "si_02", "price": {"id": "price_02"}, "quantity": 2}
					]
				}
			}`), nil
		}
		listCalls++
		require.Equal(t, "sub_paged", r.URL.Query().Get("subscription"))
		require.Equal(t, "100", r.URL.Query().Get("limit"))
		switch r.URL.Query().Get("starting_after") {
		case "si_02":
			return jsonResp(`{
				"object": "list",
				"has_more": true,
				"data": [
					{"id": "si_03", "price": {"id": "price_03"}, "quantity": 3}
				]
			}`), nil
		case "si_03":
			return jsonResp(`{
				"object": "list",
				"has_more": false,
				"data": [
					{"id": "si_04", "price": {"id": "price_04"}, "quantity": 5}
				]
			}`), nil
		default:
			t.Fatalf("unexpected starting_after cursor %q", r.URL.Query().Get("starting_after"))
			return nil, nil
		}
	})

	mid, psp := uuid.New(), uuid.New()
	key := "sk_test_acct_paged"
	acct := "acct_paged"
	svc := NewAccountStripeService(mid, psp, acct, key)
	svc.StripeClients = stripeapi.NewWiredFactory(mock, controls.Fixed(controls.Full))
	svc.StripeClients.RegisterPosture("paged/test", mid, psp, acct, key)

	ctx := merchant.WithID(context.Background(), billing.MerchantID(mid))
	state, found, err := svc.GetSubscriptionState(ctx, "sub_paged")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, 2, listCalls, "must paginate all remaining pages until has_more=false")
	require.Len(t, state.Items, 4)
	require.Equal(t, "si_01", state.Items[0].ID)
	require.Equal(t, "si_02", state.Items[1].ID)
	require.Equal(t, "si_03", state.Items[2].ID)
	require.Equal(t, "si_04", state.Items[3].ID)
	require.Equal(t, "price_04", state.Items[3].PriceID)
	require.NotNil(t, state.Items[3].Quantity)
	require.Equal(t, 5, *state.Items[3].Quantity)
}
