package checkout

import (
	"context"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments"
)

// CustodianProxyCollectionAdapter collects invoices from custodian-held
// instruments: an unscheduled CoF charge detokenized through the custodian's
// proxy into the PSP's gateway. It enforces any custodian binding and
// pre-fence contract checks declared by the custodian adapter.
type CustodianProxyCollectionAdapter struct {
	Charger *proxyChargeBridge
	Desc    custodians.Descriptor
}

func NewCustodianProxyCollectionAdapter(charger *proxyChargeBridge, desc custodians.Descriptor) *CustodianProxyCollectionAdapter {
	return &CustodianProxyCollectionAdapter{Charger: charger, Desc: desc}
}

func (a *CustodianProxyCollectionAdapter) Prepare(ctx context.Context, method gen.BillingPaymentMethod, req ChargeRequest) (PreparedCharge, error) {
	if a == nil || a.Charger == nil {
		return nil, fmt.Errorf("custodian-proxy collection adapter not initialized")
	}
	if a.Desc.RequiresBinding && !custodians.BindingEqual(req.CustodianBinding, a.Charger.Binding()) {
		return nil, fmt.Errorf("%w: accepted custodian policy binding changed", payments.ErrInstrumentChanged)
	}
	if method.Custodian != a.Desc.Kind {
		return nil, fmt.Errorf("custodian-held instrument does not match armed custodian")
	}
	if strings.TrimSpace(models.DerefStr(method.RailMethodRef)) == "" {
		return nil, fmt.Errorf("custodian-held payment method missing its custodian token reference")
	}
	if a.Desc.RequiresCustomerRef && (method.RailCustomerRef == nil || method.ChargeVia != chargeViaPANProxy) {
		return nil, fmt.Errorf("custodian collection requires an owned, usable permanent card")
	}
	if !payments.Chargeable(method) {
		return nil, fmt.Errorf("custodian-held instrument cannot be charged")
	}
	// Read-only contract qualification precedes the durable submission marker.
	if err := a.Charger.CheckContract(ctx); err != nil {
		return nil, err
	}
	charger := a.Charger.WithSource(custodians.ProxyChargeSource{
		CustomerRef:    strings.TrimSpace(models.DerefStr(method.RailCustomerRef)),
		MethodRef:      strings.TrimSpace(models.DerefStr(method.RailMethodRef)),
		ChargeVia:      method.ChargeVia,
		NetworkTokenID: strings.TrimSpace(models.DerefStr(method.NetworkTokenID)),
	})
	return prepareUnscheduledCollection(method, req, charger)
}
