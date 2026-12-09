package billing

import (
	"reflect"
	"strings"
)

// PCICompliance is the deployment's PCI DSS compliance level: whether this
// OpenRails server stays out of raw-PAN scope (saq_a, the default) or may
// accept raw card fields and pass them straight through to a gateway (saq_d).
type PCICompliance string

const (
	// PCIComplianceSAQA keeps OpenRails out of raw-PAN scope (the default):
	// browsers tokenize directly with the gateway or custodian, and any
	// request carrying a typed card field is refused with
	// 403 direct_card_not_enabled.
	PCIComplianceSAQA PCICompliance = "saq_a"
	// PCIComplianceSAQD opts the deployment into ephemeral direct-card
	// pass-through on gateways that support server-side card submission (NMI
	// non-custodial); raw PAN and CVV are never persisted or logged.
	PCIComplianceSAQD PCICompliance = "saq_d"
)

// Config is the engine's settings: plain data, as embedded.New takes them
// and as the standalone server's file spells them (the yaml keys).
// Everything that reaches outside the process is in embedded.Deps. Whether
// money is real is each PSP's declared environment, never the deployment's;
// how much OpenRails may write to providers, and whether the charges it
// initiates wait, are each merchant's controls.
// A field left zero takes DefaultConfig's value (WithDefaults).
type Config struct {
	// Database names the Postgres schemas New creates or upgrades, or only
	// checks.
	Database DatabaseConfig `yaml:"database"`
	// ClickHouse names the database of the event store, Deps.ClickHouse. The
	// standalone server takes it from clickhouse.url's path. Set in code.
	ClickHouse ClickHouseConfig `yaml:"-"`
	// Merchants declares the merchants an embedded engine provisions on
	// start; none leaves that to run time (a standalone server's are
	// provisioned through its API). A slug declared twice provisions neither
	// entry. Without a Vault KV mount a declaration is the merchant's
	// configuration, read-only; with one Vault serves it, and a declaration
	// naming configuration beside its slug is ignored and reported. A request
	// acts on the merchant its credential is bound to: see
	// MerchantDeclaration.Issuer. Set in code.
	Merchants []MerchantDeclaration `yaml:"-"`

	// PublicURL is where browsers and PSPs reach billing: the external billing
	// mount, excluding /v1. Provider callbacks and customer billing links are
	// built on it.
	PublicURL string `yaml:"public_url"`
	// TrustedProxies are the CIDRs whose X-Forwarded-For is trusted when
	// resolving a client's address. Empty trusts none: the socket peer is the
	// client.
	TrustedProxies []string `yaml:"trusted_proxies"`
	// OutboundIPs are the deployment's static egress IP addresses or CIDRs
	// displayed to operators and merchants configuring provider IP allowlists
	// (such as CCBill DataLink).
	OutboundIPs []string `yaml:"outbound_ips"`
	// CheckoutOrigin is needed only to serve OpenRails's own hosted pay page:
	// the separate origin (https://pay.example.com) where /pay/<invoice> is
	// served from Deps.CheckoutAssets; leave it empty when you use the
	// embedded checkout or your own card form, and pay URLs then answer
	// pay_url_unavailable. It is an origin of its own, apart from
	// PublicURL and every declared Issuer; one that is not is
	// refused and reported.
	CheckoutOrigin string `yaml:"checkout_origin"`

	// RateLimits are the per-bucket request limits.
	RateLimits RateLimitsConfig `yaml:"rate_limits"`
	// Captcha challenges a client that keeps hitting a rate limit; it is on
	// when both its keys are set.
	Captcha CaptchaAccount `yaml:"captcha"`

	// Vault names the mounts of Deps.Vault, which turns Vault on: a KV mount
	// makes Vault hold merchant configuration.
	Vault VaultConfig `yaml:"vault"`
	// CardVault is the operator's hosted card vault, on when any field is
	// set; unset, no PSP can store its cards in it.
	CardVault CardVaultConfig `yaml:"card_vault"`
	// HyperSwitch is the host's trusted HyperSwitch deployment, on when any
	// field is set.
	HyperSwitch HyperSwitchConfig `yaml:"hyperswitch"`
	// Solana is the deployment's Solana configuration: its crankers.
	Solana SolanaConfig `yaml:"solana"`
	// PCICompliance is the deployment's PCI compliance level: saq_a (the
	// default, raw card input refused) or saq_d (enables ephemeral direct-card
	// pass-through on supported non-custodial card gateways).
	PCICompliance PCICompliance `yaml:"pci_compliance"`
	// Network configures the opt-in deployment-global customer profile layer
	// ("Shop Pay" model) in <database.schema>_network. Off by default.
	Network NetworkConfig `yaml:"network"`
	// ReadCache overrides how long the engine's handles serve catalog and
	// configuration reads from memory. Set in code: the standalone server
	// reads through no handle.
	ReadCache ReadCache `yaml:"-"`
}

