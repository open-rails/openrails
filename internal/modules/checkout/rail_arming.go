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
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/intents"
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

// proxyChargeBridge adapts either a composed (rails.RawCardCharger +
// custodians.DetokenizingTransport) pair or a connector-based
// custodians.ProxyCharger to checkout's charge.Charger and
// rails.RecurringCharger seams.
type proxyChargeBridge struct {
	charger    custodians.ProxyCharger
	rawCharger rails.RawCardCharger
	target     rails.PSPTarget
	transport  custodians.DetokenizingTransport
	source     custodians.ProxyChargeSource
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
	if b == nil {
		return b
	}
	if b.rawCharger != nil {
		cp := *b
		cp.source = src
		return &cp
	}
	if b.charger == nil {
		return b
	}
	return &proxyChargeBridge{charger: b.charger.WithSource(src)}
}

func (b *proxyChargeBridge) CheckContract(ctx context.Context) error {
	if b == nil {
		return errors.New("custodian proxy charger is not armed")
	}
	if b.rawCharger != nil {
		if b.transport == nil {
			return errors.New("custodian detokenizing transport is not armed")
		}
		return nil
	}
	if b.charger == nil {
		return errors.New("custodian proxy charger is not armed")
	}
	return b.charger.CheckContract(ctx)
}

func (b *proxyChargeBridge) Charge(ctx context.Context, req charge.Request) (charge.Result, error) {
	if b.rawCharger != nil {
		res, err := b.rawCharger.ChargeRawCard(ctx, rails.RawCardChargeRequest{
			Target:    b.target,
			Transport: b.transport,
			Source:    b.source,
			Request:   req,
		})
		return res.Result, err
	}
	res, err := b.charger.Charge(ctx, toProxyChargeRequest(req))
	out, _ := fromProxyChargeResult(res)
	return out, err
}

func (b *proxyChargeBridge) ChargeInitialRecurring(ctx context.Context, req charge.Request) (charge.Result, *rails.RecurringRefusal, error) {
	if b.rawCharger != nil {
		if req.Context.Initiator != charge.InitiatorCustomer {
			return charge.Result{}, nil, errors.Join(charge.ErrNotDispatched, errors.New("recurring customer charge requires customer initiation"))
		}
		res, err := b.rawCharger.ChargeRawCard(ctx, rails.RawCardChargeRequest{
			Target:    b.target,
			Transport: b.transport,
			Source:    b.source,
			Request:   req,
			Recurring: true,
		})
		return res.Result, res.Refusal, err
	}
	res, err := b.charger.ChargeInitialRecurring(ctx, toProxyChargeRequest(req))
	out, refusal := fromProxyChargeResult(res)
	return out, refusal, err
}

func (b *proxyChargeBridge) ChargeRecurringMIT(ctx context.Context, req charge.Request) (charge.Result, *rails.RecurringRefusal, error) {
	if b.rawCharger != nil {
		if req.Context.Initiator != charge.InitiatorMerchant || req.Context.Cites == nil {
			return charge.Result{}, nil, errors.Join(charge.ErrNotDispatched, errors.New("recurring renewal requires its merchant initiated agreement"))
		}
		res, err := b.rawCharger.ChargeRawCard(ctx, rails.RawCardChargeRequest{
			Target:    b.target,
			Transport: b.transport,
			Source:    b.source,
			Request:   req,
			Recurring: true,
		})
		return res.Result, res.Refusal, err
	}
	res, err := b.charger.ChargeRecurringMIT(ctx, toProxyChargeRequest(req))
	out, refusal := fromProxyChargeResult(res)
	return out, refusal, err
}

func (b *proxyChargeBridge) Sale(ctx context.Context, req charge.Request) (charge.Result, *rails.CardRefusal, error) {
	if b.rawCharger != nil {
		res, err := b.rawCharger.ChargeRawCard(ctx, rails.RawCardChargeRequest{
			Target:    b.target,
			Transport: b.transport,
			Source:    b.source,
			Request:   req,
			Sale:      true,
		})
		return res.Result, res.Refusal, err
	}
	res, err := b.charger.Sale(ctx, toProxyChargeRequest(req))
	out, refusal := fromProxyChargeResult(res)
	return out, refusal, err
}

