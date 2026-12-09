// Package railresolve is the one decision-time rail resolution seam: whether
// a rail is armed for a merchant, its credentials, its client. It reads active
// psps rows plus scoped secrets, so how they were written (manifest
// convergence or API writes) is invisible here and a new ingestion path never
// adds a resolution path.
//
// Production wires MerchantsSource; unit tests may wire FixedSet.
package railresolve

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	solanatokens "github.com/open-rails/openrails/internal/modules/solana/tokens"
	"github.com/open-rails/openrails/internal/rails"
)

// ErrRailNotArmed reports that the ctx merchant has no active armed account on
// the requested rail (or a required scoped secret is missing). Consumers MUST
// fail closed on it — reject the webhook/purchase, never default-allow.
var ErrRailNotArmed = errors.New("rail is not armed for this merchant")

// ErrPSPArchived reports that the resolved PSP is archived (disabled): it is
// historical-only and must not make outbound provider calls.
var ErrPSPArchived = errors.New("PSP is archived")

// Source resolves per-merchant armed rail state at decision time. The merchant
// is always taken from ctx (merchant.Require) — resolution without a merchant
// fails closed.
type Source interface {
	// Armed reports whether rail has an active armed account for the ctx
	// merchant. Backend errors surface as err (fail closed at the caller).
	Armed(ctx context.Context, rail string) (bool, error)
	// RailConfig resolves the armed account for rail into the typed
	// credential shape the rail integrations consume. accountID "" resolves
	// the active account for new work; non-empty pins a declared account
	// (inbound webhook routing; may be archived). Returns ErrRailNotArmed
	// (wrapped) when nothing is armed.
	RailConfig(ctx context.Context, rail string, accountID string) (*config.ResolvedPSP, error)
	// CustodianConfig resolves a declared custodian by its vendor identity
	// (kind + custodian-native account id) for the ctx merchant. Custody is
	// not a rail and one custodian may back several PSPs, so its webhooks
	// cannot resolve through RailConfig.
	CustodianConfig(ctx context.Context, kind string, accountID string) (*config.ResolvedCustodian, error)
}

// MerchantsSource is the production Source: scope rows via merchants.Service
// (psps) + scoped secrets via the merchant secret store.
type MerchantsSource struct {
	// MerchantsFn returns the armed merchants service. Late-bound: manifest
	// hosts arm it at constructor reconciliation, after the graph is built.
	// nil / returning nil resolves nothing (fail closed).
	MerchantsFn func() *merchants.Service
}

// NewMerchantsSource builds the production resolver over a late-bound
// merchants service.
func NewMerchantsSource(merchantsFn func() *merchants.Service) *MerchantsSource {
	return &MerchantsSource{MerchantsFn: merchantsFn}
}

func (s *MerchantsSource) service() *merchants.Service {
	if s == nil || s.MerchantsFn == nil {
		return nil
	}
	return s.MerchantsFn()
}

// Armed is true only when the active account resolves with every required
// scoped secret: a PSP declared without credentials (MerchantDeclaration.PSPs, an
// import attribution) is an identity, not an armed rail.
func (s *MerchantsSource) Armed(ctx context.Context, rail string) (bool, error) {
	cfg, err := s.RailConfig(ctx, rail, "")
	if err != nil {
		if errors.Is(err, ErrRailNotArmed) {
			return false, nil
		}
		return false, err
	}
	if cfg.Rail == models.RailCCBill && cfg.ToCCBillConfig().DefaultSalt() == "" {
		return false, nil
	}
	return true, nil
}

