package hyperswitch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/custodians/hyperswitch/hsproxy"
	"github.com/open-rails/openrails/internal/db/models"
	hsint "github.com/open-rails/openrails/internal/integrations/hyperswitch"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func (c *Custodian) clientFor(creds custodians.Credentials) (*hsint.Client, error) {
	if c.liveFixtureBlocked(creds.Environment) {
		return nil, hsint.ErrBinding
	}
	baseURL := c.deploymentURL(creds)
	if baseURL == "" {
		return nil, hsint.ErrBinding
	}
	parsed, err := custodians.ParseSettings(models.CustodianHyperSwitch, creds.Settings)
	if err != nil {
		return nil, hsint.ErrBinding
	}
	apiKey := creds.Secret(custodians.SecretAPIKey)
	if apiKey == "" {
		return nil, hsint.ErrUnavailable
	}
	return hsint.New(hsint.Config{
		BaseURL:    baseURL,
		MerchantID: creds.AccountID,
		ProfileID:  parsed.ProfileID,
		APIKey:     hsint.Secret(apiKey),
		ReadOnly:   creds.ReadOnly,
	})
}

// DeploymentConfig implements custodians.SessionCaptureAdapter.
func (c *Custodian) DeploymentConfig(environment string) (apiBaseURL, sdkURL string, ok bool) {
	apiBase, sdk, _ := c.liveDeps()
	if apiBase == "" || c.liveFixtureBlocked(environment) {
		return "", "", false
	}
	return strings.TrimRight(apiBase, "/"), sdk, true
}

// CheckCaptureContract implements custodians.SessionCaptureAdapter.
func (c *Custodian) CheckCaptureContract(ctx context.Context, creds custodians.Credentials) error {
	client, err := c.clientFor(creds)
	if err != nil {
		return fmt.Errorf("%w: %w", custodians.ErrProxyContractUnavailable, err)
	}
	if err := client.CheckCaptureContract(ctx); err != nil {
		return fmt.Errorf("%w: %w", custodians.ErrProxyContractUnavailable, err)
	}
	return nil
}

// BeginCaptureSession implements custodians.SessionCaptureAdapter.
func (c *Custodian) BeginCaptureSession(ctx context.Context, creds custodians.Credentials, customerRef, name, email string) (custodians.CaptureSessionStart, error) {
	client, err := c.clientFor(creds)
	if err != nil {
		return custodians.CaptureSessionStart{}, fmt.Errorf("%w: %w", custodians.ErrProxyContractUnavailable, err)
	}
	if err := client.CheckCaptureContract(ctx); err != nil {
		return custodians.CaptureSessionStart{}, fmt.Errorf("%w: %w", custodians.ErrProxyContractUnavailable, err)
	}
	vendorCustomer, err := client.EnsureCustomer(ctx, customerRef, name, email)
	if err != nil {
		return custodians.CaptureSessionStart{}, fmt.Errorf("%w: %w", custodians.ErrProxyContractUnavailable, err)
	}
	vendorSession, err := client.CreateSession(ctx, vendorCustomer.ID)
	if err != nil {
		return custodians.CaptureSessionStart{}, fmt.Errorf("%w: %w", custodians.ErrProxyContractUnavailable, err)
	}
	return custodians.CaptureSessionStart{
		VendorCustomerID: vendorCustomer.ID,
		VendorSessionID:  vendorSession.ID,
		SDKAuthorization: string(vendorSession.SDKAuthorization),
		ExpiresAt:        vendorSession.ExpiresAt.Time,
	}, nil
}

