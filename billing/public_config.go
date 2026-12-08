package billing

import "github.com/open-rails/openrails/catalog"

// PublicConfig is what a browser needs to know about this deployment, at
// GET /v1/config: no credential, the same for every merchant. Every value
// is public by nature.
type PublicConfig struct {
	// Capabilities is what the mount serving the request serves.
	Capabilities Capabilities `json:"capabilities"`
	// Currencies is the scale registry behind every amount on the wire; a
	// merchant's own units are in its CustomerConfig.
	Currencies []catalog.CurrencyUnits `json:"currencies"`
	// Rails is the rail registry: each rail a PSP can be declared on, with
	// the credentials and settings it takes.
	Rails []RailDefinition `json:"rails"`
	// Captcha is the challenge to solve when a request answers 403
	// captcha_required; null when the deployment challenges nobody.
	Captcha *CaptchaConfig `json:"captcha"`
	// Usage is whether the deployment has the event store usage needs:
	// false answers usage, allowances and admissions with event_store_required.
	Usage bool `json:"usage"`
	// PublicURL is the deployment's externally reachable billing base URL
	// (excluding /v1), or omitted when unset.
	PublicURL string `json:"public_url,omitempty"`
}

// CustomerConfig is what a customer's browser needs to know about the
// merchant it pays, at GET /v1/me/config: the merchant its credential is
// bound to.
type CustomerConfig struct {
	// Payment is the merchant's browser payment setup.
	Payment PaymentConfig `json:"payment"`
	// Merchant is how the merchant presents itself to its customers.
	Merchant PublicMerchant `json:"merchant"`
	// ClientCountry is the customer's country as a trusted proxy reports it
	// (CF-IPCountry), or "": the billing country a card form preselects.
	ClientCountry string `json:"client_country"`
	// PricingUnits are the merchant's own units, in code order, each with its
	// symbol: the registry GET /v1/config serves holds no merchant's.
	PricingUnits []PricingUnit `json:"pricing_units"`
}

// PublicMerchant is the merchant as its customers see it: its name, and its
// logo and support page when its settings name https ones.
type PublicMerchant struct {
	DisplayName string              `json:"display_name"`
	Environment MerchantEnvironment `json:"environment"`
	LogoURL     *string             `json:"logo_url"`
	SupportURL  *string             `json:"support_url"`
	TermsURL    *string             `json:"terms_url"`
	PrivacyURL  *string             `json:"privacy_url"`
	// StatementDescriptor is the name card charges carry on statements.
	StatementDescriptor *string `json:"statement_descriptor"`
	// EmbedOrigins are the origins that may frame its embedded payment pages.
	EmbedOrigins []string `json:"embed_origins"`
	// NetworkEnabled is true only when deployment network profiles are enabled
	// and this merchant opts into customer_account_mode = "shared".
	NetworkEnabled bool `json:"network_enabled,omitempty"`
	// CustomerAccountMode is "shared" when deployment network profiles are
	// active for this merchant; omitted for isolated merchants.
	CustomerAccountMode CustomerAccountMode `json:"customer_account_mode,omitempty"`
}

// CaptchaConfig is how a browser solves the deployment's captcha: load
// ScriptURL, run the Provider's widget with SiteKey and Action, and resend
// the refused request with the token in the TokenHeader header.
type CaptchaConfig struct {
	Provider    string `json:"provider"`
	SiteKey     string `json:"site_key"`
	ScriptURL   string `json:"script_url"`
	Action      string `json:"action"`
	TokenHeader string `json:"token_header"`
}

// PaymentConfig is the merchant's browser-safe payment setup: its armed PSPs
// with the public values a browser needs to drive each one, and Solana's
// network and accepted tokens. It never contains merchant secrets.
type PaymentConfig struct {
	PSPs []PSPPaymentConfig `json:"psps"`
	// BillingFields are the billing details a new card's form asks for,
	// defaults filled in.
	BillingFields BillingFieldSettings `json:"billing_fields"`
	// Solana is the network and the tokens the merchant accepts when a Solana
	// PSP is armed, else null.
	Solana *SolanaPaymentConfig `json:"solana"`
}

// SolanaPaymentConfig is the merchant's public Solana acceptance policy.
type SolanaPaymentConfig struct {
	Network        string               `json:"network"`
	Chain          string               `json:"chain"`
	PreferredToken string               `json:"preferred_token"`
	Tokens         []SolanaPaymentToken `json:"tokens"`
}

// SolanaPaymentToken is one accepted SPL token.
type SolanaPaymentToken struct {
	Symbol            string `json:"symbol"`
	Name              string `json:"name"`
	Mint              string `json:"mint"`
	Decimals          int    `json:"decimals"`
	Preferred         bool   `json:"preferred"`
	RecurringEligible bool   `json:"recurring_eligible"`
}

// PSPPaymentConfig describes one armed PSP to a browser.
type PSPPaymentConfig struct {
	// PSPID is the public stable account selector used by saved-method setup.
	PSPID PSPID `json:"psp_id"`
	// Key is the PSP's key, the purchase payment.psp selector.
	Key string `json:"key"`
	// Rail is the gateway kind: nmi, ccbill, stripe or solana.
	Rail Rail `json:"rail"`
	// CardVault is the vault that holds the cards it takes: its own (the
	// PSP's rail, nmi or stripe), or the neutral vault whose page tokenizes it.
	CardVault   string `json:"card_vault"`
	DisplayName string `json:"display_name"`
	// Flow is how a browser drives this PSP: tokenize, card, elements, redirect
	// or wallet. card: the page posts the card to OpenRails, which forwards it
	// ephemerally to the gateway (requires deployment pci_compliance: saq_d).
	// elements: the page saves the card with the PSP's own fields and purchase
	// charges the saved card, with authentication in the page.
	Flow string `json:"flow"`
	// DirectCard is true when this deployment opts into pci_compliance: saq_d
	// and this non-custodial PSP supports ephemeral direct-card pass-through
	// (the frontend may submit the typed card field in addition to or instead
	// of Flow's tokenized flow).
	DirectCard bool `json:"direct_card,omitempty"`
	// Routed is true when new purchases and newly entered cards use this PSP:
	// it takes new payments and the merchant's PSP routing can pick it. Other
	// armed PSPs stay listed so their existing cards and agreements keep
	// working.
	Routed bool `json:"routed"`
	// Config holds whitelisted public values, such as a tokenization key.
	Config map[string]string `json:"config,omitempty"`
	// Status is PSPTemporarilyUnavailable when the PSP's credentials could not
	// be checked just now: it is listed without Config, and the document is
	// not cacheable. Empty is available. RetryAfter is in seconds.
	Status     PSPPaymentStatus `json:"status,omitempty"`
	RetryAfter int              `json:"retry_after,omitempty"`
}

// PSPPaymentStatus is an armed PSP's state for a browser; empty is available.
type PSPPaymentStatus string

// PSPTemporarilyUnavailable marks a PSP whose credentials could not be
// checked just now; retry after RetryAfter seconds.
const PSPTemporarilyUnavailable PSPPaymentStatus = "temporarily_unavailable"