// scope resolves the merchant + account row. ok=false (nil err) means "no
// account declared" — Armed treats that as unarmed; RailConfig fails closed.
func (s *MerchantsSource) scope(ctx context.Context, rail, accountID string) (billing.MerchantID, merchants.PSPScope, bool, error) {
	rail = strings.ToLower(strings.TrimSpace(rail))
	if rail == "" {
		return billing.MerchantID{}, merchants.PSPScope{}, false, fmt.Errorf("rail is required")
	}
	svc := s.service()
	if svc == nil {
		return billing.MerchantID{}, merchants.PSPScope{}, false, fmt.Errorf("resolve rail %s: merchants service is not armed: %w", rail, ErrRailNotArmed)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.MerchantID{}, merchants.PSPScope{}, false, fmt.Errorf("resolve rail %s: %w", rail, err)
	}
	if accountID = strings.TrimSpace(accountID); accountID != "" {
		// A live and a non-live PSP may share the account: the pinned one is
		// the PSP meant.
		if pspID := db.PSPIDFromContext(ctx); pspID != uuid.Nil {
			scope, ok, err := svc.PSPScopeByID(ctx, mid, pspID)
			if err != nil || ok && scope.Rail == rail && scope.AccountID == accountID {
				return mid, scope, ok, err
			}
		}
		scope, ok, err := svc.PSPScopeByAccountID(ctx, mid, rail, accountID)
		return mid, scope, ok, err
	}
	if pspID := db.PSPIDFromContext(ctx); pspID != uuid.Nil {
		scope, ok, err := svc.PSPScopeByID(ctx, mid, pspID)
		if err != nil || !ok {
			return mid, scope, ok, err
		}
		if scope.Rail != rail {
			return mid, merchants.PSPScope{}, false, fmt.Errorf("captured PSP does not match rail")
		}
		return mid, scope, true, nil
	}
	scope, ok, err := svc.ActivePSPScope(ctx, mid, rail)
	if errors.Is(err, merchants.ErrNoActivePSP) {
		return mid, merchants.PSPScope{}, false, nil
	}
	return mid, scope, ok, err
}

