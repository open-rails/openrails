package billing

// MerchantDocument is a merchant's configuration as a file or a manifest
// entry holds it: its slug and the configuration beside it.
// embedded.ParseMerchantDocument reads one.
type MerchantDocument struct {
	// Slug is the merchant's name. A manifest entry's is its key, and the
	// field is ignored there with a warning.
	Slug string `yaml:"slug,omitempty"`
	// Environment is the merchant book's money environment: live (the default)
	// or test. A live book accepts only live/mainnet PSPs; a test book accepts
	// only test/sandbox/devnet/testnet PSPs.
	Environment MerchantEnvironment `yaml:"environment,omitempty"`
	// DisplayName is the merchant's name as its customers see it.
	DisplayName string `yaml:"display_name"`
	// PSPs is the operator-declared PSP catalog: the merchant's payment
	// service providers, keyed by PSP key (e.g. nmi-primary).
	PSPs PSPs `yaml:"psps,omitempty"`
	// CardVaults is the operator-declared card vault catalog, keyed by
	// card vault key. A card vault holds the card; a PSP charges
	// it. Declared once here and referenced by every PSP whose gateway those
	// cards are charged through.
	CardVaults CardVaults `yaml:"card_vaults,omitempty"`
	// TaxProviders is the operator-declared external tax provider catalog,
	// keyed by tax provider key (for example "primary-tax").
	TaxProviders TaxProviders `yaml:"tax_providers,omitempty"`
	// ShippingProviders is the operator-declared external shipping provider
	// catalog, keyed by shipping provider key (for example "primary-shipping").
	ShippingProviders ShippingProviders `yaml:"shipping_providers,omitempty"`
	// MerchantSettings are the merchant's settings, beside display_name: the
	// same fields the configuration API reads and applies, validated the same
	// way. Omitted fields keep their stored values; a declared list replaces
	// the stored one.
	MerchantSettings `yaml:",inline"`
	// Messages is the merchant's messages document: which event types send
	// its customers a message. A document naming an unknown event type is
	// refused alone. Nil sends the defaults.
	Messages *MessageSettings `yaml:"messages,omitempty"`
	// Notifications are the merchant's notice endpoints: User Intelligence's
	// producer routes in the merchant's own applications, where its
	// customers' notices are published over HTTP, in every mode, by the
	// customer's issuer. A customer no endpoint takes is told through the
	// embedded host's Deps.Notifications when it addresses the customer,
	// else direct through Deps.Email.
	Notifications *NotificationsConfig `yaml:"notifications,omitempty"`
	// EventNotices is where the merchant's host is told its event log has new
	// facts. Nil tells no one; the host polls.
	EventNotices *EventNoticesConfig `yaml:"event_notices,omitempty"`
	// SourceDigest is a SHA-256 of the document as its source declared it,
	// before any build decoded it (ParseMerchantDocument sets it): replicas
	// of different builds reading one document agree on it. Clear it when
	// changing a parsed document in code.
	SourceDigest string `yaml:"-"`
}

// MerchantDeclaration declares one merchant of an engine's Config.Merchants:
// its document and what only the host's code sets.
type MerchantDeclaration struct {
	MerchantDocument `yaml:",inline"`
	// Issuer binds the credentials of one issuer to this merchant: every
	// request whose Identity names it as issuer (and one of Tenants, when
	// set), and whose credential is bound to no scope, acts on this merchant,
	// as its customer or its staff. It is the host's own auth's issuer (AuthKit's
	// Token.Issuer): an absolute https URL (http on a loopback host). Its
	// users are the merchant's own customers. A document never carries it,
	// since several hosts with their own issuers may share one. Empty binds by
	// scope only: a credential must be bound to the merchant's group
	// (authkit/auth Bound), whose id is the merchant's.
	Issuer string `yaml:"-"`
	// Tenants narrow Issuer to the users of those tenants: a credential acts
	// on this merchant only when its Identity's TenantID is one of them, each
	// a canonical UUID. One AuthKit signs every tenant's users as one issuer,
	// so merchants sharing an issuer each name their own tenants. New refuses
	// a tenant two merchants of one issuer name, and an issuer several
	// merchants declare where one names none. Empty takes every user of
	// Issuer.
	Tenants []string `yaml:"-"`
}

