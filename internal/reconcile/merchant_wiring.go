package reconcile

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/rails"
)

// The pull plane (provider refresh, the Verifier, per-sub probes,
// operator pulls) arms per merchant from psps rows and the merchant secret
// store; a rail with no declared account is not armed. A missing secret holds
// the PSP (psphold): the rail's fetcher/prober is absent and one WARN per PSP
// names the merchant, rail and secret, never a default-allow. Every other
// unarmed state logs once per state too. Secrets resolve at use time inside
// the merchant scope; only a Solana chain's connections outlive the pass.

// pullNoted is each unarmed state this process logged.
var pullNoted logx.States

// pullKey is one merchant's subject of an unarmed state.
type pullKey struct {
	what    string
	mid     billing.MerchantID
	subject string
}

// warnOnce logs msg at Warn the first time key is in state, at Debug after.
func (b MerchantFetcherBuilder) warnOnce(ctx context.Context, key pullKey, state, msg string, args ...any) {
	if pullNoted.Changed(key, state) {
		b.Log.WarnContext(ctx, msg, args...)
		return
	}
	b.Log.DebugContext(ctx, msg, args...)
}

// errState is err as a state of warnOnce.
func errState(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// MerchantPullClients is one merchant's armed pull plane.
type MerchantPullClients struct {
	Fetchers map[Provider]RailFetcher
	Probers  map[Provider]SubscriptionProber
	// Coverage records, per armed rail, how many PSPs the merchant declares
	// active versus how many this pass read. A pull arms from one PSP, so with
	// two NMI PSPs an "exhaustive" roster would cancel every subscription of
	// the unread one.
	Coverage map[Provider]PSPCoverage
	// Unavailable marks rails that did not arm because the merchant's
	// configuration could not be read: a retry may arm them. A rail absent
	// from Fetchers and from Unavailable is one the merchant has not armed.
	Unavailable map[Provider]bool
}

// PSPCoverage is one rail's PSP coverage for a pull pass.
type PSPCoverage struct {
	// Declared is how many PSPs are active for new work on the rail.
	Declared int
	// Pulled is how many of them this pass read (a fetcher arms from one).
	Pulled int
	// Binding is the PSP the pass armed from.
	Binding PSPBinding
}

// Complete reports whether the pass read every active PSP on the rail — the
// precondition for treating its roster as an absence proof.
func (c PSPCoverage) Complete() bool { return c.Declared > 0 && c.Pulled >= c.Declared }

// MerchantFetcherBuilder builds one merchant's fetchers/probers at use time
// from the armed rail state via the registered FetcherProvider capabilities
// (nil Merchants or nil Rails = nothing arms; fail closed).
type MerchantFetcherBuilder struct {
	Rails     *rails.Registry
	Config    *billing.Config
	Merchants *merchants.Service
	DB        *db.DB

	// AccountIDs optionally pins a rail to one declared account_id (operator
	// pulls; may target archived accounts for drain).
	AccountIDs map[Provider]string

	// WireClient carries an optional rail-specific test seam callback (e.g.,
	// func(*ccbill.DataLinkClient)).
	WireClient any
	Log        *slog.Logger
}

// Build resolves the merchant's pull credentials and returns the armed plane.
// It never fails as a whole: a rail that cannot arm is absent (with its WARN
// already logged) so the remaining rails keep pulling.
func (b MerchantFetcherBuilder) Build(ctx context.Context, mid billing.MerchantID) MerchantPullClients {
	out := newPullClients()
	for _, fp := range rails.WithCapability[FetcherProvider](b.Rails) {
		provider := Provider(fp.ID())
		if scope, ok := b.resolveScopeCoverage(ctx, mid, provider, &out); ok {
			b.arm(ctx, mid, scope, &out)
		}
	}
	return out
}

// BuildPSP arms the one PSP that owns an object, archived or not: a read about
// a subscription binds to its own account, never to a sibling on the rail.
// ok=false when the PSP cannot arm (its WARN is logged): nothing is read, so
// nothing is decided.
func (b MerchantFetcherBuilder) BuildPSP(ctx context.Context, mid billing.MerchantID, pspID uuid.UUID) (MerchantPullClients, Provider, bool) {
	out, provider, arming := b.ArmPSP(ctx, mid, pspID)
	return out, provider, arming == PSPArmed
}

// PSPArming is whether a PSP's reader armed.
type PSPArming int

const (
	PSPArmed PSPArming = iota
	// PSPUnarmed: its credentials do not resolve (or it is not declared).
	PSPUnarmed
	// PSPArmingUnavailable: the merchant's configuration could not be read;
	// a later attempt may arm it.
	PSPArmingUnavailable
	// PSPDisabled: the PSP is archived (historical-only); no outbound provider
	// calls may be made until it is unarchived.
	PSPDisabled
)

// ArmPSP is BuildPSP telling an unarmed or archived PSP from configuration
// that could not be read.
func (b MerchantFetcherBuilder) ArmPSP(ctx context.Context, mid billing.MerchantID, pspID uuid.UUID) (MerchantPullClients, Provider, PSPArming) {
	out := newPullClients()
	if b.Merchants == nil {
		return out, "", PSPUnarmed
	}
	scope, ok, err := b.Merchants.PSPScopeByID(ctx, mid, pspID)
	if err != nil {
		b.warnOnce(ctx, pullKey{"psp-config", mid, pspID.String()}, errState(err), "provider pull: PSP not armed — merchant configuration unavailable", logx.Err(err), "merchant_id", mid.String(), "psp_id", pspID.String())
		return out, "", PSPArmingUnavailable
	}
	if !ok {
		b.warnOnce(ctx, pullKey{"psp-undeclared", mid, pspID.String()}, "", "provider pull: PSP not armed — its objects are not read", logx.Err(errors.New("PSP is not declared for this merchant")), "merchant_id", mid.String(), "psp_id", pspID.String())
		return out, "", PSPUnarmed
	}
	if scope.Archived {
		return out, Provider(scope.Rail), PSPDisabled
	}
	provider := Provider(scope.Rail)
	out.Coverage[provider] = PSPCoverage{Declared: 1, Pulled: 1, Binding: PSPBinding{ID: scope.ID, Rail: scope.Rail, AccountID: scope.AccountID}}
	b.arm(ctx, mid, scope, &out)
	_, fetches := out.Fetchers[provider]
	_, probes := out.Probers[provider]
	switch {
	case fetches || probes:
		return out, provider, PSPArmed
	case out.Unavailable[provider]:
		return out, provider, PSPArmingUnavailable
	}
	return out, provider, PSPUnarmed
}

func newPullClients() MerchantPullClients {
	return MerchantPullClients{
		Fetchers:    map[Provider]RailFetcher{},
		Probers:     map[Provider]SubscriptionProber{},
		Coverage:    map[Provider]PSPCoverage{},
		Unavailable: map[Provider]bool{},
	}
}

func (b MerchantFetcherBuilder) arm(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope, out *MerchantPullClients) {
	provider := Provider(scope.Rail)
	fp, ok := rails.As[FetcherProvider](b.Rails, models.Rail(scope.Rail))
	if !ok {
		return
	}
	opts := ArmOptions{
		DB:        b.DB,
		Merchants: b.Merchants,
		Log:       b.Log,
		RequireSecret: func(ctx context.Context, key string) (string, bool) {
			return b.requireSecret(ctx, mid, scope, key, out)
		},
		WarnOnce: func(ctx context.Context, what, subject, state, msg string, args ...any) {
			b.warnOnce(ctx, pullKey{what, mid, subject}, state, msg, args...)
		},
		WarnScopeError: func(ctx context.Context, err error) {
			b.warnScopeError(ctx, mid, provider, err)
		},
		MarkUnavailable: func(err error) {
			out.markUnavailable(provider, err)
		},
		WireClient: b.WireClient,
	}
	armed := fp.ArmPull(ctx, mid, scope, opts)
	if armed.Fetcher != nil {
		out.Fetchers[provider] = keyedFetcher{RailFetcher: armed.Fetcher, key: scope.AccountID}
	}
	if armed.Prober != nil {
		out.Probers[provider] = armed.Prober
	}
	if armed.Fetcher != nil || armed.Prober != nil {
		psphold.Clear(ctx, b.Log, mid.UUID(), scope.ID)
		for _, what := range []string{"psp-config", "secret"} {
			pullNoted.Clear(pullKey{what, mid, scope.ID.String()})
		}
		for _, what := range armed.ClearWarnKeys {
			pullNoted.Clear(pullKey{what, mid, scope.ID.String()})
		}
	}
}

// resolveScopeCoverage is resolveScope plus the coverage record: how many PSPs
// the merchant declares active on the rail versus the one this pass arms from.
func (b MerchantFetcherBuilder) resolveScopeCoverage(ctx context.Context, mid billing.MerchantID, provider Provider, out *MerchantPullClients) (merchants.PSPScope, bool) {
	scope, ok, err := b.resolveScopeInner(ctx, mid, provider)
	if err != nil {
		b.warnScopeError(ctx, mid, provider, err)
		out.markUnavailable(provider, err)
		return merchants.PSPScope{}, false
	}
	if !ok {
		return scope, false
	}
	binding := PSPBinding{ID: scope.ID, Rail: scope.Rail, AccountID: scope.AccountID}
	out.Coverage[provider] = b.RailCoverage(ctx, mid, binding)
	return scope, true
}

// RailCoverage bounds what a pull of one bound PSP can prove about a rail.
func (b MerchantFetcherBuilder) RailCoverage(ctx context.Context, mid billing.MerchantID, binding PSPBinding) PSPCoverage {
	provider := Provider(binding.Rail)
	declared := 1
	if b.Merchants != nil {
		if n, err := b.Merchants.CountActivePSPsForRail(ctx, mid, string(provider)); err != nil {
			b.warnOnce(ctx, pullKey{"count", mid, string(provider)}, errState(err), "provider pull: active-PSP count failed; treating the rail as partially covered (absence proves nothing)", logx.Err(err), "merchant_id", mid.String(), "rail", string(provider))
			declared = 2 // fail safe: unknown coverage is INCOMPLETE coverage
		} else if n > 0 {
			declared = n
		}
	}
	if declared > 1 {
		b.warnOnce(ctx, pullKey{"siblings", mid, string(provider)}, strconv.Itoa(declared), "provider pull: rail has multiple active PSPs but a pull arms from ONE — its roster cannot prove absence for the siblings it did not read", "merchant_id", mid.String(), "rail", string(provider), "active_psps", declared)
	}
	return PSPCoverage{
		Declared: declared,
		Pulled:   1,
		Binding:  binding,
	}
}

func (b MerchantFetcherBuilder) resolveScopeInner(ctx context.Context, mid billing.MerchantID, provider Provider) (merchants.PSPScope, bool, error) {
	if b.Merchants == nil {
		return merchants.PSPScope{}, false, nil
	}
	rail := string(provider)
	if pin := strings.TrimSpace(b.AccountIDs[provider]); pin != "" {
		scope, ok, err := b.Merchants.PSPScopeByAccountID(ctx, mid, rail, pin)
		if err == nil && !ok {
			b.warnOnce(ctx, pullKey{"pin", mid, rail + "/" + pin}, "", "provider pull: pinned PSP is not declared for this merchant", "merchant_id", mid.String(), "rail", rail, "account_id", pin)
		}
		if err == nil && ok && scope.Archived {
			return merchants.PSPScope{}, false, nil
		}
		return scope, ok, err
	}
	return b.Merchants.PullPSPScope(ctx, mid, rail)
}

// markUnavailable records a rail left unarmed because the merchant's
// configuration could not be read, never because it is not credentialed.
func (out *MerchantPullClients) markUnavailable(provider Provider, err error) {
	if errors.Is(err, merchants.ErrConfigUnavailable) {
		out.Unavailable[provider] = true
	}
}

func (b MerchantFetcherBuilder) warnScopeError(ctx context.Context, mid billing.MerchantID, provider Provider, err error) {
	b.warnOnce(ctx, pullKey{"resolve", mid, string(provider)}, errState(err), "provider pull: rail not armed — PSP resolution failed", logx.Err(err), "merchant_id", mid.String(), "rail", string(provider))
}

// secret loads one scoped secret. found=false with nil err means the secret is
// genuinely absent (terminal for this pass); backend errors surface as err.
func (b MerchantFetcherBuilder) secret(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope, key string) (string, bool, error) {
	if b.Merchants == nil || b.Merchants.Secrets() == nil {
		return "", false, nil
	}
	// Honour the PSP row's rotation version floor.
	ref, err := scope.SecretRef(key)
	if err != nil {
		return "", false, err
	}
	sec, err := merchants.ReadSecretRef(ctx, b.Merchants.Secrets(), mid, ref)
	if errors.Is(err, merchants.ErrSecretNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	value := strings.TrimSpace(sec.Value)
	if value == "" {
		return "", false, nil
	}
	return value, true, nil
}

// requireSecret is secret, failing loud: absence holds the PSP (one WARN per
// PSP), a backend failure logs one WARN per state naming merchant, rail and
// the secret name.
func (b MerchantFetcherBuilder) requireSecret(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope, key string, out *MerchantPullClients) (string, bool) {
	value, found, err := b.secret(ctx, mid, scope, key)
	if err != nil {
		out.markUnavailable(Provider(scope.Rail), err)
		name, _ := merchants.PSPSecretName(scope.Rail, scope.Environment, scope.AccountID, key)
		b.warnOnce(ctx, pullKey{"secret", mid, scope.ID.String()}, errState(err), "provider pull: rail not armed — merchant configuration unavailable (retried next pass)", logx.Err(err), "merchant_id", mid.String(), "rail", scope.Rail, "secret", name)
		return "", false
	}
	if !found {
		name, _ := merchants.PSPSecretName(scope.Rail, scope.Environment, scope.AccountID, key)
		psphold.Note(ctx, b.Log, psphold.Missing(mid.UUID(), scope.ID, scope.Key, scope.Rail, name))
		return "", false
	}
	return value, true
}
