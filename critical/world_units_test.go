//go:build integration

package critical_test

import (
	"os"
	"slices"
	"testing"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/stretchr/testify/require"
)

// Wallets hold only a merchant's declared units, and scenarios fund theirs in
// walletUnit: every world the harness builds declares it for alpha and beta,
// wherever their configuration lives (a file, Vault, the server fixture's
// either), and a restore declares it for the restored merchant.
func TestWorldsDeclareTheWalletUnit(t *testing.T) {
	declares := func(t *testing.T, clients ...*openrails.Client) {
		t.Helper()
		for _, client := range clients {
			served, err := client.Merchant().Get(t.Context())
			require.NoError(t, err)
			require.True(t, slices.ContainsFunc(served.Currencies, func(u billing.MerchantCurrency) bool { return u.Code == walletUnit }),
				"%s serves %s: %+v", client.MerchantID(), walletUnit, served.Currencies)
		}
	}
	t.Run("file", func(t *testing.T) {
		w := newWorld(t)
		declares(t, w.alpha, w.beta)
	})
	t.Run("vault-slug-only-declarations", func(t *testing.T) {
		t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
		t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
		vault := vaulttest.New(t)
		w := newWorld(t, func(w *world) {
			w.cfg.Vault = vault.Config()
			w.deps.Vault = vault.Client()
			for i := range w.cfg.Merchants {
				w.cfg.Merchants[i].MerchantDocument = billing.MerchantDocument{Slug: w.cfg.Merchants[i].Slug}
			}
		})
		declares(t, w.alpha, w.beta)
	})
	t.Run("authority", func(t *testing.T) {
		a := newAuthorityWorld(t)
		declares(t, a.alpha, a.beta, a.alphaRemote, a.betaRemote)
	})
	t.Run("payment", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		declares(t, a.alpha, a.beta)
	})
	t.Run("psp", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		declares(t, a.alpha, a.beta, a.alphaRemote)
	})
	t.Run("nmi", func(t *testing.T) {
		a, _ := newNMIWorld(t)
		declares(t, a.alpha, a.beta)
	})
	t.Run("account-class", func(t *testing.T) {
		a := newAccountClassWorld(t, nil, nil)
		declares(t, a.alpha, a.beta)
	})
	t.Run("modes", func(t *testing.T) {
		m := newModesWorld(t)
		declares(t, m.a.alpha, m.a.beta)
	})
	t.Run("units", func(t *testing.T) {
		s, _ := unitPaymentWorld(t)
		declares(t, s.a.alpha, s.a.beta)
	})
	t.Run("solana", func(t *testing.T) {
		s := newSolanaWorld(t, false)
		declares(t, s.alpha, s.beta)
	})
	t.Run("server-fixture", func(t *testing.T) {
		s := newStandaloneWorld(t)
		declares(t, s.alpha, s.beta)
	})
	t.Run("server-fixture-vault", func(t *testing.T) {
		vault := standaloneVault(t)
		s := newStandaloneWorld(t, func(settings map[string]any) {
			settings["VaultAddr"], settings["VaultToken"], settings["VaultMount"] = vault.Addr, vault.Token, vault.Mount
		})
		declares(t, s.alpha, s.beta)
	})
	t.Run("archive-target", func(t *testing.T) {
		source := newWorld(t)
		target, restored := restoreArchive(t, source, archiveBytes(t, source.alpha))
		declares(t, restored, target.alpha, target.beta)
	})
}
