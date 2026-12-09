package checkout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
)

// Invoice collection arms rail credentials per merchant from the
// merchant-secrets store at charge time. A declared account with missing or
// unreadable secrets fails the charge closed; a rail with no account has no
// adapter. Nothing is cached, so a rotated credential applies on the next charge.

// MerchantCollectionAdapterBuilder is the runtime's per-merchant collection
// coordinator: store-armed collection adapters, custodian proxy chargers, and
// reconciliation reads dispatched through the rail capability registry.
// MerchantsFn is late-bound (Runtime.Merchants is wired after the charger is
// constructed); a nil fn/service = nothing armable.
type MerchantCollectionAdapterBuilder struct {
	CustodianTransports custodians.Transports
	Custodians          *custodians.Registry
	Rails               *rails.Registry
	Config              *billing.Config
	ConfigFn            func() *billing.Config
	DB                  *db.DB
	MerchantsFn         func() *merchants.Service
	Log                 *slog.Logger
}

func (b *MerchantCollectionAdapterBuilder) effectiveConfig() *billing.Config {
	if b == nil {
		return nil
	}
	if b.ConfigFn != nil {
		if cfg := b.ConfigFn(); cfg != nil {
			return cfg
		}
	}
	return b.Config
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

func (b *MerchantCollectionAdapterBuilder) scopeResolver() *railresolve.ScopeResolver {
	if b == nil {
		return nil
	}
	return &railresolve.ScopeResolver{DB: b.DB, MerchantsFn: b.MerchantsFn}
}

func pspTargetFromScope(mid billing.MerchantID, scope merchants.PSPScope) rails.PSPTarget {
	return rails.PSPTarget{
		MerchantID:  mid,
		ID:          scope.ID,
		Key:         scope.Key,
		Rail:        models.Rail(scope.Rail),
		Environment: scope.Environment,
		AccountID:   scope.AccountID,
		Declared:    scope.Declared,
		Settings:    scope.Settings,
	}
}

// railCollectionAdapter bridges a Layer-0 rails.CollectionAdapterProvider to
// checkout's CollectionAdapter seam.
type railCollectionAdapter struct {
	provider rails.CollectionAdapterProvider
	target   rails.PSPTarget
}

func (a *railCollectionAdapter) Prepare(ctx context.Context, method gen.BillingPaymentMethod, req ChargeRequest) (PreparedCharge, error) {
	prepared, err := a.provider.PrepareCollection(ctx, a.target, rails.CollectionChargeRequest{
		MerchantID:          req.MerchantID,
		CustomerID:          req.Customer.UUID(),
		InvoiceID:           req.InvoiceID,
		PaymentMethodID:     req.PaymentMethodID,
		RailCustomerRef:     models.DerefStr(method.RailCustomerRef),
		RailMethodRef:       models.DerefStr(method.RailMethodRef),
		ProviderCustomerRef: req.ProviderCustomerRef,
		AmountCents:         req.AmountCents,
		Currency:            req.Currency,
		IdempotencyKey:      req.IdempotencyKey,
		Description:         req.Description,
		Mandate:             req.Instrument.Mandate,
		Initiator:           req.Initiator,
	})
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (ChargeResult, error) {
		res, err := prepared(ctx)
		if err != nil {
			return ChargeResult{}, err
		}
		return ChargeResult{
			Rail:              res.Rail,
			TransactionID:     res.TransactionID,
			ExternalInvoiceID: res.ExternalInvoiceID,
			Declined:          res.Declined,
			FailureCode:       res.FailureCode,
			FailureMessage:    res.FailureMessage,
			Advice:            res.Advice,
			NetworkAdvice:     res.NetworkAdvice,
			IssuerCode:        res.IssuerCode,
		}, nil
	}, nil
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
	mid := billing.MerchantID(method.MerchantID)
	if err := payments.MayCharge(ctx, b.DB.Gen(ctx), method, psp); errors.Is(err, payments.ErrPSPCannotCharge) {
		return nil, false, fmt.Errorf("%w: %w", payments.ErrInstrumentChanged, err)
	} else if err != nil {
		return nil, false, err
	}
	// Resolve the charging PSP's own rail: a neutral-vault card may be charged
	// through any PSP on a rail its vault reaches, even a different rail than
	// the one that originally saved it.
	rail := normalizeRail(method.Rail)
	if pspScope, found, err := svc.PSPScopeByID(ctx, mid, psp); err == nil && found && pspScope.Rail != "" {
		rail = normalizeRail(pspScope.Rail)
	}
	provider, hasProvider := rails.As[rails.CollectionAdapterProvider](b.Rails, models.Rail(rail))
	if !hasProvider {
		return nil, false, nil // rail has no store-armable collection adapter
	}
	scope, ok, err := b.resolveScope(ctx, svc, mid, rail, &psp)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil // no declared account → nothing armable for this rail
	}
	custodian, ok := b.custodiansRegistry().Lookup(method.Custodian)
	if !ok || !custodian.Reaches(models.Rail(rail)) {
		return nil, false, fmt.Errorf("custodian %s has no qualified invoice collection transport", method.Custodian)
	}
	if !custodian.Bound() {
		// The card is held by a neutral custodian, so the charge goes through
		// its proxy to the same gateway: the instrument decides this, not the rail.
		proxy, err := b.ResolveCustodianProxyCharge(ctx, method, psp, nil)
		if err != nil {
			return nil, false, err
		}
		return NewCustodianProxyCollectionAdapter(proxy, custodian.Descriptor()), true, nil
	}
	return &railCollectionAdapter{provider: provider, target: pspTargetFromScope(mid, scope)}, true, nil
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
	transportProvider, isDetokenizing := custodians.As[custodians.DetokenizingTransportProvider](reg, method.Custodian)
	proxyProvider, isConnectorProxy := custodians.As[custodians.ProxyChargerProvider](reg, method.Custodian)
	if !isDetokenizing && !isConnectorProxy {
		return nil, fmt.Errorf("custodian %s has no qualified proxy charge transport", method.Custodian)
	}
	desc := adapter.Descriptor()
	if desc.RequiresBinding && !custodians.BindingEmpty(accepted) {
		if err := payments.ValidateCustodianBinding(reg, method.Custodian, accepted); err != nil {
			return nil, err
		}
	}
	svc := b.merchants()
	cfg := b.effectiveConfig()
	if svc == nil || cfg == nil {
		return nil, fmt.Errorf("custodian %s collection is unavailable", method.Custodian)
	}
	if p := (controls.View{DB: b.DB}).Posture(ctx, mid.UUID()); p.ReadOnly() {
		return nil, fmt.Errorf("custodian %s collection is unavailable: %s", method.Custodian, p.Reason)
	}
	targetRail := method.Rail
	if pspScope, found, err := svc.PSPScopeByID(ctx, mid, psp); err == nil && found && pspScope.Rail != "" {
		targetRail = pspScope.Rail
	}
	if !desc.RequiresBinding {
		if err := payments.ValidateEngineInstrumentWith(reg, targetRail, payments.FreezeInstrument(method, psp), nil); err != nil {
			return nil, err
		}
	}
	scope, ok, err := b.resolveScope(ctx, svc, mid, targetRail, &psp)
	if err != nil {
		return nil, err
	}
	if !ok || (!desc.RequiresBinding && (!scope.Declared || scope.Archived)) {
		return nil, fmt.Errorf("custodian %s collection account is unavailable", method.Custodian)
	}
	var creds custodians.Credentials
	verifyStored := false
	if desc.RequiresBinding {
		custodianScope, found, err := svc.CustodianScopeByID(ctx, mid, method.CardVaultID)
		if err != nil {
			return nil, err
		}
		if !found || custodianScope.Kind != method.Custodian || custodianScope.Environment != config.EnvironmentClass(scope.Rail, scope.Environment) {
			return nil, fmt.Errorf("custodian %s custody does not match the accepted account", method.Custodian)
		}
		creds, err = credentialsFromScope(ctx, b.DB, b.CustodianTransports, cfg, mid, custodianScope)
		if err != nil {
			return nil, err
		}
	} else {
		custody, err := svc.CustodianConfig(ctx, mid, method.CardVaultID)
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
	target := pspTargetFromScope(mid, scope)
	src := custodians.ProxyChargeSource{
		CustomerRef:    models.DerefStr(method.RailCustomerRef),
		MethodRef:      models.DerefStr(method.RailMethodRef),
		ChargeVia:      method.ChargeVia,
		NetworkTokenID: models.DerefStr(method.NetworkTokenID),
	}
	if isDetokenizing {
		rawCharger, hasRaw := rails.As[rails.RawCardCharger](b.Rails, models.Rail(scope.Rail))
		if !hasRaw {
			return nil, fmt.Errorf("rail %s does not support raw-card charging", scope.Rail)
		}
		transport, err := transportProvider.NewDetokenizingTransport(ctx, custodians.DetokenizingTransportOptions{
			Credentials:  creds,
			Source:       src,
			VerifyStored: verifyStored,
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
		return &proxyChargeBridge{
			rawCharger: rawCharger,
			target:     target,
			transport:  transport,
			source:     src,
		}, nil
	}
	var gatewayTarget custodians.GatewayTarget
	if checkoutRail, ok := rails.As[rails.CardCheckoutAdapter](b.Rails, models.Rail(scope.Rail)); ok {
		proxyTarget, err := checkoutRail.ProxyTarget(ctx, target)
		if err != nil {
			return nil, err
		}
		gatewayTarget = custodians.GatewayTarget{
			Rail:        proxyTarget.Rail,
			Destination: proxyTarget.Destination,
			Secret:      proxyTarget.Secret,
			Gateway:     proxyTarget.Gateway,
		}
	} else {
		gatewayTarget = custodians.GatewayTarget{Rail: models.Rail(scope.Rail)}
	}
	charger, err := proxyProvider.NewProxyCharger(ctx, custodians.ProxyChargerOptions{
		Credentials:     creds,
		Target:          gatewayTarget,
		Source:          src,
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

// VerifyCustodian runs a zero-dollar stored-credential verification on a
// neutral custodian-held card through its proxy into psp.
func (b *MerchantCollectionAdapterBuilder) VerifyCustodian(ctx context.Context, method gen.BillingPaymentMethod, psp uuid.UUID, orderRef string, recurring bool) (string, error) {
	proxy, err := b.ResolveCustodianProxyCharge(ctx, method, psp, nil)
	if err != nil {
		return "", err
	}
	return proxy.Verify(ctx, orderRef, recurring)
}

// VerifyCustodianRecurring runs a zero-dollar recurring verification on a
// neutral custodian-held card through its proxy into psp.
func (b *MerchantCollectionAdapterBuilder) VerifyCustodianRecurring(ctx context.Context, method gen.BillingPaymentMethod, psp uuid.UUID, orderRef string) (string, error) {
	return b.VerifyCustodian(ctx, method, psp, orderRef, true)
}

// resolveScope picks the account the charge settles through: the stamped
// provenance account when present (archived stays addressable for existing
// obligations), else the pull scope.
func (b *MerchantCollectionAdapterBuilder) resolveScope(ctx context.Context, _ *merchants.Service, mid billing.MerchantID, rail string, stamped *uuid.UUID) (merchants.PSPScope, bool, error) {
	return b.scopeResolver().ResolveScope(ctx, mid, rail, stamped)
}

// ConfirmCollectionNotExecuted closes only a provider-provable nonexecution:
// absence from a search alone never releases a potentially charged operation.
// NMI search absence is not authoritative. Stripe objects can be cleaned up
// under the same operation key, then read back in an unchargeable state.
func (b *MerchantCollectionAdapterBuilder) ConfirmCollectionNotExecuted(ctx context.Context, in gen.BillingAction) error {
	p, err := intents.DecodeInvoiceCollectionPayload(in)
	if err != nil {
		return err
	}
	if in.PspID == nil || *in.PspID == uuid.Nil {
		return errors.New("operation has no accepted provider account")
	}
	provider, ok := rails.As[rails.CollectionAdapterProvider](b.Rails, models.Rail(p.Rail))
	if !ok {
		return fmt.Errorf("collection adapter for rail %s is unavailable", p.Rail)
	}
	target := rails.PSPTarget{
		MerchantID: billing.MerchantID(in.MerchantID),
		ID:         *in.PspID,
		Rail:       models.Rail(p.Rail),
	}
	if p.Rail == string(models.RailStripe) {
		if isStripeEngineCollection(in) {
			engine, ok := rails.As[rails.CardEngineAdapter](b.Rails, models.RailStripe)
			if !ok {
				return errors.New("Stripe engine adapter is unavailable")
			}
			params, err := intents.StripeEngineParams(in)
			if err != nil {
				return err
			}
			result, found, err := engine.ReadEnginePayment(ctx, target, params, "")
			if err != nil {
				return err
			}
			if found {
				return fmt.Errorf("Stripe holds PaymentIntent %s for this collection; resolve with its receipt or wait for verification", result.PaymentIntentID)
			}
			return nil
		}
		return provider.ConfirmCollectionNotExecuted(ctx, target, p.ProviderCustomerRef, in.ID.String(), rails.CollectionReceiptQuery{})
	}
	receipt, found, err := b.ReadCollectionReceipt(ctx, in, "")
	if errors.Is(err, rails.ErrReceiptMismatch) {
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

// ReadCollectionReceipt resolves the immutable accepted account before reading
// provider facts. A boolean reconciliation result cannot settle a collection.
func (b *MerchantCollectionAdapterBuilder) ReadCollectionReceipt(ctx context.Context, in gen.BillingAction, reference string) (intents.CollectedReceipt, bool, error) {
	p, err := intents.DecodeInvoiceCollectionPayload(in)
	if err != nil {
		return intents.CollectedReceipt{}, false, err
	}
	if p.Rail != string(models.RailStripe) {
		return intents.ReadNMICollectionReceipt(ctx, in, b.Rails, reference)
	}
	if strings.HasPrefix(strings.TrimSpace(reference), "in_") {
		return intents.ReadStripeCollectionReceipt(ctx, in, b.Rails, reference)
	}
	return intents.ReadStripeEngineReceipt(ctx, in, b.Rails, reference)
}
