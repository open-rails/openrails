//go:build integration

package critical_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

// A standalone merchant's team holds the owner's role or a preset; each
// preset reaches the console's areas its title says, and no more.
func TestTeamRoles(t *testing.T) {
	t.Run("OR-J01-S60/a-merchants-preset-roles-reach-what-their-titles-say", func(t *testing.T) {
		w := newStandaloneWorld(t)
		keys := w.Merchants["alpha"].RoleKeys
		require.ElementsMatch(t, []string{"owner", "admin", "billing-manager", "support", "analyst", "developer"}, slices.Collect(maps.Keys(keys)),
			"the owner and the presets, and no other declared role")
		type areas struct {
			Admin, Catalog, Config, Pending billing.AccessLevel
			Metrics                         bool
		}
		reach := func(role string) areas {
			status, raw := w.request(t, http.MethodGet, "/v1/admin/access", keys[role], nil)
			require.Equal(t, http.StatusOK, status, "%s: %s", role, raw)
			var a billing.AdminAccess
			require.NoError(t, json.Unmarshal(raw, &a))
			return areas{a.Admin, a.Catalog, a.MerchantConfig, a.PendingActions, a.Metrics}
		}
		n, r, u := billing.AccessNone, billing.AccessRead, billing.AccessUpdate
		require.Equal(t, areas{u, u, u, u, true}, reach("owner"), "the server mounts every staff area")
		for role, want := range map[string]areas{
			// Everything but ownership.
			"admin": {u, u, u, u, true},
			// The catalog, customers and the decisions; not the merchant's
			// configuration.
			"billing-manager": {u, u, n, u, true},
			// Customers: refunds, cancellations, credits.
			"support": {u, r, n, r, false},
			// Every read.
			"analyst": {r, r, r, r, true},
			// Reads, and the integration's keys and programmatic routes.
			"developer": {r, r, r, r, true},
		} {
			require.Equal(t, want, reach(role), role)
		}
	})
}
