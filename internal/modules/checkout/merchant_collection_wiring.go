package checkout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
)

// Invoice collection arms rail credentials per merchant from the
// merchant-secrets store at charge time. A declared account with missing or
// unreadable secrets fails the charge closed; a rail with no account has no
// adapter. Nothing is cached, so a rotated credential applies on the next charge.

// MerchantCollectionAdapterBuilder is the runtime's per-merchant credential
// resolver: store-armed collection adapters, raw NMI clients and the
// reconciliation reads for in-doubt collection operations. It builds one
// merchant's collection adapter at charge time. MerchantsFn is late-bound (Runtime.Merchants is wired after the
// charger is constructed); a nil fn/service = nothing armable.
type MerchantCollectionAdapterBuilder struct {
	CustodianTransports custodians.Transports
	Custodians          *custodians.Registry
	StripeClients       *stripeapi.Factory
	Config              *billing.Config
	DB                  *db.DB
	MerchantsFn         func() *merchants.Service
	// NMIClients is the runtime's single PSP-scoped NMI factory; nil builds
	// one from Config.
	NMIClients *railresolve.NMIFactory
	Log        *slog.Logger
}

func (b *MerchantCollectionAdapterBuilder) custodiansRegistry() *custodians.Registry {
	if b != nil && b.Custodians != nil {
		return b.Custodians
	}
	return custodians.Default()
}

func (b *MerchantCollectionAdapterBuilder) merchants() *merchants.Service {
	if b == nil || b.MerchantsFn == nil {
		return nil
	}
	return b.MerchantsFn()
}

// nmiArmer is the shared store-armed NMI client plane this builder delegates
// scope, secret and client construction to.
func (b *MerchantCollectionAdapterBuilder) nmiArmer() *railresolve.NMIArmer {
	if b == nil {
		return nil
	}
	return &railresolve.NMIArmer{DB: b.DB, MerchantsFn: b.MerchantsFn, Factory: b.nmiFactory(), Log: b.Log}
}

// nmiFactory is the runtime's shared factory.
func (b *MerchantCollectionAdapterBuilder) nmiFactory() *railresolve.NMIFactory {
	return nmiFactoryOrDefault(b.NMIClients, b.DB, b.Log)
}

// nmiProxyPosture is the posture identity of scope's gateway credential
// forwarded by a custodian proxy; its DirectPostURL is the destination.
func (b *MerchantCollectionAdapterBuilder) nmiProxyPosture(ctx context.Context, svc *merchants.Service, mid billing.MerchantID, scope merchants.PSPScope) (*nmi.NMIClient, error) {
	settings, err := b.nmiFactory().Settings(ctx, svc.Secrets(), mid, scope)
	if err != nil {
		return nil, err
	}
	return b.nmiFactory().ProxyPosture(mid, scope, settings)
}

// ResolveCollectionAdapter arms the adapter charging method through psp.
// ok=false with nil err = the merchant declares no account on the rail
// (nothing to charge with — the charge fails closed, there is no fallback
// plane); err = declared but not armable (fail closed).
func (b *MerchantCollectionAdapterBuilder) ResolveCollectionAdapter(ctx context.Context, method gen.BillingPaymentMethod, psp uuid.UUID) (CollectionAdapter, bool, error) {
	svc := b.merchants()
	if svc == nil || b.DB == nil {
		return nil, false, nil
	}
	rail := normalizeRail(method.Rail)
	isStripe := rail == string(models.RailStripe)
	if !isStripe && !rails.IsNMI(models.Rail(rail)) {
		return nil, false, nil // rail has no store-armable collection adapter
	}
	mid := billing.MerchantID(method.MerchantID)
	if err := payments.MayCharge(ctx, b.DB.Gen(ctx), method, psp); errors.Is(err, payments.ErrPSPCannotCharge) {
		return nil, false, fmt.Errorf("%w: %w", payments.ErrInstrumentChanged, err)
	} else if err != nil {
		return nil, false, err
	}
	scope, ok, err := b.resolveScope(ctx, svc, mid, rail, &psp)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil // no declared account → nothing armable for this rail
	}
	var adapter CollectionAdapter
	custodian, ok := b.custodiansRegistry().Lookup(method.Custodian)
	if !ok || !custodian.Reaches(models.Rail(rail)) {
		return nil, false, fmt.Errorf("custodian %s has no qualified invoice collection transport", method.Custodian)
	}
	switch {
	case isStripe:
		adapter, err = b.stripeAdapter(ctx, svc, mid, scope)
	case !custodian.Bound():
		// The card is held by a neutral custodian, so the charge goes through
		// its proxy to the same gateway: the instrument decides this, not the rail.
		proxy, resolveErr := b.ResolveCustodianProxyCharge(ctx, method, psp, nil)
		err = resolveErr
		if err == nil {
			adapter = NewCustodianProxyCollectionAdapter(proxy, custodian.Descriptor())
		}
	default:
		adapter, err = b.nmiAdapter(ctx, svc, mid, scope)
	}
	if err != nil {
		return nil, false, err
	}
	return adapter, true, nil
}

