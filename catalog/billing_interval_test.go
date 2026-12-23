package catalog

import (
	"encoding/json"
	"testing"

	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/stretchr/testify/require"
)

func TestBillingIntervalUnits(t *testing.T) {
	for _, test := range []struct {
		value         string
		hours, months int
	}{
		{"30 days", 720, 0}, {"1 month", 0, 1}, {"2 months", 0, 2}, {"1 year", 0, 12}, {"365 days", 8760, 0},
	} {
		hours, months, err := syntax.ParseBillingInterval(test.value)
		require.NoError(t, err)
		require.Equal(t, test.hours, hours)
		require.Equal(t, test.months, months)
	}
	for _, text := range []string{"0 months", "-1 month", "1.5 months", "1201 months", "101 years"} {
		_, _, err := syntax.ParseBillingInterval(text)
		require.Error(t, err)
	}
	var price ApplyPrice
	require.NoError(t, json.Unmarshal([]byte(`{"kind":"fixed","fixed":{"billing_interval":"1 month"}}`), &price))
	require.Equal(t, Value(1), price.BillingIntervalMonths)
	require.True(t, price.BillingIntervalHours.Null)
	require.Error(t, json.Unmarshal([]byte(`{"kind":"fixed","fixed":{"billing_interval":"1 month","billing_interval_hours":720}}`), &price))
	require.Error(t, json.Unmarshal([]byte(`{"kind":"fixed","fixed":{"billing_interval":"30 days","billing_interval_months":1}}`), &price))
	// Keep the normalized document of old fixed-duration aliases unchanged.
	var text, numeric ApplyPrice
	require.NoError(t, json.Unmarshal([]byte(`{"kind":"fixed","fixed":{"billing_interval":"30 days"}}`), &text))
	require.NoError(t, json.Unmarshal([]byte(`{"kind":"fixed","fixed":{"billing_interval_hours":720}}`), &numeric))
	require.Equal(t, numeric, text) //openrails:testequal the catalog document decodes every bound in UTC

	// ISO 8601 durations normalize identically to legacy duration syntax.
	for _, pair := range [][2]string{
		{`{"kind":"fixed","fixed":{"amount":"9.99 USD","billing_interval":"1 month"}}`, `{"kind":"fixed","fixed":{"amount":"9.99 USD","billing_interval":"P1M"}}`},
		{`{"kind":"fixed","fixed":{"amount":"9.99 USD","billing_interval":"3 months"}}`, `{"kind":"fixed","fixed":{"amount":"9.99 USD","billing_interval":"P3M"}}`},
		{`{"kind":"fixed","fixed":{"amount":"9.99 USD","billing_interval":"1 year"}}`, `{"kind":"fixed","fixed":{"amount":"9.99 USD","billing_interval":"P1Y"}}`},
		{`{"kind":"fixed","fixed":{"amount":"9.99 USD","billing_interval":"7 days"}}`, `{"kind":"fixed","fixed":{"amount":"9.99 USD","billing_interval":"P7D"}}`},
		{`{"kind":"fixed","fixed":{"amount":"9.99 USD","billing_interval":"1 week"}}`, `{"kind":"fixed","fixed":{"amount":"9.99 USD","billing_interval":"P1W"}}`},
		{`{"kind":"fixed","fixed":{"amount":"9.99 USD","billing_interval":"30 days"}}`, `{"kind":"fixed","fixed":{"amount":"9.99 USD","billing_interval":"P30D"}}`},
		{`{"kind":"fixed","fixed":{"amount":"9.99 USD","billing_interval":"1 hour"}}`, `{"kind":"fixed","fixed":{"amount":"9.99 USD","billing_interval":"PT1H"}}`},
		{`{"kind":"fixed","fixed":{"amount":"9.99 USD","access_duration":"7 days"}}`, `{"kind":"fixed","fixed":{"amount":"9.99 USD","access_duration":"P7D"}}`},
		{`{"kind":"fixed","fixed":{"amount":"9.99 USD","access_duration":"1 hour"}}`, `{"kind":"fixed","fixed":{"amount":"9.99 USD","access_duration":"PT1H"}}`},
	} {
		var legacy, iso ApplyPrice
		require.NoError(t, json.Unmarshal([]byte(pair[0]), &legacy), pair[0])
		require.NoError(t, json.Unmarshal([]byte(pair[1]), &iso), pair[1])
		require.Equal(t, legacy, iso, "%s vs %s", pair[0], pair[1]) //openrails:testequal the catalog document decodes every bound in UTC
	}

	// Reject malformed, zero, negative, fractional, sub-hour, and mixed calendar+fixed ISO 8601 billing intervals.
	for _, bad := range []string{
		`{"kind":"fixed","fixed":{"billing_interval":"P"}}`,
		`{"kind":"fixed","fixed":{"billing_interval":"PT"}}`,
		`{"kind":"fixed","fixed":{"billing_interval":"P0D"}}`,
		`{"kind":"fixed","fixed":{"billing_interval":"-P1M"}}`,
		`{"kind":"fixed","fixed":{"billing_interval":"P1.5M"}}`,
		`{"kind":"fixed","fixed":{"billing_interval":"P1M2D"}}`,
		`{"kind":"fixed","fixed":{"billing_interval":"PT15M"}}`,
		`{"kind":"fixed","fixed":{"billing_interval":"PT30S"}}`,
		`{"kind":"fixed","fixed":{"access_duration":"P1M"}}`,
		`{"kind":"fixed","fixed":{"access_duration":"PT15M"}}`,
	} {
		var p ApplyPrice
		require.Error(t, json.Unmarshal([]byte(bad), &p), bad)
	}
}
