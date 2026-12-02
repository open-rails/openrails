package payment

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/railresolve"
)

// SetMerchantSecretStore wires the dynamic OpenRails merchant-secret store into
// purchase money paths. Provider-bound purchase requires scoped PSP resolution;
// missing identity or credentials fail closed instead of crossing accounts.
func (s *PurchaseService) SetMerchantSecretStore(store merchants.MerchantSecretReader) {
	if s == nil {
		return
	}
	s.MerchantSecrets = store
	if s.NMISaleService != nil {
		s.NMISaleService.ResolveNMIClient = s.resolveNMIClient
	}
}

func (s *PurchaseService) SetPSPSecretResolver(resolver *merchants.Service) {
	if s == nil {
		return
	}
	s.ProviderSecrets = resolver
}

// merchantSecretRef is the single credential read for purchase money paths. It
// carries the rotation version floor, so a credential rotated on another node
// is used on the next charge, never a retired key until a cache TTL lapses.
func (s *PurchaseService) merchantSecretRef(ctx context.Context, ref merchants.SecretRef) (string, bool, error) {
	if s == nil || s.MerchantSecrets == nil {
		return "", false, nil
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return "", false, err
	}
	sec, err := merchants.ReadSecretRef(ctx, s.MerchantSecrets, tid, ref)
	if err != nil {
		if errors.Is(err, merchants.ErrSecretNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	value := strings.TrimSpace(sec.Value)
	if value == "" {
		return "", false, nil
	}
	return value, true, nil
}

func (s *PurchaseService) merchantProviderSecret(ctx context.Context, rail, key string) (string, bool, error) {
	if s == nil || s.MerchantSecrets == nil || s.ProviderSecrets == nil {
		return "", false, nil
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return "", false, err
	}
	if pspID := db.PSPIDFromContext(ctx); pspID != uuid.Nil {
		scope, err := s.capturedPSPScope(ctx, pspID)
		if err != nil {
			return "", false, err
		}
		if scope.Rail != rail {
			return "", false, errors.New("captured PSP does not match the requested rail")
		}
		ref, err := scope.SecretRef(key)
		if err != nil {
			return "", false, err
		}
		return s.merchantSecretRef(ctx, ref)
	}
	ref, found, err := s.ProviderSecrets.ActivePSPSecretRef(ctx, tid, rail, key)
	if err != nil || !found {
		return "", found, err
	}
	return s.merchantSecretRef(ctx, ref)
}

func (s *PurchaseService) scopedProviderSecretsEnabled() bool {
	return s != nil && s.MerchantSecrets != nil && s.ProviderSecrets != nil
}

// railTarget is a resolved purchase destination: the payment PROVIDER (the
// merchant's account key, e.g. "mobius") plus the rail it runs on. Purchase
// requests name the provider; a bare rail name resolves through arming to THE
// active provider on that rail, so the provider is always picked.
type railTarget struct {
	PSP   string // PSP key: catalog psps key, plan lookup key
	Rail  string // gateway rail: dispatch, row vocabulary (subscriptions.rail)
	Scope *merchants.PSPScope
}

// knownRails are the gateway rails purchase can dispatch to.
var knownRails = map[string]struct{}{
	string(models.RailNMI):    {},
	string(models.RailCCBill): {},
	string(models.RailStripe): {},
	string(models.RailSolana): {},
}

// AmbiguousRailError reports a bare rail-kind selector that matched more than
// one armed PSP: the wire must name the PSP key.
type AmbiguousRailError struct {
	Rail string
	Keys []string
}

func (e *AmbiguousRailError) Error() string {
	return fmt.Sprintf("ambiguous rail %q: multiple armed PSPs (%s); pass the PSP key", e.Rail, strings.Join(e.Keys, ", "))
}

// UnknownRailError reports a wire selector that is neither a declared PSP key
// nor a rail kind.
type UnknownRailError struct{ Selector string }

func (e *UnknownRailError) Error() string {
	return fmt.Sprintf("unknown payment provider %q: not a declared PSP key or a rail (nmi, ccbill, stripe, solana)", e.Selector)
}

// UnarmedRailError reports a known rail with no armed PSP in the current
// merchant and environment. It is distinct from a resolver failure so routing
// can explain configuration absence without treating infrastructure errors as
// an empty catalog.
type UnarmedRailError struct{ Rail string }

func (e *UnarmedRailError) Error() string {
	return fmt.Sprintf("payment rail %q has no armed PSP", e.Rail)
}

// resolveRailTarget resolves a requested purchase provider name. The name is
// either a declared PSP key ("mobius"), or a rail kind — reserved gateways
// (stripe/ccbill/solana) are their own PSP names, and a bare rail kind resolves
// to its armed PSP only when that is unambiguous (exactly one armed account).
// Unknown names and ambiguous rail kinds fail loudly.
func (s *PurchaseService) resolveRailTarget(ctx context.Context, requested string) (railTarget, error) {
	name := strings.ToLower(strings.TrimSpace(requested))
	if name == "" {
		return railTarget{}, errors.New("rail is required")
	}
	_, isRail := knownRails[name]
	if s == nil || s.ProviderSecrets == nil {
		return railTarget{}, errors.New("payment provider resolution is not configured")
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return railTarget{}, fmt.Errorf("resolve payment provider %q: %w", name, err)
	}

	// Declared PSP key wins (a rail-named account resolves identically).
	scope, found, err := s.ProviderSecrets.PSPScopeByKey(ctx, tid, name)
	if err != nil {
		return railTarget{}, fmt.Errorf("resolve payment provider %q: %w", name, err)
	}
	if found {
		return resolvedRailTarget(name, scope)
	}

	if !isRail {
		return railTarget{}, &UnknownRailError{Selector: name}
	}

	// Bare rail kind: arming picks the PSP, and only an unambiguous match may.
	// The armed account's key becomes the PSP so plan links resolve.
	scopes, err := s.ProviderSecrets.ActivePSPScopesForRail(ctx, tid, name)
	if err != nil {
		return railTarget{}, fmt.Errorf("resolve payment rail %q: %w", name, err)
	}
	switch len(scopes) {
	case 0:
		return railTarget{}, &UnarmedRailError{Rail: name}
	case 1:
		return resolvedRailTarget(name, scopes[0])
	default:
		keys := make([]string, 0, len(scopes))
		for _, scope := range scopes {
			key := strings.ToLower(strings.TrimSpace(scope.Key))
			if key == "" {
				key = scope.AccountID
			}
			keys = append(keys, key)
		}
		return railTarget{}, &AmbiguousRailError{Rail: name, Keys: keys}
	}
}

// resolveNewPaymentTarget resolves a selector for a new checkout: a bare rail
// kind picks among its PSPs that take new payments, so a rail with several
// accounts and one of them on resolves to that one. A PSP keyed like its rail
// wins the rail's selector only while it takes new payments; off, the rail
// picks among the others as a bare rail kind would.
func (s *PurchaseService) resolveNewPaymentTarget(ctx context.Context, requested string) (railTarget, error) {
	target, err := s.resolveRailTarget(ctx, requested)
	rail := strings.ToLower(strings.TrimSpace(requested))
	_, isRail := knownRails[rail]
	keyedOff := err == nil && isRail && target.Scope != nil && !target.Scope.TakesNewPayments
	var ambiguous *AmbiguousRailError
	switch {
	case keyedOff:
	case errors.As(err, &ambiguous):
		rail = ambiguous.Rail
	default:
		return target, err
	}
	tid, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return railTarget{}, scopeErr
	}
	scopes, scopeErr := s.ProviderSecrets.ActivePSPScopesForRail(ctx, tid, rail)
	if scopeErr != nil {
		return railTarget{}, fmt.Errorf("resolve payment rail %q: %w", rail, scopeErr)
	}
	var taking []merchants.PSPScope
	for _, scope := range scopes {
		if scope.TakesNewPayments {
			taking = append(taking, scope)
		}
	}
	switch len(taking) {
	case 0:
		// Every one is off: the keyed or first is named, and newPaymentsSkip
		// says why.
		if keyedOff {
			return target, nil
		}
		return resolvedRailTarget(rail, scopes[0])
	case 1:
		return resolvedRailTarget(rail, taking[0])
	}
	keys := make([]string, 0, len(taking))
	for _, scope := range taking {
		keys = append(keys, strings.ToLower(strings.TrimSpace(scope.Key)))
	}
	return railTarget{}, &AmbiguousRailError{Rail: rail, Keys: keys}
}

func resolvedRailTarget(requested string, scope merchants.PSPScope) (railTarget, error) {
	if scope.ID == uuid.Nil {
		return railTarget{}, errors.New("payment provider identity is unavailable")
	}
	rail := strings.ToLower(strings.TrimSpace(scope.Rail))
	if _, ok := knownRails[rail]; !ok {
		return railTarget{}, fmt.Errorf("payment provider %q uses unsupported rail %q", requested, rail)
	}
	psp := strings.ToLower(strings.TrimSpace(scope.Key))
	if psp == "" {
		psp = strings.ToLower(strings.TrimSpace(requested))
	}
	return railTarget{PSP: psp, Rail: rail, Scope: &scope}, nil
}

// resolveRailTargetForPSP resolves the exact account already owning a
// provider-bound resource. It never reselects a sibling account from the same
// rail, which is required for saved methods and existing subscriptions.
func (s *PurchaseService) resolveRailTargetForPSP(ctx context.Context, rail string, pspID uuid.UUID) (railTarget, error) {
	rail = strings.ToLower(strings.TrimSpace(rail))
	if pspID == uuid.Nil {
		return railTarget{}, errors.New("payment provider identity is unavailable")
	}
	if _, ok := knownRails[rail]; !ok {
		return railTarget{}, fmt.Errorf("unsupported rail %q", rail)
	}
	if s == nil || s.ProviderSecrets == nil {
		return railTarget{}, errors.New("payment provider resolution is not configured")
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return railTarget{}, fmt.Errorf("resolve payment provider account: %w", err)
	}
	scopes, err := s.ProviderSecrets.ActivePSPScopesForRail(ctx, tid, rail)
	if err != nil {
		return railTarget{}, fmt.Errorf("resolve payment rail %q: %w", rail, err)
	}
	for _, scope := range scopes {
		if scope.ID == pspID {
			return resolvedRailTarget(rail, scope)
		}
	}
	return railTarget{}, fmt.Errorf("payment provider account %s is not armed on rail %q", pspID, rail)
}

// ResolvePSPID resolves the PSP for new work on the given provider/rail name,
// for provenance stamping. uuid.Nil when no resolver is wired or nothing is
// armed: provenance is never invented. The caller decides what an unresolved
// PSP means; every provider-bound write refuses one.
func (s *PurchaseService) ResolvePSPID(ctx context.Context, name string) uuid.UUID {
	if s == nil || s.ProviderSecrets == nil {
		return uuid.Nil
	}
	target, err := s.resolveRailTarget(ctx, name)
	if err != nil || target.Scope == nil {
		return uuid.Nil
	}
	return target.Scope.ID
}

// railSource exposes the merchant rail plane for routing.
func (s *PurchaseService) railSource() railresolve.Source {
	if s == nil {
		return nil
	}
	return s.Rails
}

// resolveNMIClient arms the ctx merchant's NMI client for the given provider
// name (account key or bare rail): the resolved account's security_key. Fail
// closed — a missing scope/secret errors; there is no boot-config fallback.
func (s *PurchaseService) resolveNMIClient(ctx context.Context, provider string) (*nmi.NMIClient, error) {
	if !s.scopedProviderSecretsEnabled() {
		return nil, fmt.Errorf("merchant rail resolution is not configured")
	}
	target, err := s.operationRailTarget(ctx, provider)
	if err != nil {
		return nil, err
	}
	if !rails.IsNMI(models.Rail(target.Rail)) {
		return nil, fmt.Errorf("missing client")
	}
	if target.Scope == nil {
		return nil, errors.New("payment provider identity is unavailable")
	}
	// Pinned to the resolved account's own versioned secret and declared
	// endpoint deployment.
	owner, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	return s.nmiFactory().Client(ctx, s.MerchantSecrets, owner, *target.Scope)
}

func (s *PurchaseService) nmiFactory() *railresolve.NMIFactory {
	if s.NMIClients != nil {
		return s.NMIClients
	}
	var d *db.DB
	if s.SubscriptionService != nil {
		d = s.SubscriptionService.Database()
	}
	return &railresolve.NMIFactory{Postures: controls.View{DB: d}, Log: s.Log}
}

// resolveCCBillClient is the merchant's FlexForm signer: readonly while the
// merchant's posture is, or unknown.
func (s *PurchaseService) resolveCCBillClient(ctx context.Context) (*ccbill.CCBillClient, error) {
	cfg, err := s.resolveCCBillConfig(ctx)
	if err != nil {
		return nil, err
	}
	client, err := ccbill.NewClient(cfg)
	if err != nil {
		return nil, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	client.ReadOnly = s.Posture == nil || s.Posture.Posture(ctx, mid.UUID()).ReadOnly()
	return client, nil
}

func (s *PurchaseService) resolveCCBillConfig(ctx context.Context) (*config.CCBillConfig, error) {
	if !s.scopedProviderSecretsEnabled() {
		return nil, errors.New("merchant rail resolution is not configured")
	}
	return s.resolveScopedCCBillConfig(ctx, &config.CCBillConfig{})
}

func (s *PurchaseService) resolveScopedCCBillConfig(ctx context.Context, base *config.CCBillConfig) (*config.CCBillConfig, error) {
	scopeResolver := s.ProviderSecrets
	if scopeResolver == nil {
		return nil, errors.New("missing scoped merchant CCBill PSP resolver")
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var scope merchants.PSPScope
	var ok bool
	if pspID := db.PSPIDFromContext(ctx); pspID != uuid.Nil {
		scope, err = s.capturedPSPScope(ctx, pspID)
		ok = err == nil
	} else {
		scope, ok, err = scopeResolver.ActivePSPScope(ctx, tid, string(models.RailCCBill))
	}
	if err != nil {
		return nil, err
	}
	if !ok || scope.Rail != string(models.RailCCBill) {
		return nil, errors.New("missing scoped merchant CCBill PSP")
	}
	cfg := &config.CCBillConfig{}
	if base != nil {
		*cfg = *base
	}
	cfg.Sandbox = scope.Environment == config.EnvironmentSandbox
	cfg.ClientAccNum, cfg.ClientSubAcc, err = config.SplitCCBillAccountID(scope.AccountID)
	if err != nil {
		return nil, err
	}

	for _, item := range []struct {
		key string
		dst *string
	}{
		{key: "salt", dst: &cfg.Salt},
		{key: "datalink_username", dst: &cfg.DataLinkUsername},
		{key: "datalink_password", dst: &cfg.DataLinkPassword},
	} {
		value, ok, err := s.merchantProviderSecret(ctx, string(models.RailCCBill), item.key)
		if err != nil {
			return nil, fmt.Errorf("load merchant CCBill %s: %w", item.key, err)
		}
		if ok {
			*item.dst = value
		}
	}
	if (strings.TrimSpace(cfg.DataLinkUsername) == "") != (strings.TrimSpace(cfg.DataLinkPassword) == "") {
		return nil, errors.New("merchant CCBill DataLink requires both datalink_username and datalink_password")
	}
	if strings.TrimSpace(cfg.Salt) == "" {
		return nil, ccbill.ErrMissingSalt
	}
	return cfg, nil
}

// pspKeyArchived reports whether selector names a declared-but-archived PSP.
// Best-effort: it only refines a skip class in the routing trace, never a
// routing outcome, so a resolver that cannot answer leaves the class as-is.
func (s *PurchaseService) pspKeyArchived(ctx context.Context, selector string) bool {
	resolver := s.ProviderSecrets
	if resolver == nil {
		return false
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return false
	}
	archived, err := resolver.PSPKeyArchived(ctx, tid, selector)
	if err != nil {
		s.Log.DebugContext(ctx, "PSP routing: archived-PSP lookup failed", logx.Err(err))
		return false
	}
	return archived
}

func (s *PurchaseService) capturedPSPScope(ctx context.Context, pspID uuid.UUID) (merchants.PSPScope, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return merchants.PSPScope{}, err
	}
	resolver := s.ProviderSecrets
	if resolver == nil {
		return merchants.PSPScope{}, errors.New("immutable PSP resolver is required")
	}
	scope, ok, err := resolver.PSPScopeByID(ctx, mid, pspID)
	if err != nil {
		return scope, err
	}
	if !ok {
		return scope, errors.New("captured PSP no longer exists")
	}
	return scope, nil
}

func (s *PurchaseService) operationRailTarget(ctx context.Context, selector string) (railTarget, error) {
	if pspID := db.PSPIDFromContext(ctx); pspID != uuid.Nil {
		scope, err := s.capturedPSPScope(ctx, pspID)
		if err != nil {
			return railTarget{}, err
		}
		if _, known := knownRails[selector]; known && selector != scope.Rail {
			return railTarget{}, errors.New("captured PSP rail mismatch")
		}
		return railTarget{PSP: scope.Key, Rail: scope.Rail, Scope: &scope}, nil
	}
	return s.resolveRailTarget(ctx, selector)
}