// NotificationsConfig is a merchant's notice endpoints: User Intelligence
// producer routes (POST {url}/notifications/{producer}), each batch signed
// per Standard Webhooks with its signing secret. A customer of an issuer
// Issuers names is published to that entry; any other customer to URL, the
// default, when set. A customer is addressed by its customer ID; the
// receiver delivers to the users it knows, by its own rules. A merchant
// several hosts share names each host's receiver by its issuer here.
// Operators are the inbox users told of the merchant's incidents, through
// the default endpoint.
type NotificationsConfig struct {
	// URL is the default endpoint, where the receiving host mounts its inbox
	// handler: https, or http on a loopback host. Empty is none.
	URL string `yaml:"url" json:"url"`
	// Producer is OpenRails' producer name in that inbox; empty is
	// "openrails".
	Producer string `yaml:"producer" json:"producer"`
	// Secrets are the default endpoint's credentials.
	Secrets NotificationsSecrets `yaml:"secrets" json:"secrets"`
	// Issuers are the endpoints of one issuer's customers each, matched
	// exactly against the customer's issuer.
	Issuers []NotificationsIssuer `yaml:"issuers,omitempty" json:"issuers,omitempty"`
	// Operators are the inbox user IDs (UUIDs) told of the merchant's
	// incidents; none tells no one.
	Operators []string `yaml:"operators,omitempty" json:"operators,omitempty"`
}

// NotificationsIssuer is the notice endpoint of one issuer's customers.
type NotificationsIssuer struct {
	// Issuer is the customers' issuer, as their tokens carry it.
	Issuer string `yaml:"issuer" json:"issuer"`
	// URL is where that host mounts its inbox handler: https, or http on a
	// loopback host.
	URL string `yaml:"url" json:"url"`
	// Producer is OpenRails' producer name in that inbox; empty is
	// "openrails".
	Producer string `yaml:"producer" json:"producer"`
	// Secrets are the endpoint's credentials.
	Secrets NotificationsSecrets `yaml:"secrets" json:"secrets"`
}

// NotificationsSecrets are a notice destination's credentials.
type NotificationsSecrets struct {
	// SigningSecret is shared with the receiving inbox: whsec_ and the base64
	// of 24-64 random bytes.
	SigningSecret string `yaml:"signing_secret" json:"signing_secret"`
}

// EventNoticesConfig is where a merchant's host is told that its event log
// has new facts: a POST signed per Standard Webhooks with SigningSecret,
// carrying only the log's position (EventNotice). The host then reads on from
// its cursor.
type EventNoticesConfig struct {
	// URL receives the notices: https, or http on a loopback host.
	URL string `yaml:"url" json:"url"`
	// Secrets are the destination's credentials.
	Secrets NotificationsSecrets `yaml:"secrets" json:"secrets"`
}

// PSPs are a merchant's declared PSPs by key.
type PSPs map[string]PSPConfig

// PSPConfig is one declared PSP: the merchant's account on a rail.
type PSPConfig struct {
	// Rail is the gateway kind: nmi, ccbill, stripe or solana.
	Rail Rail `yaml:"rail"`
	// Environment is the rail's own: nmi live | test | sandbox, stripe live |
	// test, ccbill live | sandbox, solana mainnet | devnet | testnet. Omitted
	// is the rail's real-money one. It is verified with the provider before
	// the PSP is used.
	Environment Environment `yaml:"environment,omitempty"`
	// AccountID is the card rails' own id for the account (NMI Gateway ID,
	// Stripe acct_…, CCBill clientAccnum-clientSubacc). A Solana PSP has none:
	// its account is its signer's public key.
	AccountID string `yaml:"account_id,omitempty"`
	Archived  bool   `yaml:"archived,omitempty"`
	// TakesNewPayments false keeps new checkouts off the PSP; its
	// subscriptions still renew, and refunds and webhooks still work. Absent
	// is on; a PSP added with CreatePSP starts off.
	TakesNewPayments *bool `yaml:"takes_new_payments,omitempty"`
	// CardVault (nmi, stripe) is where the PSP stores the cards it takes: a declared
	// card vault's key (merchants.<slug>.card_vaults.<key>) of its environment,
	// or PlatformCardVault, the deployment's hosted vault. "" = its own vault
	// (Stripe pm_, NMI customer vault), the common case. A key with no
	// matching card vault entry is a hard error, never an unarmed default.
	CardVault string            `yaml:"card_vault,omitempty"`
	Secrets   map[string]string `yaml:"secrets,omitempty"`
	// RetiringWebhookSecrets are rotated-out webhook signing secrets or tokens
	// in a file-based declaration; each verifies only until its ExpiresAt.
	RetiringWebhookSecrets []RetiringSecret `yaml:"retiring_webhook_secrets,omitempty"`
	// Settings are the rail's other non-secret fields (nmi tokenization_key,
	// stripe publishable_key, …), flat in a PSP document.
	Settings map[string]any `yaml:"settings,omitempty"`
}