func (b *proxyChargeBridge) Verify(ctx context.Context, orderRef string, recurring bool) (string, error) {
	if b.rawCharger != nil {
		return b.rawCharger.VerifyRawCard(ctx, b.target, b.transport, b.source, orderRef, recurring)
	}
	if recurring {
		return b.charger.VerifyRecurring(ctx, orderRef)
	}
	return "", fmt.Errorf("custodian proxy does not support non-recurring verification")
}

func (b *proxyChargeBridge) VerifyRecurring(ctx context.Context, orderRef string) (string, error) {
	return b.Verify(ctx, orderRef, true)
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
		PaymentMethodID:      req.Instrument.PaymentMethodID,
		Rail:                 req.Instrument.Rail,
		CustomerRef:          req.Instrument.CustomerRef,
		MethodRef:            req.Instrument.MethodRef,
		AmountMinor:          int64(req.AmountMinor),
		Currency:             req.Currency,
		Description:          req.Description,
		OrderRef:             req.OrderRef,
		Initiator:            string(req.Context.Initiator),
		Agreement:            string(req.Context.Agreement),
		NetworkTransactionID: req.Context.SentNetworkTransactionID(req.Instrument.NetworkTransactionID),
		Mandate:              mandate,
		CustodianBinding:     req.CustodianBinding,
	}
}

func fromProxyChargeResult(res custodians.ProxyChargeResult) (charge.Result, *rails.CardRefusal) {
	var refusal *rails.CardRefusal
	if res.Refusal != nil {
		errors.As(res.Refusal, &refusal)
	}
	return charge.Result{
		TransactionID:        res.TransactionID,
		TokenType:            res.TokenType,
		CapturedRef:          res.CapturedRef,
		NetworkTransactionID: res.NetworkTransactionID,
		Declined:             res.Declined,
		FailureCode:          res.FailureCode,
		FailureMessage:       res.FailureMessage,
	}, refusal
}

