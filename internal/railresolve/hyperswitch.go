package railresolve

import (
	"context"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/integrations/hyperswitch"
	"github.com/open-rails/openrails/internal/merchants"
)

// HyperSwitchClient builds the client of one merchant-owned HyperSwitch
// custodian from its configuration. The caller selects the custodian, applies
// operation/archive policy, and qualifies the concrete deployment contract
// before granting SDK or PSP access. An archive does not itself revoke an
// existing obligation's custody.
// Its transport writes nothing while the owner's posture is readonly, nor
// without postures.
func HyperSwitchClient(ctx context.Context, cfg *billing.Config, postures controls.Reader, owner billing.MerchantID, custodian merchants.CustodianScope) (*hyperswitch.Client, error) {
	if cfg == nil || cfg.HyperSwitch == (billing.HyperSwitchConfig{}) || owner.IsZero() || custodian.ID == uuid.Nil || custodian.Kind != models.CustodianHyperSwitch || custodian.Environment == config.ClassLive && config.HyperSwitchFixture(cfg) {
		return nil, hyperswitch.ErrBinding
	}
	parsed, err := custodians.ParseSettings(custodian.Kind, custodian.Settings)
	if err != nil {
		return nil, hyperswitch.ErrBinding
	}
	apiKey := custodian.Secret(custodians.SecretAPIKey)
	if apiKey == "" {
		return nil, hyperswitch.ErrUnavailable
	}
	return hyperswitch.New(hyperswitch.Config{BaseURL: cfg.HyperSwitch.APIBaseURL, MerchantID: custodian.AccountID, ProfileID: parsed.ProfileID, APIKey: hyperswitch.Secret(apiKey), ReadOnly: readOnly(ctx, postures, owner)})
}

// BasisTheoryClient builds merchant's Basis Theory client from cfg. Its
// transport writes nothing while the merchant's posture is readonly, nor
// without postures.
func BasisTheoryClient(ctx context.Context, postures controls.Reader, merchant billing.MerchantID, cfg basistheory.Config) (*basistheory.Client, error) {
	cfg.ReadOnly = cfg.ReadOnly || readOnly(ctx, postures, merchant)
	return basistheory.New(cfg)
}

func readOnly(ctx context.Context, postures controls.Reader, merchant billing.MerchantID) bool {
	return postures == nil || merchant.IsZero() || postures.Posture(ctx, merchant.UUID()).ReadOnly()
}
