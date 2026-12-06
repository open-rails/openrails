package merchants

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/rails"
)

// Browser purchase flows — how a frontend has to drive a rail. A frontend
// switches on this, not on a hardcoded list of rails.
const (
	// FlowTokenize: the browser tokenizes the card itself against the rail's
	// own public key, then posts the resulting token to /purchase.
	FlowTokenize = rails.BrowserFlowTokenize
	// FlowRedirect: OpenRails mints a hosted payment URL; the browser sends the
	// buyer there. No card ever touches the frontend, so no public key is needed.
	FlowRedirect = rails.BrowserFlowRedirect
	// FlowWallet: the buyer's wallet signs. Chain/token detail comes from
	// /solana/config + /solana/tokens.
	FlowWallet = rails.BrowserFlowWallet
	// FlowElements: the browser saves the card in the PSP's own embedded
	// fields, then purchase charges that saved card; any authentication runs
	// in the page. No card data reaches the host.
	FlowElements = rails.BrowserFlowElements
	// FlowCard: the page posts the card to OpenRails, which forwards it
	// ephemerally to the gateway (requires deployment pci_compliance: saq_d).
	// The browser loads no gateway script and needs no public key.
	FlowCard = rails.BrowserFlowCard
)

// A third-party custodian OVERRIDES the rail profile. Custody
// changes the browser contract, not the gateway: the PAN goes browser ->
// custodian, so the page needs the CUSTODIAN's public key and never the rail's
// tokenizer key. Which values those are is registry data on the custodian kind
// (internal/custodians), not a second whitelist here — the Public flag on a
// setting slot is the whitelist.

// PublicPSPConfig is the shared client wire type.
type PublicPSPConfig = billing.PSPPaymentConfig

// PublicPSPConfigFor projects an armed PSP onto its public browser config.
// ok=false means the PSP must not be advertised: an unknown rail, or a
// required public value the operator never declared. The reason is returned so
// the caller can log a misconfiguration loudly instead of serving a PSP a
// frontend cannot drive.
func PublicPSPConfigFor(scope PSPScope, custodian *CustodianScope, directCardEnabled bool) (PublicPSPConfig, string, bool) {
	rail := strings.ToLower(strings.TrimSpace(scope.Rail))
	provider, ok := rails.As[rails.BrowserProfileProvider](rails.DefaultStatic(), models.Rail(rail))
	if !ok {
		return PublicPSPConfig{}, "rail has no browser purchase profile", false
	}
	profile, known := provider.BrowserProfile()
	if !known {
		return PublicPSPConfig{}, "rail has no browser purchase profile", false
	}
	key := strings.ToLower(strings.TrimSpace(scope.Key))
	if key == "" {
		key = rail
	}

	out := PublicPSPConfig{
		PSPID:       billing.PSPID(scope.ID),
		Key:         key,
		Rail:        billing.Rail(rail),
		CardVault:   rail,
		DisplayName: rails.DisplayName(models.Rail(rail)),
		Flow:        profile.Flow,
	}
	if profile.DisplayName != "" {
		out.DisplayName = profile.DisplayName
	}

	if scope.CustodianID != nil {
		if custodian == nil {
			return PublicPSPConfig{}, "psp references a custodian that could not be resolved", false
		}
		if custodian.Archived {
			// Drain-only: the cards it already holds stay
			// chargeable, but a browser must not vault a NEW one into a
			// custodian the operator is draining.
			return PublicPSPConfig{}, "custodian " + custodian.Key + " is archived (drain-only)", false
		}
		d, err := custodians.Require(custodian.Kind)
		if err != nil {
			return PublicPSPConfig{}, err.Error(), false
		}
		if d.BrowserFlow == "" {
			return PublicPSPConfig{}, "custodian " + d.Kind + " has no browser purchase profile", false
		}
		public, reason, ok := d.PublicSettings(custodian.Settings)
		if !ok {
			return PublicPSPConfig{}, reason, false
		}
		out.CardVault = d.Kind
		out.Flow = d.BrowserFlow
		if len(public) > 0 {
			out.Config = public
		}
		return out, "", true
	}

	canDirectCard := directCardEnabled && rails.SupportsServerCardEntry(models.Rail(rail))
	for _, want := range profile.Settings {
		value := publicSettingValue(scope.Settings, want.Setting)
		if value == "" || (want.Allowed != nil && !want.Allowed(value)) {
			value = want.Default
		}
		if value == "" {
			if want.Required {
				if canDirectCard {
					out.Flow = FlowCard
					out.Config = nil
					out.DirectCard = true
					return out, "", true
				}
				return PublicPSPConfig{}, "missing required public setting " + want.Setting, false
			}
			continue
		}
		if out.Config == nil {
			out.Config = make(map[string]string, len(profile.Settings))
		}
		out.Config[want.Field] = value
	}
	if profile.EmbeddedFlow != "" && publicSettingValue(scope.Settings, profile.EmbeddedSetting) != "" {
		out.Flow = profile.EmbeddedFlow
	}
	out.DirectCard = canDirectCard
	return out, "", true
}

