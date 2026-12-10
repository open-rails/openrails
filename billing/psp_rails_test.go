package billing

import (
	"slices"
	"testing"
)

func TestRailPSPConfigConversions(t *testing.T) {
	off := false

	nmi := NMIPSP{
		GatewayID:            "gw-1",
		Environment:          EnvironmentTest,
		TakesNewPayments:     &off,
		CardVault:            "bt",
		SecurityKey:          "sec-1",
		WebhookSigningSecret: "wh-1",
		TokenizationKey:      "tok-1",
		TokenizationURL:      "https://secure.nmi.com/token/Collect.js",
		DisputeRatioLimit:    "0.9%",
	}.PSPConfig()
	if nmi.Rail != RailNMI || nmi.AccountID != "gw-1" || nmi.Environment != EnvironmentTest || nmi.NewPayments() || nmi.CardVault != "bt" {
		t.Fatalf("unexpected NMI PSPConfig: %+v", nmi)
	}
	if nmi.Secrets["security_key"] != "sec-1" || nmi.Secrets["webhook_signing_secret"] != "wh-1" {
		t.Fatalf("unexpected NMI secrets: %+v", nmi.Secrets)
	}
	if nmi.Settings["tokenization_key"] != "tok-1" || nmi.Settings["tokenization_url"] != "https://secure.nmi.com/token/Collect.js" || nmi.Settings["dispute_ratio_limit"] != "0.9%" {
		t.Fatalf("unexpected NMI settings: %+v", nmi.Settings)
	}

	stripe := StripePSP{
		AccountID:                "acct_123",
		Environment:              EnvironmentTest,
		SecretKey:                "sk_test_123",
		WebhookSigningSecret:     "whsec_1",
		WebhookSigningSecretThin: "whsec_thin",
		PublishableKey:           "pk_test_123",
	}.PSPConfig()
	if stripe.Rail != RailStripe || stripe.AccountID != "acct_123" || stripe.Secrets["webhook_signing_secret_thin"] != "whsec_thin" || stripe.Settings["publishable_key"] != "pk_test_123" {
		t.Fatalf("unexpected Stripe PSPConfig: %+v", stripe)
	}

	ccbill := CCBillPSP{
		ClientAccnum:        " 945280 ",
		Subaccounts:         []string{"0000", "0001"},
		DefaultSubaccount:   "0001",
		Environment:         EnvironmentSandbox,
		Salts:               map[string]string{"0000": "salt-0", "0001": "salt-1"},
		DatalinkUsername:    "user",
		DatalinkPassword:    "pass",
		WebhookToken:        "tok",
		RequireWebhookToken: &off,
	}
	ccCfg := ccbill.PSPConfig()
	if ccCfg.Rail != RailCCBill || ccCfg.AccountID != "945280" || ccCfg.Secrets["salt.0001"] != "salt-1" || ccCfg.Secrets["datalink_username"] != "user" {
		t.Fatalf("unexpected CCBill PSPConfig: %+v", ccCfg)
	}
	if got, ok := ccCfg.Settings["subaccounts"].([]string); !ok || !slices.Equal(got, []string{"0000", "0001"}) {
		t.Fatalf("unexpected CCBill subaccounts: %#v", ccCfg.Settings["subaccounts"])
	}
	if ccCfg.Settings["require_webhook_token"] != false {
		t.Fatalf("expected require_webhook_token=false, got %#v", ccCfg.Settings["require_webhook_token"])
	}
	if !ccbill.IsSandbox() || ccbill.SaltFor("0000") != "salt-0" || ccbill.DefaultSalt() != "salt-1" {
		t.Fatalf("unexpected CCBill helpers: sandbox=%v salt0=%q default=%q", ccbill.IsSandbox(), ccbill.SaltFor("0000"), ccbill.DefaultSalt())
	}

	single := &CCBillPSP{Subaccounts: []string{"0000"}, Salts: map[string]string{"0000": "only"}}
	if single.IsSandbox() || single.DefaultSalt() != "only" {
		t.Fatalf("unexpected single-subaccount CCBill helpers")
	}

	solana := SolanaPSP{
		Environment: EnvironmentDevnet,
		Treasury:    "Treasury111",
		RPCURL:      "https://rpc.example.com",
	}.PSPConfig()
	if solana.Rail != RailSolana || solana.Environment != EnvironmentDevnet || solana.AccountID != "Treasury111" || solana.Secrets["rpc_url"] != "https://rpc.example.com" {
		t.Fatalf("unexpected Solana PSPConfig: %+v", solana)
	}
}
