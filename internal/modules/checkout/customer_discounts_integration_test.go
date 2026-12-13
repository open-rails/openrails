package checkout_test

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/erasure"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/shipping"
)

func TestFreeShippingDiscountCheckoutAndUpdate(t *testing.T) {
	env := newCheckoutShippingEnv(t)
	env.setMerchantSettings(t, billing.ShippingSettings{
		Mode: billing.ShippingModeManual,
	}, billing.TaxSettings{Mode: billing.TaxModeNone})

	discSvc := discounts.NewService(env.db, env.clock)

	// Validation: free_shipping rejects percent_bps, amount/currency, and non-once durations.
	badPct := 1000
	_, err := discSvc.CreateDiscount(env.mctx, billing.CreateDiscountParams{
		Name:       "Bad Free Ship",
		Kind:       billing.DiscountKindFreeShipping,
		PercentBps: &badPct,
		Duration:   billing.DiscountDurationOnce,
	})
	require.Error(t, err)
	code, ok := billing.ErrorCodeFrom(err)
	require.True(t, ok)
	require.Equal(t, billing.CodeDiscountInvalid, code)

	cycles := 3
	for _, badDur := range []struct {
		dur    billing.DiscountDuration
		cycles *int
	}{
		{billing.DiscountDurationRepeating, &cycles},
		{billing.DiscountDurationForever, nil},
	} {
		_, err = discSvc.CreateDiscount(env.mctx, billing.CreateDiscountParams{
			Name:           "Bad Free Ship Duration",
			Kind:           billing.DiscountKindFreeShipping,
			Duration:       badDur.dur,
			DurationCycles: badDur.cycles,
		})
		require.Error(t, err)
		code, ok = billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeDiscountInvalid, code)
	}

	freeShip, err := discSvc.CreateDiscount(env.mctx, billing.CreateDiscountParams{
		Name:     "Free Standard Shipping",
		Kind:     billing.DiscountKindFreeShipping,
		Duration: billing.DiscountDurationOnce,
	})
	require.NoError(t, err)
	require.Equal(t, billing.DiscountKindFreeShipping, freeShip.Kind)
	require.Nil(t, freeShip.PercentBps)
	require.Nil(t, freeShip.Amount)
	require.Nil(t, freeShip.Currency)

	_, err = env.db.Gen(env.mctx).CreateShippingRate(env.mctx, gen.CreateShippingRateParams{
		MerchantID:  env.mid.UUID(),
		ID:          uuid.New(),
		Code:        "standard",
		DisplayName: "US Standard",
		Currency:    "USD",
		Country:     "US",
		BaseAmount:  9_990_000,
		Active:      true,
		Now:         env.clock.Now(),
	})
	require.NoError(t, err)

	parcel := "parcel"
	_, physPrice := env.seedProductAndPrice(t, "shirt", "Shirt", &parcel, 25_000_000)
	_, digPrice := env.seedProductAndPrice(t, "ebook", "Ebook", nil, 15_000_000)

	custID := uuid.New()
	_, created, err := discSvc.AttachCustomerDiscount(env.mctx, billing.CustomerID(custID), billing.CreateCustomerDiscountParams{
		DiscountID: freeShip.ID,
	})
	require.NoError(t, err)
	require.True(t, created)

	// Digital-only checkout skips free_shipping so the perk is preserved for a physical order.
	digPreview, err := env.svc.Preview(env.mctx, custID, []billing.LineParams{{PriceID: digPrice}}, "", nil, invoices.QuoteShippingOptions{})
	require.NoError(t, err)
	require.Nil(t, digPreview.Discount)
	require.Equal(t, int64(15_000_000), digPreview.Total)

	// Physical checkout auto-applies free_shipping and waives the $9.99 shipping fee.
	addr := &billing.ShippingAddress{
		RecipientName: "Alice",
		Line1:         "100 Market St",
		City:          "Austin",
		State:         "TX",
		PostalCode:    "78701",
		Country:       "US",
	}
	sess, found, err := env.svc.Create(env.mctx, checkout.CreateInput{
		CustomerID:      custID,
		Origin:          billing.CheckoutSessionOriginCustomer,
		Lines:           []billing.LineParams{{PriceID: physPrice}},
		ShippingAddress: addr,
	})
	require.NoError(t, err)
	require.False(t, found)
	require.NotNil(t, sess.DiscountSnapshot)
	require.Equal(t, string(billing.DiscountKindFreeShipping), sess.DiscountSnapshot.Kind)
	require.Equal(t, int64(0), sess.ShippingAmount)
	require.Equal(t, int64(25_000_000), *sess.Total)
	view, err := sess.View()
	require.NoError(t, err)
	require.NotNil(t, view.ShippingOption)
	require.True(t, view.ShippingOption.FreeShipping)
	require.NotNil(t, view.ShippingOption.OriginalAmount)
	require.Equal(t, catalog.Decimal("9.99"), *view.ShippingOption.OriginalAmount)
	require.Equal(t, catalog.Decimal("0"), view.ShippingOption.Amount)

	// Updating shipping address on the open session keeps free_shipping applied.
	addr2 := *addr
	addr2.Line1 = "200 Congress Ave"
	updated, err := env.svc.UpdateSession(env.mctx, checkout.UpdateSessionInput{
		ID:              billing.CheckoutSessionID(sess.ID),
		CustomerScope:   custID,
		ShippingAddress: &addr2,
	})
	require.NoError(t, err)
	require.Equal(t, int64(0), updated.ShippingAmount)
	require.Equal(t, int64(25_000_000), *updated.Total)
}

