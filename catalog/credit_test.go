package catalog

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRecurringCreditGrantDocumentRoundTrip(t *testing.T) {
	doc := `schema_version: 1
products:
  pro-usd:
    display_name: Pro USD credits
    credit_grant: {amount: 25 USD, expires_after_days: 90}
    prices:
      monthly: {kind: fixed, fixed: {amount: 20 USD, billing_interval: 1 month}}
      thirty-day: {kind: fixed, fixed: {amount: 20 USD, billing_interval: 30 days}}
  reset-pass:
    display_name: Monthly reset pass
    credit_grant: {amount: 5 RESETS, expires_after_days: 90}
    prices:
      monthly: {kind: fixed, fixed: {amount: 20 USD, billing_interval: 1 month}}
`
	app, err := ParseApplicationYAML([]byte(doc))
	require.NoError(t, err)

	pro := app.Products["pro-usd"]
	require.True(t, pro.CreditGrant.Set)
	require.Equal(t, Currency("USD"), pro.CreditGrant.Value.Currency)
	require.NotNil(t, pro.CreditGrant.Value.Amount)
	require.Equal(t, Decimal("25"), *pro.CreditGrant.Value.Amount)
	require.NotNil(t, pro.CreditGrant.Value.ExpiresAfterDays)
	require.Equal(t, 90, *pro.CreditGrant.Value.ExpiresAfterDays)
	require.False(t, pro.CreditGrant.Value.FromPayment)

	resets := app.Products["reset-pass"]
	require.True(t, resets.CreditGrant.Set)
	require.Equal(t, Currency("RESETS"), resets.CreditGrant.Value.Currency)
	require.NotNil(t, resets.CreditGrant.Value.Amount)
	require.Equal(t, Decimal("5"), *resets.CreditGrant.Value.Amount)
	require.NotNil(t, resets.CreditGrant.Value.ExpiresAfterDays)
	require.Equal(t, 90, *resets.CreditGrant.Value.ExpiresAfterDays)

	raw, err := json.Marshal(app)
	require.NoError(t, err)
	again, err := ParseApplicationJSON(raw)
	require.NoError(t, err)
	require.Equal(t, app, again) //openrails:testequal the catalog document decodes every bound in UTC
}
