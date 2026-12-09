// Package deploymentdocs manages deployment-level runtime configuration stored
// in Vault KV v2 (<kv_mount>/data/<scope_prefix>/deployment), merged under
// higher-precedence config/env pins with live hot-reload across replicas.
package deploymentdocs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	solanago "github.com/gagliardetto/solana-go"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/configdocument"
	"github.com/open-rails/openrails/internal/integrations/vault"
)

const (
	// SchemaVersion is the immutable envelope schema version stored in Vault KV v2.
	SchemaVersion = 1
	// MaxDocumentBytes bounds Vault deployment configuration documents.
	MaxDocumentBytes = 256 * 1024
)

var transitKeyNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

var (
	// ErrReadOnly refuses writes when Vault KV v2 is not configured.
	ErrReadOnly = errors.New("deployment config: Vault KV v2 is not configured; deployment configuration is read-only")
	// ErrUnavailable reports that Vault could not be reached.
	ErrUnavailable = errors.New("deployment config: Vault is unavailable")
)

// CASMismatchError refuses a write whose expected_revision disagrees with the
// current Vault revision.
type CASMismatchError struct {
	Expected int64
	Current  int64
}

func (e *CASMismatchError) Error() string {
	return fmt.Sprintf("deployment config: expected revision %d, current revision is %d", e.Expected, e.Current)
}

// LockedError refuses a write targeting one or more fields pinned by a
// higher-precedence configuration source.
type LockedError struct {
	Fields map[string]billing.DeploymentConfigLock
}

func (e *LockedError) Error() string {
	names := make([]string, 0, len(e.Fields))
	for k := range e.Fields {
		names = append(names, k)
	}
	slices.Sort(names)
	return "deployment config: locked fields cannot be edited in Vault: " + strings.Join(names, ", ")
}

// ValidationError reports an invalid runtime deployment configuration field.
type ValidationError struct {
	Param   string
	Message string
}

func (e *ValidationError) Error() string {
	if e.Param == "" {
		return e.Message
	}
	return e.Param + ": " + e.Message
}

// Envelope is the immutable JSON payload written to each Vault KV v2 version
// of <scope_prefix>/deployment.
type Envelope struct {
	SchemaVersion int                            `json:"schema_version"`
	Config        Document                       `json:"config"`
	Audit         *billing.DeploymentConfigAudit `json:"audit,omitempty"`
}

// Document holds the optional runtime deployment configuration overrides stored
// in Vault. Only non-nil fields/sections override defaults.
type Document struct {
	PCICompliance *billing.PCICompliance `json:"pci_compliance,omitempty"`
	OutboundIPs   *[]string              `json:"outbound_ips,omitempty"`
	RateLimits    *RateLimitsDoc         `json:"rate_limits,omitempty"`
	Captcha       *CaptchaDoc            `json:"captcha,omitempty"`
	CardVault     *CardVaultDoc          `json:"card_vault,omitempty"`
	HyperSwitch   *HyperSwitchDoc        `json:"hyperswitch,omitempty"`
	Solana        *SolanaDoc             `json:"solana,omitempty"`
}

// RateLimitsDoc stores per-bucket rate limit overrides in Vault.
type RateLimitsDoc struct {
	Purchase  *billing.EffectiveRateLimit `json:"purchase,omitempty"`
	Payment   *billing.EffectiveRateLimit `json:"payment,omitempty"`
	Subscribe *billing.EffectiveRateLimit `json:"subscribe,omitempty"`
	Webhook   *billing.EffectiveRateLimit `json:"webhook,omitempty"`
}

// CaptchaDoc stores captcha overrides (including write-only secret_key) in Vault.
type CaptchaDoc struct {
	Provider  string `json:"provider,omitempty"`
	SiteKey   string `json:"site_key,omitempty"`
	SecretKey string `json:"secret_key,omitempty"`
}

// CardVaultDoc stores hosted card vault overrides in Vault.
type CardVaultDoc struct {
	TenantID string `json:"tenant_id,omitempty"`
	KVMount  string `json:"kv_mount,omitempty"`
}

// HyperSwitchDoc stores HyperSwitch endpoint overrides in Vault.
type HyperSwitchDoc struct {
	APIBaseURL string `json:"api_base_url,omitempty"`
	SDKURL     string `json:"sdk_url,omitempty"`
}

// SolanaDoc stores Solana plan owner and cranker list overrides in Vault.
type SolanaDoc struct {
	Owners   []SolanaCrankerDoc `json:"owners,omitempty"`
	Crankers []SolanaCrankerDoc `json:"crankers,omitempty"`
}

// SolanaCrankerDoc is one cranker entry stored in Vault.
type SolanaCrankerDoc struct {
	Mode       string `json:"mode"`
	Key        string `json:"key,omitempty"`
	PrivateKey string `json:"private_key,omitempty"`
}

