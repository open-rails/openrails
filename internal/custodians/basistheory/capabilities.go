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
	"github.com/open-rails/openrails/internal/db/models"
	btint "github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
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

// NewDetokenizingTransport constructs a Basis Theory detokenizing transport
// that supplies card placeholders and forwards requests through Basis Theory's
// ephemeral proxy. Shared by both merchant-owned Basis Theory vaults and the
// hosted platform vault.
func NewDetokenizingTransport(log *slog.Logger) func(context.Context, custodians.DetokenizingTransportOptions) (custodians.DetokenizingTransport, error) {
	logger := logx.Or(log)
	return func(ctx context.Context, opts custodians.DetokenizingTransportOptions) (custodians.DetokenizingTransport, error) {
		client, err := clientFor(opts.Credentials, opts.Credentials.ReadOnly)
		if err != nil {
			return nil, err
		}
		if opts.VerifyStored {
			tokenID := strings.TrimSpace(opts.Source.MethodRef)
			if tokenID == "" {
				return nil, custodians.ErrTokenNotFound
			}
			token, err := client.GetToken(ctx, tokenID)
			if err != nil {
				if btint.IsNotFound(err) {
					return nil, custodians.ErrTokenNotFound
				}
				return nil, err
			}
			if err := validateStoredTokenOwnership(opts.Credentials, tokenID, token); err != nil {
				return nil, err
			}
		}
		return &detokenizingTransport{client: client, log: logger}, nil
	}
}

// NewDetokenizingTransport implements custodians.DetokenizingTransportProvider.
func (c *Custodian) NewDetokenizingTransport(ctx context.Context, opts custodians.DetokenizingTransportOptions) (custodians.DetokenizingTransport, error) {
	var log *slog.Logger
	if c != nil {
		log = c.deps.Log
	}
	return NewDetokenizingTransport(log)(ctx, opts)
}

type detokenizingTransport struct {
	client *btint.Client
	log    *slog.Logger
}

const (
	viaPANProxy     = "pan_proxy"
	viaNetworkToken = "network_token"
)

func (t *detokenizingTransport) Placeholders(ctx context.Context, src custodians.ProxyChargeSource, customerInitiated bool) (custodians.CardPlaceholders, error) {
	if t == nil || t.client == nil {
		return custodians.CardPlaceholders{}, errors.New("basistheory: detokenizing transport not initialized")
	}
	via := strings.TrimSpace(src.ChargeVia)
	if via == "" {
		via = viaPANProxy
	}
	tokenID := strings.TrimSpace(src.MethodRef)
	intentID := strings.TrimSpace(src.TokenIntentID)
	switch via {
	case viaNetworkToken:
		ntID := strings.TrimSpace(src.NetworkTokenID)
		if ntID == "" {
			return custodians.CardPlaceholders{}, errors.New("basistheory: charge_via=network_token requires a network token id")
		}
		out := custodians.CardPlaceholders{
			Number:    fmt.Sprintf(`{{ network_token: %s | json: "$.data.number" }}`, ntID),
			ExpMMYY:   fmt.Sprintf(`{{ network_token: %s | json: "$.data" | card_exp: "MMYY" }}`, ntID),
			ExpMonth:  fmt.Sprintf(`{{ network_token: %s | json: "$.data.expiration_month" }}`, ntID),
			ExpYear:   fmt.Sprintf(`{{ network_token: %s | json: "$.data.expiration_year" }}`, ntID),
			TokenType: charge.TokenTypeNetworkToken,
		}
		if customerInitiated {
			cg, err := t.client.CreateCryptogram(ctx, ntID)
			if err != nil {
				return custodians.CardPlaceholders{}, err
			}
			if cg == nil || strings.TrimSpace(cg.Cryptogram) == "" {
				return custodians.CardPlaceholders{}, errors.New("basistheory: network-token CIT requires a cryptogram")
			}
			out.Cryptogram = strings.TrimSpace(cg.Cryptogram)
			out.ECI = strings.TrimSpace(cg.ECI)
		}
		return out, nil
	case viaPANProxy:
		switch {
		case intentID != "":
			if !customerInitiated {
				return custodians.CardPlaceholders{}, errors.New("basistheory: token intents are purchase CIT sources; MITs charge the stored token")
			}
			return custodians.CardPlaceholders{
				Number:    fmt.Sprintf(`{{ token_intent: %s | json: "$.data.number" }}`, intentID),
				ExpMMYY:   fmt.Sprintf(`{{ token_intent: %s | json: "$.data" | card_exp: "MMYY" }}`, intentID),
				ExpMonth:  fmt.Sprintf(`{{ token_intent: %s | json: "$.data.expiration_month" }}`, intentID),
				ExpYear:   fmt.Sprintf(`{{ token_intent: %s | json: "$.data.expiration_year" }}`, intentID),
				CVC:       fmt.Sprintf(`{{ token_intent: %s | json: "$.data.cvc" }}`, intentID),
				TokenType: charge.TokenTypePANViaProxy,
			}, nil
		case tokenID != "":
			return custodians.CardPlaceholders{
				Number:    fmt.Sprintf(`{{ token: %s | json: "$.data.number" }}`, tokenID),
				ExpMMYY:   fmt.Sprintf(`{{ token: %s | json: "$.data" | card_exp: "MMYY" }}`, tokenID),
				ExpMonth:  fmt.Sprintf(`{{ token: %s | json: "$.data.expiration_month" }}`, tokenID),
				ExpYear:   fmt.Sprintf(`{{ token: %s | json: "$.data.expiration_year" }}`, tokenID),
				TokenType: charge.TokenTypePANViaProxy,
			}, nil
		default:
			return custodians.CardPlaceholders{}, errors.New("basistheory: charge source requires a token or token intent id")
		}
	default:
		return custodians.CardPlaceholders{}, fmt.Errorf("basistheory: unknown charge_via %q", src.ChargeVia)
	}
}

func (t *detokenizingTransport) FallbackPAN(err error) bool {
	if err == nil || btint.IsTransportAmbiguous(err) || errors.Is(err, btint.ErrProviderReadOnly) {
		return false
	}
	if _, ok := btint.IsBTProxyError(err); ok {
		return true
	}
	var apiErr *btint.APIError
	return errors.As(err, &apiErr)
}

func (t *detokenizingTransport) IsPreForwardError(err error) bool {
	if err == nil || btint.IsTransportAmbiguous(err) {
		return false
	}
	_, ok := btint.IsBTProxyError(err)
	return ok
}

func (t *detokenizingTransport) ForwardForm(ctx context.Context, req custodians.DetokenizedRequest) (custodians.DetokenizedResponse, error) {
	if t == nil || t.client == nil {
		return custodians.DetokenizedResponse{}, errors.New("basistheory: detokenizing transport not initialized")
	}
	res, err := t.client.ProxyFormWithHeaders(ctx, req.DestinationURL, req.Headers, req.Form)
	if err != nil {
		return custodians.DetokenizedResponse{}, err
	}
	return custodians.DetokenizedResponse{
		StatusCode: res.DestinationStatus,
		Body:       res.Body,
	}, nil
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
	_ custodians.CredentialVerifier            = (*Custodian)(nil)
	_ custodians.AccountUpdaterProvider        = (*Custodian)(nil)
	_ custodians.NetworkTokenProvider          = (*Custodian)(nil)
	_ custodians.DetokenizingTransportProvider = (*Custodian)(nil)
	_ custodians.TokenCaptureAdapter           = (*Custodian)(nil)
)
