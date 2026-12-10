// Package hyperswitch provides the concrete custodian adapter and token-only
// HTTP client for the operator's fixed HyperSwitch custody deployment,
// including policy binding freezing, proxy charging, session card capture, and
// card removal. It never requests raw card data and never submits a card number.
package hyperswitch

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
)

// Deps supplies deployment-level configuration for the HyperSwitch custodian
// adapter. When ConfigFn is set, APIBaseURL, SDKURL and Fixture are read live
// from deployment configuration.
type Deps struct {
	APIBaseURL string
	SDKURL     string
	Fixture    bool
	ConfigFn   func() *billing.Config
}

// Custodian is the HyperSwitch neutral vault adapter.
type Custodian struct {
	custodians.StaticAdapter
	deps Deps
}

// New constructs the HyperSwitch custodian adapter.
func New(deps ...Deps) *Custodian {
	var d Deps
	if len(deps) > 0 {
		d = deps[0]
	}
	return &Custodian{
		StaticAdapter: custodians.StaticAdapterFor(models.CustodianHyperSwitch),
		deps:          d,
	}
}

// ClientForCustodian builds the client of one merchant-owned HyperSwitch
// custodian from its configuration. Its transport writes nothing while the
// owner's posture is readonly, nor without postures.
func ClientForCustodian(ctx context.Context, cfg *billing.Config, postures controls.Reader, owner billing.MerchantID, custodian merchants.CustodianScope) (*Client, error) {
	if cfg == nil || cfg.HyperSwitch == (billing.HyperSwitchConfig{}) || owner.IsZero() || custodian.ID == uuid.Nil || custodian.Kind != models.CustodianHyperSwitch || custodian.Environment == config.ClassLive && config.HyperSwitchFixture(cfg) {
		return nil, ErrBinding
	}
	parsed, err := custodians.ParseSettings(custodian.Kind, custodian.Settings)
	if err != nil {
		return nil, ErrBinding
	}
	apiKey := custodian.Secret(custodians.SecretAPIKey)
	if apiKey == "" {
		return nil, ErrUnavailable
	}
	readOnly := postures == nil || owner.IsZero() || postures.Posture(ctx, owner.UUID()).ReadOnly()
	return NewClient(Config{
		BaseURL:    cfg.HyperSwitch.APIBaseURL,
		MerchantID: custodian.AccountID,
		ProfileID:  parsed.ProfileID,
		APIKey:     Secret(apiKey),
		ReadOnly:   readOnly,
	})
}

func (c *Custodian) liveDeps() (apiBaseURL, sdkURL string, fixture bool) {
	if c == nil {
		return "", "", false
	}
	if c.deps.ConfigFn != nil {
		cfg := c.deps.ConfigFn()
		if cfg == nil || cfg.HyperSwitch == (billing.HyperSwitchConfig{}) {
			return "", "", false
		}
		canonical, err := custodians.CanonicalDeploymentURL(cfg.HyperSwitch.APIBaseURL)
		if err != nil {
			return "", "", false
		}
		return canonical, strings.TrimSpace(cfg.HyperSwitch.SDKURL), config.HyperSwitchFixture(cfg)
	}
	return strings.TrimSpace(c.deps.APIBaseURL), strings.TrimSpace(c.deps.SDKURL), c.deps.Fixture
}

func (c *Custodian) deploymentURL(creds custodians.Credentials) string {
	if u := strings.TrimSpace(creds.DeploymentURL); u != "" {
		return u
	}
	apiBase, _, _ := c.liveDeps()
	return apiBase
}

func (c *Custodian) liveFixtureBlocked(env string) bool {
	_, _, fixture := c.liveDeps()
	return fixture && strings.EqualFold(strings.TrimSpace(env), config.ClassLive)
}

var _ custodians.Adapter = (*Custodian)(nil)