// Clone returns a deep copy of d.
func (d Document) Clone() Document {
	out := Document{}
	if d.PCICompliance != nil {
		v := *d.PCICompliance
		out.PCICompliance = &v
	}
	if d.OutboundIPs != nil {
		v := slices.Clone(*d.OutboundIPs)
		if v == nil {
			v = []string{}
		}
		out.OutboundIPs = &v
	}
	if d.RateLimits != nil {
		rl := &RateLimitsDoc{}
		if d.RateLimits.Purchase != nil {
			v := *d.RateLimits.Purchase
			rl.Purchase = &v
		}
		if d.RateLimits.Payment != nil {
			v := *d.RateLimits.Payment
			rl.Payment = &v
		}
		if d.RateLimits.Subscribe != nil {
			v := *d.RateLimits.Subscribe
			rl.Subscribe = &v
		}
		if d.RateLimits.Webhook != nil {
			v := *d.RateLimits.Webhook
			rl.Webhook = &v
		}
		out.RateLimits = rl
	}
	if d.Captcha != nil {
		v := *d.Captcha
		out.Captcha = &v
	}
	if d.CardVault != nil {
		v := *d.CardVault
		out.CardVault = &v
	}
	if d.HyperSwitch != nil {
		v := *d.HyperSwitch
		out.HyperSwitch = &v
	}
	if d.Solana != nil {
		s := &SolanaDoc{}
		if d.Solana.Owners != nil {
			s.Owners = slices.Clone(d.Solana.Owners)
		}
		if d.Solana.Crankers != nil {
			s.Crankers = slices.Clone(d.Solana.Crankers)
		}
		out.Solana = s
	}
	return out
}

// Stored is one version of the deployment configuration read from a Source.
type Stored struct {
	Found    bool
	Revision int64
	Updated  time.Time
	Envelope Envelope
}

// Source reads and writes the deployment configuration document.
type Source interface {
	Writable() bool
	VaultPath() string
	Load(ctx context.Context) (Stored, error)
	LoadVersion(ctx context.Context, version int64) (Stored, error)
	Metadata(ctx context.Context) (vault.DocumentMetadata, error)
	Put(ctx context.Context, env Envelope, cas int64) (Stored, error)
}

// ReadOnlySource is used when Vault KV v2 is not configured.
type ReadOnlySource struct{}

func (ReadOnlySource) Writable() bool                                     { return false }
func (ReadOnlySource) VaultPath() string                                  { return "" }
func (ReadOnlySource) Load(context.Context) (Stored, error)               { return Stored{}, nil }
func (ReadOnlySource) LoadVersion(context.Context, int64) (Stored, error) { return Stored{}, nil }
func (ReadOnlySource) Metadata(context.Context) (vault.DocumentMetadata, error) {
	return vault.DocumentMetadata{}, nil
}
func (ReadOnlySource) Put(context.Context, Envelope, int64) (Stored, error) {
	return Stored{}, ErrReadOnly
}

// VaultSource stores the deployment configuration envelope in Vault KV v2 at
// <kv_mount>/data/<scope_prefix>/deployment.
type VaultSource struct {
	kv     *vault.KVv2Adapter
	prefix string
}

// NewVaultSource builds a VaultSource over kv under scopePrefix (default "openrails").
func NewVaultSource(kv *vault.KVv2Adapter, scopePrefix string) (*VaultSource, error) {
	if kv == nil {
		return nil, errors.New("deploymentdocs: Vault KV adapter is required")
	}
	p := strings.Trim(strings.TrimSpace(scopePrefix), "/")
	if p == "" {
		p = billing.DefaultConfig().Vault.ScopePrefix
	}
	if !config.ValidVaultPath(p) {
		return nil, fmt.Errorf("deploymentdocs: invalid vault scope prefix %q", scopePrefix)
	}
	return &VaultSource{kv: kv, prefix: p}, nil
}

func (s *VaultSource) rel() string {
	return s.prefix + "/deployment"
}

func (s *VaultSource) Writable() bool { return s != nil && s.kv != nil }

func (s *VaultSource) VaultPath() string {
	if s == nil || s.kv == nil {
		return ""
	}
	return s.kv.Mount() + "/data/" + s.rel()
}

func (s *VaultSource) Load(ctx context.Context) (Stored, error) {
	return s.LoadVersion(ctx, 0)
}

func (s *VaultSource) LoadVersion(ctx context.Context, version int64) (Stored, error) {
	doc, err := s.kv.ReadDocumentVersion(ctx, s.rel(), version)
	if err != nil {
		return Stored{}, wrapVaultError(err)
	}
	if !doc.Found {
		return Stored{Revision: doc.Version, Updated: doc.Updated}, nil
	}
	env, err := DecodeEnvelope(doc.Data)
	if err != nil {
		return Stored{Found: true, Revision: doc.Version, Updated: doc.Updated}, err
	}
	return Stored{
		Found:    true,
		Revision: doc.Version,
		Updated:  doc.Updated,
		Envelope: env,
	}, nil
}

