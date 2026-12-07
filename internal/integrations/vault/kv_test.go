package vault

import (
	"errors"
	"net/http"
	"testing"

	vaultapi "github.com/hashicorp/vault/api"
	"github.com/stretchr/testify/require"
)

func TestCredentialBackendErrorClassification(t *testing.T) {
	t.Run("403 maps to ErrPermissionDenied", func(t *testing.T) {
		err := credentialBackendError(&vaultapi.ResponseError{StatusCode: http.StatusForbidden})
		require.ErrorIs(t, err, ErrPermissionDenied)
		require.NotErrorIs(t, err, ErrUnavailable)
	})

	t.Run("503 sealed maps to ErrSealed", func(t *testing.T) {
		err := credentialBackendError(&vaultapi.ResponseError{
			StatusCode: http.StatusServiceUnavailable,
			Errors:     []string{"Vault is sealed"},
		})
		require.ErrorIs(t, err, ErrSealed)
		require.NotErrorIs(t, err, ErrUnavailable)
	})

	for _, status := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable} {
		t.Run("transient/"+http.StatusText(status), func(t *testing.T) {
			err := credentialBackendError(&vaultapi.ResponseError{StatusCode: status})
			require.ErrorIs(t, err, ErrUnavailable)
		})
	}

	t.Run("transport error maps to ErrUnavailable", func(t *testing.T) {
		err := credentialBackendError(errors.New("dial tcp: connection refused"))
		require.ErrorIs(t, err, ErrUnavailable)
	})

	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity} {
		t.Run("permanent_4xx/"+http.StatusText(status), func(t *testing.T) {
			raw := &vaultapi.ResponseError{StatusCode: status, Errors: []string{"bad request"}}
			err := credentialBackendError(raw)
			require.NotErrorIs(t, err, ErrUnavailable, "status %d must not map to ErrUnavailable", status)
			require.NotErrorIs(t, err, ErrPermissionDenied)
			require.ErrorIs(t, err, raw)
		})
	}
}
