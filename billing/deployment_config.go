package billing

import "time"

// DeploymentConfigLock describes a higher-precedence source that pins a
// deployment configuration field or section so runtime edits in Vault cannot
// override it.
type DeploymentConfigLock struct {
	// Source names the locking layer: "config_file", "secret_file", "env", or "code".
	Source string `json:"source"`
	// Hint explains how to unlock the field (for example, which file key or env var to unset).
	Hint string `json:"hint,omitempty"`
}

// DeploymentConfigAudit records who wrote a Vault deployment configuration
// revision and why.
type DeploymentConfigAudit struct {
	// Actor is the verified subject identifier of the operator or tool.
	Actor string `json:"actor,omitempty"`
	// ActorLabel is a human-readable operator label (such as email or username).
	ActorLabel string `json:"actor_label,omitempty"`
	// Source identifies the write surface: "console", "api", "cli", or "vault".
	Source string `json:"source,omitempty"`
	// Reason is the operator-supplied change reason.
	Reason string `json:"reason,omitempty"`
	// RequestID is the HTTP request identifier for the mutation, when applicable.
	RequestID string `json:"request_id,omitempty"`
}

// EffectiveRateLimit is a single rate-limit bucket's effective requests per
// minute (0 disables limiting for that bucket).
type EffectiveRateLimit struct {
	RequestsPerMinute int `json:"requests_per_minute"`
}

// EffectiveRateLimits is the deployment's effective per-bucket rate limits.
type EffectiveRateLimits struct {
	Purchase  EffectiveRateLimit `json:"purchase"`
	Payment   EffectiveRateLimit `json:"payment"`
	Subscribe EffectiveRateLimit `json:"subscribe"`
	Webhook   EffectiveRateLimit `json:"webhook"`
}

// EffectiveCaptcha is the deployment's effective captcha configuration with its
// secret key redacted to a boolean presence indicator.
type EffectiveCaptcha struct {
	Provider     string `json:"provider"`
	SiteKey      string `json:"site_key"`
	SecretKeySet bool   `json:"secret_key_set"`
	Enabled      bool   `json:"enabled"`
}

// EffectiveCardVault is the deployment's effective hosted card vault settings.
type EffectiveCardVault struct {
	TenantID string `json:"tenant_id"`
	KVMount  string `json:"kv_mount"`
}

// EffectiveHyperSwitch is the deployment's effective HyperSwitch endpoints.
type EffectiveHyperSwitch struct {
	APIBaseURL string `json:"api_base_url"`
	SDKURL     string `json:"sdk_url"`
}

// EffectiveSolanaCranker is one listed Solana cranker with any private key
// redacted; local_keypair entries expose only their derived public_key and
// private_key_set.
type EffectiveSolanaCranker struct {
	Mode          string `json:"mode"`
	Key           string `json:"key,omitempty"`
	PublicKey     string `json:"public_key,omitempty"`
	PrivateKeySet bool   `json:"private_key_set,omitempty"`
}

// EffectiveSolana is the deployment's effective Solana plan owner and cranker
// key lists.
type EffectiveSolana struct {
	Owners   []EffectiveSolanaCranker `json:"owners,omitempty"`
	Crankers []EffectiveSolanaCranker `json:"crankers"`
}

// EffectiveDeploymentConfig is the merged runtime deployment configuration
// currently served by the process, with all secrets redacted.
type EffectiveDeploymentConfig struct {
	PCICompliance         PCICompliance        `json:"pci_compliance"`
	OutboundIPs           []string             `json:"outbound_ips,omitempty"`
	RateLimits            EffectiveRateLimits  `json:"rate_limits"`
	Captcha               EffectiveCaptcha     `json:"captcha"`
	CardVault             EffectiveCardVault   `json:"card_vault"`
	HyperSwitch           EffectiveHyperSwitch `json:"hyperswitch"`
	Solana                EffectiveSolana      `json:"solana"`
	SolanaRebillingArmed  bool                 `json:"solana_rebilling_armed"`
	VaultTransitAvailable bool                 `json:"vault_transit_available"`
}

// DeploymentConfigurationState is the deployment's runtime configuration state:
// effective values, Vault revision, config/env locks, shadowed Vault keys,
// audit metadata, and any degraded runtime settings.
type DeploymentConfigurationState struct {
	Writable      bool                            `json:"writable"`
	Revision      int64                           `json:"revision"`
	UpdatedAt     *time.Time                      `json:"updated_at,omitempty"`
	VaultPath     string                          `json:"vault_path,omitempty"`
	Effective     EffectiveDeploymentConfig       `json:"effective"`
	Locks         map[string]DeploymentConfigLock `json:"locks"`
	VaultShadowed map[string]bool                 `json:"vault_shadowed,omitempty"`
	Audit         *DeploymentConfigAudit          `json:"audit,omitempty"`
	Degraded      map[string]string               `json:"degraded,omitempty"`
}

