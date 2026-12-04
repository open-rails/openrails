package checkout

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/rails"
)

const chargeViaPANProxy = "pan_proxy"

var errLiveCustodyTestWire = errors.New("live custody cannot use a test wire")

// custodianTransportFor looks up the optional test transport for a custodian kind.
func custodianTransportFor(transports custodians.Transports, kind string) http.RoundTripper {
	return transports.TransportFor(kind)
}

// resolveCustodianTransport resolves the optional transport for custody and
// enforces the live-vs-test-wire guard: a test wire may never carry live custody.
func resolveCustodianTransport(transports custodians.Transports, custody *config.ResolvedCustodian) (http.RoundTripper, error) {
	if custody == nil {
		return nil, nil
	}
	transport := custodianTransportFor(transports, custody.Custodian)
	if transport != nil && custody.Environment != config.ClassTest {
		return nil, errLiveCustodyTestWire
	}
	return transport, nil
}

func custodiansRegistryOrDefault(reg *custodians.Registry) *custodians.Registry {
	if reg != nil {
		return reg
	}
	return custodians.Default()
}

func credentialsFromResolvedCustodian(ctx context.Context, d *db.DB, transports custodians.Transports, mid billing.MerchantID, custody *config.ResolvedCustodian) (custodians.Credentials, error) {
	transport, err := resolveCustodianTransport(transports, custody)
	if err != nil {
		return custodians.Credentials{}, err
	}
	readOnly := (controls.View{DB: d}).Posture(ctx, mid.UUID()).ReadOnly()
	return custodians.Credentials{
		Kind:                    custody.Custodian,
		Environment:             custody.Environment,
		AccountID:               custody.AccountID,
		Secrets:                 map[string]string{custodians.SecretAPIKey: custody.APIKey},
		DeploymentURL:           custody.APIBaseURL,
		Container:               custody.Container,
		CollectionApplicationID: custody.CollectionApplicationID,
		Transport:               transport,
		ReadOnly:                readOnly,
	}, nil
}

func credentialsFromScope(ctx context.Context, d *db.DB, transports custodians.Transports, _ *billing.Config, mid billing.MerchantID, scope merchants.CustodianScope) (custodians.Credentials, error) {
	transport := custodianTransportFor(transports, scope.Kind)
	if transport != nil && scope.Environment != config.ClassTest {
		return custodians.Credentials{}, errLiveCustodyTestWire
	}
	readOnly := (controls.View{DB: d}).Posture(ctx, mid.UUID()).ReadOnly()
	return custodians.Credentials{
		Kind:        scope.Kind,
		Environment: scope.Environment,
		AccountID:   scope.AccountID,
		Settings:    scope.Settings,
		Secrets:     map[string]string{custodians.SecretAPIKey: scope.Secret(custodians.SecretAPIKey)},
		Transport:   transport,
		ReadOnly:    readOnly,
	}, nil
}

// proxyChargeBridge adapts a Layer-0 custodians.ProxyCharger to checkout's
// charge.Charger and rails.RecurringCharger seams.
type proxyChargeBridge struct {
	charger custodians.ProxyCharger
}

var (
	_ charge.Charger         = (*proxyChargeBridge)(nil)
	_ rails.RecurringCharger = (*proxyChargeBridge)(nil)
)

func (b *proxyChargeBridge) Binding() custodians.FrozenBinding {
	if b == nil || b.charger == nil {
		return nil
	}
	return b.charger.Binding()
}

func (b *proxyChargeBridge) WithSource(src custodians.ProxyChargeSource) *proxyChargeBridge {
	if b == nil || b.charger == nil {
		return b
	}
	return &proxyChargeBridge{charger: b.charger.WithSource(src)}
}

func (b *proxyChargeBridge) CheckContract(ctx context.Context) error {
	if b == nil || b.charger == nil {
		return errors.New("custodian proxy charger is not armed")
	}
	return b.charger.CheckContract(ctx)
}

func (b *proxyChargeBridge) Charge(ctx context.Context, req charge.Request) (charge.Result, error) {
	res, err := b.charger.Charge(ctx, toProxyChargeRequest(req))
	out, _ := fromProxyChargeResult(res)
	return out, err
}

func (b *proxyChargeBridge) ChargeInitialRecurring(ctx context.Context, req charge.Request) (charge.Result, *rails.RecurringRefusal, error) {
	res, err := b.charger.ChargeInitialRecurring(ctx, toProxyChargeRequest(req))
	out, refusal := fromProxyChargeResult(res)
	return out, refusal, err
}

func (b *proxyChargeBridge) ChargeRecurringMIT(ctx context.Context, req charge.Request) (charge.Result, *rails.RecurringRefusal, error) {
	res, err := b.charger.ChargeRecurringMIT(ctx, toProxyChargeRequest(req))
	out, refusal := fromProxyChargeResult(res)
	return out, refusal, err
}

func (b *proxyChargeBridge) Sale(ctx context.Context, req charge.Request) (charge.Result, *rails.CardRefusal, error) {
	res, err := b.charger.Sale(ctx, toProxyChargeRequest(req))
	out, refusal := fromProxyChargeResult(res)
	return out, refusal, err
}

func (b *proxyChargeBridge) VerifyRecurring(ctx context.Context, orderRef string) (string, error) {
	return b.charger.VerifyRecurring(ctx, orderRef)
}

