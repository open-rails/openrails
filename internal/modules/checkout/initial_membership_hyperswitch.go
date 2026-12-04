package checkout

import (
	"context"
	"errors"
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
	hscharge "github.com/open-rails/openrails/internal/modules/payments/hsproxy"
)

func (h *InitialMembershipIntentHandler) hyperSwitchCharger(ctx context.Context, _ gen.BillingProviderIntent, p InitialMembershipPayload, gateway *nmi.NMIClient) (*hscharge.Charger, error) {
	if custodians.BindingEmpty(p.CustodianBinding) {
		return nil, errors.New("initial membership custody is not armed")
	}
	return hyperSwitchProxy(ctx, h.Purchases.Custodians, h.Purchases.Config, h.database(), p.CustodianBinding, p.Instrument, gateway)
}

// hyperSwitchProxy charges a HyperSwitch-held card into gateway. The custody
// read and contract check precede the durable fence: they prove the accepted
// binding and the held card, not a remote lock; Charge rechecks before
// dispatch.
func hyperSwitchProxy(ctx context.Context, reg *custodians.Registry, cfg *billing.Config, d *db.DB, accepted custodians.FrozenBinding, instrument payments.FrozenInstrument, gateway *nmi.NMIClient) (*hscharge.Charger, error) {
	if !hyperSwitchConfigured(cfg) || gateway == nil || gateway.ReadOnly || custodians.BindingEmpty(accepted) || instrument.Validate() != nil || !instrument.Proxied() {
		return nil, errors.New("HyperSwitch custody is not armed")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if p := (controls.View{DB: d}).Posture(ctx, mid.UUID()); p.ReadOnly() {
		return nil, fmt.Errorf("HyperSwitch custody is not armed: %s", p.Reason)
	}
	custodian, held, err := merchants.Of(d).CustodianScopeByID(ctx, mid, instrument.CustodianID)
	if err != nil {
		return nil, err
	}
	if !held {
		return nil, payments.ErrInstrumentChanged
	}
	charger, _, err := armHyperSwitchCharger(ctx, reg, cfg, d, mid, custodian, gateway, &accepted)
	if err != nil {
		return nil, err
	}
	if err := charger.Client.CheckProxyContract(ctx, charger.Destination); err != nil {
		return nil, err
	}
	method, err := charger.Client.GetMethod(ctx, instrument.RailMethodRef, instrument.RailCustomerRef)
	if err != nil {
		return nil, err
	}
	if method.ID != instrument.RailMethodRef {
		return nil, payments.ErrInstrumentChanged
	}
	return charger, nil
}
