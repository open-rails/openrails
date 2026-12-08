package config

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

func TestValidatePSPMerchantEnvironment(t *testing.T) {
	t.Run("live merchant admits live card PSPs and mainnet Solana only", func(t *testing.T) {
		allowed := []struct {
			rail   string
			pspEnv string
		}{
			{"stripe", EnvironmentLive},
			{"stripe", ""},
			{"nmi", EnvironmentLive},
			{"nmi", ""},
			{"ccbill", EnvironmentLive},
			{"ccbill", ""},
			{"solana", EnvironmentMainnet},
			{"solana", ""},
		}
		for _, tc := range allowed {
			require.NoError(t, ValidatePSPMerchantEnvironment(billing.MerchantEnvironmentLive, tc.rail, tc.pspEnv), "%s/%s", tc.rail, tc.pspEnv)
			require.NoError(t, ValidatePSPMerchantEnvironment("", tc.rail, tc.pspEnv), "default live %s/%s", tc.rail, tc.pspEnv)
		}

		refused := []struct {
			rail   string
			pspEnv string
		}{
			{"stripe", EnvironmentTest},
			{"nmi", EnvironmentTest},
			{"nmi", EnvironmentSandbox},
			{"ccbill", EnvironmentSandbox},
			{"solana", EnvironmentDevnet},
			{"solana", EnvironmentTestnet},
		}
		for _, tc := range refused {
			err := ValidatePSPMerchantEnvironment(billing.MerchantEnvironmentLive, tc.rail, tc.pspEnv)
			require.Error(t, err, "live merchant must refuse %s/%s", tc.rail, tc.pspEnv)
		}
	})

	t.Run("test merchant admits test/sandbox card PSPs and devnet/testnet Solana only", func(t *testing.T) {
		allowed := []struct {
			rail   string
			pspEnv string
		}{
			{"stripe", EnvironmentTest},
			{"nmi", EnvironmentTest},
			{"nmi", EnvironmentSandbox},
			{"ccbill", EnvironmentSandbox},
			{"solana", EnvironmentDevnet},
			{"solana", EnvironmentTestnet},
		}
		for _, tc := range allowed {
			require.NoError(t, ValidatePSPMerchantEnvironment(billing.MerchantEnvironmentTest, tc.rail, tc.pspEnv), "%s/%s", tc.rail, tc.pspEnv)
		}

		refused := []struct {
			rail   string
			pspEnv string
		}{
			{"stripe", EnvironmentLive},
			{"stripe", ""},
			{"nmi", EnvironmentLive},
			{"nmi", ""},
			{"ccbill", EnvironmentLive},
			{"ccbill", ""},
			{"solana", EnvironmentMainnet},
			{"solana", ""},
		}
		for _, tc := range refused {
			err := ValidatePSPMerchantEnvironment(billing.MerchantEnvironmentTest, tc.rail, tc.pspEnv)
			require.Error(t, err, "test merchant must refuse %s/%s", tc.rail, tc.pspEnv)
		}
	})
}
