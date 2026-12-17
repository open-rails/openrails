package checkout

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/shipping"
)

func TestDigitalOnlySessionViewOmitsAllShippingFields(t *testing.T) {
	mid := uuid.New()
	sid := uuid.New()
	cid := uuid.New()
	usd := "USD"
	sub := int64(10_000_000)
	zero := int64(0)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	s := &Session{
		BillingCheckoutSession: gen.BillingCheckoutSession{
			MerchantID:       mid,
			ID:               sid,
			CustomerID:       &cid,
			Origin:           string(billing.CheckoutSessionOriginCustomer),
			Status:           string(billing.CheckoutSessionOpen),
			Currency:         &usd,
			Subtotal:         &sub,
			DiscountAmount:   &zero,
			ShippingAmount:   0,
			ShippingProvider: string(billing.ShippingProviderNone),
			TaxAmount:        &zero,
			Total:            &sub,
			PaymentStatus:    string(billing.PaymentIntentRequiresPaymentMethod),
			CreatedAt:        now,
			ExpiresAt:        now.Add(24 * time.Hour),
		},
	}
	view, err := s.View()
	require.NoError(t, err)
	raw, err := json.Marshal(view)
	require.NoError(t, err)

	var obj map[string]any
	require.NoError(t, json.Unmarshal(raw, &obj))
	for _, field := range []string{
		"collect_shipping",
		"shipping_address",
		"billing_address",
		"shipping_options",
		"shipping_option",
		"shipping_amount",
		"shipping_provider",
		"shipping_quote_id",
		"shipping_quote_expires_at",
	} {
		_, present := obj[field]
		require.False(t, present, "digital-only CheckoutSession wire JSON must omit %q", field)
	}
}

func TestPreLoginSessionViewOmitsCustomerIDAndShowsShipping(t *testing.T) {
	mid := uuid.New()
	sid := uuid.New()
	usd := "USD"
	sub := int64(20_000_000)
	zero := int64(0)
	shipAmt := int64(5_990_000)
	total := sub + shipAmt
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	qid := "q_ext_1"
	exp := now.Add(15 * time.Minute)
	addrRaw, err := json.Marshal(&billing.ShippingAddress{
		RecipientName: "Alex",
		Line1:         "123 Market St",
		City:          "San Francisco",
		State:         "CA",
		PostalCode:    "94105",
		Country:       "US",
	})
	require.NoError(t, err)
	snapRaw, err := json.Marshal(&shipping.StoredSnapshot{
		Provider: billing.ShippingProviderExternal,
		QuoteID:  &qid,
		QuotedOption: shipping.QuotedOption{
			OptionID:       "opt_std",
			Code:           "standard",
			DisplayName:    "Standard",
			Amount:         shipAmt,
			OriginalAmount: shipAmt,
		},
	})
	require.NoError(t, err)

	s := &Session{
		BillingCheckoutSession: gen.BillingCheckoutSession{
			MerchantID:             mid,
			ID:                     sid,
			CustomerID:             nil, // pre-login unbound
			Origin:                 string(billing.CheckoutSessionOriginMerchant),
			Status:                 string(billing.CheckoutSessionOpen),
			Currency:               &usd,
			Subtotal:               &sub,
			DiscountAmount:         &zero,
			CollectShipping:        true,
			ShippingAddress:        addrRaw,
			ShippingOption:         snapRaw,
			ShippingAmount:         shipAmt,
			ShippingProvider:       string(billing.ShippingProviderExternal),
			ShippingQuoteID:        &qid,
			ShippingQuoteExpiresAt: &exp,
			TaxAmount:              &zero,
			Total:                  &total,
			PaymentStatus:          string(billing.PaymentIntentRequiresPaymentMethod),
			CreatedAt:              now,
			ExpiresAt:              now.Add(24 * time.Hour),
		},
	}
	view, err := s.View()
	require.NoError(t, err)
	require.True(t, view.CustomerID.IsZero())
	require.True(t, view.CollectShipping)
	require.Equal(t, "5.99", string(view.ShippingAmount))
	require.Equal(t, billing.ShippingProviderExternal, view.ShippingProvider)
	require.NotNil(t, view.ShippingOption)
	require.Equal(t, "standard", view.ShippingOption.Code)

	raw, err := json.Marshal(view)
	require.NoError(t, err)
	var obj map[string]any
	require.NoError(t, json.Unmarshal(raw, &obj))
	_, hasCustomer := obj["customer_id"]
	require.False(t, hasCustomer, "unbound pre-login session must omit customer_id on wire")
}