// ResolveCustodianProxyCharge arms a neutral custodian's ProxyCharger targeting
// psp for method. When accepted is non-empty, it verifies the custodian's
// current policy binding equals accepted before returning.
func (b *MerchantCollectionAdapterBuilder) ResolveCustodianProxyCharge(ctx context.Context, method gen.BillingPaymentMethod, psp uuid.UUID, accepted custodians.FrozenBinding) (*proxyChargeBridge, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	reg := b.custodiansRegistry()
	adapter, ok := reg.Lookup(method.Custodian)
	if !ok || adapter.Bound() || mid.UUID() != method.MerchantID {
		return nil, payments.ErrInstrumentChanged
	}
	provider, ok := custodians.As[custodians.ProxyChargerProvider](reg, method.Custodian)
	if !ok {
		return nil, fmt.Errorf("custodian %s has no qualified proxy charge transport", method.Custodian)
	}
	desc := adapter.Descriptor()
	if desc.RequiresBinding && !custodians.BindingEmpty(accepted) {
		if err := payments.ValidateCustodianBinding(reg, method.Custodian, accepted); err != nil {
			return nil, err
		}
	}
	if !desc.RequiresBinding {
		if err := payments.ValidateEngineInstrumentWith(reg, method.Rail, payments.FreezeInstrument(method, psp), nil); err != nil {
			return nil, err
		}
	}
	svc := b.merchants()
	if svc == nil || b.Config == nil {
		return nil, fmt.Errorf("custodian %s collection is unavailable", method.Custodian)
	}
	if p := (controls.View{DB: b.DB}).Posture(ctx, mid.UUID()); p.ReadOnly() {
		return nil, fmt.Errorf("custodian %s collection is unavailable: %s", method.Custodian, p.Reason)
	}
	scope, ok, err := b.resolveScope(ctx, svc, mid, method.Rail, &psp)
	if err != nil {
		return nil, err
	}
	if !ok || (!desc.RequiresBinding && (!scope.Declared || scope.Archived)) {
		return nil, fmt.Errorf("custodian %s collection account is unavailable", method.Custodian)
	}
	var creds custodians.Credentials
	verifyStored := false
	if desc.RequiresBinding {
		custodianScope, found, err := svc.CustodianScopeByID(ctx, mid, method.CustodianID)
		if err != nil {
			return nil, err
		}
		if !found || custodianScope.Kind != method.Custodian || custodianScope.Environment != config.EnvironmentClass(scope.Rail, scope.Environment) {
			return nil, fmt.Errorf("custodian %s custody does not match the accepted account", method.Custodian)
		}
		creds, err = credentialsFromScope(ctx, b.DB, b.CustodianTransports, b.Config, mid, custodianScope)
		if err != nil {
			return nil, err
		}
	} else {
		custody, err := svc.CustodianConfig(ctx, mid, method.CustodianID)
		if err != nil {
			return nil, err
		}
		if custody.Custodian != method.Custodian {
			return nil, payments.ErrInstrumentChanged
		}
		creds, err = credentialsFromResolvedCustodian(ctx, b.DB, b.CustodianTransports, mid, custody)
		if err != nil {
			if errors.Is(err, errLiveCustodyTestWire) {
				return nil, payments.ErrInstrumentChanged
			}
			return nil, err
		}
		verifyStored = true
	}
	posture, err := b.nmiProxyPosture(ctx, svc, mid, scope)
	if err != nil {
		return nil, err
	}
	charger, err := provider.NewProxyCharger(ctx, custodians.ProxyChargerOptions{
		Credentials: creds,
		Target: custodians.GatewayTarget{
			Rail:        models.Rail(method.Rail),
			Destination: posture.DirectPostURL,
			Secret:      posture.SecurityKey,
			Gateway:     posture,
		},
		Source: custodians.ProxyChargeSource{
			CustomerRef:    models.DerefStr(method.RailCustomerRef),
			MethodRef:      models.DerefStr(method.RailMethodRef),
			ChargeVia:      method.ChargeVia,
			NetworkTokenID: models.DerefStr(method.NetworkTokenID),
		},
		AcceptedBinding: accepted,
		VerifyStored:    verifyStored,
	})
	if err != nil {
		if errors.Is(err, custodians.ErrInvalidBinding) || errors.Is(err, custodians.ErrTestWireLiveRefused) {
			return nil, payments.ErrInstrumentChanged
		}
		if errors.Is(err, custodians.ErrTokenOwnershipMismatch) {
			return nil, errors.New("platform card is outside the merchant's vault container")
		}
		return nil, err
	}
	return &proxyChargeBridge{charger: charger}, nil
}

