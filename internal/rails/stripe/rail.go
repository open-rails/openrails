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
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
)

const credentialProbeTimeout = 15 * time.Second

// Deps supplies the runtime collaborators used by the Stripe rail adapter.
type Deps struct {
	MerchantsFn     func() *merchants.Service
	RailConfigsFn   func() railresolve.Source
	StripeClients   *stripeapi.Factory
	StripeClientsFn func() *stripeapi.Factory
	Log             *slog.Logger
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

func (r *Rail) railConfigs() railresolve.Source {
	if r == nil || r.deps.RailConfigsFn == nil {
		return nil
	}
	return r.deps.RailConfigsFn()
}

func (r *Rail) stripeClients() *stripeapi.Factory {
	if r == nil {
		return nil
	}
	if r.deps.StripeClientsFn != nil {
		return r.deps.StripeClientsFn()
	}
	return r.deps.StripeClients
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
	if scope.Archived {
		return merchants.PSPScope{}, fmt.Errorf("Stripe PSP %s: %w: %w", scope.ID, railresolve.ErrPSPArchived, railresolve.ErrRailNotArmed)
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
	clients := r.stripeClients()
	if strings.TrimSpace(target.CardVault) != "" {
		return rails.PostureResult{
			Status:  clients.VerifyRawCardPosture(ctx, target.MerchantID.UUID(), target.ID, target.AccountID, secret),
			Check:   clients.RawCardPostureCheckFor(secret, target.AccountID),
			Tracked: true,
		}, nil
	}
	return rails.PostureResult{
		Status:  clients.VerifyPosture(ctx, target.MerchantID.UUID(), target.ID, target.AccountID, secret),
		Check:   clients.PostureCheckFor(secret, target.AccountID),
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
	if err := stripeAccountCheck(probeCtx, secretKey, req.Environment, req.AccountID, r.stripeClients()); err != nil {
		return false, err
	}
	if strings.TrimSpace(req.CardVault) != "" {
		if err := r.stripeClients().ProbeRawCardAccess(probeCtx, secretKey); err != nil {
			return false, err
		}
	}
	return true, nil
}

// stripeAccountCheck binds a candidate to the authenticating Stripe account and
// credential environment before publication. Account objects have no livemode;
// the authenticated balance read supplies that fact. Neither request mutates Stripe.
func stripeAccountCheck(ctx context.Context, key, environment, accountID string, clients *stripeapi.Factory) error {
	key = strings.TrimSpace(key)
	if environment != "test" && environment != "live" {
		return rails.CredentialsRejected(errors.New("invalid Stripe credential environment"))
	}
	if !strings.HasPrefix(key, "sk_"+environment+"_") && !strings.HasPrefix(key, "rk_"+environment+"_") {
		return rails.CredentialsRejected(errors.New("Stripe key does not match credential environment"))
	}
	client := clients.ReadOnlyClient(credentialProbeTimeout)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	read := func(path string, target any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, stripeapi.APIBase+path, nil)
		if err != nil {
			return rails.ProbeUnavailable(errors.New("build Stripe identity probe"))
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := client.Do(req)
		if err != nil {
			return rails.ProbeUnavailable(errors.New("Stripe identity verification unavailable"))
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return rails.CredentialsRejected(errors.New("Stripe identity verification denied"))
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return rails.ProbeUnavailable(fmt.Errorf("Stripe identity verification failed (%d)", resp.StatusCode))
		}
		const maxBody = 1 << 20
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
		if err != nil || len(body) > maxBody || json.Unmarshal(body, target) != nil {
			return rails.ProbeUnavailable(errors.New("invalid Stripe identity verification response"))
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
		return rails.CredentialsRejected(errors.New("Stripe credential account does not match declared account"))
	}
	var balance struct {
		Object   string `json:"object"`
		LiveMode *bool  `json:"livemode"`
	}
	if err := read("/v1/balance", &balance); err != nil {
		return err
	}
	if balance.Object != "balance" || balance.LiveMode == nil || *balance.LiveMode != (environment == "live") {
		return rails.CredentialsRejected(errors.New("Stripe credential environment does not match declared environment"))
	}
	return nil
}

var (
	_ rails.Rail                       = (*Rail)(nil)
	_ rails.PostureVerifier            = (*Rail)(nil)
	_ rails.CredentialProber           = (*Rail)(nil)
	_ rails.CatalogReaderProvider      = (*Rail)(nil)
	_ rails.ImportSourceProvider       = (*Rail)(nil)
	_ rails.WebhookIngestor            = (*Rail)(nil)
	_ rails.OrphanEventReplayer        = (*Rail)(nil)
	_ rails.BillingPortalProvider      = (*Rail)(nil)
	_ rails.WebhookRegistrationManager = (*Rail)(nil)
	_ rails.SubscriptionConverger      = (*Rail)(nil)
)
