package customersessions

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func TestServiceValidation(t *testing.T) {
	svc := NewService(nil, nil, nil)
	mid := billing.MerchantID(uuid.New())
	cid := billing.CustomerID(uuid.New())

	t.Run("missing customer_id", func(t *testing.T) {
		_, err := svc.Create(t.Context(), mid, billing.CreateCustomerSessionParams{})
		var ae *apperr.Error
		require.True(t, errors.As(err, &ae))
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "customer_id", ae.Param)
	})

	t.Run("explicit empty scopes array rejected", func(t *testing.T) {
		var params billing.CreateCustomerSessionParams
		require.NoError(t, json.Unmarshal([]byte(`{"customer_id":"`+cid.String()+`","scopes":[]}`), &params))
		_, err := svc.Create(t.Context(), mid, params)
		var ae *apperr.Error
		require.True(t, errors.As(err, &ae))
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "scopes", ae.Param)
	})

	t.Run("omitted scopes passes validation to db layer", func(t *testing.T) {
		var params billing.CreateCustomerSessionParams
		require.NoError(t, json.Unmarshal([]byte(`{"customer_id":"`+cid.String()+`"}`), &params))
		_, err := svc.Create(t.Context(), mid, params)
		var ae *apperr.Error
		require.True(t, errors.As(err, &ae))
		require.Equal(t, http.StatusServiceUnavailable, ae.Status)
	})

	t.Run("read_only combined with portal", func(t *testing.T) {
		_, err := svc.Create(t.Context(), mid, billing.CreateCustomerSessionParams{
			CustomerID: cid,
			Scopes:     []billing.CustomerSessionScope{billing.CustomerSessionScopeReadOnly, billing.CustomerSessionScopePortal},
		})
		var ae *apperr.Error
		require.True(t, errors.As(err, &ae))
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "scopes", ae.Param)
	})

	t.Run("ttl below min", func(t *testing.T) {
		ttl := 59
		_, err := svc.Create(t.Context(), mid, billing.CreateCustomerSessionParams{
			CustomerID:       cid,
			ExpiresInSeconds: &ttl,
		})
		var ae *apperr.Error
		require.True(t, errors.As(err, &ae))
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "expires_in_seconds", ae.Param)
	})

	t.Run("ttl above max", func(t *testing.T) {
		ttl := 3601
		_, err := svc.Create(t.Context(), mid, billing.CreateCustomerSessionParams{
			CustomerID:       cid,
			ExpiresInSeconds: &ttl,
		})
		var ae *apperr.Error
		require.True(t, errors.As(err, &ae))
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "expires_in_seconds", ae.Param)
	})

	t.Run("zero id on revoke", func(t *testing.T) {
		_, err := svc.Revoke(t.Context(), mid, billing.CustomerSessionID{})
		var ae *apperr.Error
		require.True(t, errors.As(err, &ae))
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "id", ae.Param)
	})

	t.Run("unwired db returns service unavailable", func(t *testing.T) {
		_, err := svc.Revoke(t.Context(), mid, billing.CustomerSessionID(uuid.New()))
		var ae *apperr.Error
		require.True(t, errors.As(err, &ae))
		require.Equal(t, http.StatusServiceUnavailable, ae.Status)
		require.Equal(t, billing.CodeServiceUnavailable, ae.Code)
	})
}