// VerifyCustodianRecurring runs a zero-dollar recurring verification on a
// neutral custodian-held card through its proxy into psp.
func (b *MerchantCollectionAdapterBuilder) VerifyCustodianRecurring(ctx context.Context, method gen.BillingPaymentMethod, psp uuid.UUID, orderRef string) (string, error) {
	proxy, err := b.ResolveCustodianProxyCharge(ctx, method, psp, nil)
	if err != nil {
		return "", err
	}
	return proxy.VerifyRecurring(ctx, orderRef)
}

// resolveScope picks the account the charge settles through: the stamped
// provenance account when present (archived stays addressable for existing
// obligations), else the pull scope.
func (b *MerchantCollectionAdapterBuilder) resolveScope(ctx context.Context, _ *merchants.Service, mid billing.MerchantID, rail string, stamped *uuid.UUID) (merchants.PSPScope, bool, error) {
	return b.nmiArmer().ResolveScope(ctx, mid, rail, stamped)
}

// ResolveNMIClient arms the store-scoped NMI client for one write: the
// stamped provenance account when present, else the NMI pull scope.
func (b *MerchantCollectionAdapterBuilder) ResolveNMIClient(ctx context.Context, merchantID uuid.UUID, stampedAccountID *uuid.UUID) (*nmi.NMIClient, bool, error) {
	if b == nil {
		return nil, false, nil
	}
	return b.nmiArmer().ResolveNMIClient(ctx, merchantID, stampedAccountID)
}

// ConfirmCollectionNotExecuted closes only a provider-provable nonexecution:
// absence from a search alone never releases a potentially charged operation.
// NMI search absence is not authoritative. Stripe objects can be cleaned up
// under the same operation key, then read back in an unchargeable state.
func (b *MerchantCollectionAdapterBuilder) ConfirmCollectionNotExecuted(ctx context.Context, in gen.BillingProviderIntent) error {
	p, err := intents.DecodeInvoiceCollectionPayload(in)
	if err != nil {
		return err
	}
	if p.Rail == "stripe" {
		service, err := b.stripeServiceFor(ctx, in)
		if err != nil {
			return err
		}
		return service.CleanupCollection(ctx, p.ProviderCustomerRef, in.ID.String())
	}
	receipt, found, err := b.ReadCollectionReceipt(ctx, in, "")
	if errors.Is(err, nmi.ErrReceiptMismatch) {
		return fmt.Errorf("provider evidence contradicts the operation: %w", err)
	}
	if err != nil {
		return err
	}
	if found {
		return fmt.Errorf("provider shows successful sale %s; nonexecution is contradicted", receipt.TransactionID())
	}
	return errors.New("NMI search absence cannot prove nonexecution after possible submission")
}

