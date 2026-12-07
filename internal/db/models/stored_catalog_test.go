package models

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
)

// Stored terms keep native units and their RC shape; the wire's decimals
// convert at the currency's scale and back exactly.
func TestStoredTermsRoundTrip(t *testing.T) {
	grant := CreditGrant{Currency: "USD", Amount: new(int64(12_340_000))}
	raw, err := json.Marshal(grant)
	require.NoError(t, err)
	require.JSONEq(t, `{"currency":"USD","amount":"12340000"}`, string(raw))
	var numeric CreditGrant
	require.NoError(t, json.Unmarshal([]byte(`{"currency":"USD","amount":12340000}`), &numeric))
	require.Equal(t, grant, numeric)

	wire, err := grant.Wire(currency.Registry{})
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("12.34"), *wire.Amount)
	back, err := StoredCreditGrant(currency.Registry{}, wire)
	require.NoError(t, err)
	require.Equal(t, &grant, back)

	_, err = (&CustomerAmount{MinAmount: 1}).Wire(currency.Registry{}, "GOLD")
	require.Error(t, err, "a unit the registry does not hold has no scale")
}
