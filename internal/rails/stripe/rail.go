// Package stripe implements the Stripe payment rail adapter and its runtime
// capabilities.
package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/rails"
)

const credentialProbeTimeout = 15 * time.Second

// Deps supplies the runtime collaborators used by the Stripe rail adapter.
type Deps struct {
	MerchantsFn   func() *merchants.Service
	StripeClients *stripeapi.Factory
	DispatcherFn  func() *webhooks.WebhookDispatcher
	Log           *slog.Logger
}

// Rail is the concrete Stripe payment rail adapter.
type Rail struct {
	rails.StaticRail
	deps Deps
}

// New constructs the Stripe rail adapter.
func New(deps Deps) *Rail {
	return &Rail{
		StaticRail: rails.StaticRailFor(models.RailStripe),
		deps:       deps,
	}
}

func (r *Rail) merchants() *merchants.Service {
	if r == nil || r.deps.MerchantsFn == nil {
		return nil
	}
	return r.deps.MerchantsFn()
}

func (r *Rail) dispatcher() *webhooks.WebhookDispatcher {
	if r == nil || r.deps.DispatcherFn == nil {
		return nil
	}
	return r.deps.DispatcherFn()
}

func (r *Rail) resolveScope(ctx context.Context, target rails.PSPTarget) (merchants.PSPScope, error) {
	svc := r.merchants()
	if svc == nil {
		return merchants.PSPScope{}, errors.New("merchant configuration is not wired")
	}
	scope, ok, err := svc.PSPScopeByID(ctx, target.MerchantID, target.ID)
	if err != nil {
		return merchants.PSPScope{}, err
	}
	if !ok {
		return merchants.PSPScope{
			ID:          target.ID,
			Key:         target.Key,
			Rail:        string(target.Rail),
			Environment: target.Environment,
			AccountID:   target.AccountID,
			Declared:    target.Declared,
			Settings:    target.Settings,
		}, nil
	}
	return scope, nil
}

func (r *Rail) pspSecret(ctx context.Context, target rails.PSPTarget, key string) (string, error) {
	svc := r.merchants()
	if svc == nil {
		return "", errors.New("merchant configuration is not wired")
	}
	scope, err := r.resolveScope(ctx, target)
	if err != nil {
		return "", err
	}
	ref, err := scope.SecretRef(key)
	if err != nil {
		return "", err
	}
	sec, err := merchants.ReadSecretRef(ctx, svc.Secrets(), target.MerchantID, ref)
	if err != nil {
		return "", err
	}
	if value := strings.TrimSpace(sec.Value); value != "" {
		return value, nil
	}
	return "", merchants.ErrSecretNotFound
}

// VerifiesPosture reports true: every Stripe key is proven at load.
func (r *Rail) VerifiesPosture(string) bool { return true }

// ProbeWrites reports false: Stripe posture checks are read-only.
func (r *Rail) ProbeWrites(string) bool { return false }

// VerifyPosture proves a Stripe PSP's secret_key against its declared account
// and environment.
func (r *Rail) VerifyPosture(ctx context.Context, target rails.PSPTarget) (rails.PostureResult, error) {
	secret, err := r.pspSecret(ctx, target, "secret_key")
	if errors.Is(err, merchants.ErrSecretNotFound) && target.Declared {
		name, _ := merchants.PSPSecretName(string(target.Rail), target.Environment, target.AccountID, "secret_key")
		err = psphold.Missing(target.MerchantID.UUID(), target.ID, target.Key, string(target.Rail), name)
	}
	if err != nil {
		return rails.PostureResult{CredentialsUnavailable: true}, err
	}
	return rails.PostureResult{
		Status:  r.deps.StripeClients.VerifyPosture(ctx, target.MerchantID.UUID(), target.ID, target.AccountID, secret),
		Check:   r.deps.StripeClients.PostureCheckFor(secret, target.AccountID),
		Tracked: true,
	}, nil
}