// DatabaseConfig names the Postgres schema OpenRails keeps its tables in.
// The role of the pool New runs with owns every object in it and in River's
// schema beside it, Schema plus "_river", where OpenRails' own queue runs:
// one queue per billing database, shared by every process running OpenRails
// on it.
type DatabaseConfig struct {
	// Schema holds OpenRails' tables: a plain identifier.
	Schema string `yaml:"schema"`
	// SkipMigrations makes New check the schemas and apply nothing: a
	// migration missing, or recorded with other content, is
	// ErrMigrationsRequired. Run embedded.Migrate (and MigrateClickHouse)
	// first.
	SkipMigrations bool `yaml:"skip_migrations"`
}

// ClickHouseConfig names the ClickHouse database the event store keeps its
// tables in. New creates or upgrades it, as embedded.MigrateClickHouse does;
// with Database.SkipMigrations it only checks it.
type ClickHouseConfig struct {
	// Database holds the event store's tables.
	Database string `yaml:"-"`
	// EventsKeptDays is how long raw usage events are kept after ingestion
	// (7 by default, 3 at least): what reads by invoker reach back to, how
	// long an event sent again counts once, and how long a gate's resend is
	// accepted (a day less). The rollups that meter, allowance, price and
	// chart usage are kept regardless.
	EventsKeptDays int `yaml:"-"`
}

// RateLimitsConfig is each bucket's request limit. A bucket left nil takes
// DefaultConfig's; RequestsPerMinute 0 does not limit it, so a host that
// fronts billing with its own limiter sets every bucket to 0. Other routes
// are never limited (a per-address ceiling belongs to the proxy in front of
// OpenRails). Counting is per one-minute window, bucket and subject (the
// client address, plus the user when authenticated); any subject tripping
// refuses the request with 429. In-process Client calls count nothing. The
// client address is the socket peer unless TrustedProxies lists the proxy.
type RateLimitsConfig struct {
	// Purchase limits buying: checkout and paying an invoice, kept tight to
	// deter card testing.
	Purchase *RateLimit `yaml:"purchase"`
	// Payment limits a customer's payment-method routes, where cards are
	// added.
	Payment *RateLimit `yaml:"payment"`
	// Subscribe limits a customer's subscription changes.
	Subscribe *RateLimit `yaml:"subscribe"`
	// Webhook limits provider callbacks, which share their rail's source
	// addresses: a DoS floor that must absorb rebill runs.
	Webhook *RateLimit `yaml:"webhook"`
}

// RateLimit is one bucket's limit over a fixed one-minute window; 0 does not
// limit it.
type RateLimit struct {
	RequestsPerMinute int `yaml:"requests_per_minute"`
}

// CaptchaAccount is the deployment's captcha account. Setting both keys
// enables the challenge, which is asked only of a client that keeps hitting a
// rate limit on purchase, payment methods or subscriptions. CaptchaConfig is
// what a browser is told about it.
type CaptchaAccount struct {
	// Provider is "turnstile", "recaptcha-v3" or "hcaptcha".
	Provider string `yaml:"provider"`
	// SiteKey is the account's public key, which the browser's widget loads.
	SiteKey string `yaml:"site_key"`
	// SecretKey is the account's secret, which verifies a solved challenge.
	SecretKey string `yaml:"secret_key"`
}

// VaultConfig names the mounts OpenRails uses on Deps.Vault. A KV mount
// makes Vault hold merchant configuration; CardVault.KVMount can read card
// credentials separately.
type VaultConfig struct {
	// KVMount is the KV v2 mount merchant configuration lives in, under
	// ScopePrefix. Empty: Config.Merchants holds it.
	KVMount string `yaml:"kv_mount"`
	// ScopePrefix is the path under KVMount.
	ScopePrefix string `yaml:"scope_prefix"`
	// TransitMount is the Transit mount Solana signing keys live under.
	TransitMount string `yaml:"transit_mount"`
}

