package handlers

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchants"
)

func TestRefusalDeletePSPConflict(t *testing.T) {
	refusal := Refusal(merchants.ErrPSPNotDeletable)
	require.NotNil(t, refusal)
	require.Equal(t, http.StatusConflict, refusal.HTTPStatus)
	require.Equal(t, billing.CodeResourceConflict, refusal.Code)
	require.Contains(t, refusal.Message, "archive it instead")
}
