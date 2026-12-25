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
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/incidents"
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
	t.Run("provider-stripe-converge-multi-item-add-drop-unmapped-and-duplicate", testProviderStripeConvergeMultiItem)
	t.Run("provider-stripe-observed-multi-line-renewal-invoice", testProviderStripeObservedMultiLineInvoice)
	t.Run("provider-stripe-outbound-items-crud-preview-and-readonly-staging", testProviderStripeOutboundItemsCRUDAndReadOnly)
	t.Run("OR-J18-S205/primary-cadence-change-refused-with-live-addon", testPrimaryCadenceChangeRefusedWithLiveAddon)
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
	// Owner decision (2026-12-06): built-in manual tax rates were retired;
	// preserve the exact 10% US-NY exclusive sales-tax renewal/forecast
	// invariant via the external TaxCalculator stub.
	taxCalc := &mockExternalTaxCalculator{ratePPM: 100_000}
	a, provider := newPaymentWorld(t, func(w *world) {
		w.cfg.Merchants[0].Tax = &billing.TaxSettings{
			Mode:           billing.TaxModeExternal,
			RequireAddress: true,
		}
		w.deps.TaxCalculator = taxCalc
	})
	aliceID, err := billing.ParseCustomerID(a.alice.ID)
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

	grants, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{
		CustomerIDs: []billing.CustomerID{aliceID},
		ProductIDs:  []billing.ProductID{addonBProd.ID},
	})
	require.NoError(t, err)
	var latest *billing.EntitlementGrant
	for i := range grants.Items {
		g := &grants.Items[i]
		if g.SourceType != billing.EntitlementGrantSourceSubscription || g.RevokedAt != nil || g.EndsAt == nil {
			continue
		}
		if latest == nil || g.EndsAt.After(*latest.EndsAt) {
			latest = g
		}
	}
	require.NotNil(t, latest)
	require.NotNil(t, latest.Quantity)
	require.Equal(t, 3, *latest.Quantity)
	curSub, err := a.alpha.Subscriptions().Get(t.Context(), subID)
	require.NoError(t, err)
	sameInstant(t, *curSub.CurrentPeriodEndsAt, *latest.EndsAt)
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

	// Verify derived access resized to 4 seats for Seated Add-on B (subscription window).
	grants, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{
		CustomerIDs: []billing.CustomerID{aliceID},
		ProductIDs:  []billing.ProductID{addonBProd.ID},
	})
	require.NoError(t, err)
	var latestSeat *billing.EntitlementGrant
	for i := range grants.Items {
		g := &grants.Items[i]
		if g.SourceType != billing.EntitlementGrantSourceSubscription || g.RevokedAt != nil {
			continue
		}
		if latestSeat == nil || g.StartsAt.After(latestSeat.StartsAt) {
			latestSeat = g
		}
	}
	require.NotNil(t, latestSeat)
	require.NotNil(t, latestSeat.Quantity)
	require.Equal(t, 4, *latestSeat.Quantity)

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

	// Verify MRR projection recorded item_added, seat_change, and item_removed item-level entries with zero cancel/logo churn.
	var itemAddedCount, itemRemovedCount, seatChangeCount, cancelCount int
	require.NoError(t, a.world.pool.QueryRow(t.Context(),
		"SELECT count(*) FILTER (WHERE cause = 'item_added' AND subscription_item_id IS NOT NULL), "+
			"count(*) FILTER (WHERE cause = 'item_removed' AND subscription_item_id IS NOT NULL), "+
			"count(*) FILTER (WHERE cause = 'seat_change' AND subscription_item_id IS NOT NULL) "+
			"FROM "+pgx.Identifier{a.world.schema, "mrr_movement_lines"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2",
		a.alpha.MerchantID().UUID(), subID.UUID()).Scan(&itemAddedCount, &itemRemovedCount, &seatChangeCount))
	require.NoError(t, a.world.pool.QueryRow(t.Context(),
		"SELECT count(*) FROM "+pgx.Identifier{a.world.schema, "subscription_changes"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'status' AND cancel_action IS NOT NULL",
		a.alpha.MerchantID().UUID(), subID.UUID()).Scan(&cancelCount))
	require.GreaterOrEqual(t, itemAddedCount, 3, "expected item_added MRR lines")
	require.GreaterOrEqual(t, itemRemovedCount, 2, "expected item_removed MRR lines (C immediate + A at renewal)")
	require.GreaterOrEqual(t, seatChangeCount, 2, "expected seat_change MRR lines (B 2->4 and 4->2)")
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

	// Verify unified cancel wrote one subscription-scoped cancel change row (subscription_item_id IS NULL) and churned combined MRR to 0.
	var cancelRowCount int
	require.NoError(t, a.world.pool.QueryRow(t.Context(),
		"SELECT count(*) FROM "+pgx.Identifier{a.world.schema, "subscription_changes"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'status' AND cancel_action = 'decided' AND subscription_item_id IS NULL",
		a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&cancelRowCount))
	require.GreaterOrEqual(t, cancelRowCount, 1)
	require.EqualValues(t, int64(0), mrrThrough(t, a, "mrr", a.clock.Now().Add(time.Minute)), "combined MRR must be 0 after immediate unified cancel")
}

func testMultiItemHardRefusalsAndIsolation(t *testing.T) {
	// 1. CCBill subscription -> 409 subscription_multi_item_unsupported_on_rail.
	t.Run("ccbill-refused", func(t *testing.T) {
		c := newCCBillRebill(t)
		_, addonPrice := createItemCatalogProductPrice(t, c.a.alpha, "ccbill-addon", "Addon", "USD", 5_000_000, ptr(24), nil, nil, nil, 0, []string{"ccbill:addon"}, nil)
		_, err := c.a.alpha.Subscriptions().CreateItem(t.Context(), c.sub, billing.AddSubscriptionItemParams{
			PriceID:           addonPrice.ID,
			ProrationBehavior: "none",
		}, openrails.WithIdempotencyKey("ccbill-refuse"))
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

	// 3. Solana subscription -> 409 subscription_multi_item_unsupported_on_rail.
	t.Run("solana-refused", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, solSub := s.subscribe(t)
		_, addonPrice := createItemCatalogProductPrice(t, s.alpha, "sol-addon", "Addon", "USD", 5_000_000, ptr(24), nil, nil, nil, 0, []string{"sol:addon"}, nil)
		_, err := s.alpha.Subscriptions().CreateItem(t.Context(), solSub.ID, billing.AddSubscriptionItemParams{
			PriceID:           addonPrice.ID,
			ProrationBehavior: "none",
		}, openrails.WithIdempotencyKey("sol-refuse"))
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

	febGrants, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{
		CustomerIDs: []billing.CustomerID{aliceID},
		ProductIDs:  []billing.ProductID{addonProd.ID},
	})
	require.NoError(t, err)
	var febLatest *billing.EntitlementGrant
	for i := range febGrants.Items {
		g := &febGrants.Items[i]
		if g.SourceType != billing.EntitlementGrantSourceSubscription || g.RevokedAt != nil {
			continue
		}
		if febLatest == nil || g.StartsAt.After(febLatest.StartsAt) {
			febLatest = g
		}
	}
	require.NotNil(t, febLatest)
	require.NotNil(t, febLatest.EndsAt, "calendar add-on access must NEVER be indefinite")
	sameInstant(t, mar1, *febLatest.EndsAt)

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

	marGrants, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{
		CustomerIDs: []billing.CustomerID{aliceID},
		ProductIDs:  []billing.ProductID{addonProd.ID},
	})
	require.NoError(t, err)
	var marLatest *billing.EntitlementGrant
	for i := range marGrants.Items {
		g := &marGrants.Items[i]
		if g.SourceType != billing.EntitlementGrantSourceSubscription || g.RevokedAt != nil {
			continue
		}
		if marLatest == nil || g.StartsAt.After(marLatest.StartsAt) {
			marLatest = g
		}
	}
	require.NotNil(t, marLatest)
	require.NotNil(t, marLatest.EndsAt)
	sameInstant(t, apr1, *marLatest.EndsAt)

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

func testProviderStripeConvergeMultiItem(t *testing.T) {
	tw := newTrailWorld(t, "stripe")
	aliceID := customerOf(tw.alice)

	// Configure 3 mapped Stripe prices: Base ($50/mo), Add-on A ($20/mo), Seated Add-on B ($10/seat/mo),
	// plus an unmapped price and two same-tier-group prices for duplicate-tier testing.
	for _, p := range []stripemock.Price{
		{ID: "price_ps_base", Product: "prod_ps_base", Amount: 5000, Interval: "month"},
		{ID: "price_ps_addon_a", Product: "prod_ps_addon_a", Amount: 2000, Interval: "month"},
		{ID: "price_ps_addon_b", Product: "prod_ps_addon_b", Amount: 1000, Interval: "month"},
		{ID: "price_ps_unmapped", Product: "prod_ps_unmapped", Amount: 1500, Interval: "month"},
		{ID: "price_ps_tier_a", Product: "prod_ps_tier_a", Amount: 1000, Interval: "month"},
		{ID: "price_ps_tier_b", Product: "prod_ps_tier_b", Amount: 2000, Interval: "month"},
	} {
		tw.stripe.AddProduct(p.Product, p.Product)
		tw.stripe.AddPrice(p)
	}
	createPSProd := func(key, ent string) billing.ProductID {
		p, err := invoke[*billing.Product](t.Context(), tw.alphaRemote, "CreateProduct", billing.CreateProductParams{
			Key: key, DisplayName: key, Entitlements: []string{ent},
		})
		require.NoError(t, err)
		return p.ID
	}
	baseProd := createPSProd("ps-base", "ps:base")
	basePrice := tw.mapStripe(t, baseProd, "stripe-ps-base", "price_ps_base")
	addonAProd := createPSProd("ps-addon-a", "ps:addon_a")
	addonAPrice := tw.mapStripe(t, addonAProd, "stripe-ps-addon-a", "price_ps_addon_a")
	addonBProd := createPSProd("ps-addon-b", "ps:addon_b")
	addonBPrice := tw.mapStripe(t, addonBProd, "stripe-ps-addon-b", "price_ps_addon_b")

	// 1. Converge a 3-item provider-billed Stripe subscription (base $50 + addon A $20 + seated addon B 3×$10 = $100).
	start := tw.clock.Now().Add(-24 * time.Hour).Truncate(time.Second)
	end := start.AddDate(0, 1, 0)
	cusAlice := tw.stripe.AddCustomer(tw.alice.Email, "Alice", nil)
	remoteSub := tw.stripe.AddSubscription(cusAlice, "pm_alice", "price_ps_base", 5000, start, end)
	siAddonA := tw.stripe.AddSubscriptionItemWithQuantity(remoteSub, "price_ps_addon_a", 2000, 1)
	siAddonB := tw.stripe.AddSubscriptionItemWithQuantity(remoteSub, "price_ps_addon_b", 1000, 3)
	tw.stripe.RecutInitialInvoice(remoteSub, true)
	tw.stripe.TagSubscription(remoteSub, "user_id", tw.alice.ID, start)

	tw.invoicePaid(t, remoteSub)
	completedOnce(t, tw.fleet, kindConverge)

	held := tw.subscriptions(t, aliceID)
	require.Len(t, held, 1)
	sub := held[0]
	require.Equal(t, billing.SubscriptionActive, sub.Status)
	require.Equal(t, basePrice.ID, *sub.PriceID)

	items := collectSubItems(t, tw.alpha, sub.ID)
	require.Len(t, items, 3, "all 3 Stripe items must converge onto billing.subscription_items")
	require.True(t, items[0].IsPrimary)
	require.NotNil(t, items[0].RailItemID)
	require.Equal(t, basePrice.ID, *items[0].PriceID)

	byRailID := map[string]billing.SubscriptionItem{}
	for _, it := range items {
		require.NotNil(t, it.RailItemID, "every synced Stripe item must carry rail_item_id")
		byRailID[*it.RailItemID] = it
	}
	require.Contains(t, byRailID, siAddonA)
	require.Equal(t, addonAPrice.ID, *byRailID[siAddonA].PriceID)
	require.Contains(t, byRailID, siAddonB)
	require.Equal(t, addonBPrice.ID, *byRailID[siAddonB].PriceID)
	require.NotNil(t, byRailID[siAddonB].Quantity)
	require.Equal(t, 3, *byRailID[siAddonB].Quantity)

	// Verify product_access granted for ALL 3 products with exact seat quantity (3) on Add-on B.
	ent, err := tw.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
		CustomerID:   aliceID,
		Entitlements: []string{"ps:base", "ps:addon_a", "ps:addon_b"},
	})
	require.NoError(t, err)
	require.True(t, ent.Entitlements["ps:base"])
	require.True(t, ent.Entitlements["ps:addon_a"])
	require.True(t, ent.Entitlements["ps:addon_b"])
	require.NotNil(t, ent.Quantities["ps:addon_b"])
	require.Equal(t, 3, *ent.Quantities["ps:addon_b"])

	// Verify combined MRR ($100) and per-product MRR ($50, $20, $30).
	mrrRange := &billing.MetricsRange{
		From: tw.clock.Now().Add(-time.Hour).Format(time.RFC3339),
		To:   tw.clock.Now().Add(time.Hour).Format(time.RFC3339),
	}
	mrrRows := metricTable(t, tw.alpha, billing.QueryMetricsParams{
		Measures: []string{"mrr"},
		Range:    mrrRange,
		Filters:  map[string][]string{"currency": {"USD"}},
	})
	require.NotEmpty(t, mrrRows)
	require.EqualValues(t, int64(100_000_000), mrrRows[0]["mrr"].(metricMoney).native)
	mrrByProd := metricTable(t, tw.alpha, billing.QueryMetricsParams{
		Measures: []string{"mrr"},
		By:       []string{"product_id"},
		Range:    mrrRange,
		Filters:  map[string][]string{"currency": {"USD"}},
	})
	prodMRR := map[string]int64{}
	for _, row := range mrrByProd {
		prodMRR[fmt.Sprint(row["product_id"])] = row["mrr"].(metricMoney).native
	}
	require.EqualValues(t, int64(50_000_000), prodMRR[baseProd.String()])
	require.EqualValues(t, int64(20_000_000), prodMRR[addonAProd.String()])
	require.EqualValues(t, int64(30_000_000), prodMRR[addonBProd.String()])

	// 2. Drop siAddonA on Stripe and re-converge -> soft-removed, access revoked, contraction MRR ($100 -> $80, logo_delta = 0).
	tw.clock.Advance(15 * time.Minute)
	tw.stripe.RemoveSubscriptionItem(remoteSub, siAddonA)
	tw.send(t, "customer.subscription.updated", tw.stripe.Subscription(remoteSub))
	settle(t, tw.fleet, kindConverge)

	itemsAfterDrop := collectSubItems(t, tw.alpha, sub.ID)
	require.Len(t, itemsAfterDrop, 2, "dropped Stripe item must be soft-removed")
	for _, it := range itemsAfterDrop {
		require.NotEqual(t, siAddonA, deref(it.RailItemID))
	}
	var removedAt *time.Time
	require.NoError(t, tw.pool.QueryRow(t.Context(),
		"SELECT removed_at FROM "+pgx.Identifier{tw.schema, "subscription_items"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND rail_item_id = $3",
		tw.alpha.MerchantID().UUID(), sub.ID.UUID(), siAddonA).Scan(&removedAt))
	require.NotNil(t, removedAt, "dropped item must have removed_at populated")

	entAfterDrop, err := tw.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
		CustomerID:   aliceID,
		Entitlements: []string{"ps:base", "ps:addon_a", "ps:addon_b"},
	})
	require.NoError(t, err)
	require.True(t, entAfterDrop.Entitlements["ps:base"])
	require.False(t, entAfterDrop.Entitlements["ps:addon_a"], "dropped add-on entitlement must be revoked")
	require.True(t, entAfterDrop.Entitlements["ps:addon_b"])

	mrrAfterDrop := metricTable(t, tw.alpha, billing.QueryMetricsParams{
		Measures: []string{"mrr"},
		Range: &billing.MetricsRange{
			From: tw.clock.Now().Add(-time.Hour).Format(time.RFC3339),
			To:   tw.clock.Now().Add(time.Hour).Format(time.RFC3339),
		},
		Filters: map[string][]string{"currency": {"USD"}},
	})
	require.NotEmpty(t, mrrAfterDrop)
	require.EqualValues(t, int64(80_000_000), mrrAfterDrop[0]["mrr"].(metricMoney).native)

	// 3. Unmapped price on one item blocks cleanly in PriceUnmapped without dropping mapped items.
	cusBob := tw.stripe.AddCustomer(tw.bob.Email, "Bob", nil)
	unmappedSub := tw.stripe.AddSubscription(cusBob, "pm_bob", "price_ps_base", 5000, start, end)
	tw.stripe.AddSubscriptionItem(unmappedSub, "price_ps_unmapped", 1500)
	tw.stripe.RecutInitialInvoice(unmappedSub, true)
	tw.stripe.TagSubscription(unmappedSub, "user_id", tw.bob.ID, start)
	tw.invoicePaid(t, unmappedSub)
	settle(t, tw.fleet, kindConverge)

	require.Empty(t, tw.subscriptions(t, customerOf(tw.bob)), "subscription with unmapped add-on must not land partially")
	o := tw.orphan(t, unmappedSub)
	require.Equal(t, "price.unmapped", o.Kind)
	require.Equal(t, "price_ps_unmapped", o.Evidence["price"])

	// 4. Duplicate product on the SAME Stripe subscription quarantines cleanly without 23505 crash.
	dupSub := tw.stripe.AddSubscription(cusBob, "pm_bob", "price_ps_base", 5000, start, end)
	tw.stripe.AddSubscriptionItem(dupSub, "price_ps_base", 5000)
	tw.stripe.RecutInitialInvoice(dupSub, true)
	tw.stripe.TagSubscription(dupSub, "user_id", tw.bob.ID, start)
	tw.invoicePaid(t, dupSub)
	settle(t, tw.fleet, kindConverge)
	require.Empty(t, tw.subscriptions(t, customerOf(tw.bob)))
	unattr := tw.incidentsOf(t, incidents.OrphanUnattributed, "")
	require.Contains(t, unattr, "duplicate_item_product")

	// 5. Duplicate tier_group across 2 different products on the SAME Stripe subscription quarantines cleanly.
	tierAProd, err := invoke[*billing.Product](t.Context(), tw.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "ps-tier-a", DisplayName: "Tier A", TierGroup: ptr("ps-shared-group"), TierRank: 1, Entitlements: []string{"ps:tier_a"},
	})
	require.NoError(t, err)
	tw.mapStripe(t, tierAProd.ID, "stripe-ps-tier-a", "price_ps_tier_a")
	tierBProd, err := invoke[*billing.Product](t.Context(), tw.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "ps-tier-b", DisplayName: "Tier B", TierGroup: ptr("ps-shared-group"), TierRank: 2, Entitlements: []string{"ps:tier_b"},
	})
	require.NoError(t, err)
	tw.mapStripe(t, tierBProd.ID, "stripe-ps-tier-b", "price_ps_tier_b")

	dupTierSub := tw.stripe.AddSubscription(cusBob, "pm_bob", "price_ps_tier_a", 1000, start, end)
	tw.stripe.AddSubscriptionItem(dupTierSub, "price_ps_tier_b", 2000)
	tw.stripe.RecutInitialInvoice(dupTierSub, true)
	tw.stripe.TagSubscription(dupTierSub, "user_id", tw.bob.ID, start)
	tw.invoicePaid(t, dupTierSub)
	settle(t, tw.fleet, kindConverge)
	require.Empty(t, tw.subscriptions(t, customerOf(tw.bob)))
	unattr2 := tw.incidentsOf(t, incidents.OrphanUnattributed, "")
	require.Contains(t, unattr2, "duplicate_item_tier_group")

	// 6. Primary deletion/promotion regression: Stripe deletes si_1 (primary) leaving si_2 (add-on) active.
	// First converge with allowPrimaryMove=false (no paid invoice covering si_2): must NOT crash 23505 and must NOT delete/revoke si_2.
	// Then converge with allowPrimaryMove=true (paid renewal invoice covering si_2): promotes si_2 to primary without 23505, preserves si_2 access, revokes si_1 access.
	promoSub := tw.stripe.AddSubscription(cusBob, "pm_bob", "price_ps_base", 5000, start, end)
	tw.stripe.TagSubscription(promoSub, "user_id", tw.bob.ID, start)
	tw.invoicePaid(t, promoSub)
	settle(t, tw.fleet, kindConverge)
	bobSubs := tw.subscriptions(t, customerOf(tw.bob))
	require.Len(t, bobSubs, 1)
	bobSubID := bobSubs[0].ID
	bobItems0 := collectSubItems(t, tw.alpha, bobSubID)
	require.Len(t, bobItems0, 1)
	si1 := deref(bobItems0[0].RailItemID)
	require.NotEmpty(t, si1)

	tw.clock.Advance(15 * time.Minute)
	si2 := tw.stripe.AddSubscriptionItemWithQuantity(promoSub, "price_ps_addon_a", 2000, 1)
	tw.send(t, "customer.subscription.updated", tw.stripe.Subscription(promoSub))
	settle(t, tw.fleet, kindConverge)
	bobItems2 := collectSubItems(t, tw.alpha, bobSubID)
	require.Len(t, bobItems2, 2)

	// Delete si_1 on Stripe while latest_invoice only covers price_ps_base (allowPrimaryMove == false).
	tw.clock.Advance(15 * time.Minute)
	tw.stripe.RemoveSubscriptionItem(promoSub, si1)
	tw.send(t, "customer.subscription.updated", tw.stripe.Subscription(promoSub))
	settle(t, tw.fleet, kindConverge)

	bobItemsHeld := collectSubItems(t, tw.alpha, bobSubID)
	var foundSi2Held bool
	for _, it := range bobItemsHeld {
		if deref(it.RailItemID) == si2 {
			foundSi2Held = true
		}
	}
	require.True(t, foundSi2Held, "si_2 must NOT be soft-removed when primary move is held (allowPrimaryMove=false)")
	entHeld, err := tw.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
		CustomerID:   customerOf(tw.bob),
		Entitlements: []string{"ps:addon_a"},
	})
	require.NoError(t, err)
	require.True(t, entHeld.Entitlements["ps:addon_a"], "si_2 entitlement must stay active when primary move is held")

	// Now Stripe renews and pays for si_2 (allowPrimaryMove == true) -> si_2 promotes cleanly to primary, si_1 access revoked.
	tw.clock.advanceTo(end.Add(time.Hour))
	tw.stripe.RenewSubscription(promoSub, true)
	tw.invoicePaid(t, promoSub)
	settle(t, tw.fleet, kindConverge)

	bobItemsPromoted := collectSubItems(t, tw.alpha, bobSubID)
	require.Len(t, bobItemsPromoted, 1, "promoted si_2 must be the sole live primary item")
	require.True(t, bobItemsPromoted[0].IsPrimary)
	require.Equal(t, si2, deref(bobItemsPromoted[0].RailItemID))
	require.Equal(t, addonAPrice.ID, *bobItemsPromoted[0].PriceID)
	entPromoted, err := tw.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
		CustomerID:   customerOf(tw.bob),
		Entitlements: []string{"ps:base", "ps:addon_a"},
	})
	require.NoError(t, err)
	require.False(t, entPromoted.Entitlements["ps:base"], "deleted primary si_1 access must be revoked after promotion")
	require.True(t, entPromoted.Entitlements["ps:addon_a"], "promoted si_2 access must be preserved")
}

