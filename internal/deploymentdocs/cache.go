package deploymentdocs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	solanago "github.com/gagliardetto/solana-go"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/integrations/vault"
	"github.com/open-rails/openrails/internal/logx"
)

// Recheck bounds how late an out-of-band Vault edit is observed when no
// Postgres NOTIFY was sent.
const Recheck = 30 * time.Second

const (
	loadTimeout = 15 * time.Second
	sourceWait  = 10 * time.Second
)

// TransitKeyCreator is the subset of vault.TransitAdapter used to probe
// Transit availability, create Ed25519 cranker keys, and resolve public keys.
type TransitKeyCreator interface {
	Available(ctx context.Context) bool
	CreateEd25519Key(ctx context.Context, name string) ([]byte, error)
	PublicKey(ctx context.Context, name string) ([]byte, error)
}

// Cache serves the merged deployment runtime configuration from memory via an
// atomic pointer, reloading from Vault on Postgres NOTIFY or Recheck expiry,
// and keeping the last known good effective configuration during brief Vault
// outages or invalid out-of-band documents.
type Cache struct {
	source  Source
	base    billing.Config
	pins    map[string]config.LockSource
	transit TransitKeyCreator
	now     func() time.Time
	baseCtx context.Context
	stop    context.CancelFunc
	wg      sync.WaitGroup

	effective       atomic.Pointer[billing.Config]
	checkedUnixNano atomic.Int64
	reloadFailing   atomic.Bool

	refreshMu  sync.Mutex
	closed     bool
	refreshing bool
	again      bool

	hookMu sync.Mutex

	mu          sync.RWMutex
	stored      Stored
	shadowed    map[string]bool
	degraded    map[string]string
	lastInvalid string
	onChange    []func(context.Context, *billing.Config)
	announce    func(context.Context) error
	incident    func(ctx context.Context, reason string)
	solanaArmed func() bool
	Log         *slog.Logger
}

// NewCache builds a deployment configuration cache rooted at base with pins
// and source (nil source defaults to ReadOnlySource).
func NewCache(logger *slog.Logger, base billing.Config, pins map[string]config.LockSource, source Source) *Cache {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if source == nil {
		source = ReadOnlySource{}
	}
	baseWithDefaults := cloneBillingConfig(base.WithDefaults())
	if norm, err := config.NormalizeOutboundIPs(baseWithDefaults.OutboundIPs); err == nil {
		baseWithDefaults.OutboundIPs = norm
	}
	baseCtx, stop := context.WithCancel(context.Background())
	c := &Cache{
		source:  source,
		base:    baseWithDefaults,
		pins:    config.ClonePins(pins),
		now:     time.Now,
		baseCtx: baseCtx,
		stop:    stop,
		Log:     logger,
	}
	eff := cloneBillingConfig(baseWithDefaults)
	c.effective.Store(&eff)
	return c
}

// SetTransit attaches the optional Vault Transit adapter for cranker key
// generation and public-key resolution.
func (c *Cache) SetTransit(t TransitKeyCreator) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.transit = t
}

// SetAnnounce registers the replica invalidation announcer (Postgres NOTIFY).
func (c *Cache) SetAnnounce(fn func(context.Context) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.announce = fn
}