func TestCustomerAttachedDiscountsLifecycleConcurrencyAndErasure(t *testing.T) {
	env := newCheckoutShippingEnv(t)
	discSvc := discounts.NewService(env.db, env.clock)

	pct10 := 1000
	d10, err := discSvc.CreateDiscount(env.mctx, billing.CreateDiscountParams{
		Name:       "VIP 10%",
		Kind:       billing.DiscountKindPercent,
		PercentBps: &pct10,
		Duration:   billing.DiscountDurationOnce,
	})
	require.NoError(t, err)

	pct100 := 10000
	d100, err := discSvc.CreateDiscount(env.mctx, billing.CreateDiscountParams{
		Name:                      "Comp 100%",
		Kind:                      billing.DiscountKindPercent,
		PercentBps:                &pct100,
		Duration:                  billing.DiscountDurationOnce,
		MaxRedemptionsPerCustomer: new(1),
	})
	require.NoError(t, err)

	codeRow, err := discSvc.CreateDiscountCode(env.mctx, billing.CreateDiscountCodeParams{
		DiscountID:     d100.ID,
		Code:           "INFLUENCER100",
		MaxRedemptions: new(2),
	})
	require.NoError(t, err)

	_, itemPrice := env.seedProductAndPrice(t, "mug", "Mug", nil, 20_000_000)
	custID := uuid.New()

	// Staff attach d10; duplicate attach is idempotent.
	att10, created, err := discSvc.AttachCustomerDiscount(env.mctx, billing.CustomerID(custID), billing.CreateCustomerDiscountParams{
		DiscountID: d10.ID,
	})
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, billing.CustomerDiscountSourceStaff, att10.Source)
	require.Equal(t, billing.CustomerDiscountStatusActive, att10.Status)

	att10Dup, created2, err := discSvc.AttachCustomerDiscount(env.mctx, billing.CustomerID(custID), billing.CreateCustomerDiscountParams{
		DiscountID: d10.ID,
	})
	require.NoError(t, err)
	require.False(t, created2)
	require.Equal(t, att10.ID, att10Dup.ID)

	// Claim-on-click d100 via case-insensitive code; duplicate claim is idempotent.
	claimed, createdClaim, err := discSvc.ClaimCustomerDiscount(env.mctx, billing.CustomerID(custID), billing.ClaimDiscountParams{
		Code: "influencer100",
	})
	require.NoError(t, err)
	require.True(t, createdClaim)
	require.Equal(t, billing.CustomerDiscountSourceClaimLink, claimed.Source)
	require.NotNil(t, claimed.ClaimedVia)
	require.Equal(t, "INFLUENCER100", *claimed.ClaimedVia)
	require.NotNil(t, claimed.DiscountCodeID)
	require.Equal(t, codeRow.ID, *claimed.DiscountCodeID)

	claimedDup, createdClaim2, err := discSvc.ClaimCustomerDiscount(env.mctx, billing.CustomerID(custID), billing.ClaimDiscountParams{
		Code: "INFLUENCER100",
	})
	require.NoError(t, err)
	require.False(t, createdClaim2)
	require.Equal(t, claimed.ID, claimedDup.ID)

	// Deterministic selection: d100 ($20 off) beats d10 ($2 off) in preview.
	prev, err := env.svc.Preview(env.mctx, custID, []billing.LineParams{{PriceID: itemPrice}}, "", nil, invoices.QuoteShippingOptions{})
	require.NoError(t, err)
	require.NotNil(t, prev.Discount)
	require.Equal(t, d100.ID.UUID(), prev.Discount.DiscountID)
	require.Equal(t, int64(0), prev.Total)

	// Explicit discount code overrides customer-attached discounts.
	_, err = discSvc.CreateDiscountCode(env.mctx, billing.CreateDiscountCodeParams{
		DiscountID: d10.ID,
		Code:       "EXPLICIT10",
	})
	require.NoError(t, err)
	prevExplicit, err := env.svc.Preview(env.mctx, custID, []billing.LineParams{{PriceID: itemPrice}}, "EXPLICIT10", nil, invoices.QuoteShippingOptions{})
	require.NoError(t, err)
	require.NotNil(t, prevExplicit.Discount)
	require.Equal(t, d10.ID.UUID(), prevExplicit.Discount.DiscountID)
	require.Equal(t, int64(18_000_000), prevExplicit.Total)

	// Create checkout with 100% customer-attached discount: settles immediately (total=0) and marks attachment redeemed!
	sess, _, err := env.svc.Create(env.mctx, checkout.CreateInput{
		CustomerID: custID,
		Origin:     billing.CheckoutSessionOriginCustomer,
		Lines:      []billing.LineParams{{PriceID: itemPrice}},
	})
	require.NoError(t, err)
	require.Equal(t, string(billing.CheckoutSessionComplete), sess.Status)
	require.NotNil(t, sess.InvoiceID)

	// Verify claimed attachment is now redeemed with invoice_id & cannot be revoked.
	page, err := discSvc.ListCustomerDiscounts(env.mctx, billing.CustomerID(custID), billing.CustomerDiscountListParams{})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	var foundRedeemed, foundActive bool
	for _, it := range page.Items {
		if it.ID == claimed.ID {
			foundRedeemed = true
			require.Equal(t, billing.CustomerDiscountStatusRedeemed, it.Status)
			require.NotNil(t, it.RedeemedAt)
			require.NotNil(t, it.InvoiceID)
			require.Equal(t, billing.InvoiceID(*sess.InvoiceID), *it.InvoiceID)
		}
		if it.ID == att10.ID {
			foundActive = true
			require.Equal(t, billing.CustomerDiscountStatusActive, it.Status)
		}
	}
	require.True(t, foundRedeemed && foundActive)

	// Re-claiming INFLUENCER100 after redemption respects max_redemptions_per_customer=1.
	_, _, err = discSvc.ClaimCustomerDiscount(env.mctx, billing.CustomerID(custID), billing.ClaimDiscountParams{
		Code: "INFLUENCER100",
	})
	require.Error(t, err)
	code, ok := billing.ErrorCodeFrom(err)
	require.True(t, ok)
	require.Equal(t, billing.CodeDiscountExhausted, code)

	// Revoking a redeemed attachment is refused with 409 conflict.
	_, err = discSvc.RevokeCustomerDiscount(env.mctx, billing.CustomerID(custID), claimed.ID)
	require.Error(t, err)
	code, ok = billing.ErrorCodeFrom(err)
	require.True(t, ok)
	require.Equal(t, billing.CodeResourceConflict, code)

	// Concurrency test: two concurrent checkouts for another customer with 1 active attachment.
	cust2 := uuid.New()
	_, _, err = discSvc.AttachCustomerDiscount(env.mctx, billing.CustomerID(cust2), billing.CreateCustomerDiscountParams{
		DiscountID: d10.ID,
		ExpiresAt:  new(env.clock.Now().Add(24 * time.Hour)),
	})
	require.NoError(t, err)
	_, itemPrice2 := env.seedProductAndPrice(t, "hat", "Hat", nil, 30_000_000)

	var wg sync.WaitGroup
	results := make([]*checkout.Session, 2)
	errs := make([]error, 2)
	prices := []billing.PriceID{itemPrice, itemPrice2}
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			s, _, cerr := env.svc.Create(env.mctx, checkout.CreateInput{
				CustomerID: cust2,
				Origin:     billing.CheckoutSessionOriginCustomer,
				Lines:      []billing.LineParams{{PriceID: prices[idx]}},
			})
			results[idx] = s
			errs[idx] = cerr
		}(i)
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	discountedCount := 0
	var discountedSession *checkout.Session
	for _, s := range results {
		if s.DiscountID != nil {
			discountedCount++
			discountedSession = s
		}
	}
	require.Equal(t, 1, discountedCount, "exactly one concurrent checkout may reserve the attached discount")

	// Expiring the checkout releases the customer discount so it becomes available again.
	_, err = env.svc.Expire(env.mctx, billing.CheckoutSessionID(discountedSession.ID), cust2)
	require.NoError(t, err)
	prevAfterExpire, err := env.svc.Preview(env.mctx, cust2, []billing.LineParams{{PriceID: itemPrice}}, "", nil, invoices.QuoteShippingOptions{})
	require.NoError(t, err)
	require.NotNil(t, prevAfterExpire.Discount)
	require.Equal(t, d10.ID.UUID(), prevAfterExpire.Discount.DiscountID)

	// Staff revoke of active attachment prevents future auto-apply.
	res, err := discSvc.RevokeCustomerDiscount(env.mctx, billing.CustomerID(custID), att10.ID)
	require.NoError(t, err)
	require.True(t, res.Deleted)
	prevAfterRevoke, err := env.svc.Preview(env.mctx, custID, []billing.LineParams{{PriceID: itemPrice}}, "", nil, invoices.QuoteShippingOptions{})
	require.NoError(t, err)
	require.Nil(t, prevAfterRevoke.Discount)

	// End-to-end GDPR erasure via erasure.Eraser cleans up billing.customer_discounts rows.
	env.db.SetRiverJobInserter(noopRiverInserter{})
	eraseCtx := billingauth.BindIdentity(env.mctx, billingauth.Identity{
		Subject: "staff_eraser",
		Invoker: billingauth.Invoker{Issuer: "https://auth.example", ID: "staff_eraser"},
	})
	eraser := erasure.Eraser{
		DB:         env.db,
		Admissions: destructive.NewAdmissions(env.db, env.clock, destructive.ProviderOperations{}),
		Recipients: identity.Notifier{Kept: identity.Kept{DB: env.db}},
		Clock:      env.clock,
	}
	require.NoError(t, eraser.Customer(eraseCtx, env.mid, custID))
	afterErase, err := discSvc.ListCustomerDiscounts(env.mctx, billing.CustomerID(custID), billing.CustomerDiscountListParams{})
	require.NoError(t, err)
	require.Empty(t, afterErase.Items)
}