func testProviderStripeObservedMultiLineInvoice(t *testing.T) {
	tw := newTrailWorld(t, "stripe")
	aliceID := customerOf(tw.alice)

	for _, p := range []stripemock.Price{
		{ID: "price_obs_base", Product: "prod_obs_base", Amount: 5000, Interval: "month"},
		{ID: "price_obs_addon", Product: "prod_obs_addon", Amount: 2000, Interval: "month"},
	} {
		tw.stripe.AddProduct(p.Product, p.Product)
		tw.stripe.AddPrice(p)
	}
	createObsProd := func(key, ent string) billing.ProductID {
		p, err := invoke[*billing.Product](t.Context(), tw.alphaRemote, "CreateProduct", billing.CreateProductParams{
			Key: key, DisplayName: key, Entitlements: []string{ent},
		})
		require.NoError(t, err)
		return p.ID
	}
	baseProd := createObsProd("obs-base", "obs:base")
	tw.mapStripe(t, baseProd, "stripe-obs-base", "price_obs_base")
	addonProd := createObsProd("obs-addon", "obs:addon")
	tw.mapStripe(t, addonProd, "stripe-obs-addon", "price_obs_addon")

	start := tw.clock.Now().Add(-30 * 24 * time.Hour).Truncate(time.Second)
	end := start.AddDate(0, 1, 0)
	cus := tw.stripe.AddCustomer(tw.alice.Email, "Alice", nil)
	remoteSub := tw.stripe.AddSubscription(cus, "pm_alice", "price_obs_base", 5000, start, end)
	tw.stripe.AddSubscriptionItemWithQuantity(remoteSub, "price_obs_addon", 2000, 1)
	tw.stripe.RecutInitialInvoice(remoteSub, true)
	tw.stripe.TagSubscription(remoteSub, "user_id", tw.alice.ID, start)

	tw.invoicePaid(t, remoteSub)
	completedOnce(t, tw.fleet, kindConverge)

	held := tw.subscriptions(t, aliceID)
	require.Len(t, held, 1)
	sub := held[0]
	items := collectSubItems(t, tw.alpha, sub.ID)
	require.Len(t, items, 2)

	// Advance past first period and emit a 2-line Stripe renewal invoice ($50 + $20 = $70).
	tw.clock.advanceTo(end.Add(time.Hour))
	tw.stripe.RenewSubscription(remoteSub, true)
	tw.invoicePaid(t, remoteSub)
	settle(t, tw.fleet, kindConverge)

	// Verify 1 observed renewal invoice with 2 lines linked to their respective subscription_item_ids.
	invs, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), tw.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: aliceID})
	require.NoError(t, err)
	require.Len(t, invs.Items, 2, "expected initial invoice plus 1 multi-line renewal invoice")
	var renewalInv *billing.Invoice
	for i := range invs.Items {
		inv := &invs.Items[i]
		if inv.Origin == "subscription" && len(inv.Lines) == 2 && inv.Total == decUSD(70_000_000) {
			renewalInv = inv
			break
		}
	}
	require.NotNil(t, renewalInv, "expected observed multi-line renewal invoice")
	require.Equal(t, billing.InvoicePaid, renewalInv.Status)
	require.Equal(t, decUSD(70_000_000), renewalInv.Total)
	require.Len(t, renewalInv.Lines, 2)

	seenItems := map[billing.SubscriptionItemID]bool{}
	for _, line := range renewalInv.Lines {
		require.NotNil(t, line.SubscriptionID)
		require.Equal(t, sub.ID, *line.SubscriptionID)
		require.NotNil(t, line.SubscriptionItemID, "each observed Stripe invoice line must link to its subscription_item_id")
		seenItems[*line.SubscriptionItemID] = true
	}
	require.True(t, seenItems[items[0].ID])
	require.True(t, seenItems[items[1].ID])

	// Verify BOTH products have access extended into the renewed period.
	renewedSub, err := tw.alpha.Subscriptions().Get(t.Context(), sub.ID)
	require.NoError(t, err)
	require.NotNil(t, renewedSub.CurrentPeriodEndsAt)
	require.True(t, renewedSub.CurrentPeriodEndsAt.After(end))

	checkAt := end.Add(24 * time.Hour)
	ent, err := tw.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
		CustomerID:   aliceID,
		Entitlements: []string{"obs:base", "obs:addon"},
		At:           checkAt,
	})
	require.NoError(t, err)
	require.True(t, ent.Entitlements["obs:base"])
	require.True(t, ent.Entitlements["obs:addon"])

	// Emit a paid subscription_update proration invoice carrying a negative
	// credit line with quantity=5 (-$50) and a positive charge line (+$80, qty=8)
	// -> must land cleanly without violating invoice_lines_seats_check (23514).
	siAddon := deref(items[1].RailItemID)
	require.NotEmpty(t, siAddon)
	tw.stripe.AddPaidProrationAdjustmentInvoice(remoteSub, siAddon, "price_obs_addon", -5000, 5, siAddon, "price_obs_addon", 8000, 8)
	tw.invoicePaid(t, remoteSub)
	settle(t, tw.fleet, kindConverge)

	invsAfterAdj, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), tw.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: aliceID})
	require.NoError(t, err)
	var adjInv *billing.Invoice
	for i := range invsAfterAdj.Items {
		inv := &invsAfterAdj.Items[i]
		if inv.Origin == "subscription" && inv.Total == decUSD(30_000_000) && len(inv.Lines) == 2 {
			adjInv = inv
			break
		}
	}
	require.NotNil(t, adjInv, "paid proration invoice with negative quantity=5 credit line must land cleanly")
	require.Equal(t, billing.InvoicePaid, adjInv.Status)
}

