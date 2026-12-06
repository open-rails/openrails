package handlers

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

func TestUpdateMerchantControlsRefusesRetiredRebillsHeld(t *testing.T) {
	call := func(contentType, body string) (int, api.ErrorResponse) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/v1/controls", strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		r := httprequest.New(slog.New(slog.DiscardHandler), rec, req, nil)
		UpdateMerchantControls(r)
		var out api.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		return rec.Code, out
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "true", body: `{"rebills_held":true,"reason":"hold renewals"}`},
		{name: "false", body: `{"writes":"full","rebills_held":false,"reason":"release renewals"}`},
		{name: "null", body: `{"rebills_held":null,"reason":"clear"}`},
		{name: "mixed_case", body: `{"Rebills_Held":true,"reason":"hold renewals"}`},
		{name: "upper_case", body: `{"REBILLS_HELD":false,"reason":"release renewals"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, out := call("application/json", tc.body)
			require.Equal(t, http.StatusBadRequest, status)
			require.Equal(t, billing.CodeInvalidParam, out.Error.Code)
			require.NotNil(t, out.Error.Param)
			require.Equal(t, "rebills_held", *out.Error.Param)
			require.Contains(t, out.Error.Message, "rebills_held was retired")
			require.Contains(t, out.Error.Message, `writes: "limited"`)
		})
	}

	t.Run("non-json content type still returns unsupported_media_type", func(t *testing.T) {
		status, out := call("text/plain", `{"rebills_held":true,"reason":"hold"}`)
		require.Equal(t, http.StatusUnsupportedMediaType, status)
		require.Equal(t, billing.CodeUnsupportedMediaType, out.Error.Code)
	})

	t.Run("valid payload without rebills_held reaches service check", func(t *testing.T) {
		status, out := call("application/json", `{"writes":"limited","reason":"hold automated renewals"}`)
		require.Equal(t, http.StatusInternalServerError, status)
		require.Equal(t, billing.CodeInternalError, out.Error.Code)
	})
}
