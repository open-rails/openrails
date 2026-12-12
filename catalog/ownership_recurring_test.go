package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestApplicationRejectsNonUniqueOwnershipOnRecurringPrices(t *testing.T) {
	for _, own := range []string{"consumable", "extend"} {
		t.Run("fixed_recurring_"+own, func(t *testing.T) {
			raw := []byte("schema_version: 1\n" +
				"products:\n" +
				"  pro:\n" +
				"    display_name: Pro\n" +
				"    ownership: " + own + "\n" +
				"    prices:\n" +
				"      monthly:\n" +
				"        kind: fixed\n" +
				"        fixed:\n" +
				"          amount: 9.99 USD\n" +
				"          billing_interval: 1 month\n")
			app, err := ParseApplicationYAML(raw)
			if err == nil {
				err = app.Validate()
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), "recurring price requires unique ownership")
		})
	}

	t.Run("fixed_recurring_unique_and_default_allowed", func(t *testing.T) {
		for _, ownershipLine := range []string{"", "    ownership: unique\n"} {
			raw := []byte("schema_version: 1\n" +
				"products:\n" +
				"  pro:\n" +
				"    display_name: Pro\n" +
				ownershipLine +
				"    prices:\n" +
				"      monthly:\n" +
				"        kind: fixed\n" +
				"        fixed:\n" +
				"          amount: 9.99 USD\n" +
				"          billing_interval: 1 month\n")
			app, err := ParseApplicationYAML(raw)
			require.NoError(t, err)
			require.NoError(t, app.Validate())
		}
	})

	t.Run("one_time_consumable_still_allowed", func(t *testing.T) {
		raw := []byte("schema_version: 1\n" +
			"products:\n" +
			"  pack:\n" +
			"    display_name: Pack\n" +
			"    ownership: consumable\n" +
			"    prices:\n" +
			"      one_off:\n" +
			"        kind: fixed\n" +
			"        fixed:\n" +
			"          amount: 4.99 USD\n")
		app, err := ParseApplicationYAML(raw)
		require.NoError(t, err)
		require.NoError(t, app.Validate())
	})
}