func TestFreeShippingExternalCalculatorAndDraftCacheInvalidation(t *testing.T) {
	env := newCheckoutShippingEnv(t)
	env.setMerchantSettings(t, billing.ShippingSettings{
		Mode: billing.ShippingModeExternal,
	}, billing.TaxSettings{Mode: billing.TaxModeNone})

	env.shipCal.fn = func(_ context.Context, req billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
		return billing.ShippingQuoteResult{
			QuoteID: "ext_q_1",
			Options: []billing.ShippingQuotedOption{
				{
					OptionID:    "ups_ground",
					Code:        "ground",
					DisplayName: "UPS Ground",
					Amount:      catalog.Decimal("14.50"),
				},
			},
		}, nil
	}

	discSvc := discounts.NewService(env.db, env.clock)
	freeShip, err := discSvc.CreateDiscount(env.mctx, billing.CreateDiscountParams{
		Name:     "VIP Free External Shipping",
		Kind:     billing.DiscountKindFreeShipping,
		Duration: billing.DiscountDurationOnce,
	})
	require.NoError(t, err)
	_, err = discSvc.CreateDiscountCode(env.mctx, billing.CreateDiscountCodeParams{
		DiscountID: freeShip.ID,
		Code:       "FREESHIPEXT",
	})
	require.NoError(t, err)

	parcel := "parcel"
	_, physPrice := env.seedProductAndPrice(t, "jacket", "Jacket", &parcel, 50_000_000)

	custID := uuid.New()
	addr := &billing.ShippingAddress{
		RecipientName: "Bob",
		Line1:         "500 Pine St",
		City:          "Seattle",
		State:         "WA",
		PostalCode:    "98101",
		Country:       "US",
	}

	priceDraft := func(draft *checkout.Session) *invoices.Quote {
		t.Helper()
		q, qerr := env.svc.PreviewDraft(env.mctx, custID, draft.DraftLines, "", nil, invoices.QuoteShippingOptions{
			CollectShipping:       true,
			ShippingAddress:       shipping.ParseStoredAddress(draft.ShippingAddress),
			CachedOptions:         shipping.ParseStoredOptions(draft.ShippingOptions),
			CachedExpiresAt:       draft.ShippingQuoteExpiresAt,
			CachedQuoteID:         draft.ShippingQuoteID,
			AllowMissingAddress:   true,
			AllowMissingSelection: true,
			Now:                   env.clock.Now(),
		})
		require.NoError(t, qerr)
		return q
	}

	// Build a draft cart and cache external $14.50 shipping before claiming free_shipping.
	resolvedPrices, err := db.ResolvePriceIDs(env.mctx, env.db.Gen(env.mctx), env.mid.UUID(), []string{physPrice.String()})
	require.NoError(t, err)
	require.Len(t, resolvedPrices, 1)
	_, err = env.svc.SetDraftLine(env.mctx, custID, resolvedPrices[0], nil, nil)
	require.NoError(t, err)
	_, err = env.svc.UpdateDraftShipping(env.mctx, custID, billing.UpdateCheckoutSessionParams{
		ShippingAddress: addr,
	})
	require.NoError(t, err)
	draftBefore, err := env.svc.Draft(env.mctx, custID)
	require.NoError(t, err)
	stalePaidOpts := shipping.ParseStoredOptions(draftBefore.ShippingOptions)
	require.Len(t, stalePaidOpts, 1)
	quoteBefore := priceDraft(draftBefore)
	require.Equal(t, int64(14_500_000), quoteBefore.ShippingAmount)
	require.Equal(t, int64(64_500_000), quoteBefore.Total)

	// Claim free_shipping -> draft cache is cleared AND even stale cached paid options are ignored.
	att, created, err := discSvc.ClaimCustomerDiscount(env.mctx, billing.CustomerID(custID), billing.ClaimDiscountParams{
		Code: "FREESHIPEXT",
	})
	require.NoError(t, err)
	require.True(t, created)

	draftWithFree, err := env.svc.Draft(env.mctx, custID)
	require.NoError(t, err)
	require.Empty(t, shipping.ParseStoredOptions(draftWithFree.ShippingOptions), "claim must clear cached draft shipping options")
	quoteWithFree := priceDraft(draftWithFree)
	require.NotNil(t, quoteWithFree.Discount)
	require.Equal(t, string(billing.DiscountKindFreeShipping), quoteWithFree.Discount.Kind)
	require.Equal(t, int64(0), quoteWithFree.ShippingAmount)
	require.Equal(t, int64(50_000_000), quoteWithFree.Total)
	require.NotNil(t, quoteWithFree.ShippingOption)
	require.True(t, quoteWithFree.ShippingOption.FreeShipping)
	require.Equal(t, int64(14_500_000), quoteWithFree.ShippingOption.OriginalAmount)

	// Guard check: even passing stale paid CachedOptions to PreviewDraft while free_shipping is active must not serve $14.50.
	quoteBypassStale, err := env.svc.PreviewDraft(env.mctx, custID, draftWithFree.DraftLines, "", nil, invoices.QuoteShippingOptions{
		CollectShipping:       true,
		ShippingAddress:       addr,
		CachedOptions:         stalePaidOpts,
		CachedExpiresAt:       draftBefore.ShippingQuoteExpiresAt,
		AllowMissingAddress:   true,
		AllowMissingSelection: true,
		Now:                   env.clock.Now(),
	})
	require.NoError(t, err)
	require.Equal(t, int64(0), quoteBypassStale.ShippingAmount)

	// Re-cache the $0 shipping on the draft, then revoke the attachment -> draft must clear cache and drop back to $14.50.
	_, err = env.svc.UpdateDraftShipping(env.mctx, custID, billing.UpdateCheckoutSessionParams{
		ShippingOptionID: "ups_ground",
	})
	require.NoError(t, err)
	draftCachedFree, err := env.svc.Draft(env.mctx, custID)
	require.NoError(t, err)
	staleFreeOpts := shipping.ParseStoredOptions(draftCachedFree.ShippingOptions)
	require.Len(t, staleFreeOpts, 1)
	require.True(t, staleFreeOpts[0].FreeShipping)

	_, err = discSvc.RevokeCustomerDiscount(env.mctx, billing.CustomerID(custID), att.ID)
	require.NoError(t, err)

	draftAfterRevoke, err := env.svc.Draft(env.mctx, custID)
	require.NoError(t, err)
	require.Empty(t, shipping.ParseStoredOptions(draftAfterRevoke.ShippingOptions), "revoke must clear cached draft shipping options")
	quoteAfterRevoke := priceDraft(draftAfterRevoke)
	require.Nil(t, quoteAfterRevoke.Discount)
	require.Equal(t, int64(14_500_000), quoteAfterRevoke.ShippingAmount)
	require.Equal(t, int64(64_500_000), quoteAfterRevoke.Total)

	// Guard check: even passing stale free CachedOptions after revoke must recalculate $14.50.
	quoteBypassFree, err := env.svc.PreviewDraft(env.mctx, custID, draftAfterRevoke.DraftLines, "", nil, invoices.QuoteShippingOptions{
		CollectShipping:       true,
		ShippingAddress:       addr,
		CachedOptions:         staleFreeOpts,
		CachedExpiresAt:       draftCachedFree.ShippingQuoteExpiresAt,
		AllowMissingAddress:   true,
		AllowMissingSelection: true,
		Now:                   env.clock.Now(),
	})
	require.NoError(t, err)
	require.Equal(t, int64(14_500_000), quoteBypassFree.ShippingAmount)
}