// RateLimitsPatch updates one or more rate-limit buckets; omitted buckets keep
// their current values.
type RateLimitsPatch struct {
	Purchase  *EffectiveRateLimit `json:"purchase,omitempty"`
	Payment   *EffectiveRateLimit `json:"payment,omitempty"`
	Subscribe *EffectiveRateLimit `json:"subscribe,omitempty"`
	Webhook   *EffectiveRateLimit `json:"webhook,omitempty"`
}

// CaptchaPatch updates deployment captcha settings; omitted fields keep their
// current values, and an empty SecretKey clears the stored secret.
type CaptchaPatch struct {
	Provider  *string `json:"provider,omitempty"`
	SiteKey   *string `json:"site_key,omitempty"`
	SecretKey *string `json:"secret_key,omitempty"`
}

// CardVaultPatch updates hosted card vault settings; omitted fields keep their
// current values.
type CardVaultPatch struct {
	TenantID *string `json:"tenant_id,omitempty"`
	KVMount  *string `json:"kv_mount,omitempty"`
}

// HyperSwitchPatch updates deployment HyperSwitch endpoints; omitted fields
// keep their current values.
type HyperSwitchPatch struct {
	APIBaseURL *string `json:"api_base_url,omitempty"`
	SDKURL     *string `json:"sdk_url,omitempty"`
}

// SolanaCrankerInput is one cranker entry submitted in a deployment
// configuration update. For local_keypair entries, omitting PrivateKey while
// providing PublicKey preserves the existing stored private key for that
// cranker.
type SolanaCrankerInput struct {
	Mode       string `json:"mode"`
	Key        string `json:"key,omitempty"`
	PrivateKey string `json:"private_key,omitempty"`
	PublicKey  string `json:"public_key,omitempty"`
}

// SolanaPatch updates the deployment's Solana plan owner and/or cranker lists.
type SolanaPatch struct {
	Owners   *[]SolanaCrankerInput `json:"owners,omitempty"`
	Crankers *[]SolanaCrankerInput `json:"crankers,omitempty"`
}

// UpdateDeploymentConfigurationParams merges runtime deployment configuration
// edits into Vault KV v2. ExpectedRevision guards writes via check-and-set.
type UpdateDeploymentConfigurationParams struct {
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
	Reason           string `json:"reason,omitempty"`
	// AttestSAQD must be true (with a non-empty Reason) when transitioning
	// pci_compliance into saq_d, which brings the deployment into raw-PAN PCI
	// scope.
	AttestSAQD    bool              `json:"attest_saq_d,omitempty"`
	PCICompliance *PCICompliance    `json:"pci_compliance,omitempty"`
	OutboundIPs   *[]string         `json:"outbound_ips,omitempty"`
	RateLimits    *RateLimitsPatch  `json:"rate_limits,omitempty"`
	Captcha       *CaptchaPatch     `json:"captcha,omitempty"`
	CardVault     *CardVaultPatch   `json:"card_vault,omitempty"`
	HyperSwitch   *HyperSwitchPatch `json:"hyperswitch,omitempty"`
	Solana        *SolanaPatch      `json:"solana,omitempty"`
}

// GenerateSolanaCrankerParams requests manual generation of a new Solana
// cranker key in Vault Transit (when available) or Vault KV v2.
type GenerateSolanaCrankerParams struct {
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
	Reason           string `json:"reason,omitempty"`
	// KeyName optionally names the Vault Transit key to create when Transit is used.
	KeyName string `json:"key_name,omitempty"`
}

// DeploymentConfigFieldChange describes one changed field between adjacent
// deployment configuration revisions. Secret values are never included.
type DeploymentConfigFieldChange struct {
	Field  string `json:"field"`
	Before any    `json:"before,omitempty"`
	After  any    `json:"after,omitempty"`
	Status string `json:"status,omitempty"`
}

// DeploymentConfigRevision is one version entry in the deployment
// configuration history.
type DeploymentConfigRevision struct {
	Revision  int64                         `json:"revision"`
	CreatedAt *time.Time                    `json:"created_at,omitempty"`
	Destroyed bool                          `json:"destroyed,omitempty"`
	Deleted   bool                          `json:"deleted,omitempty"`
	Audit     *DeploymentConfigAudit        `json:"audit,omitempty"`
	Changes   []DeploymentConfigFieldChange `json:"changes,omitempty"`
}

// DeploymentConfigHistoryPage is the history of Vault deployment configuration
// revisions, newest first.
type DeploymentConfigHistoryPage struct {
	Data             []DeploymentConfigRevision `json:"data"`
	HasMore          bool                       `json:"has_more"`
	NextCursor       *string                    `json:"next_cursor"`
	MetadataDegraded bool                       `json:"metadata_degraded,omitempty"`
}

// DeploymentConfigHistoryParams are the query parameters for reading
// deployment configuration history.
type DeploymentConfigHistoryParams struct {
	Limit int `form:"limit"`
}

// DeploymentConfigExportParams are the query parameters for exporting
// deployment configuration as YAML.
type DeploymentConfigExportParams struct {
	Clean bool `form:"clean"`
}
