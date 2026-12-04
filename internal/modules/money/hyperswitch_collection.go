package money

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/hyperswitch"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	hscharge "github.com/open-rails/openrails/internal/modules/payments/rails/hyperswitch"
	"github.com/open-rails/openrails/internal/railresolve"
)

type hyperSwitchCollectionAdapter struct {
	charger *hscharge.Charger
	binding custodians.FrozenBinding
}

// PrepareHyperSwitchCharge reuses the existing scoped account/credential armer
// without invoking usage invoice preparation or choosing an unscheduled agreement.
// The caller rechecks method ownership against its frozen instrument and owns
// the durable submission fence. This helper compares the retained binding.
func PrepareHyperSwitchCharge(ctx context.Context, resolver *MerchantCollectionAdapterBuilder, method gen.BillingPaymentMethod, psp uuid.UUID, accepted custodians.FrozenBinding) (*hscharge.Charger, error) {
	if resolver == nil || method.Custodian != models.CustodianHyperSwitch {
		return nil, charge.ErrInstrumentChanged
	}
	if err := charge.ValidateCustodianBinding(resolver.Custodians, method.Custodian, accepted); err != nil {
		return nil, err
	}
	adapter, armed, err := resolver.ResolveCollectionAdapter(ctx, method, psp)
	if err != nil {
		return nil, err
	}
	hs, ok := adapter.(*hyperSwitchCollectionAdapter)
	if !armed || !ok || hs == nil || hs.charger == nil {
		return nil, errors.New("HyperSwitch charge is not armed")
	}
	if !custodians.BindingEqual(hs.binding, accepted) {
		return nil, charge.ErrInstrumentChanged
	}
	return hs.charger, nil
}

// SetHyperSwitchDeployment is runtime initialization, before serving or workers.
// The operator URL cannot come from merchant settings or change on a service.
func (s *MoneyService) SetHyperSwitchDeployment(apiBaseURL string) error {
	if s.hyperSwitchDeployment != "" {
		return errors.New("HyperSwitch deployment is already configured")
	}
	canonical, err := charge.CanonicalHyperSwitchDeployment(apiBaseURL)
	if err != nil {
		return err
	}
	s.hyperSwitchDeployment = canonical
	return nil
}

func (a *hyperSwitchCollectionAdapter) Prepare(ctx context.Context, method gen.BillingPaymentMethod, req ChargeRequest) (PreparedCharge, error) {
	if !custodians.BindingEqual(req.CustodianBinding, a.binding) {
		return nil, fmt.Errorf("%w: accepted HyperSwitch custody profile changed", charge.ErrInstrumentChanged)
	}
	if method.Custodian != models.CustodianHyperSwitch || method.ChargeVia != "pan_proxy" || method.RailCustomerRef == nil || method.RailMethodRef == nil || !paymentmethods.Chargeable(method) {
		return nil, fmt.Errorf("HyperSwitch collection requires an owned, usable permanent card")
	}
	// Read-only contract qualification precedes the durable submission marker.
	// Charge repeats it immediately before sending; loss then stays uncertain.
	if err := a.charger.Client.CheckProxyContract(ctx, a.charger.Destination); err != nil {
		return nil, err
	}
	return prepareUnscheduledCollection(method, req, a.charger)
}

func (b *MerchantCollectionAdapterBuilder) hyperSwitchAdapter(ctx context.Context, svc *merchants.Service, mid billing.MerchantID, scope merchants.PSPScope) (CollectionAdapter, error) {
	if b.Config == nil || b.Config.HyperSwitch == (billing.HyperSwitchConfig{}) || scope.CustodianID == nil {
		return nil, fmt.Errorf("HyperSwitch usage collection is not armed")
	}
	if p := (controls.View{DB: b.DB}).Posture(ctx, mid.UUID()); p.ReadOnly() {
		return nil, fmt.Errorf("HyperSwitch usage collection is not armed: %s", p.Reason)
	}
	custodian, ok, err := svc.CustodianScopeByID(ctx, mid, *scope.CustodianID)
	if err != nil {
		return nil, err
	}
	if !ok || custodian.Kind != models.CustodianHyperSwitch || custodian.Environment != config.EnvironmentClass(scope.Rail, scope.Environment) {
		return nil, fmt.Errorf("HyperSwitch collection custody does not match the accepted account")
	}
	posture, err := b.nmiProxyPosture(ctx, svc, mid, scope)
	if err != nil {
		return nil, err
	}
	client, err := railresolve.HyperSwitchClient(ctx, b.Config, controls.View{DB: b.DB}, mid, custodian)
	if err != nil {
		return nil, err
	}
	binding, err := charge.FreezeCustodianBindingFromScope(b.Custodians, custodian, b.Config.HyperSwitch.APIBaseURL)
	if err != nil {
		return nil, err
	}
	destination, gatewayKey := posture.DirectPostURL, posture.SecurityKey
	return &hyperSwitchCollectionAdapter{binding: binding, charger: &hscharge.Charger{Client: client, Destination: destination, SecurityKey: hyperswitch.Secret(gatewayKey), Posture: posture}}, nil
}
