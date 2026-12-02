//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// merchantConfigState is GET /v1/merchant/configuration as alpha's staff
// read it.
func merchantConfigState(t *testing.T, a *authorityWorld) map[string]any {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/merchant/configuration", a.alphaKey.Secret, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var state map[string]any
	require.NoError(t, json.Unmarshal(raw, &state))
	return state
}

func TestMerchantConfigEdits(t *testing.T) {
	t.Run("OR-J06-S143/day-settings-past-3650-days-are-refused-and-3650-is-accepted", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		for _, tc := range []struct {
			field   string
			invalid int
		}{
			{"arrears_grace_days", 3651},
			// Days past a time.Duration's range would wrap negative.
			{"reprice_notice_window_days", 200_000},
			{"delinquency_grace_days", 3651},
		} {
			patch := func(days int) map[string]any {
				if tc.field == "delinquency_grace_days" {
					return map[string]any{"billing_policies": []any{map[string]any{"name": "day-policy", tc.field: days}}}
				}
				return map[string]any{tc.field: days}
			}
			before := merchantConfigState(t, a)
			status, raw := a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, patch(tc.invalid))
			require.Equal(t, http.StatusBadRequest, status, "%s=%d: %s", tc.field, tc.invalid, raw)
			require.Contains(t, string(raw), `"code":"invalid_param"`)
			require.Contains(t, string(raw), tc.field)
			require.Equal(t, before, merchantConfigState(t, a), "a refused edit changes nothing")

			status, raw = a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, patch(3650))
			require.Equal(t, http.StatusOK, status, "%s=3650: %s", tc.field, raw)
			require.Contains(t, string(raw), `"`+tc.field+`":3650`)
		}
	})
}