func (s *VaultSource) Metadata(ctx context.Context) (vault.DocumentMetadata, error) {
	meta, err := s.kv.ReadDocumentMetadata(ctx, s.rel())
	if err != nil {
		if errors.Is(err, vault.ErrPermissionDenied) {
			return vault.DocumentMetadata{}, err
		}
		return vault.DocumentMetadata{}, wrapVaultError(err)
	}
	return meta, nil
}

func (s *VaultSource) Put(ctx context.Context, env Envelope, cas int64) (Stored, error) {
	if env.SchemaVersion == 0 {
		env.SchemaVersion = SchemaVersion
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return Stored{}, fmt.Errorf("deployment config: encode envelope: %w", err)
	}
	if len(raw) > MaxDocumentBytes {
		return Stored{}, &ValidationError{Message: fmt.Sprintf("deployment configuration document exceeds %d bytes", MaxDocumentBytes)}
	}
	doc, err := s.kv.WriteDocument(ctx, s.rel(), raw, cas)
	if err != nil {
		if errors.Is(err, vault.ErrCASMismatch) {
			current := int64(0)
			if cur, readErr := s.kv.ReadDocument(ctx, s.rel()); readErr == nil {
				current = cur.Version
			}
			return Stored{}, &CASMismatchError{Expected: cas, Current: current}
		}
		return Stored{}, wrapVaultError(err)
	}
	return Stored{
		Found:    true,
		Revision: doc.Version,
		Updated:  doc.Updated,
		Envelope: env,
	}, nil
}

func wrapVaultError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, vault.ErrUnavailable) || errors.Is(err, vault.ErrSealed) || errors.Is(err, vault.ErrPermissionDenied) {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return err
}

// DecodeEnvelope strictly decodes a Vault KV v2 deployment config document,
// rejecting unknown keys, malformed JSON, and unsupported schema versions.
func DecodeEnvelope(raw []byte) (Envelope, error) {
	if err := configdocument.GuardJSON(raw, MaxDocumentBytes); err != nil {
		return Envelope{}, &ValidationError{Message: err.Error()}
	}
	walker := configdocument.Walker{Tag: "json"}
	cleaned, ignored, err := walker.StripJSON(raw, reflect.TypeFor[Envelope]())
	if err != nil {
		return Envelope{}, &ValidationError{Message: fmt.Sprintf("invalid JSON: %v", err)}
	}
	if len(ignored) > 0 {
		parts := make([]string, 0, len(ignored))
		for _, f := range ignored {
			parts = append(parts, f.Path+": "+f.Reason())
		}
		return Envelope{}, &ValidationError{Message: "unexpected fields in Vault deployment config: " + strings.Join(parts, "; ")}
	}
	var env Envelope
	if err := json.Unmarshal(cleaned, &env); err != nil {
		return Envelope{}, &ValidationError{Message: fmt.Sprintf("invalid deployment config: %v", err)}
	}
	if env.SchemaVersion != SchemaVersion {
		return Envelope{}, &ValidationError{Param: "schema_version", Message: fmt.Sprintf("unsupported schema_version %d (want %d)", env.SchemaVersion, SchemaVersion)}
	}
	return env, nil
}