// secret loads one scoped secret. found=false with nil err means genuinely
// absent; backend errors surface as err.
func (s *MerchantsSource) secret(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope, key string) (string, bool, error) {
	svc := s.service()
	if svc == nil || svc.Secrets() == nil {
		return "", false, nil
	}
	// The version floor on the PSP row makes a credential rotated on another
	// node effective here at once, not one cache TTL later.
	ref, err := scope.SecretRef(key)
	if err != nil {
		return "", false, err
	}
	sec, err := merchants.ReadSecretRef(ctx, svc.Secrets(), mid, ref)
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

func (s *MerchantsSource) requireSecret(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope, key string) (string, error) {
	value, found, err := s.secret(ctx, mid, scope, key)
	if err != nil {
		return "", fmt.Errorf("load %s secret %s: %w", scope.Rail, key, err)
	}
	if !found && !scope.Declared {
		return "", fmt.Errorf("%w: %w", scope.ErrUndeclared(), ErrRailNotArmed)
	}
	if !found {
		return "", fmt.Errorf("%s account %s: required secret %s is missing: %w", scope.Rail, scope.AccountID, key, ErrRailNotArmed)
	}
	return value, nil
}

func (s *MerchantsSource) RailConfig(ctx context.Context, rail, accountID string) (*config.ResolvedPSP, error) {
	mid, scope, ok, err := s.scope(ctx, rail, accountID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("rail %s account %q: %w", rail, accountID, ErrRailNotArmed)
	}
	if scope.Archived {
		return nil, fmt.Errorf("rail %s account %q: %w: %w", rail, scope.AccountID, ErrPSPArchived, ErrRailNotArmed)
	}
	out := &config.ResolvedPSP{
		ID:          scope.ID,
		Key:         scope.Key,
		Environment: scope.Environment,
		Rail:        models.Rail(scope.Rail),
		AccountID:   scope.AccountID,
	}
	switch models.Rail(scope.Rail) {
	case models.RailStripe:
		secretKey, err := s.requireSecret(ctx, mid, scope, "secret_key")
		if err != nil {
			return nil, err
		}
		signing, _, err := s.secret(ctx, mid, scope, "webhook_signing_secret")
		if err != nil {
			return nil, err
		}
		thin, _, err := s.secret(ctx, mid, scope, "webhook_signing_secret_thin")
		if err != nil {
			return nil, err
		}
		out.Stripe = &config.StripeRailConfig{
			SecretKey:                secretKey,
			WebhookSigningSecret:     signing,
			WebhookSigningSecretThin: thin,
		}
	case models.RailCCBill:
		if !scope.Declared {
			return nil, fmt.Errorf("%w: %w", scope.ErrUndeclared(), ErrRailNotArmed)
		}
		subaccounts, defaultSubacc, err := config.CCBillSubaccounts(scope.Settings)
		if err != nil {
			return nil, fmt.Errorf("%s account %s: %w: %w", scope.Rail, scope.AccountID, err, ErrRailNotArmed)
		}
		var salts map[string]string
		for _, subacc := range subaccounts {
			val, found, err := s.secret(ctx, mid, scope, rails.CCBillSubaccountSaltKey(subacc))
			if err != nil {
				return nil, fmt.Errorf("load %s secret %s: %w", scope.Rail, rails.CCBillSubaccountSaltKey(subacc), err)
			}
			if found {
				if salts == nil {
					salts = make(map[string]string, len(subaccounts))
				}
				salts[subacc] = val
			}
		}
		dlUser, _, err := s.secret(ctx, mid, scope, "datalink_username")
		if err != nil {
			return nil, err
		}
		dlPass, _, err := s.secret(ctx, mid, scope, "datalink_password")
		if err != nil {
			return nil, err
		}
		if (dlUser == "") != (dlPass == "") {
			return nil, fmt.Errorf("%w: ccbill account %s: datalink_username and datalink_password must be set together", ErrRailNotArmed, scope.AccountID)
		}
		out.CCBill = &config.CCBillRailConfig{
			Subaccounts:       subaccounts,
			DefaultSubaccount: defaultSubacc,
			Salts:             salts,
			DataLinkUsername:  dlUser,
			DataLinkPassword:  dlPass,
		}
	case models.RailNMI:
		securityKey, err := s.requireSecret(ctx, mid, scope, "security_key")
		if err != nil {
			return nil, err
		}
		signing, _, err := s.secret(ctx, mid, scope, "webhook_signing_secret")
		if err != nil {
			return nil, err
		}
		out.NMI = &config.NMIRailConfig{
			SecurityKey:          securityKey,
			WebhookSigningSecret: signing,
		}
	case models.RailSolana:
		rpcURL, _, err := s.secret(ctx, mid, scope, config.SolanaSecretRPCURL)
		if err != nil {
			return nil, err
		}
		out.Solana = SolanaRailConfig(scope.Environment, rpcURL)
	default:
		return nil, fmt.Errorf("rail %s has no typed credential shape", scope.Rail)
	}
	// Custody rides on top of the rail block: the gateway credentials above
	// charge the card; these say who holds it and how to detokenize it.
	custody, err := s.resolveCustody(ctx, mid, scope)
	if err != nil {
		return nil, err
	}
	out.Custody = custody
	return out, nil
}

// resolveCustody arms a PSP's third-party custody arrangement. nil = the PSP
// holds its own instruments (the overwhelmingly common case). A REFERENCED
// custodian that cannot be fully armed is a fail-closed error, never a silent
// downgrade to "no custody" — that would charge the card as though the gateway
// held it, which is the wrong charge and not a degraded one.
func (s *MerchantsSource) resolveCustody(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope) (*config.ResolvedCustodian, error) {
	if captured := db.CustodianIDFromContext(ctx); captured != uuid.Nil {
		scope.CustodianID = &captured
	}
	if scope.CustodianID == nil {
		return nil, nil
	}
	svc := s.service()
	if svc == nil {
		return nil, fmt.Errorf("psp %s/%s: merchants service is not armed: %w", scope.Rail, scope.AccountID, ErrRailNotArmed)
	}
	custodian, ok, err := svc.CustodianScopeByID(ctx, mid, *scope.CustodianID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("psp %s/%s references custodian %s: %w: %w",
			scope.Rail, scope.AccountID, *scope.CustodianID, merchants.ErrCustodianNotDeclared, ErrRailNotArmed)
	}
	return s.custodianConfig(ctx, mid, custodian)
}

// custodianConfig materializes ONE declared custodian into its runtime shape:
// registry-validated settings plus its private credentials from the secret
// store. Shared by PSP resolution and by custodian-routed webhooks, so both
// arm from exactly the same row and the same secret names.
func (s *MerchantsSource) custodianConfig(ctx context.Context, mid billing.MerchantID, custodian merchants.CustodianScope) (*config.ResolvedCustodian, error) {
	if desc, ok := custodians.DescriptorOf(custodian.Kind); ok && desc.Hosted {
		return s.service().PlatformCustodianConfig(ctx, mid, custodian.ID)
	}
	d, err := custodians.Require(custodian.Kind)
	if err != nil {
		return nil, fmt.Errorf("custodian %q: %w", custodian.Key, err)
	}
	settings, err := custodians.ParseSettings(d.Kind, custodian.Settings)
	if err != nil {
		return nil, fmt.Errorf("custodian %q: %w", custodian.Key, err)
	}
	out := &config.ResolvedCustodian{
		Environment:                 custodian.Environment,
		Key:                         custodian.Key,
		Custodian:                   d.Kind,
		AccountID:                   custodian.AccountID,
		PublicAPIKey:                settings.PublicAPIKey,
		ProfileID:                   settings.ProfileID,
		NetworkTokens:               settings.NetworkTokens,
		AccountUpdater:              settings.AccountUpdater,
		AccountUpdaterLookaheadDays: settings.LookaheadDays(),
	}
	if endpoint := d.DefaultEndpoint(custodian.Environment); endpoint != "" {
		out.APIBaseURL = endpoint
	}
	for _, slot := range d.Secrets {
		value, found, err := s.custodianSecret(ctx, mid, custodian, slot.Name)
		if err != nil {
			return nil, fmt.Errorf("custodian %q: %w", custodian.Key, err)
		}
		if !found {
			if slot.Required {
				return nil, fmt.Errorf("custodian %q (%s): required secret %s is missing: %w", custodian.Key, d.Kind, slot.Name, ErrRailNotArmed)
			}
			continue
		}
		if slot.Name == custodians.SecretAPIKey {
			out.APIKey = value
		}
	}
	return out, nil
}

func (s *MerchantsSource) custodianSecret(ctx context.Context, mid billing.MerchantID, custodian merchants.CustodianScope, key string) (string, bool, error) {
	svc := s.service()
	if svc == nil || svc.Secrets() == nil {
		return "", false, nil
	}
	// Custodial credentials ride the same version floor as every provider
	// credential: a rotation on another node is effective here at once.
	ref, err := custodian.SecretRef(key)
	if err != nil {
		return "", false, err
	}
	sec, err := merchants.ReadSecretRef(ctx, svc.Secrets(), mid, ref)
	if errors.Is(err, merchants.ErrSecretNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	value := strings.TrimSpace(sec.Value)
	return value, value != "", nil
}

// CustodianConfig resolves a declared custodian by its VENDOR identity — the
// only handle an inbound custodian webhook has (a Basis Theory event carries a
// tenant id, no merchant and no PSP). The ctx merchant must already be pinned
// by the cross-merchant directory lookup.
func (s *MerchantsSource) CustodianConfig(ctx context.Context, kind, accountID string) (*config.ResolvedCustodian, error) {
	svc := s.service()
	if svc == nil {
		return nil, fmt.Errorf("resolve custodian %s: merchants service is not armed: %w", kind, ErrRailNotArmed)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve custodian %s: %w", kind, err)
	}
	custodian, ok, err := svc.CustodianScopeByIdentity(ctx, mid, kind, accountID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("custodian %s tenant %q: %w: %w", kind, accountID, merchants.ErrCustodianNotDeclared, ErrRailNotArmed)
	}
	return s.custodianConfig(ctx, mid, custodian)
}

// SolanaRailConfig is a Solana PSP's runtime configuration: its environment
// is its network, where it accepts SOL and USDC (SOL alone on testnet).
func SolanaRailConfig(environment, rpcURL string) *config.SolanaRailConfig {
	return &config.SolanaRailConfig{Network: environment, RPCURL: rpcURL, Tokens: solanatokens.Accepted(environment)}
}

// FixedSet is a static Source over an in-memory PSPSet — a
// test stand-in for Layer B. Production graphs must never construct one.
type FixedSet config.PSPSet

func (f FixedSet) Armed(_ context.Context, rail string) (bool, error) {
	railType := models.Rail(strings.ToLower(strings.TrimSpace(rail)))
	_, proc, err := config.PSPSet(f).ActiveRailByType(railType)
	if err != nil {
		return false, err
	}
	if proc == nil {
		return false, nil
	}
	if railType == models.RailCCBill && proc.ToCCBillConfig().DefaultSalt() == "" {
		return false, nil
	}
	return true, nil
}

func (f FixedSet) RailConfig(_ context.Context, rail, accountID string) (*config.ResolvedPSP, error) {
	set := config.PSPSet(f)
	railType := models.Rail(strings.ToLower(strings.TrimSpace(rail)))
	if accountID = strings.TrimSpace(accountID); accountID != "" {
		for _, key := range set.RailKeysByType(railType) {
			if set[key].EffectiveAccountID() == accountID {
				return withPSPKey(set[key], key), nil
			}
		}
		return nil, fmt.Errorf("rail %s account %q: %w", rail, accountID, ErrRailNotArmed)
	}
	key, proc, err := set.ActiveRailByType(railType)
	if err != nil {
		return nil, err
	}
	if proc == nil {
		return nil, fmt.Errorf("rail %s: %w", rail, ErrRailNotArmed)
	}
	return withPSPKey(proc, key), nil
}

// CustodianConfig finds the declared custodian by vendor identity among the
// set's PSPs. In production one custodians row backs them all; in a FixedSet
// the same *CustodianConfig is simply shared by each PSP that references it.
func (f FixedSet) CustodianConfig(_ context.Context, kind, accountID string) (*config.ResolvedCustodian, error) {
	kind = custodians.Normalize(kind)
	accountID = strings.TrimSpace(accountID)
	for _, proc := range config.PSPSet(f) {
		if proc == nil || proc.Custody == nil {
			continue
		}
		if custodians.Normalize(proc.Custody.Custodian) != kind {
			continue
		}
		if accountID != "" && strings.TrimSpace(proc.Custody.AccountID) != accountID {
			continue
		}
		return proc.Custody, nil
	}
	return nil, fmt.Errorf("custodian %s tenant %q: %w: %w", kind, accountID, merchants.ErrCustodianNotDeclared, ErrRailNotArmed)
}

// withPSPKey returns a copy of proc carrying its resolved PSP key (the set's
// map name), matching MerchantsSource's scope.Key population.
func withPSPKey(proc *config.ResolvedPSP, key string) *config.ResolvedPSP {
	out := *proc
	out.Key = strings.ToLower(strings.TrimSpace(key))
	if out.ID == uuid.Nil {
		// A fixture PSP still has a stable identity: provider clients are
		// never built without one.
		out.ID = uuid.NewSHA1(uuid.NameSpaceURL, []byte("openrails:fixed-psp:"+string(out.EffectiveRail(key))+":"+out.EffectiveAccountID()))
	}
	return &out
}
