//go:build integration

package critical_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

// A merchant selling two products: the overview's product picker lists them,
// revenue sums across the products asked, and each product's members stand
// alone, a customer holding both counted in each.
func TestProductPicker(t *testing.T) {
	t.Run("OR-J53-S30/a-two-product-merchants-revenue-sums-its-products-and-each-products-members-stand-alone", twoProducts)
}

// Alice holds comics and video, Bob video. The page lists both products, not
// one without a price. Members are one per customer, by product each
// product's holders (video two, Alice in both), filtered to a product that
// product's; MRR sums the products asked. Alice leaves comics: comics has no
// member and its change nets out, video keeps both, and the merchant keeps
// both customers.
func twoProducts(t *testing.T) {
	a, p := newPaymentWorld(t)
	monthly := func(amount int64) billing.CreatePriceParams {
		return billing.CreatePriceParams{UnitAmount: amount, Currency: "USD", BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}
	}
	comicsPrice, videoPrice := mrrPlan(t, a.alpha, "s30-comics", monthly(10_000_000)), mrrPlan(t, a.alpha, "s30-video", monthly(20_000_000))
	comics, video := productOf(t, a, comicsPrice), productOf(t, a, videoPrice)
	_, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "s30-unpriced", DisplayName: "s30-unpriced", Entitlements: []string{"s30-unpriced:paid"}})
	require.NoError(t, err)

	aliceComics := buyAs(t, a, p, a.aliceToken, comicsPrice, 10_000_000, "s30-alice-comics")
	buyAs(t, a, p, a.aliceToken, videoPrice, 20_000_000, "s30-alice-video")
	buyAs(t, a, p, a.bobToken, videoPrice, 20_000_000, "s30-bob-video")
	a.clock.Advance(time.Hour)

	month := &billing.MetricsRange{Last: "30d"}
	read := func(measure string, by []string, products ...string) []map[string]any {
		t.Helper()
		q := billing.QueryMetricsParams{Measures: []string{measure}, By: by, Range: month}
		if len(products) > 0 {
			q.Filters = map[string][]string{"product_id": products}
		}
		return metricTable(t, a.alpha, q)
	}
	total := func(measure string, products ...string) int64 {
		t.Helper()
		return whole(t, only(t, read(measure, nil, products...))[measure])
	}

	names := pageProducts(t, a)
	require.Subset(t, names, []string{"s30-comics", "s30-video"}, "the picker offers the products sold")
	require.NotContains(t, names, "s30-unpriced", "and no product without a price")
	require.Less(t, slices.Index(names, "s30-comics"), slices.Index(names, "s30-video"), "by name")

	require.EqualValues(t, 2, total("members"), "each customer once")
	require.Equal(t, map[string]int64{comics: 1, video: 2}, split(t, read("members", []string{"product_id"}), "product_id", "members"),
		"each product's holders apart: Alice in both")
	require.EqualValues(t, 1, total("members", comics), "comics alone")
	require.EqualValues(t, 2, total("members", video))
	require.EqualValues(t, 2, total("members", comics, video), "holding either")
	require.Equal(t, map[string]int64{comics: 1, video: 2}, split(t, read("net_new_members", []string{"product_id"}), "product_id", "net_new_members"),
		"each product's joins")

	byProduct := split(t, read("mrr", []string{"product_id"}), "product_id", "mrr")
	require.Len(t, byProduct, 2)
	require.Equal(t, byProduct[comics]+byProduct[video], total("mrr", comics, video), "revenue sums the products asked")
	require.Equal(t, total("mrr"), total("mrr", comics, video))
	require.Equal(t, byProduct[comics], total("mrr", comics))

	_, err = a.alpha.CancelSubscription(t.Context(), aliceComics.ID, billing.CancelSubscriptionParams{Reason: "Alice leaves comics", RevokeAccess: true})
	require.NoError(t, err)
	a.clock.Advance(time.Hour)
	require.EqualValues(t, 2, total("members"), "Alice still holds video")
	require.Equal(t, map[string]int64{video: 2}, split(t, read("members", []string{"product_id"}), "product_id", "members"), "comics has none")
	require.Zero(t, total("members", comics))
	require.Equal(t, map[string]int64{video: 2}, split(t, read("net_new_members", []string{"product_id"}), "product_id", "net_new_members"),
		"comics' join and leave net out")
	require.Zero(t, total("net_new_members", comics))
	require.EqualValues(t, 2, total("net_new_members"))
}

// pageProducts are the display names a metrics page offers its product
// picker, read over HTTP.
func pageProducts(t *testing.T, a *authorityWorld) []string {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/metrics/batch", a.alphaKey.Secret, map[string]any{"page": map[string]any{"range": map[string]any{"last": "30d"}}})
	require.Equal(t, http.StatusOK, status, string(raw))
	lines := bufio.NewScanner(bytes.NewReader(raw))
	require.True(t, lines.Scan(), string(raw))
	var first struct {
		Page *struct {
			Products []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"products"`
		} `json:"page"`
	}
	require.NoError(t, json.Unmarshal(lines.Bytes(), &first))
	require.NotNil(t, first.Page, string(raw))
	names := make([]string, 0, len(first.Page.Products))
	for _, product := range first.Page.Products {
		require.Regexp(t, `^prod_`, product.ID)
		names = append(names, product.Name)
	}
	return names
}