func toProxyChargeRequest(req charge.Request) custodians.ProxyChargeRequest {
	var mandate *custodians.ProxyChargeMandate
	if req.Context.Cites != nil {
		mandate = &custodians.ProxyChargeMandate{
			ID:                   req.Context.Cites.ID,
			Kind:                 string(req.Context.Cites.Kind),
			InitialTransactionID: req.Context.Cites.InitialTransactionID,
			NetworkTransactionID: req.Context.Cites.NetworkTransactionID,
			TransactionLinkID:    req.Context.Cites.TransactionLinkID,
		}
	}
	return custodians.ProxyChargeRequest{
		PaymentMethodID:  req.Instrument.PaymentMethodID,
		Rail:             req.Instrument.Rail,
		CustomerRef:      req.Instrument.CustomerRef,
		MethodRef:        req.Instrument.MethodRef,
		AmountMinor:      int64(req.AmountMinor),
		Currency:         req.Currency,
		Description:      req.Description,
		OrderRef:         req.OrderRef,
		Initiator:        string(req.Context.Initiator),
		Agreement:        string(req.Context.Agreement),
		Mandate:          mandate,
		CustodianBinding: req.CustodianBinding,
	}
}

func fromProxyChargeResult(res custodians.ProxyChargeResult) (charge.Result, *rails.CardRefusal) {
	var refusal *rails.CardRefusal
	if res.Refusal != nil {
		errors.As(res.Refusal, &refusal)
	}
	return charge.Result{
		TransactionID:  res.TransactionID,
		TokenType:      res.TokenType,
		CapturedRef:    res.CapturedRef,
		Declined:       res.Declined,
		FailureCode:    res.FailureCode,
		FailureMessage: res.FailureMessage,
	}, refusal
}

// armCustodianProxyFromInstrument resolves the custodian's ProxyChargerProvider,
// verifies its custody binding and (when requested) proxy contract and stored
// card ownership before the durable submission fence.
func armCustodianProxyFromInstrument(
	ctx context.Context,
	reg *custodians.Registry,
	cfg *billing.Config,
	d *db.DB,
	transports custodians.Transports,
	accepted custodians.FrozenBinding,
	instrument payments.FrozenInstrument,
	proxyTarget rails.ProxyGatewayTarget,
	checkContract, verifyStored bool,
) (*proxyChargeBridge, error) {
	r := custodiansRegistryOrDefault(reg)
	provider, ok := custodians.As[custodians.ProxyChargerProvider](r, instrument.Custodian)
	if !ok {
		return nil, fmt.Errorf("custodian %s proxy charger is not armed", instrument.Custodian)
	}
	adapter, _ := r.Lookup(instrument.Custodian)
	desc := adapter.Descriptor()
	if proxyTarget.Gateway == nil || instrument.ValidateWith(r) != nil || !instrument.Proxied() {
		return nil, fmt.Errorf("custodian %s custody is not armed", instrument.Custodian)
	}
	if desc.RequiresBinding && custodians.BindingEmpty(accepted) {
		return nil, fmt.Errorf("custodian %s custody is not armed", instrument.Custodian)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if p := (controls.View{DB: d}).Posture(ctx, mid.UUID()); p.ReadOnly() {
		return nil, fmt.Errorf("custodian %s custody is not armed: %s", instrument.Custodian, p.Reason)
	}
	svc := merchants.Of(d)
	if svc == nil {
		return nil, fmt.Errorf("custodian %s custody is not armed", instrument.Custodian)
	}
	var creds custodians.Credentials
	if desc.RequiresBinding {
		scope, held, err := svc.CustodianScopeByID(ctx, mid, instrument.CustodianID)
		if err != nil {
			return nil, err
		}
		if !held {
			return nil, payments.ErrInstrumentChanged
		}
		creds, err = credentialsFromScope(ctx, d, transports, cfg, mid, scope)
		if err != nil {
			return nil, err
		}
	} else {
		custody, err := svc.CustodianConfig(ctx, mid, instrument.CustodianID)
		if err != nil {
			return nil, err
		}
		if custody.Custodian != instrument.Custodian {
			return nil, payments.ErrInstrumentChanged
		}
		creds, err = credentialsFromResolvedCustodian(ctx, d, transports, mid, custody)
		if err != nil {
			if errors.Is(err, errLiveCustodyTestWire) {
				return nil, payments.ErrInstrumentChanged
			}
			return nil, err
		}
	}
	charger, err := provider.NewProxyCharger(ctx, custodians.ProxyChargerOptions{
		Credentials: creds,
		Target: custodians.GatewayTarget{
			Rail:        proxyTarget.Rail,
			Destination: proxyTarget.Destination,
			Secret:      proxyTarget.Secret,
			Gateway:     proxyTarget.Gateway,
		},
		Source: custodians.ProxyChargeSource{
			CustomerRef: instrument.RailCustomerRef,
			MethodRef:   instrument.RailMethodRef,
		},
		AcceptedBinding: accepted,
		CheckContract:   checkContract,
		VerifyStored:    verifyStored,
	})
	if err != nil {
		if errors.Is(err, custodians.ErrInvalidBinding) || errors.Is(err, custodians.ErrTokenOwnershipMismatch) || errors.Is(err, custodians.ErrTestWireLiveRefused) {
			return nil, payments.ErrInstrumentChanged
		}
		return nil, err
	}
	return &proxyChargeBridge{charger: charger}, nil
}
