package billing

import (
	"slices"
	"strings"
)

// The canonical per-rail PSP configuration structs: one struct per rail whose
// fields are the rail's slots, so a misspelled secret or setting fails to
// compile. Each field's psp tag names the declaration key it fills. PSPConfig
// returns the same value the YAML parses to; an empty field is an omitted key.
// Environment is the rail's own; omitted, it is the rail's real-money one
// (live, or Solana's mainnet).
//
// A slot tagged required is not checked here: as in YAML, a PSP declared
// without one exists but is not armed until the credential is supplied.

// NMIPSP is a PSP's configuration on the nmi rail.
type NMIPSP struct {
	// GatewayID is the NMI dashboard's Gateway ID: the PSP's account.
	GatewayID string `psp:"gateway_id"`
	// Environment is live (the default), test (a gateway account in test
	// mode) or sandbox (a sandbox.nmi.com account).
	Environment Environment `psp:"environment"`
	// Archived drains the PSP: its subscriptions stay, it takes no new work.
	Archived bool `psp:"archived"`
	// TakesNewPayments (absent: on) false keeps new checkouts off the PSP;
	// its subscriptions still renew.
	TakesNewPayments *bool `psp:"takes_new_payments"`
	// CardVault is where this PSP stores the cards it takes: a declared
	// card vault's key, or billing.PlatformCardVault for the deployment's
	// hosted vault; "" means NMI's customer vault.
	CardVault string `psp:"card_vault"`

	// SecurityKey is the gateway's private API key.
	SecurityKey string `psp:"secrets.security_key,required"`
	// WebhookSigningSecret verifies NMI's webhooks.
	WebhookSigningSecret string `psp:"secrets.webhook_signing_secret,required"`
	// RetiringWebhookSecrets are rotated-out webhook signing secrets; each verifies only until its ExpiresAt.
	RetiringWebhookSecrets []RetiringSecret `psp:"retiring_webhook_secrets"`

	// TokenizationKey is the public Collect.js key the browser's card fields use.
	TokenizationKey string `psp:"tokenization_key"`
	// TokenizationURL overrides the Collect.js script URL.
	TokenizationURL string `psp:"tokenization_url"`
	// DisputeRatioLimit is the acquirer's limit on chargebacks over settled
	// sales in a month, as a percentage ("0.9%"): monitored like a card
	// network's program. "" declares none.
	DisputeRatioLimit string `psp:"dispute_ratio_limit"`
}

// PSPConfig returns the declaration.
func (p NMIPSP) PSPConfig() PSPConfig {
	return PSPConfig{
		Rail: RailNMI, Environment: p.Environment, AccountID: p.GatewayID, Archived: p.Archived, TakesNewPayments: p.TakesNewPayments, CardVault: p.CardVault,
		Secrets: secretSlots(map[string]string{
			"security_key":           p.SecurityKey,
			"webhook_signing_secret": p.WebhookSigningSecret,
		}),
		RetiringWebhookSecrets: p.RetiringWebhookSecrets,
		Settings: settingSlots(map[string]any{
			"tokenization_key":    p.TokenizationKey,
			"tokenization_url":    p.TokenizationURL,
			"dispute_ratio_limit": p.DisputeRatioLimit,
		}),
	}
}

// StripePSP is a PSP's configuration on the stripe rail.
type StripePSP struct {
	// AccountID is the Stripe account, acct_….
	AccountID string `psp:"account_id"`
	// Environment is live (the default) or test, as the secret key's prefix
	// says.
	Environment Environment `psp:"environment"`
	// Archived drains the PSP: its subscriptions stay, it takes no new work.
	Archived bool `psp:"archived"`
	// TakesNewPayments (absent: on) false keeps new checkouts off the PSP;
	// its subscriptions still renew.
	TakesNewPayments *bool `psp:"takes_new_payments"`
	// CardVault is where this PSP stores the cards it takes: a declared
	// card vault's key, or billing.PlatformCardVault for the deployment's
	// hosted vault; "" means Stripe's own vault. Attaching a neutral vault
	// requires raw card data API access on the Stripe account.
	CardVault string `psp:"card_vault"`

	// SecretKey is the account's secret or restricted key.
	SecretKey string `psp:"secrets.secret_key,required"`
	// WebhookSigningSecret verifies the webhook endpoint's events.
	WebhookSigningSecret string `psp:"secrets.webhook_signing_secret,required"`
	// WebhookSigningSecretThin verifies the thin-event endpoint.
	WebhookSigningSecretThin string `psp:"secrets.webhook_signing_secret_thin"`
	// RetiringWebhookSecrets are rotated-out webhook signing secrets; each verifies only until its ExpiresAt.
	RetiringWebhookSecrets []RetiringSecret `psp:"retiring_webhook_secrets"`

	// PublishableKey (pk_…) enables embedded Elements; without it purchase
	// redirects to Stripe Checkout.
	PublishableKey string `psp:"publishable_key"`
	// DisputeRatioLimit is the acquirer's limit on chargebacks over settled
	// sales in a month, as a percentage ("0.9%"): monitored like a card
	// network's program. "" declares none.
	DisputeRatioLimit string `psp:"dispute_ratio_limit"`
}

