package checkout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
)

// Custodian-held cards: a neutral vault holds the card and the NMI PSP's own
// gateway charges it through the custodian's proxy. Invoice pay, the NMI sale,
// and token-vault card setup charge through this service. Network-token
// provisioning rides behind the merchant flag and is never load-bearing.

// CustodianSaleService charges custodian-held cards.
type CustodianSaleService struct {
	Custodians          *custodians.Registry
	CustodianTransports custodians.Transports
	RailsRegistry       *rails.Registry
	DB                  *db.DB
	clock               clockwork.Clock
	Rails               railresolve.Source
	Log                 *slog.Logger
}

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

func (s *CustodianSaleService) custodiansRegistry() *custodians.Registry {
	if s != nil && s.Custodians != nil {
		return s.Custodians
	}
	return custodians.Default()
}

// resolveConfig arms the ctx merchant's custodian-held-card credentials: the
// NMI PSP that charges, and the custodian it references.
func (s *CustodianSaleService) resolveConfig(ctx context.Context) (*custodialPSP, error) {
	if s.Rails == nil {
		return nil, errors.New("rail resolution not configured")
	}
	rc, err := s.Rails.RailConfig(ctx, string(models.RailNMI), "")
	if err != nil {
		return nil, err
	}
	if rc.Custody == nil || rc.Custody.Custodian == "" || models.PSPVault(rc.Custody.Custodian) {
		return nil, errors.New("nmi psp declares no third-party custodian; custodian purchase is not armed")
	}
	if rc.NMI == nil || strings.TrimSpace(rc.NMI.SecurityKey) == "" {
		return nil, errors.New("nmi psp resolved without a gateway security key")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	return &custodialPSP{
		Custody:            rc.Custody,
		GatewaySecurityKey: rc.NMI.SecurityKey,
		MerchantID:         mid,
		Scope:              merchants.PSPScope{ID: rc.ID, Rail: string(models.RailNMI), AccountID: rc.EffectiveAccountID(), Key: rc.Key},
		Settings:           rc.ToNMIProviderSettings(),
	}, nil
}

func (s *CustodianSaleService) resolveCustody(ctx context.Context, psp uuid.UUID) (*custodialPSP, custodians.Credentials, error) {
	if s == nil {
		return nil, custodians.Credentials{}, errors.New("custodian purchase is not configured")
	}
	cfg, err := s.resolveConfig(db.WithPSPID(ctx, psp))
	if err != nil {
		return nil, custodians.Credentials{}, err
	}
	if cfg.Scope.ID != psp {
		return nil, custodians.Credentials{}, errors.New("the custodian's PSP resolved as another account")
	}
	creds, err := credentialsFromResolvedCustodian(ctx, s.DB, s.CustodianTransports, cfg.MerchantID, cfg.Custody)
	if err != nil {
		return nil, custodians.Credentials{}, err
	}
	return cfg, creds, nil
}

func (s *CustodianSaleService) tokenCapture(ctx context.Context, psp uuid.UUID) (*custodialPSP, custodians.Credentials, custodians.TokenCaptureAdapter, error) {
	cfg, creds, err := s.resolveCustody(ctx, psp)
	if err != nil {
		return nil, custodians.Credentials{}, nil, err
	}
	adapter, ok := custodians.As[custodians.TokenCaptureAdapter](s.custodiansRegistry(), cfg.Custody.Custodian)
	if !ok {
		return nil, custodians.Credentials{}, nil, fmt.Errorf("custodian %s does not support token-intent capture", cfg.Custody.Custodian)
	}
	return cfg, creds, adapter, nil
}

func (s *CustodianSaleService) gatewayTarget(ctx context.Context, cfg *custodialPSP) (custodians.GatewayTarget, error) {
	checkoutRail, ok := rails.As[rails.CardCheckoutAdapter](s.RailsRegistry, models.RailNMI)
	if !ok {
		return custodians.GatewayTarget{}, errors.New("nmi proxy target adapter is not configured")
	}
	target := rails.PSPTarget{
		MerchantID:  cfg.MerchantID,
		ID:          cfg.Scope.ID,
		Key:         cfg.Scope.Key,
		Rail:        models.RailNMI,
		Environment: cfg.Scope.Environment,
		AccountID:   cfg.Scope.AccountID,
		Declared:    cfg.Scope.Declared,
		Settings:    cfg.Scope.Settings,
	}
	if cfg.GatewaySecurityKey != "" {
		target.Secrets = map[string]string{"security_key": cfg.GatewaySecurityKey}
	}
	proxyTarget, err := checkoutRail.ProxyTarget(ctx, target)
	if err != nil {
		return custodians.GatewayTarget{}, err
	}
	secKey := cfg.GatewaySecurityKey
	if secKey == "" {
		secKey = proxyTarget.Secret
	}
	return custodians.GatewayTarget{
		Rail:        proxyTarget.Rail,
		Destination: proxyTarget.Destination,
		Secret:      secKey,
		Gateway:     proxyTarget.Gateway,
	}, nil
}

func (s *CustodianSaleService) proxyCharger(ctx context.Context, cfg *custodialPSP, creds custodians.Credentials, src custodians.ProxyChargeSource) (*proxyChargeBridge, error) {
	provider, ok := custodians.As[custodians.ProxyChargerProvider](s.custodiansRegistry(), cfg.Custody.Custodian)
	if !ok {
		return nil, fmt.Errorf("custodian %s does not support proxy charging", cfg.Custody.Custodian)
	}
	target, err := s.gatewayTarget(ctx, cfg)
	if err != nil {
		return nil, err
	}
	charger, err := provider.NewProxyCharger(ctx, custodians.ProxyChargerOptions{
		Credentials: creds,
		Target:      target,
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
func (s *CustodianSaleService) provisionNetworkToken(ctx context.Context, psp uuid.UUID, merchantID, instrumentID uuid.UUID, methodRef, reference string) {
	cfg, creds, err := s.resolveCustody(ctx, psp)
	if err != nil || !cfg.Custody.NetworkTokens {
		return
	}
	provider, ok := custodians.As[custodians.NetworkTokenProvider](s.custodiansRegistry(), cfg.Custody.Custodian)
	if !ok {
		return
	}
	nt, err := provider.ProvisionNetworkToken(ctx, creds, methodRef, "btnt:"+reference)
	if err != nil {
		s.Log.WarnContext(ctx, "custodian sale: network token provisioning failed; instrument stays pan_proxy (never load-bearing)", logx.Err(err), "method_ref", methodRef)
		return
	}
	if s.DB == nil {
		return
	}
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := payments.ApplyCardLifecycle(ctx, s.DB.NewWithPgxTx(tx).Gen(ctx), payments.CardEvent{
			MerchantID: merchantID, PaymentMethodID: instrumentID, Source: payments.SourceNetworkToken,
			Card: payments.Card{NetworkTokenID: nt.ID, NetworkTokenStatus: nt.Status, NetworkTokenPAR: nt.PAR}, At: s.clock.Now(),
		})
		return err
	})
	if err != nil {
		s.Log.WarnContext(ctx, "custodian sale: failed to persist network token on instrument", logx.Err(err))
	}
}
