package invoices

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/invoices/fulfil"
	"github.com/open-rails/openrails/internal/modules/ledger"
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

func TestFulfilDispatchAndMissingHandler(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	hours := int32(720)
	instSrc := fulfil.LineSourceInstallment
	trueupSrc := fulfil.LineSourceTrueup

	lines := []struct {
		name string
		line gen.BillingInvoiceLine
	}{
		{"access", gen.BillingInvoiceLine{ID: uuid.New()}},
		{"credit", gen.BillingInvoiceLine{ID: uuid.New(), CreditGrant: []byte(`{"amount":100}`)}},
		{"installment", gen.BillingInvoiceLine{ID: uuid.New(), Source: &instSrc}},
		{"trueup", gen.BillingInvoiceLine{ID: uuid.New(), Source: &trueupSrc}},
		{"recurring", gen.BillingInvoiceLine{ID: uuid.New(), BillingIntervalHours: &hours}},
	}

	empty := &Service{}
	inv := &Invoice{Lines: make([]gen.BillingInvoiceLine, 1)}
	for _, tc := range lines {
		err := empty.fulfil(context.Background(), nil, inv, tc.line, nil, false, map[uuid.UUID]ledger.ServicePeriod{}, now)
		require.Error(t, err, "missing handler for %s must fail", tc.name)
	}
	require.Error(t, empty.fulfilment.FulfilRenewal(context.Background(), nil, gen.BillingInvoice{}, now))

	// A recurring line with a credit grant invokes recurring before credit and records its service period.
	svc := &Service{}
	var order []fulfil.Kind
	periodEnd := now.Add(30 * 24 * time.Hour)
	svc.RegisterFulfilment(fulfil.KindRecurring, fulfil.HandlerFunc(func(_ context.Context, _ *db.DB, _ fulfil.Request) (fulfil.Result, error) {
		order = append(order, fulfil.KindRecurring)
		return fulfil.Result{Service: &fulfil.ServicePeriod{Starts: now, Ends: periodEnd}}, nil
	}))
	svc.RegisterFulfilment(fulfil.KindCredit, fulfil.HandlerFunc(func(_ context.Context, _ *db.DB, _ fulfil.Request) (fulfil.Result, error) {
		order = append(order, fulfil.KindCredit)
		return fulfil.Result{}, nil
	}))
	recCreditLine := gen.BillingInvoiceLine{ID: uuid.New(), BillingIntervalHours: &hours, CreditGrant: []byte(`{"amount":100}`)}
	services := map[uuid.UUID]ledger.ServicePeriod{}
	require.NoError(t, svc.fulfil(context.Background(), nil, inv, recCreditLine, nil, false, services, now))
	require.Equal(t, []fulfil.Kind{fulfil.KindRecurring, fulfil.KindCredit}, order)
	require.True(t, services[recCreditLine.ID].Starts.Equal(now))
	require.True(t, services[recCreditLine.ID].Ends.Equal(periodEnd))
}
