package merchantdocs

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A merchant document an earlier build stored with native amounts is
// rewritten to the written form, its other fields as they were; rewriting
// it again changes nothing.
func TestRewriteAmounts(t *testing.T) {
	native := []byte(`{"display_name":"Shop","stale_key":1,
		"balance_notices":{"due_amounts":[{"currency":"USD","amount":"5000000"}]}}`)
	out, changes, actions, err := RewriteDocument(native)
	require.NoError(t, err)
	require.Empty(t, actions)
	require.Contains(t, changes, `balance_notices.due_amounts[0].amount: "5000000" -> "5 USD"`)
	require.JSONEq(t, `{"display_name":"Shop","stale_key":1,
		"balance_notices":{"due_amounts":[{"amount":"5 USD"}]}}`, string(out))

	again, changes, _, err := RewriteDocument(out)
	require.NoError(t, err)
	require.Empty(t, changes)
	require.Equal(t, out, again)

	_, _, _, err = RewriteDocument([]byte(`{"balance_notices":{"low_amounts":[{"amount":"5000000"}]}}`))
	require.ErrorContains(t, err, "an amount names its currency", "an amount whose currency the document never named needs the operator")
}

func TestRewriteRetiredDomainNounKeys(t *testing.T) {
	legacy := []byte(`{"display_name":"Shop","currencies":[{"code":"GOLD","name":"Gold coins","scale":0}],"custodians":{"owned":{"kind":"basis_theory"}},"psps":{"nmi":{"rail":"nmi","custodian":"owned"}}}`)
	out, changes, actions, err := RewriteDocument(legacy)
	require.NoError(t, err)
	require.Empty(t, actions)
	require.NotEmpty(t, changes)
	require.JSONEq(t, `{"display_name":"Shop","pricing_units":[{"code":"GOLD","name":"Gold coins","scale":0}],"card_vaults":{"owned":{"kind":"basis_theory"}},"psps":{"nmi":{"rail":"nmi","card_vault":"owned"}}}`, string(out))

	// Rewriting again is a no-op.
	again, changes, _, err := RewriteDocument(out)
	require.NoError(t, err)
	require.Empty(t, changes)
	require.Equal(t, out, again)

	// Setting both old and new keys is refused explicitly rather than silently clobbering.
	_, _, _, err = RewriteDocument([]byte(`{"currencies":[],"pricing_units":[]}`))
	require.ErrorContains(t, err, "both currencies and pricing_units")

	// Vault PSP documents rewrite top-level custodian -> card_vault.
	pspOut, pspChanges, err := RewritePSPDocument([]byte(`{"rail":"nmi","custodian":"platform"}`))
	require.NoError(t, err)
	require.NotEmpty(t, pspChanges)
	require.JSONEq(t, `{"rail":"nmi","card_vault":"platform"}`, string(pspOut))

	pspAgain, pspChanges, err := RewritePSPDocument(pspOut)
	require.NoError(t, err)
	require.Empty(t, pspChanges)
	require.Equal(t, pspOut, pspAgain)

	_, _, err = RewritePSPDocument([]byte(`{"rail":"nmi","custodian":"platform","card_vault":"owned"}`))
	require.ErrorContains(t, err, "both custodian and card_vault")
}

func TestDocumentWalkerRefusesRemovedCardEntry(t *testing.T) {
	set := &Set{Ignored: map[string]string{}}
	var psp PSP
	err := set.decode("psps/nmi", documentWalker, []byte(`{"rail":"nmi","gateway_id":"gw-1","card_entry":"server"}`), &psp)
	require.Error(t, err)
	require.ErrorContains(t, err, "card_entry")
	require.ErrorContains(t, err, "pci_compliance: saq_d")
}

func TestRewriteCCBillPSPDocument(t *testing.T) {
	legacy := []byte(`{"rail":"ccbill","environment":"live","client_accnum":"945280","client_subacc":"0000","datalink_account_level":true,"secrets":{"salt":"s0","datalink_username":"u","datalink_password":"p"}}`)
	out, changes, err := RewritePSPDocument(legacy)
	require.NoError(t, err)
	require.NotEmpty(t, changes)
	require.JSONEq(t, `{"rail":"ccbill","environment":"live","client_accnum":"945280","subaccounts":["0000"],"default_subaccount":"0000","secrets":{"salt.0000":"s0","datalink_username":"u","datalink_password":"p"}}`, string(out))

	// Idempotent on second run.
	again, changes, err := RewritePSPDocument(out)
	require.NoError(t, err)
	require.Empty(t, changes)
	require.Equal(t, out, again)

	// Refuses both client_subacc and subaccounts.
	_, _, err = RewritePSPDocument([]byte(`{"rail":"ccbill","client_accnum":"945280","client_subacc":"0000","subaccounts":["0000"]}`))
	require.ErrorContains(t, err, "both client_subacc and subaccounts")
}

func TestPlanMerchantPSPRewritesMergesCCBillSubaccounts(t *testing.T) {
	doc0Raw := []byte(`{"rail":"ccbill","environment":"live","client_accnum":"945280","client_subacc":"0000","datalink_account_level":true,"secrets":{"salt":"salt-0","datalink_username":"dluser","datalink_password":"dlpass"}}`)
	doc1Raw := []byte(`{"rail":"ccbill","environment":"live","client_accnum":"945280","client_subacc":"0001","secrets":{"salt":"salt-1"}}`)
	orig0, _ := decodeTree(doc0Raw)
	rew0, _ := decodeTree(doc0Raw)
	ch0, err := rewritePSPTree(rew0, "")
	require.NoError(t, err)
	orig1, _ := decodeTree(doc1Raw)
	rew1, _ := decodeTree(doc1Raw)
	ch1, err := rewritePSPTree(rew1, "")
	require.NoError(t, err)

	plan := planMerchantPSPRewrites("m1", []pspRewriteCandidate{
		{key: "ccbill-alt", rel: "p/ccbill-alt", version: 2, orig: orig1, rewrote: rew1, changed: ch1},
		{key: "ccbill-main", rel: "p/ccbill-main", version: 3, orig: orig0, rewrote: rew0, changed: ch0},
	})
	require.Len(t, plan, 2)
	require.Equal(t, "m1/psps/ccbill-main", plan[0].Merchant)
	require.False(t, plan[0].deleteDoc)
	require.JSONEq(t, `{"rail":"ccbill","environment":"live","client_accnum":"945280","subaccounts":["0000","0001"],"default_subaccount":"0000","secrets":{"salt.0000":"salt-0","salt.0001":"salt-1","datalink_username":"dluser","datalink_password":"dlpass"}}`, string(plan[0].data))
	require.Equal(t, "m1/psps/ccbill-alt", plan[1].Merchant)
	require.True(t, plan[1].deleteDoc)
	require.Equal(t, "p/ccbill-main", plan[1].mergedInto)
}