// armCustodianProxyFromInstrument resolves either a composed
// (DetokenizingTransport + RawCardCharger) pair or a connector-based
// ProxyChargerProvider, verifying custody binding and (when requested) proxy
// contract and stored card ownership before the durable submission fence.
func armCustodianProxyFromInstrument(
	ctx context.Context,
	reg *custodians.Registry,
	railReg *rails.Registry,
	cfg *billing.Config,
	d *db.DB,
	transports custodians.Transports,
	accepted custodians.FrozenBinding,
	instrument payments.FrozenInstrument,
	target rails.PSPTarget,
	proxyTarget rails.ProxyGatewayTarget,
	checkContract, verifyStored bool,
) (*proxyChargeBridge, error) {
	r := custodiansRegistryOrDefault(reg)
	adapter, ok := r.Lookup(instrument.Custodian)
	if !ok {
		return nil, fmt.Errorf("custodian %s proxy charger is not armed", instrument.Custodian)
	}
	desc := adapter.Descriptor()
	if instrument.ValidateWith(r) != nil || !instrument.Proxied() {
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
	src := custodians.ProxyChargeSource{
		CustomerRef: instrument.RailCustomerRef,
		MethodRef:   instrument.RailMethodRef,
	}
	if transportProvider, ok := custodians.As[custodians.DetokenizingTransportProvider](r, instrument.Custodian); ok {
		rawCharger, hasRaw := rails.As[rails.RawCardCharger](railReg, target.Rail)
		if !hasRaw {
			return nil, fmt.Errorf("rail %s does not support raw-card charging", target.Rail)
		}
		transport, err := transportProvider.NewDetokenizingTransport(ctx, custodians.DetokenizingTransportOptions{
			Credentials:  creds,
			Source:       src,
			VerifyStored: verifyStored,
		})
		if err != nil {
			if errors.Is(err, custodians.ErrInvalidBinding) || errors.Is(err, custodians.ErrTokenOwnershipMismatch) || errors.Is(err, custodians.ErrTestWireLiveRefused) {
				return nil, payments.ErrInstrumentChanged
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
	provider, ok := custodians.As[custodians.ProxyChargerProvider](r, instrument.Custodian)
	if !ok {
		return nil, fmt.Errorf("custodian %s proxy charger is not armed", instrument.Custodian)
	}
	if proxyTarget.Gateway == nil && target.Rail == "" {
		return nil, fmt.Errorf("custodian %s custody is not armed", instrument.Custodian)
	}
	charger, err := provider.NewProxyCharger(ctx, custodians.ProxyChargerOptions{
		Credentials: creds,
		Target: custodians.GatewayTarget{
			Rail:        proxyTarget.Rail,
			Destination: proxyTarget.Destination,
			Secret:      proxyTarget.Secret,
			Gateway:     proxyTarget.Gateway,
		},
		Source:          src,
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

// submitProxiedStripeEnginePayment creates a Stripe engine PaymentIntent for a
// card held in a neutral vault: proxy-style vaults (Basis Theory, platform)
// compose DetokenizingTransport with Stripe's RawCardCharger; connector-based
// vaults (HyperSwitch) charge through their Stripe connector.
func submitProxiedStripeEnginePayment(
	ctx context.Context,
	reg *custodians.Registry,
	railReg *rails.Registry,
	cfg *billing.Config,
	d *db.DB,
	transports custodians.Transports,
	target rails.PSPTarget,
	params rails.EnginePaymentParams,
	tokenIntentID, chargeVia, networkTokenID, description string,
	accepted custodians.FrozenBinding,
) (rails.EnginePaymentResult, error) {
	r := custodiansRegistryOrDefault(reg)
	adapter, ok := r.Lookup(params.Instrument.Custodian)
	if !ok || adapter.Bound() {
		return rails.EnginePaymentResult{}, errors.Join(charge.ErrNotDispatched, fmt.Errorf("custodian %s cannot proxy a Stripe engine charge", params.Instrument.Custodian))
	}
	desc := adapter.Descriptor()
	if desc.RequiresBinding && custodians.BindingEmpty(accepted) {
		return rails.EnginePaymentResult{}, errors.Join(charge.ErrNotDispatched, fmt.Errorf("custodian %s custody binding is missing", params.Instrument.Custodian))
	}
	mid := billing.MerchantID(params.MerchantID)
	if p := (controls.View{DB: d}).Posture(ctx, mid.UUID()); p.ReadOnly() {
		return rails.EnginePaymentResult{}, errors.Join(charge.ErrNotDispatched, fmt.Errorf("Stripe proxied writes unavailable: %s", p.Reason))
	}
	svc := merchants.Of(d)
	if svc == nil {
		return rails.EnginePaymentResult{}, errors.Join(charge.ErrNotDispatched, errors.New("merchant configuration is unavailable"))
	}
	var creds custodians.Credentials
	var err error
	if desc.RequiresBinding {
		scope, held, serr := svc.CustodianScopeByID(ctx, mid, params.Instrument.CustodianID)
		if serr != nil {
			return rails.EnginePaymentResult{}, errors.Join(charge.ErrNotDispatched, serr)
		}
		if !held {
			return rails.EnginePaymentResult{}, errors.Join(charge.ErrNotDispatched, payments.ErrInstrumentChanged)
		}
		creds, err = credentialsFromScope(ctx, d, transports, cfg, mid, scope)
	} else {
		custody, cerr := svc.CustodianConfig(ctx, mid, params.Instrument.CustodianID)
		if cerr != nil {
			return rails.EnginePaymentResult{}, errors.Join(charge.ErrNotDispatched, cerr)
		}
		if custody.Custodian != params.Instrument.Custodian {
			return rails.EnginePaymentResult{}, errors.Join(charge.ErrNotDispatched, payments.ErrInstrumentChanged)
		}
		creds, err = credentialsFromResolvedCustodian(ctx, d, transports, mid, custody)
	}
	if err != nil {
		return rails.EnginePaymentResult{}, errors.Join(charge.ErrNotDispatched, err)
	}
	src := custodians.ProxyChargeSource{
		CustomerRef:    params.Instrument.RailCustomerRef,
		MethodRef:      params.Instrument.RailMethodRef,
		TokenIntentID:  tokenIntentID,
		ChargeVia:      chargeVia,
		NetworkTokenID: networkTokenID,
	}
	idempotencyKey := "engine:" + params.OperationID.String()
	flow := params.Flow()
	metadata := params.Metadata()
	chargeReq := charge.Request{
		Instrument: charge.Instrument{
			Rail:                 string(target.Rail),
			CustomerRef:          params.Instrument.RailCustomerRef,
			MethodRef:            params.Instrument.RailMethodRef,
			NetworkTransactionID: params.Instrument.NetworkTransactionID,
		},
		AmountMinor:      params.AmountMinor,
		Currency:         params.Currency,
		Description:      description,
		OrderRef:         idempotencyKey,
		Context:          flow,
		CustodianBinding: accepted,
	}

	if transportProvider, ok := custodians.As[custodians.DetokenizingTransportProvider](r, params.Instrument.Custodian); ok {
		rawCharger, hasRaw := rails.As[rails.RawCardCharger](railReg, target.Rail)
		if !hasRaw {
			return rails.EnginePaymentResult{}, errors.Join(charge.ErrNotDispatched, fmt.Errorf("rail %s does not support raw-card charging", target.Rail))
		}
		transport, err := transportProvider.NewDetokenizingTransport(ctx, custodians.DetokenizingTransportOptions{
			Credentials:  creds,
			Source:       src,
			VerifyStored: tokenIntentID == "",
		})
		if err != nil {
			return rails.EnginePaymentResult{}, errors.Join(charge.ErrNotDispatched, err)
		}
		res, err := rawCharger.ChargeRawCard(ctx, rails.RawCardChargeRequest{
			Target:         target,
			Transport:      transport,
			Source:         src,
			Request:        chargeReq,
			IdempotencyKey: idempotencyKey,
			Metadata:       metadata,
		})
		if err != nil {
			return rails.EnginePaymentResult{}, err
		}
		out := rails.EnginePaymentResult{
			PaymentIntentID:    res.PaymentIntentID,
			AdviceCode:         res.AdviceCode,
			NetworkAdviceCode:  res.NetworkAdviceCode,
			NetworkDeclineCode: res.NetworkDeclineCode,
		}
		switch {
		case res.RequiresAction:
			out.State = rails.EnginePaymentAuthenticationRequired
		case res.Result.Declined:
			out.State = rails.EnginePaymentDeclined
			if res.Result.FailureCode != nil {
				out.FailureCode = *res.Result.FailureCode
			}
		case res.ChargeID != "" || res.Result.TransactionID != "":
			out.State = rails.EnginePaymentSucceeded
		default:
			out.State = rails.EnginePaymentPending
		}
		return out, nil
	}

	proxyProvider, ok := custodians.As[custodians.ProxyChargerProvider](r, params.Instrument.Custodian)
	if !ok {
		return rails.EnginePaymentResult{}, errors.Join(charge.ErrNotDispatched, fmt.Errorf("custodian %s has no Stripe charge transport", params.Instrument.Custodian))
	}
	charger, err := proxyProvider.NewProxyCharger(ctx, custodians.ProxyChargerOptions{
		Credentials:     creds,
		Target:          custodians.GatewayTarget{Rail: target.Rail},
		Source:          src,
		AcceptedBinding: accepted,
		VerifyStored:    tokenIntentID == "",
	})
	if err != nil {
		return rails.EnginePaymentResult{}, errors.Join(charge.ErrNotDispatched, err)
	}
	proxyReq := toProxyChargeRequest(chargeReq)
	proxyReq.IdempotencyKey = idempotencyKey
	proxyReq.Metadata = metadata
	res, err := charger.Charge(ctx, proxyReq)
	if err != nil {
		return rails.EnginePaymentResult{}, err
	}
	piID := res.PaymentIntentID
	if piID == "" {
		piID = res.TransactionID
	}
	out := rails.EnginePaymentResult{
		PaymentIntentID:    piID,
		AdviceCode:         res.AdviceCode,
		NetworkAdviceCode:  res.NetworkAdviceCode,
		NetworkDeclineCode: res.NetworkDeclineCode,
	}
	switch {
	case res.RequiresAction:
		out.State = rails.EnginePaymentAuthenticationRequired
	case res.Declined:
		out.State = rails.EnginePaymentDeclined
		if res.FailureCode != nil {
			out.FailureCode = *res.FailureCode
		}
	case res.TransactionID != "":
		out.State = rails.EnginePaymentSucceeded
	default:
		out.State = rails.EnginePaymentPending
	}
	return out, nil
}

func submitProxiedStripeZeroVerify(
	ctx context.Context,
	reg *custodians.Registry,
	railReg *rails.Registry,
	cfg *billing.Config,
	d *db.DB,
	transports custodians.Transports,
	target rails.PSPTarget,
	setupParams rails.CardSetupParams,
	instrument payments.FrozenInstrument,
	tokenIntentID string,
	accepted custodians.FrozenBinding,
) (string, error) {
	r := custodiansRegistryOrDefault(reg)
	adapter, ok := r.Lookup(instrument.Custodian)
	if !ok || adapter.Bound() {
		return "", errors.Join(charge.ErrNotDispatched, fmt.Errorf("custodian %s cannot proxy a Stripe card setup", instrument.Custodian))
	}
	desc := adapter.Descriptor()
	if desc.RequiresBinding && custodians.BindingEmpty(accepted) {
		return "", errors.Join(charge.ErrNotDispatched, fmt.Errorf("custodian %s custody binding is missing", instrument.Custodian))
	}
	mid := billing.MerchantID(setupParams.MerchantID)
	if p := (controls.View{DB: d}).Posture(ctx, mid.UUID()); p.ReadOnly() {
		return "", errors.Join(charge.ErrNotDispatched, fmt.Errorf("Stripe proxied writes unavailable: %s", p.Reason))
	}
	svc := merchants.Of(d)
	if svc == nil {
		return "", errors.Join(charge.ErrNotDispatched, errors.New("merchant configuration is unavailable"))
	}
	var creds custodians.Credentials
	var err error
	if desc.RequiresBinding {
		scope, held, serr := svc.CustodianScopeByID(ctx, mid, instrument.CustodianID)
		if serr != nil {
			return "", errors.Join(charge.ErrNotDispatched, serr)
		}
		if !held {
			return "", errors.Join(charge.ErrNotDispatched, payments.ErrInstrumentChanged)
		}
		creds, err = credentialsFromScope(ctx, d, transports, cfg, mid, scope)
	} else {
		custody, cerr := svc.CustodianConfig(ctx, mid, instrument.CustodianID)
		if cerr != nil {
			return "", errors.Join(charge.ErrNotDispatched, cerr)
		}
		if custody.Custodian != instrument.Custodian {
			return "", errors.Join(charge.ErrNotDispatched, payments.ErrInstrumentChanged)
		}
		creds, err = credentialsFromResolvedCustodian(ctx, d, transports, mid, custody)
	}
	if err != nil {
		return "", errors.Join(charge.ErrNotDispatched, err)
	}
	transportProvider, ok := custodians.As[custodians.DetokenizingTransportProvider](r, instrument.Custodian)
	if !ok {
		return "", errors.Join(charge.ErrNotDispatched, fmt.Errorf("custodian %s does not support raw-card Stripe verification", instrument.Custodian))
	}
	rawCharger, hasRaw := rails.As[rails.RawCardCharger](railReg, target.Rail)
	if !hasRaw {
		return "", errors.Join(charge.ErrNotDispatched, fmt.Errorf("rail %s does not support raw-card verification", target.Rail))
	}
	src := custodians.ProxyChargeSource{TokenIntentID: tokenIntentID}
	if tokenIntentID == "" {
		src.MethodRef = instrument.RailMethodRef
	}
	transport, err := transportProvider.NewDetokenizingTransport(ctx, custodians.DetokenizingTransportOptions{
		Credentials:  creds,
		Source:       src,
		VerifyStored: tokenIntentID == "",
	})
	if err != nil {
		return "", errors.Join(charge.ErrNotDispatched, err)
	}
	return rawCharger.VerifyRawCard(ctx, target, transport, src, "engine-setup:"+setupParams.SessionID.String(), true)
}

// holdNMICollection parks a proven credential refusal. Only the submitting
// claim can remove its write-ahead markers.
func holdNMICollection(ctx context.Context, d *db.DB, in gen.BillingAction, reason string, markers ...string) intents.Outcome {
	if len(markers) > 0 {
		if err := intents.NewStore(d).TakeBackProgress(ctx, in, markers...); err != nil {
			return intents.Ambiguous("record NMI credential refusal: " + err.Error())
		}
	}
	return intents.Blocked(holds.PSPCredentialsRefused(in.MerchantID, uuidOf(in.PspID), reason))
}