// PSPConfig returns the declaration.
func (p StripePSP) PSPConfig() PSPConfig {
	return PSPConfig{
		Rail: RailStripe, Environment: p.Environment, AccountID: p.AccountID, Archived: p.Archived, TakesNewPayments: p.TakesNewPayments, CardVault: p.CardVault,
		Secrets: secretSlots(map[string]string{
			"secret_key":                  p.SecretKey,
			"webhook_signing_secret":      p.WebhookSigningSecret,
			"webhook_signing_secret_thin": p.WebhookSigningSecretThin,
		}),
		RetiringWebhookSecrets: p.RetiringWebhookSecrets,
		Settings: settingSlots(map[string]any{
			"publishable_key":     p.PublishableKey,
			"dispute_ratio_limit": p.DisputeRatioLimit,
		}),
	}
}

// CCBillPSP is a PSP's configuration on the ccbill rail.
type CCBillPSP struct {
	// ClientAccnum is the CCBill client account number, like 945280: the PSP's account.
	ClientAccnum string `psp:"client_accnum"`
	// Subaccounts are the CCBill subaccount numbers managed under this account, like 0000 and 0001.
	Subaccounts []string `psp:"subaccounts"`
	// DefaultSubaccount is the subaccount used for new FlexForm checkouts; omitted when Subaccounts has one entry.
	DefaultSubaccount string `psp:"default_subaccount"`
	// Environment is live (the default) or sandbox (CCBill's sandbox).
	Environment Environment `psp:"environment"`
	// Archived drains the PSP: its subscriptions stay, it takes no new work.
	Archived bool `psp:"archived"`
	// TakesNewPayments (absent: on) false keeps new checkouts off the PSP;
	// its subscriptions still renew.
	TakesNewPayments *bool `psp:"takes_new_payments"`

	// Salts maps subaccount numbers to their optional FlexForm salts, stored as secrets.salt.<subaccount>.
	Salts map[string]string `psp:"secrets.salt.<subaccount>"`
	// DatalinkUsername is the account-level (All subaccounts) DataLink user OpenRails reads transactions as.
	DatalinkUsername string `psp:"secrets.datalink_username"`
	// DatalinkPassword is the DataLink user's password.
	DatalinkPassword string `psp:"secrets.datalink_password"`
	// WebhookToken is the secret last segment of the webhook URL registered in
	// CCBill, /v1/webhooks/ccbill/{account_id}/{token}: 32 or more of
	// A-Z, a-z, 0-9, _ and -. Declared, a delivery without it is refused.
	WebhookToken string `psp:"secrets.webhook_token"`
	// RetiringWebhookSecrets are rotated-out webhook tokens; each verifies only until its ExpiresAt.
	RetiringWebhookSecrets []RetiringSecret `psp:"retiring_webhook_secrets"`
	// RequireWebhookToken false still accepts a delivery to the tokenless URL
	// while the URL in CCBill is changed; a wrong token is always refused.
	// Unset is true.
	RequireWebhookToken *bool `psp:"require_webhook_token"`
	// DisputeRatioLimit is the acquirer's limit on chargebacks over settled
	// sales in a month, as a percentage ("0.9%"): monitored like a card
	// network's program. "" declares none.
	DisputeRatioLimit string `psp:"dispute_ratio_limit"`
}

