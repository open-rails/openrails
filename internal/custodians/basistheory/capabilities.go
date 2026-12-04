package basistheory

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/custodians/basistheory/nmiproxy"
	"github.com/open-rails/openrails/internal/db/models"
	btint "github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Client builds merchant's Basis Theory client from cfg. Its transport writes
// nothing while the merchant's posture is readonly, nor without postures.
func Client(ctx context.Context, postures controls.Reader, merchantID billing.MerchantID, cfg btint.Config) (*btint.Client, error) {
	cfg.ReadOnly = cfg.ReadOnly || postures == nil || merchantID.IsZero() || postures.Posture(ctx, merchantID.UUID()).ReadOnly()
	return btint.New(cfg)
}

func baseURLFor(creds custodians.Credentials) string {
	if u := strings.TrimSpace(creds.DeploymentURL); u != "" {
		return u
	}
	kind := creds.Kind
	if kind == "" {
		kind = models.CustodianBasisTheory
	}
	if desc, ok := custodians.DescriptorOf(kind); ok {
		if u := desc.DefaultEndpoint(creds.Environment); u != "" {
			return u
		}
	}
	return btint.DefaultBaseURL
}

func clientFor(creds custodians.Credentials, readOnly bool) (*btint.Client, error) {
	if creds.Transport != nil && !strings.EqualFold(strings.TrimSpace(creds.Environment), "test") {
		return nil, custodians.ErrTestWireLiveRefused
	}
	apiKey := creds.Secret(custodians.SecretAPIKey)
	if apiKey == "" {
		return nil, custodians.ErrCredentialRefused
	}
	client, err := btint.New(btint.Config{
		APIKey:    apiKey,
		BaseURL:   baseURLFor(creds),
		ReadOnly:  readOnly,
		Transport: creds.Transport,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", custodians.ErrCredentialRefused, err)
	}
	return client, nil
}

func validateStoredTokenOwnership(creds custodians.Credentials, tokenID string, token *btint.CardToken) error {
	if token == nil || token.ID == "" || (tokenID != "" && token.ID != tokenID) || token.Type != "card" || token.TenantID != creds.AccountID {
		return custodians.ErrTokenOwnershipMismatch
	}
	if creds.Container != "" && (len(token.Containers) != 1 || token.Containers[0] != creds.Container) {
		return custodians.ErrTokenOwnershipMismatch
	}
	return nil
}

func validateTokenIntentOwnership(creds custodians.Credentials, intent *btint.TokenIntent) error {
	if intent == nil || intent.Type != "card" || intent.TenantID != creds.AccountID {
		return custodians.ErrTokenOwnershipMismatch
	}
	if creds.CollectionApplicationID != "" && intent.CreatedBy != creds.CollectionApplicationID {
		return custodians.ErrTokenOwnershipMismatch
	}
	return nil
}

// VerifyCredentials proves that the candidate private API key controls the
// declared Basis Theory tenant using a read-only /applications/key call.
func (c *Custodian) VerifyCredentials(ctx context.Context, creds custodians.Credentials) error {
	client, err := clientFor(creds, true)
	if err != nil {
		return err
	}
	tenant, err := client.TenantID(ctx)
	if err != nil {
		var refusal *btint.APIError
		if errors.As(err, &refusal) && (refusal.Status == http.StatusUnauthorized || refusal.Status == http.StatusForbidden) {
			return custodians.ErrCredentialRefused
		}
		return custodians.ErrCredentialUnavailable
	}
	if tenant != creds.AccountID {
		return custodians.ErrAccountMismatch
	}
	return nil
}

// NewAccountUpdater arms a real-time Basis Theory Account Updater for one
// stored card token. Shared by both merchant-owned Basis Theory vaults and the
// hosted platform vault.
func NewAccountUpdater(creds custodians.Credentials, methodRef string) (custodians.CardAccountUpdater, error) {
	client, err := clientFor(creds, creds.ReadOnly)
	if err != nil {
		return nil, err
	}
	return cardAccountUpdater{
		client:    client,
		token:     methodRef,
		tenant:    creds.AccountID,
		container: creds.Container,
	}, nil
}

// NewAccountUpdater implements custodians.AccountUpdaterProvider.
func (c *Custodian) NewAccountUpdater(_ context.Context, creds custodians.Credentials, methodRef string) (custodians.CardAccountUpdater, error) {
	return NewAccountUpdater(creds, methodRef)
}

// ProvisionNetworkToken implements custodians.NetworkTokenProvider.
func (c *Custodian) ProvisionNetworkToken(ctx context.Context, creds custodians.Credentials, methodRef, idempotencyKey string) (custodians.NetworkTokenResult, error) {
	client, err := clientFor(creds, creds.ReadOnly)
	if err != nil {
		return custodians.NetworkTokenResult{}, err
	}
	nt, err := client.CreateNetworkToken(ctx, btint.NetworkTokenRequest{
		TokenID:        methodRef,
		IdempotencyKey: idempotencyKey,
	})
	if errors.Is(err, btint.ErrProviderReadOnly) {
		return custodians.NetworkTokenResult{}, fmt.Errorf("%w: %w", custodians.ErrProviderReadOnly, err)
	}
	if err != nil {
		return custodians.NetworkTokenResult{}, err
	}
	return custodians.NetworkTokenResult{
		ID:     nt.ID,
		Status: nt.Status,
		PAR:    nt.PAR,
	}, nil
}

// NewProxyCharger constructs a Basis Theory proxy charger targeting an NMI
// gateway. Shared by both merchant-owned Basis Theory vaults and the hosted
// platform vault.
func NewProxyCharger(log *slog.Logger) func(context.Context, custodians.ProxyChargerOptions) (custodians.ProxyCharger, error) {
	logger := logx.Or(log)
	return func(ctx context.Context, opts custodians.ProxyChargerOptions) (custodians.ProxyCharger, error) {
		if opts.Target.Rail != "" && opts.Target.Rail != models.RailNMI {
			return nil, fmt.Errorf("basis_theory proxy does not support rail %s", opts.Target.Rail)
		}
		posture, ok := opts.Target.Gateway.(*nmi.NMIClient)
		if !ok || posture == nil {
			return nil, errors.New("basis_theory proxy requires an armed NMI gateway posture")
		}
		client, err := clientFor(opts.Credentials, opts.Credentials.ReadOnly)
		if err != nil {
			return nil, err
		}
		src := nmiproxy.Source{
			TokenID:        strings.TrimSpace(opts.Source.MethodRef),
			TokenIntentID:  strings.TrimSpace(opts.Source.TokenIntentID),
			Via:            opts.Source.ChargeVia,
			NetworkTokenID: strings.TrimSpace(opts.Source.NetworkTokenID),
		}
		if opts.VerifyStored {
			if src.TokenID == "" {
				return nil, custodians.ErrTokenNotFound
			}
			token, err := client.GetToken(ctx, src.TokenID)
			if err != nil {
				if btint.IsNotFound(err) {
					return nil, custodians.ErrTokenNotFound
				}
				return nil, err
			}
			if err := validateStoredTokenOwnership(opts.Credentials, src.TokenID, token); err != nil {
				return nil, err
			}
		}
		secKey := opts.Target.Secret
		if secKey == "" {
			secKey = posture.SecurityKey
		}
		dest := opts.Target.Destination
		if dest == "" {
			dest = posture.DirectPostURL
		}
		charger := nmiproxy.New(logger, client, nmiproxy.GatewayConfig{
			SecurityKey:   secKey,
			DirectPostURL: dest,
			Posture:       posture,
		}).WithSource(src)
		return &proxyCharger{charger: charger}, nil
	}
}

// NewProxyCharger implements custodians.ProxyChargerProvider.
func (c *Custodian) NewProxyCharger(ctx context.Context, opts custodians.ProxyChargerOptions) (custodians.ProxyCharger, error) {
	var log *slog.Logger
	if c != nil {
		log = c.deps.Log
	}
	return NewProxyCharger(log)(ctx, opts)
}

type proxyCharger struct {
	charger *nmiproxy.Charger
}

func (p *proxyCharger) Binding() custodians.FrozenBinding { return nil }

func (p *proxyCharger) WithSource(src custodians.ProxyChargeSource) custodians.ProxyCharger {
	if p == nil || p.charger == nil {
		return p
	}
	return &proxyCharger{
		charger: p.charger.WithSource(nmiproxy.Source{
			TokenID:        strings.TrimSpace(src.MethodRef),
			TokenIntentID:  strings.TrimSpace(src.TokenIntentID),
			Via:            src.ChargeVia,
			NetworkTokenID: strings.TrimSpace(src.NetworkTokenID),
		}),
	}
}

func (p *proxyCharger) CheckContract(context.Context) error { return nil }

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
	res, refusal, err := p.charger.Sale(ctx, toChargeRequest(req))
	return fromChargeResult(res, refusal), err
}

