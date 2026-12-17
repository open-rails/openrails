package router

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
)

func TestTableHandlerSingleMatchPathValuesAndErrors(t *testing.T) {
	table := &Table{Log: slog.New(slog.DiscardHandler)}
	var gotID string
	var gotOrigWriter bool
	table.Handle("GET /v1/items/{id}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotID = r.PathValue("id")
		_, gotOrigWriter = w.(*httptest.ResponseRecorder)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	h := table.Handler()

	t.Run("matched route receives PathValue and original ResponseWriter", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/items/itm_42", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "ok", rec.Body.String())
		require.Equal(t, "itm_42", gotID)
		require.True(t, gotOrigWriter, "matched handler must see the unwrapped ResponseWriter")
	})

	t.Run("wrong method returns 405 method_not_allowed with Allow header", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/items/itm_42", nil))
		require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
		require.Contains(t, rec.Header().Get("Allow"), http.MethodGet)
		var out api.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		require.Equal(t, billing.CodeMethodNotAllowed, out.Error.Code)
	})

	t.Run("unknown path returns 404 route_not_found", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/missing", nil))
		require.Equal(t, http.StatusNotFound, rec.Code)
		var out api.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		require.Equal(t, billing.CodeRouteNotFound, out.Error.Code)
	})
}
