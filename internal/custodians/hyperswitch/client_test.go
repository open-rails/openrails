package hyperswitch

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCallErrorClassification(t *testing.T) {
	newClient := func(t *testing.T, handler http.HandlerFunc) *Client {
		t.Helper()
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		c, err := NewClient(Config{
			BaseURL:    srv.URL,
			MerchantID: "m_1",
			ProfileID:  "p_1",
			APIKey:     "secret_key",
		})
		require.NoError(t, err)
		return c
	}

	cases := []struct {
		name           string
		method         string
		status         int
		body           string
		wantErr        error
		notUnavailable bool
	}{
		{name: "GET 408 unavailable", method: http.MethodGet, status: http.StatusRequestTimeout, wantErr: ErrUnavailable},
		{name: "GET 429 unavailable", method: http.MethodGet, status: http.StatusTooManyRequests, wantErr: ErrUnavailable},
		{name: "GET 500 unavailable", method: http.MethodGet, status: http.StatusInternalServerError, wantErr: ErrUnavailable},
		{name: "GET 503 unavailable", method: http.MethodGet, status: http.StatusServiceUnavailable, wantErr: ErrUnavailable},
		{name: "POST 408 unknown", method: http.MethodPost, status: http.StatusRequestTimeout, wantErr: ErrUnknown, notUnavailable: true},
		{name: "POST 500 unknown", method: http.MethodPost, status: http.StatusInternalServerError, wantErr: ErrUnknown, notUnavailable: true},
		{name: "GET 404 not found", method: http.MethodGet, status: http.StatusNotFound, wantErr: ErrNotFound, notUnavailable: true},
		{name: "GET 400 refused", method: http.MethodGet, status: http.StatusBadRequest, wantErr: ErrRefused, notUnavailable: true},
		{name: "GET 422 refused", method: http.MethodGet, status: http.StatusUnprocessableEntity, wantErr: ErrRefused, notUnavailable: true},
		{name: "GET 401 credential refused", method: http.MethodGet, status: http.StatusUnauthorized, wantErr: ErrCredentialRefused, notUnavailable: true},
		{name: "GET 403 credential refused", method: http.MethodGet, status: http.StatusForbidden, wantErr: ErrCredentialRefused, notUnavailable: true},
		{name: "GET invalid json binding", method: http.MethodGet, status: http.StatusOK, body: "{not-json", wantErr: ErrBinding, notUnavailable: true},
		{name: "POST invalid json unknown", method: http.MethodPost, status: http.StatusOK, body: "{not-json", wantErr: ErrUnknown, notUnavailable: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			var out map[string]any
			err := c.call(t.Context(), tc.method, "/v2/test", nil, &out)
			require.Error(t, err)
			require.True(t, errors.Is(err, tc.wantErr), "got %v, want %v", err, tc.wantErr)
			if tc.notUnavailable {
				require.False(t, errors.Is(err, ErrUnavailable), "error %v must not wrap ErrUnavailable", err)
			}
		})
	}
}

func TestDeleteMethodTreats404AsNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/proxy":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"contract":"openrails-nmi-form-v2","native_vault_delete_contract":"openrails-native-vault-delete-v1"}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v2/payment-methods/pm_gone":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodDelete && r.URL.Path == "/v2/payment-methods/pm_err":
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodDelete && r.URL.Path == "/v2/payment-methods/pm_ok":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"pm_ok"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{BaseURL: srv.URL, MerchantID: "m_1", ProfileID: "p_1", APIKey: "secret"})
	require.NoError(t, err)
	require.NoError(t, c.DeleteMethod(t.Context(), "pm_ok"))
	require.ErrorIs(t, c.DeleteMethod(t.Context(), "pm_gone"), ErrNotFound)
	require.ErrorIs(t, c.DeleteMethod(t.Context(), "pm_err"), ErrUnknown)
}