// ValidateDocument validates all runtime fields present in doc against base.
func ValidateDocument(base *billing.Config, doc Document) error {
	if doc.PCICompliance != nil {
		v := billing.PCICompliance(strings.ToLower(strings.TrimSpace(string(*doc.PCICompliance))))
		if v == "" {
			return &ValidationError{Param: "pci_compliance", Message: fmt.Sprintf("must be %q or %q", billing.PCIComplianceSAQA, billing.PCIComplianceSAQD)}
		}
		if err := config.ValidatePCICompliance(v); err != nil {
			return &ValidationError{Param: "pci_compliance", Message: err.Error()}
		}
	}
	if doc.OutboundIPs != nil {
		if err := config.ValidateOutboundIPs(*doc.OutboundIPs); err != nil {
			return &ValidationError{Param: "outbound_ips", Message: err.Error()}
		}
	}
	if doc.RateLimits != nil {
		for name, bucket := range map[string]*billing.EffectiveRateLimit{
			"rate_limits.purchase":  doc.RateLimits.Purchase,
			"rate_limits.payment":   doc.RateLimits.Payment,
			"rate_limits.subscribe": doc.RateLimits.Subscribe,
			"rate_limits.webhook":   doc.RateLimits.Webhook,
		} {
			if bucket != nil && bucket.RequestsPerMinute < 0 {
				return &ValidationError{Param: name + ".requests_per_minute", Message: "must be >= 0 (0 disables limiting)"}
			}
		}
	}
	if doc.Captcha != nil {
		acct := billing.CaptchaAccount{
			Provider:  strings.TrimSpace(doc.Captcha.Provider),
			SiteKey:   strings.TrimSpace(doc.Captcha.SiteKey),
			SecretKey: strings.TrimSpace(doc.Captcha.SecretKey),
		}
		switch config.CaptchaProvider(acct) {
		case config.CaptchaProviderTurnstile, config.CaptchaProviderRecaptchaV3, config.CaptchaProviderHCaptcha:
		default:
			return &ValidationError{Param: "captcha.provider", Message: fmt.Sprintf("unsupported provider %q", acct.Provider)}
		}
		if (acct.SiteKey != "") != (acct.SecretKey != "") {
			return &ValidationError{Param: "captcha", Message: "captcha requires BOTH site_key and secret_key (set both to enable, neither to disable)"}
		}
	}
	if doc.CardVault != nil {
		tenantID := strings.TrimSpace(doc.CardVault.TenantID)
		kvMount := strings.Trim(strings.TrimSpace(doc.CardVault.KVMount), "/")
		if tenantID != "" || kvMount != "" {
			if !config.ValidCardVaultTenantID(tenantID) {
				return &ValidationError{Param: "card_vault.tenant_id", Message: "must be a single safe tenant identifier without spaces, /, \\, ?, #, %, or .."}
			}
			if kvMount != "" && !config.ValidVaultPath(kvMount) {
				return &ValidationError{Param: "card_vault.kv_mount", Message: "must be a plain Vault path"}
			}
			if kvMount == "" && config.MerchantConfigKVMount(base) == "" {
				return &ValidationError{Param: "card_vault.kv_mount", Message: "card_vault needs card_vault.kv_mount or vault.kv_mount"}
			}
		}
	}
	if doc.HyperSwitch != nil {
		apiBase := strings.TrimSpace(doc.HyperSwitch.APIBaseURL)
		sdkURL := strings.TrimSpace(doc.HyperSwitch.SDKURL)
		if apiBase != "" || sdkURL != "" {
			for key, raw := range map[string]string{"api_base_url": apiBase, "sdk_url": sdkURL} {
				u, err := url.Parse(raw)
				if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
					return &ValidationError{Param: "hyperswitch." + key, Message: "must be an absolute HTTPS URL without credentials, query or fragment"}
				}
				if u.Scheme == "http" {
					if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
						return &ValidationError{Param: "hyperswitch." + key, Message: "requires HTTPS outside a development sandbox literal loopback fixture"}
					}
				}
			}
		}
	}
	if doc.Solana != nil {
		if err := validateSolanaKeyDocs("solana.owners", doc.Solana.Owners); err != nil {
			return err
		}
		if err := validateSolanaKeyDocs("solana.crankers", doc.Solana.Crankers); err != nil {
			return err
		}
	}
	return nil
}

func validateSolanaKeyDocs(prefix string, list []SolanaCrankerDoc) error {
	seen := make(map[string]bool, len(list))
	for i, c := range list {
		mode := strings.TrimSpace(c.Mode)
		switch mode {
		case config.CrankerVaultTransit:
			key := strings.TrimSpace(c.Key)
			if key == "" || c.PrivateKey != "" {
				return &ValidationError{Param: fmt.Sprintf("%s[%d]", prefix, i), Message: "vault_transit names its Transit key and no private_key"}
			}
			if !transitKeyNameRe.MatchString(key) {
				return &ValidationError{Param: fmt.Sprintf("%s[%d].key", prefix, i), Message: "key must start with an alphanumeric character and contain only letters, digits, '.', '_' or '-'"}
			}
		case config.CrankerLocalKeypair:
			if c.Key != "" {
				return &ValidationError{Param: fmt.Sprintf("%s[%d]", prefix, i), Message: "local_keypair takes private_key, not key"}
			}
			if _, err := solanago.PrivateKeyFromBase58(strings.TrimSpace(c.PrivateKey)); err != nil {
				return &ValidationError{Param: fmt.Sprintf("%s[%d].private_key", prefix, i), Message: "private_key is not a base58 Solana keypair"}
			}
		default:
			return &ValidationError{Param: fmt.Sprintf("%s[%d].mode", prefix, i), Message: fmt.Sprintf("mode must be %s or %s", config.CrankerVaultTransit, config.CrankerLocalKeypair)}
		}
		name := config.SolanaCrankerName(billing.SolanaCrankerConfig{Mode: mode, Key: c.Key, PrivateKey: c.PrivateKey})
		if seen[name] {
			return &ValidationError{Param: fmt.Sprintf("%s[%d]", prefix, i), Message: name + " is listed twice"}
		}
		seen[name] = true
	}
	return nil
}