// NewPayments reports whether the PSP takes new payments: absent is on.
func (p PSPConfig) NewPayments() bool { return p.TakesNewPayments == nil || *p.TakesNewPayments }

// CardVaults are a merchant's declared card vaults by key.
type CardVaults map[string]CardVaultDeclaration

// CardVaultDeclaration is one declared card vault: the merchant's account with a
// card vault vendor.
type CardVaultDeclaration struct {
	// Kind is the vendor: basis_theory or hyperswitch.
	Kind CardVaultKind `yaml:"kind"`
	// Environment is the tenant's money class: live (the default) or test.
	Environment Environment `yaml:"environment,omitempty"`
	// AccountID is the vault-native tenant identity (Basis Theory: the
	// tenant id). Operator-declared: there is no runtime lookup.
	AccountID string `yaml:"account_id,omitempty"`
	// Archived drains the card vault: instruments it holds stay chargeable, no
	// new arrangement may reference it.
	Archived bool `yaml:"archived,omitempty"`
	// Settings are the declared NON-secret knobs, validated against the kind's
	// registry: public_api_key, network_tokens.
	Settings map[string]any `yaml:"settings,omitempty"`
	// Secrets are the kind's credential slots (Basis Theory: api_key, the
	// private application key), named in-process
	// custodians/<kind>/<environment>/<account_id>/<key>.
	Secrets map[string]string `yaml:"secrets,omitempty"`
}

// TaxProviders are a merchant's declared external tax providers by key.
type TaxProviders map[string]TaxProviderDeclaration

// TaxProviderDeclaration is one declared external tax provider: the merchant's
// account with an external tax calculation and remittance provider.
type TaxProviderDeclaration struct {
	// Kind is the registered external tax provider driver (for example "http").
	Kind TaxProviderKind `yaml:"kind"`
	// Environment is the provider's money class: live (the default) or test.
	Environment Environment `yaml:"environment,omitempty"`
	// Active selects this provider for new tax calculations when tax.mode is
	// external. At most one non-archived provider may be active per merchant.
	Active bool `yaml:"active,omitempty"`
	// Archived stops new calculations on this key while retaining credentials
	// in Vault so historical Commit and Reverse jobs referencing this key still
	// succeed.
	Archived bool `yaml:"archived,omitempty"`
	// Settings are the declared non-secret knobs validated against the kind's
	// descriptor (for example endpoint_url).
	Settings map[string]any `yaml:"settings,omitempty"`
	// Secrets are the kind's write-only credential slots (for example api_key).
	Secrets map[string]string `yaml:"secrets,omitempty"`
}

// ShippingProviders are a merchant's declared external shipping providers by key.
type ShippingProviders map[string]ShippingProviderDeclaration

// ShippingProviderDeclaration is one declared external shipping provider: the
// merchant's account with an external shipping rate quoting provider.
type ShippingProviderDeclaration struct {
	// Kind is the registered external shipping provider driver.
	Kind ShippingProviderKind `yaml:"kind"`
	// Environment is the provider's money class: live (the default) or test.
	Environment Environment `yaml:"environment,omitempty"`
	// Active selects this provider for new shipping quotes when shipping.mode
	// is external. At most one non-archived provider may be active per merchant.
	Active bool `yaml:"active,omitempty"`
	// Archived stops new shipping quotes on this key while retaining the
	// configuration record in Vault.
	Archived bool `yaml:"archived,omitempty"`
	// Settings are the declared non-secret knobs validated against the kind's
	// descriptor.
	Settings map[string]any `yaml:"settings,omitempty"`
	// Secrets are the kind's write-only credential slots (for example api_key).
	Secrets map[string]string `yaml:"secrets,omitempty"`
}
