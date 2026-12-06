//go:build integration

package critical_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/stripemock"
)

func TestSubscriptionItems(t *testing.T) {
	t.Run("engine-multi-item-renewal-discount-tax-and-forecast-metrics", testEngineMultiItemRenewalDiscountTaxAndForecast)
	t.Run("deferred-staged-renewal-preserves-all-items", testDeferredStagedMultiItemRenewal)
	t.Run("mid-cycle-proration-seats-removals-preview-and-idempotency", testMidCycleItemMutationsProrationAndIdempotency)
	t.Run("unified-cancel-all-and-resume", testUnifiedCancelAllAndResume)
	t.Run("hard-refusals-and-customer-isolation", testMultiItemHardRefusalsAndIsolation)
	t.Run("go-sdk-parity-embedded-and-remote", testSubscriptionItemsGoSDKParity)
	t.Run("calendar-monthly-addon-access-expiry-and-variable-month-renewal", testCalendarMonthlyAddonAccessExpiryAndVariableMonthRenewal)
	t.Run("product-scoped-recurring-discount-on-multi-item-renewal", testProductScopedRecurringDiscountMultiItemRenewal)
	t.Run("primary-item-price-change-preview-charge-parity-and-addons", testPrimaryItemPriceChangePreviewChargeParity)
	t.Run("non-primary-seated-to-non-seated-and-cross-product-refusal", testNonPrimarySeatedToNonSeatedAndCrossProduct)
}

func collectSubItems(t *testing.T, client *openrails.Client, subID billing.SubscriptionID) []billing.SubscriptionItem {
	t.Helper()
	var out []billing.SubscriptionItem
	for item, err := range client.Subscriptions().ListItems(t.Context(), subID) {
		require.NoError(t, err)
		out = append(out, item)
	}
	return out
}

func createItemCatalogProductPrice(
	t *testing.T,
	client *openrails.Client,
	key, displayName, currency string,
	unitMicros int64,
	intervalHours *int,
	intervalMonths *int,
	qty *catalog.Quantity,
	tierGroup *string,
	tierRank int,
	entitlements []string,
	requiredEntitlements []string,
) (*billing.Product, *billing.Price) {
	t.Helper()
	prod, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{
		Key:                  key,
		DisplayName:          displayName,
		TierGroup:            tierGroup,
		TierRank:             tierRank,
		Entitlements:         entitlements,
		RequiredEntitlements: requiredEntitlements,
	})
	require.NoError(t, err)
	terms := &billing.FixedPriceTerms{
		UnitAmount:            decUSD(unitMicros),
		BillingIntervalHours:  intervalHours,
		BillingIntervalMonths: intervalMonths,
		Quantity:              qty,
	}
	if intervalHours != nil {
		terms.AccessDurationHours = intervalHours
	}
	price, err := invoke[*billing.Price](t.Context(), client, "CreatePrice", billing.CreatePriceParams{
		ProductID:       prod.ID,
		Key:             key + "-price",
		Currency:        catalog.Currency(currency),
		Kind:            "fixed",
		FixedPriceTerms: terms,
	})
	require.NoError(t, err)
	return prod, price
}

