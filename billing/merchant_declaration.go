package billing

// MerchantDocument is a merchant's configuration as a file or a manifest
// entry holds it: its slug and the configuration beside it.
// openrails.ParseMerchantDocument reads one.
type MerchantDocument struct {
	// Slug is the merchant's name. A manifest entry's is its key, and the
	// field is ignored there with a warning.
	Slug string `yaml:"slug,omitempty"`
	// DisplayName is the merchant's name as its customers see it.
	DisplayName string `yaml:"display_name"`
	// PSPs is the operator-declared PSP catalog: the merchant's payment
	// service providers, keyed by PSP key (e.g. mobius).
	PSPs PSPs `yaml:"psps,omitempty"`
	// Custodians is the operator-declared custodian catalog, keyed by
	// custodian key. A custodian holds the card; a PSP charges
	// it. Declared once here and referenced by every PSP whose gateway those
	// cards are charged through.
	Custodians Custodians `yaml:"custodians,omitempty"`
	// MerchantSettings are the merchant's settings, beside display_name: the
	// same fields the configuration API reads and applies, validated the same
	// way. Omitted fields keep their stored values; a declared list replaces
	// the stored one.
	MerchantSettings `yaml:",inline"`
	// AlertWebhooks are where the merchant's operational alerts are posted.
	AlertWebhooks []AlertWebhookConfig `yaml:"alert_webhooks,omitempty"`
	// Messages is the merchant's messages document: which event types send
	// its customers a message, and its own templates. A document whose
	// templates do not render is refused alone. Nil sends the defaults.
	Messages *MessageSettings `yaml:"messages,omitempty"`
	// Notifications is where the merchant's customers' account-inbox notices
	// go: an inbox reached over HTTP. An embedded host's Deps.Notifications
	// for the merchant takes precedence. Nil sends none.
	Notifications *NotificationsConfig `yaml:"notifications,omitempty"`
	// EventNotices is where the merchant's host is told its event log has new
	// facts. Nil tells no one; the host polls.
	EventNotices *EventNoticesConfig `yaml:"event_notices,omitempty"`
	// Secrets are the merchant's own credentials.
	Secrets MerchantSecrets `yaml:"secrets,omitempty"`
}

// MerchantDeclaration declares one merchant of an engine's Config.Merchants:
// its document and what only the host's code sets.
type MerchantDeclaration struct {
	MerchantDocument `yaml:",inline"`
	// Issuer binds the credentials of one issuer to this merchant: every
	// request whose Identity names it as issuer, and whose credential is
	// bound to no scope, acts on this merchant, as its customer or its
	// staff. It is the host's own auth's issuer (AuthKit's Token.Issuer)
	// where the host serves this one merchant with it: an absolute https URL
	// (http on a loopback host), declared by one merchant of an engine at
	// most. Its users are the merchant's own customers. A document never
	// carries it, since several hosts with their own issuers may share one.
	// Empty binds by scope only: a credential must be bound to the merchant's
	// group (authkit/auth Bound), whose id is the merchant's.
	Issuer string `yaml:"-"`
	// Binding selects an already adopted merchant by immutable ID and tenant.
	// Nil provisions the merchant by its slug.
	Binding *MerchantBinding `yaml:"-"`
}

// AlertWebhookConfig is one destination for the merchant's operational
// alerts. Its URL is a credential.
type AlertWebhookConfig struct {
	// Name labels the webhook in the merchant's configuration.
	Name string `yaml:"name,omitempty"`
	// URL is where alerts are posted; it is a credential.
	URL string `yaml:"url"`
	// Format is generic (the default), discord or slack.
	Format AlertWebhookFormat `yaml:"format,omitempty"`
	// Enabled defaults to true.
	Enabled *bool `yaml:"enabled,omitempty"`
}

// NotificationsConfig is a merchant's customer-notice destination: a User
// Intelligence inbox's producer route, each delivery signed per Standard
// Webhooks with its signing secret. Every customer of the merchant is
// addressed by its customer ID; the inbox delivers to the users it knows.
type NotificationsConfig struct {
	// URL is where the receiving host mounts its inbox handler: https, or
	// http on a loopback host.
	URL string `yaml:"url" json:"url"`
	// Producer is OpenRails' producer name in that inbox.
	Producer string `yaml:"producer" json:"producer"`
	// Secrets are the destination's credentials.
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

// MerchantSecrets are a merchant's own credentials, kept out of version
// control like a PSP's.
type MerchantSecrets struct {
	// SCIMToken is a provisioning token (at least 32 characters) the
	// merchant's directory presents at /v1/app/scim/v2, served only to an
	// embedded host without Deps.UserInfo. A deployment that reads its host's
	// directory refuses the declaration. OpenRails keeps its hash as
	// the merchant's declared token, replaced when this changes and removed
	// when it is removed. A token another merchant holds refuses this
	// merchant's document.
	SCIMToken string `yaml:"scim_token,omitempty"`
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
	// Custodian (nmi) is where the PSP stores the cards it takes: a declared
	// custodian's key (merchants.<slug>.custodians.<key>) of its environment,
	// or PlatformCustodian, the deployment's hosted vault. "" = its own vault
	// (Stripe pm_, NMI customer vault), the common case. A key with no
	// matching custodian entry is a hard error, never an unarmed default.
	Custodian string            `yaml:"custodian,omitempty"`
	Secrets   map[string]string `yaml:"secrets,omitempty"`
	// Settings are the rail's other non-secret fields (nmi tokenization_key,
	// stripe publishable_key, …), flat in a PSP document.
	Settings map[string]any `yaml:"settings,omitempty"`
}

// NewPayments reports whether the PSP takes new payments: absent is on.
func (p PSPConfig) NewPayments() bool { return p.TakesNewPayments == nil || *p.TakesNewPayments }

// Custodians are a merchant's declared custodians by key.
type Custodians map[string]CustodianConfig

// CustodianConfig is one declared custodian: the merchant's account with a
// card custodian.
type CustodianConfig struct {
	// Kind is the vendor: basis_theory or hyperswitch.
	Kind CardVaultKind `yaml:"kind"`
	// Environment is the tenant's money class: live (the default) or test.
	Environment Environment `yaml:"environment,omitempty"`
	// AccountID is the custodian-native tenant identity (Basis Theory: the
	// tenant id). Operator-declared: there is no runtime lookup.
	AccountID string `yaml:"account_id,omitempty"`
	// Archived drains the custodian: instruments it holds stay chargeable, no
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