// CardVaultConfig is the operator's hosted card vault for this deployment's
// posture, a Basis Theory tenant: a PSP whose custodian is PlatformCustodian
// stores its new cards in it, each merchant in its own partition. Its keys are in Vault, at
// <kv_mount>/<scope_prefix>/platform_vault/<tenant_id>.
type CardVaultConfig struct {
	// TenantID is the vendor's tenant id.
	TenantID string `yaml:"tenant_id"`
	// KVMount holds the platform credential document. Empty uses
	// Config.Vault's KVMount. Setting this does not select Vault as the
	// merchant configuration source.
	KVMount string `yaml:"kv_mount"`
}

// HyperSwitchConfig identifies the one trusted custody deployment and its
// vendor-owned browser assets. Merchant settings cannot change either target.
// The SDK is a separate server in the vendor product, hence its explicit URL.
//
// Both are https, or http on a loopback IP literal: a fixture, refused
// beside a live PSP.
type HyperSwitchConfig struct {
	// APIBaseURL is the deployment's HyperSwitch API.
	APIBaseURL string `yaml:"api_base_url"`
	// SDKURL is the HyperSwitch browser SDK the payment page loads.
	SDKURL string `yaml:"sdk_url"`
}

// SolanaConfig is the deployment's Solana configuration.
type SolanaConfig struct {
	// Owners are the deployment's Solana plan authority keys, in order: the
	// first owns newly published plans (signs create_plan) and each listed
	// owner may sign update_plan for plans it owns (rotating Pullers[4]). Keep
	// Owners separate from Crankers (for example, a Vault Transit key) so hot
	// cranker keys can rotate via update_plan without losing existing
	// subscriptions. When empty, the first listed Cranker acts as the plan
	// owner.
	Owners []SolanaCrankerConfig `yaml:"owners"`
	// Crankers are the deployment's hot Solana puller keys, in order: up to
	// four are whitelisted in each plan's Pullers[4] slot at create_plan and
	// updated via update_plan. The first authorized cranker (or the plan's
	// owner when Pullers is empty) signs transfer_subscription pulls. Empty
	// (with no Owners) turns Solana rebilling off; one-time payments still
	// work.
	Crankers []SolanaCrankerConfig `yaml:"crankers"`
}

// SolanaCrankerConfig is one cranker: a key that publishes and pulls plans and
// pays their fees, on whichever network each Solana PSP names (it needs SOL
// there). It never receives money: a plan pays only its merchant's treasury.
type SolanaCrankerConfig struct {
	// Mode is vault_transit (the key never leaves Vault Transit) or
	// local_keypair.
	Mode string `yaml:"mode"`
	// Key names the Vault Transit key (vault_transit).
	Key string `yaml:"key"`
	// PrivateKey is the base58 keypair (local_keypair). A secret.
	PrivateKey string `yaml:"private_key"`
}

// DefaultConfig is every engine setting's default: the value a setting left
// zero takes. A default inside an optional section does not turn it on.
func DefaultConfig() Config {
	return Config{
		Database:   DatabaseConfig{Schema: "billing"},
		ClickHouse: ClickHouseConfig{Database: "openrails", EventsKeptDays: 7},
		RateLimits: RateLimitsConfig{
			// Rate limits run before authentication and key on client IP;
			// staff actions have their own per-invoker limiter after the gate.
			Purchase:  &RateLimit{RequestsPerMinute: 10},
			Subscribe: &RateLimit{RequestsPerMinute: 20},
			Payment:   &RateLimit{RequestsPerMinute: 40},
			Webhook:   &RateLimit{RequestsPerMinute: 1200},
		},
		Captcha:       CaptchaAccount{Provider: "turnstile"},
		Vault:         VaultConfig{ScopePrefix: "openrails", TransitMount: "transit"},
		PCICompliance: PCIComplianceSAQA,
	}
}

// WithDefaults is c with every zero setting, field by field, at
// DefaultConfig's value.
func (c Config) WithDefaults() Config {
	c.Database.Schema = strings.ToLower(strings.TrimSpace(c.Database.Schema))
	c.Network.Schema = strings.ToLower(strings.TrimSpace(c.Network.Schema))
	c.PCICompliance = PCICompliance(strings.ToLower(strings.TrimSpace(string(c.PCICompliance))))
	fill(reflect.ValueOf(&c).Elem(), reflect.ValueOf(DefaultConfig()))
	return c
}

// fill sets each zero field of dst, a struct's fields one by one, to src's.
func fill(dst, src reflect.Value) {
	if dst.Kind() == reflect.Struct {
		for i := range dst.NumField() {
			fill(dst.Field(i), src.Field(i))
		}
		return
	}
	if dst.IsZero() {
		dst.Set(src)
	}
}