func TestPreLoginBindAutoAppliesAndSettlesZeroDollar(t *testing.T) {
	env := newCheckoutShippingEnv(t)
	discSvc := discounts.NewService(env.db, env.clock)

	pct10 := 1000
	d10, err := discSvc.CreateDiscount(env.mctx, billing.CreateDiscountParams{
		Name:       "10% Off",
		Kind:       billing.DiscountKindPercent,
		PercentBps: &pct10,
		Duration:   billing.DiscountDurationOnce,
	})
	require.NoError(t, err)

	pct100 := 10000
	d100, err := discSvc.CreateDiscount(env.mctx, billing.CreateDiscountParams{
		Name:       "100% Comp",
		Kind:       billing.DiscountKindPercent,
		PercentBps: &pct100,
		Duration:   billing.DiscountDurationOnce,
	})
	require.NoError(t, err)

	_, itemPrice := env.seedProductAndPrice(t, "pass", "Pass", nil, 20_000_000)

	// Case A: pre-login checkout bound to customer with 10% discount stays open at $18.00.
	custPartial := uuid.New()
	_, _, err = discSvc.AttachCustomerDiscount(env.mctx, billing.CustomerID(custPartial), billing.CreateCustomerDiscountParams{
		DiscountID: d10.ID,
	})
	require.NoError(t, err)

	preSess1, _, err := env.svc.Create(env.mctx, checkout.CreateInput{
		Origin: billing.CheckoutSessionOriginMerchant,
		Lines:  []billing.LineParams{{PriceID: itemPrice}},
	})
	require.NoError(t, err)
	require.Equal(t, string(billing.CheckoutSessionOpen), preSess1.Status)
	require.Nil(t, preSess1.CustomerID)

	bound1, err := env.svc.UpdateSession(env.mctx, checkout.UpdateSessionInput{
		ID:             billing.CheckoutSessionID(preSess1.ID),
		BindCustomerID: custPartial,
		AllowUnbound:   true,
	})
	require.NoError(t, err)
	require.Equal(t, string(billing.CheckoutSessionOpen), bound1.Status)
	require.NotNil(t, bound1.DiscountID)
	require.Equal(t, d10.ID.UUID(), *bound1.DiscountID)
	require.Equal(t, int64(18_000_000), *bound1.Total)

	// Case B: pre-login checkout bound to customer with 100% discount settles inline to complete.
	custComp := uuid.New()
	attComp, _, err := discSvc.AttachCustomerDiscount(env.mctx, billing.CustomerID(custComp), billing.CreateCustomerDiscountParams{
		DiscountID: d100.ID,
	})
	require.NoError(t, err)

	preSess2, _, err := env.svc.Create(env.mctx, checkout.CreateInput{
		Origin: billing.CheckoutSessionOriginMerchant,
		Lines:  []billing.LineParams{{PriceID: itemPrice}},
	})
	require.NoError(t, err)

	bound2, err := env.svc.UpdateSession(env.mctx, checkout.UpdateSessionInput{
		ID:             billing.CheckoutSessionID(preSess2.ID),
		BindCustomerID: custComp,
		AllowUnbound:   true,
	})
	require.NoError(t, err)
	require.Equal(t, string(billing.CheckoutSessionComplete), bound2.Status)
	require.NotNil(t, bound2.InvoiceID)
	require.Equal(t, int64(0), *bound2.Total)

	page, err := discSvc.ListCustomerDiscounts(env.mctx, billing.CustomerID(custComp), billing.CustomerDiscountListParams{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, attComp.ID, page.Items[0].ID)
	require.Equal(t, billing.CustomerDiscountStatusRedeemed, page.Items[0].Status)
	require.NotNil(t, page.Items[0].InvoiceID)
	require.Equal(t, billing.InvoiceID(*bound2.InvoiceID), *page.Items[0].InvoiceID)

	// Case C: pre-login RECURRING checkout bound to customer with 100%-off once discount
	// updates total to 0 but stays OPEN (must NOT bypass card capture!).
	recProdID, _ := env.seedProductAndPrice(t, "pro_rec", "Pro Recurring", nil, 23_000_000)
	recPrice, err := billing.ParsePriceID("pro_rec:monthly:v1")
	require.NoError(t, err)
	err = env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := env.db.NewWithPgxTx(tx).Gen(ctx)
		cur := "USD"
		amt := int64(23_000_000)
		months := int32(1)
		_, cerr := q.CreatePrice(ctx, gen.CreatePriceParams{
			MerchantID:            env.mid.UUID(),
			ID:                    uuid.New(),
			ProductID:             recProdID,
			Key:                   "monthly",
			PublicID:              recPrice.String(),
			Kind:                  "fixed",
			Revision:              1,
			Currency:              &cur,
			Amount:                &amt,
			BillingIntervalMonths: &months,
			SellVia:               []string{string(catalog.SellViaCard)},
			CreatedAt:             env.clock.Now(),
			UpdatedAt:             env.clock.Now(),
		})
		return cerr
	})
	require.NoError(t, err)

	custRec := uuid.New()
	attRec, _, err := discSvc.AttachCustomerDiscount(env.mctx, billing.CustomerID(custRec), billing.CreateCustomerDiscountParams{
		DiscountID: d100.ID,
	})
	require.NoError(t, err)

	preRecSess, _, err := env.svc.Create(env.mctx, checkout.CreateInput{
		Origin: billing.CheckoutSessionOriginMerchant,
		Lines:  []billing.LineParams{{PriceID: recPrice}},
	})
	require.NoError(t, err)

	boundRec, err := env.svc.UpdateSession(env.mctx, checkout.UpdateSessionInput{
		ID:             billing.CheckoutSessionID(preRecSess.ID),
		BindCustomerID: custRec,
		AllowUnbound:   true,
	})
	require.NoError(t, err)
	require.Equal(t, string(billing.CheckoutSessionOpen), boundRec.Status, "recurring $0 checkout must stay open for card capture")
	require.Nil(t, boundRec.InvoiceID)
	require.Equal(t, int64(0), *boundRec.Total)
	require.NotNil(t, boundRec.DiscountID)
	require.Equal(t, d100.ID.UUID(), *boundRec.DiscountID)

	recPage, err := discSvc.ListCustomerDiscounts(env.mctx, billing.CustomerID(custRec), billing.CustomerDiscountListParams{})
	require.NoError(t, err)
	require.Len(t, recPage.Items, 1)
	require.Equal(t, attRec.ID, recPage.Items[0].ID)
	require.Equal(t, billing.CustomerDiscountStatusActive, recPage.Items[0].Status)
}

