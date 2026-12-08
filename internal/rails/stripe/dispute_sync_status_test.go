package stripe

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

func TestFetcherReadDisputeByID(t *testing.T) {
	var paths []string
	_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/v1/disputes/dp_found":
			writeJSON(w, map[string]any{"id": "dp_found", "object": "dispute", "status": "won"})
		case "/v1/radar/early_fraud_warnings/issfr_found":
			writeJSON(w, map[string]any{"id": "issfr_found", "object": "radar.early_fraud_warning", "actionable": false})
		case "/v1/disputes/dp_missing":
			w.WriteHeader(http.StatusNotFound)
			writeJSON(w, map[string]any{"error": map[string]any{"code": "resource_missing", "message": "No such dispute"}})
		case "/v1/disputes/dp_error":
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]any{"error": map[string]any{"code": "internal_error", "message": "boom"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	fetcher := NewFetcher(key)
	fetcher.HTTPClient = factory.ReadOnlyClient(5 * time.Second)

	raw, found, err := fetcher.ReadDisputeByID(t.Context(), billing.DisputeChargeback, "dp_found")
	require.NoError(t, err)
	require.True(t, found)
	require.Contains(t, string(raw), `"dp_found"`)

	raw, found, err = fetcher.ReadDisputeByID(t.Context(), billing.DisputeFraudWarning, "issfr_found")
	require.NoError(t, err)
	require.True(t, found)
	require.Contains(t, string(raw), `"issfr_found"`)

	raw, found, err = fetcher.ReadDisputeByID(t.Context(), billing.DisputeChargeback, "dp_missing")
	require.NoError(t, err)
	require.False(t, found)
	require.Nil(t, raw)

	_, found, err = fetcher.ReadDisputeByID(t.Context(), billing.DisputeChargeback, "dp_error")
	require.Error(t, err)
	require.False(t, found)

	_, found, err = fetcher.ReadDisputeByID(t.Context(), billing.DisputeChargeback, "   ")
	require.NoError(t, err)
	require.False(t, found)

	require.Equal(t, []string{
		"/v1/disputes/dp_found",
		"/v1/radar/early_fraud_warnings/issfr_found",
		"/v1/disputes/dp_missing",
		"/v1/disputes/dp_error",
	}, paths)
}