func (b *MerchantCollectionAdapterBuilder) stripeServiceFor(ctx context.Context, in gen.BillingProviderIntent) (*subscriptions.StripeService, error) {
	if _, err := intents.DecodeInvoiceCollectionPayload(in); err != nil {
		return nil, err
	}
	svc := b.merchants()
	if svc == nil || b.DB == nil {
		return nil, errors.New("Stripe collection plane is not armed")
	}
	mid := billing.MerchantID(in.MerchantID)
	scope, ok, err := b.resolveScope(ctx, svc, mid, "stripe", in.PspID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("accepted Stripe account cannot be armed")
	}
	return b.stripeService(ctx, svc, mid, scope)
}

func (b *MerchantCollectionAdapterBuilder) stripeAdapter(ctx context.Context, svc *merchants.Service, mid billing.MerchantID, scope merchants.PSPScope) (CollectionAdapter, error) {
	service, err := b.stripeService(ctx, svc, mid, scope)
	if err != nil {
		return nil, err
	}
	return NewStripeCollectionAdapter(b.DB, service), nil
}

func (b *MerchantCollectionAdapterBuilder) stripeService(ctx context.Context, svc *merchants.Service, mid billing.MerchantID, scope merchants.PSPScope) (*subscriptions.StripeService, error) {
	secretKey, err := b.requireSecret(ctx, svc, mid, scope, "secret_key")
	if err != nil {
		return nil, err
	}
	service := subscriptions.NewAccountStripeService(mid.UUID(), scope.ID, scope.AccountID, secretKey)
	service.StripeClients = b.StripeClients
	return service, nil
}

func (b *MerchantCollectionAdapterBuilder) nmiAdapter(ctx context.Context, svc *merchants.Service, mid billing.MerchantID, scope merchants.PSPScope) (CollectionAdapter, error) {
	client, err := b.nmiClient(ctx, svc, mid, scope)
	if err != nil {
		return nil, err
	}
	return NewNMICollectionAdapter(client), nil
}

// nmiClient builds the store-armed NMI client for scope.
func (b *MerchantCollectionAdapterBuilder) nmiClient(ctx context.Context, _ *merchants.Service, mid billing.MerchantID, scope merchants.PSPScope) (*nmi.NMIClient, error) {
	return b.nmiArmer().NMIClient(ctx, mid, scope)
}

func (b *MerchantCollectionAdapterBuilder) requireSecret(ctx context.Context, _ *merchants.Service, mid billing.MerchantID, scope merchants.PSPScope, key string) (string, error) {
	return b.nmiArmer().RequireSecret(ctx, mid, scope, key)
}

// ReadCollectionReceipt resolves the immutable accepted account before reading
// provider facts. A boolean reconciliation result cannot settle a collection.
func (b *MerchantCollectionAdapterBuilder) ReadCollectionReceipt(ctx context.Context, in gen.BillingProviderIntent, reference string) (intents.CollectedReceipt, bool, error) {
	p, err := intents.DecodeInvoiceCollectionPayload(in)
	if err != nil {
		return intents.CollectedReceipt{}, false, err
	}
	if p.Rail != "stripe" {
		return intents.ReadNMICollectionReceipt(ctx, in, b, reference)
	}
	service, err := b.stripeServiceFor(ctx, in)
	if err != nil {
		return intents.CollectedReceipt{}, false, err
	}
	return intents.ReadStripeCollectionReceipt(ctx, in, service, reference)
}