func assertAPIErrorCode(t *testing.T, status int, raw []byte, wantStatus int, wantCode billing.ErrorCode) {
	t.Helper()
	require.Equal(t, wantStatus, status, "body: %s", string(raw))
	var env struct {
		Error struct {
			Code billing.ErrorCode `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &env), "body: %s", string(raw))
	require.Equal(t, wantCode, env.Error.Code, "body: %s", string(raw))
}

func assertStatusErrorCode(t *testing.T, err error, wantStatus int, wantCode billing.ErrorCode) {
	t.Helper()
	require.Error(t, err)
	var se *billing.StatusError
	require.True(t, errors.As(err, &se), "expected StatusError, got %T: %v", err, err)
	require.Equal(t, wantStatus, se.Status, "error: %+v", se)
	require.Equal(t, wantCode, se.Code, "error: %+v", se)
}

func testEngineMultiItemRenewalDiscountTaxAndForecast(t *testing.T) {
	a, provider := newPaymentWorld(t, func(w *world) {
		w.cfg.Merchants[0].Tax = &billing.TaxSettings{
			Mode:           billing.TaxModeManual,
			RequireAddress: true,
		}
	})
	aliceID, err := billing.ParseCustomerID(a.alice.ID)
	require.NoError(t, err)

	// Configure manual 10% US-NY exclusive sales tax and customer tax address.
	_, err = a.alpha.TaxRates().Create(t.Context(), billing.CreateTaxRateParams{
		DisplayName:  "NY 10% Tax",
		Jurisdiction: ptr("US-NY"),
		Country:      "US",
		State:        ptr("NY"),
		TaxType:      billing.TaxTypeSalesTax,
		RatePPM:      100_000, // 10%
	})
	require.NoError(t, err)
	_, err = a.alpha.Customers().Update(t.Context(), aliceID, billing.UpdateCustomerParams{
		TaxAddress: catalog.Value(billing.TaxAddress{Country: "US", State: "NY", PostalCode: "10001"}),
	})
	require.NoError(t, err)

	// Create 10% forever recurring discount + promo code.
	disc, err := a.alpha.Discounts().Create(t.Context(), billing.CreateDiscountParams{
		Name:       "VIP 10% Forever",
		Kind:       billing.DiscountKindPercent,
		PercentBps: ptr(1000), // 10%
		Duration:   billing.DiscountDurationForever,
	})
	require.NoError(t, err)
	_, err = a.alpha.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{
		DiscountID: disc.ID,
		Code:       "VIP10",
	})
	require.NoError(t, err)

	// Create base ($50/30d) + Add-on A ($20/30d) + Seated Add-on B ($10/seat/30d, 1..10 seats).
	_, basePrice := createItemCatalogProductPrice(t, a.alpha, "base-50", "Base Plan", "USD", 50_000_000, ptr(30*24), nil, nil, nil, 0, []string{"base:paid"}, nil)
	_, addonAPrice := createItemCatalogProductPrice(t, a.alpha, "addon-a", "Add-on A", "USD", 20_000_000, ptr(30*24), nil, nil, nil, 0, []string{"addon:a"}, nil)
	addonBProd, addonBPrice := createItemCatalogProductPrice(t, a.alpha, "addon-b", "Seated Add-on B", "USD", 10_000_000, ptr(30*24), nil, &catalog.Quantity{Min: 1, Max: 10}, nil, 0, []string{"addon:b"}, nil)

	// Initial purchase of Base ($50 - 10% = $45 + 10% tax = $49.50) with promo code VIP10.
	token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	input := billing.CreateMyCheckoutSessionParams{
		Lines:         []billing.LineParams{{PriceID: basePrice.ID}},
		DiscountCode:  "VIP10",
		ExpectedTotal: ptr(decUSD(49_500_000)),
		Reusable:      ptr(true),
		Payment:       &billing.PaymentParams{Token: token},
	}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "multi-init"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	initInv := paidCheckoutInvoiceOf(t, a.alpha, raw)
	require.Equal(t, billing.InvoicePaid, initInv.Status)
	require.NotNil(t, initInv.Lines[0].SubscriptionID)
	subID := *initInv.Lines[0].SubscriptionID

	// Add Add-on A ($20) and Seated Add-on B (3 seats = $30) via staff with proration_behavior="none".
	addA, err := a.alpha.Subscriptions().CreateItem(t.Context(), subID, billing.AddSubscriptionItemParams{
		PriceID:           addonAPrice.ID,
		ProrationBehavior: "none",
		Reason:            "attach add-on A",
	}, openrails.WithIdempotencyKey("staff-add-a"))
	require.NoError(t, err)
	require.Equal(t, "succeeded", addA.Status)
	require.NotNil(t, addA.ItemID)

	addB, err := a.alpha.Subscriptions().CreateItem(t.Context(), subID, billing.AddSubscriptionItemParams{
		PriceID:           addonBPrice.ID,
		Quantity:          ptr(3),
		ProrationBehavior: "none",
		Reason:            "attach 3 seats of add-on B",
	}, openrails.WithIdempotencyKey("staff-add-b"))
	require.NoError(t, err)
	require.Equal(t, "succeeded", addB.Status)
	require.NotNil(t, addB.ItemID)

	items := collectSubItems(t, a.alpha, subID)
	require.Len(t, items, 3)

	// Verify forecast renewal revenue metrics include ALL 3 items ($50 + $20 + $30 = $100).
	sub, err := a.alpha.Subscriptions().Get(t.Context(), subID)
	require.NoError(t, err)
	require.NotNil(t, sub.CurrentPeriodEndsAt)
	due := *sub.CurrentPeriodEndsAt
	forecast := metricTable(t, a.alpha, billing.QueryMetricsParams{
		Measures: []string{"renewals_due"},
		Range:    &billing.MetricsRange{From: a.clock.Now().Format(time.RFC3339), To: due.Add(24 * time.Hour).Format(time.RFC3339)},
		Filters:  map[string][]string{"currency": {"USD"}},
	})
	require.NotEmpty(t, forecast)
	gotDue, ok := forecast[0]["renewals_due"].(metricMoney)
	require.True(t, ok, "unexpected renewals_due type: %T", forecast[0]["renewals_due"])
	require.EqualValues(t, int64(100_000_000), gotDue.native, "renewals_due must sum all 3 live items ($50 + $20 + $30 = $100)")

	// Advance clock past period end and run billing pass to settle the multi-item renewal.
	fleet := quietFleet(t, a.world)
	a.clock.advanceTo(due.Add(time.Minute))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	eventually(t, func() bool {
		cur, err := a.alpha.Subscriptions().Get(t.Context(), subID)
		return err == nil && cur.CurrentPeriodStartsAt != nil && cur.CurrentPeriodStartsAt.Equal(due)
	}, 20*time.Second, 25*time.Millisecond, "multi-item renewal must settle")

	// Verify exactly 1 renewal invoice with 3 lines ($100 subtotal - $10 discount = $90 net + $9 tax = $99 total).
	invPage, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: aliceID})
	require.NoError(t, err)
	var renewalInv *billing.Invoice
	for i := range invPage.Items {
		inv := &invPage.Items[i]
		if inv.ID != initInv.ID && inv.Origin == "subscription" {
			renewalInv = inv
			break
		}
	}
	require.NotNil(t, renewalInv, "expected renewal invoice")
	require.Equal(t, billing.InvoicePaid, renewalInv.Status)
	require.Equal(t, decUSD(100_000_000), renewalInv.Subtotal)
	require.Equal(t, decUSD(10_000_000), renewalInv.DiscountAmount)
	require.Equal(t, decUSD(9_000_000), renewalInv.TaxAmount)
	require.Equal(t, decUSD(99_000_000), renewalInv.Total)
	require.Len(t, renewalInv.Lines, 3, "renewal invoice must have exactly 3 lines")

	seenItemIDs := map[billing.SubscriptionItemID]bool{}
	for idx, line := range renewalInv.Lines {
		require.NotNil(t, line.SubscriptionID)
		require.Equal(t, subID, *line.SubscriptionID)
		require.NotNil(t, line.SubscriptionItemID, "line %d must carry subscription_item_id", idx)
		seenItemIDs[*line.SubscriptionItemID] = true
	}
	require.Len(t, seenItemIDs, 3)
	for _, it := range items {
		require.True(t, seenItemIDs[it.ID], "missing renewal line for item %s", it.ID)
	}

	// Verify Stripe charged exactly 9900 cents ($99.00) on the renewal.
	effects := provider.effects(t)
	require.Len(t, effects, 2)
	require.EqualValues(t, 4950, effects[0].Amount)
	require.EqualValues(t, 9900, effects[1].Amount)

	// Verify entitlements and product_access quantity=3 on Seated Add-on B across the renewed period.
	ent, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
		CustomerID:   aliceID,
		Entitlements: []string{"base:paid", "addon:a", "addon:b"},
	})
	require.NoError(t, err)
	require.True(t, ent.Entitlements["base:paid"])
	require.True(t, ent.Entitlements["addon:a"])
	require.True(t, ent.Entitlements["addon:b"])

	var seatQty *int32
	var accessEnd time.Time
	require.NoError(t, a.world.pool.QueryRow(t.Context(),
		"SELECT quantity, ends_at FROM "+pgx.Identifier{a.world.schema, "product_access"}.Sanitize()+
			" WHERE merchant_id = $1 AND customer_id = $2 AND product_id = $3 AND source_type = 'subscription' AND revoked_at IS NULL ORDER BY ends_at DESC LIMIT 1",
		a.alpha.MerchantID().UUID(), aliceID.UUID(), addonBProd.ID.UUID()).Scan(&seatQty, &accessEnd))
	require.NotNil(t, seatQty)
	require.Equal(t, int32(3), *seatQty)
	curSub, err := a.alpha.Subscriptions().Get(t.Context(), subID)
	require.NoError(t, err)
	sameInstant(t, *curSub.CurrentPeriodEndsAt, accessEnd)
}

func testDeferredStagedMultiItemRenewal(t *testing.T) {
	a, p := newNMIWorld(t)
	sub := buyNMIEngine(t, a, p, a.aliceToken, "staged-base", "1111")
	aliceID := sub.CustomerID

	// Add a $5/week add-on item (matching 7-day cadence).
	_, addonPrice := createItemCatalogProductPrice(t, a.alpha, "staged-addon", "Staged Add-on", "USD", 5_000_000, ptr(7*24), nil, nil, nil, 0, []string{"staged:addon"}, nil)
	addRes, err := a.alpha.Subscriptions().CreateItem(t.Context(), sub.ID, billing.AddSubscriptionItemParams{
		PriceID:           addonPrice.ID,
		ProrationBehavior: "none",
		Reason:            "attach staged add-on",
	}, openrails.WithIdempotencyKey("staged-add-1"))
	require.NoError(t, err)
	require.NotNil(t, addRes.ItemID)

	// Switch merchant to ReadOnly (limited posture, BookArmed=false) before renewal.
	setPosture(t, a, "limited")
	fleet := quietFleet(t, a.world)

	due := *sub.CurrentPeriodEndsAt
	a.clock.advanceTo(due.Add(time.Minute))
	runRegistered(t, fleet, "openrails.billing_pass", 1)

	// Verify renewal is staged in pending actions with combined amount $15, and NO renewal invoice opened yet.
	pending := getPendingActionsHTTP(t, a, a.aliceToken)
	var chargeActionID string
	for _, item := range pending.Items {
		if item.Source == billing.PendingActionSourceAction && item.SubscriptionID != nil && *item.SubscriptionID == sub.ID && item.Category == billing.PendingActionCharge {
			chargeActionID = item.ID
			require.NotNil(t, item.Amount)
			require.Equal(t, decUSD(15_000_000), *item.Amount)
		}
	}
	require.NotEmpty(t, chargeActionID, "expected staged multi-item renewal charge action")

	invBefore, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: aliceID})
	require.NoError(t, err)
	require.Len(t, invBefore.Items, 1, "deferred OpenRenewal must not open renewal invoice while staged")

	// Approve the staged pending action and settle.
	chargeOpID, err := billing.ParseProviderOperationID(chargeActionID)
	require.NoError(t, err)
	appRes, err := a.alpha.Merchant().ApprovePendingActions(t.Context(), billing.ApprovePendingActionsParams{
		IDs:    []billing.ProviderOperationID{chargeOpID},
		Reason: "approve staged multi-item renewal",
	})
	require.NoError(t, err)
	require.Len(t, appRes.Approved, 1)
	settleOperations(t, fleet)

	eventually(t, func() bool {
		cur, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		return err == nil && cur.CurrentPeriodStartsAt != nil && cur.CurrentPeriodStartsAt.Equal(due)
	}, 20*time.Second, 25*time.Millisecond, "approved staged renewal must settle")

	// Verify exact 2-line renewal invoice totaling $15 ($10 base + $5 add-on).
	invAfter, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: aliceID})
	require.NoError(t, err)
	require.Len(t, invAfter.Items, 2)
	var renInv *billing.Invoice
	for i := range invAfter.Items {
		if len(invAfter.Items[i].Lines) == 2 {
			renInv = &invAfter.Items[i]
			break
		}
	}
	require.NotNil(t, renInv, "expected 2-line renewal invoice after approval")
	require.Equal(t, billing.InvoicePaid, renInv.Status)
	require.Equal(t, decUSD(15_000_000), renInv.Total)
	for _, line := range renInv.Lines {
		require.NotNil(t, line.SubscriptionItemID)
	}
}

func testMidCycleItemMutationsProrationAndIdempotency(t *testing.T) {
	a, provider := newPaymentWorld(t)
	aliceID, err := billing.ParseCustomerID(a.alice.ID)
	require.NoError(t, err)

	// Base ($50 / 48h), Add-on A ($20 / 48h), Seated Add-on B ($10/seat / 48h), Add-on C ($12 / 48h).
	_, basePrice := createItemCatalogProductPrice(t, a.alpha, "mid-base", "Base", "USD", 50_000_000, ptr(48), nil, nil, nil, 0, []string{"mid:base"}, nil)
	_, addonAPrice := createItemCatalogProductPrice(t, a.alpha, "mid-addon-a", "Add-on A", "USD", 20_000_000, ptr(48), nil, nil, nil, 0, []string{"mid:a"}, nil)
	addonBProd, addonBPrice := createItemCatalogProductPrice(t, a.alpha, "mid-addon-b", "Seated B", "USD", 10_000_000, ptr(48), nil, &catalog.Quantity{Min: 1, Max: 10}, nil, 0, []string{"mid:b"}, nil)
	_, addonCPrice := createItemCatalogProductPrice(t, a.alpha, "mid-addon-c", "Add-on C", "USD", 12_000_000, ptr(48), nil, nil, nil, 0, []string{"mid:c"}, nil)

	token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
		Lines:         []billing.LineParams{{PriceID: basePrice.ID}},
		ExpectedTotal: ptr(decUSD(50_000_000)),
		Reusable:      ptr(true),
		Payment:       &billing.PaymentParams{Token: token},
	}, map[string]string{"Idempotency-Key": "mid-init"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	initInv := paidCheckoutInvoiceOf(t, a.alpha, raw)
	subID := *initInv.Lines[0].SubscriptionID
	sub, err := a.alpha.Subscriptions().Get(t.Context(), subID)
	require.NoError(t, err)

	// Advance to 25% elapsed (36h remaining = 75%) and add Seated Add-on B (2 seats = $20 -> $15 prorated).
	quarter := sub.CurrentPeriodStartsAt.Add(12 * time.Hour)
	a.clock.advanceTo(quarter)

	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subID.String()+"/items", a.aliceToken, billing.AddSubscriptionItemParams{
		PriceID:  addonBPrice.ID,
		Quantity: ptr(2),
	}, map[string]string{"Idempotency-Key": "cust-add-b"})
	require.Equal(t, http.StatusOK, status, string(raw))
	var addedB billing.SubscriptionItemChange
	require.NoError(t, json.Unmarshal(raw, &addedB))
	require.NotNil(t, addedB.ItemID)
	addonBItemID := *addedB.ItemID
	require.Equal(t, decUSD(15_000_000), addedB.AmountDueNow)

	// Advance to exact 50% midpoint (24h elapsed, 24h remaining).
	midpoint := sub.CurrentPeriodStartsAt.Add(24 * time.Hour)
	a.clock.advanceTo(midpoint)

	// 1. Customer preview of Add-on A ($20 at 50% remaining = $10 due now, $90 next renewal = $50 + $20 + $20) writes nothing.
	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subID.String()+"/items/preview", a.aliceToken, billing.PreviewSubscriptionItemChangeParams{
		Action:  "add",
		PriceID: &addonAPrice.ID,
	}, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var prev billing.SubscriptionItemChangePreview
	require.NoError(t, json.Unmarshal(raw, &prev))
	require.Equal(t, "now", prev.Effective)
	require.Equal(t, decUSD(10_000_000), prev.AmountDueNow)
	require.Equal(t, decUSD(90_000_000), prev.NextChargeAmount)
	require.Len(t, collectSubItems(t, a.alpha, subID), 2, "preview must not write items")
	require.Len(t, provider.effects(t), 2, "preview must not charge")

	// 2. Customer adds Add-on A with Idempotency-Key -> charges $10, creates adjustment invoice, grants access.
	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subID.String()+"/items", a.aliceToken, billing.AddSubscriptionItemParams{
		PriceID: addonAPrice.ID,
	}, map[string]string{"Idempotency-Key": "cust-add-a"})
	require.Equal(t, http.StatusOK, status, string(raw))
	var addedA billing.SubscriptionItemChange
	require.NoError(t, json.Unmarshal(raw, &addedA))
	require.Equal(t, "succeeded", addedA.Status)
	require.Equal(t, decUSD(10_000_000), addedA.AmountDueNow)
	require.Equal(t, decUSD(90_000_000), addedA.NextChargeAmount)
	require.NotNil(t, addedA.ItemID)
	addonAItemID := *addedA.ItemID
	require.Len(t, provider.effects(t), 3)
	require.EqualValues(t, 1000, provider.effects(t)[2].Amount)

	// Replay with identical key + body -> returns same response without extra charge.
	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subID.String()+"/items", a.aliceToken, billing.AddSubscriptionItemParams{
		PriceID: addonAPrice.ID,
	}, map[string]string{"Idempotency-Key": "cust-add-a"})
	require.Equal(t, http.StatusOK, status, string(raw))
	var replayA billing.SubscriptionItemChange
	require.NoError(t, json.Unmarshal(raw, &replayA))
	require.Equal(t, addonAItemID, *replayA.ItemID)
	require.Len(t, provider.effects(t), 3, "idempotent replay must not charge twice")

	// Replay same key with DIFFERENT payload -> 422 idempotency_key_reused.
	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subID.String()+"/items", a.aliceToken, billing.AddSubscriptionItemParams{
		PriceID: addonCPrice.ID,
	}, map[string]string{"Idempotency-Key": "cust-add-a"})
	assertAPIErrorCode(t, status, raw, http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused)

	// Verify paid adjustment invoice linked to addonAItemID.
	invPage, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: aliceID})
	require.NoError(t, err)
	var foundAdj bool
	for _, inv := range invPage.Items {
		for _, line := range inv.Lines {
			if line.SubscriptionItemID != nil && *line.SubscriptionItemID == addonAItemID {
				require.Equal(t, billing.InvoicePaid, inv.Status)
				require.Equal(t, decUSD(10_000_000), inv.Total)
				foundAdj = true
			}
		}
	}
	require.True(t, foundAdj, "expected paid adjustment invoice linked to added subscription_item_id")

	// 3. Customer increases Seated Add-on B seats 2 -> 4 (+$10 prorated at 50% remaining).
	status, raw = a.request(t, http.MethodPatch, "/v1/me/subscriptions/"+subID.String()+"/items/"+addonBItemID.String(), a.aliceToken, billing.UpdateSubscriptionItemParams{
		Quantity: ptr(4),
	}, map[string]string{"Idempotency-Key": "cust-seat-up"})
	require.Equal(t, http.StatusOK, status, string(raw))
	var seatUp billing.SubscriptionItemChange
	require.NoError(t, json.Unmarshal(raw, &seatUp))
	require.Equal(t, "now", seatUp.Effective)
	require.Equal(t, decUSD(10_000_000), seatUp.AmountDueNow)

	// Verify product_access resized to 4 seats for Seated Add-on B (subscription window).
	var seatQty *int32
	require.NoError(t, a.world.pool.QueryRow(t.Context(),
		"SELECT quantity FROM "+pgx.Identifier{a.world.schema, "product_access"}.Sanitize()+
			" WHERE merchant_id = $1 AND customer_id = $2 AND product_id = $3 AND source_type = 'subscription' AND revoked_at IS NULL ORDER BY starts_at DESC LIMIT 1",
		a.alpha.MerchantID().UUID(), aliceID.UUID(), addonBProd.ID.UUID()).Scan(&seatQty))
	require.NotNil(t, seatQty)
	require.Equal(t, int32(4), *seatQty)

	// 4. Customer schedules seat decrease 4 -> 2 AND schedules removal of Add-on A at period_end.
	status, raw = a.request(t, http.MethodPatch, "/v1/me/subscriptions/"+subID.String()+"/items/"+addonBItemID.String(), a.aliceToken, billing.UpdateSubscriptionItemParams{
		Quantity: ptr(2),
	}, map[string]string{"Idempotency-Key": "cust-seat-down"})
	require.Equal(t, http.StatusOK, status, string(raw))
	var seatDown billing.SubscriptionItemChange
	require.NoError(t, json.Unmarshal(raw, &seatDown))
	require.Equal(t, "period_end", seatDown.Effective)
	require.Equal(t, catalog.Decimal("0"), seatDown.AmountDueNow)

	status, raw = a.request(t, http.MethodDelete, "/v1/me/subscriptions/"+subID.String()+"/items/"+addonAItemID.String()+"?effective=period_end", a.aliceToken, nil, map[string]string{"Idempotency-Key": "cust-rem-a"})
	require.Equal(t, http.StatusOK, status, string(raw))
	var remA billing.SubscriptionItemChange
	require.NoError(t, json.Unmarshal(raw, &remA))
	require.Equal(t, "period_end", remA.Effective)

	// Add-on A still has access until period end.
	ent, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
		CustomerID:   aliceID,
		Entitlements: []string{"mid:base", "mid:a", "mid:b"},
	})
	require.NoError(t, err)
	require.True(t, ent.Entitlements["mid:a"])

	// 5. Staff refuses immediate charged AddItem without proration_behavior="none".
	_, err = a.alpha.Subscriptions().CreateItem(t.Context(), subID, billing.AddSubscriptionItemParams{
		PriceID: addonCPrice.ID,
		Reason:  "staff try charge",
	}, openrails.WithIdempotencyKey("staff-refuse-c"))
	assertStatusErrorCode(t, err, http.StatusForbidden, billing.CodeCustomerActionRequired)

	// 6. Staff adds Add-on C with proration_behavior="none" ($0 now), then immediately removes it with revoke_access=true!
	addC, err := a.alpha.Subscriptions().CreateItem(t.Context(), subID, billing.AddSubscriptionItemParams{
		PriceID:           addonCPrice.ID,
		ProrationBehavior: "none",
		Reason:            "comp add-on C",
	}, openrails.WithIdempotencyKey("staff-add-c"))
	require.NoError(t, err)
	require.NotNil(t, addC.ItemID)
	ent, err = a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: aliceID, Entitlements: []string{"mid:c"}})
	require.NoError(t, err)
	require.True(t, ent.Entitlements["mid:c"])

	remC, err := a.alpha.Subscriptions().DeleteItem(t.Context(), subID, *addC.ItemID, billing.RemoveSubscriptionItemParams{
		Effective:    "now",
		RevokeAccess: true,
		Reason:       "remove C now",
	}, openrails.WithIdempotencyKey("staff-rem-c"))
	require.NoError(t, err)
	require.Equal(t, "now", remC.Effective)

	// Only Add-on C's access is revoked; Base + Add-on A + Seated Add-on B remain untouched!
	ent, err = a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
		CustomerID:   aliceID,
		Entitlements: []string{"mid:base", "mid:a", "mid:b", "mid:c"},
	})
	require.NoError(t, err)
	require.True(t, ent.Entitlements["mid:base"])
	require.True(t, ent.Entitlements["mid:a"])
	require.True(t, ent.Entitlements["mid:b"])
	require.False(t, ent.Entitlements["mid:c"])

	// 7. Renew at period end -> Add-on A drops off, Seated Add-on B bills 2 seats ($20), Base bills $50 -> total $70!
	due := *sub.CurrentPeriodEndsAt
	fleet := quietFleet(t, a.world)
	a.clock.advanceTo(due.Add(time.Minute))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	eventually(t, func() bool {
		cur, err := a.alpha.Subscriptions().Get(t.Context(), subID)
		return err == nil && cur.CurrentPeriodStartsAt != nil && cur.CurrentPeriodStartsAt.Equal(due)
	}, 20*time.Second, 25*time.Millisecond, "renewal after scheduled changes must settle")

	liveAfter := collectSubItems(t, a.alpha, subID)
	require.Len(t, liveAfter, 2, "Add-on A must be removed at renewal")
	require.Equal(t, int(2), *liveAfter[1].Quantity, "Seated Add-on B must apply scheduled decrease to 2 seats")

	effects := provider.effects(t)
	lastCharge := effects[len(effects)-1]
	require.EqualValues(t, 7000, lastCharge.Amount, "renewal must bill $50 base + 2*$10 seated = $70")

	// Verify MRR log recorded item_added, seat_change, and item_removed item-level entries with zero cancel/logo churn.
	var itemAddedCount, itemRemovedCount, seatChangeCount, cancelCount int
	require.NoError(t, a.world.pool.QueryRow(t.Context(),
		"SELECT count(*) FILTER (WHERE kind = 'level' AND cause = 'item_added' AND subscription_item_id IS NOT NULL), "+
			"count(*) FILTER (WHERE kind = 'level' AND cause = 'item_removed' AND subscription_item_id IS NOT NULL), "+
			"count(*) FILTER (WHERE kind = 'level' AND cause = 'seat_change' AND subscription_item_id IS NOT NULL), "+
			"count(*) FILTER (WHERE kind = 'cancel') "+
			"FROM "+pgx.Identifier{a.world.schema, "mrr_log"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2",
		a.alpha.MerchantID().UUID(), subID.UUID()).Scan(&itemAddedCount, &itemRemovedCount, &seatChangeCount, &cancelCount))
	require.GreaterOrEqual(t, itemAddedCount, 3, "expected item_added MRR log rows")
	require.GreaterOrEqual(t, itemRemovedCount, 2, "expected item_removed MRR log rows (C immediate + A at renewal)")
	require.GreaterOrEqual(t, seatChangeCount, 2, "expected seat_change MRR log rows (B 2->4 and 4->2)")
	require.Equal(t, 0, cancelCount, "item mutations must never log subscription cancel/logo churn")
}

func testUnifiedCancelAllAndResume(t *testing.T) {
	a, _, sub := purchasedMembership(t, 48)
	aliceID := sub.CustomerID

	_, addonPrice := createItemCatalogProductPrice(t, a.alpha, "cancel-addon", "Cancel Add-on", "USD", 5_000_000, ptr(48), nil, &catalog.Quantity{Min: 1, Max: 5}, nil, 0, []string{"cancel:addon"}, nil)
	addRes, err := a.alpha.Subscriptions().CreateItem(t.Context(), sub.ID, billing.AddSubscriptionItemParams{
		PriceID:           addonPrice.ID,
		Quantity:          ptr(2),
		ProrationBehavior: "none",
		Reason:            "attach add-on",
	}, openrails.WithIdempotencyKey("cancel-add"))
	require.NoError(t, err)
	addonItemID := *addRes.ItemID

	// Schedule a seat decrease on the add-on so we verify CancelSubscription clears pending changes across ALL items.
	_, err = a.alpha.Subscriptions().UpdateItem(t.Context(), sub.ID, addonItemID, billing.UpdateSubscriptionItemParams{
		Quantity: ptr(1),
		Reason:   "schedule seat drop",
	}, openrails.WithIdempotencyKey("cancel-sched-drop"))
	require.NoError(t, err)

	// 1. Customer cancel at period end: clears pending item change, keeps access for both items.
	status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{"reason": "period end cancel"}, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	canceled, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
	require.NoError(t, err)
	require.True(t, canceled.CancelAtPeriodEnd)
	for _, it := range collectSubItems(t, a.alpha, sub.ID) {
		require.Nil(t, it.ScheduledChange, "cancel must clear pending_* across all items")
	}
	ent, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: aliceID, Entitlements: []string{"membership:paid", "cancel:addon"}})
	require.NoError(t, err)
	require.True(t, ent.Entitlements["membership:paid"])
	require.True(t, ent.Entitlements["cancel:addon"])

	// 2. Customer ResumeSubscription restores billing for ALL live items.
	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/resume", a.aliceToken, nil, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	resumed, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
	require.NoError(t, err)
	require.False(t, resumed.CancelAtPeriodEnd)
	require.Len(t, resumed.Items, 2)

	// 3. Cancel immediately with RevokeAccess=true: revokes access across ALL items atomically and writes unified churn MRR (logo_delta = -1).
	_, err = a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{
		Reason:       "immediate cancel all",
		RevokeAccess: true,
	})
	require.NoError(t, err)
	ent, err = a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: aliceID, Entitlements: []string{"membership:paid", "cancel:addon"}})
	require.NoError(t, err)
	require.False(t, ent.Entitlements["membership:paid"])
	require.False(t, ent.Entitlements["cancel:addon"])

	// Verify unified cancel wrote one subscription-scoped cancel row (subscription_item_id IS NULL) and churned combined MRR to 0.
	var cancelRowCount int
	require.NoError(t, a.world.pool.QueryRow(t.Context(),
		"SELECT count(*) FROM "+pgx.Identifier{a.world.schema, "mrr_log"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'cancel' AND action = 'decided' AND subscription_item_id IS NULL",
		a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&cancelRowCount))
	require.GreaterOrEqual(t, cancelRowCount, 1)
	require.EqualValues(t, int64(0), mrrThrough(t, a, "mrr", a.clock.Now().Add(time.Minute)), "combined MRR must be 0 after immediate unified cancel")
}

func testMultiItemHardRefusalsAndIsolation(t *testing.T) {
	// 1. Provider-billed Stripe subscription -> 409 subscription_multi_item_unsupported_on_rail.
	t.Run("provider-stripe-refused", func(t *testing.T) {
		s := stripeSeatMembership(t)
		_, addonPrice := createItemCatalogProductPrice(t, s.alpha, "ps-addon", "Addon", "USD", 5_000_000, nil, ptr(1), nil, nil, 0, []string{"ps:addon"}, nil)
		_, err := s.alpha.Subscriptions().CreateItem(t.Context(), s.sub.ID, billing.AddSubscriptionItemParams{
			PriceID:           addonPrice.ID,
			ProrationBehavior: "none",
		}, openrails.WithIdempotencyKey("ps-refuse"))
		assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeSubscriptionMultiItemUnsupportedOnRail)
	})

	// 2. Provider NMI schedule -> 409 subscription_multi_item_unsupported_on_rail.
	t.Run("nmi-schedule-refused", func(t *testing.T) {
		a, p := newNMIWorld(t)
		schedSub := nmiMembershipOn(t, a, p, catalog.Field[int]{})
		_, addonPrice := createItemCatalogProductPrice(t, a.alpha, "nmi-sched-addon", "Addon", "USD", 5_000_000, nil, ptr(1), nil, nil, 0, []string{"nmi:addon"}, nil)
		_, err := a.alpha.Subscriptions().CreateItem(t.Context(), schedSub.ID, billing.AddSubscriptionItemParams{
			PriceID:           addonPrice.ID,
			ProrationBehavior: "none",
		}, openrails.WithIdempotencyKey("nmi-sched-refuse"))
		assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeSubscriptionMultiItemUnsupportedOnRail)
	})

	// 3. All validation & tenant/customer isolation invariants on an active engine subscription.
	a, _, sub := purchasedMembership(t, 24) // USD, 24h cadence
	primaryItemID := sub.Items[0].ID

	// Mixed currency (EUR on USD sub) -> 422 price_change_currency_mismatch.
	_, eurPrice := createItemCatalogProductPrice(t, a.alpha, "eur-addon", "EUR Add-on", "EUR", 5_000_000, ptr(24), nil, nil, nil, 0, []string{"eur:a"}, nil)
	_, err := a.alpha.Subscriptions().CreateItem(t.Context(), sub.ID, billing.AddSubscriptionItemParams{
		PriceID:           eurPrice.ID,
		ProrationBehavior: "none",
	}, openrails.WithIdempotencyKey("ref-eur"))
	assertStatusErrorCode(t, err, http.StatusUnprocessableEntity, billing.CodePriceChangeCurrencyMismatch)

	// Mixed cadence (monthly on 24h sub) -> 409 subscription_item_cadence_mismatch.
	_, monthlyPrice := createItemCatalogProductPrice(t, a.alpha, "mo-addon", "Monthly Add-on", "USD", 5_000_000, nil, ptr(1), nil, nil, 0, []string{"mo:a"}, nil)
	_, err = a.alpha.Subscriptions().CreateItem(t.Context(), sub.ID, billing.AddSubscriptionItemParams{
		PriceID:           monthlyPrice.ID,
		ProrationBehavior: "none",
	}, openrails.WithIdempotencyKey("ref-cadence"))
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeSubscriptionItemCadenceMismatch)

	// Duplicate product -> 409 already_owned.
	_, err = a.alpha.Subscriptions().CreateItem(t.Context(), sub.ID, billing.AddSubscriptionItemParams{
		PriceID:           *sub.PriceID,
		ProrationBehavior: "none",
	}, openrails.WithIdempotencyKey("ref-dup"))
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeAlreadyOwned)

	// Missing required_entitlements -> 403 entitlement_required.
	_, gatedPrice := createItemCatalogProductPrice(t, a.alpha, "gated-addon", "Gated Add-on", "USD", 5_000_000, ptr(24), nil, nil, nil, 0, []string{"gated:a"}, []string{"vip:required"})
	_, err = a.alpha.Subscriptions().CreateItem(t.Context(), sub.ID, billing.AddSubscriptionItemParams{
		PriceID:           gatedPrice.ID,
		ProrationBehavior: "none",
	}, openrails.WithIdempotencyKey("ref-ent"))
	assertStatusErrorCode(t, err, http.StatusForbidden, billing.CodeEntitlementRequired)

	// Credit-granting product -> 409 subscription_item_credit_unsupported.
	creditProd, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key:         "credit-addon",
		DisplayName: "Credit Add-on",
		CreditGrant: &catalog.CreditGrantSpec{Amount: ptr(decUSD(5_000_000)), Currency: "USD"},
	})
	require.NoError(t, err)
	creditPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID:       creditProd.ID,
		Key:             "credit-addon-day",
		Currency:        "USD",
		Kind:            "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)},
	})
	require.NoError(t, err)
	_, err = a.alpha.Subscriptions().CreateItem(t.Context(), sub.ID, billing.AddSubscriptionItemParams{
		PriceID:           creditPrice.ID,
		ProrationBehavior: "none",
	}, openrails.WithIdempotencyKey("ref-credit"))
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeSubscriptionItemCreditUnsupported)

	// Removing primary item -> 409 subscription_item_cannot_remove_primary.
	_, err = a.alpha.Subscriptions().DeleteItem(t.Context(), sub.ID, primaryItemID, billing.RemoveSubscriptionItemParams{
		Effective: "period_end",
	}, openrails.WithIdempotencyKey("ref-primary"))
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeSubscriptionItemCannotRemovePrimary)

	// Cross-customer /v1/me/subscriptions/{alice_sub}/items with bobToken -> 404 resource_not_found.
	status, raw := a.request(t, http.MethodGet, "/v1/me/subscriptions/"+sub.ID.String()+"/items", a.bobToken, nil, nil)
	assertAPIErrorCode(t, status, raw, http.StatusNotFound, billing.CodeResourceNotFound)

	// Exceeding MaxSubscriptionItems (25 live items: 1 primary + 24 add-ons succeed, 25th add-on refused with 409 subscription_item_limit_exceeded).
	for i := 1; i <= billing.MaxSubscriptionItems; i++ {
		key := fmt.Sprintf("cap-addon-%02d", i)
		_, p := createItemCatalogProductPrice(t, a.alpha, key, key, "USD", 1_000_000, ptr(24), nil, nil, nil, 0, []string{"cap:" + key}, nil)
		_, addErr := a.alpha.Subscriptions().CreateItem(t.Context(), sub.ID, billing.AddSubscriptionItemParams{
			PriceID:           p.ID,
			ProrationBehavior: "none",
		}, openrails.WithIdempotencyKey("cap-key-"+key))
		if i < billing.MaxSubscriptionItems {
			require.NoError(t, addErr, "item %d should succeed", i)
		} else {
			assertStatusErrorCode(t, addErr, http.StatusConflict, billing.CodeSubscriptionItemLimitExceeded)
		}
	}
}

func testSubscriptionItemsGoSDKParity(t *testing.T) {
	a, _, sub := purchasedMembership(t, 48)
	_, p1 := createItemCatalogProductPrice(t, a.alpha, "sdk-addon-1", "SDK Add-on 1", "USD", 4_000_000, ptr(48), nil, &catalog.Quantity{Min: 1, Max: 5}, nil, 0, []string{"sdk:1"}, nil)
	_, p2 := createItemCatalogProductPrice(t, a.alpha, "sdk-addon-2", "SDK Add-on 2", "USD", 6_000_000, ptr(48), nil, &catalog.Quantity{Min: 1, Max: 5}, nil, 0, []string{"sdk:2"}, nil)

	for _, tc := range []struct {
		name   string
		client *openrails.Client
		price  *billing.Price
		prefix string
	}{
		{"embedded", a.alpha, p1, "emb"},
		{"remote", a.alphaRemote, p2, "rem"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev, err := tc.client.Subscriptions().PreviewItemChange(t.Context(), sub.ID, billing.PreviewSubscriptionItemChangeParams{
				Action:            "add",
				PriceID:           &tc.price.ID,
				Quantity:          ptr(2),
				ProrationBehavior: "none",
			})
			require.NoError(t, err)
			require.Equal(t, catalog.Decimal("0"), prev.AmountDueNow)

			added, err := tc.client.Subscriptions().CreateItem(t.Context(), sub.ID, billing.AddSubscriptionItemParams{
				PriceID:           tc.price.ID,
				Quantity:          ptr(2),
				ProrationBehavior: "none",
				Reason:            "sdk test add",
			}, openrails.WithIdempotencyKey(tc.prefix+"-add"))
			require.NoError(t, err)
			require.NotNil(t, added.ItemID)

			listed := collectSubItems(t, tc.client, sub.ID)
			var found bool
			for _, it := range listed {
				if it.ID == *added.ItemID {
					found = true
				}
			}
			require.True(t, found)

			upd, err := tc.client.Subscriptions().UpdateItem(t.Context(), sub.ID, *added.ItemID, billing.UpdateSubscriptionItemParams{
				Quantity: ptr(1),
				Reason:   "sdk test seat drop",
			}, openrails.WithIdempotencyKey(tc.prefix+"-upd"))
			require.NoError(t, err)
			require.Equal(t, "period_end", upd.Effective)

			del, err := tc.client.Subscriptions().DeleteItem(t.Context(), sub.ID, *added.ItemID, billing.RemoveSubscriptionItemParams{
				Effective:    "now",
				RevokeAccess: true,
				Reason:       "sdk test remove",
			}, openrails.WithIdempotencyKey(tc.prefix+"-del"))
			require.NoError(t, err)
			require.Equal(t, "now", del.Effective)
		})
	}
}

func testCalendarMonthlyAddonAccessExpiryAndVariableMonthRenewal(t *testing.T) {
	// Start on 2027-02-01 UTC (28-day February = 672h) so March renewal tests 672h -> 744h transition.
	feb1 := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	mar1 := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	apr1 := time.Date(2027, 4, 1, 0, 0, 0, 0, time.UTC)

	a, provider := newPaymentWorld(t)
	a.clock.advanceTo(feb1)
	aliceID, err := billing.ParseCustomerID(a.alice.ID)
	require.NoError(t, err)

	// Calendar-monthly base and add-on: AccessDurationHours == nil, BillingIntervalMonths == 1.
	_, basePrice := createItemCatalogProductPrice(t, a.alpha, "cal-base", "Cal Base", "USD", 30_000_000, nil, ptr(1), nil, nil, 0, []string{"cal:base"}, nil)
	addonProd, addonPrice := createItemCatalogProductPrice(t, a.alpha, "cal-addon", "Cal Addon", "USD", 15_000_000, nil, ptr(1), nil, nil, 0, []string{"cal:addon"}, nil)

	token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
		Lines:         []billing.LineParams{{PriceID: basePrice.ID}},
		ExpectedTotal: ptr(decUSD(30_000_000)),
		Reusable:      ptr(true),
		Payment:       &billing.PaymentParams{Token: token},
	}, map[string]string{"Idempotency-Key": "cal-init"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	initInv := paidCheckoutInvoiceOf(t, a.alpha, raw)
	subID := *initInv.Lines[0].SubscriptionID

	// Add calendar-monthly add-on mid-February.
	a.clock.advanceTo(feb1.Add(14 * 24 * time.Hour))
	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subID.String()+"/items", a.aliceToken, billing.AddSubscriptionItemParams{
		PriceID: addonPrice.ID,
	}, map[string]string{"Idempotency-Key": "cal-add-addon"})
	require.Equal(t, http.StatusOK, status, string(raw))
	var addResp billing.SubscriptionItemChange
	require.NoError(t, json.Unmarshal(raw, &addResp))
	require.NotNil(t, addResp.ItemID)
	addonItemID := *addResp.ItemID

	// Verify add-on's subscription_items.access_duration_hours_snapshot == 672 (Feb) and product_access is NOT indefinite (ends_at == Mar 1).
	var snapHours *int32
	require.NoError(t, a.world.pool.QueryRow(t.Context(),
		"SELECT access_duration_hours_snapshot FROM "+pgx.Identifier{a.world.schema, "subscription_items"}.Sanitize()+
			" WHERE merchant_id = $1 AND id = $2",
		a.alpha.MerchantID().UUID(), addonItemID.UUID()).Scan(&snapHours))
	require.NotNil(t, snapHours)
	require.Equal(t, int32(672), *snapHours, "calendar add-on must bind to Feb period hours (672h), never NULL/indefinite")

	var febEndsAt *time.Time
	require.NoError(t, a.world.pool.QueryRow(t.Context(),
		"SELECT ends_at FROM "+pgx.Identifier{a.world.schema, "product_access"}.Sanitize()+
			" WHERE merchant_id = $1 AND customer_id = $2 AND product_id = $3 AND source_type = 'subscription' AND revoked_at IS NULL ORDER BY starts_at DESC LIMIT 1",
		a.alpha.MerchantID().UUID(), aliceID.UUID(), addonProd.ID.UUID()).Scan(&febEndsAt))
	require.NotNil(t, febEndsAt, "calendar add-on access must NEVER be indefinite")
	sameInstant(t, mar1, *febEndsAt)

	// Renew into 31-day March (744h): verify access_duration_hours_snapshot syncs 672 -> 744 without spurious item_updated change row,
	// and March product_access runs to Apr 1 (full 744h, not 672h).
	fleet := quietFleet(t, a.world)
	a.clock.advanceTo(mar1.Add(time.Minute))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	eventually(t, func() bool {
		cur, err := a.alpha.Subscriptions().Get(t.Context(), subID)
		return err == nil && cur.CurrentPeriodStartsAt != nil && cur.CurrentPeriodStartsAt.Equal(mar1)
	}, 20*time.Second, 25*time.Millisecond, "March calendar renewal must settle")

	require.NoError(t, a.world.pool.QueryRow(t.Context(),
		"SELECT access_duration_hours_snapshot FROM "+pgx.Identifier{a.world.schema, "subscription_items"}.Sanitize()+
			" WHERE merchant_id = $1 AND id = $2",
		a.alpha.MerchantID().UUID(), addonItemID.UUID()).Scan(&snapHours))
	require.NotNil(t, snapHours)
	require.Equal(t, int32(744), *snapHours, "March renewal must update calendar add-on snapshot from 672h to 744h")

	var updatedChanges int
	require.NoError(t, a.world.pool.QueryRow(t.Context(),
		"SELECT count(*) FROM "+pgx.Identifier{a.world.schema, "subscription_changes"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND subscription_item_id = $3 AND kind = 'item_updated'",
		a.alpha.MerchantID().UUID(), subID.UUID(), addonItemID.UUID()).Scan(&updatedChanges))
	require.Equal(t, 0, updatedChanges, "calendar period-length sync must not log spurious item_updated change")

	var marEndsAt *time.Time
	require.NoError(t, a.world.pool.QueryRow(t.Context(),
		"SELECT ends_at FROM "+pgx.Identifier{a.world.schema, "product_access"}.Sanitize()+
			" WHERE merchant_id = $1 AND customer_id = $2 AND product_id = $3 AND source_type = 'subscription' AND revoked_at IS NULL ORDER BY starts_at DESC LIMIT 1",
		a.alpha.MerchantID().UUID(), aliceID.UUID(), addonProd.ID.UUID()).Scan(&marEndsAt))
	require.NotNil(t, marEndsAt)
	sameInstant(t, apr1, *marEndsAt)

	// Schedule period_end removal of add-on during March, then renew into April -> add-on access must expire cleanly!
	_, err = a.alpha.Subscriptions().DeleteItem(t.Context(), subID, addonItemID, billing.RemoveSubscriptionItemParams{
		Effective: "period_end",
		Reason:    "drop cal addon at Apr 1",
	}, openrails.WithIdempotencyKey("cal-rem-addon"))
	require.NoError(t, err)

	a.clock.advanceTo(apr1.Add(time.Minute))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	eventually(t, func() bool {
		cur, err := a.alpha.Subscriptions().Get(t.Context(), subID)
		return err == nil && cur.CurrentPeriodStartsAt != nil && cur.CurrentPeriodStartsAt.Equal(apr1)
	}, 20*time.Second, 25*time.Millisecond, "April renewal after add-on removal must settle")

	ent, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
		CustomerID:   aliceID,
		Entitlements: []string{"cal:base", "cal:addon"},
	})
	require.NoError(t, err)
	require.True(t, ent.Entitlements["cal:base"])
	require.False(t, ent.Entitlements["cal:addon"], "removed calendar add-on must expire cleanly at Apr 1 (not indefinite)")
}

func testProductScopedRecurringDiscountMultiItemRenewal(t *testing.T) {
	a, provider := newPaymentWorld(t)
	aliceID, err := billing.ParseCustomerID(a.alice.ID)
	require.NoError(t, err)

	baseProd, basePrice := createItemCatalogProductPrice(t, a.alpha, "disc-base", "Base 50", "USD", 50_000_000, ptr(48), nil, nil, nil, 0, []string{"disc:base"}, nil)
	_, addonPrice := createItemCatalogProductPrice(t, a.alpha, "disc-addon", "Addon 20", "USD", 20_000_000, ptr(48), nil, nil, nil, 0, []string{"disc:addon"}, nil)

	// 20% forever discount scoped ONLY to baseProd (must NOT discount addonProd).
	disc, err := a.alpha.Discounts().Create(t.Context(), billing.CreateDiscountParams{
		Name:                "Base Only 20%",
		Kind:                billing.DiscountKindPercent,
		PercentBps:          ptr(2000),
		Duration:            billing.DiscountDurationForever,
		AppliesToProductIDs: []billing.ProductID{baseProd.ID},
	})
	require.NoError(t, err)
	_, err = a.alpha.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{
		DiscountID: disc.ID,
		Code:       "BASEONLY20",
	})
	require.NoError(t, err)

	token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
		Lines:         []billing.LineParams{{PriceID: basePrice.ID}},
		DiscountCode:  "BASEONLY20",
		ExpectedTotal: ptr(decUSD(40_000_000)), // $50 - 20% = $40
		Reusable:      ptr(true),
		Payment:       &billing.PaymentParams{Token: token},
	}, map[string]string{"Idempotency-Key": "disc-scoped-init"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	initInv := paidCheckoutInvoiceOf(t, a.alpha, raw)
	subID := *initInv.Lines[0].SubscriptionID

	_, err = a.alpha.Subscriptions().CreateItem(t.Context(), subID, billing.AddSubscriptionItemParams{
		PriceID:           addonPrice.ID,
		ProrationBehavior: "none",
		Reason:            "attach non-discounted add-on",
	}, openrails.WithIdempotencyKey("disc-scoped-addon"))
	require.NoError(t, err)

	sub, err := a.alpha.Subscriptions().Get(t.Context(), subID)
	require.NoError(t, err)
	due := *sub.CurrentPeriodEndsAt
	fleet := quietFleet(t, a.world)
	a.clock.advanceTo(due.Add(time.Minute))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	eventually(t, func() bool {
		cur, err := a.alpha.Subscriptions().Get(t.Context(), subID)
		return err == nil && cur.CurrentPeriodStartsAt != nil && cur.CurrentPeriodStartsAt.Equal(due)
	}, 20*time.Second, 25*time.Millisecond, "product-scoped discounted renewal must settle")

	// Renewal must charge $40 (Base $50 - $10) + $20 (Add-on undiscounted) = $60 total (NOT $56!).
	effects := provider.effects(t)
	require.Len(t, effects, 2)
	require.EqualValues(t, 6000, effects[1].Amount, "only base product should receive the 20% discount ($50-$10+$20=$60)")

	invPage, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: aliceID})
	require.NoError(t, err)
	var renInv *billing.Invoice
	for i := range invPage.Items {
		if invPage.Items[i].ID != initInv.ID && invPage.Items[i].Origin == "subscription" {
			renInv = &invPage.Items[i]
			break
		}
	}
	require.NotNil(t, renInv)
	require.Equal(t, decUSD(70_000_000), renInv.Subtotal)
	require.Equal(t, decUSD(10_000_000), renInv.DiscountAmount)
	require.Equal(t, decUSD(60_000_000), renInv.Total)
}

func testPrimaryItemPriceChangePreviewChargeParity(t *testing.T) {
	a, provider := newPaymentWorld(t)

	tierGroup := ptr("core-tiers")
	_, starterPrice := createItemCatalogProductPrice(t, a.alpha, "tier-starter", "Starter", "USD", 20_000_000, ptr(48), nil, nil, tierGroup, 1, []string{"tier:starter"}, nil)
	_, proPrice := createItemCatalogProductPrice(t, a.alpha, "tier-pro", "Pro", "USD", 50_000_000, ptr(48), nil, nil, tierGroup, 2, []string{"tier:pro"}, nil)
	_, addonPrice := createItemCatalogProductPrice(t, a.alpha, "tier-addon", "Addon", "USD", 10_000_000, ptr(48), nil, nil, nil, 0, []string{"tier:addon"}, nil)

	token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
		Lines:         []billing.LineParams{{PriceID: starterPrice.ID}},
		ExpectedTotal: ptr(decUSD(20_000_000)),
		Reusable:      ptr(true),
		Payment:       &billing.PaymentParams{Token: token},
	}, map[string]string{"Idempotency-Key": "prim-init"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	initInv := paidCheckoutInvoiceOf(t, a.alpha, raw)
	subID := *initInv.Lines[0].SubscriptionID

	_, err := a.alpha.Subscriptions().CreateItem(t.Context(), subID, billing.AddSubscriptionItemParams{
		PriceID:           addonPrice.ID,
		ProrationBehavior: "none",
		Reason:            "attach $10 add-on",
	}, openrails.WithIdempotencyKey("prim-add-addon"))
	require.NoError(t, err)

	sub, err := a.alpha.Subscriptions().Get(t.Context(), subID)
	require.NoError(t, err)
	primaryItemID := sub.Items[0].ID

	// Advance to 50% midpoint.
	a.clock.advanceTo(sub.CurrentPeriodStartsAt.Add(24 * time.Hour))

	// 1. Both Preview and Update MUST refuse effective="period_end" on a primary upgrade (never silently trigger immediate charge!).
	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subID.String()+"/items/preview", a.aliceToken, billing.PreviewSubscriptionItemChangeParams{
		Action:    "update",
		ItemID:    &primaryItemID,
		PriceID:   &proPrice.ID,
		Effective: "period_end",
	}, nil)
	assertAPIErrorCode(t, status, raw, http.StatusBadRequest, billing.CodeInvalidParam)

	status, raw = a.request(t, http.MethodPatch, "/v1/me/subscriptions/"+subID.String()+"/items/"+primaryItemID.String(), a.aliceToken, billing.UpdateSubscriptionItemParams{
		PriceID:   &proPrice.ID,
		Effective: "period_end",
	}, map[string]string{"Idempotency-Key": "prim-refuse-pend"})
	assertAPIErrorCode(t, status, raw, http.StatusBadRequest, billing.CodeInvalidParam)
	require.Len(t, provider.effects(t), 1, "refused primary effective=period_end must not charge")

	// 2. Preview of primary upgrade matches Update EXACTLY and includes the $10 add-on in NextChargeAmount ($50 + $10 = $60).
	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subID.String()+"/items/preview", a.aliceToken, billing.PreviewSubscriptionItemChangeParams{
		Action:  "update",
		ItemID:  &primaryItemID,
		PriceID: &proPrice.ID,
	}, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var prev billing.SubscriptionItemChangePreview
	require.NoError(t, json.Unmarshal(raw, &prev))
	require.Equal(t, "now", prev.Effective)
	require.Equal(t, decUSD(40_000_000), prev.AmountDueNow, "$50 Pro minus $10 unused Starter credit = $40 due now")
	require.Equal(t, decUSD(60_000_000), prev.NextChargeAmount, "NextChargeAmount must include $50 Pro + $10 Add-on = $60")

	status, raw = a.request(t, http.MethodPatch, "/v1/me/subscriptions/"+subID.String()+"/items/"+primaryItemID.String(), a.aliceToken, billing.UpdateSubscriptionItemParams{
		PriceID: &proPrice.ID,
	}, map[string]string{"Idempotency-Key": "prim-upgrade-pro"})
	require.Equal(t, http.StatusOK, status, string(raw))
	var upd billing.SubscriptionItemChange
	require.NoError(t, json.Unmarshal(raw, &upd))
	require.Equal(t, "succeeded", upd.Status)
	require.Equal(t, prev.Effective, upd.Effective)
	require.Equal(t, prev.AmountDueNow, upd.AmountDueNow, "Update AmountDueNow must match Preview exactly")
	require.Equal(t, prev.NextChargeAmount, upd.NextChargeAmount, "Update NextChargeAmount must include live add-ons ($60)")
}

func testNonPrimarySeatedToNonSeatedAndCrossProduct(t *testing.T) {
	a, provider, sub := purchasedMembership(t, 48) // $10/48h base

	// Create add-on product with TWO prices: seated ($10/seat/48h) and flat non-seated ($15/48h).
	addonProd, seatedPrice := createItemCatalogProductPrice(t, a.alpha, "flex-addon", "Flex Addon", "USD", 10_000_000, ptr(48), nil, &catalog.Quantity{Min: 1, Max: 5}, nil, 0, []string{"flex:addon"}, nil)
	flatPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: addonProd.ID,
		Key:       "flex-addon-flat",
		Currency:  "USD",
		Kind:      "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{
			UnitAmount:           decUSD(15_000_000),
			BillingIntervalHours: ptr(48),
			AccessDurationHours:  ptr(48),
		},
	})
	require.NoError(t, err)
	_, otherProdPrice := createItemCatalogProductPrice(t, a.alpha, "other-addon", "Other Addon", "USD", 15_000_000, ptr(48), nil, nil, nil, 0, []string{"other:addon"}, nil)

	// Attach seated add-on (2 seats = $20/48h).
	added, err := a.alpha.Subscriptions().CreateItem(t.Context(), sub.ID, billing.AddSubscriptionItemParams{
		PriceID:           seatedPrice.ID,
		Quantity:          ptr(2),
		ProrationBehavior: "none",
		Reason:            "attach 2 seats",
	}, openrails.WithIdempotencyKey("flex-add"))
	require.NoError(t, err)
	addonItemID := *added.ItemID

	// 1. Cross-product non-primary update MUST be explicitly refused in BOTH preview and update.
	_, err = a.alpha.Subscriptions().PreviewItemChange(t.Context(), sub.ID, billing.PreviewSubscriptionItemChangeParams{
		Action:  "update",
		ItemID:  &addonItemID,
		PriceID: &otherProdPrice.ID,
	})
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeResourceConflict)

	_, err = a.alpha.Subscriptions().UpdateItem(t.Context(), sub.ID, addonItemID, billing.UpdateSubscriptionItemParams{
		PriceID: &otherProdPrice.ID,
		Reason:  "attempt cross-product",
	}, openrails.WithIdempotencyKey("flex-cross-prod"))
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeResourceConflict)

	// 2. Same-product seated -> non-seated update with Quantity == nil MUST succeed cleanly (no quantity_not_allowed!).
	prev, err := a.alpha.Subscriptions().PreviewItemChange(t.Context(), sub.ID, billing.PreviewSubscriptionItemChangeParams{
		Action:  "update",
		ItemID:  &addonItemID,
		PriceID: &flatPrice.ID,
	})
	require.NoError(t, err)
	require.Equal(t, "period_end", prev.Effective)
	require.Nil(t, prev.Quantity)
	require.Equal(t, decUSD(25_000_000), prev.NextChargeAmount, "$10 base + $15 flat add-on = $25")

	upd, err := a.alpha.Subscriptions().UpdateItem(t.Context(), sub.ID, addonItemID, billing.UpdateSubscriptionItemParams{
		PriceID: &flatPrice.ID,
		Reason:  "switch to flat add-on",
	}, openrails.WithIdempotencyKey("flex-to-flat"))
	require.NoError(t, err)
	require.Equal(t, "period_end", upd.Effective)
	require.Equal(t, decUSD(25_000_000), upd.NextChargeAmount)

	// Advance to renewal and verify it settles at $25 with Quantity == nil on the flat add-on item!
	due := *sub.CurrentPeriodEndsAt
	fleet := quietFleet(t, a.world)
	a.clock.advanceTo(due.Add(time.Minute))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	eventually(t, func() bool {
		cur, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		return err == nil && cur.CurrentPeriodStartsAt != nil && cur.CurrentPeriodStartsAt.Equal(due)
	}, 20*time.Second, 25*time.Millisecond, "renewal switching seated->flat add-on must settle")

	itemsAfter := collectSubItems(t, a.alpha, sub.ID)
	require.Len(t, itemsAfter, 2)
	require.Nil(t, itemsAfter[1].Quantity)
	require.Equal(t, flatPrice.ID, *itemsAfter[1].PriceID)
	effects := provider.effects(t)
	require.EqualValues(t, 2500, effects[len(effects)-1].Amount)
}