// ConfirmCaptureSession implements custodians.SessionCaptureAdapter.
func (c *Custodian) ConfirmCaptureSession(ctx context.Context, creds custodians.Credentials, sessionID, customerID, token string, now time.Time) (custodians.ConfirmedCaptureMethod, error) {
	client, err := c.clientFor(creds)
	if err != nil {
		return custodians.ConfirmedCaptureMethod{}, fmt.Errorf("%w: %w", custodians.ErrProxyContractUnavailable, err)
	}
	if err := client.CheckCaptureContract(ctx); err != nil {
		return custodians.ConfirmedCaptureMethod{}, fmt.Errorf("%w: %w", custodians.ErrProxyContractUnavailable, err)
	}
	vendorSession, err := client.GetSession(ctx, sessionID, customerID)
	if err != nil || !vendorSession.OwnsToken(token) || !now.Before(vendorSession.ExpiresAt.Time) {
		return custodians.ConfirmedCaptureMethod{}, custodians.ErrCaptureSessionInvalid
	}
	instrument, err := client.GetMethod(ctx, token, customerID)
	if err != nil {
		return custodians.ConfirmedCaptureMethod{}, custodians.ErrCaptureSessionInvalid
	}
	return custodians.ConfirmedCaptureMethod{
		VendorMethodID: instrument.ID,
		Card:           models.ParseCard(instrument.Data.Card.Brand, instrument.Data.Card.Last4, instrument.MaskedExpiry()),
	}, nil
}

// RenderCaptureState implements custodians.SessionCaptureAdapter.
func (c *Custodian) RenderCaptureState(in custodians.CaptureRenderInput) map[string]string {
	kind := in.Kind
	if kind == "" {
		kind = models.CustodianHyperSwitch
	}
	return map[string]string{
		"kind":              kind,
		"card_vault_id":     in.CustodianID,
		"session_id":        in.SessionID,
		"customer_id":       in.CustomerID,
		"api_base_url":      in.APIBaseURL,
		"sdk_url":           in.SDKURL,
		"public_api_key":    in.PublicAPIKey,
		"sdk_authorization": in.SDKAuthorization,
		"expires_at":        in.ExpiresAt.Format(time.RFC3339Nano),
	}
}

// NewProxyCharger implements custodians.ProxyChargerProvider.
func (c *Custodian) NewProxyCharger(ctx context.Context, opts custodians.ProxyChargerOptions) (custodians.ProxyCharger, error) {
	if opts.Target.Rail == models.RailStripe {
		return c.newStripeConnectorCharger(ctx, opts)
	}
	if opts.Target.Rail != "" && opts.Target.Rail != models.RailNMI {
		return nil, fmt.Errorf("hyperswitch proxy does not support rail %s", opts.Target.Rail)
	}
	posture, ok := opts.Target.Gateway.(*nmi.NMIClient)
	if !ok || posture == nil {
		return nil, errors.New("HyperSwitch custody is not armed")
	}
	binding, err := c.FreezeBinding(opts.Credentials)
	if err != nil {
		return nil, err
	}
	if !custodians.BindingEmpty(opts.AcceptedBinding) && !custodians.BindingEqual(binding, opts.AcceptedBinding) {
		return nil, custodians.ErrInvalidBinding
	}
	client, err := c.clientFor(opts.Credentials)
	if err != nil {
		return nil, err
	}
	dest := opts.Target.Destination
	if dest == "" {
		dest = posture.DirectPostURL
	}
	secKey := opts.Target.Secret
	if secKey == "" {
		secKey = posture.SecurityKey
	}
	if opts.CheckContract {
		if err := client.CheckProxyContract(ctx, dest); err != nil {
			return nil, err
		}
	}
	if opts.VerifyStored {
		method, err := client.GetMethod(ctx, opts.Source.MethodRef, opts.Source.CustomerRef)
		if err != nil {
			return nil, err
		}
		if method.ID != opts.Source.MethodRef {
			return nil, custodians.ErrTokenOwnershipMismatch
		}
	}
	charger := &hsproxy.Charger{
		Client:      client,
		Destination: dest,
		SecurityKey: hsint.Secret(secKey),
		Posture:     posture,
	}
	return &proxyCharger{charger: charger, binding: binding}, nil
}

