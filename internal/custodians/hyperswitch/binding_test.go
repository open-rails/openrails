package hyperswitch_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/custodians"
	hscust "github.com/open-rails/openrails/internal/custodians/hyperswitch"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestBindingFreezer(t *testing.T) {
	adapter := hscust.New()

	raw, err := adapter.FreezeBinding(custodians.Credentials{
		Kind:          models.CustodianHyperSwitch,
		AccountID:     "merchant_hs_1",
		Settings:      map[string]any{custodians.SettingPublicAPIKey: "pk_hs", custodians.SettingProfileID: "pro_123"},
		DeploymentURL: "https://hs.example.com/",
	})
	require.NoError(t, err)
	require.NoError(t, adapter.ValidateBinding(raw))

	parsed, err := hscust.ParseBinding(raw)
	require.NoError(t, err)
	require.Equal(t, hscust.Binding{
		AccountID:  "merchant_hs_1",
		ProfileID:  "pro_123",
		APIBaseURL: "https://hs.example.com",
	}, parsed)

	// Trailing slash in frozen payload is non-canonical and rejected.
	require.ErrorIs(t, adapter.ValidateBinding(custodians.FrozenBinding(`{"account_id":"merchant_hs_1","profile_id":"pro_123","api_base_url":"https://hs.example.com/"}`)), custodians.ErrInvalidBinding)
	// Unknown field is rejected.
	require.ErrorIs(t, adapter.ValidateBinding(custodians.FrozenBinding(`{"account_id":"merchant_hs_1","profile_id":"pro_123","api_base_url":"https://hs.example.com","extra":"x"}`)), custodians.ErrInvalidBinding)
	// Empty binding is rejected.
	require.ErrorIs(t, adapter.ValidateBinding(nil), custodians.ErrInvalidBinding)
}