func TestLatePaymentOnExpiredCheckoutRedeemsCustomerDiscount(t *testing.T) {
	env := newCheckoutShippingEnv(t)
	discSvc := discounts.NewService(env.db, env.clock)

	pct20 := 2000
	d20, err := discSvc.CreateDiscount(env.mctx, billing.CreateDiscountParams{
		Name:       "Late Pay 20%",
		Kind:       billing.DiscountKindPercent,
		PercentBps: &pct20,
		Duration:   billing.DiscountDurationOnce,
	})
	require.NoError(t, err)
	_, itemPrice := env.seedProductAndPrice(t, "book", "Book", nil, 25_000_000)

	custID := uuid.New()
	att, _, err := discSvc.AttachCustomerDiscount(env.mctx, billing.CustomerID(custID), billing.CreateCustomerDiscountParams{
		DiscountID: d20.ID,
	})
	require.NoError(t, err)

	sess, _, err := env.svc.Create(env.mctx, checkout.CreateInput{
		CustomerID: custID,
		Origin:     billing.CheckoutSessionOriginCustomer,
		Lines:      []billing.LineParams{{PriceID: itemPrice}},
	})
	require.NoError(t, err)
	require.Equal(t, int64(20_000_000), *sess.Total)

	// Expire the checkout: releases checkout_session_id = NULL on billing.customer_discounts.
	_, err = env.svc.Expire(env.mctx, billing.CheckoutSessionID(sess.ID), custID)
	require.NoError(t, err)

	// Late payment arrives and settles the expired checkout inside a merchant tx.
	err = env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := env.db.NewWithPgxTx(tx)
		payID := uuid.New()
		outcome, serr := env.svc.Settle(ctx, txDB, sess.ID, &invoices.Charge{
			Manual:        true,
			PaymentID:     payID,
			TransactionID: "late_pay_" + payID.String(),
			Amount:        20_000_000,
			Currency:      "USD",
			PurchasedAt:   env.clock.Now(),
		})
		if serr != nil {
			return serr
		}
		require.Equal(t, invoices.OutcomePaid, outcome)
		return nil
	})
	require.NoError(t, err)

	// Verify the unpinned customer_discounts row was redeemed and cannot be reused.
	page, err := discSvc.ListCustomerDiscounts(env.mctx, billing.CustomerID(custID), billing.CustomerDiscountListParams{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, att.ID, page.Items[0].ID)
	require.Equal(t, billing.CustomerDiscountStatusRedeemed, page.Items[0].Status)
	require.NotNil(t, page.Items[0].InvoiceID)
	require.NotNil(t, page.Items[0].CheckoutSessionID)
	require.Equal(t, billing.CheckoutSessionID(sess.ID), *page.Items[0].CheckoutSessionID)

	prev, err := env.svc.Preview(env.mctx, custID, []billing.LineParams{{PriceID: itemPrice}}, "", nil, invoices.QuoteShippingOptions{})
	require.NoError(t, err)
	require.Nil(t, prev.Discount)
}