func TestPickTargetSelectionPreservesSpeedCodeOnAddressSwitch(t *testing.T) {
	prev := &shipping.StoredSnapshot{
		Provider: billing.ShippingProviderExternal,
		QuotedOption: shipping.QuotedOption{
			OptionID: "opt_exp_us",
			Code:     "express",
		},
	}
	// Address changed without explicit option -> preserve code "express", clear old option_id.
	optID, code := pickTargetSelection("", "", prev, true, false)
	require.Empty(t, optID)
	require.Equal(t, "express", code)

	// Force requote on quote expiry -> preserve code "express", clear old option_id.
	optID, code = pickTargetSelection("", "", prev, false, true)
	require.Empty(t, optID)
	require.Equal(t, "express", code)

	// Explicit option_id wins over previous selection.
	optID, code = pickTargetSelection("opt_std_us", "", prev, false, false)
	require.Equal(t, "opt_std_us", optID)
	require.Empty(t, code)
}

func TestFilterDiscountedOptionsExcludesFixedProviderRailsOnVariableShipping(t *testing.T) {
	hrs := 720
	recurringPrice := &models.Price{
		ID:                   uuid.New(),
		Currency:             "USD",
		Amount:               10_000_000,
		BillingIntervalHours: &hrs,
	}
	opts := []InvoiceOption{
		{PSPID: uuid.New(), Rail: string(models.RailStripe)},
		{PSPID: uuid.New(), Rail: string(models.RailNMI)},
		{PSPID: uuid.New(), Rail: string(models.RailCCBill)},
		{PSPID: uuid.New(), Rail: string(models.RailSolana)},
	}
	// When variable shipping applies (shippingAmount > 0), CCBill FlexForm and recurring Solana are filtered out.
	filtered := FilterInvoiceOptions(opts, OptionFilter{Discounted: true}, []*models.Price{recurringPrice})
	require.Len(t, filtered, 2)
	for _, o := range filtered {
		require.NotEqual(t, string(models.RailCCBill), o.Rail)
		require.NotEqual(t, string(models.RailSolana), o.Rail)
	}
}

func TestShippingQuoteFreshChecksFreeShippingCoupon(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	future := now.Add(time.Hour)
	past := now.Add(-time.Minute)

	paidOpts := []shipping.QuotedOption{
		{OptionID: "opt_std", Code: "standard", DisplayName: "Standard", Amount: 5_000_000, OriginalAmount: 5_000_000},
	}
	freeOpts := []shipping.QuotedOption{
		{OptionID: "opt_std", Code: "standard", DisplayName: "Standard", Amount: 0, OriginalAmount: 5_000_000, FreeShipping: true},
	}

	// Paid cached options are fresh without a free-shipping coupon, but NOT fresh
	// when a free-shipping coupon is active (fixes plan/commit cache divergence).
	require.True(t, invoices.ShippingQuoteFresh(paidOpts, &future, now, false, false, false))
	require.False(t, invoices.ShippingQuoteFresh(paidOpts, &future, now, true, false, false))

	// Free-shipping cached options are fresh with the coupon, and stale without it.
	require.True(t, invoices.ShippingQuoteFresh(freeOpts, &future, now, true, false, false))
	require.False(t, invoices.ShippingQuoteFresh(freeOpts, &future, now, false, false, false))

	// Expiry, forceRequote, discountChanged, and empty options invalidate cache.
	require.False(t, invoices.ShippingQuoteFresh(paidOpts, &past, now, false, false, false))
	require.False(t, invoices.ShippingQuoteFresh(paidOpts, &future, now, false, true, false))
	require.False(t, invoices.ShippingQuoteFresh(paidOpts, &future, now, false, false, true))
	require.False(t, invoices.ShippingQuoteFresh(nil, &future, now, false, false, false))
}

func TestPersistedPricingColsFromQuoteDefaults(t *testing.T) {
	cols, err := invoices.PersistedPricingColsFromQuote(&invoices.Quote{})
	require.NoError(t, err)
	require.Equal(t, string(billing.TaxProviderNone), cols.TaxProvider)
	require.Equal(t, string(billing.TaxExemptNone), cols.TaxExempt)
	require.Equal(t, string(billing.ShippingProviderNone), cols.ShippingProvider)
	require.Nil(t, cols.TaxAddress)
	require.Nil(t, cols.ShippingOption)
}
