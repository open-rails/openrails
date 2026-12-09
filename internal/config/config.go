package config

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/urlcheck"
)

// ErrLoopbackEndpoint refuses a fake provider endpoint whose destination is
// not a literal loopback address.
var ErrLoopbackEndpoint = errors.New("provider endpoint refused")

// ProviderEndpoints are loopback fakes non-live PSPs' provider clients reach
// instead of the providers: Deps.ProviderEndpoints, a test seam set in Go.
type ProviderEndpoints struct {
	NMIGatewayURL     string
	StripeAPIURL      string
	SolanaRPCURL      string
	CCBillDataLinkURL string
	SphereAPIURL      string
	AnrokAPIURL       string
	NumeralAPIURL     string
	AvalaraAPIURL     string
	EasyPostAPIURL    string
	// CCBillWebhookSources are extra CCBill webhook source CIDRs, honored
	// only for a webhook naming a CCBill account that moves no money.
	CCBillWebhookSources []string
}

// Validate refuses an endpoint that is not a literal loopback URL and a
// source that is not a CIDR or matches every address.
func (e ProviderEndpoints) Validate() error {
	gateways := e.gateways()
	for _, name := range slices.Sorted(maps.Keys(gateways)) {
		if err := ValidateLoopbackGatewayURL(gateways[name]); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	for _, raw := range e.CCBillWebhookSources {
		if err := validateSourceCIDR(raw); err != nil {
			return fmt.Errorf("CCBillWebhookSources: %w", err)
		}
	}
	return nil
}

// Fakes names the endpoints set, each a fake provider no live PSP may sit
// beside.
func (e ProviderEndpoints) Fakes() []string {
	out := slices.Sorted(maps.Keys(e.gateways()))
	for i, name := range out {
		out[i] = "Deps.ProviderEndpoints." + name
	}
	return out
}

func (e ProviderEndpoints) gateways() map[string]string {
	out := map[string]string{}
	for name, raw := range map[string]string{
		"NMIGatewayURL":     e.NMIGatewayURL,
		"StripeAPIURL":      e.StripeAPIURL,
		"SolanaRPCURL":      e.SolanaRPCURL,
		"CCBillDataLinkURL": e.CCBillDataLinkURL,
		"SphereAPIURL":      e.SphereAPIURL,
		"AnrokAPIURL":       e.AnrokAPIURL,
		"NumeralAPIURL":     e.NumeralAPIURL,
		"AvalaraAPIURL":     e.AvalaraAPIURL,
		"EasyPostAPIURL":    e.EasyPostAPIURL,
	} {
		if raw != "" {
			out[name] = raw
		}
	}
	return out
}

// ValidateLoopbackGatewayURL accepts only a literal loopback destination: an
// absolute http(s) URL, no userinfo, whose host is an IP literal that
// net.IP.IsLoopback classifies. A hostname is never enough (no DNS).
func ValidateLoopbackGatewayURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !u.IsAbs() || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("%w: %q is not an absolute http(s) URL", ErrLoopbackEndpoint, raw)
	}
	if u.User != nil {
		return fmt.Errorf("%w: %q carries userinfo", ErrLoopbackEndpoint, raw)
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil {
		return fmt.Errorf("%w: host %q must be a loopback IP literal, not a hostname", ErrLoopbackEndpoint, u.Hostname())
	}
	if !ip.IsLoopback() {
		return fmt.Errorf("%w: host %q is not a loopback address", ErrLoopbackEndpoint, u.Hostname())
	}
	return nil
}

// MerchantConfigKVMount is the KV v2 mount that holds merchant
// configuration; "" when none is named and a file holds it.
func MerchantConfigKVMount(cfg *billing.Config) string {
	if cfg == nil {
		return ""
	}
	return strings.Trim(strings.TrimSpace(cfg.Vault.KVMount), "/")
}