func TestLapsedSessionReplacementPicksUpReleasedCustomerDiscount(t *testing.T) {
	env := newCheckoutShippingEnv(t)
	discSvc := discounts.NewService(env.db, env.clock)

	pct15 := 1500
	d15, err := discSvc.CreateDiscount(env.mctx, billing.CreateDiscountParams{
		Name:       "Lapsed Replacement 15%",
		Kind:       billing.DiscountKindPercent,
		PercentBps: &pct15,
		Duration:   billing.DiscountDurationOnce,
	})
	require.NoError(t, err)
	_, itemPrice := env.seedProductAndPrice(t, "lamp", "Lamp", nil, 40_000_000)

	custID := uuid.New()
	_, _, err = discSvc.AttachCustomerDiscount(env.mctx, billing.CustomerID(custID), billing.CreateCustomerDiscountParams{
		DiscountID: d15.ID,
	})
	require.NoError(t, err)

	digestSum := sha256.Sum256([]byte("same-cart-lines-digest"))
	linesDigest := digestSum[:]
	sess1, found, err := env.svc.Create(env.mctx, checkout.CreateInput{
		CustomerID:  custID,
		Origin:      billing.CheckoutSessionOriginCustomer,
		Lines:       []billing.LineParams{{PriceID: itemPrice}},
		LinesDigest: linesDigest,
	})
	require.NoError(t, err)
	require.False(t, found)
	require.NotNil(t, sess1.DiscountID)
	require.Equal(t, int64(34_000_000), *sess1.Total)

	// Advance past sess1.ExpiresAt without running Expire; sess1 still pins the attachment.
	env.clock.Advance(sess1.ExpiresAt.Sub(env.clock.Now()) + time.Minute)

	// Creating with the same LinesDigest expires sess1, releases the discount, and re-applies it!
	sess2, found2, err := env.svc.Create(env.mctx, checkout.CreateInput{
		CustomerID:  custID,
		Origin:      billing.CheckoutSessionOriginCustomer,
		Lines:       []billing.LineParams{{PriceID: itemPrice}},
		LinesDigest: linesDigest,
	})
	require.NoError(t, err)
	require.False(t, found2)
	require.NotEqual(t, sess1.ID, sess2.ID)
	require.NotNil(t, sess2.DiscountID)
	require.Equal(t, d15.ID.UUID(), *sess2.DiscountID)
	require.Equal(t, int64(34_000_000), *sess2.Total)
}