// SetIncidentReporter registers the callback that raises (reason != "") or
// resolves (reason == "") the deployment-scoped config.invalid incident.
func (c *Cache) SetIncidentReporter(fn func(ctx context.Context, reason string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.incident = fn
}

// SetSolanaArmedFunc registers the live runtime reader for whether Solana
// rebilling crankers are currently armed, so GET /v1/deployment/configuration
// matches Runtime.SolanaRebillingArmed().
func (c *Cache) SetSolanaArmedFunc(fn func() bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.solanaArmed = fn
}

// OnChange registers a hook invoked whenever the effective configuration
// changes after a reload or write.
func (c *Cache) OnChange(fn func(context.Context, *billing.Config)) {
	if fn == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onChange = append(c.onChange, fn)
}

// Close stops background refreshes and waits for any in-flight refresh to end.
func (c *Cache) Close() {
	if c == nil {
		return
	}
	c.refreshMu.Lock()
	if c.closed {
		c.refreshMu.Unlock()
		return
	}
	c.closed = true
	c.stop()
	c.refreshMu.Unlock()
	c.wg.Wait()
}

// Writable reports whether deployment configuration is backed by Vault KV v2.
func (c *Cache) Writable() bool {
	return c != nil && c.source != nil && c.source.Writable()
}

// VaultPath returns the full Vault KV v2 data path, or "" if read-only.
func (c *Cache) VaultPath() string {
	if c == nil || c.source == nil {
		return ""
	}
	return c.source.VaultPath()
}

// Effective returns the current merged runtime configuration lock-free. When
// Vault is writable and Recheck has elapsed, a background refresh is triggered.
func (c *Cache) Effective() *billing.Config {
	if c == nil {
		return nil
	}
	if c.source.Writable() {
		last := c.checkedUnixNano.Load()
		if last > 0 && c.now().UnixNano()-last >= int64(Recheck) {
			c.refreshAsync()
		}
	}
	return c.effective.Load()
}

// Invalidate triggers an asynchronous reload from Vault (e.g. after Postgres NOTIFY).
func (c *Cache) Invalidate() {
	if c == nil || !c.source.Writable() {
		return
	}
	c.refreshAsync()
}

func (c *Cache) refreshAsync() {
	c.refreshMu.Lock()
	if c.closed {
		c.refreshMu.Unlock()
		return
	}
	c.again = true
	if c.refreshing {
		c.refreshMu.Unlock()
		return
	}
	c.refreshing = true
	c.wg.Add(1)
	c.refreshMu.Unlock()

	go func() {
		defer c.wg.Done()
		for {
			c.refreshMu.Lock()
			if c.closed || !c.again {
				c.refreshing = false
				c.refreshMu.Unlock()
				return
			}
			c.again = false
			c.refreshMu.Unlock()

			ctx, cancel := context.WithTimeout(c.baseCtx, loadTimeout)
			err := c.Reload(ctx)
			cancel()
			switch {
			case err != nil && !c.reloadFailing.Swap(true):
				c.Log.WarnContext(c.baseCtx, "deployment config: reload failed; serving last known good configuration", logx.Err(err))
			case err != nil:
				c.Log.DebugContext(c.baseCtx, "deployment config: reload failed; serving last known good configuration", logx.Err(err))
			case c.reloadFailing.Swap(false):
				c.Log.InfoContext(c.baseCtx, "deployment config: reloads again")
			}
		}
	}()
}

// Reload reads the current deployment configuration from Vault and applies it.
// On transient Vault errors or invalid documents, the last known good effective
// configuration continues serving (stale-on-error resilience).
func (c *Cache) Reload(ctx context.Context) error {
	if c == nil || !c.source.Writable() {
		return nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, sourceWait)
	defer cancel()
	stored, err := c.source.Load(waitCtx)
	now := c.now()
	c.checkedUnixNano.Store(now.UnixNano())
	if err != nil {
		var valErr *ValidationError
		if errors.As(err, &valErr) {
			c.recordDocumentError(ctx, valErr.Error())
		} else {
			c.recordVaultError(ctx, err)
		}
		return err
	}
	if stored.Found {
		if err := ValidateDocument(&c.base, stored.Envelope.Config); err != nil {
			c.recordDocumentError(ctx, err.Error())
			return err
		}
	}
	c.applyStored(ctx, stored)
	return nil
}

func (c *Cache) recordVaultError(ctx context.Context, err error) {
	c.Log.WarnContext(ctx, "deployment config: Vault read failed; serving last known good configuration", logx.Err(err))
	c.mu.Lock()
	if c.degraded == nil {
		c.degraded = map[string]string{}
	}
	c.degraded["vault"] = sanitizeVaultDegradedReason(err)
	c.mu.Unlock()
}

func sanitizeVaultDegradedReason(err error) string {
	switch {
	case errors.Is(err, vault.ErrSealed):
		return "Vault is sealed"
	case errors.Is(err, vault.ErrPermissionDenied):
		return "Vault permission denied"
	case errors.Is(err, context.DeadlineExceeded):
		return "Vault request timed out"
	case errors.Is(err, vault.ErrUnavailable), errors.Is(err, ErrUnavailable):
		return "Vault is unavailable"
	default:
		return "Vault read failed"
	}
}

func (c *Cache) recordDocumentError(ctx context.Context, reason string) {
	c.mu.Lock()
	if c.degraded == nil {
		c.degraded = map[string]string{}
	}
	c.degraded["document"] = reason
	delete(c.degraded, "vault")
	changed := c.lastInvalid != reason
	c.lastInvalid = reason
	reporter := c.incident
	c.mu.Unlock()
	if changed {
		c.Log.ErrorContext(ctx, "deployment config: Vault document is invalid; keeping last known good configuration", "reason", reason)
		if reporter != nil {
			reporter(ctx, reason)
		}
	}
}

func (c *Cache) applyStored(ctx context.Context, stored Stored) {
	c.hookMu.Lock()
	defer c.hookMu.Unlock()

	c.mu.Lock()
	if stored.Revision < c.stored.Revision {
		c.mu.Unlock()
		return
	}
	eff, shadowed := Merge(c.base, c.pins, stored.Envelope.Config)
	c.stored = stored
	c.shadowed = shadowed
	c.degraded = nil
	hadInvalid := c.lastInvalid != ""
	c.lastInvalid = ""
	hooks := slices.Clone(c.onChange)
	reporter := c.incident
	c.effective.Store(&eff)
	c.checkedUnixNano.Store(c.now().UnixNano())
	c.mu.Unlock()

	if hadInvalid && reporter != nil {
		reporter(ctx, "")
	}
	for _, fn := range hooks {
		fn(ctx, &eff)
	}
}

// Merge merges a Vault Document onto base under pins: pinned keys always keep
// base's value (and are flagged in shadowed when Vault also specifies them).
func Merge(base billing.Config, pins map[string]config.LockSource, doc Document) (billing.Config, map[string]bool) {
	eff := cloneBillingConfig(base.WithDefaults())
	shadowed := map[string]bool{}

	if doc.PCICompliance != nil {
		if _, locked := pins[config.LockKeyPCICompliance]; locked {
			shadowed[config.LockKeyPCICompliance] = true
		} else {
			eff.PCICompliance = billing.PCICompliance(strings.ToLower(strings.TrimSpace(string(*doc.PCICompliance))))
		}
	}
	if doc.OutboundIPs != nil {
		if _, locked := pins[config.LockKeyOutboundIPs]; locked {
			shadowed[config.LockKeyOutboundIPs] = true
		} else if norm, err := config.NormalizeOutboundIPs(*doc.OutboundIPs); err == nil {
			eff.OutboundIPs = norm
		}
	} else if norm, err := config.NormalizeOutboundIPs(eff.OutboundIPs); err == nil {
		eff.OutboundIPs = norm
	}
	if doc.RateLimits != nil {
		mergeBucket := func(lockKey string, dst **billing.RateLimit, src *billing.EffectiveRateLimit) {
			if src == nil {
				return
			}
			if _, locked := pins[lockKey]; locked {
				shadowed[lockKey] = true
				return
			}
			*dst = &billing.RateLimit{RequestsPerMinute: src.RequestsPerMinute}
		}
		mergeBucket(config.LockKeyRateLimitsPurchase, &eff.RateLimits.Purchase, doc.RateLimits.Purchase)
		mergeBucket(config.LockKeyRateLimitsPayment, &eff.RateLimits.Payment, doc.RateLimits.Payment)
		mergeBucket(config.LockKeyRateLimitsSubscribe, &eff.RateLimits.Subscribe, doc.RateLimits.Subscribe)
		mergeBucket(config.LockKeyRateLimitsWebhook, &eff.RateLimits.Webhook, doc.RateLimits.Webhook)
	}
	if doc.Captcha != nil {
		if _, locked := pins[config.LockKeyCaptcha]; locked {
			shadowed[config.LockKeyCaptcha] = true
		} else {
			eff.Captcha = billing.CaptchaAccount{
				Provider:  strings.TrimSpace(doc.Captcha.Provider),
				SiteKey:   strings.TrimSpace(doc.Captcha.SiteKey),
				SecretKey: strings.TrimSpace(doc.Captcha.SecretKey),
			}
		}
	}
	if doc.CardVault != nil {
		if _, locked := pins[config.LockKeyCardVault]; locked {
			shadowed[config.LockKeyCardVault] = true
		} else {
			eff.CardVault = billing.CardVaultConfig{
				TenantID: strings.TrimSpace(doc.CardVault.TenantID),
				KVMount:  strings.Trim(strings.TrimSpace(doc.CardVault.KVMount), "/"),
			}
		}
	}
	if doc.HyperSwitch != nil {
		if _, locked := pins[config.LockKeyHyperSwitch]; locked {
			shadowed[config.LockKeyHyperSwitch] = true
		} else {
			eff.HyperSwitch = billing.HyperSwitchConfig{
				APIBaseURL: strings.TrimSpace(doc.HyperSwitch.APIBaseURL),
				SDKURL:     strings.TrimSpace(doc.HyperSwitch.SDKURL),
			}
		}
	}
	if doc.Solana != nil && doc.Solana.Owners != nil {
		if _, locked := pins[config.LockKeySolanaOwners]; locked {
			shadowed[config.LockKeySolanaOwners] = true
		} else {
			owners := make([]billing.SolanaCrankerConfig, 0, len(doc.Solana.Owners))
			for _, k := range doc.Solana.Owners {
				owners = append(owners, billing.SolanaCrankerConfig{
					Mode:       strings.TrimSpace(k.Mode),
					Key:        strings.TrimSpace(k.Key),
					PrivateKey: strings.TrimSpace(k.PrivateKey),
				})
			}
			eff.Solana.Owners = owners
		}
	}
	if doc.Solana != nil && doc.Solana.Crankers != nil {
		if _, locked := pins[config.LockKeySolanaCrankers]; locked {
			shadowed[config.LockKeySolanaCrankers] = true
		} else {
			crankers := make([]billing.SolanaCrankerConfig, 0, len(doc.Solana.Crankers))
			for _, k := range doc.Solana.Crankers {
				crankers = append(crankers, billing.SolanaCrankerConfig{
					Mode:       strings.TrimSpace(k.Mode),
					Key:        strings.TrimSpace(k.Key),
					PrivateKey: strings.TrimSpace(k.PrivateKey),
				})
			}
			eff.Solana.Crankers = crankers
		}
	}

	eff = eff.WithDefaults()
	if len(shadowed) == 0 {
		shadowed = nil
	}
	return eff, shadowed
}

// State refreshes from Vault (when writable) and returns the redacted runtime
// configuration state.
func (c *Cache) State(ctx context.Context) (billing.DeploymentConfigurationState, error) {
	if c.source.Writable() {
		_ = c.Reload(ctx)
	}
	return c.snapshotState(ctx), nil
}

func (c *Cache) snapshotState(ctx context.Context) billing.DeploymentConfigurationState {
	eff := c.effective.Load()
	c.mu.RLock()
	stored := c.stored
	shadowed := maps.Clone(c.shadowed)
	degraded := maps.Clone(c.degraded)
	transit := c.transit
	solanaArmedFn := c.solanaArmed
	c.mu.RUnlock()

	var updatedAt *time.Time
	if !stored.Updated.IsZero() {
		t := stored.Updated.UTC()
		updatedAt = &t
	}
	var auditCopy *billing.DeploymentConfigAudit
	if stored.Envelope.Audit != nil {
		a := *stored.Envelope.Audit
		auditCopy = &a
	}

	toEffective := func(list []billing.SolanaCrankerConfig) []billing.EffectiveSolanaCranker {
		out := make([]billing.EffectiveSolanaCranker, 0, len(list))
		for _, k := range list {
			entry := billing.EffectiveSolanaCranker{
				Mode: strings.TrimSpace(k.Mode),
			}
			switch entry.Mode {
			case config.CrankerVaultTransit:
				entry.Key = strings.TrimSpace(k.Key)
				if transit != nil && entry.Key != "" {
					if rawPub, err := transit.PublicKey(ctx, entry.Key); err == nil && len(rawPub) == 32 {
						entry.PublicKey = solanago.PublicKeyFromBytes(rawPub).String()
					}
				}
			case config.CrankerLocalKeypair:
				entry.PrivateKeySet = strings.TrimSpace(k.PrivateKey) != ""
				if pk, err := solanago.PrivateKeyFromBase58(strings.TrimSpace(k.PrivateKey)); err == nil {
					entry.PublicKey = pk.PublicKey().String()
				}
			}
			out = append(out, entry)
		}
		return out
	}
	var owners []billing.EffectiveSolanaCranker
	if len(eff.Solana.Owners) > 0 {
		owners = toEffective(eff.Solana.Owners)
	}
	crankers := toEffective(eff.Solana.Crankers)

	transitAvail := transit != nil && transit.Available(ctx)
	solanaArmed := len(eff.Solana.Owners) > 0 || len(eff.Solana.Crankers) > 0
	if solanaArmedFn != nil {
		solanaArmed = solanaArmedFn()
	}

	return billing.DeploymentConfigurationState{
		Writable:  c.source.Writable(),
		Revision:  stored.Revision,
		UpdatedAt: updatedAt,
		VaultPath: c.source.VaultPath(),
		Effective: billing.EffectiveDeploymentConfig{
			PCICompliance: eff.PCICompliance,
			OutboundIPs:   slices.Clone(eff.OutboundIPs),
			RateLimits: billing.EffectiveRateLimits{
				Purchase:  billing.EffectiveRateLimit{RequestsPerMinute: derefRateLimit(eff.RateLimits.Purchase)},
				Payment:   billing.EffectiveRateLimit{RequestsPerMinute: derefRateLimit(eff.RateLimits.Payment)},
				Subscribe: billing.EffectiveRateLimit{RequestsPerMinute: derefRateLimit(eff.RateLimits.Subscribe)},
				Webhook:   billing.EffectiveRateLimit{RequestsPerMinute: derefRateLimit(eff.RateLimits.Webhook)},
			},
			Captcha: billing.EffectiveCaptcha{
				Provider:     config.CaptchaProvider(eff.Captcha),
				SiteKey:      strings.TrimSpace(eff.Captcha.SiteKey),
				SecretKeySet: strings.TrimSpace(eff.Captcha.SecretKey) != "",
				Enabled:      config.CaptchaEnabled(eff.Captcha),
			},
			CardVault: billing.EffectiveCardVault{
				TenantID: strings.TrimSpace(eff.CardVault.TenantID),
				KVMount:  strings.TrimSpace(eff.CardVault.KVMount),
			},
			HyperSwitch: billing.EffectiveHyperSwitch{
				APIBaseURL: strings.TrimSpace(eff.HyperSwitch.APIBaseURL),
				SDKURL:     strings.TrimSpace(eff.HyperSwitch.SDKURL),
			},
			Solana: billing.EffectiveSolana{
				Owners:   owners,
				Crankers: crankers,
			},
			SolanaRebillingArmed:  solanaArmed,
			VaultTransitAvailable: transitAvail,
		},
		Locks:         config.LocksView(c.pins),
		VaultShadowed: shadowed,
		Audit:         auditCopy,
		Degraded:      degraded,
	}
}

// Update merges params into Vault KV v2 with check-and-set, refusing any
// locked field with LockedError and preserving existing write-only secrets
// when omitted.
func (c *Cache) Update(ctx context.Context, params billing.UpdateDeploymentConfigurationParams, audit billing.DeploymentConfigAudit) (billing.DeploymentConfigurationState, error) {
	if !c.source.Writable() {
		return billing.DeploymentConfigurationState{}, ErrReadOnly
	}
	if locked := c.checkLocked(params); len(locked) > 0 {
		return billing.DeploymentConfigurationState{}, &LockedError{Fields: locked}
	}

	waitCtx, cancel := context.WithTimeout(ctx, sourceWait)
	defer cancel()

	current, err := c.source.Load(waitCtx)
	if err != nil {
		// Allow replacing an invalid out-of-band Vault document when the caller
		// explicitly supplies its revision as expected_revision.
		var valErr *ValidationError
		if !errors.As(err, &valErr) || params.ExpectedRevision == nil || *params.ExpectedRevision != current.Revision {
			return billing.DeploymentConfigurationState{}, err
		}
		current.Envelope = Envelope{SchemaVersion: SchemaVersion}
	}
	if params.ExpectedRevision != nil && *params.ExpectedRevision != current.Revision {
		return billing.DeploymentConfigurationState{}, &CASMismatchError{
			Expected: *params.ExpectedRevision,
			Current:  current.Revision,
		}
	}

	if params.PCICompliance != nil {
		requested := billing.PCICompliance(strings.ToLower(strings.TrimSpace(string(*params.PCICompliance))))
		curEff, _ := Merge(c.base, c.pins, current.Envelope.Config)
		if curEff.PCICompliance != billing.PCIComplianceSAQD && requested == billing.PCIComplianceSAQD {
			if !params.AttestSAQD {
				return billing.DeploymentConfigurationState{}, &ValidationError{
					Param:   "attest_saq_d",
					Message: "transitioning pci_compliance to saq_d brings the deployment into raw-PAN PCI scope and requires attest_saq_d: true and a non-empty reason",
				}
			}
			if strings.TrimSpace(params.Reason) == "" && strings.TrimSpace(audit.Reason) == "" {
				return billing.DeploymentConfigurationState{}, &ValidationError{
					Param:   "reason",
					Message: "transitioning pci_compliance to saq_d requires a non-empty reason",
				}
			}
		}
	}

	nextDoc, err := c.mergePatch(current.Envelope.Config, params)
	if err != nil {
		return billing.DeploymentConfigurationState{}, err
	}
	if err := ValidateDocument(&c.base, nextDoc); err != nil {
		return billing.DeploymentConfigurationState{}, err
	}

	if params.Reason != "" && audit.Reason == "" {
		audit.Reason = strings.TrimSpace(params.Reason)
	}
	env := Envelope{
		SchemaVersion: SchemaVersion,
		Config:        nextDoc,
		Audit:         &audit,
	}
	cas := current.Revision
	if params.ExpectedRevision != nil {
		cas = *params.ExpectedRevision
	}
	written, err := c.source.Put(waitCtx, env, cas)
	if err != nil {
		return billing.DeploymentConfigurationState{}, err
	}

	c.applyStored(ctx, written)
	c.announceEdit(ctx)
	return c.snapshotState(ctx), nil
}

// GenerateSolanaCranker explicitly creates a new Solana cranker key in Vault
// Transit (when available) or as an in-memory Ed25519 keypair stored directly
// in Vault KV v2, appends it to solana.crankers via CAS, and returns the
// updated redacted state including the new cranker's public_key.
func (c *Cache) GenerateSolanaCranker(ctx context.Context, params billing.GenerateSolanaCrankerParams, audit billing.DeploymentConfigAudit) (billing.DeploymentConfigurationState, error) {
	if !c.source.Writable() {
		return billing.DeploymentConfigurationState{}, ErrReadOnly
	}
	if src, locked := c.pins[config.LockKeySolanaCrankers]; locked {
		return billing.DeploymentConfigurationState{}, &LockedError{
			Fields: map[string]billing.DeploymentConfigLock{
				config.LockKeySolanaCrankers: {
					Source: string(src),
					Hint:   config.LockHint(config.LockKeySolanaCrankers, src),
				},
			},
		}
	}
	keyName := strings.TrimSpace(params.KeyName)
	if keyName != "" && !transitKeyNameRe.MatchString(keyName) {
		return billing.DeploymentConfigurationState{}, &ValidationError{
			Param:   "key_name",
			Message: "key_name must start with an alphanumeric character and contain only letters, digits, '.', '_' or '-'",
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, sourceWait)
	defer cancel()

	current, err := c.source.Load(waitCtx)
	if err != nil {
		return billing.DeploymentConfigurationState{}, err
	}
	if params.ExpectedRevision != nil && *params.ExpectedRevision != current.Revision {
		return billing.DeploymentConfigurationState{}, &CASMismatchError{
			Expected: *params.ExpectedRevision,
			Current:  current.Revision,
		}
	}

	c.mu.RLock()
	transit := c.transit
	c.mu.RUnlock()

	if keyName != "" && transit == nil {
		return billing.DeploymentConfigurationState{}, fmt.Errorf("%w: key_name requires Vault Transit, which is not configured", ErrUnavailable)
	}

	existingCrankers := current.Envelope.Config.Solana
	if (existingCrankers == nil || existingCrankers.Crankers == nil) && len(c.base.Solana.Crankers) > 0 {
		inherited := make([]SolanaCrankerDoc, 0, len(c.base.Solana.Crankers))
		for _, k := range c.base.Solana.Crankers {
			inherited = append(inherited, SolanaCrankerDoc{
				Mode:       strings.TrimSpace(k.Mode),
				Key:        strings.TrimSpace(k.Key),
				PrivateKey: strings.TrimSpace(k.PrivateKey),
			})
		}
		if existingCrankers == nil {
			existingCrankers = &SolanaDoc{Crankers: inherited}
		} else {
			cloned := *existingCrankers
			cloned.Crankers = inherited
			existingCrankers = &cloned
		}
	}

	var newCranker SolanaCrankerDoc
	usedTransit := false
	if transit != nil {
		name := keyName
		if name == "" {
			name = defaultTransitCrankerKeyName()
		}
		if existingCrankers != nil {
			for _, existing := range existingCrankers.Crankers {
				if strings.TrimSpace(existing.Mode) == config.CrankerVaultTransit && strings.TrimSpace(existing.Key) == name {
					return billing.DeploymentConfigurationState{}, &ValidationError{
						Param:   "key_name",
						Message: fmt.Sprintf("vault_transit:%s is already listed in solana.crankers", name),
					}
				}
			}
		}
		_, err := transit.CreateEd25519Key(waitCtx, name)
		switch {
		case err == nil:
			newCranker = SolanaCrankerDoc{Mode: config.CrankerVaultTransit, Key: name}
			usedTransit = true
		case errors.Is(err, vault.ErrTransitUnavailable):
			if keyName != "" {
				return billing.DeploymentConfigurationState{}, fmt.Errorf("%w: Vault Transit is unavailable for explicit key_name %q", ErrUnavailable, keyName)
			}
			// KV-only Vault without Transit mounted: fall back cleanly to KV local_keypair.
		default:
			return billing.DeploymentConfigurationState{}, wrapVaultError(fmt.Errorf("deployment config: create Vault Transit Solana cranker key: %w", err))
		}
	}
	if !usedTransit {
		priv, err := solanago.NewRandomPrivateKey()
		if err != nil {
			return billing.DeploymentConfigurationState{}, fmt.Errorf("deployment config: generate Solana keypair: %w", err)
		}
		newCranker = SolanaCrankerDoc{
			Mode:       config.CrankerLocalKeypair,
			PrivateKey: priv.String(),
		}
	}

	nextDoc := current.Envelope.Config.Clone()
	if nextDoc.Solana == nil {
		nextDoc.Solana = &SolanaDoc{}
	}
	if nextDoc.Solana.Crankers == nil {
		if existingCrankers != nil && existingCrankers.Crankers != nil {
			nextDoc.Solana.Crankers = slices.Clone(existingCrankers.Crankers)
		} else {
			nextDoc.Solana.Crankers = []SolanaCrankerDoc{}
		}
	}
	nextDoc.Solana.Crankers = append(nextDoc.Solana.Crankers, newCranker)

	if err := ValidateDocument(&c.base, nextDoc); err != nil {
		return billing.DeploymentConfigurationState{}, err
	}
	if params.Reason != "" && audit.Reason == "" {
		audit.Reason = strings.TrimSpace(params.Reason)
	}
	if audit.Reason == "" {
		audit.Reason = "Generated Solana cranker key"
	}
	env := Envelope{
		SchemaVersion: SchemaVersion,
		Config:        nextDoc,
		Audit:         &audit,
	}
	cas := current.Revision
	if params.ExpectedRevision != nil {
		cas = *params.ExpectedRevision
	}
	written, err := c.source.Put(waitCtx, env, cas)
	if err != nil {
		return billing.DeploymentConfigurationState{}, err
	}

	c.applyStored(ctx, written)
	c.announceEdit(ctx)
	return c.snapshotState(ctx), nil
}

func (c *Cache) announceEdit(ctx context.Context) {
	c.mu.RLock()
	announce := c.announce
	c.mu.RUnlock()
	if announce == nil {
		return
	}
	if err := announce(ctx); err != nil {
		c.Log.WarnContext(ctx, "deployment config: announcing edit failed; other replicas see it within the recheck", logx.Err(err))
	}
}

func (c *Cache) checkLocked(params billing.UpdateDeploymentConfigurationParams) map[string]billing.DeploymentConfigLock {
	if len(c.pins) == 0 {
		return nil
	}
	locked := map[string]billing.DeploymentConfigLock{}
	check := func(key string) {
		if src, ok := c.pins[key]; ok {
			locked[key] = billing.DeploymentConfigLock{
				Source: string(src),
				Hint:   config.LockHint(key, src),
			}
		}
	}
	if params.PCICompliance != nil {
		check(config.LockKeyPCICompliance)
	}
	if params.OutboundIPs != nil {
		check(config.LockKeyOutboundIPs)
	}
	if params.RateLimits != nil {
		if params.RateLimits.Purchase != nil {
			check(config.LockKeyRateLimitsPurchase)
		}
		if params.RateLimits.Payment != nil {
			check(config.LockKeyRateLimitsPayment)
		}
		if params.RateLimits.Subscribe != nil {
			check(config.LockKeyRateLimitsSubscribe)
		}
		if params.RateLimits.Webhook != nil {
			check(config.LockKeyRateLimitsWebhook)
		}
	}
	if params.Captcha != nil {
		check(config.LockKeyCaptcha)
	}
	if params.CardVault != nil {
		check(config.LockKeyCardVault)
	}
	if params.HyperSwitch != nil {
		check(config.LockKeyHyperSwitch)
	}
	if params.Solana != nil && params.Solana.Owners != nil {
		check(config.LockKeySolanaOwners)
	}
	if params.Solana != nil && params.Solana.Crankers != nil {
		check(config.LockKeySolanaCrankers)
	}
	if len(locked) == 0 {
		return nil
	}
	return locked
}

func (c *Cache) mergePatch(cur Document, params billing.UpdateDeploymentConfigurationParams) (Document, error) {
	next := cur.Clone()

	if params.PCICompliance != nil {
		v := billing.PCICompliance(strings.ToLower(strings.TrimSpace(string(*params.PCICompliance))))
		next.PCICompliance = &v
	}

	if params.OutboundIPs != nil {
		norm, err := config.NormalizeOutboundIPs(*params.OutboundIPs)
		if err != nil {
			return Document{}, &ValidationError{Param: "outbound_ips", Message: err.Error()}
		}
		if norm == nil {
			norm = []string{}
		}
		next.OutboundIPs = &norm
	}

	if params.RateLimits != nil {
		if next.RateLimits == nil {
			next.RateLimits = &RateLimitsDoc{}
		}
		if params.RateLimits.Purchase != nil {
			v := *params.RateLimits.Purchase
			next.RateLimits.Purchase = &v
		}
		if params.RateLimits.Payment != nil {
			v := *params.RateLimits.Payment
			next.RateLimits.Payment = &v
		}
		if params.RateLimits.Subscribe != nil {
			v := *params.RateLimits.Subscribe
			next.RateLimits.Subscribe = &v
		}
		if params.RateLimits.Webhook != nil {
			v := *params.RateLimits.Webhook
			next.RateLimits.Webhook = &v
		}
	}

	if params.Captcha != nil {
		capDoc := CaptchaDoc{Provider: config.CaptchaProviderTurnstile}
		if next.Captcha != nil {
			capDoc = *next.Captcha
		}
		if params.Captcha.Provider != nil {
			capDoc.Provider = strings.TrimSpace(*params.Captcha.Provider)
		}
		if params.Captcha.SiteKey != nil {
			capDoc.SiteKey = strings.TrimSpace(*params.Captcha.SiteKey)
		}
		if params.Captcha.SecretKey != nil {
			capDoc.SecretKey = strings.TrimSpace(*params.Captcha.SecretKey)
		}
		next.Captcha = &capDoc
	}

	if params.CardVault != nil {
		cvDoc := CardVaultDoc{}
		if next.CardVault != nil {
			cvDoc = *next.CardVault
		}
		if params.CardVault.TenantID != nil {
			cvDoc.TenantID = strings.TrimSpace(*params.CardVault.TenantID)
		}
		if params.CardVault.KVMount != nil {
			cvDoc.KVMount = strings.Trim(strings.TrimSpace(*params.CardVault.KVMount), "/")
		}
		next.CardVault = &cvDoc
	}

	if params.HyperSwitch != nil {
		hsDoc := HyperSwitchDoc{}
		if next.HyperSwitch != nil {
			hsDoc = *next.HyperSwitch
		}
		if params.HyperSwitch.APIBaseURL != nil {
			hsDoc.APIBaseURL = strings.TrimSpace(*params.HyperSwitch.APIBaseURL)
		}
		if params.HyperSwitch.SDKURL != nil {
			hsDoc.SDKURL = strings.TrimSpace(*params.HyperSwitch.SDKURL)
		}
		next.HyperSwitch = &hsDoc
	}

	if params.Solana != nil && (params.Solana.Owners != nil || params.Solana.Crankers != nil) {
		existingByPub := map[string]string{}
		collectLocal := func(docs []SolanaCrankerDoc) {
			for _, k := range docs {
				if strings.TrimSpace(k.Mode) == config.CrankerLocalKeypair {
					if pk, err := solanago.PrivateKeyFromBase58(strings.TrimSpace(k.PrivateKey)); err == nil {
						existingByPub[pk.PublicKey().String()] = strings.TrimSpace(k.PrivateKey)
					}
				}
			}
		}
		collectBase := func(cfgs []billing.SolanaCrankerConfig) {
			for _, k := range cfgs {
				if strings.TrimSpace(k.Mode) == config.CrankerLocalKeypair {
					if pk, err := solanago.PrivateKeyFromBase58(strings.TrimSpace(k.PrivateKey)); err == nil {
						if _, exists := existingByPub[pk.PublicKey().String()]; !exists {
							existingByPub[pk.PublicKey().String()] = strings.TrimSpace(k.PrivateKey)
						}
					}
				}
			}
		}
		if cur.Solana != nil {
			collectLocal(cur.Solana.Owners)
			collectLocal(cur.Solana.Crankers)
		}
		collectBase(c.base.Solana.Owners)
		collectBase(c.base.Solana.Crankers)

		resolveList := func(prefix string, inputs []billing.SolanaCrankerInput) ([]SolanaCrankerDoc, error) {
			list := make([]SolanaCrankerDoc, 0, len(inputs))
			for i, in := range inputs {
				mode := strings.TrimSpace(in.Mode)
				switch mode {
				case config.CrankerVaultTransit:
					list = append(list, SolanaCrankerDoc{
						Mode: mode,
						Key:  strings.TrimSpace(in.Key),
					})
				case config.CrankerLocalKeypair:
					priv := strings.TrimSpace(in.PrivateKey)
					if priv == "" {
						pub := strings.TrimSpace(in.PublicKey)
						if pub == "" {
							return nil, &ValidationError{
								Param:   fmt.Sprintf("%s[%d]", prefix, i),
								Message: "local_keypair requires private_key or an existing public_key",
							}
						}
						storedPriv, ok := existingByPub[pub]
						if !ok {
							return nil, &ValidationError{
								Param:   fmt.Sprintf("%s[%d].public_key", prefix, i),
								Message: fmt.Sprintf("unknown local_keypair public_key %q; provide private_key", pub),
							}
						}
						priv = storedPriv
					}
					list = append(list, SolanaCrankerDoc{
						Mode:       mode,
						PrivateKey: priv,
					})
				default:
					return nil, &ValidationError{
						Param:   fmt.Sprintf("%s[%d].mode", prefix, i),
						Message: fmt.Sprintf("mode must be %s or %s", config.CrankerVaultTransit, config.CrankerLocalKeypair),
					}
				}
			}
			return list, nil
		}

		if next.Solana == nil {
			next.Solana = &SolanaDoc{}
		}
		if params.Solana.Owners != nil {
			list, err := resolveList("solana.owners", *params.Solana.Owners)
			if err != nil {
				return Document{}, err
			}
			next.Solana.Owners = list
		}
		if params.Solana.Crankers != nil {
			list, err := resolveList("solana.crankers", *params.Solana.Crankers)
			if err != nil {
				return Document{}, err
			}
			next.Solana.Crankers = list
		}
	}

	return next, nil
}

func defaultTransitCrankerKeyName() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "openrails-solana-cranker-" + hex.EncodeToString(b[:])
}

func derefRateLimit(rl *billing.RateLimit) int {
	if rl == nil {
		return 0
	}
	return rl.RequestsPerMinute
}

func cloneBillingConfig(in billing.Config) billing.Config {
	out := in
	if in.TrustedProxies != nil {
		out.TrustedProxies = slices.Clone(in.TrustedProxies)
	}
	if in.OutboundIPs != nil {
		out.OutboundIPs = slices.Clone(in.OutboundIPs)
	}
	if in.RateLimits.Purchase != nil {
		v := *in.RateLimits.Purchase
		out.RateLimits.Purchase = &v
	}
	if in.RateLimits.Payment != nil {
		v := *in.RateLimits.Payment
		out.RateLimits.Payment = &v
	}
	if in.RateLimits.Subscribe != nil {
		v := *in.RateLimits.Subscribe
		out.RateLimits.Subscribe = &v
	}
	if in.RateLimits.Webhook != nil {
		v := *in.RateLimits.Webhook
		out.RateLimits.Webhook = &v
	}
	if in.Solana.Owners != nil {
		out.Solana.Owners = slices.Clone(in.Solana.Owners)
	}
	if in.Solana.Crankers != nil {
		out.Solana.Crankers = slices.Clone(in.Solana.Crankers)
	}
	return out
}
