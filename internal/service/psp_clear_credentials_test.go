package service

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
)

func TestClearedCredentialsPSPStatusTransitionsToNotConfigured(t *testing.T) {
	svc := &Service{rt: &app.Runtime{}}

	t.Run("missing required NMI security_key reports not_configured even after credentials_refused", func(t *testing.T) {
		status, reason := svc.pspStatus(billing.PSP{
			Rail:     billing.RailNMI,
			Archived: false,
			Armed:    false,
			Freshness: billing.PSPFreshness{
				Cause: billing.PSPCredentialsRefused,
			},
			Credentials: map[string]billing.PSPCredential{
				"security_key":           {Configured: false, Required: true},
				"webhook_signing_secret": {Configured: true, Required: false},
			},
		})
		require.Equal(t, billing.PSPStatusNotConfigured, status)
		require.NotNil(t, reason)
		require.Equal(t, "security_key", *reason)
	})

	t.Run("NMI with security_key configured and webhook_signing_secret unset reports active", func(t *testing.T) {
		status, reason := svc.pspStatus(billing.PSP{
			Rail:     billing.RailNMI,
			Archived: false,
			Armed:    true,
			Credentials: map[string]billing.PSPCredential{
				"security_key":           {Configured: true, Required: true},
				"webhook_signing_secret": {Configured: false, Required: false},
			},
		})
		require.Equal(t, billing.PSPStatusActive, status)
		require.Nil(t, reason)
	})

	t.Run("missing required Stripe secret_key reports not_configured", func(t *testing.T) {
		status, reason := svc.pspStatus(billing.PSP{
			Rail:     billing.RailStripe,
			Archived: false,
			Armed:    false,
			Credentials: map[string]billing.PSPCredential{
				"secret_key":             {Configured: false, Required: true},
				"webhook_signing_secret": {Configured: true, Required: true},
			},
		})
		require.Equal(t, billing.PSPStatusNotConfigured, status)
		require.NotNil(t, reason)
		require.Equal(t, "secret_key", *reason)
	})

	t.Run("missing required CCBill salt reports not_configured", func(t *testing.T) {
		status, reason := svc.pspStatus(billing.PSP{
			Rail:     billing.RailCCBill,
			Archived: false,
			Armed:    false,
			Credentials: map[string]billing.PSPCredential{
				"salt":              {Configured: false, Required: true},
				"datalink_username": {Configured: false, Required: false},
				"datalink_password": {Configured: false, Required: false},
			},
		})
		require.Equal(t, billing.PSPStatusNotConfigured, status)
		require.NotNil(t, reason)
		require.Equal(t, "salt", *reason)
	})
}
