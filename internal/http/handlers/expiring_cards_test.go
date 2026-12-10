package handlers

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
)

func TestBuildExpiringCardsSummary(t *testing.T) {
	t.Parallel()

	str := func(s string) *string { return &s }
	i32 := func(v int32) *int32 { return &v }
	i64 := func(v int64) *int64 { return &v }

	rows := []gen.SummarizeExpiringCardsRow{
		{ExpiryWindow: str("expired"), Currency: str("USD"), SubscriptionCount: i32(3), MonthlyMrr: i64(45_000_000)},
		{ExpiryWindow: str("this_month"), Currency: str("USD"), SubscriptionCount: i32(2), MonthlyMrr: i64(20_000_000)},
		{ExpiryWindow: str("next_60_days"), Currency: str("USD"), SubscriptionCount: i32(4), MonthlyMrr: i64(35_000_000)},
		{ExpiryWindow: str("next_60_days"), Currency: str("EUR"), SubscriptionCount: i32(1), MonthlyMrr: i64(10_000_000)},
	}

	summary, err := buildExpiringCardsSummary(rows)
	require.NoError(t, err)

	require.Equal(t, 3, summary.Expired.Count)
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("45"), Currency: catalog.Currency("USD")}}, summary.Expired.MRR)

	require.Equal(t, 2, summary.ThisMonth.Count)
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("20"), Currency: catalog.Currency("USD")}}, summary.ThisMonth.MRR)

	require.Equal(t, 5, summary.Next60Days.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("10"), Currency: catalog.Currency("EUR")},
		{Amount: catalog.Decimal("35"), Currency: catalog.Currency("USD")},
	}, summary.Next60Days.MRR)

	require.Equal(t, 7, summary.ExpiringSoon.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("10"), Currency: catalog.Currency("EUR")},
		{Amount: catalog.Decimal("55"), Currency: catalog.Currency("USD")},
	}, summary.ExpiringSoon.MRR)

	require.Equal(t, 10, summary.Total.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("10"), Currency: catalog.Currency("EUR")},
		{Amount: catalog.Decimal("100"), Currency: catalog.Currency("USD")},
	}, summary.Total.MRR)
}

func TestValidExpiringCardFilter(t *testing.T) {
	t.Parallel()

	require.True(t, validExpiringCardFilter(""))
	require.True(t, validExpiringCardFilter(billing.ExpiringCardFilterExpired))
	require.True(t, validExpiringCardFilter(billing.ExpiringCardFilterThisMonth))
	require.True(t, validExpiringCardFilter(billing.ExpiringCardFilterNext60Days))
	require.True(t, validExpiringCardFilter(billing.ExpiringCardFilterExpiringSoon))
	require.False(t, validExpiringCardFilter("bogus"))
}

func TestExpiringCardRow(t *testing.T) {
	t.Parallel()

	brand := "visa"
	last4 := "4242"
	expM := int16(12)
	expY := int16(2026)
	cur := "USD"
	mrr := int64(19_990_000)
	win := "this_month"

	row := gen.ListExpiringCardsRow{
		SubscriptionID: uuid.New(),
		CustomerID:     uuid.New(),
		Status:         "active",
		ProductID:      uuid.New(),
		ProductName:    "Pro",
		Currency:       &cur,
		MonthlyMrr:     &mrr,
		CardBrand:      &brand,
		CardLast4:      &last4,
		CardExpMonth:   &expM,
		CardExpYear:    &expY,
		ExpiryWindow:   &win,
	}

	email := "alice@example.com"
	got, err := expiringCardRow(row, &billing.CustomerContact{Email: &email})
	require.NoError(t, err)
	require.Equal(t, billing.ExpiringCardWindowThisMonth, got.Window)
	require.NotNil(t, got.MonthlyAmount)
	require.Equal(t, catalog.Decimal("19.99"), *got.MonthlyAmount)
	require.NotNil(t, got.Currency)
	require.Equal(t, catalog.Currency("USD"), *got.Currency)
	require.NotNil(t, got.Card.Last4)
	require.Equal(t, "4242", *got.Card.Last4)
	require.NotNil(t, got.Card.ExpMonth)
	require.Equal(t, 12, *got.Card.ExpMonth)
	require.NotNil(t, got.Card.ExpYear)
	require.Equal(t, 2026, *got.Card.ExpYear)
}