type proxyCharger struct {
	charger *hsproxy.Charger
	binding custodians.FrozenBinding
}

func (p *proxyCharger) Binding() custodians.FrozenBinding {
	if p == nil {
		return nil
	}
	return p.binding
}

func (p *proxyCharger) WithSource(custodians.ProxyChargeSource) custodians.ProxyCharger {
	return p
}

func (p *proxyCharger) CheckContract(ctx context.Context) error {
	if p == nil || p.charger == nil || p.charger.Client == nil {
		return errors.New("HyperSwitch proxy charger is not armed")
	}
	return p.charger.Client.CheckProxyContract(ctx, p.charger.Destination)
}

func (p *proxyCharger) Charge(ctx context.Context, req custodians.ProxyChargeRequest) (custodians.ProxyChargeResult, error) {
	res, err := p.charger.Charge(ctx, toChargeRequest(req))
	return fromChargeResult(res, nil), err
}

func (p *proxyCharger) ChargeInitialRecurring(ctx context.Context, req custodians.ProxyChargeRequest) (custodians.ProxyChargeResult, error) {
	res, refusal, err := p.charger.ChargeInitialRecurring(ctx, toChargeRequest(req))
	return fromChargeResult(res, refusal), err
}

func (p *proxyCharger) ChargeRecurringMIT(ctx context.Context, req custodians.ProxyChargeRequest) (custodians.ProxyChargeResult, error) {
	res, refusal, err := p.charger.ChargeRecurringMIT(ctx, toChargeRequest(req))
	return fromChargeResult(res, refusal), err
}

func (p *proxyCharger) Sale(ctx context.Context, req custodians.ProxyChargeRequest) (custodians.ProxyChargeResult, error) {
	return p.ChargeInitialRecurring(ctx, req)
}

func (p *proxyCharger) VerifyRecurring(context.Context, string) (string, error) {
	return "", errors.New("HyperSwitch does not support zero-dollar recurring verification")
}

func toChargeRequest(req custodians.ProxyChargeRequest) charge.Request {
	var cites *charge.Mandate
	if req.Mandate != nil {
		cites = &charge.Mandate{
			ID:                   req.Mandate.ID,
			Kind:                 charge.Agreement(req.Mandate.Kind),
			InitialTransactionID: req.Mandate.InitialTransactionID,
			NetworkTransactionID: req.Mandate.NetworkTransactionID,
			TransactionLinkID:    req.Mandate.TransactionLinkID,
		}
	}
	return charge.Request{
		Instrument: charge.Instrument{
			PaymentMethodID: req.PaymentMethodID,
			Rail:            req.Rail,
			CustomerRef:     req.CustomerRef,
			MethodRef:       req.MethodRef,
		},
		AmountMinor:      moneyutil.Cents(req.AmountMinor),
		Currency:         req.Currency,
		Description:      req.Description,
		OrderRef:         req.OrderRef,
		CustodianBinding: req.CustodianBinding,
		Context: charge.Context{
			Initiator: charge.Initiator(req.Initiator),
			Agreement: charge.Agreement(req.Agreement),
			Cites:     cites,
		},
	}
}

func fromChargeResult(res charge.Result, refusal *nmi.CustomerVaultError) custodians.ProxyChargeResult {
	out := custodians.ProxyChargeResult{
		TransactionID:  res.TransactionID,
		TokenType:      res.TokenType,
		CapturedRef:    res.CapturedRef,
		Declined:       res.Declined,
		FailureCode:    res.FailureCode,
		FailureMessage: res.FailureMessage,
	}
	if refusal != nil {
		out.Refusal = refusal
	}
	return out
}