// PSPConfig returns the declaration.
func (p CCBillPSP) PSPConfig() PSPConfig {
	secrets := map[string]string{
		"datalink_username": p.DatalinkUsername,
		"datalink_password": p.DatalinkPassword,
		"webhook_token":     p.WebhookToken,
	}
	for subacc, salt := range p.Salts {
		subacc = strings.TrimSpace(subacc)
		if subacc != "" && salt != "" {
			secrets["salt."+subacc] = salt
		}
	}
	settings := map[string]any{
		"default_subaccount":    p.DefaultSubaccount,
		"require_webhook_token": optionalBool(p.RequireWebhookToken),
		"dispute_ratio_limit":   p.DisputeRatioLimit,
	}
	if len(p.Subaccounts) > 0 {
		settings["subaccounts"] = slices.Clone(p.Subaccounts)
	}
	return PSPConfig{
		Rail: RailCCBill, Environment: p.Environment, Archived: p.Archived, TakesNewPayments: p.TakesNewPayments,
		AccountID:              strings.TrimSpace(p.ClientAccnum),
		Secrets:                secretSlots(secrets),
		RetiringWebhookSecrets: p.RetiringWebhookSecrets,
		Settings:               settingSlots(settings),
	}
}

// IsSandbox reports whether this CCBill PSP targets CCBill's sandbox environment.
func (p *CCBillPSP) IsSandbox() bool {
	return p != nil && p.Environment == EnvironmentSandbox
}

// SaltFor returns the configured FlexForm salt for subacc, or "".
func (p *CCBillPSP) SaltFor(subacc string) string {
	if p == nil || len(p.Salts) == 0 {
		return ""
	}
	return strings.TrimSpace(p.Salts[strings.TrimSpace(subacc)])
}

// DefaultSalt returns the FlexForm salt for the default checkout subaccount, or "".
func (p *CCBillPSP) DefaultSalt() string {
	if p == nil {
		return ""
	}
	subacc := strings.TrimSpace(p.DefaultSubaccount)
	if subacc == "" && len(p.Subaccounts) == 1 {
		subacc = p.Subaccounts[0]
	}
	return p.SaltFor(subacc)
}

// SolanaPSP is a PSP's configuration on the solana rail: the merchant's
// treasury on the network its environment names. It holds no key: the
// deployment's cranker (Config.Solana.Crankers) publishes plans and pulls
// renewals into the treasury.
type SolanaPSP struct {
	// Environment is mainnet (the default), devnet or testnet.
	Environment Environment `psp:"environment"`
	// Archived drains the PSP: its subscriptions stay, it takes no new work.
	Archived bool `psp:"archived"`
	// TakesNewPayments (absent: on) false keeps new checkouts off the PSP;
	// its subscriptions still renew.
	TakesNewPayments *bool `psp:"takes_new_payments"`
	// Treasury is the Solana address every payment to the merchant lands in:
	// the PSP's identity.
	Treasury string `psp:"treasury"`
	// RPCURL is the PSP's own Solana JSON-RPC endpoint, tried before the
	// network's public one. A secret: its URL usually carries the provider's
	// key.
	RPCURL string `psp:"secrets.rpc_url"`
}

// PSPConfig returns the declaration.
func (p SolanaPSP) PSPConfig() PSPConfig {
	return PSPConfig{
		Rail: RailSolana, Environment: p.Environment, AccountID: p.Treasury, Archived: p.Archived, TakesNewPayments: p.TakesNewPayments,
		Secrets: secretSlots(map[string]string{"rpc_url": p.RPCURL}),
	}
}

// optionalBool is an unset flag as an omitted key.
func optionalBool(v *bool) any {
	if v == nil {
		return ""
	}
	return *v
}

func secretSlots(slots map[string]string) map[string]string {
	for key, value := range slots {
		if value == "" {
			delete(slots, key)
		}
	}
	if len(slots) == 0 {
		return nil
	}
	return slots
}

func settingSlots(slots map[string]any) map[string]any {
	for key, value := range slots {
		if m, isMap := value.(map[string]any); value == "" || isMap && m == nil {
			delete(slots, key)
		}
	}
	if len(slots) == 0 {
		return nil
	}
	return slots
}
