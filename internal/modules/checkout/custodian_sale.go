package checkout

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/rails"
)

// Custodian-held cards: a neutral vault holds the card and the NMI PSP's own
// gateway charges it through the custodian's proxy. Invoice pay, the NMI sale,
// and token-vault card setup charge through these helpers. Network-token
// provisioning rides behind the merchant flag and is never load-bearing.

// custodialPSP is the resolved arrangement one custodian sale charges through:
// the PSP's own gateway credentials plus the custodian that holds the card.
type custodialPSP struct {
	Custody            *config.ResolvedCustodian
	GatewaySecurityKey string
	// The charging PSP's exact identity and declared credential set.
	MerchantID billing.MerchantID
	Scope      merchants.PSPScope
	Settings   *config.NMIProviderSettings
}

// resolveCustodianConfig arms the ctx merchant's custodian-held-card credentials: the
// PSP that charges (NMI or Stripe), and the custodian it references.
func (s *Collector) resolveCustodianConfig(ctx context.Context) (*custodialPSP, error) {
	if s == nil || s.deps == nil || s.deps.rails == nil {
		return nil, errors.New("rail resolution not configured")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	rail := string(models.RailNMI)
	if pspID := db.PSPIDFromContext(ctx); pspID != uuid.Nil {
		if svc := merchants.Of(s.deps.db); svc != nil {
			if scope, found, serr := svc.PSPScopeByID(ctx, mid, pspID); serr == nil && found && scope.Rail != "" {
				rail = scope.Rail
			}
		}
	}
	rc, err := s.deps.rails.RailConfig(ctx, rail, "")
	if err != nil {
		return nil, err
	}
	if rc.Custody == nil || rc.Custody.Custodian == "" || models.PSPVault(rc.Custody.Custodian) {
		return nil, fmt.Errorf("%s psp declares no third-party custodian; custodian purchase is not armed", rail)
	}
	var secKey string
	switch models.Rail(rail) {
	case models.RailNMI:
		if rc.NMI == nil || strings.TrimSpace(rc.NMI.SecurityKey) == "" {
			return nil, errors.New("nmi psp resolved without a gateway security key")
		}
		secKey = rc.NMI.SecurityKey
	case models.RailStripe:
		if rc.Stripe == nil || strings.TrimSpace(rc.Stripe.SecretKey) == "" {
			return nil, errors.New("stripe psp resolved without a secret key")
		}
		secKey = rc.Stripe.SecretKey
	default:
		return nil, fmt.Errorf("rail %s does not support custodian charging", rail)
	}
	return &custodialPSP{
		Custody:            rc.Custody,
		GatewaySecurityKey: secKey,
		MerchantID:         mid,
		Scope:              merchants.PSPScope{ID: rc.ID, Rail: rail, Environment: rc.Environment, AccountID: rc.EffectiveAccountID(), Key: rc.Key},
		Settings:           rc.ToNMIProviderSettings(),
	}, nil
}

func (s *Collector) resolveCustody(ctx context.Context, psp uuid.UUID) (*custodialPSP, custodians.Credentials, error) {
	if s == nil || s.deps == nil {
		return nil, custodians.Credentials{}, errors.New("custodian purchase is not configured")
	}
	cfg, err := s.resolveCustodianConfig(db.WithPSPID(ctx, psp))
	if err != nil {
		return nil, custodians.Credentials{}, err
	}
	if cfg.Scope.ID != psp {
		return nil, custodians.Credentials{}, errors.New("the custodian's PSP resolved as another account")
	}
	creds, err := credentialsFromResolvedCustodian(ctx, s.deps.db, s.deps.custodianTransports, cfg.MerchantID, cfg.Custody)
	if err != nil {
		return nil, custodians.Credentials{}, err
	}
	return cfg, creds, nil
}

func (s *Collector) tokenCapture(ctx context.Context, psp uuid.UUID) (*custodialPSP, custodians.Credentials, custodians.TokenCaptureAdapter, error) {
	cfg, creds, err := s.resolveCustody(ctx, psp)
	if err != nil {
		return nil, custodians.Credentials{}, nil, err
	}
	adapter, ok := custodians.As[custodians.TokenCaptureAdapter](custodiansRegistryOrDefault(s.deps.custodians), cfg.Custody.Custodian)
	if !ok {
		return nil, custodians.Credentials{}, nil, fmt.Errorf("custodian %s does not support token-intent capture", cfg.Custody.Custodian)
	}
	return cfg, creds, adapter, nil
}

func (s *Collector) pspTargetForCustodial(cfg *custodialPSP) rails.PSPTarget {
	target := rails.PSPTarget{
		MerchantID:  cfg.MerchantID,
		ID:          cfg.Scope.ID,
		Key:         cfg.Scope.Key,
		Rail:        models.Rail(cfg.Scope.Rail),
		Environment: cfg.Scope.Environment,
		AccountID:   cfg.Scope.AccountID,
		Declared:    cfg.Scope.Declared,
		Settings:    cfg.Scope.Settings,
	}
	if cfg.GatewaySecurityKey != "" {
		switch target.Rail {
		case models.RailNMI:
			target.Secrets = map[string]string{"security_key": cfg.GatewaySecurityKey}
		case models.RailStripe:
			target.Secrets = map[string]string{"secret_key": cfg.GatewaySecurityKey}
		}
	}
	return target
}

func (s *Collector) detokenizingTransport(ctx context.Context, cfg *custodialPSP, creds custodians.Credentials, src custodians.ProxyChargeSource, verifyStored bool) (custodians.DetokenizingTransport, error) {
	provider, ok := custodians.As[custodians.DetokenizingTransportProvider](custodiansRegistryOrDefault(s.deps.custodians), cfg.Custody.Custodian)
	if !ok {
		return nil, fmt.Errorf("custodian %s does not support detokenizing transport", cfg.Custody.Custodian)
	}
	return provider.NewDetokenizingTransport(ctx, custodians.DetokenizingTransportOptions{
		Credentials:  creds,
		Source:       src,
		VerifyStored: verifyStored,
	})
}

func (s *Collector) proxyCharger(ctx context.Context, cfg *custodialPSP, creds custodians.Credentials, src custodians.ProxyChargeSource) (*proxyChargeBridge, error) {
	reg := custodiansRegistryOrDefault(s.deps.custodians)
	target := s.pspTargetForCustodial(cfg)
	if transportProvider, ok := custodians.As[custodians.DetokenizingTransportProvider](reg, cfg.Custody.Custodian); ok {
		rawCharger, hasRaw := rails.As[rails.RawCardCharger](s.deps.railsRegistry, target.Rail)
		if !hasRaw {
			return nil, fmt.Errorf("rail %s does not support raw-card charging", target.Rail)
		}
		transport, err := transportProvider.NewDetokenizingTransport(ctx, custodians.DetokenizingTransportOptions{
			Credentials: creds,
			Source:      src,
		})
		if err != nil {
			return nil, err
		}
		return &proxyChargeBridge{
			rawCharger: rawCharger,
			target:     target,
			transport:  transport,
			source:     src,
		}, nil
	}
	provider, ok := custodians.As[custodians.ProxyChargerProvider](reg, cfg.Custody.Custodian)
	if !ok {
		return nil, fmt.Errorf("custodian %s does not support proxy charging", cfg.Custody.Custodian)
	}
	var gatewayTarget custodians.GatewayTarget
	if checkoutRail, ok := rails.As[rails.CardCheckoutAdapter](s.deps.railsRegistry, target.Rail); ok {
		proxyTarget, err := checkoutRail.ProxyTarget(ctx, target)
		if err != nil {
			return nil, err
		}
		secKey := cfg.GatewaySecurityKey
		if secKey == "" {
			secKey = proxyTarget.Secret
		}
		gatewayTarget = custodians.GatewayTarget{
			Rail:        proxyTarget.Rail,
			Destination: proxyTarget.Destination,
			Secret:      secKey,
			Gateway:     proxyTarget.Gateway,
		}
	} else {
		gatewayTarget = custodians.GatewayTarget{Rail: target.Rail, Secret: cfg.GatewaySecurityKey}
	}
	charger, err := provider.NewProxyCharger(ctx, custodians.ProxyChargerOptions{
		Credentials: creds,
		Target:      gatewayTarget,
		Source:      src,
	})
	if err != nil {
		return nil, err
	}
	return &proxyChargeBridge{charger: charger}, nil
}

// provisionNetworkToken creates (or dedups onto) the card's network token via
// the custodian's NetworkTokenProvider capability and persists id/status/PAR.
// Failures warn — NT is never load-bearing on NMI.
func (s *Collector) provisionNetworkToken(ctx context.Context, psp uuid.UUID, merchantID, instrumentID uuid.UUID, methodRef, reference string) {
	cfg, creds, err := s.resolveCustody(ctx, psp)
	if err != nil || !cfg.Custody.NetworkTokens {
		return
	}
	provider, ok := custodians.As[custodians.NetworkTokenProvider](custodiansRegistryOrDefault(s.deps.custodians), cfg.Custody.Custodian)
	if !ok {
		return
	}
	nt, err := provider.ProvisionNetworkToken(ctx, creds, methodRef, "btnt:"+reference)
	if err != nil {
		s.logger().WarnContext(ctx, "custodian sale: network token provisioning failed; instrument stays pan_proxy (never load-bearing)", logx.Err(err), "method_ref", methodRef)
		return
	}
	if s.deps.db == nil {
		return
	}
	err = s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := payments.ApplyCardLifecycle(ctx, s.deps.db.NewWithPgxTx(tx).Gen(ctx), payments.CardEvent{
			MerchantID: merchantID, PaymentMethodID: instrumentID, Source: payments.SourceNetworkToken,
			Card: payments.Card{NetworkTokenID: nt.ID, NetworkTokenStatus: nt.Status, NetworkTokenPAR: nt.PAR}, At: s.now(),
		})
		return err
	})
	if err != nil {
		s.logger().WarnContext(ctx, "custodian sale: failed to persist network token on instrument", logx.Err(err))
	}
}
