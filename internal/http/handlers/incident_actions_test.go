package handlers

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/incidents"
)

func TestIncidentActionWeight(t *testing.T) {
	require.Equal(t, int64(1), incidentActionWeight(billing.IncidentActionParams{}))
	require.Equal(t, int64(1), incidentActionWeight(billing.IncidentActionParams{Items: []string{"a"}}))
	require.Equal(t, int64(5), incidentActionWeight(billing.IncidentActionParams{Items: []string{"a", "b", "c", "d", "e"}}))
	over := make([]string, billing.MaxBatchItems+50)
	for i := range over {
		over[i] = "k"
	}
	require.Equal(t, int64(billing.MaxBatchItems), incidentActionWeight(billing.IncidentActionParams{Items: over}))
}

func TestActOnIncidentHTTPValidation(t *testing.T) {
	noopRoot := func(*httprequest.Request) error { return nil }
	noopPerm := func(*httprequest.Request, billing.Permission, billing.Permission) error { return nil }
	noopStaff := func(*httprequest.Request, string, int64) error { return nil }

	call := func(id, action, body string) (int, api.ErrorResponse) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/merchant/incidents/"+id+"/actions/"+action, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.SetPathValue("id", id)
		req.SetPathValue("action", action)
		r := httprequest.New(slog.New(slog.DiscardHandler), rec, req, nil)
		ActOnIncident(noopRoot, noopPerm, noopStaff)(r)
		var out api.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		return rec.Code, out
	}

	incID := billing.IncidentID(uuid.New()).String()

	t.Run("missing reason returns invalid_param", func(t *testing.T) {
		status, out := call(incID, string(incidents.ActionRefundCharge), `{"reason":"   "}`)
		require.Equal(t, http.StatusBadRequest, status)
		require.Equal(t, billing.CodeInvalidParam, out.Error.Code)
		require.NotNil(t, out.Error.Param)
		require.Equal(t, "reason", *out.Error.Param)
	})

	t.Run("overlong reason returns invalid_param", func(t *testing.T) {
		status, out := call(incID, string(incidents.ActionRefundCharge), `{"reason":"`+strings.Repeat("a", 1025)+`"}`)
		require.Equal(t, http.StatusBadRequest, status)
		require.Equal(t, billing.CodeInvalidParam, out.Error.Code)
		require.NotNil(t, out.Error.Param)
		require.Equal(t, "reason", *out.Error.Param)
	})

	t.Run("invalid incident id returns invalid_param", func(t *testing.T) {
		status, out := call("not-an-id", string(incidents.ActionRefundCharge), `{"reason":"refund duplicate"}`)
		require.Equal(t, http.StatusBadRequest, status)
		require.Equal(t, billing.CodeInvalidParam, out.Error.Code)
	})

	t.Run("nil runtime returns service_unavailable", func(t *testing.T) {
		status, out := call(incID, string(incidents.ActionRefundCharge), `{"reason":"refund duplicate"}`)
		require.Equal(t, http.StatusServiceUnavailable, status)
		require.Equal(t, billing.CodeServiceUnavailable, out.Error.Code)
	})

	t.Run("grant_access route limit mapping preserved", func(t *testing.T) {
		require.Equal(t, "POST /v1/admin/product-access", IncidentActionRoutes[incidents.ActionGrantAccess])
	})
}
