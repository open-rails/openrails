package billing

// AttemptCertainty describes how certain OpenRails is that a payment attempt
// did or did not charge the card. Cascading failover to a backup PSP is
// permitted only when the prior hop ended with AttemptCertaintyDefinitive or
// AttemptCertaintyPreDispatchRefused; AttemptCertaintyUnknown never cascades.
type AttemptCertainty string

const (
	// AttemptCertaintyDefinitive means the PSP returned a definitive
	// approval or decline proving whether money moved.
	AttemptCertaintyDefinitive AttemptCertainty = "definitive"
	// AttemptCertaintyPreDispatchRefused means the request was refused before
	// reaching the acquiring gateway, proving nothing was charged.
	AttemptCertaintyPreDispatchRefused AttemptCertainty = "pre_dispatch_refused"
	// AttemptCertaintyUnknown means the provider call ended ambiguously (such
	// as a transport timeout or unverified 5xx) and must never cascade.
	AttemptCertaintyUnknown AttemptCertainty = "unknown"
)

// AttemptCertainties returns all valid AttemptCertainty values.
func AttemptCertainties() []AttemptCertainty {
	return []AttemptCertainty{
		AttemptCertaintyDefinitive,
		AttemptCertaintyPreDispatchRefused,
		AttemptCertaintyUnknown,
	}
}

// PaymentFailoverSettings configures multi-PSP cascading failover on cards
// held in a merchant's neutral card vault (never native PSP-vaulted cards).
// When Enabled is true and a charge through the primary PSP ends in a
// definitive, policy-eligible decline or a pre-dispatch refusal, OpenRails
// cascades up to MaxHops backup PSPs on the same neutral vault.
type PaymentFailoverSettings struct {
	// Enabled turns cascading failover on for this merchant.
	Enabled bool `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	// MaxHops is the maximum number of backup PSPs tried after the primary
	// PSP (nil defaults to 1; allowed range 0 to 2).
	MaxHops *int `json:"max_hops,omitempty" yaml:"max_hops,omitempty"`
	// FailoverPSPKeys lists backup PSP keys in priority order when no Rule
	// matches the purchase.
	FailoverPSPKeys []string `json:"failover_psp_keys,omitempty" yaml:"failover_psp_keys,omitempty"`
	// Rules overrides FailoverPSPKeys per currency, product, price, or mode;
	// evaluated in declaration order, first match wins.
	Rules []PaymentFailoverRule `json:"rules,omitempty" yaml:"rules,omitempty"`
	// CascadeReasons restricts which decline reasons trigger cascading. Empty
	// uses OpenRails' built-in safe defaults; hard-blocked reasons (fraud,
	// stolen/lost card, bad card data, 3DS, duplicate) are always refused.
	CascadeReasons []DeclineReason `json:"cascade_reasons,omitempty" yaml:"cascade_reasons,omitempty"`
	// CascadeInsufficientFunds opts in to cascading insufficient_funds and
	// over_limit declines (off by default).
	CascadeInsufficientFunds bool `json:"cascade_insufficient_funds,omitempty" yaml:"cascade_insufficient_funds,omitempty"`
	// AllowMIT enables cascading on off-session merchant-initiated renewals
	// and usage invoice collections when the target PSP satisfies network
	// mandate/MIT rules.
	AllowMIT bool `json:"allow_mit,omitempty" yaml:"allow_mit,omitempty"`
	// CircuitBreaker configures per-PSP health tracking that automatically
	// skips degraded PSPs before dispatch and probes them after cooldown.
	CircuitBreaker *PSPCircuitBreakerSettings `json:"circuit_breaker,omitempty" yaml:"circuit_breaker,omitempty"`
}

// PaymentFailoverRule selects backup PSP keys for matching purchases.
type PaymentFailoverRule struct {
	// Match selects the purchases this rule applies to; empty matches all.
	Match PSPRoutingMatch `json:"match,omitempty" yaml:"match,omitempty"`
	// FailoverPSPKeys lists backup PSP keys in priority order.
	FailoverPSPKeys []string `json:"failover_psp_keys" yaml:"failover_psp_keys"`
}

// PSPCircuitBreakerSettings configures the per-PSP sliding-window circuit
// breaker used to skip unhealthy PSPs prior to payment dispatch. Zero values
// for positive numeric thresholds use built-in defaults.
type PSPCircuitBreakerSettings struct {
	// Enabled activates automatic circuit breaking for this merchant's PSPs.
	Enabled bool `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	// WindowSeconds is the sliding error-rate window in seconds (default 60).
	WindowSeconds int `json:"window_seconds,omitempty" yaml:"window_seconds,omitempty"`
	// MinSamples is the minimum outcomes in the window before tripping
	// (default 5).
	MinSamples int `json:"min_samples,omitempty" yaml:"min_samples,omitempty"`
	// ErrorRatePercent is the failure percentage (1-100) at or above which
	// the breaker opens once MinSamples is reached (default 50).
	ErrorRatePercent int `json:"error_rate_percent,omitempty" yaml:"error_rate_percent,omitempty"`
	// CooldownSeconds is the initial open duration in seconds before a single
	// half-open probe is dispatched (default 60).
	CooldownSeconds int `json:"cooldown_seconds,omitempty" yaml:"cooldown_seconds,omitempty"`
}