// CheckHeld reports whether the Stripe PSP's secret_key is missing or unreadable.
func (r *Rail) CheckHeld(ctx context.Context, target rails.PSPTarget) (bool, error) {
	if _, err := r.pspSecret(ctx, target, "secret_key"); err != nil {
		if errors.Is(err, merchants.ErrSecretNotFound) {
			return true, nil
		}
		return true, err
	}
	return false, nil
}

// ProbeCredentials verifies a candidate Stripe secret_key against the declared
// account and environment using read-only /v1/account and /v1/balance calls.
func (r *Rail) ProbeCredentials(ctx context.Context, req rails.CredentialProbeRequest) (bool, error) {
	secretKey := strings.TrimSpace(req.Secrets["secret_key"])
	if secretKey == "" {
		return false, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, credentialProbeTimeout)
	defer cancel()
	if err := stripeAccountCheck(probeCtx, secretKey, req.Environment, req.AccountID, r.deps.StripeClients); err != nil {
		return false, err
	}
	return true, nil
}

// stripeAccountCheck binds a candidate to the authenticating Stripe account and
// credential environment before publication. Account objects have no livemode;
// the authenticated balance read supplies that fact. Neither request mutates Stripe.
func stripeAccountCheck(ctx context.Context, key, environment, accountID string, clients *stripeapi.Factory) error {
	key = strings.TrimSpace(key)
	if environment != "test" && environment != "live" {
		return fmt.Errorf("%w: invalid Stripe credential environment", rails.ErrCredentialsRejected)
	}
	if !strings.HasPrefix(key, "sk_"+environment+"_") && !strings.HasPrefix(key, "rk_"+environment+"_") {
		return fmt.Errorf("%w: Stripe key does not match credential environment", rails.ErrCredentialsRejected)
	}
	client := clients.ReadOnlyClient(credentialProbeTimeout)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	read := func(path string, target any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.stripe.com"+path, nil)
		if err != nil {
			return fmt.Errorf("%w: build Stripe identity probe", rails.ErrProbeUnavailable)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("%w: Stripe identity verification unavailable", rails.ErrProbeUnavailable)
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return fmt.Errorf("%w: Stripe identity verification denied", rails.ErrCredentialsRejected)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("%w: Stripe identity verification failed (%d)", rails.ErrProbeUnavailable, resp.StatusCode)
		}
		const maxBody = 1 << 20
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
		if err != nil || len(body) > maxBody || json.Unmarshal(body, target) != nil {
			return fmt.Errorf("%w: invalid Stripe identity verification response", rails.ErrProbeUnavailable)
		}
		return nil
	}
	var account struct {
		ID     string `json:"id"`
		Object string `json:"object"`
	}
	if err := read("/v1/account", &account); err != nil {
		return err
	}
	if account.Object != "account" || account.ID != accountID || !strings.HasPrefix(account.ID, "acct_") {
		return fmt.Errorf("%w: Stripe credential account does not match declared account", rails.ErrCredentialsRejected)
	}
	var balance struct {
		Object   string `json:"object"`
		LiveMode *bool  `json:"livemode"`
	}
	if err := read("/v1/balance", &balance); err != nil {
		return err
	}
	if balance.Object != "balance" || balance.LiveMode == nil || *balance.LiveMode != (environment == "live") {
		return fmt.Errorf("%w: Stripe credential environment does not match declared environment", rails.ErrCredentialsRejected)
	}
	return nil
}

var (
	_ rails.Rail                  = (*Rail)(nil)
	_ rails.PostureVerifier       = (*Rail)(nil)
	_ rails.CredentialProber      = (*Rail)(nil)
	_ rails.CatalogReaderProvider = (*Rail)(nil)
	_ rails.ImportSourceProvider  = (*Rail)(nil)
	_ rails.WebhookIngestor       = (*Rail)(nil)
	_ rails.OrphanEventReplayer   = (*Rail)(nil)
)
