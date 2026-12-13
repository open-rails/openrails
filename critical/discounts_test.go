//go:build integration

package critical_test

import (
	"encoding/json"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
)

func TestDiscounts(t *testing.T) {
	t.Run("OR-J08-S120/discount-and-promo-code-crud-and-immutability", func(t *testing.T) {
		a, _ := newPaymentWorld(t)

		// Create a percent discount and a fixed-amount discount via remote SDK.
		pct, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name:           "Launch 20%",
			Kind:           billing.DiscountKindPercent,
			PercentBps:     ptr(2000),
			Duration:       billing.DiscountDurationOnce,
			MaxRedemptions: ptr(50),
		})
		require.NoError(t, err)
		require.Equal(t, "Launch 20%", pct.Name)
		require.Equal(t, billing.DiscountKindPercent, pct.Kind)
		require.Equal(t, ptr(2000), pct.PercentBps)
		require.Equal(t, billing.DiscountDurationOnce, pct.Duration)
		require.Equal(t, billing.DiscountStatusActive, pct.Status)

		fixed, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name:     "Five Dollars Off",
			Kind:     billing.DiscountKindFixed,
			Amount:   ptr(decUSD(5_000_000)),
			Currency: ptr(catalog.Currency("USD")),
			Duration: billing.DiscountDurationOnce,
		})
		require.NoError(t, err)
		require.Equal(t, billing.DiscountKindFixed, fixed.Kind)
		require.NotNil(t, fixed.Currency)
		require.Equal(t, catalog.Currency("USD"), *fixed.Currency)
		require.NotNil(t, fixed.Amount)
		require.Equal(t, decUSD(5_000_000), *fixed.Amount)

		// Get & List.
		got, err := a.alphaRemote.Discounts().Get(t.Context(), pct.ID)
		require.NoError(t, err)
		require.Equal(t, pct.ID, got.ID)

		var listed []billing.Discount
		for d, err := range a.alphaRemote.Discounts().List(t.Context(), billing.DiscountListParams{PageRequest: billing.PageRequest{Limit: 10}}) {
			require.NoError(t, err)
			listed = append(listed, d)
		}
		require.Len(t, listed, 2)

		// Missing discount returns 404 resource_not_found with param "discount".
		_, err = a.alphaRemote.Discounts().Get(t.Context(), billing.DiscountID(uuid.New()))
		require.Error(t, err)
		code, ok := billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeResourceNotFound, code)

		// Update mutable fields and archive.
		updated, err := a.alphaRemote.Discounts().Update(t.Context(), fixed.ID, billing.UpdateDiscountParams{
			Name:           ptr("Five Dollars Off (Archived)"),
			MaxRedemptions: ptr(10),
			Status:         billing.DiscountStatusArchived,
		})
		require.NoError(t, err)
		require.Equal(t, "Five Dollars Off (Archived)", updated.Name)
		require.Equal(t, ptr(10), updated.MaxRedemptions)
		require.Equal(t, billing.DiscountStatusArchived, updated.Status)
		require.NotNil(t, updated.ArchivedAt)

		// DB trigger guards financial terms against mutation.
		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "discounts"}.Sanitize()+" SET percent_bps = 5000 WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), pct.ID.UUID())
		require.Error(t, err, "financial terms on billing.discounts must be immutable")

		// Promo codes: create, case-insensitive duplicate refusal, list, update, 404.
		promo, err := a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{
			DiscountID: pct.ID,
			Code:       "SAVE20",
		})
		require.NoError(t, err)
		require.Equal(t, "SAVE20", promo.Code)
		require.Equal(t, billing.DiscountCodeStatusActive, promo.Status)

		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{
			DiscountID: pct.ID,
			Code:       "save20",
		})
		require.Error(t, err)
		code, ok = billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeDiscountCodeAlreadyExists, code)

		gotCode, err := a.alphaRemote.Discounts().GetCode(t.Context(), promo.ID)
		require.NoError(t, err)
		require.Equal(t, promo.ID, gotCode.ID)

		var listedCodes []billing.DiscountCode
		for c, err := range a.alphaRemote.Discounts().ListCodes(t.Context(), billing.DiscountCodeListParams{DiscountID: pct.ID, PageRequest: billing.PageRequest{Limit: 10}}) {
			require.NoError(t, err)
			listedCodes = append(listedCodes, c)
		}
		require.Len(t, listedCodes, 1)

		inactive, err := a.alphaRemote.Discounts().UpdateCode(t.Context(), promo.ID, billing.UpdateDiscountCodeParams{
			Status: billing.DiscountCodeStatusInactive,
		})
		require.NoError(t, err)
		require.Equal(t, billing.DiscountCodeStatusInactive, inactive.Status)

		_, err = a.alphaRemote.Discounts().GetCode(t.Context(), billing.DiscountCodeID(uuid.New()))
		require.Error(t, err)
		code, ok = billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeResourceNotFound, code)
	})

	t.Run("OR-J08-S121/promo-code-checkout-breakdown-allocation-draft-and-zero-total", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		prodA, priceA := publicSale(t, a, "disc-item-a", amount("10 USD"), nil)
		_, priceB := publicSale(t, a, "disc-item-b", amount("10 USD"), nil)
		_, priceC := publicSale(t, a, "disc-item-c", amount("10 USD"), nil)

		// 33.33% off across 3 × $10 = $30 -> floor(30.00 * 3333 / 10000) = $9.99 (999 cents),
		// allocated evenly ($3.33 each) with exact sum == discount_amount.
		disc, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name:       "Third Off",
			Kind:       billing.DiscountKindPercent,
			PercentBps: ptr(3333),
			Duration:   billing.DiscountDurationOnce,
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{
			DiscountID: disc.ID,
			Code:       "THIRD33",
		})
		require.NoError(t, err)

		// Preview with lowercase promo code.
		lines := []billing.LineParams{{PriceID: priceA.ID}, {PriceID: priceB.ID}, {PriceID: priceC.ID}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
			Lines:        lines,
			DiscountCode: "third33",
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		var preview billing.Preview
		require.NoError(t, json.Unmarshal(raw, &preview))
		require.Equal(t, decUSD(30_000_000), preview.Subtotal)
		require.Equal(t, decUSD(9_990_000), preview.DiscountAmount)
		require.Equal(t, decUSD(20_010_000), preview.Total)
		require.NotNil(t, preview.Discount)
		require.Equal(t, disc.ID, preview.Discount.DiscountID)
		require.NotNil(t, preview.Discount.Code)
		require.Equal(t, "THIRD33", *preview.Discount.Code)
		var lineDiscSum int64
		for _, l := range preview.Lines {
			lineDiscSum += parseUSD(t, l.DiscountAmount)
		}
		require.EqualValues(t, 9_990_000, lineDiscSum)

		// Draft workflow: add lines, apply promo code, clear it, re-apply it, freeze and pay.
		setDraftLine(t, a, a.aliceToken, priceA.ID, nil)
		setDraftLine(t, a, a.aliceToken, priceB.ID, nil)
		draft := setDraftLine(t, a, a.aliceToken, priceC.ID, nil)
		require.Equal(t, decUSD(30_000_000), draft.Total)

		status, raw = a.request(t, http.MethodPut, "/v1/me/checkout-sessions/draft/discount", a.aliceToken, billing.SetDraftDiscountParams{DiscountCode: "third33"})
		require.Equal(t, http.StatusOK, status, string(raw))
		draft = readCheckout(t, raw)
		require.Equal(t, decUSD(30_000_000), draft.Subtotal)
		require.Equal(t, decUSD(9_990_000), draft.DiscountAmount)
		require.Equal(t, decUSD(20_010_000), draft.Total)
		require.NotNil(t, draft.Discount)

		status, raw = a.request(t, http.MethodDelete, "/v1/me/checkout-sessions/draft/discount", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		draft = readCheckout(t, raw)
		require.Equal(t, decUSD(0), draft.DiscountAmount)
		require.Equal(t, decUSD(30_000_000), draft.Total)
		require.Nil(t, draft.Discount)

		status, raw = a.request(t, http.MethodPut, "/v1/me/checkout-sessions/draft/discount", a.aliceToken, billing.SetDraftDiscountParams{DiscountCode: "THIRD33"})
		require.Equal(t, http.StatusOK, status, string(raw))
		draft = readCheckout(t, raw)

		freezeParams := freezing(draft, 20_010_000)
		freezeParams.Payment = ptr(newCard(p))
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, freezeParams, map[string]string{"Idempotency-Key": "draft-discount-freeze"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		settled := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, settled.Status)
		require.Equal(t, decUSD(30_000_000), settled.Subtotal)
		require.Equal(t, decUSD(9_990_000), settled.DiscountAmount)
		require.Equal(t, decUSD(20_010_000), settled.Total)
		require.NotNil(t, settled.InvoiceID)
		require.EqualValues(t, 2_001, lastCharge(t, p, 1))

		inv, err := a.alphaRemote.Invoices().Get(t.Context(), *settled.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, inv.Status)
		require.Equal(t, decUSD(30_000_000), inv.Subtotal)
		require.Equal(t, decUSD(9_990_000), inv.DiscountAmount)
		require.Equal(t, decUSD(20_010_000), inv.Total)
		require.NotNil(t, inv.Discount)
		require.Equal(t, disc.ID, inv.Discount.DiscountID)
		var invLineDiscSum int64
		for _, l := range inv.Lines {
			invLineDiscSum += parseUSD(t, l.DiscountAmount)
		}
		require.EqualValues(t, 9_990_000, invLineDiscSum)

		// 100% discount ($0 checkout) completes without any PSP charge.
		_, freePrice := publicSale(t, a, "disc-free-item", amount("10 USD"), nil)
		fullOff, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name:       "100% Off",
			Kind:       billing.DiscountKindPercent,
			PercentBps: ptr(10000),
			Duration:   billing.DiscountDurationOnce,
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{
			DiscountID: fullOff.ID,
			Code:       "FREE100",
		})
		require.NoError(t, err)

		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: freePrice.ID}},
			DiscountCode:  "FREE100",
			ExpectedTotal: ptr(decUSD(0)),
		}, map[string]string{"Idempotency-Key": "zero-total-checkout"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		freeSession := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, freeSession.Status)
		require.Equal(t, decUSD(10_000_000), freeSession.Subtotal)
		require.Equal(t, decUSD(10_000_000), freeSession.DiscountAmount)
		require.Equal(t, decUSD(0), freeSession.Total)
		require.NotNil(t, freeSession.InvoiceID)
		require.Len(t, p.core.Ledger(""), 1, "a $0 checkout must not call the payment provider")

		freeInv, err := a.alphaRemote.Invoices().Get(t.Context(), *freeSession.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, freeInv.Status)
		require.Equal(t, decUSD(10_000_000), freeInv.Subtotal)
		require.Equal(t, decUSD(10_000_000), freeInv.DiscountAmount)
		require.Equal(t, decUSD(0), freeInv.Total)

		// Currency mismatch, product scope mismatch, and first_time_only refusals.
		eurDisc, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name:     "EUR Fixed",
			Kind:     billing.DiscountKindFixed,
			Amount:   ptr(decIn(5_000_000, "EUR")),
			Currency: ptr(catalog.Currency("EUR")),
			Duration: billing.DiscountDurationOnce,
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{DiscountID: eurDisc.ID, Code: "EUROFF"})
		require.NoError(t, err)

		scopedDisc, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name:                "Only Item A",
			Kind:                billing.DiscountKindPercent,
			PercentBps:          ptr(1000),
			Duration:            billing.DiscountDurationOnce,
			AppliesToProductIDs: []billing.ProductID{prodA.ID},
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{DiscountID: scopedDisc.ID, Code: "ONLYA"})
		require.NoError(t, err)

		firstTimeDisc, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name:          "First Time Only",
			Kind:          billing.DiscountKindPercent,
			PercentBps:    ptr(1000),
			Duration:      billing.DiscountDurationOnce,
			FirstTimeOnly: true,
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{DiscountID: firstTimeDisc.ID, Code: "NEWUSER"})
		require.NoError(t, err)

		for _, tc := range []struct {
			name string
			code string
			line billing.PriceID
		}{
			{"currency_mismatch", "EUROFF", priceB.ID},
			{"product_scope_mismatch", "ONLYA", priceB.ID},
			{"first_time_only_existing_buyer", "NEWUSER", priceB.ID},
		} {
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
				Lines:        []billing.LineParams{{PriceID: tc.line}},
				DiscountCode: tc.code,
			})
			require.Equal(t, http.StatusBadRequest, status, tc.name+": "+string(raw))
			require.Contains(t, string(raw), string(billing.CodeDiscountNotApplicable), tc.name)
		}
	})

	t.Run("OR-J08-S122/atomic-redemption-caps-expiry-release-and-terminal-refund-guard", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		armDestructive(t, a, true)
		_, price := publicSale(t, a, "disc-limited", amount("20 USD"), nil)

		disc, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name:           "Single Use",
			Kind:           billing.DiscountKindPercent,
			PercentBps:     ptr(2500),
			Duration:       billing.DiscountDurationOnce,
			MaxRedemptions: ptr(1),
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{
			DiscountID: disc.ID,
			Code:       "ONCEONLY",
		})
		require.NoError(t, err)

		// Race two concurrent checkout creations for a max_redemptions=1 discount.
		create := func(token string) func() (int, []byte, error) {
			return func() (int, []byte, error) {
				return a.do(t.Context(), http.MethodPost, "/v1/me/checkout-sessions", token, billing.CreateMyCheckoutSessionParams{
					Lines:        []billing.LineParams{{PriceID: price.ID}},
					DiscountCode: "ONCEONLY",
				})
			}
		}
		statuses, ids := race(t, create(a.aliceToken), create(a.bobToken))
		var winnerToken string
		var winnerID billing.CheckoutSessionID
		switch {
		case statuses[0] == http.StatusCreated && statuses[1] == http.StatusConflict:
			winnerToken, winnerID = a.aliceToken, ids[0]
		case statuses[1] == http.StatusCreated && statuses[0] == http.StatusConflict:
			winnerToken, winnerID = a.bobToken, ids[1]
		default:
			require.Failf(t, "unexpected race outcome", "statuses=%v", statuses)
		}

		// Expiring the open checkout releases its reserved redemption slot.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+winnerID.String()+"/expire", winnerToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		expired := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionExpired, expired.Status)

		var releaseStatus string
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT status FROM "+pgx.Identifier{a.schema, "discount_redemptions"}.Sanitize()+
				" WHERE merchant_id = $1 AND checkout_session_id = $2",
			a.alpha.MerchantID().UUID(), winnerID.UUID()).Scan(&releaseStatus))
		require.Equal(t, "released", releaseStatus)

		// Now Alice can claim and pay using ONCEONLY.
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			DiscountCode:  "ONCEONLY",
			ExpectedTotal: ptr(decUSD(15_000_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "onceonly-pay"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		paid := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, paid.Status)
		require.NotNil(t, paid.Payment.PaymentID)

		var redeemedID uuid.UUID
		var redeemedStatus string
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT id, status FROM "+pgx.Identifier{a.schema, "discount_redemptions"}.Sanitize()+
				" WHERE merchant_id = $1 AND checkout_session_id = $2",
			a.alpha.MerchantID().UUID(), paid.ID.UUID()).Scan(&redeemedID, &redeemedStatus))
		require.Equal(t, "redeemed", redeemedStatus)

		// Full refund must NEVER release a redeemed discount.
		refund, err := a.alpha.Payments().Refund(t.Context(), *paid.Payment.PaymentID, billing.RefundPaymentParams{
			Full:   true,
			Reason: "Customer requested refund",
		}, openrails.WithIdempotencyKey("onceonly-refund"))
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, refund.Status)

		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT status FROM "+pgx.Identifier{a.schema, "discount_redemptions"}.Sanitize()+
				" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), redeemedID).Scan(&redeemedStatus))
		require.Equal(t, "redeemed", redeemedStatus)

		// Bob still gets 409 discount_exhausted after the refund.
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, billing.CreateMyCheckoutSessionParams{
			Lines:        []billing.LineParams{{PriceID: price.ID}},
			DiscountCode: "ONCEONLY",
		})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeDiscountExhausted))

		// DB trigger forbids updating or deleting a terminal redeemed row.
		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "discount_redemptions"}.Sanitize()+" SET status = 'released' WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), redeemedID)
		require.Error(t, err, "terminal redeemed row must not transition to released")

		_, err = a.pool.Exec(t.Context(),
			"DELETE FROM "+pgx.Identifier{a.schema, "discount_redemptions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), redeemedID)
		require.Error(t, err, "discount_redemptions rows must not be deletable")
	})

	t.Run("OR-J14-S203/recurring-repeating-discount-applies-across-engine-renewals-and-exhausts", func(t *testing.T) {
		a, provider := newPaymentWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "disc-renewal-plan", DisplayName: "Discounted Membership",
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Key: "daily", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24),
			},
		})
		require.NoError(t, err)

		disc, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name:           "20% Off 2 Cycles",
			Kind:           billing.DiscountKindPercent,
			PercentBps:     ptr(2000),
			Duration:       billing.DiscountDurationRepeating,
			DurationCycles: ptr(2),
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{
			DiscountID: disc.ID,
			Code:       "REPEAT20",
		})
		require.NoError(t, err)

		// Cycle 1: discounted checkout ($10.00 - $2.00 = $8.00).
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			DiscountCode:  "REPEAT20",
			ExpectedTotal: ptr(decUSD(8_000_000)),
			Reusable:      ptr(true),
			Payment:       &billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})},
		}, map[string]string{"Idempotency-Key": "disc-renewal-cycle1"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		checkout := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, checkout.Status)
		require.Equal(t, decUSD(10_000_000), checkout.Subtotal)
		require.Equal(t, decUSD(2_000_000), checkout.DiscountAmount)
		require.Equal(t, decUSD(8_000_000), checkout.Total)
		require.NotNil(t, checkout.InvoiceID)
		require.EqualValues(t, 800, lastCharge(t, provider, 1))

		cycle1Inv, err := a.alphaRemote.Invoices().Get(t.Context(), *checkout.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, decUSD(10_000_000), cycle1Inv.Subtotal)
		require.Equal(t, decUSD(2_000_000), cycle1Inv.DiscountAmount)
		require.Equal(t, decUSD(8_000_000), cycle1Inv.Total)
		require.NotNil(t, cycle1Inv.Discount)
		require.Equal(t, disc.ID, cycle1Inv.Discount.DiscountID)
		require.NotNil(t, cycle1Inv.Lines[0].SubscriptionID)

		subID := *cycle1Inv.Lines[0].SubscriptionID
		sub, err := a.alpha.Subscriptions().Get(t.Context(), subID)
		require.NoError(t, err)
		require.NotNil(t, sub.CurrentPeriodEndsAt)

		var sdStatus string
		var cyclesApplied int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT status, cycles_applied FROM "+pgx.Identifier{a.schema, "subscription_discounts"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2",
			a.alpha.MerchantID().UUID(), subID.UUID()).Scan(&sdStatus, &cyclesApplied))
		require.Equal(t, "active", sdStatus)
		require.Equal(t, 1, cyclesApplied)

		// Cycle 2 renewal: still discounted ($8.00), then exhausted.
		fleet := startFleet(t, a.world)
		due2 := *sub.CurrentPeriodEndsAt
		renewedAt(t, a, fleet, sub.ID, due2, due2)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.EqualValues(t, 800, lastCharge(t, provider, 2), "cycle 2 must apply the repeating 20% discount")

		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT status, cycles_applied FROM "+pgx.Identifier{a.schema, "subscription_discounts"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2",
			a.alpha.MerchantID().UUID(), subID.UUID()).Scan(&sdStatus, &cyclesApplied))
		require.Equal(t, "exhausted", sdStatus)
		require.Equal(t, 2, cyclesApplied)

		renewals, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{
			SubscriptionID: sub.ID, Origin: billing.InvoiceOriginSubscription,
		})
		require.NoError(t, err)
		require.Len(t, renewals.Items, 1)
		cycle2Inv := renewals.Items[0]
		require.Equal(t, billing.InvoicePaid, cycle2Inv.Status)
		require.Equal(t, decUSD(10_000_000), cycle2Inv.Subtotal)
		require.Equal(t, decUSD(2_000_000), cycle2Inv.DiscountAmount)
		require.Equal(t, decUSD(8_000_000), cycle2Inv.Total)
		require.NotNil(t, cycle2Inv.Discount)
		require.Equal(t, disc.ID, cycle2Inv.Discount.DiscountID)

		// Cycle 3 renewal: discount exhausted -> full price ($10.00), discount = nil.
		sub, err = a.alpha.Subscriptions().Get(t.Context(), subID)
		require.NoError(t, err)
		require.NotNil(t, sub.CurrentPeriodEndsAt)
		due3 := *sub.CurrentPeriodEndsAt
		require.True(t, due3.After(due2.Add(23*time.Hour)))
		renewedAt(t, a, fleet, sub.ID, due3, due3)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.EqualValues(t, 1_000, lastCharge(t, provider, 3), "cycle 3 must bill full price after repeating discount exhausts")

		renewals, err = invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{
			SubscriptionID: sub.ID, Origin: billing.InvoiceOriginSubscription,
		})
		require.NoError(t, err)
		require.Len(t, renewals.Items, 2)
		var cycle3Inv *billing.Invoice
		for i := range renewals.Items {
			if renewals.Items[i].ID != cycle2Inv.ID {
				cycle3Inv = &renewals.Items[i]
				break
			}
		}
		require.NotNil(t, cycle3Inv)
		require.Equal(t, billing.InvoicePaid, cycle3Inv.Status)
		require.Equal(t, decUSD(10_000_000), cycle3Inv.Subtotal)
		require.Equal(t, decUSD(0), cycle3Inv.DiscountAmount)
		require.Equal(t, decUSD(10_000_000), cycle3Inv.Total)
		require.Nil(t, cycle3Inv.Discount)
	})

	t.Run("OR-J14-S204/zero-total-engine-renewal-after-downgrade-under-fixed-repeating-discount", func(t *testing.T) {
		a, provider := newPaymentWorld(t)
		pro, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "disc-tier-pro", DisplayName: "Pro Tier", TierGroup: ptr("tiers"), TierRank: 2,
		})
		require.NoError(t, err)
		proPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: pro.ID, Key: "daily-pro", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount: decUSD(20_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24),
			},
		})
		require.NoError(t, err)
		starter, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "disc-tier-starter", DisplayName: "Starter Tier", TierGroup: ptr("tiers"), TierRank: 1,
		})
		require.NoError(t, err)
		starterPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: starter.ID, Key: "daily-starter", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24),
			},
		})
		require.NoError(t, err)

		disc, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name:           "$10 Off 2 Cycles",
			Kind:           billing.DiscountKindFixed,
			Amount:         ptr(decUSD(10_000_000)),
			Currency:       ptr(catalog.Currency("USD")),
			Duration:       billing.DiscountDurationRepeating,
			DurationCycles: ptr(2),
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{
			DiscountID: disc.ID,
			Code:       "TENOFF2",
		})
		require.NoError(t, err)

		// Cycle 1: $20 - $10 = $10 charged via Stripe.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: proPrice.ID}},
			DiscountCode:  "TENOFF2",
			ExpectedTotal: ptr(decUSD(10_000_000)),
			Reusable:      ptr(true),
			Payment:       &billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})},
		}, map[string]string{"Idempotency-Key": "disc-downgrade-cycle1"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, session.Status)
		require.NotNil(t, session.InvoiceID)
		require.EqualValues(t, 1_000, lastCharge(t, provider, 1))

		cycle1Inv, err := a.alphaRemote.Invoices().Get(t.Context(), *session.InvoiceID)
		require.NoError(t, err)
		require.NotNil(t, cycle1Inv.Lines[0].SubscriptionID)
		subID := *cycle1Inv.Lines[0].SubscriptionID

		// Schedule downgrade from $20 Pro to $10 Starter at period end.
		_, err = invoke[*billing.SubscriptionChange](t.Context(), a.alpha, "ChangeSubscription", "downgrade-to-starter", subID, billing.ChangeSubscriptionParams{
			PriceID: &starterPrice.ID,
			Reason:  "Customer downgraded to Starter",
		})
		require.NoError(t, err)

		sub, err := a.alpha.Subscriptions().Get(t.Context(), subID)
		require.NoError(t, err)
		require.NotNil(t, sub.CurrentPeriodEndsAt)
		due2 := *sub.CurrentPeriodEndsAt

		// Cycle 2: $10 Starter - $10 fixed discount = $0 -> settles inline without calling Stripe.
		fleet := startFleet(t, a.world)
		renewedAt(t, a, fleet, sub.ID, due2, due2)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Len(t, provider.core.Ledger(""), 1, "a $0 discounted engine renewal must not charge Stripe")

		sub, err = a.alpha.Subscriptions().Get(t.Context(), subID)
		require.NoError(t, err)
		require.NotNil(t, sub.PriceID)
		require.Equal(t, starterPrice.ID, *sub.PriceID)
		require.NotNil(t, sub.CurrentPeriodEndsAt)
		due3 := *sub.CurrentPeriodEndsAt
		require.True(t, due3.After(due2.Add(23*time.Hour)))

		var sdStatus string
		var cyclesApplied int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT status, cycles_applied FROM "+pgx.Identifier{a.schema, "subscription_discounts"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2",
			a.alpha.MerchantID().UUID(), subID.UUID()).Scan(&sdStatus, &cyclesApplied))
		require.Equal(t, "exhausted", sdStatus)
		require.Equal(t, 2, cyclesApplied)

		renewals, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{
			SubscriptionID: sub.ID, Origin: billing.InvoiceOriginSubscription,
		})
		require.NoError(t, err)
		require.Len(t, renewals.Items, 1)
		cycle2Inv := renewals.Items[0]
		require.Equal(t, billing.InvoicePaid, cycle2Inv.Status)
		require.Equal(t, decUSD(10_000_000), cycle2Inv.Subtotal)
		require.Equal(t, decUSD(10_000_000), cycle2Inv.DiscountAmount)
		require.Equal(t, decUSD(0), cycle2Inv.Total)
		require.NotNil(t, cycle2Inv.Discount)

		// Cycle 3: discount exhausted -> bills full $10 Starter on Stripe.
		renewedAt(t, a, fleet, sub.ID, due3, due3)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.EqualValues(t, 1_000, lastCharge(t, provider, 2), "cycle 3 must bill full $10 Starter after discount exhausts")
	})

	t.Run("OR-J08-S123/discount-guards-wallet-balance-mixed-cart-ccbill-draft-lapsed-and-first-time", func(t *testing.T) {
		a, p := newPaymentWorld(t)

		// M2: NUL byte in Name and int32-overflowing cap return 400 discount_invalid (never 500).
		_, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name:       "Bad\x00Name",
			Kind:       billing.DiscountKindPercent,
			PercentBps: ptr(1000),
			Duration:   billing.DiscountDurationOnce,
		})
		require.Error(t, err)
		code, ok := billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeDiscountInvalid, code)

		overflowCap := math.MaxInt32 + 1
		_, err = a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name:           "Overflow Cap",
			Kind:           billing.DiscountKindPercent,
			PercentBps:     ptr(1000),
			Duration:       billing.DiscountDurationOnce,
			MaxRedemptions: &overflowCap,
		})
		require.Error(t, err)
		code, ok = billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeDiscountInvalid, code)

		// B2: Mixed cart where a scoped 100% discount reduces only the credit line to $0
		// while the non-credit line remains positive must still be refused.
		_, itemPrice := publicSale(t, a, "disc-mixed-item", amount("10 USD"), nil)
		creditProd, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "disc-credit-pack", DisplayName: "Credit Pack",
			CreditGrant: &catalog.CreditGrantSpec{Currency: walletUnit, Amount: ptr(decCredits(1000))},
		})
		require.NoError(t, err)
		creditPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: creditProd.ID, Key: "pack-10", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)},
		})
		require.NoError(t, err)
		creditFullOff, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name:                "100% Off Credit Pack",
			Kind:                billing.DiscountKindPercent,
			PercentBps:          ptr(10000),
			Duration:            billing.DiscountDurationOnce,
			AppliesToProductIDs: []billing.ProductID{creditProd.ID},
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{
			DiscountID: creditFullOff.ID, Code: "FREECRED",
		})
		require.NoError(t, err)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
			Lines:        []billing.LineParams{{PriceID: itemPrice.ID}, {PriceID: creditPrice.ID}},
			DiscountCode: "FREECRED",
		})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeDiscountNotApplicable))

		// M4: Multi-subscription checkout refuses fixed repeating discount.
		subProdA, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "disc-sub-a", DisplayName: "Sub A"})
		require.NoError(t, err)
		subPriceA, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: subProdA.ID, Key: "daily-a", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)},
		})
		require.NoError(t, err)
		subProdB, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "disc-sub-b", DisplayName: "Sub B"})
		require.NoError(t, err)
		subPriceB, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: subProdB.ID, Key: "daily-b", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)},
		})
		require.NoError(t, err)
		fixedRep, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name: "$3 Off Repeating", Kind: billing.DiscountKindFixed, Amount: ptr(decUSD(3_000_000)), Currency: ptr(catalog.Currency("USD")),
			Duration: billing.DiscountDurationRepeating, DurationCycles: ptr(2),
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{DiscountID: fixedRep.ID, Code: "FIXREP3"})
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
			Lines:        []billing.LineParams{{PriceID: subPriceA.ID}, {PriceID: subPriceB.ID}},
			DiscountCode: "FIXREP3",
		})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeDiscountNotApplicable))

		// H4: Draft edit invalidating min_subtotal clears draft_discount_code so freeze succeeds.
		_, itemPrice2 := publicSale(t, a, "disc-draft-item-2", amount("10 USD"), nil)
		minDisc, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name: "$15 Min 20% Off", Kind: billing.DiscountKindPercent, PercentBps: ptr(2000), Duration: billing.DiscountDurationOnce,
			MinSubtotal: ptr(decUSD(15_000_000)), MinSubtotalCurrency: ptr(catalog.Currency("USD")),
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{DiscountID: minDisc.ID, Code: "MIN15"})
		require.NoError(t, err)
		setDraftLine(t, a, a.aliceToken, itemPrice.ID, nil)
		setDraftLine(t, a, a.aliceToken, itemPrice2.ID, nil)
		status, raw = a.request(t, http.MethodPut, "/v1/me/checkout-sessions/draft/discount", a.aliceToken, billing.SetDraftDiscountParams{DiscountCode: "MIN15"})
		require.Equal(t, http.StatusOK, status, string(raw))
		draft := readCheckout(t, raw)
		require.Equal(t, decUSD(16_000_000), draft.Total)
		// Removing itemPrice2 drops subtotal below $15 -> clears stale draft_discount_code automatically.
		draft = setDraftLine(t, a, a.aliceToken, itemPrice2.ID, ptr(0))
		require.Equal(t, decUSD(10_000_000), draft.Total)
		require.Nil(t, draft.Discount)
		status, raw = freezeDraft(t, a, draft, 10_000_000, "draft-after-stale-code-cleared")
		require.Equal(t, http.StatusCreated, status, string(raw))
		frozen := readCheckout(t, raw)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+frozen.ID.String()+"/expire", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))

		// H3: Lapsed checkout holding max_redemptions=1 is expired before ValidateAndPrice
		// so the same customer does not self-block with 409 discount_exhausted.
		singleUse, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name: "One Slot", Kind: billing.DiscountKindPercent, PercentBps: ptr(1000), Duration: billing.DiscountDurationOnce, MaxRedemptions: ptr(1),
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{DiscountID: singleUse.ID, Code: "LAPSE1"})
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: itemPrice.ID}}, DiscountCode: "LAPSE1",
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		firstOpen := readCheckout(t, raw)
		// Advance past expiry without running the expiry worker, then recreate same checkout.
		a.clock.advanceTo(firstOpen.ExpiresAt.Add(time.Minute))
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: itemPrice.ID}}, DiscountCode: "LAPSE1",
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		replacement := readCheckout(t, raw)
		require.NotEqual(t, firstOpen.ID, replacement.ID)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+replacement.ID.String()+"/expire", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))

		// M1: Concurrent first_time_only checkout with a second first_time_only code is refused while first is open.
		ft1, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name: "First Time 1", Kind: billing.DiscountKindPercent, PercentBps: ptr(1000), Duration: billing.DiscountDurationOnce, FirstTimeOnly: true,
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{DiscountID: ft1.ID, Code: "FTONE"})
		require.NoError(t, err)
		ft2, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name: "First Time 2", Kind: billing.DiscountKindPercent, PercentBps: ptr(1500), Duration: billing.DiscountDurationOnce, FirstTimeOnly: true,
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{DiscountID: ft2.ID, Code: "FTTWO"})
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: itemPrice.ID}}, DiscountCode: "FTONE",
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		bobFirst := readCheckout(t, raw)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: itemPrice2.ID}}, DiscountCode: "FTTWO",
		})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeDiscountNotApplicable))
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+bobFirst.ID.String()+"/expire", a.bobToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))

		// B1: Wallet-unit checkout with 25% discount spends net (75 CREDITS), not gross (100 CREDITS).
		aliceID := customerOf(a.alice)
		_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: aliceID, Currency: walletUnit, Amount: decCredits(10000), Source: "critical", SourceID: "disc-wallet-seed",
		}})
		require.NoError(t, err)
		walletProd, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "disc-wallet-item", DisplayName: "Wallet Item",
		})
		require.NoError(t, err)
		walletPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: walletProd.ID, Key: "100-credits", Currency: walletUnit, Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decCredits(10000)},
		})
		require.NoError(t, err)
		walletDisc, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name: "25% Off Wallet", Kind: billing.DiscountKindPercent, PercentBps: ptr(2500), Duration: billing.DiscountDurationOnce,
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{DiscountID: walletDisc.ID, Code: "WALLET25"})
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: walletPrice.ID}},
			DiscountCode:  "WALLET25",
			ExpectedTotal: ptr(decCredits(7500)),
		}, map[string]string{"Idempotency-Key": "disc-wallet-checkout"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		walletSession := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, walletSession.Status)
		bal, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: walletUnit})
		require.NoError(t, err)
		require.EqualValues(t, 2500, parseCredits(t, bal.Balance), "wallet checkout must deduct net discounted amount (75.00), leaving 25.00")

		// B4: Discounted checkout with CCBill stand-in omits CCBill from options and refuses paying via CCBill.
		_ = p
		ca, _, ccbillLines, ccbillPSP := ccbillMembership(t)
		ccDisc, err := ca.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name: "20% Off Sub", Kind: billing.DiscountKindPercent, PercentBps: ptr(2000), Duration: billing.DiscountDurationOnce,
		})
		require.NoError(t, err)
		_, err = ca.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{DiscountID: ccDisc.ID, Code: "SUB20"})
		require.NoError(t, err)
		status, raw = ca.request(t, http.MethodPost, "/v1/me/checkout-sessions", ca.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: ccbillLines, DiscountCode: "SUB20",
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		ccSession := readCheckout(t, raw)
		for _, opt := range ccSession.PaymentOptions {
			require.NotEqual(t, billing.RailCCBill, opt.Rail, "CCBill FlexForm must be omitted when a discount is applied")
		}
		status, raw = ca.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+ccSession.ID.String()+"/pay", ca.aliceToken, billing.PayParams{
			ExpectedTotal: ccSession.Total,
			Payment:       billing.PaymentParams{PSPID: &ccbillPSP, ReturnURL: alphaSite + "/paid"},
		}, map[string]string{"Idempotency-Key": "ccbill-discounted-refused"})
		require.GreaterOrEqual(t, status, http.StatusBadRequest, "paying a discounted checkout via CCBill FlexForm must be refused: "+string(raw))
	})

	t.Run("OR-J14-S206/zero-first-cycle-recurring-card-capture-nmi-stripe-and-guards", func(t *testing.T) {
		// Part A: NMI $0 first-cycle recurring checkout via attached 100%-off once CustomerDiscount,
		// declined card refusal, vault+validate card capture, immediate access, and cycle-2 full-price renewal.
		nmiWorld, journal := newNMIWorld(t)
		nmiProd, err := invoke[*billing.Product](t.Context(), nmiWorld.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "zero-rec-nmi", DisplayName: "Pro NMI", Entitlements: []string{"pro:nmi"},
		})
		require.NoError(t, err)
		nmiPrice, err := invoke[*billing.Price](t.Context(), nmiWorld.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: nmiProd.ID, Key: "daily-23", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount: decUSD(23_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24),
			},
		})
		require.NoError(t, err)

		// Forever 100%-off on recurring must still be rejected.
		forever100, err := nmiWorld.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name: "Forever 100% Off", Kind: billing.DiscountKindPercent, PercentBps: ptr(10000), Duration: billing.DiscountDurationForever,
		})
		require.NoError(t, err)
		_, err = nmiWorld.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{DiscountID: forever100.ID, Code: "FOREVERFREE"})
		require.NoError(t, err)
		status, raw := nmiWorld.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", nmiWorld.aliceToken, billing.PreviewMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: nmiPrice.ID}}, DiscountCode: "FOREVERFREE",
		})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeDiscountNotApplicable))

		// Attach 100%-off once discount directly to Alice.
		once100, err := nmiWorld.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name: "First Cycle Free", Kind: billing.DiscountKindPercent, PercentBps: ptr(10000), Duration: billing.DiscountDurationOnce,
		})
		require.NoError(t, err)
		aliceID := customerOf(nmiWorld.alice)
		att, err := invoke[*billing.CustomerDiscount](t.Context(), nmiWorld.alpha, "CreateCustomerDiscount", aliceID, billing.CreateCustomerDiscountParams{
			DiscountID: once100.ID,
		})
		require.NoError(t, err)

		// Preview shows $0 total and ONLY card payment options (no redirect/solana/ccbill).
		status, raw = nmiWorld.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", nmiWorld.aliceToken, billing.PreviewMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: nmiPrice.ID}},
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		var preview billing.Preview
		require.NoError(t, json.Unmarshal(raw, &preview))
		require.Equal(t, decUSD(23_000_000), preview.Subtotal)
		require.Equal(t, decUSD(23_000_000), preview.DiscountAmount)
		require.Equal(t, decUSD(0), preview.Total)
		require.NotEmpty(t, preview.PaymentOptions)
		for _, opt := range preview.PaymentOptions {
			require.Contains(t, []billing.Rail{billing.RailNMI, billing.RailStripe}, opt.Rail)
			require.NotContains(t, opt.Accepts, "redirect")
		}

		// Create checkout session: must stay OPEN for card capture (not complete inline).
		status, raw = nmiWorld.request(t, http.MethodPost, "/v1/me/checkout-sessions", nmiWorld.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: nmiPrice.ID}},
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		nmiSess := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, nmiSess.Status)
		require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, nmiSess.Payment.Status)
		require.Equal(t, decUSD(0), nmiSess.Total)
		require.NotEmpty(t, nmiSess.PaymentOptions)

		// Declined new NMI card on $0 verify leaves checkout open, creates no subscription, keeps discount active.
		declinedCard := nmimock.Card{Brand: "visa", Last4: "2222", CVV: "M", AVS: "Y", Decline: "200"}
		status, raw = nmiWorld.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+nmiSess.ID.String()+"/pay", nmiWorld.aliceToken, billing.PayParams{
			ExpectedTotal: decUSD(0),
			Payment:       billing.PaymentParams{Token: journal.core.Tokenize(declinedCard), BillingDetails: billedTo("US", "10001")},
		}, map[string]string{"Idempotency-Key": "nmi-zero-decline"})
		require.Equal(t, http.StatusPaymentRequired, status, string(raw))
		declinedSess, err := nmiWorld.alpha.Checkouts().Get(t.Context(), nmiSess.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionOpen, declinedSess.Status)
		require.NotNil(t, declinedSess.Payment.LastPaymentError)
		subsBefore, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), nmiWorld.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: aliceID})
		require.NoError(t, err)
		require.Empty(t, subsBefore.Items)

		// Valid new NMI card on $0 verify vaults card, validates ($0, no sale), activates subscription & mandate, grants access.
		goodCard := nmimock.Card{Brand: "visa", Last4: "4242", CVV: "M", AVS: "Y"}
		status, raw = nmiWorld.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+nmiSess.ID.String()+"/pay", nmiWorld.aliceToken, billing.PayParams{
			ExpectedTotal: decUSD(0),
			Payment:       billing.PaymentParams{Token: journal.core.Tokenize(goodCard), BillingDetails: billedTo("US", "10001")},
		}, map[string]string{"Idempotency-Key": "nmi-zero-approve"})
		require.Equal(t, http.StatusOK, status, string(raw))
		paidNMI := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, paidNMI.Status)
		require.NotNil(t, paidNMI.InvoiceID)
		require.Empty(t, journal.core.Sales(), "$0 recurring checkout must not submit a positive NMI sale")
		validations := journal.core.Validations("")
		require.NotEmpty(t, validations, "$0 recurring checkout must submit an NMI validate verification")
		lastVal := validations[len(validations)-1]
		require.Equal(t, "recurring", lastVal.Form.Get("billing_method"))
		require.Equal(t, "customer", lastVal.Form.Get("initiated_by"))

		nmiInv, err := nmiWorld.alphaRemote.Invoices().Get(t.Context(), *paidNMI.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, nmiInv.Status)
		require.Equal(t, decUSD(0), nmiInv.Total)
		require.NotNil(t, nmiInv.Lines[0].SubscriptionID)
		nmiSubID := *nmiInv.Lines[0].SubscriptionID
		nmiSub, err := nmiWorld.alpha.Subscriptions().Get(t.Context(), nmiSubID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, nmiSub.Status)
		require.NotNil(t, nmiSub.CurrentPeriodEndsAt)

		// CustomerDiscount is marked redeemed and active recurring mandate cites the validate txn ID.
		attList, err := invoke[*billing.ListPage[billing.CustomerDiscount]](t.Context(), nmiWorld.alpha, "ListCustomerDiscounts", aliceID, billing.CustomerDiscountListParams{})
		require.NoError(t, err)
		require.Len(t, attList.Items, 1)
		require.Equal(t, att.ID, attList.Items[0].ID)
		require.Equal(t, billing.CustomerDiscountStatusRedeemed, attList.Items[0].Status)

		var mandateInitialTxn string
		require.NoError(t, nmiWorld.pool.QueryRow(t.Context(),
			"SELECT initial_transaction_id FROM "+pgx.Identifier{nmiWorld.schema, "mandates"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'active' AND kind = 'recurring'",
			nmiWorld.alpha.MerchantID().UUID(), nmiSubID.UUID()).Scan(&mandateInitialTxn))
		require.Equal(t, lastVal.TransactionID, mandateInitialTxn)

		// Advance clock to cycle 2: engine renewal charges full $23.00 citing the $0 validate mandate!
		nmiFleet := startFleet(t, nmiWorld.world)
		due2 := *nmiSub.CurrentPeriodEndsAt
		renewedAt(t, nmiWorld, nmiFleet, nmiSubID, due2, due2)
		runRegistered(t, nmiFleet, "openrails.billing_pass", 1)
		sales := journal.core.Sales()
		require.Len(t, sales, 1, "cycle 2 renewal must bill full price on the vaulted card")
		require.Equal(t, "23.00", sales[0].Amount)
		require.Equal(t, lastVal.TransactionID, sales[0].Initial)
		require.Equal(t, "merchant", sales[0].InitiatedBy)
		require.Equal(t, "used", sales[0].Indicator)

		// Part B: Stripe $0 first-cycle recurring checkout (decline + 3DS requires_action + confirm + cycle-2 renewal)
		// and repeating 2-cycle 100%-off (cycle 1 $0 verify -> cycle 2 $0 renewal -> cycle 3 full price).
		stripeWorld, provider := newPaymentWorld(t)
		stProd, err := invoke[*billing.Product](t.Context(), stripeWorld.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "zero-rec-stripe", DisplayName: "Pro Stripe", Entitlements: []string{"pro:stripe"},
		})
		require.NoError(t, err)
		stPrice, err := invoke[*billing.Price](t.Context(), stripeWorld.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: stProd.ID, Key: "daily-15", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount: decUSD(15_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24),
			},
		})
		require.NoError(t, err)

		stOnce100, err := stripeWorld.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name: "Stripe First Free", Kind: billing.DiscountKindPercent, PercentBps: ptr(10000), Duration: billing.DiscountDurationOnce,
		})
		require.NoError(t, err)
		_, err = stripeWorld.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{DiscountID: stOnce100.ID, Code: "STFREE1"})
		require.NoError(t, err)

		// Open $0 Stripe recurring session.
		status, raw = stripeWorld.request(t, http.MethodPost, "/v1/me/checkout-sessions", stripeWorld.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: stPrice.ID}}, DiscountCode: "STFREE1",
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		stSess := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, stSess.Status)
		require.Equal(t, decUSD(0), stSess.Total)
		for _, opt := range stSess.PaymentOptions {
			require.Equal(t, billing.RailStripe, opt.Rail)
			require.NotContains(t, opt.Accepts, "redirect")
		}

		// Declined card on $0 Stripe setup.
		declinedPM := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "0002", Decline: "insufficient_funds"})
		status, raw = stripeWorld.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+stSess.ID.String()+"/pay", stripeWorld.aliceToken, billing.PayParams{
			ExpectedTotal: decUSD(0),
			Payment:       billing.PaymentParams{Token: declinedPM},
		}, map[string]string{"Idempotency-Key": "stripe-zero-decline"})
		require.Equal(t, http.StatusPaymentRequired, status, string(raw))
		stDeclined, err := stripeWorld.alpha.Checkouts().Get(t.Context(), stSess.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionOpen, stDeclined.Status)
		require.NotNil(t, stDeclined.Payment.LastPaymentError)

		// 3DS card on $0 Stripe setup -> requires_action with setup_intent_id + client_secret -> confirm completes!
		authPM := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "3155", Decline: "auth"})
		status, raw = stripeWorld.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+stSess.ID.String()+"/pay", stripeWorld.aliceToken, billing.PayParams{
			ExpectedTotal: decUSD(0),
			Payment:       billing.PaymentParams{Token: authPM},
		}, map[string]string{"Idempotency-Key": "stripe-zero-3ds"})
		require.Equal(t, http.StatusOK, status, string(raw))
		st3DS := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, st3DS.Status)
		require.Equal(t, billing.PaymentIntentRequiresAction, st3DS.Payment.Status)
		require.NotNil(t, st3DS.Payment.NextAction)
		require.Equal(t, "authenticate", st3DS.Payment.NextAction.Type)
		setupID := st3DS.Payment.NextAction.Payload["setup_intent_id"]
		require.Contains(t, setupID, "seti_")
		require.Contains(t, st3DS.Payment.NextAction.Payload["client_secret"], setupID+"_secret_")

		require.True(t, provider.core.AuthenticateSetup(setupID))
		status, raw = stripeWorld.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+stSess.ID.String()+"/confirm", stripeWorld.aliceToken, billing.ConfirmParams{})
		require.Equal(t, http.StatusOK, status, string(raw))
		stDone := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, stDone.Status)
		require.NotNil(t, stDone.InvoiceID)
		require.Empty(t, provider.core.Ledger(""), "$0 Stripe setup must not create any positive charge")

		stInv, err := stripeWorld.alphaRemote.Invoices().Get(t.Context(), *stDone.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, stInv.Status)
		require.Equal(t, decUSD(0), stInv.Total)
		require.NotNil(t, stInv.Lines[0].SubscriptionID)
		stSubID := *stInv.Lines[0].SubscriptionID
		stSub, err := stripeWorld.alpha.Subscriptions().Get(t.Context(), stSubID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, stSub.Status)

		var stripeMandateTxn string
		require.NoError(t, stripeWorld.pool.QueryRow(t.Context(),
			"SELECT initial_transaction_id FROM "+pgx.Identifier{stripeWorld.schema, "mandates"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'active' AND kind = 'recurring'",
			stripeWorld.alpha.MerchantID().UUID(), stSubID.UUID()).Scan(&stripeMandateTxn))
		require.Equal(t, setupID, stripeMandateTxn)

		// Repeating 100%-off for 2 cycles on Bob: cycle 1 $0 verify -> cycle 2 $0 renewal (exhausts) -> cycle 3 full $15 charge.
		stRep100, err := stripeWorld.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name: "2 Cycles Free", Kind: billing.DiscountKindPercent, PercentBps: ptr(10000),
			Duration: billing.DiscountDurationRepeating, DurationCycles: ptr(2),
		})
		require.NoError(t, err)
		_, err = stripeWorld.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{DiscountID: stRep100.ID, Code: "FREE2CYC"})
		require.NoError(t, err)
		bobPM := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
		status, raw = stripeWorld.request(t, http.MethodPost, "/v1/me/checkout-sessions", stripeWorld.bobToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: stPrice.ID}},
			DiscountCode:  "FREE2CYC",
			ExpectedTotal: ptr(decUSD(0)),
			Payment:       &billing.PaymentParams{Token: bobPM},
		}, map[string]string{"Idempotency-Key": "stripe-rep2-cycle1"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		bobSess := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, bobSess.Status)
		bobInv, err := stripeWorld.alphaRemote.Invoices().Get(t.Context(), *bobSess.InvoiceID)
		require.NoError(t, err)
		bobSubID := *bobInv.Lines[0].SubscriptionID
		bobSub, err := stripeWorld.alpha.Subscriptions().Get(t.Context(), bobSubID)
		require.NoError(t, err)

		stripeFleet := startFleet(t, stripeWorld.world)
		bobDue2 := *bobSub.CurrentPeriodEndsAt
		renewedAt(t, stripeWorld, stripeFleet, bobSubID, bobDue2, bobDue2)
		runRegistered(t, stripeFleet, "openrails.billing_pass", 1)
		require.Empty(t, provider.core.Ledger(""), "cycle 2 under repeating 2-cycle 100%-off must settle at $0 without charging Stripe")

		bobSub, err = stripeWorld.alpha.Subscriptions().Get(t.Context(), bobSubID)
		require.NoError(t, err)
		bobDue3 := *bobSub.CurrentPeriodEndsAt
		require.True(t, bobDue3.After(bobDue2.Add(23*time.Hour)))
		renewedAt(t, stripeWorld, stripeFleet, bobSubID, bobDue3, bobDue3)
		runRegistered(t, stripeFleet, "openrails.billing_pass", 1)
		require.EqualValues(t, 1500, lastCharge(t, provider, 1), "cycle 3 after repeating 100%-off exhausts must bill full $15.00")
	})
}
