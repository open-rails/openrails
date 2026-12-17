package invoices

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestLineQuantity(t *testing.T) {
	price := &models.Price{}
	for _, sample := range []struct {
		ownership catalog.Ownership
		quantity  int
		message   string
	}{
		{catalog.OwnershipConsumable, MaxQuantity + 1, "The maximum quantity is 10000."},
		{catalog.OwnershipUnique, 2, "Only a consumable line takes a quantity above 1."},
	} {
		_, refused := lineQuantity(price, sample.ownership, &sample.quantity)
		require.NotNil(t, refused)
		require.Equal(t, RefusalQuantityInvalid, refused.Code)
		require.Equal(t, sample.message, refused.Message)
	}
	quantity := MaxQuantity
	got, refused := lineQuantity(price, catalog.OwnershipConsumable, &quantity)
	require.Nil(t, refused)
	require.Equal(t, quantity, *got)

	oneYear := 365 * 24
	pass := &models.Price{AccessDurationHours: &oneYear}
	okQty := syntax.MaxDurationHours / oneYear // 292
	got, refused = lineQuantity(pass, catalog.OwnershipConsumable, &okQty)
	require.Nil(t, refused)
	require.Equal(t, okQty, *got)

	overflowQty := okQty + 1 // 293
	_, refused = lineQuantity(pass, catalog.OwnershipConsumable, &overflowQty)
	require.NotNil(t, refused)
	require.Equal(t, RefusalQuantityInvalid, refused.Code)
	require.Equal(t, "The maximum quantity for this pass is 292.", refused.Message)
}

func TestAccessDuration(t *testing.T) {
	got, ok := accessDuration(365*24, 292)
	require.True(t, ok)
	require.Equal(t, time.Duration(365*24*292)*time.Hour, got)

	_, ok = accessDuration(365*24, 293)
	require.False(t, ok)

	got, ok = accessDuration(syntax.MaxDurationHours, 1)
	require.True(t, ok)
	require.Positive(t, got)

	_, ok = accessDuration(syntax.MaxDurationHours, 2)
	require.False(t, ok)

	_, ok = accessDuration(0, 1)
	require.False(t, ok)

	_, ok = accessDuration(24, 0)
	require.False(t, ok)

	_, ok = accessDuration(-24, 1)
	require.False(t, ok)
}

func TestCheckAttribution(t *testing.T) {
	text := func(s string) *string { return &s }
	got, drops := CheckAttribution(&billing.Attribution{Source: text(" ads "), Medium: text("  "), Campaign: text("spring%2D2026"), Term: text("shoes"), Content: text("banner%20a"), Referrer: text("https://Shop.Example.COM./p?q=1")})
	require.Empty(t, drops)
	require.Equal(t, "ads", *got.Source)
	require.Nil(t, got.Medium, "blank is absent")
	require.Equal(t, "spring-2026", *got.Campaign)
	require.Equal(t, "shoes", *got.Term)
	require.Equal(t, "banner a", *got.Content)
	require.Equal(t, "shop.example.com", *got.Referrer)
	got, drops = CheckAttribution(&billing.Attribution{Referrer: text("partner_shop.example.org:8443/landing"), Campaign: text("50%off")})
	require.Empty(t, drops)
	require.Equal(t, "partner_shop.example.org", *got.Referrer)
	require.Equal(t, "50%off", *got.Campaign, "a lone % stays as written")
	for want, bad := range map[AttributionDrop]billing.Attribution{
		{"source", "too_long"}:         {Source: text(strings.Repeat("x", 101))},
		{"medium", "unprintable"}:      {Medium: text("a\tb")},
		{"source", "unprintable"}:      {Source: text("zero\u200bwidth")},
		{"campaign", "unprintable"}:    {Campaign: text("bidi\u202eflip")},
		{"campaign", "personal_data"}:  {Campaign: text("someone\uff20example.com")},
		{"medium", "personal_data"}:    {Medium: text("someone\ufe6bexample.com")},
		{"source", "personal_data"}:    {Source: text("someone%2540example.com")},
		{"affiliate", "personal_data"}: {Affiliate: text("4242.4242.4242.4242")},
		{"term", "personal_data"}:      {Term: text("a@example.com")},
		{"content", "too_long"}:        {Content: text(strings.Repeat(" ", maxRawAttribution) + "x")},
		{"referrer", "too_long"}:       {Referrer: text("example.com/" + strings.Repeat("a", maxRawAttribution))},
	} {
		kept, drops := CheckAttribution(&bad)
		require.Equal(t, []AttributionDrop{want}, drops)
		require.Equal(t, billing.Attribution{}, kept, "%v leaves nothing", want)
	}
	for _, digits := range []string{"4242/4242/4242/4242", "\uff14\uff12\uff14\uff12\uff14\uff12\uff14\uff12\uff14\uff12\uff14\uff12\uff14\uff12\uff14\uff12"} {
		_, drops := CheckAttribution(&billing.Attribution{Affiliate: text(digits)})
		require.Equal(t, []AttributionDrop{{"affiliate", "personal_data"}}, drops, digits)
	}
	for _, host := range []string{"https://[2001:db8::1]/", "https://exa%zzmple.com/", "not a host"} {
		kept, drops := CheckAttribution(&billing.Attribution{Referrer: text(host), Source: text("kept")})
		require.Equal(t, []AttributionDrop{{"referrer", "not_a_host"}}, drops, host)
		require.Equal(t, "kept", *kept.Source)
	}
}

func TestCountry(t *testing.T) {
	require.Equal(t, "DE", Country(" de "))
	require.Empty(t, Country("DEU"))
	require.Empty(t, Country("D1"))
}

func TestBrand(t *testing.T) {
	require.Equal(t, "host-two", Brand(" Host-Two "))
	require.Equal(t, "a", Brand("a"))
	require.Empty(t, Brand(""))
	require.Empty(t, Brand("   "))
	require.Empty(t, Brand("-bad"))
	require.Empty(t, Brand("bad-"))
	require.Empty(t, Brand("bad brand"))
	require.Empty(t, Brand(strings.Repeat("a", 64)))

	got := CheckoutRequestBrand(RequestFacts{Brand: " Host-Three "})
	require.NotNil(t, got)
	require.Equal(t, "host-three", *got)
	require.Nil(t, CheckoutRequestBrand(RequestFacts{Brand: ""}))
	require.Nil(t, CheckoutRequestBrand(RequestFacts{Brand: "not valid!"}))
}

func TestCustomerType(t *testing.T) {
	for _, c := range []struct {
		row  gen.GetCheckoutCustomerRow
		want billing.CustomerType
	}{
		{gen.GetCheckoutCustomerRow{}, billing.CustomerTypeNew},
		{gen.GetCheckoutCustomerRow{Purchases: 1}, billing.CustomerTypeReturning},
		{gen.GetCheckoutCustomerRow{Purchases: 2, HadMrr: true, HasMrr: true}, billing.CustomerTypeReturning},
		{gen.GetCheckoutCustomerRow{HadMrr: true, HasMrr: true}, billing.CustomerTypeReturning},
		{gen.GetCheckoutCustomerRow{Purchases: 1, HadMrr: true}, billing.CustomerTypeReactivated},
		{gen.GetCheckoutCustomerRow{HadMrr: true}, billing.CustomerTypeReactivated},
	} {
		require.Equal(t, c.want, customerType(c.row), "%+v", c.row)
	}
}
