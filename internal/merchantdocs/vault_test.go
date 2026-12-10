package merchantdocs

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDocumentWalkerRefusesRemovedCardEntry(t *testing.T) {
	set := &Set{Ignored: map[string]string{}}
	var psp PSP
	err := set.decode("psps/nmi", documentWalker, []byte(`{"rail":"nmi","gateway_id":"gw-1","card_entry":"server"}`), &psp)
	require.Error(t, err)
	require.ErrorContains(t, err, "card_entry")
	require.ErrorContains(t, err, "pci_compliance: saq_d")
}

func TestMerchantWalkerRefusesPromotedRemovedKeys(t *testing.T) {
	for _, tc := range []struct {
		key  string
		body string
		want string
	}{
		{"card_vault", `{"display_name":"Shop","card_vault":"platform"}`, "psps.<key>.card_vault"},
		{"charge_psps", `{"display_name":"Shop","charge_psps":["stripe"]}`, "takes_new_payments"},
		{"rail_merchant_accounts", `{"display_name":"Shop","rail_merchant_accounts":{}}`, "renamed psps"},
		{"provider_accounts", `{"display_name":"Shop","provider_accounts":{}}`, "renamed psps"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			set := &Set{Ignored: map[string]string{}}
			var m Merchant
			err := set.decode("merchant", merchantWalker, []byte(tc.body), &m)
			require.Error(t, err)
			require.ErrorContains(t, err, tc.key)
			require.ErrorContains(t, err, tc.want)
			require.Empty(t, set.Ignored)
		})
	}
}

func TestDocumentWalkerRefusesRemovedCCBillKeys(t *testing.T) {
	t.Run("client_subacc", func(t *testing.T) {
		set := &Set{Ignored: map[string]string{}}
		var psp PSP
		err := set.decode("psps/ccbill", documentWalker, []byte(`{"rail":"ccbill","client_accnum":"945280","client_subacc":"0000"}`), &psp)
		require.Error(t, err)
		require.ErrorContains(t, err, "client_subacc")
		require.ErrorContains(t, err, "subaccounts")
		require.Empty(t, set.Ignored)
	})

	t.Run("datalink_account_level", func(t *testing.T) {
		set := &Set{Ignored: map[string]string{}}
		var psp PSP
		err := set.decode("psps/ccbill", documentWalker, []byte(`{"rail":"ccbill","client_accnum":"945280","subaccounts":["0000"],"default_subaccount":"0000","datalink_account_level":true}`), &psp)
		require.Error(t, err)
		require.ErrorContains(t, err, "datalink_account_level")
		require.ErrorContains(t, err, "account-level")
		require.Empty(t, set.Ignored)
	})
}