func (p *proxyCharger) VerifyRecurring(ctx context.Context, orderRef string) (string, error) {
	return p.charger.VerifyRecurring(ctx, orderRef)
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

// NewTokenCapture returns the TokenCaptureAdapter implementation shared by
// Basis Theory and the hosted platform vault.
func NewTokenCapture(log *slog.Logger) custodians.TokenCaptureAdapter {
	return tokenCapture{log: logx.Or(log)}
}

type tokenCapture struct {
	log *slog.Logger
}

func (t tokenCapture) InspectTokenIntent(ctx context.Context, creds custodians.Credentials, tokenIntentID string) (custodians.InspectedTokenIntent, error) {
	client, err := clientFor(creds, creds.ReadOnly)
	if err != nil {
		return custodians.InspectedTokenIntent{}, err
	}
	intent, err := client.GetTokenIntent(ctx, tokenIntentID)
	if err != nil {
		if btint.IsNotFound(err) {
			return custodians.InspectedTokenIntent{}, custodians.ErrTokenIntentNotFound
		}
		return custodians.InspectedTokenIntent{}, err
	}
	if err := validateTokenIntentOwnership(creds, intent); err != nil {
		return custodians.InspectedTokenIntent{}, err
	}
	return custodians.InspectedTokenIntent{
		ID:          intent.ID,
		Fingerprint: intent.Fingerprint,
		Card:        btCardPtr(intent.Card),
	}, nil
}

func (t tokenCapture) InspectStoredToken(ctx context.Context, creds custodians.Credentials, tokenID string) (custodians.StoredToken, error) {
	client, err := clientFor(creds, creds.ReadOnly)
	if err != nil {
		return custodians.StoredToken{}, err
	}
	token, err := client.GetToken(ctx, tokenID)
	if err != nil {
		if btint.IsNotFound(err) {
			return custodians.StoredToken{}, custodians.ErrTokenNotFound
		}
		return custodians.StoredToken{}, err
	}
	if err := validateStoredTokenOwnership(creds, tokenID, token); err != nil {
		return custodians.StoredToken{}, err
	}
	return custodians.StoredToken{
		ID:          token.ID,
		Fingerprint: token.Fingerprint,
		Card:        btCardPtr(token.Card),
		Metadata:    token.Metadata,
	}, nil
}

func (t tokenCapture) VerifyCard(ctx context.Context, creds custodians.Credentials, target custodians.GatewayTarget, tokenIntentID, orderRef string) (string, error) {
	posture, ok := target.Gateway.(*nmi.NMIClient)
	if !ok || posture == nil {
		return "", errors.New("basis_theory card verification requires an armed NMI gateway posture")
	}
	client, err := clientFor(creds, creds.ReadOnly)
	if err != nil {
		return "", err
	}
	secKey := target.Secret
	if secKey == "" {
		secKey = posture.SecurityKey
	}
	dest := target.Destination
	if dest == "" {
		dest = posture.DirectPostURL
	}
	proxy := nmiproxy.New(t.log, client, nmiproxy.GatewayConfig{
		SecurityKey:   secKey,
		DirectPostURL: dest,
		Posture:       posture,
	}).WithSource(nmiproxy.Source{TokenIntentID: strings.TrimSpace(tokenIntentID)})
	return proxy.VerifyCard(ctx, orderRef)
}

func (t tokenCapture) ConvertTokenIntent(ctx context.Context, creds custodians.Credentials, req custodians.ConvertTokenIntentRequest) (custodians.StoredToken, error) {
	client, err := clientFor(creds, creds.ReadOnly)
	if err != nil {
		return custodians.StoredToken{}, err
	}
	token, err := client.ConvertTokenIntent(ctx, req.TokenIntentID, btint.ConvertOpts{
		ID:             req.ID,
		Container:      creds.Container,
		IdempotencyKey: req.IdempotencyKey,
		Metadata:       req.Metadata,
	})
	if err != nil {
		if btint.IsNotFound(err) {
			return custodians.StoredToken{}, custodians.ErrTokenIntentNotFound
		}
		return custodians.StoredToken{}, err
	}
	if req.ID != "" || creds.Container != "" {
		if err := validateStoredTokenOwnership(creds, req.ID, token); err != nil {
			return custodians.StoredToken{}, err
		}
	}
	return custodians.StoredToken{
		ID:          token.ID,
		Fingerprint: token.Fingerprint,
		Card:        btCardPtr(token.Card),
		Metadata:    token.Metadata,
	}, nil
}

func (c *Custodian) InspectTokenIntent(ctx context.Context, creds custodians.Credentials, tokenIntentID string) (custodians.InspectedTokenIntent, error) {
	return NewTokenCapture(c.deps.Log).InspectTokenIntent(ctx, creds, tokenIntentID)
}

func (c *Custodian) InspectStoredToken(ctx context.Context, creds custodians.Credentials, tokenID string) (custodians.StoredToken, error) {
	return NewTokenCapture(c.deps.Log).InspectStoredToken(ctx, creds, tokenID)
}

func (c *Custodian) VerifyCard(ctx context.Context, creds custodians.Credentials, target custodians.GatewayTarget, tokenIntentID, orderRef string) (string, error) {
	return NewTokenCapture(c.deps.Log).VerifyCard(ctx, creds, target, tokenIntentID, orderRef)
}

func (c *Custodian) ConvertTokenIntent(ctx context.Context, creds custodians.Credentials, req custodians.ConvertTokenIntentRequest) (custodians.StoredToken, error) {
	return NewTokenCapture(c.deps.Log).ConvertTokenIntent(ctx, creds, req)
}

type cardAccountUpdater struct {
	client                   *btint.Client
	token, tenant, container string
}

func (u cardAccountUpdater) Update(ctx context.Context, idempotencyKey string) (custodians.AccountUpdateResult, error) {
	res, err := u.client.UpdateCard(ctx, u.token, idempotencyKey)
	if errors.Is(err, btint.ErrProviderReadOnly) {
		return custodians.AccountUpdateResult{}, fmt.Errorf("%w: %w", custodians.ErrProviderReadOnly, err)
	}
	var apiErr *btint.APIError
	if errors.As(err, &apiErr) {
		switch status := apiErr.Status; {
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			return custodians.AccountUpdateResult{}, fmt.Errorf("%w: %w", custodians.ErrAccountUpdaterUnauthorized, err)
		case status == http.StatusRequestTimeout || status == http.StatusConflict || status == http.StatusTooManyRequests || status >= 500:
			// Retryable under the same key.
		case status >= 400:
			return custodians.AccountUpdateResult{}, fmt.Errorf("%w: %w", custodians.ErrAccountUpdateRefused, err)
		}
	}
	if err != nil {
		return custodians.AccountUpdateResult{}, err
	}
	code := strings.TrimSpace(res.ResultCode)
	out := custodians.AccountUpdateResult{
		ResultCode: code,
		NoUpdate:   code == btint.AUNoUpdate,
	}
	switch btint.ClassifyAccountUpdaterResult(code) {
	case btint.AUOutcomeUpdated:
		t := res.NewToken
		if t == nil || strings.TrimSpace(t.ID) == "" {
			return out, fmt.Errorf("%w: %s carries no token", custodians.ErrAccountUpdateRefused, code)
		}
		// The new token must stay inside the card's accepted custody, as a
		// converted one must before it is stored.
		if t.TenantID != u.tenant || t.Type != "card" || u.container != "" && (len(t.Containers) != 1 || t.Containers[0] != u.container) {
			return out, fmt.Errorf("%w: updated card is outside its accepted custody", custodians.ErrAccountUpdateRefused)
		}
		out.Card = btCard(t.Card)
		out.Fingerprint = t.Fingerprint
		out.MethodRef = t.ID
	case btint.AUOutcomeClosed:
		out.Advice = custodians.AdviceClosed
	case btint.AUOutcomeContactCardholder:
		out.Advice = custodians.AdviceContactCardholder
	}
	return out, nil
}

var (
	_ custodians.CredentialVerifier     = (*Custodian)(nil)
	_ custodians.AccountUpdaterProvider = (*Custodian)(nil)
	_ custodians.NetworkTokenProvider   = (*Custodian)(nil)
	_ custodians.ProxyChargerProvider   = (*Custodian)(nil)
	_ custodians.TokenCaptureAdapter    = (*Custodian)(nil)
)
