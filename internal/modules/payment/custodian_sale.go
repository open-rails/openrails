package payment

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/modules/payments/rails/nmiproxy"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Custodian-held cards: the custodian (Basis Theory) holds the card and the
// NMI PSP's own gateway charges it through the custodian's proxy. Invoice pay,
// the NMI sale and platform card setup charge through this service.
// Network-token provisioning rides behind the merchant flag and is never
// load-bearing.

// CustodianSaleService charges custodian-held cards.
type CustodianSaleService struct {
	BasisTheoryTransport http.RoundTripper
	CustodianTransports  custodians.Transports
	NMIClients           *railresolve.NMIFactory
	DB                   *db.DB
	clock                clockwork.Clock
	Rails                railresolve.Source
	Log                  *slog.Logger
}

func (s *CustodianSaleService) custodianTransport(kind string) http.RoundTripper {
	if s == nil {
		return nil
	}
	if t := s.CustodianTransports.TransportFor(kind); t != nil {
		return t
	}
	if custodians.ProtocolOf(kind) == custodians.ProtocolBasisTheory {
		return s.BasisTheoryTransport
	}
	return nil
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

// nmiFactory is the single PSP-scoped factory.
func (s *CustodianSaleService) nmiFactory() *railresolve.NMIFactory {
	if s.NMIClients != nil {
		return s.NMIClients
	}
	return &railresolve.NMIFactory{Postures: controls.View{DB: s.DB}, Log: s.Log}
}

func (s *CustodianSaleService) btClient(ctx context.Context, cfg *custodialPSP) (*basistheory.Client, error) {
	if cfg == nil || cfg.Custody == nil || (cfg.Custody.Custodian != models.CustodianBasisTheory && cfg.Custody.Custodian != models.CustodianPlatform) {
		return nil, errors.New("this custodian does not support the Basis Theory sale transport")
	}
	transport := s.custodianTransport(cfg.Custody.Custodian)
	if transport != nil && cfg.Custody.Environment != config.ClassTest {
		return nil, errors.New("live custody cannot use a test wire")
	}
	return railresolve.BasisTheoryClient(ctx, controls.View{DB: s.DB}, cfg.MerchantID, basistheory.Config{
		APIKey:        cfg.Custody.APIKey,
		BaseURL:       cfg.Custody.APIBaseURL,
		WebhookKeyURL: cfg.Custody.WebhookKeyURL,
		Transport:     transport,
	})
}

func (s *CustodianSaleService) charger(ctx context.Context, cfg *custodialPSP) (*nmiproxy.Charger, error) {
	bt, err := s.btClient(ctx, cfg)
	if err != nil {
		return nil, err
	}
	posture, err := s.nmiFactory().ProxyPosture(cfg.MerchantID, cfg.Scope, cfg.Settings)
	if err != nil {
		return nil, err
	}
	return nmiproxy.New(s.Log, bt, nmiproxy.GatewayConfig{SecurityKey: cfg.GatewaySecurityKey, DirectPostURL: posture.DirectPostURL, Posture: posture}), nil
}

// basisTheory is the Basis Theory custody of the NMI PSP psp: its proxy
// charger and the custodian's API.
func (s *CustodianSaleService) basisTheory(ctx context.Context, psp uuid.UUID) (*custodialPSP, *nmiproxy.Charger, *basistheory.Client, error) {
	if s == nil {
		return nil, nil, nil, errors.New("custodian purchase is not configured")
	}
	cfg, err := s.resolveConfig(db.WithPSPID(ctx, psp))
	if err != nil {
		return nil, nil, nil, err
	}
	if cfg.Scope.ID != psp {
		return nil, nil, nil, errors.New("the custodian's PSP resolved as another account")
	}
	bt, err := s.btClient(ctx, cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	proxy, err := s.charger(ctx, cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	return cfg, proxy, bt, nil
}

// provisionNetworkToken creates (or dedups onto) the card's network token and
// persists id/status/PAR. Failures warn — NT is never load-bearing on NMI.
func (s *CustodianSaleService) provisionNetworkToken(ctx context.Context, bt *basistheory.Client, merchantID, instrumentID uuid.UUID, tokenID, invoiceID string) {
	nt, err := bt.CreateNetworkToken(ctx, basistheory.NetworkTokenRequest{
		TokenID:        tokenID,
		IdempotencyKey: "btnt:" + invoiceID,
	})
	if err != nil {
		s.Log.WarnContext(ctx, "custodian sale: network token provisioning failed; instrument stays pan_proxy (never load-bearing)", logx.Err(err), "bt_token_id", tokenID)
		return
	}
	if s.DB == nil {
		return
	}
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := paymentmethods.ApplyCardLifecycle(ctx, s.DB.NewWithPgxTx(tx).Gen(ctx), paymentmethods.CardEvent{
			MerchantID: merchantID, PaymentMethodID: instrumentID, Source: paymentmethods.SourceNetworkToken,
			Card: paymentmethods.Card{NetworkTokenID: nt.ID, NetworkTokenStatus: nt.Status, NetworkTokenPAR: nt.PAR}, At: s.clock.Now(),
		})
		return err
	})
	if err != nil {
		s.Log.WarnContext(ctx, "custodian sale: failed to persist network token on instrument", logx.Err(err))
	}
}

// validatePlatformCollection trusts vendor-reported identity, never browser
// metadata. A shared tenant alone cannot establish which merchant collected it.
func validatePlatformCollection(c *config.ResolvedCustodian, intent *basistheory.TokenIntent) error {
	if c.Custodian == models.CustodianBasisTheory {
		if intent == nil || intent.Type != "card" || intent.TenantID != c.AccountID {
			return apperr.Invalidf("payment.token was not collected in this merchant's vault").WithParam("payment.token")
		}
		return nil
	}
	if c.Custodian != models.CustodianPlatform {
		return nil
	}
	if intent == nil || intent.Type != "card" || intent.TenantID != c.AccountID || intent.CreatedBy != c.CollectionApplicationID {
		return apperr.Invalidf("payment.token was not collected by this merchant's platform vault application").WithParam("payment.token")
	}
	return nil
}