// publicSettingValue reads ONE named key out of a settings blob. It is the only
// reader the public projection has — there is deliberately no "copy the rest".
func publicSettingValue(settings map[string]any, key string) string {
	if len(settings) == 0 {
		return ""
	}
	switch v := settings[key].(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

// PublicPSPs lists the merchant's ARMED PSPs with each one's public browser
// config. Armed means exactly what purchase means by it: a non-archived
// billing.psps row for this merchant and rail whose full credential shape
// resolves — armed reports that, with the same resolver purchase routes
// through. A PSP declared without credentials (an import attribution) is an
// identity, never advertised as available.
func (s *Service) PublicPSPs(ctx context.Context, id billing.MerchantID, armed func(context.Context, PSPScope) (bool, error)) ([]PublicPSPConfig, error) {
	scopes, err := s.LivePSPScopes(ctx, id)
	if err != nil {
		return nil, err
	}
	// One extra round trip for the whole catalog, not one per custodial PSP:
	// several PSPs may reference the SAME custodian (that is the point of the
	// custodian registry).
	declared, err := s.ListCustodians(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("list custodians: %w", err)
	}
	byID := make(map[uuid.UUID]CustodianScope, len(declared))
	for _, c := range declared {
		byID[c.ID] = c
	}
	// The hosted vault's public key, read once for every PSP storing cards
	// in it.
	var platformConfig *config.ResolvedCustodian
	var platformErr error
	platformRead := false
	out := make([]PublicPSPConfig, 0, len(scopes))
	for _, scope := range scopes {
		var custodian *CustodianScope
		if scope.CustodianID != nil {
			if c, ok := byID[*scope.CustodianID]; ok {
				custodian = &c
			}
		}
		if armed != nil {
			ok, err := armed(ctx, scope)
			if err != nil && storeFailure(err) {
				return nil, fmt.Errorf("resolve %s account %s: %w", scope.Rail, scope.AccountID, err)
			}
			if err != nil {
				// One PSP's credential check failing never takes the others
				// down: it is listed as temporarily unavailable, without the
				// values a browser would drive it with.
				s.notePSP(ctx, slog.LevelWarn, scope.ID, "unchecked", "payment config: PSP credentials could not be checked; listed as temporarily unavailable", logx.Err(err), "merchant_id", id.String(), "rail", scope.Rail, "psp", scope.Key)
				cfg, _, _ := PublicPSPConfigFor(scope, custodian, s.isDirectCardEnabled())
				if cfg.PSPID.IsZero() {
					cfg.PSPID, cfg.Rail, cfg.Key = billing.PSPID(scope.ID), billing.Rail(strings.ToLower(scope.Rail)), strings.ToLower(scope.Key)
				}
				cfg.Config = nil
				cfg.DirectCard = false
				cfg.Status, cfg.RetryAfter = billing.PSPTemporarilyUnavailable, pspRetryAfterSeconds
				out = append(out, cfg)
				continue
			}
			if !ok {
				s.notePSP(ctx, slog.LevelInfo, scope.ID, "unarmed", "payment config: declared PSP is not armed", "merchant_id", id.String(), "rail", scope.Rail, "psp", scope.Key)
				continue
			}
		}
		if custodian != nil {
			if desc, ok := custodians.DescriptorOf(custodian.Kind); ok && desc.Hosted {
				if !platformRead {
					platformConfig, platformErr = s.PlatformCustodianConfig(ctx, id, custodian.ID)
					platformRead = true
				}
				cfg := PublicPSPConfig{PSPID: billing.PSPID(scope.ID), Key: scope.Key, Rail: billing.Rail(scope.Rail), CardVault: custodian.Kind, Flow: desc.BrowserFlow, DisplayName: rails.DisplayName(models.Rail(scope.Rail))}
				if platformErr != nil {
					cfg.Status, cfg.RetryAfter = billing.PSPTemporarilyUnavailable, pspRetryAfterSeconds
				} else {
					cfg.Config = map[string]string{"public_api_key": platformConfig.PublicAPIKey}
				}
				pspNoted.Clear(scope.ID)
				out = append(out, cfg)
				continue
			}
		}
		cfg, reason, ok := PublicPSPConfigFor(scope, custodian, s.isDirectCardEnabled())
		if !ok {
			s.notePSP(ctx, slog.LevelWarn, scope.ID, "withheld: "+reason, "payment config: armed PSP withheld from browsers", "merchant_id", id.String(), "rail", scope.Rail, "psp", scope.Key, "reason", reason)
			continue
		}
		pspNoted.Clear(scope.ID)
		out = append(out, cfg)
	}
	selectors, err := s.pspSelectors(ctx, id)
	if err != nil {
		return nil, err
	}
	taking := make(map[billing.PSPID]bool, len(scopes))
	for _, scope := range scopes {
		taking[billing.PSPID(scope.ID)] = scope.TakesNewPayments
	}
	for i := range out {
		out[i].Routed = taking[out[i].PSPID] && (selectors == nil || selectors[out[i].Key] || selectors[string(out[i].Rail)])
	}
	return out, nil
}

// BrowserPSPs are the PSPs a browser can pay through now: those PublicPSPs
// lists without a status. A PSP it withholds, such as an NMI account without
// a tokenization_key, is not among them however routing ranks it.
func (s *Service) BrowserPSPs(ctx context.Context, id billing.MerchantID, armed func(context.Context, PSPScope) (bool, error)) (map[billing.PSPID]bool, error) {
	psps, err := s.PublicPSPs(ctx, id, armed)
	if err != nil {
		return nil, err
	}
	out := make(map[billing.PSPID]bool, len(psps))
	for _, p := range psps {
		out[p.PSPID] = p.Status == ""
	}
	return out, nil
}

// ArmedPSPs reports which of pspIDs are armed, as PublicPSPs asks it of
// each: live, and its full credential shape resolving through armed. A store
// failure is an error; any other refusal leaves the PSP unarmed.
func (s *Service) ArmedPSPs(ctx context.Context, id billing.MerchantID, pspIDs []billing.PSPID, armed func(context.Context, PSPScope) (bool, error)) (map[billing.PSPID]bool, error) {
	out := make(map[billing.PSPID]bool, len(pspIDs))
	if len(pspIDs) == 0 || armed == nil {
		return out, nil
	}
	j, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	for _, pspID := range pspIDs {
		scope, ok := j.byID(pspID.UUID())
		if !ok || scope.Archived {
			continue
		}
		ok, err := armed(ctx, scope)
		if err != nil && storeFailure(err) {
			return nil, fmt.Errorf("resolve %s account %s: %w", scope.Rail, scope.AccountID, err)
		}
		out[pspID] = err == nil && ok
	}
	return out, nil
}

// pspSelectors is every PSP key or rail the merchant's PSP routing
// can pick; nil means no policy, so routing may pick any armed PSP that
// takes new payments.
func (s *Service) pspSelectors(ctx context.Context, id billing.MerchantID) (map[string]bool, error) {
	if s.config == nil {
		return nil, nil
	}
	set, err := s.config.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load PSP routing policy: %w", err)
	}
	routing := set.Merchant.Value.PSPRouting
	if routing == nil || len(*routing) == 0 {
		return nil, nil
	}
	selectors := map[string]bool{}
	for _, rule := range *routing {
		for _, selector := range rule.Prefer {
			selectors[strings.ToLower(strings.TrimSpace(selector))] = true
		}
	}
	return selectors, nil
}

// Browser purchase drivers: how @openrails/billing-ui executes one option.
const (
	DriverCollectJS      = "collect_js"
	DriverCard           = "card"
	DriverStripeElements = "stripe_elements"
	DriverRedirect       = "redirect"
	DriverSolanaPay      = "solana_pay"
)

// pspRetryAfterSeconds is when a browser should ask again for a PSP
// whose credentials could not be checked.
const pspRetryAfterSeconds = 30

// storeFailure is an error of OpenRails' own database or of the request
// itself: the document cannot be built at all, so it stays a 5xx.
func storeFailure(err error) bool {
	var pgErr *pgconn.PgError
	var connectErr *pgconn.ConnectError
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.As(err, &pgErr) || errors.As(err, &connectErr) || pgconn.Timeout(err)
}

// pspNoted is the state each PSP's public config last logged.
var pspNoted logx.States

// notePSP logs a PSP the public config degrades or leaves out, at level once
// per state of the PSP and at debug while the state holds.
func (s *Service) notePSP(ctx context.Context, level slog.Level, psp uuid.UUID, state, msg string, args ...any) {
	if !pspNoted.Changed(psp, state) {
		level = slog.LevelDebug
	}
	s.Log.Log(ctx, level, msg, args...)
}