func (c *Custodian) newStripeConnectorCharger(ctx context.Context, opts custodians.ProxyChargerOptions) (custodians.ProxyCharger, error) {
	binding, err := c.FreezeBinding(opts.Credentials)
	if err != nil {
		return nil, err
	}
	if !custodians.BindingEmpty(opts.AcceptedBinding) && !custodians.BindingEqual(binding, opts.AcceptedBinding) {
		return nil, custodians.ErrInvalidBinding
	}
	client, err := c.clientFor(opts.Credentials)
	if err != nil {
		return nil, err
	}
	if opts.VerifyStored {
		method, err := client.GetMethod(ctx, opts.Source.MethodRef, opts.Source.CustomerRef)
		if err != nil {
			return nil, err
		}
		if method.ID != opts.Source.MethodRef {
			return nil, custodians.ErrTokenOwnershipMismatch
		}
	}
	return &stripeConnectorCharger{client: client, binding: binding}, nil
}

type stripeConnectorCharger struct {
	client  *hsint.Client
	binding custodians.FrozenBinding
}

func (s *stripeConnectorCharger) Binding() custodians.FrozenBinding {
	if s == nil {
		return nil
	}
	return s.binding
}

func (s *stripeConnectorCharger) WithSource(custodians.ProxyChargeSource) custodians.ProxyCharger {
	return s
}

func (s *stripeConnectorCharger) CheckContract(ctx context.Context) error {
	if s == nil || s.client == nil {
		return errors.New("HyperSwitch Stripe connector is not armed")
	}
	return s.client.CheckCaptureContract(ctx)
}

func (s *stripeConnectorCharger) Charge(ctx context.Context, req custodians.ProxyChargeRequest) (custodians.ProxyChargeResult, error) {
	return s.execute(ctx, req)
}

func (s *stripeConnectorCharger) ChargeInitialRecurring(ctx context.Context, req custodians.ProxyChargeRequest) (custodians.ProxyChargeResult, error) {
	return s.execute(ctx, req)
}

func (s *stripeConnectorCharger) ChargeRecurringMIT(ctx context.Context, req custodians.ProxyChargeRequest) (custodians.ProxyChargeResult, error) {
	return s.execute(ctx, req)
}

func (s *stripeConnectorCharger) Sale(ctx context.Context, req custodians.ProxyChargeRequest) (custodians.ProxyChargeResult, error) {
	return s.execute(ctx, req)
}

func (s *stripeConnectorCharger) VerifyRecurring(context.Context, string) (string, error) {
	return "", errors.New("HyperSwitch does not support zero-dollar recurring verification")
}