func TestCustomerDiscountRevokeConflictAndExpiryEdgeCases(t *testing.T) {
	env := newCheckoutShippingEnv(t)
	discSvc := discounts.NewService(env.db, env.clock)

	pct10 := 1000
	redeemBy := env.clock.Now().Add(48 * time.Hour).UTC().Truncate(time.Microsecond)
	d10, err := discSvc.CreateDiscount(env.mctx, billing.CreateDiscountParams{
		Name:       "Timed 10%",
		Kind:       billing.DiscountKindPercent,
		PercentBps: &pct10,
		Duration:   billing.DiscountDurationOnce,
		RedeemBy:   &redeemBy,
	})
	require.NoError(t, err)
	_, itemPrice := env.seedProductAndPrice(t, "cap", "Cap", nil, 20_000_000)

	// M2: expires_at is clamped to discount.redeem_by.
	custClamp := uuid.New()
	attClamp, created, err := discSvc.AttachCustomerDiscount(env.mctx, billing.CustomerID(custClamp), billing.CreateCustomerDiscountParams{
		DiscountID: d10.ID,
		ExpiresAt:  new(env.clock.Now().Add(72 * time.Hour)),
	})
	require.NoError(t, err)
	require.True(t, created)
	require.NotNil(t, attClamp.ExpiresAt)
	require.True(t, attClamp.ExpiresAt.Equal(redeemBy), "expires_at must be clamped to discount.redeem_by")

	// H2 + M1: attachment with 5m expiry pinned on a live open checkout session.
	custPin := uuid.New()
	shortExp := env.clock.Now().Add(5 * time.Minute)
	attPin, _, err := discSvc.AttachCustomerDiscount(env.mctx, billing.CustomerID(custPin), billing.CreateCustomerDiscountParams{
		DiscountID: d10.ID,
		ExpiresAt:  &shortExp,
	})
	require.NoError(t, err)

	sess, _, err := env.svc.Create(env.mctx, checkout.CreateInput{
		CustomerID: custPin,
		Origin:     billing.CheckoutSessionOriginCustomer,
		Lines:      []billing.LineParams{{PriceID: itemPrice}},
	})
	require.NoError(t, err)
	require.NotNil(t, sess.DiscountID)

	// H2: revoking while pinned to a live open checkout returns 409 resource_conflict.
	_, err = discSvc.RevokeCustomerDiscount(env.mctx, billing.CustomerID(custPin), attPin.ID)
	require.Error(t, err)
	code, ok := billing.ErrorCodeFrom(err)
	require.True(t, ok)
	require.Equal(t, billing.CodeResourceConflict, code)

	// M1: advance 10m -> attachment expired, but checkout session is still live -> re-attach returns 409 conflict (not 200 expired).
	env.clock.Advance(10 * time.Minute)
	_, _, err = discSvc.AttachCustomerDiscount(env.mctx, billing.CustomerID(custPin), billing.CreateCustomerDiscountParams{
		DiscountID: d10.ID,
	})
	require.Error(t, err)
	code, ok = billing.ErrorCodeFrom(err)
	require.True(t, ok)
	require.Equal(t, billing.CodeResourceConflict, code)

	// M1: advance past checkout session expiry -> session lapsed -> re-attach expires old row and creates fresh active attachment!
	env.clock.Advance(sess.ExpiresAt.Sub(env.clock.Now()) + time.Minute)
	attFresh, createdFresh, err := discSvc.AttachCustomerDiscount(env.mctx, billing.CustomerID(custPin), billing.CreateCustomerDiscountParams{
		DiscountID: d10.ID,
	})
	require.NoError(t, err)
	require.True(t, createdFresh)
	require.NotEqual(t, attPin.ID, attFresh.ID)
	require.Equal(t, billing.CustomerDiscountStatusActive, attFresh.Status)

	// M2: advance past redeem_by -> ListCustomerDiscounts(status=expired) surfaces expired attachments.
	env.clock.Advance(redeemBy.Sub(env.clock.Now()) + time.Minute)
	expiredPage, err := discSvc.ListCustomerDiscounts(env.mctx, billing.CustomerID(custClamp), billing.CustomerDiscountListParams{
		Status: billing.CustomerDiscountStatusExpired,
	})
	require.NoError(t, err)
	require.Len(t, expiredPage.Items, 1)
	require.Equal(t, billing.CustomerDiscountStatusExpired, expiredPage.Items[0].Status)
}

type noopRiverInserter struct{}

func (noopRiverInserter) InsertTx(context.Context, pgx.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: 1}}, nil
}

func (noopRiverInserter) InsertManyTx(_ context.Context, _ pgx.Tx, params []river.InsertManyParams) ([]*rivertype.JobInsertResult, error) {
	out := make([]*rivertype.JobInsertResult, len(params))
	for i := range params {
		out[i] = &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: int64(i + 1)}}
	}
	return out, nil
}

func (noopRiverInserter) JobRetryTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}

func (noopRiverInserter) JobListTx(context.Context, pgx.Tx, *river.JobListParams) (*river.JobListResult, error) {
	return &river.JobListResult{}, nil
}

func (noopRiverInserter) JobDeleteTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}