var mountPathRe = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)+$`)

// ValidateMountPath accepts one or more slash-led segments of RFC 3986
// unreserved characters, none of them "." or "..": the value lands in route
// patterns and the console's <base href>. name says which setting it is.
func ValidateMountPath(name, p string) error {
	bad := !mountPathRe.MatchString(p)
	for _, segment := range strings.Split(p, "/") {
		bad = bad || segment == "." || segment == ".."
	}
	if bad {
		return fmt.Errorf("invalid %s %q: want an absolute path like /billing — no trailing slash, no . or .. segments, only letters, digits and . _ ~ -", name, p)
	}
	return nil
}

// ClickHouseDatabase is the event store's database: ClickHouse.Database, or
// the default.
func ClickHouseDatabase(c *billing.Config) string {
	if c != nil {
		if d := strings.ToLower(strings.TrimSpace(c.ClickHouse.Database)); d != "" {
			return d
		}
	}
	return defaults.ClickHouse.Database
}

// MigratekitApp is the migratekit app/tracking key written to
// public.migrations.app for OpenRails' own (non-River, non-AuthKit) migrations.
// It is the app name, "openrails" (from the historical "billing"). It is deliberately independent of
// the (configurable) schema name — the embedded engine's boot validation greps
// for this value, so hosts must keep it in lockstep.
const MigratekitApp = "openrails"

// RiverSchemaName is the schema OpenRails' River queue runs in: the billing
// schema plus "_river".
func RiverSchemaName(c *billing.Config) string { return SchemaName(c) + "_river" }

// NetworkSchemaName is the sibling schema holding opt-in deployment-global
// network tables when Network.Enabled is true: Network.Schema if configured,
// else the core billing schema plus "_network".
func NetworkSchemaName(c *billing.Config) string {
	if c != nil {
		if s := strings.ToLower(strings.TrimSpace(c.Network.Schema)); s != "" {
			return s
		}
	}
	return SchemaName(c) + "_network"
}

// schemaIdentRe restricts the OpenRails schema to a safe SQL identifier: it must
// start with a letter or underscore and contain only letters, digits, and
// underscores. This forbids quotes, spaces, and dots, so the value can be used to
// build search_path / River schema names without quoting hazards.
var schemaIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// SchemaName returns the effective OpenRails Postgres schema:
// Database.Schema trimmed and lower-cased, default billing. Code that needs
// the schema reads it here, never Database.Schema directly.
func SchemaName(c *billing.Config) string {
	if c == nil {
		return defaults.Database.Schema
	}
	return normalizeSchema(c.Database.Schema)
}

// normalizeSchema trims and lower-cases a schema identifier, falling back to the
// default when empty. Lower-casing keeps the value consistent with unquoted SQL
// identifier folding.
func normalizeSchema(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return defaults.Database.Schema
	}
	return s
}

// validateSchema ensures a configured schema is a safe SQL identifier.
func validateSchema(raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil // empty == use default; valid
	}
	if !schemaIdentRe.MatchString(s) {
		return fmt.Errorf("schema %q is not a valid Postgres identifier (letters, digits, underscore only; must start with a letter or underscore)", raw)
	}
	return nil
}

// ReservedPSPRails maps a PSP name to the rail it implies, so a
// config entry named after a self-contained gateway need not restate its rail.
var ReservedPSPRails = map[string]models.Rail{
	"ccbill": models.RailCCBill,
	"stripe": models.RailStripe,
	"solana": models.RailSolana,
}

// ResolvedPSP is one configured PSP: the rail (gateway) it
// is on plus that rail's credentials. The map key in a PSPSet is the
// operator-chosen account NAME (e.g. "nmi-primary", "nmi-backup" on rail nmi).
//
// For an account named after a self-contained gateway (ccbill, stripe, solana) the
// rail is inferred from the name; other names (e.g. "nmi-primary") must set Rail.
//
// PROGRAMMATIC-ONLY: no yaml/env loader parses these structs.
// Embedded hosts build them in code (a PSP declaration); standalone
// declares rail accounts in the merchant config manifest instead.
type ResolvedPSP struct {
	// ID is the immutable psps row id. Resolution OUTPUT only; zero for static sets.
	ID uuid.UUID
	// Key is the merchant's PSP key for this account (psps.key / the manifest
	// `psps.<key>` map name, e.g. "nmi-primary"). Resolution OUTPUT only — set by
	// railresolve sources, never declared inside the entry itself.
	Key string
	// Environment is the PSP's environment, one of its rail's.
	Environment string
	// Rail is the gateway this account is on: nmi, ccbill, stripe, solana.
	// Required unless the account name is itself a reserved gateway name.
	Rail models.Rail
	// AccountID is this account's rail-native identity: NMI
	// gateway-id, Stripe acct_…, CCBill client_accnum (e.g. 945280),
	// or a Solana PSP's treasury.
	// REQUIRED — ValidatePSPAccount rejects an empty one.
	AccountID string
	// Archived keeps an account addressable for existing obligations and inbound
	// provider events, but excludes it from new purchase/subscription work.
	Archived bool

	// Exactly one provider block is set, matching Type. Credentials live ONLY in
	// the typed block — there is no flat fallback.
	NMI    *NMIRailConfig
	CCBill *CCBillRailConfig
	Stripe *StripeRailConfig
	Solana *SolanaRailConfig

	// Custodian names the declared custodian (custodians.<key>) holding the
	// instruments charged through this PSP. "" = the PSP holds its own.
	// DECLARATION input; Custody below is what it resolves to.
	Custodian string

	// Custody is the axis orthogonal to the rail: nil means
	// the PSP holds its own instruments. A third-party custodian holds the
	// card and proxies it into THIS PSP's gateway.
	Custody *ResolvedCustodian
}

// NMIRailConfig — programmatic-only (see PSPConfig). Field
// names match the store/manifest canonical secret keys.
type NMIRailConfig struct {
	SecurityKey          string
	WebhookSigningSecret string
}

// CCBillRailConfig — programmatic-only. client_accnum is derived from the
// account's AccountID, so identity is declared once.
type CCBillRailConfig struct {
	Subaccounts       []string
	DefaultSubaccount string
	Salts             map[string]string
	DataLinkUsername  string
	DataLinkPassword  string
}

// StripeRailConfig — programmatic-only. Field names match the store/manifest
// canonical secret keys.
type StripeRailConfig struct {
	SecretKey            string
	WebhookSigningSecret string
	// WebhookSigningSecretThin is the signing secret of a Stripe "thin" Event
	// Destination; when set, webhooks verify against either secret.
	WebhookSigningSecretThin string
}

// ResolvedCustodian is the RESOLVED runtime shape of a
// declared custodian: who holds the card, under what tenant identity, and the
// credentials to detokenize it into a gateway. It is resolved from ONE
// custodians row and may be shared by every PSP that references it — the
// gateway credentials themselves stay on the PSP, one source of truth.
type ResolvedCustodian struct {
	Environment string
	// Container and CollectionApplicationID bind platform card collection to a merchant.
	Container               string
	CollectionApplicationID string
	// Key is the merchant's name for this custodian (custodians.key).
	Key string
	// Custodian is the vendor KIND (models.CustodianBasisTheory) — the value
	// stamped on payment_methods.custodian.
	Custodian string
	// AccountID is the custodian-native tenant id (operator-declared).
	AccountID string
	// APIKey is the custodian's PRIVATE application key — the only custodial
	// secret; it authorizes detokenization, never a charge on its own.
	APIKey string
	// PublicAPIKey is payment-page config (not a secret).
	PublicAPIKey string
	// ProfileID is the merchant-owned HyperSwitch business profile.
	ProfileID string
	// NetworkTokens arms NT provisioning on instrument creation and for
	// renewing cards (never load-bearing; charge routing stays pan_proxy on
	// NMI gateways).
	NetworkTokens bool
	// AccountUpdater arms the real-time Account Updater, the priced add-on
	// that refreshes the card number charged through NMI.
	AccountUpdater bool
	// AccountUpdaterLookaheadDays is how far ahead of a renewal an instrument
	// is refreshed, and the same window it then stays fresh for.
	AccountUpdaterLookaheadDays int
	// WebhookKeyURL overrides the custodian's CDN webhook public-key URL (tests only).
	WebhookKeyURL string
	// APIBaseURL overrides the custodian API base URL (tests only; "" = production).
	APIBaseURL string
}

// PSPSet is an in-memory set of payment-provider credential entries. It
// is not part of config.yaml/.env; private standalone installs seed provider
// credentials through merchant bootstrap/Vault state, and embedded hosts may
// pass a set programmatically during construction.
type PSPSet map[string]*ResolvedPSP

// EffectiveRail returns the account's rail (gateway), inferring it from a reserved
// account name when Rail is unset.
func (p *ResolvedPSP) EffectiveRail(name string) models.Rail {
	if p.Rail != "" {
		return models.Rail(strings.ToLower(string(p.Rail)))
	}
	normalizedName := strings.ToLower(strings.TrimSpace(name))
	if rail, ok := ReservedPSPRails[normalizedName]; ok {
		return rail
	}
	return ""
}

// EffectiveAccountID is the account's operator-declared rail-native identity.
// ValidatePSPAccount requires account_id — there is NO fallback to the
// config map name (an account is never indexed by a name we made up).
func (p *ResolvedPSP) EffectiveAccountID() string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(p.AccountID)
}

// ValidateRailAccountID refuses a malformed account: a CCBill account that is
// not CCBill's digits-only client_accnum, or a treasury that is not a Solana
// address. An empty one is the callers'.
func ValidateRailAccountID(rail models.Rail, accountID string) error {
	switch rail {
	case models.RailCCBill:
		accountID = strings.TrimSpace(accountID)
		if accountID == "" || strings.Trim(accountID, "0123456789") != "" {
			return fmt.Errorf("client_accnum must be CCBill's number, digits only (got %q)", accountID)
		}
	case models.RailSolana:
		return ValidateSolanaTreasury(accountID)
	}
	return nil
}

// ValidateCCBillSubaccount refuses a CCBill subaccount that is not digits only.
func ValidateCCBillSubaccount(subacc string) error {
	subacc = strings.TrimSpace(subacc)
	if subacc == "" || strings.Trim(subacc, "0123456789") != "" {
		return fmt.Errorf("CCBill subaccount must be digits only (got %q)", subacc)
	}
	return nil
}

// CCBillSubaccounts extracts and validates the configured CCBill subaccounts
// and default checkout subaccount from a PSP's settings map.
func CCBillSubaccounts(settings map[string]any) ([]string, string, error) {
	if settings == nil {
		return nil, "", fmt.Errorf("%s is required (at least one CCBill subaccount number)", CCBillSubaccountsKey)
	}
	rawList, hasList := settings[CCBillSubaccountsKey]
	if !hasList || rawList == nil {
		return nil, "", fmt.Errorf("%s is required (at least one CCBill subaccount number)", CCBillSubaccountsKey)
	}
	var rawItems []string
	switch v := rawList.(type) {
	case []string:
		rawItems = v
	case []any:
		rawItems = make([]string, 0, len(v))
		for i, item := range v {
			switch elem := item.(type) {
			case string:
				rawItems = append(rawItems, elem)
			case int, int64, uint64, float64:
				return nil, "", fmt.Errorf("%s[%d] must be a string: quote it (%q)", CCBillSubaccountsKey, i, fmt.Sprint(elem))
			default:
				return nil, "", fmt.Errorf("%s[%d] must be a string", CCBillSubaccountsKey, i)
			}
		}
	default:
		return nil, "", fmt.Errorf("%s must be a list of subaccount strings", CCBillSubaccountsKey)
	}
	if len(rawItems) == 0 {
		return nil, "", fmt.Errorf("%s is required (at least one CCBill subaccount number)", CCBillSubaccountsKey)
	}
	seen := make(map[string]struct{}, len(rawItems))
	subaccounts := make([]string, 0, len(rawItems))
	for i, raw := range rawItems {
		subacc := strings.TrimSpace(raw)
		if err := ValidateCCBillSubaccount(subacc); err != nil {
			return nil, "", fmt.Errorf("%s[%d]: %w", CCBillSubaccountsKey, i, err)
		}
		if _, dup := seen[subacc]; dup {
			return nil, "", fmt.Errorf("%s contains duplicate subaccount %q", CCBillSubaccountsKey, subacc)
		}
		seen[subacc] = struct{}{}
		subaccounts = append(subaccounts, subacc)
	}
	var defaultSubacc string
	if rawDef, hasDef := settings[CCBillDefaultSubaccountKey]; hasDef && rawDef != nil {
		switch v := rawDef.(type) {
		case string:
			defaultSubacc = strings.TrimSpace(v)
		case int, int64, uint64, float64:
			return nil, "", fmt.Errorf("%s must be a string: quote it (%q)", CCBillDefaultSubaccountKey, fmt.Sprint(v))
		default:
			return nil, "", fmt.Errorf("%s must be a string", CCBillDefaultSubaccountKey)
		}
	}
	if defaultSubacc == "" {
		if len(subaccounts) == 1 {
			defaultSubacc = subaccounts[0]
		} else {
			return nil, "", fmt.Errorf("%s is required when multiple %s are configured", CCBillDefaultSubaccountKey, CCBillSubaccountsKey)
		}
	} else if !slices.Contains(subaccounts, defaultSubacc) {
		return nil, "", fmt.Errorf("%s %q must be one of %s (%s)", CCBillDefaultSubaccountKey, defaultSubacc, CCBillSubaccountsKey, strings.Join(subaccounts, ", "))
	}
	return subaccounts, defaultSubacc, nil
}

// ValidatePSPAccount refuses a PSP missing an account field of its rail, or
// with a malformed account.
func ValidatePSPAccount(psp, rail, account string) error {
	r := models.Rail(strings.ToLower(strings.TrimSpace(rail)))
	account = strings.TrimSpace(account)
	parts := rails.AccountParts(r, account)
	for _, name := range rails.AccountFields(r) {
		if strings.TrimSpace(parts[name]) == "" {
			return fmt.Errorf("psps.%s.%s is required", psp, name)
		}
	}
	if err := ValidateRailAccountID(r, account); err != nil {
		return fmt.Errorf("psps.%s: %w", psp, err)
	}
	return nil
}

// IsNMI returns true if this rail config is for an NMI-backed rail.
func (p *ResolvedPSP) IsNMI(name string) bool {
	return p.EffectiveRail(name) == models.RailNMI
}

// ToNMIProviderSettings converts the rail config to NMI client settings.
// Only valid for NMI-type rails.
func (p *ResolvedPSP) ToNMIProviderSettings() *NMIProviderSettings {
	s := &NMIProviderSettings{Environment: p.Environment}
	if p.NMI != nil {
		s.SecurityKey = p.NMI.SecurityKey
		s.WebhookSecret = p.NMI.WebhookSigningSecret
	}
	return s
}

// ToCCBillConfig converts the rail config to the CCBill client config. Only
// valid for CCBill-type rails. A malformed account leaves ClientAccNum empty
// and is rejected by ValidatePSPAccount.
func (p *ResolvedPSP) ToCCBillConfig() *CCBillConfig {
	c := &CCBillConfig{Sandbox: p.Environment == EnvironmentSandbox}
	if acc := p.EffectiveAccountID(); ValidateRailAccountID(models.RailCCBill, acc) == nil {
		c.ClientAccNum = acc
	}
	if p.CCBill != nil {
		c.Subaccounts = slices.Clone(p.CCBill.Subaccounts)
		c.DefaultSubaccount = strings.TrimSpace(p.CCBill.DefaultSubaccount)
		if c.DefaultSubaccount == "" && len(c.Subaccounts) == 1 {
			c.DefaultSubaccount = c.Subaccounts[0]
		}
		if len(p.CCBill.Salts) > 0 {
			c.Salts = maps.Clone(p.CCBill.Salts)
		}
		c.DataLinkUsername = p.CCBill.DataLinkUsername
		c.DataLinkPassword = p.CCBill.DataLinkPassword
	}
	return c
}

// NMIProviderSettings is what the NMI client actually reads: the
// credential pair and the PSP's environment, which selects the gateway.
type NMIProviderSettings struct {
	Environment   string
	SecurityKey   string
	WebhookSecret string
}

// CCBillConfig is the derived CCBill client config: the PSP's client_accnum,
// configured subaccounts, default checkout subaccount, optional per-subaccount
// salts, and account-level DataLink credentials.
type CCBillConfig struct {
	ClientAccNum      string
	Subaccounts       []string
	DefaultSubaccount string
	Salts             map[string]string
	// Sandbox selects CCBill's sandbox (a sandbox PSP).
	Sandbox bool

	DataLinkUsername string
	DataLinkPassword string
}

// SaltFor returns the configured FlexForm salt for subacc, or "".
func (c *CCBillConfig) SaltFor(subacc string) string {
	if c == nil || len(c.Salts) == 0 {
		return ""
	}
	return strings.TrimSpace(c.Salts[strings.TrimSpace(subacc)])
}

// DefaultSalt returns the FlexForm salt for the default checkout subaccount, or "".
func (c *CCBillConfig) DefaultSalt() string {
	if c == nil {
		return ""
	}
	return c.SaltFor(c.DefaultSubaccount)
}

// TokenConfig defines configuration for a specific Solana token.
//
// There is deliberately NO `decimals` field: an SPL token's base-unit
// precision is a property of the MINT on-chain, immutable since InitializeMint,
// and the chain is the source of truth. A merchant-settable copy is a field
// they can get wrong, and a wrong value misprices every charge by a power of
// ten. Decimals are read from the mint (internal/integrations/solana.
// ReadMintDecimals) and cached, never declared.
type TokenConfig struct {
	Mint string `json:"mint"` // Token mint address accepted on the configured Solana network.
	Name string `json:"name"` // Token name.
}

// Payable base-unit precision bounds for an SPL mint. Applied to the value READ
// FROM THE MINT, not to configuration. SPL mints top out at 9 in practice; the
// slack accommodates exotic mints while still refusing an absurd 10^n rescale.
// 0 is rejected: a whole-unit token cannot represent a sub-unit charge, so it is
// not usable as a payment token here.
const (
	MinTokenDecimals = 1
	MaxTokenDecimals = 18
)

// ValidateTokenDecimals rejects an on-chain precision unusable for payments.
func ValidateTokenDecimals(mintOrSymbol string, decimals int) error {
	if decimals < MinTokenDecimals || decimals > MaxTokenDecimals {
		return fmt.Errorf("solana token %s: on-chain mint decimals %d are outside the payable range %d..%d",
			mintOrSymbol, decimals, MinTokenDecimals, MaxTokenDecimals)
	}
	return nil
}

// RateLimitBuckets are c's buckets by key: a pointer to each bucket's limit.
func RateLimitBuckets(c *billing.RateLimitsConfig) map[string]**billing.RateLimit {
	return map[string]**billing.RateLimit{"purchase": &c.Purchase, "payment": &c.Payment, "subscribe": &c.Subscribe, "webhook": &c.Webhook}
}

const (
	CaptchaProviderTurnstile   = "turnstile"
	CaptchaProviderRecaptchaV3 = "recaptcha-v3"
	CaptchaProviderHCaptcha    = "hcaptcha"
)

// CaptchaEnabled reports whether captcha challenges are active. There is no
// enabled knob: configuring the credentials IS the enablement signal —
// the system already applies captcha selectively (only after extreme
// rate-limit escalation, only on the challenged buckets).
func CaptchaEnabled(c billing.CaptchaAccount) bool {
	return strings.TrimSpace(c.SiteKey) != "" && strings.TrimSpace(c.SecretKey) != ""
}

func CaptchaProvider(c billing.CaptchaAccount) string {
	if strings.TrimSpace(c.Provider) == "" {
		return CaptchaProviderTurnstile
	}
	return strings.ToLower(strings.TrimSpace(c.Provider))
}

func CaptchaVerifyURL(c billing.CaptchaAccount) string {
	switch CaptchaProvider(c) {
	case CaptchaProviderRecaptchaV3:
		return "https://www.google.com/recaptcha/api/siteverify"
	case CaptchaProviderHCaptcha:
		return "https://hcaptcha.com/siteverify"
	default:
		return "https://challenges.cloudflare.com/turnstile/v0/siteverify"
	}
}

func CaptchaScriptURL(c billing.CaptchaAccount) string {
	switch CaptchaProvider(c) {
	case CaptchaProviderRecaptchaV3:
		return "https://www.google.com/recaptcha/api.js?render=" + url.QueryEscape(strings.TrimSpace(c.SiteKey))
	case CaptchaProviderHCaptcha:
		return "https://js.hcaptcha.com/1/api.js?render=explicit"
	default:
		return "https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit"
	}
}

// Captcha policy is fixed: protocol constants, not deployment choices.
const (
	CaptchaChallengeTTL      = 15 * time.Minute
	CaptchaExtremeMultiplier = 3
	CaptchaMinScore          = 0.5
	CaptchaAction            = "billing_challenge"
)

// CaptchaChallengeBuckets are the rate-limit buckets a challenge guards.
func CaptchaChallengeBuckets() []string {
	return []string{"purchase", "payment-methods", "subscriptions"}
}

// Validate refuses what the engine cannot serve without: an unknown provider
// write mode, impossible limits and the database schema. Every
// optional setting is Degrade's: it is turned off with a reason, never
// refused.
func Validate(cfg *billing.Config) error {
	if err := ValidateDatabase(cfg.Database); err != nil {
		return fmt.Errorf("database config validation failed: %w", err)
	}
	if err := ValidateClickHouse(cfg.ClickHouse); err != nil {
		return err
	}
	if err := ValidateNetwork(cfg.Network, cfg.Database); err != nil {
		return fmt.Errorf("network config validation failed: %w", err)
	}
	if err := ValidateOutboundIPs(cfg.OutboundIPs); err != nil {
		return err
	}
	return ValidatePCICompliance(cfg.PCICompliance)
}

// ValidateNetwork validates the opt-in network schema identifier when enabled
// (or explicitly set). The sibling schema must be a valid Postgres identifier
// distinct from the core billing and River schemas.
func ValidateNetwork(n billing.NetworkConfig, d billing.DatabaseConfig) error {
	if !n.Enabled && strings.TrimSpace(n.Schema) == "" {
		return nil
	}
	if err := validateSchema(n.Schema); err != nil {
		return err
	}
	cfg := &billing.Config{Database: d, Network: n}
	netSchema := NetworkSchemaName(cfg)
	if len(netSchema) > 63 {
		return fmt.Errorf("network.schema %q exceeds PostgreSQL's 63-byte identifier limit", netSchema)
	}
	coreSchema := SchemaName(cfg)
	riverSchema := RiverSchemaName(cfg)
	if netSchema == coreSchema || netSchema == riverSchema {
		return fmt.Errorf("network.schema %q must be distinct from the core schema (%q) and River schema (%q)", netSchema, coreSchema, riverSchema)
	}
	return nil
}

// ValidateClickHouse refuses a database name that is not a plain identifier,
// and raw usage events kept outside [eventstore.MinEventsKeptDays, eventstore.MaxEventsKeptDays].
func ValidateClickHouse(c billing.ClickHouseConfig) error {
	if d := ClickHouseDatabase(&billing.Config{ClickHouse: c}); !schemaIdentRe.MatchString(d) {
		return fmt.Errorf("clickhouse database %q is not a valid identifier (letters, digits, underscore only; must start with a letter or underscore)", d)
	}
	if c.EventsKeptDays < 0 || c.EventsKeptDays > 0 && (c.EventsKeptDays < eventstore.MinEventsKeptDays || c.EventsKeptDays > eventstore.MaxEventsKeptDays) {
		return fmt.Errorf("clickhouse events kept %d days: raw usage events must be kept %d to %d days", c.EventsKeptDays, eventstore.MinEventsKeptDays, eventstore.MaxEventsKeptDays)
	}
	return nil
}

// EventsKeptDays is how long the event store keeps raw usage events:
// ClickHouse.EventsKeptDays, or DefaultConfig's.
func EventsKeptDays(c *billing.Config) int {
	if c != nil && c.ClickHouse.EventsKeptDays > 0 {
		return c.ClickHouse.EventsKeptDays
	}
	return defaults.ClickHouse.EventsKeptDays
}

// validateSourceCIDR refuses a malformed CIDR and, deliberately, a /0
// prefix. The lists it guards feed transport-level authentication (SEC-19):
// trusting 0.0.0.0/0 as a proxy makes every X-Forwarded-For authoritative,
// and allowlisting ::/0 as a CCBill source accepts a forged callback from
// anywhere (CCBill has no HMAC). Degrade drops such an entry, so the list
// only ever trusts less.
func validateSourceCIDR(raw string) error {
	_, ipNet, err := net.ParseCIDR(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("invalid CIDR %q (expected e.g. \"10.0.0.0/8\"): %w", raw, err)
	}
	if ones, _ := ipNet.Mask.Size(); ones == 0 {
		return fmt.Errorf("CIDR %q matches every address; enumerate the real ranges instead", raw)
	}
	return nil
}

// ValidateVault refuses a mount path that is not a plain Vault path: Vault
// is then unusable (vaultconn.Open), never a boot failure.
func ValidateVault(vc billing.VaultConfig) error {
	for name, raw := range map[string]string{"vault.kv_mount": vc.KVMount, "vault.scope_prefix": vc.ScopePrefix, "vault.transit_mount": vc.TransitMount} {
		p := strings.Trim(strings.TrimSpace(raw), "/")
		if p != "" && (path.Clean(p) != p || strings.Contains(p, "..")) {
			return fmt.Errorf("%s %q must be a plain Vault path", name, raw)
		}
	}
	return nil
}

func validateCaptcha(cfg billing.CaptchaAccount) error {
	switch CaptchaProvider(cfg) {
	case CaptchaProviderTurnstile, CaptchaProviderRecaptchaV3, CaptchaProviderHCaptcha:
	default:
		return fmt.Errorf("unsupported provider %q", cfg.Provider)
	}

	// Credentials ARE the enablement signal — a half-configured pair is the
	// one state that can only be a mistake.
	siteKey := strings.TrimSpace(cfg.SiteKey) != ""
	secretKey := strings.TrimSpace(cfg.SecretKey) != ""
	if siteKey != secretKey {
		return fmt.Errorf("captcha requires BOTH site_key and secret_key (set both to enable, neither to disable)")
	}
	return nil
}

// ValidateStripeSecretKeyEnvironment refuses a Stripe key that disagrees with
// its PSP's declared environment: a live key moves real money, a test key
// never does. Stripe's key prefix is the provider's own answer.
func ValidateStripeSecretKeyEnvironment(environment, secretKey string) error {
	secretKey = strings.TrimSpace(secretKey)
	isLiveKey := strings.HasPrefix(secretKey, "sk_live_") || strings.HasPrefix(secretKey, "rk_live_")
	isTestKey := strings.HasPrefix(secretKey, "sk_test_") || strings.HasPrefix(secretKey, "rk_test_")
	if secretKey == "" {
		return nil
	}
	if (!isLiveKey && !isTestKey) || len(secretKey) <= len("sk_test_") {
		return fmt.Errorf("invalid Stripe secret key format: expected sk_live_, rk_live_, sk_test_, or rk_test_ with a nonempty value")
	}
	if isLiveKey && !LiveEnvironment("stripe", environment) {
		return fmt.Errorf("a live key (sk_live_/rk_live_) moves real money; the PSP declares environment %q", environment)
	}
	if isTestKey && LiveEnvironment("stripe", environment) {
		return fmt.Errorf("a test key (sk_test_/rk_test_) moves no money; the PSP declares environment live")
	}
	return nil
}

// ValidateStripePublishableKeyEnvironment checks a declared browser key the
// same way: pk_live_ only on a live PSP, pk_test_ only on a test one.
func ValidateStripePublishableKeyEnvironment(environment, key string) error {
	key = strings.TrimSpace(key)
	live, test := strings.HasPrefix(key, "pk_live_"), strings.HasPrefix(key, "pk_test_")
	if (!live && !test) || len(key) <= len("pk_test_") {
		return fmt.Errorf("invalid Stripe publishable key format: expected pk_live_ or pk_test_ with a nonempty value")
	}
	if live != LiveEnvironment("stripe", environment) {
		return fmt.Errorf("publishable key %s… disagrees with the PSP's environment %q", key[:len("pk_test_")], environment)
	}
	return nil
}

// RailKeysByType returns configured account names on the given rail,
// sorted for deterministic diagnostics and selection.
func (set PSPSet) RailKeysByType(rail models.Rail) []string {
	if set == nil {
		return nil
	}
	keys := make([]string, 0)
	for name, proc := range set {
		if proc == nil {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(name))
		if key != "" && proc.EffectiveRail(key) == rail {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// ActiveRailByType returns a deterministic non-archived PSP for a
// rail. Database-backed new-work selection uses created_at to pick the newest
// active account; config-only callers do not have that timestamp, so they use
// sorted config keys.
func (set PSPSet) ActiveRailByType(rail models.Rail) (string, *ResolvedPSP, error) {
	keys := set.RailKeysByType(rail)
	for _, key := range keys {
		proc := set[key]
		if proc == nil || proc.Archived {
			continue
		}
		return key, proc, nil
	}
	return "", nil, nil
}

// ValidatePublicURL permits HTTP only for explicitly authorized loopback hosts.
func ValidatePublicURL(raw string, allowLoopback, originOnly bool) error {
	return urlcheck.ValidatePublicURL(raw, allowLoopback, originOnly)
}

// MaxRiverSchema is the longest River schema: a Postgres name is at most 63
// bytes (NAMEDATALEN 64) and River's names in it, such as the
// <schema>.river_leadership channel, add 17.
const MaxRiverSchema = 63 - len(".river_leadership")

// ValidateDatabase refuses a schema that is not a safe identifier, and one
// whose derived River schema, the schema plus _river, is too long for River.
func ValidateDatabase(d billing.DatabaseConfig) error {
	// The schema is interpolated into SQL and must be a safe identifier.
	if err := validateSchema(d.Schema); err != nil {
		return err
	}
	if river := RiverSchemaName(&billing.Config{Database: d}); len(river) > MaxRiverSchema {
		return fmt.Errorf("database.schema %q is too long: its River schema %q is %d characters, and River's is at most %d (Postgres names are 63 bytes, less River's .river_leadership); use at most %d", d.Schema, river, len(river), MaxRiverSchema, MaxRiverSchema-len("_river"))
	}
	return nil
}

// defaults are the engine's defaults, for settings read without New.
var defaults = billing.DefaultConfig()
