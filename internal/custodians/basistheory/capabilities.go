package basistheory

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
	btint "github.com/open-rails/openrails/internal/integrations/basistheory"
)

const testBaseURL = "https://api.test.basistheory.com"

func baseURLFor(creds custodians.Credentials) string {
	if u := strings.TrimSpace(creds.DeploymentURL); u != "" {
		return u
	}
	if strings.EqualFold(strings.TrimSpace(creds.Environment), "test") {
		return testBaseURL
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
		card := models.Card{}
		if c := t.Card; c != nil {
			card = models.ParseCard(c.Brand, c.Last4, "")
			if c.ExpirationMonth >= 1 && c.ExpirationMonth <= 12 && c.ExpirationYear >= 2000 {
				card.ExpMonth, card.ExpYear = c.ExpirationMonth, c.ExpirationYear
			}
		}
		out.Card = card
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
)