func testProviderStripeOutboundItemsCRUDAndReadOnly(t *testing.T) {
	s := stripeSeatMembership(t)
	aliceID := s.sub.CustomerID

	// Add mapped Stripe add-on prices on the same "seats" PSP, plus unmapped/wrong-currency/wrong-cadence/credit prices for hard refusals.
	for _, p := range []stripemock.Price{
		{ID: "price_out_addon", Product: "prod_out_addon", Amount: 1000, Interval: "month"},
		{ID: "price_out_addon_v2", Product: "prod_out_addon", Amount: 1500, Interval: "month"},
		{ID: "price_out_addon_2", Product: "prod_out_addon_2", Amount: 800, Interval: "month"},
		{ID: "price_out_addon_3", Product: "prod_out_addon_3", Amount: 900, Interval: "month"},
		{ID: "price_out_eur", Product: "prod_out_eur", Amount: 1000, Currency: "eur", Interval: "month"},
		{ID: "price_out_year", Product: "prod_out_year", Amount: 10000, Interval: "year"},
		{ID: "price_out_credit", Product: "prod_out_credit", Amount: 1000, Interval: "month"},
	} {
		s.stripe.AddProduct(p.Product, p.Product)
		s.stripe.AddPrice(p)
	}
	mapPrice := func(prodKey, entKey, priceKey, stripePriceID string) (*billing.Product, *billing.Price) {
		prod, err := invoke[*billing.Product](t.Context(), s.alpha, "CreateProduct", billing.CreateProductParams{
			Key: prodKey, DisplayName: prodKey, Entitlements: []string{entKey},
		})
		require.NoError(t, err)
		pr, err := invoke[*billing.Price](t.Context(), s.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{
			ProductID: prod.ID, Key: priceKey, PSP: "seats", PriceID: stripePriceID,
		})
		require.NoError(t, err)
		return prod, pr
	}
	addonProd, addonPrice := mapPrice("out-addon", "out:addon", "stripe-out-addon", "price_out_addon")
	addonPriceV2, err := invoke[*billing.Price](t.Context(), s.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{
		ProductID: addonProd.ID, Key: "stripe-out-addon-v2", PSP: "seats", PriceID: "price_out_addon_v2",
	})
	require.NoError(t, err)
	_, addon2Price := mapPrice("out-addon-2", "out:addon2", "stripe-out-addon-2", "price_out_addon_2")
	_, addon3Price := mapPrice("out-addon-3", "out:addon3", "stripe-out-addon-3", "price_out_addon_3")
	_, eurPrice := mapPrice("out-eur", "out:eur", "stripe-out-eur", "price_out_eur")
	_, yearPrice := mapPrice("out-year", "out:year", "stripe-out-year", "price_out_year")

	// Unmapped local engine price (not mapped on "seats" PSP).
	_, unmappedPrice := createItemCatalogProductPrice(t, s.alpha, "out-unmapped", "Unmapped", "USD", 5_000_000, nil, ptr(1), nil, nil, 0, []string{"out:unmapped"}, nil)

	// Credit-granting product (recurring credit_grant products are engine-owned only and always refused as subscription items).
	creditProd, err := invoke[*billing.Product](t.Context(), s.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "out-credit", DisplayName: "Out Credit", CreditGrant: &catalog.CreditGrantSpec{Amount: ptr(decUSD(5_000_000)), Currency: "USD"},
	})
	require.NoError(t, err)
	creditPrice, err := invoke[*billing.Price](t.Context(), s.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID:       creditProd.ID,
		Key:             "out-credit-monthly",
		Currency:        "USD",
		Kind:            "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)},
	})
	require.NoError(t, err)

	// 1. Preview add (zero Stripe writes!).
	writesBefore := len(s.stripe.Submitted("/v1/subscription_items"))
	prev, err := s.alpha.Subscriptions().PreviewItemChange(t.Context(), s.sub.ID, billing.PreviewSubscriptionItemChangeParams{
		Action:            "add",
		PriceID:           &addonPrice.ID,
		Quantity:          ptr(2),
		ProrationBehavior: "none",
	})
	require.NoError(t, err)
	require.Equal(t, "now", prev.Effective)
	require.Equal(t, billing.RailStripe, prev.Rail)
	require.Equal(t, decUSD(0), prev.AmountDueNow)
	require.Len(t, s.stripe.Submitted("/v1/subscription_items"), writesBefore, "preview must send zero Stripe writes")

	// 2a. Staff CreateItem with immediate proration charge (amountDueNow > 0) -> 403 customer_action_required (zero Stripe writes).
	_, err = s.alpha.Subscriptions().CreateItem(t.Context(), s.sub.ID, billing.AddSubscriptionItemParams{
		PriceID:           addonPrice.ID,
		Quantity:          ptr(2),
		ProrationBehavior: "create_prorations",
		Reason:            "staff attempted prorated add",
	}, openrails.WithIdempotencyKey("ps-out-add-staff-charge"))
	assertStatusErrorCode(t, err, http.StatusForbidden, billing.CodeCustomerActionRequired)
	require.Len(t, s.stripe.Submitted("/v1/subscription_items"), writesBefore, "refused staff charge must send zero Stripe writes")

	// 2b. Armed staff CreateItem with proration_behavior=none -> calls POST /v1/subscription_items, converges si_… locally, grants access with 2 seats.
	created, err := s.alpha.Subscriptions().CreateItem(t.Context(), s.sub.ID, billing.AddSubscriptionItemParams{
		PriceID:           addonPrice.ID,
		Quantity:          ptr(2),
		ProrationBehavior: "none",
		Reason:            "add seated stripe add-on",
	}, openrails.WithIdempotencyKey("ps-out-add-1"))
	require.NoError(t, err)
	require.Equal(t, "succeeded", created.Status)
	require.NotNil(t, created.ItemID)
	require.NotNil(t, created.Item)
	require.NotNil(t, created.Item.RailItemID)
	siID := *created.Item.RailItemID
	require.NotEmpty(t, siID)
	require.NotNil(t, created.Item.Quantity)
	require.Equal(t, 2, *created.Item.Quantity)

	createCalls := s.stripe.Submitted("/v1/subscription_items")
	require.Len(t, createCalls, 1)
	require.Equal(t, http.MethodPost, createCalls[0].Method)
	require.NotEmpty(t, createCalls[0].IdempotencyKey)
	require.Equal(t, "price_out_addon", createCalls[0].Form.Get("price"))
	require.Equal(t, "2", createCalls[0].Form.Get("quantity"))

	ent, err := s.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
		CustomerID:   aliceID,
		Entitlements: []string{"member:gold", "out:addon"},
	})
	require.NoError(t, err)
	require.True(t, ent.Entitlements["member:gold"])
	require.True(t, ent.Entitlements["out:addon"])
	require.NotNil(t, ent.Quantities["out:addon"])
	require.Equal(t, 2, *ent.Quantities["out:addon"])

	// 3a. Staff UpdateItem with immediate proration charge -> 403 customer_action_required (zero Stripe writes).
	s.clock.Advance(time.Minute)
	_, err = s.alpha.Subscriptions().UpdateItem(t.Context(), s.sub.ID, *created.ItemID, billing.UpdateSubscriptionItemParams{
		PriceID:           &addonPriceV2.ID,
		Quantity:          ptr(4),
		ProrationBehavior: "create_prorations",
		Reason:            "staff attempted prorated upgrade",
	}, openrails.WithIdempotencyKey("ps-out-upd-staff-charge"))
	assertStatusErrorCode(t, err, http.StatusForbidden, billing.CodeCustomerActionRequired)
	require.Empty(t, s.stripe.Submitted("/v1/subscription_items/"+siID), "refused staff update must send zero Stripe writes")

	// 3b. Armed staff UpdateItem with proration_behavior=none (seats 2 -> 3) -> calls POST /v1/subscription_items/{si_id}.
	updatedStaff, err := s.alpha.Subscriptions().UpdateItem(t.Context(), s.sub.ID, *created.ItemID, billing.UpdateSubscriptionItemParams{
		PriceID:           &addonPriceV2.ID,
		Quantity:          ptr(3),
		ProrationBehavior: "none",
		Reason:            "staff upgrade seats to 3 without immediate charge",
	}, openrails.WithIdempotencyKey("ps-out-upd-1"))
	require.NoError(t, err)
	require.Equal(t, "succeeded", updatedStaff.Status)
	require.NotNil(t, updatedStaff.Item)
	require.Equal(t, addonPriceV2.ID, *updatedStaff.Item.PriceID)
	require.NotNil(t, updatedStaff.Item.Quantity)
	require.Equal(t, 3, *updatedStaff.Item.Quantity)

	// 3c. Customer self-service PATCH /v1/me/subscriptions/{id}/items/{item_id} WITH create_prorations (amountDueNow > 0, seats 3 -> 4) -> succeeds!
	s.clock.Advance(time.Minute)
	custStatus, custRaw := s.request(t, http.MethodPatch, "/v1/me/subscriptions/"+s.sub.ID.String()+"/items/"+created.ItemID.String(), s.aliceToken, map[string]any{
		"price_id":           addonPriceV2.ID.String(),
		"quantity":           4,
		"proration_behavior": "create_prorations",
		"reason":             "customer upgrade seats to 4",
	}, map[string]string{"Idempotency-Key": "ps-out-upd-cust-1"})
	require.Equal(t, http.StatusOK, custStatus, string(custRaw))
	var updated billing.SubscriptionItemChange
	require.NoError(t, json.Unmarshal(custRaw, &updated))
	require.Equal(t, "succeeded", updated.Status)
	require.NotNil(t, updated.Item)
	require.Equal(t, addonPriceV2.ID, *updated.Item.PriceID)
	require.NotNil(t, updated.Item.Quantity)
	require.Equal(t, 4, *updated.Item.Quantity)

	updCalls := s.stripe.Submitted("/v1/subscription_items/" + siID)
	require.Len(t, updCalls, 2)
	require.Equal(t, http.MethodPost, updCalls[1].Method)
	require.Equal(t, "price_out_addon_v2", updCalls[1].Form.Get("price"))
	require.Equal(t, "4", updCalls[1].Form.Get("quantity"))
	require.Equal(t, "create_prorations", updCalls[1].Form.Get("proration_behavior"))

	entUpd, err := s.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
		CustomerID:   aliceID,
		Entitlements: []string{"out:addon"},
	})
	require.NoError(t, err)
	require.NotNil(t, entUpd.Quantities["out:addon"])
	require.Equal(t, 4, *entUpd.Quantities["out:addon"])

	// 4. Hard refusals on provider-billed Stripe:
	// Unmapped Stripe price -> 409 subscription_change_requires_linked_plan.
	_, err = s.alpha.Subscriptions().CreateItem(t.Context(), s.sub.ID, billing.AddSubscriptionItemParams{
		PriceID: unmappedPrice.ID, ProrationBehavior: "none",
	}, openrails.WithIdempotencyKey("ps-ref-unmapped"))
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeSubscriptionChangeRequiresLinkedPlan)

	// Duplicate product -> 409 already_owned.
	_, err = s.alpha.Subscriptions().CreateItem(t.Context(), s.sub.ID, billing.AddSubscriptionItemParams{
		PriceID: addonPrice.ID, ProrationBehavior: "none",
	}, openrails.WithIdempotencyKey("ps-ref-dup"))
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeAlreadyOwned)

	// Currency mismatch -> 422 price_change_currency_mismatch.
	_, err = s.alpha.Subscriptions().CreateItem(t.Context(), s.sub.ID, billing.AddSubscriptionItemParams{
		PriceID: eurPrice.ID, ProrationBehavior: "none",
	}, openrails.WithIdempotencyKey("ps-ref-eur"))
	assertStatusErrorCode(t, err, http.StatusUnprocessableEntity, billing.CodePriceChangeCurrencyMismatch)

	// Cadence mismatch -> 409 subscription_item_cadence_mismatch.
	_, err = s.alpha.Subscriptions().CreateItem(t.Context(), s.sub.ID, billing.AddSubscriptionItemParams{
		PriceID: yearPrice.ID, ProrationBehavior: "none",
	}, openrails.WithIdempotencyKey("ps-ref-cadence"))
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeSubscriptionItemCadenceMismatch)

	// Credit product -> 409 subscription_item_credit_unsupported.
	_, err = s.alpha.Subscriptions().CreateItem(t.Context(), s.sub.ID, billing.AddSubscriptionItemParams{
		PriceID: creditPrice.ID, ProrationBehavior: "none",
	}, openrails.WithIdempotencyKey("ps-ref-credit"))
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeSubscriptionItemCreditUnsupported)

	// Primary item removal -> 409 subscription_item_cannot_remove_primary.
	liveItems := collectSubItems(t, s.alpha, s.sub.ID)
	require.Len(t, liveItems, 2)
	_, err = s.alpha.Subscriptions().DeleteItem(t.Context(), s.sub.ID, liveItems[0].ID, billing.RemoveSubscriptionItemParams{
		Effective: "now",
	}, openrails.WithIdempotencyKey("ps-ref-primary"))
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeSubscriptionItemCannotRemovePrimary)

	// 5. Armed DeleteItem -> calls DELETE /v1/subscription_items/{si_id}, soft-removes locally, revokes access.
	deleted, err := s.alpha.Subscriptions().DeleteItem(t.Context(), s.sub.ID, *created.ItemID, billing.RemoveSubscriptionItemParams{
		Effective:    "now",
		RevokeAccess: true,
		Reason:       "remove stripe add-on",
	}, openrails.WithIdempotencyKey("ps-out-del-1"))
	require.NoError(t, err)
	require.Equal(t, "succeeded", deleted.Status)
	require.Len(t, collectSubItems(t, s.alpha, s.sub.ID), 1)
	entDel, err := s.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
		CustomerID:   aliceID,
		Entitlements: []string{"member:gold", "out:addon"},
	})
	require.NoError(t, err)
	require.True(t, entDel.Entitlements["member:gold"])
	require.False(t, entDel.Entitlements["out:addon"])

	// 6. ReadOnly staging: ZERO Stripe HTTP writes, visible in ListPendingActions, discardable, and executable when armed!
	fleet := quietFleet(t, s.world)
	ro := ops.ProviderWritesReadOnly
	setMerchantControls(t, s.authorityWorld, &ro, nil, "stage provider stripe item writes")

	writesAtReadOnly := len(s.stripe.Submitted("/v1/subscription_items"))

	// 6a. Stage addon2 and discard via DiscardPendingActions.
	staged1, err := s.alpha.Subscriptions().CreateItem(t.Context(), s.sub.ID, billing.AddSubscriptionItemParams{
		PriceID:           addon2Price.ID,
		ProrationBehavior: "none",
		Reason:            "staged discardable addon",
	}, openrails.WithIdempotencyKey("ps-stage-discard"))
	require.NoError(t, err)
	require.Equal(t, "processing", staged1.Status)
	require.Len(t, s.stripe.Submitted("/v1/subscription_items"), writesAtReadOnly, "ReadOnly must perform ZERO Stripe HTTP writes")

	// While staged1 is unresolved, a concurrent item mutation under a DIFFERENT key is refused (409 subscription_change_in_flight),
	// whereas retrying staged1 under its SAME key replays cleanly.
	_, err = s.alpha.Subscriptions().CreateItem(t.Context(), s.sub.ID, billing.AddSubscriptionItemParams{
		PriceID:           addon3Price.ID,
		ProrationBehavior: "none",
		Reason:            "concurrent blocked addon",
	}, openrails.WithIdempotencyKey("ps-stage-concurrent"))
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeSubscriptionChangeInFlight)

	replayedStaged, err := s.alpha.Subscriptions().CreateItem(t.Context(), s.sub.ID, billing.AddSubscriptionItemParams{
		PriceID:           addon2Price.ID,
		ProrationBehavior: "none",
		Reason:            "staged discardable addon",
	}, openrails.WithIdempotencyKey("ps-stage-discard"))
	require.NoError(t, err)
	require.Equal(t, "processing", replayedStaged.Status)
	require.Len(t, s.stripe.Submitted("/v1/subscription_items"), writesAtReadOnly)

	pending := getPendingActionsHTTP(t, s.authorityWorld, s.aliceToken)
	var staged1ID string
	for _, it := range pending.Items {
		if it.Kind == "stripe_subscription_item" && it.SubscriptionID != nil && *it.SubscriptionID == s.sub.ID {
			staged1ID = it.ID
			require.True(t, it.CanDiscard)
		}
	}
	require.NotEmpty(t, staged1ID, "staged Stripe item action must appear in ListPendingActions")
	discRes, err := s.alpha.Merchant().DiscardPendingActions(t.Context(), billing.DiscardPendingActionsParams{
		IDs:    []string{staged1ID},
		Reason: "discard staged stripe item",
	})
	require.NoError(t, err)
	require.Len(t, discRes.Discarded, 1)
	require.Len(t, s.stripe.Submitted("/v1/subscription_items"), writesAtReadOnly, "discarding staged action must send zero Stripe writes")

	// 6b. Stage addon3 under ReadOnly, then re-arm writes=full -> wakes & executes cleanly!
	staged2, err := s.alpha.Subscriptions().CreateItem(t.Context(), s.sub.ID, billing.AddSubscriptionItemParams{
		PriceID:           addon3Price.ID,
		Quantity:          ptr(2),
		ProrationBehavior: "none",
		Reason:            "staged executable addon",
	}, openrails.WithIdempotencyKey("ps-stage-exec"))
	require.NoError(t, err)
	require.Equal(t, "processing", staged2.Status)
	require.Len(t, s.stripe.Submitted("/v1/subscription_items"), writesAtReadOnly, "ReadOnly must still send zero Stripe writes")

	full := ops.ProviderWritesFull
	setMerchantControls(t, s.authorityWorld, &full, nil, "arm writes to flush staged stripe item")
	settleOperations(t, fleet)

	eventually(t, func() bool {
		return len(collectSubItems(t, s.alpha, s.sub.ID)) == 2
	}, 20*time.Second, 25*time.Millisecond, "staged stripe item mutation must execute and converge once armed")

	require.Len(t, s.stripe.Submitted("/v1/subscription_items"), writesAtReadOnly+1)
	entArmed, err := s.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
		CustomerID:   aliceID,
		Entitlements: []string{"out:addon3"},
	})
	require.NoError(t, err)
	require.True(t, entArmed.Entitlements["out:addon3"])
	require.NotNil(t, entArmed.Quantities["out:addon3"])
	require.Equal(t, 2, *entArmed.Quantities["out:addon3"])
}

