//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/stretchr/testify/require"
)

func TestCustomerProjectionContracts(t *testing.T) {
	t.Run("OR-J07-S05/merchant-customer-reads-survive-hosted-link-storage-transfer", func(t *testing.T) {
		var schema string
		// Its merchants declare CREDITS, which needs Vault-held configuration.
		vault := standaloneVault(t)
		w := newStandaloneWorld(t, func(settings map[string]any) {
			schema = settings["Schema"].(string)
			settings["VaultAddr"], settings["VaultToken"], settings["VaultMount"] = vault.Addr, vault.Token, vault.Mount
		})
		customer := w.Merchants["alpha"].CustomerID
		foreign := w.Merchants["beta"].CustomerID
		_, err := w.beta.Customers().Update(t.Context(), foreign, billing.UpdateCustomerParams{})
		require.NoError(t, err)
		settings := billing.UpdateCustomerParams{Reason: "credit line", CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: decUSD(5_000_000)}}}
		_, err = w.alpha.Customers().Update(t.Context(), customer, settings)
		require.NoError(t, err)
		_, err = w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: customer, Currency: walletUnit, Amount: decCredits(12_000_000),
			Source: "merchant", SourceID: "customer-read-transfer",
		}})
		require.NoError(t, err)
		before, err := w.alpha.Customers().Get(t.Context(), customer)
		require.NoError(t, err)
		require.Equal(t, customer, before.ID)
		require.Equal(t, settings.CreditLimits, before.Settings.CreditLimits)
		require.Len(t, before.CreditBalances, 2, "the CREDITS wallet and the USD account its credit line opened")
		require.Equal(t, decCredits(12_000_000), walletIn(t, before.CreditBalances, walletUnit).Balance)

		pool, err := pgxpool.New(t.Context(), os.Getenv("OPENRAILS_CRITICAL_DSN"))
		require.NoError(t, err)
		defer pool.Close()
		var absent bool
		err = pool.QueryRow(t.Context(), "SELECT to_regclass($1) IS NULL", schema+".customer_links").Scan(&absent)
		require.NoError(t, err)
		require.True(t, absent, "generic customer reads operate without hosted relationship storage")

		after, err := w.alpha.Customers().Get(t.Context(), customer)
		require.NoError(t, err, "ordinary billing reads must not depend on platform account-link storage")
		require.Equal(t, before.ID, after.ID)
		same(t, before.Contact, after.Contact)
		same(t, before.Settings, after.Settings)
		require.Equal(t, before.DefaultPaymentMethodID, after.DefaultPaymentMethodID)
		require.Len(t, after.CreditBalances, 2)
		require.Equal(t, decCredits(12_000_000), walletIn(t, after.CreditBalances, walletUnit).Balance)
		page, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), w.alpha, "ListCustomers", billing.CustomerListParams{IDs: []billing.CustomerID{customer, foreign}})
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Equal(t, customer, page.Items[0].ID)
		same(t, before.Settings, page.Items[0].Settings)
		require.Equal(t, decCredits(12_000_000), walletIn(t, page.Items[0].CreditBalances, walletUnit).Balance)
		_, err = w.beta.Customers().Get(t.Context(), customer)
		require.ErrorIs(t, err, billing.ErrNotFound)
		status, raw := w.request(t, http.MethodGet, "/v1/customers/"+customer.String(), w.Merchants["alpha"].Key, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var response map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &response))
		require.NotContains(t, response, "network", "the hosted projection is absent, not a nullable compatibility field")
	})
}

// walletIn is the wallet in currency of a customer's list.
func walletIn(t *testing.T, wallets []billing.CreditBalance, currency catalog.Currency) billing.CreditBalance {
	t.Helper()
	for _, w := range wallets {
		if w.Currency == currency {
			return w
		}
	}
	t.Fatalf("no %s wallet in %+v", currency, wallets)
	return billing.CreditBalance{}
}