func (s *stripeConnectorCharger) execute(ctx context.Context, req custodians.ProxyChargeRequest) (custodians.ProxyChargeResult, error) {
	if s == nil || s.client == nil {
		return custodians.ProxyChargeResult{}, errors.Join(charge.ErrNotDispatched, errors.New("HyperSwitch Stripe connector is not armed"))
	}
	method, err := s.client.GetMethod(ctx, req.MethodRef, req.CustomerRef)
	if err != nil {
		return custodians.ProxyChargeResult{}, errors.Join(charge.ErrNotDispatched, err)
	}
	if method.ID != req.MethodRef {
		return custodians.ProxyChargeResult{}, errors.Join(charge.ErrNotDispatched, custodians.ErrTokenOwnershipMismatch)
	}
	flow := charge.Context{
		Initiator: charge.Initiator(req.Initiator),
		Agreement: charge.Agreement(req.Agreement),
	}
	if req.Mandate != nil {
		flow.Cites = &charge.Mandate{
			ID:                   req.Mandate.ID,
			Kind:                 charge.Agreement(req.Mandate.Kind),
			InitialTransactionID: req.Mandate.InitialTransactionID,
			NetworkTransactionID: req.Mandate.NetworkTransactionID,
			TransactionLinkID:    req.Mandate.TransactionLinkID,
		}
	}
	offSession := flow.Initiator == charge.InitiatorMerchant
	setupFutureUsage := ""
	if flow.Storing() {
		setupFutureUsage = "off_session"
	}
	mitCategory := ""
	if offSession {
		if flow.Agreement == charge.AgreementRecurring {
			mitCategory = "recurring"
		} else {
			mitCategory = "unscheduled"
		}
	}
	idempotencyKey := strings.TrimSpace(req.IdempotencyKey)
	if idempotencyKey == "" {
		idempotencyKey = strings.TrimSpace(req.OrderRef)
	}
	ntid := strings.TrimSpace(req.NetworkTransactionID)
	if ntid == "" && offSession {
		ntid = flow.SentNetworkTransactionID("")
	}
	resp, err := s.client.ChargeStripeConnector(ctx, hsint.StripeConnectorRequest{
		AmountMinor:          req.AmountMinor,
		Currency:             req.Currency,
		CustomerID:           req.CustomerRef,
		PaymentMethodID:      req.MethodRef,
		IdempotencyKey:       idempotencyKey,
		Description:          req.Description,
		OrderRef:             req.OrderRef,
		OffSession:           offSession,
		SetupFutureUsage:     setupFutureUsage,
		MITCategory:          mitCategory,
		NetworkTransactionID: ntid,
		Metadata:             req.Metadata,
	})
	if err != nil {
		if errors.Is(err, hsint.ErrNotDispatched) {
			return custodians.ProxyChargeResult{}, errors.Join(charge.ErrNotDispatched, err)
		}
		return custodians.ProxyChargeResult{}, err
	}
	piID := resp.ConnectorTransactionID
	if piID == "" {
		piID = resp.PaymentID
	}
	switch resp.Status {
	case "succeeded":
		if piID == "" {
			return custodians.ProxyChargeResult{}, hsint.ErrUnknown
		}
		out := custodians.ProxyChargeResult{
			TransactionID:        piID,
			PaymentIntentID:      piID,
			TokenType:            charge.TokenTypePANViaProxy,
			NetworkTransactionID: resp.NetworkTransactionID,
		}
		if flow.Storing() {
			out.CapturedRef = piID
		}
		return out, nil
	case "requires_customer_action", "requires_action":
		return custodians.ProxyChargeResult{
			TransactionID:   piID,
			PaymentIntentID: piID,
			TokenType:       charge.TokenTypePANViaProxy,
			ClientSecret:    resp.ClientSecret,
			RequiresAction:  true,
		}, nil
	case "failed":
		code := resp.ErrorCode
		if code == "" {
			code = "card_declined"
		}
		msg := resp.ErrorMessage
		if msg == "" {
			msg = "The payment provider refused the charge"
		}
		return custodians.ProxyChargeResult{
			TransactionID:      piID,
			PaymentIntentID:    piID,
			TokenType:          charge.TokenTypePANViaProxy,
			Declined:           true,
			FailureCode:        &code,
			FailureMessage:     &msg,
			AdviceCode:         resp.AdviceCode,
			NetworkAdviceCode:  resp.NetworkAdviceCode,
			NetworkDeclineCode: resp.NetworkDeclineCode,
			Refusal: &rails.CardRefusal{
				Rail:               "stripe",
				Code:               code,
				DeclineCode:        code,
				Message:            msg,
				TransactionID:      piID,
				AdviceCode:         resp.AdviceCode,
				NetworkAdviceCode:  resp.NetworkAdviceCode,
				NetworkDeclineCode: resp.NetworkDeclineCode,
				HardDecline:        true,
				CardRefused:        true,
			},
		}, nil
	case "processing":
		return custodians.ProxyChargeResult{
			PaymentIntentID: piID,
			TokenType:       charge.TokenTypePANViaProxy,
		}, nil
	default:
		return custodians.ProxyChargeResult{}, hsint.ErrUnknown
	}
}

var (
	_ custodians.ProxyChargerProvider  = (*Custodian)(nil)
	_ custodians.SessionCaptureAdapter = (*Custodian)(nil)
)