func testPrimaryCadenceChangeRefusedWithLiveAddon(t *testing.T) {
	a, provider := newPaymentWorld(t)
	jan1 := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	a.clock.advanceTo(jan1)

	aliceID, err := billing.ParseCustomerID(a.alice.ID)
	require.NoError(t, err)
	bobID, err := billing.ParseCustomerID(a.bob.ID)
	require.NoError(t, err)

	tierGroup := ptr("cadence-tiers")
	_, starterMonthly := createItemCatalogProductPrice(t, a.alpha, "cad-starter-mo", "Starter Monthly", "USD", 20_000_000, nil, ptr(1), nil, tierGroup, 1, []string{"cad:starter"}, nil)
	_, proMonthly := createItemCatalogProductPrice(t, a.alpha, "cad-pro-mo", "Pro Monthly", "USD", 40_000_000, nil, ptr(1), nil, tierGroup, 2, []string{"cad:pro_mo"}, nil)
	_, proYearly := createItemCatalogProductPrice(t, a.alpha, "cad-pro-yr", "Pro Yearly", "USD", 200_000_000, nil, ptr(12), nil, tierGroup, 2, []string{"cad:pro"}, nil)
	_, addonMonthly := createItemCatalogProductPrice(t, a.alpha, "cad-addon-mo", "Monthly Add-on", "USD", 10_000_000, nil, ptr(1), nil, nil, 0, []string{"cad:addon_mo"}, nil)
	_, addonYearly := createItemCatalogProductPrice(t, a.alpha, "cad-addon-yr", "Yearly Add-on", "USD", 120_000_000, nil, ptr(12), nil, nil, 0, []string{"cad:addon_yr"}, nil)
	addonDualProd, addonDualYr := createItemCatalogProductPrice(t, a.alpha, "cad-addon-dual", "Dual Add-on", "USD", 120_000_000, nil, ptr(12), nil, nil, 0, []string{"cad:addon_dual"}, nil)
	addonDualMo, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: addonDualProd.ID,
		Key:       "monthly",
		Currency:  "USD",
		Kind:      "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{
			UnitAmount:            decUSD(10_000_000),
			BillingIntervalMonths: ptr(1),
		},
	})
	require.NoError(t, err)

	assertHTTPConflictCadence := func(status int, raw []byte, label string) {
		t.Helper()
		require.Equal(t, http.StatusConflict, status, "%s: expected 409, got %d body=%s", label, status, string(raw))
		var env struct {
			Error struct {
				Code billing.ErrorCode `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &env), "%s: body=%s", label, string(raw))
		require.Equal(t, billing.CodeSubscriptionItemCadenceMismatch, env.Error.Code, "%s: body=%s", label, string(raw))
	}

	optionPriceIDs := func(raw []byte) []billing.PriceID {
		t.Helper()
		var page billing.ListPage[billing.SubscriptionChangeOption]
		require.NoError(t, json.Unmarshal(raw, &page), string(raw))
		out := make([]billing.PriceID, 0, len(page.Items))
		for _, opt := range page.Items {
			out = append(out, opt.Price.ID)
		}
		return out
	}

	// --- Case 1: Monthly plan + Monthly Add-on refuses Monthly -> Yearly everywhere ---
	aliceTok := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
		Lines:         []billing.LineParams{{PriceID: starterMonthly.ID}},
		ExpectedTotal: ptr(decUSD(20_000_000)),
		Reusable:      ptr(true),
		Payment:       &billing.PaymentParams{Token: aliceTok},
	}, map[string]string{"Idempotency-Key": "cad-alice-init"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	aliceInitInv := paidCheckoutInvoiceOf(t, a.alpha, raw)
	aliceSubID := *aliceInitInv.Lines[0].SubscriptionID

	aliceAddon, err := a.alpha.Subscriptions().CreateItem(t.Context(), aliceSubID, billing.AddSubscriptionItemParams{
		PriceID:           addonMonthly.ID,
		ProrationBehavior: "none",
		Reason:            "attach monthly add-on",
	}, openrails.WithIdempotencyKey("cad-alice-addon"))
	require.NoError(t, err)
	require.Equal(t, "succeeded", aliceAddon.Status)

	aliceItems := collectSubItems(t, a.alpha, aliceSubID)
	require.Len(t, aliceItems, 2)
	alicePrimaryItemID := aliceItems[0].ID

	// Customer and staff /change/options keep same-cadence Pro Monthly and omit Pro Yearly.
	status, raw = a.request(t, http.MethodGet, "/v1/me/subscriptions/"+aliceSubID.String()+"/change/options", a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	custOpts := optionPriceIDs(raw)
	require.Contains(t, custOpts, proMonthly.ID)
	require.NotContains(t, custOpts, proYearly.ID)

	staffOpts, err := invoke[*billing.ListPage[billing.SubscriptionChangeOption]](t.Context(), a.alpha, "ListSubscriptionChangeOptions", aliceSubID)
	require.NoError(t, err)
	var staffOptIDs []billing.PriceID
	for _, opt := range staffOpts.Items {
		staffOptIDs = append(staffOptIDs, opt.Price.ID)
	}
	require.Contains(t, staffOptIDs, proMonthly.ID)
	require.NotContains(t, staffOptIDs, proYearly.ID)

	// Preview, change (customer + staff), and primary item PATCH all refuse 409 subscription_item_cadence_mismatch.
	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+aliceSubID.String()+"/change/preview", a.aliceToken, map[string]any{
		"price_id": proYearly.ID,
	})
	assertHTTPConflictCadence(status, raw, "customer preview monthly->yearly with add-on")

	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+aliceSubID.String()+"/change", a.aliceToken, map[string]any{
		"price_id": proYearly.ID,
	}, map[string]string{"Idempotency-Key": "cad-alice-upgrade-refused"})
	assertHTTPConflictCadence(status, raw, "customer change monthly->yearly with add-on")

	_, err = invoke[*billing.SubscriptionChangePreview](t.Context(), a.alpha, "PreviewSubscriptionChange", aliceSubID, billing.ChangeSubscriptionParams{
		PriceID: &proYearly.ID,
	})
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeSubscriptionItemCadenceMismatch)

	_, err = invoke[*billing.SubscriptionChange](t.Context(), a.alpha, "ChangeSubscription", "cad-alice-staff-upgrade-refused", aliceSubID, billing.ChangeSubscriptionParams{
		PriceID: &proYearly.ID,
		Reason:  "staff cadence upgrade attempt",
	})
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeSubscriptionItemCadenceMismatch)

	status, raw = a.request(t, http.MethodPatch, "/v1/me/subscriptions/"+aliceSubID.String()+"/items/"+alicePrimaryItemID.String(), a.aliceToken, map[string]any{
		"price_id": proYearly.ID,
	}, map[string]string{"Idempotency-Key": "cad-alice-patch-primary-refused"})
	assertHTTPConflictCadence(status, raw, "customer primary item PATCH monthly->yearly with add-on")

	_, err = a.alpha.Subscriptions().UpdateItem(t.Context(), aliceSubID, alicePrimaryItemID, billing.UpdateSubscriptionItemParams{
		PriceID: &proYearly.ID,
		Reason:  "staff primary item PATCH attempt",
	}, openrails.WithIdempotencyKey("cad-alice-staff-patch-primary-refused"))
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeSubscriptionItemCadenceMismatch)

	// Price migration from Starter Monthly -> Pro Yearly blocks Alice while her add-on is live.
	migParams := billing.CreatePriceMigrationParams{
		FromPriceID:            starterMonthly.ID,
		ToPriceID:              proYearly.ID,
		AcknowledgeShortNotice: true,
		ArchiveSource:          ptr(false),
	}
	migPreview, err := invoke[*billing.PriceMigrationPreview](t.Context(), a.alpha, "PreviewPriceMigration", migParams)
	require.NoError(t, err)
	require.Equal(t, 1, migPreview.Blocked)
	require.Zero(t, migPreview.Scheduled)

	migration, err := a.alpha.Catalog().Migrate(t.Context(), migParams)
	require.NoError(t, err)
	require.Equal(t, 1, migration.Blocked)
	require.Zero(t, migration.Scheduled)

	// --- Case 2: Yearly plan + Yearly Add-on refuses Yearly -> Monthly, and pending cadence change refuses new add-ons ---
	bobTok := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, billing.CreateMyCheckoutSessionParams{
		Lines:         []billing.LineParams{{PriceID: proYearly.ID}},
		ExpectedTotal: ptr(decUSD(200_000_000)),
		Reusable:      ptr(true),
		Payment:       &billing.PaymentParams{Token: bobTok},
	}, map[string]string{"Idempotency-Key": "cad-bob-init"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	bobInitInv := paidCheckoutInvoiceOf(t, a.alpha, raw)
	bobSubID := *bobInitInv.Lines[0].SubscriptionID

	bobAddon, err := a.alpha.Subscriptions().CreateItem(t.Context(), bobSubID, billing.AddSubscriptionItemParams{
		PriceID:           addonYearly.ID,
		ProrationBehavior: "none",
		Reason:            "attach yearly add-on",
	}, openrails.WithIdempotencyKey("cad-bob-addon"))
	require.NoError(t, err)
	require.Equal(t, "succeeded", bobAddon.Status)

	bobItems := collectSubItems(t, a.alpha, bobSubID)
	require.Len(t, bobItems, 2)
	bobPrimaryItemID := bobItems[0].ID

	status, raw = a.request(t, http.MethodGet, "/v1/me/subscriptions/"+bobSubID.String()+"/change/options", a.bobToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	bobOpts := optionPriceIDs(raw)
	require.NotContains(t, bobOpts, starterMonthly.ID)
	require.NotContains(t, bobOpts, proMonthly.ID)

	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+bobSubID.String()+"/change", a.bobToken, map[string]any{
		"price_id": starterMonthly.ID,
	}, map[string]string{"Idempotency-Key": "cad-bob-downgrade-refused"})
	assertHTTPConflictCadence(status, raw, "customer scheduled downgrade yearly->monthly with add-on")

	status, raw = a.request(t, http.MethodPatch, "/v1/me/subscriptions/"+bobSubID.String()+"/items/"+bobPrimaryItemID.String(), a.bobToken, map[string]any{
		"price_id": starterMonthly.ID,
	}, map[string]string{"Idempotency-Key": "cad-bob-patch-primary-refused"})
	assertHTTPConflictCadence(status, raw, "customer primary item PATCH yearly->monthly with add-on")

	// Bob schedules his yearly add-on's removal at period end: the add-on no
	// longer renews, so the scheduled downgrade to Starter Monthly succeeds.
	status, raw = a.request(t, http.MethodDelete, "/v1/me/subscriptions/"+bobSubID.String()+"/items/"+bobAddon.ItemID.String()+"?effective=period_end", a.bobToken, nil, map[string]string{"Idempotency-Key": "cad-bob-remove-addon"})
	require.Equal(t, http.StatusOK, status, string(raw))

	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+bobSubID.String()+"/change", a.bobToken, map[string]any{
		"price_id": starterMonthly.ID,
	}, map[string]string{"Idempotency-Key": "cad-bob-downgrade-ok"})
	require.Equal(t, http.StatusOK, status, string(raw))
	var bobDng billing.SubscriptionChange
	require.NoError(t, json.Unmarshal(raw, &bobDng))
	require.Equal(t, "period_end", bobDng.Effective)

	// While Bob's yearly->monthly change is pending, adding either a yearly or monthly add-on is refused.
	_, err = a.alpha.Subscriptions().CreateItem(t.Context(), bobSubID, billing.AddSubscriptionItemParams{
		PriceID:           addonYearly.ID,
		ProrationBehavior: "none",
		Reason:            "yearly add-on while monthly change pending",
	}, openrails.WithIdempotencyKey("cad-bob-addon-yr-pending-refused"))
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeSubscriptionItemCadenceMismatch)

	_, err = a.alpha.Subscriptions().CreateItem(t.Context(), bobSubID, billing.AddSubscriptionItemParams{
		PriceID:           addonMonthly.ID,
		ProrationBehavior: "none",
		Reason:            "monthly add-on while still on yearly primary",
	}, openrails.WithIdempotencyKey("cad-bob-addon-mo-pending-refused"))
	assertStatusErrorCode(t, err, http.StatusConflict, billing.CodeSubscriptionItemCadenceMismatch)

	// --- Advance to Feb 1: Alice's blocked price migration keeps her on Starter Monthly + Monthly Add-on ---
	fleet := quietFleet(t, a.world)
	feb1 := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	a.clock.advanceTo(feb1.Add(time.Minute))
	runRegistered(t, fleet, "openrails.billing_pass", 1)

	eventually(t, func() bool {
		cur, gerr := a.alpha.Subscriptions().Get(t.Context(), aliceSubID)
		return gerr == nil && cur.CurrentPeriodStartsAt != nil && cur.CurrentPeriodStartsAt.Equal(feb1)
	}, 20*time.Second, 25*time.Millisecond, "Alice's monthly renewal must settle on Starter Monthly")

	aliceAfterFeb, err := a.alpha.Subscriptions().Get(t.Context(), aliceSubID)
	require.NoError(t, err)
	require.Equal(t, starterMonthly.ID, *aliceAfterFeb.PriceID)

	migChanges, _ := migrationHistory(t, a.alpha, aliceSubID)
	require.Len(t, migChanges, 1)
	require.Equal(t, "price_migration_blocked", migChanges[0].Kind)
	require.Equal(t, string(billing.CodeSubscriptionItemCadenceMismatch), migChanges[0].Decision)
	require.Equal(t, migration.ID, *migChanges[0].PriceMigrationID)

	_, err = invoke[*billing.PriceMigrationCancel](t.Context(), a.alpha, "CancelPriceMigration", migration.ID)
	require.NoError(t, err)

	// --- Remove Alice's add-on: upgrade to Pro Yearly succeeds and renews at Pro Yearly only ---
	_, err = a.alpha.Subscriptions().DeleteItem(t.Context(), aliceSubID, *aliceAddon.ItemID, billing.RemoveSubscriptionItemParams{
		Effective: "now",
		Reason:    "remove add-on before yearly upgrade",
	}, openrails.WithIdempotencyKey("cad-alice-remove-addon"))
	require.NoError(t, err)

	status, raw = a.request(t, http.MethodGet, "/v1/me/subscriptions/"+aliceSubID.String()+"/change/options", a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Contains(t, optionPriceIDs(raw), proYearly.ID)

	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+aliceSubID.String()+"/change", a.aliceToken, map[string]any{
		"price_id": proYearly.ID,
	}, map[string]string{"Idempotency-Key": "cad-alice-upgrade-ok"})
	require.Equal(t, http.StatusOK, status, string(raw))
	var aliceUpg billing.SubscriptionChange
	require.NoError(t, json.Unmarshal(raw, &aliceUpg))
	require.Equal(t, "succeeded", aliceUpg.Status)
	require.Equal(t, "now", aliceUpg.Effective)

	aliceYearlySub, err := a.alpha.Subscriptions().Get(t.Context(), aliceSubID)
	require.NoError(t, err)
	require.Equal(t, proYearly.ID, *aliceYearlySub.PriceID)
	aliceYearlyDue := *aliceYearlySub.CurrentPeriodEndsAt

	// Renew Bob cleanly on Jan 1, 2028 (downgrades to Starter Monthly, $20 only), then cancel Bob so only Alice renews in 2029.
	jan1Next := time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC)
	a.clock.advanceTo(jan1Next.Add(time.Minute))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	eventually(t, func() bool {
		cur, gerr := a.alpha.Subscriptions().Get(t.Context(), bobSubID)
		return gerr == nil && cur.CurrentPeriodStartsAt != nil && cur.CurrentPeriodStartsAt.Equal(jan1Next)
	}, 20*time.Second, 25*time.Millisecond, "Bob's scheduled downgrade renewal must settle")
	bobInvs, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: bobID})
	require.NoError(t, err)
	var bobRen *billing.Invoice
	for i := range bobInvs.Items {
		inv := &bobInvs.Items[i]
		if inv.Origin == "subscription" && inv.Renewal != nil && inv.Renewal.PeriodStartsAt.Equal(jan1Next) {
			bobRen = inv
			break
		}
	}
	require.NotNil(t, bobRen)
	require.Equal(t, decUSD(20_000_000), bobRen.Total)
	require.Len(t, bobRen.Lines, 1)
	require.Equal(t, starterMonthly.ID, *bobRen.Lines[0].PriceID)
	_, err = a.alpha.Subscriptions().Cancel(t.Context(), bobSubID, billing.CancelSubscriptionParams{RevokeAccess: true})
	require.NoError(t, err)

	// Renew Alice on Feb 1, 2028: bills Pro Yearly ($200) ONLY.
	a.clock.advanceTo(aliceYearlyDue.Add(time.Minute))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	eventually(t, func() bool {
		cur, gerr := a.alpha.Subscriptions().Get(t.Context(), aliceSubID)
		return gerr == nil && cur.CurrentPeriodStartsAt != nil && cur.CurrentPeriodStartsAt.Equal(aliceYearlyDue)
	}, 20*time.Second, 25*time.Millisecond, "Alice's yearly renewal must settle")

	aliceInvs, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: aliceID})
	require.NoError(t, err)
	var aliceRen *billing.Invoice
	for i := range aliceInvs.Items {
		inv := &aliceInvs.Items[i]
		if inv.Origin == "subscription" && inv.Renewal != nil && inv.Renewal.PeriodStartsAt.Equal(aliceYearlyDue) {
			aliceRen = inv
			break
		}
	}
	require.NotNil(t, aliceRen, "expected Alice's yearly renewal invoice")
	require.Equal(t, decUSD(200_000_000), aliceRen.Total)
	require.Len(t, aliceRen.Lines, 1)
	require.Equal(t, proYearly.ID, *aliceRen.Lines[0].PriceID)
	require.NotNil(t, aliceRen.Lines[0].BillingIntervalMonths)
	require.Equal(t, 12, *aliceRen.Lines[0].BillingIntervalMonths)

	// --- Case 3: Renewal guard holds renewal and raises one incident on a mismatched live add-on ---
	dualAdded, err := a.alpha.Subscriptions().CreateItem(t.Context(), aliceSubID, billing.AddSubscriptionItemParams{
		PriceID:           addonDualYr.ID,
		ProrationBehavior: "none",
		Reason:            "attach yearly add-on before simulating legacy mismatch",
	}, openrails.WithIdempotencyKey("cad-alice-dual-addon"))
	require.NoError(t, err)
	require.Equal(t, "succeeded", dualAdded.Status)

	// Simulate a pre-existing mismatched add-on row (monthly price on yearly subscription).
	_, err = a.world.pool.Exec(t.Context(),
		"UPDATE "+pgx.Identifier{a.world.schema, "subscription_items"}.Sanitize()+
			" SET price_id = (SELECT id FROM "+pgx.Identifier{a.world.schema, "prices"}.Sanitize()+
			" WHERE merchant_id = $1 AND public_id = $2)"+
			" WHERE merchant_id = $1 AND id = $3",
		a.alpha.MerchantID().UUID(), addonDualMo.ID.String(), dualAdded.ItemID.UUID())
	require.NoError(t, err)

	aliceBeforeGuard, err := a.alpha.Subscriptions().Get(t.Context(), aliceSubID)
	require.NoError(t, err)
	guardDue := *aliceBeforeGuard.CurrentPeriodEndsAt

	// Advance past due and run two billing passes: renewal is held and exactly one renewal.stalled incident is open.
	a.clock.advanceTo(guardDue.Add(time.Minute))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	runRegistered(t, fleet, "openrails.billing_pass", 1)

	aliceHeld, err := a.alpha.Subscriptions().Get(t.Context(), aliceSubID)
	require.NoError(t, err)
	sameInstant(t, guardDue, *aliceHeld.CurrentPeriodEndsAt)

	aliceInvsHeld, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: aliceID})
	require.NoError(t, err)
	for i := range aliceInvsHeld.Items {
		inv := &aliceInvsHeld.Items[i]
		if inv.Origin == "subscription" && inv.Renewal != nil {
			require.False(t, inv.Renewal.PeriodStartsAt.Equal(guardDue), "held renewal must not open or bill an invoice")
		}
	}

	stalled := incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalRefused, billing.IncidentOpen)
	require.Len(t, stalled, 1, "mismatched add-on must raise exactly one open renewal.stalled incident")
	require.Equal(t, int64(1), stalled[0].OpenItems)

	// Removing the mismatched add-on lets the next billing pass renew cleanly and clears the incident.
	_, err = a.world.pool.Exec(t.Context(),
		"UPDATE "+pgx.Identifier{a.world.schema, "subscription_items"}.Sanitize()+
			" SET removed_at = $3, updated_at = $3 WHERE merchant_id = $1 AND id = $2",
		a.alpha.MerchantID().UUID(), dualAdded.ItemID.UUID(), a.clock.Now().UTC())
	require.NoError(t, err)

	runRegistered(t, fleet, "openrails.billing_pass", 1)
	eventually(t, func() bool {
		cur, gerr := a.alpha.Subscriptions().Get(t.Context(), aliceSubID)
		return gerr == nil && cur.CurrentPeriodStartsAt != nil && cur.CurrentPeriodStartsAt.Equal(guardDue)
	}, 20*time.Second, 25*time.Millisecond, "Alice's renewal must settle once mismatched add-on is removed")

	eventually(t, func() bool {
		return len(incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalRefused, billing.IncidentOpen)) == 0
	}, 10*time.Second, 25*time.Millisecond, "renewal.stalled incident must clear after renewal succeeds")
}
