package stripe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

// WebhookDigest is what a Stripe PSP's managed endpoint is settled at: the
// pinned API version, the handled events, its URL, the database managing it
// (booktag.Database) and the revision of the PSP's document. A pass whose
// digest is no longer current runs again, and a boot whose digest differs
// from the one a PSP was settled at, a copy's among them, reconciles it.
func WebhookDigest(cfg *billing.Config, database, accountID, environment string, revision int64) string {
	u, _, _ := PublicStripeWebhookURL(cfg, accountID)
	events := slices.Sorted(slices.Values(HandledStripeEventTypes))
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\n%s\n%s\n%s\n%s\n%d", stripeapi.APIVersion, strings.Join(events, ","), u, database, environment, revision))
	return hex.EncodeToString(sum[:])
}

// WebhookDigest implements rails.WebhookRegistrationManager.
func (r *Rail) WebhookDigest(cfg *billing.Config, database, accountID, environment string, revision int64) string {
	return WebhookDigest(cfg, database, accountID, environment, revision)
}

// ReconcileManagedWebhook implements rails.WebhookRegistrationManager.
func (r *Rail) ReconcileManagedWebhook(ctx context.Context, p rails.ManagedWebhookParams) (rails.ManagedWebhookResult, error) {
	svc := r.merchants()
	if svc == nil {
		return rails.ManagedWebhookResult{}, errors.New("merchant configuration is not wired")
	}
	publication := svc.StripeWebhookPublication(p.MerchantID, p.PSPID)
	posture := controls.Posture{Mode: controls.Full}
	if p.WritesLimited {
		posture = controls.Posture{Mode: controls.Limited, Reason: p.WritesLimitedReason}
	}
	res, err := ReconcileManagedStripeWebhook(ctx, logx.Or(r.deps.Log), ManagedStripeWebhookParams{
		Publication:         publication,
		StripeClients:       r.stripeClients(),
		Config:              p.Config,
		SecretStore:         svc.Secrets(),
		MerchantID:          p.MerchantID,
		ProviderEnvironment: p.ProviderEnvironment,
		PspID:               p.AccountID,
		EnabledEvents:       HandledStripeEventTypes,
		Database:            p.Database,
		Posture:             posture,
		Now:                 p.Now,
		AllowRetire:         p.AllowRetire,
		RetireOverlap:       p.RetireOverlap,
		ReplicaPublicURLs:   p.ReplicaPublicURLs,
	})
	if err != nil {
		return rails.ManagedWebhookResult{}, err
	}
	foreign := make([]rails.ForeignWebhookEndpoint, len(res.Result.Foreign))
	for i, f := range res.Result.Foreign {
		foreign[i] = rails.ForeignWebhookEndpoint{ID: f.ID, URL: f.URL, Database: f.Database}
	}
	pending := make([]rails.SupersededWebhookEndpoint, len(res.RetirePending))
	for i, s := range res.RetirePending {
		pending[i] = rails.SupersededWebhookEndpoint{ID: s.ID, APIVersion: s.APIVersion, Since: s.Since, RetireAfter: s.RetireAfter}
	}
	rev, loaded := publication.Revision()
	return rails.ManagedWebhookResult{
		Action:           string(res.Result.Action),
		EndpointID:       res.Result.EndpointID,
		Foreign:          foreign,
		Skipped:          res.Skipped,
		SkipReason:       res.SkipReason,
		SecretName:       res.SecretName,
		WebhookURL:       res.WebhookURL,
		Retired:          res.Retired,
		RetirePending:    pending,
		OperatorAction:   res.OperatorAction,
		DocumentRevision: rev,
		DocumentLoaded:   loaded,
	}, nil
}

type ManagedStripeWebhookParams struct {
	Publication *merchants.StripeWebhookPublication

	StripeClients       *stripeapi.Factory
	Config              *billing.Config
	SecretStore         merchants.MerchantSecretReader
	MerchantID          billing.MerchantID
	ProviderEnvironment string
	PspID               string
	SecretKey           string
	EnabledEvents       []string
	// Database is this database's digest (booktag.Database).
	Database string
	// Posture is the merchant's write posture: below full the pass writes
	// nothing.
	Posture controls.Posture
	// Now overrides the rollover clock (tests). Zero = time.Now().
	Now time.Time
	// AllowRetire lets this pass DELETE endpoints that a successor replaced
	// longer ago than RetireOverlap. False (the default, and what the kill
	// switch produces) means the pass is purely additive.
	AllowRetire bool
	// RetireOverlap overrides WebhookRolloverOverlap.
	RetireOverlap time.Duration
	// ReplicaPublicURLs are the live replicas' public URLs: an endpoint
	// registered at any of their callbacks is kept, so replicas of hosts with
	// different public URLs never move it back and forth.
	ReplicaPublicURLs []string
}

type ManagedStripeWebhookResult struct {
	Result     WebhookReconcileResult
	Skipped    bool
	SkipReason string
	SecretName string
	WebhookURL string
	// Retired are superseded endpoints this pass deleted (AllowRetire only).
	Retired []string
	// RetirePending are superseded endpoints still inside their overlap window,
	// or held because retirement was not allowed.
	RetirePending []SupersededEndpoint
	// OperatorAction is a non-empty human sentence when the pass needs a person:
	// a rollover is in flight, or the endpoint budget is exhausted.
	OperatorAction string
}

// PublicStripeWebhookURL builds the canonical account-specific callback URL.
// Embedded and standalone hosts publish the same path under their public billing
// mount. The account resolves the merchant; a slug is never callback authority.
func PublicStripeWebhookURL(cfg *billing.Config, accountID string) (string, bool, error) {
	base := ""
	if cfg != nil {
		base = strings.TrimSpace(cfg.PublicURL)
	}
	if base == "" {
		return "", false, nil
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return "", false, fmt.Errorf("Stripe webhook account_id is required")
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", false, fmt.Errorf("invalid public_url %q", base)
	}
	// #SEC-21: Stripe must be able to REACH this endpoint, so it has to be a
	// public https host. The routability rule is the shared outbound policy —
	// the local check here used to miss 169.254/16 and 100.64/10.
	if u.Scheme != "https" {
		return "", false, nil
	}
	if err := (httpx.Policy{}).ValidateURL(base); err != nil {
		return "", false, nil
	}
	parts := []string{"v1", "webhooks", "stripe", accountID}
	out, err := url.JoinPath(strings.TrimRight(base, "/"), parts...)
	if err != nil {
		return "", false, err
	}
	return out, true, nil
}

// replicaWebhookURLs are the Stripe callbacks of accountID at each public URL.
func replicaWebhookURLs(publicURLs []string, accountID string) []string {
	var out []string
	for _, base := range publicURLs {
		if u, ok, err := PublicStripeWebhookURL(&billing.Config{PublicURL: base}, accountID); err == nil && ok {
			out = append(out, u)
		}
	}
	return out
}

func ReconcileManagedStripeWebhook(ctx context.Context, logger *slog.Logger, p ManagedStripeWebhookParams) (ManagedStripeWebhookResult, error) {
	if p.Posture.Limited() {
		return ManagedStripeWebhookResult{Skipped: true, SkipReason: "provider writes held: " + p.Posture.Reason}, nil
	}
	webhookURL, ok, err := PublicStripeWebhookURL(p.Config, p.PspID)
	if err != nil {
		return ManagedStripeWebhookResult{}, err
	}
	if !ok {
		return ManagedStripeWebhookResult{Skipped: true, SkipReason: "public webhook url not configured"}, nil
	}

	secretKey := strings.TrimSpace(p.SecretKey)
	var secretName, currentSecret, endpointID string
	haveSecret, hasRetiringSecret, writable := false, false, false
	if p.Publication != nil {
		state, err := p.Publication.Load(ctx)
		if err != nil {
			return ManagedStripeWebhookResult{}, err
		}
		secretKey, currentSecret, endpointID, writable = state.SecretKey, state.CurrentSecret, state.EndpointID, state.Writable
		haveSecret = currentSecret != ""
		hasRetiringSecret = state.HasRetiringSecret
		secretName, err = merchants.PSPSecretName("stripe", p.ProviderEnvironment, p.PspID, "webhook_signing_secret")
		if err != nil {
			return ManagedStripeWebhookResult{}, err
		}
	} else if p.SecretStore != nil && !p.MerchantID.IsZero() {
		// Read-only host snapshots do not publish generated secrets. Every managed
		// mutation requires account-bound publication, never direct backend writes.
		var err error
		secretName, err = merchants.PSPSecretName("stripe", p.ProviderEnvironment, p.PspID, "webhook_signing_secret")
		if err != nil {
			return ManagedStripeWebhookResult{}, err
		}
		sec, err := p.SecretStore.Get(ctx, p.MerchantID, secretName)
		if err != nil && !errors.Is(err, merchants.ErrSecretNotFound) {
			return ManagedStripeWebhookResult{}, err
		}
		currentSecret = sec.Value
		haveSecret = currentSecret != ""
		if secretKey == "" {
			name, err := merchants.PSPSecretName("stripe", p.ProviderEnvironment, p.PspID, "secret_key")
			if err != nil {
				return ManagedStripeWebhookResult{}, err
			}
			sec, err = p.SecretStore.Get(ctx, p.MerchantID, name)
			if err != nil && !errors.Is(err, merchants.ErrSecretNotFound) {
				return ManagedStripeWebhookResult{}, err
			}
			secretKey = sec.Value
		}
	}

	if secretKey == "" {
		return ManagedStripeWebhookResult{Skipped: true, SkipReason: "stripe secret key not configured", WebhookURL: webhookURL, SecretName: secretName}, nil
	}

	// Provider-created signing secrets require durable writable custody. A
	// host-declared secret remains usable through a read-only backend.
	cannotPersist := !writable
	if cannotPersist && !haveSecret {
		return ManagedStripeWebhookResult{}, fmt.Errorf("credential backend cannot retain generated webhook secret: declare webhook_signing_secret and register endpoint %s out-of-band", webhookURL)
	}

	rails := railresolve.FixedSet{"stripe": &config.ResolvedPSP{Rail: models.RailStripe, Stripe: &config.StripeRailConfig{SecretKey: secretKey}}}
	svc := &StripeCatalogService{StripeClients: p.StripeClients, Rails: rails, Log: logger}
	var publish func(context.Context, string, string) error
	if writable {
		publish = p.Publication.Publish
	}
	res, err := svc.ReconcileWebhookEndpoint(ctx, DesiredWebhookEndpoint{
		PublishedEndpointID:      endpointID,
		RequirePublishedIdentity: writable || endpointID != "",
		PublishSecret:            publish,

		URL:           webhookURL,
		Database:      p.Database,
		AcceptURLs:    replicaWebhookURLs(p.ReplicaPublicURLs, p.PspID),
		EnabledEvents: p.EnabledEvents,
		HaveSecret:    haveSecret,
		ForbidCreate:  cannotPersist || hasRetiringSecret,
		Now:           p.Now,
		RetireOverlap: p.RetireOverlap,
	})
	if err == nil && res.Action == WebhookForeign {
		return ManagedStripeWebhookResult{Result: res, SecretName: secretName, WebhookURL: webhookURL}, nil
	}
	if errors.Is(err, ErrWebhookCreateForbidden) && cannotPersist {
		// The operator registers the endpoint; until then it is theirs to do,
		// not a failing pass.
		return ManagedStripeWebhookResult{
			SecretName: secretName, WebhookURL: webhookURL,
			OperatorAction: fmt.Sprintf("register the Stripe webhook endpoint %s at api_version %s in the Dashboard and declare its signing secret as webhook_signing_secret: this configuration cannot keep a secret OpenRails creates", webhookURL, stripeapi.APIVersion),
		}, nil
	}
	if errors.Is(err, ErrWebhookCreateForbidden) {
		return ManagedStripeWebhookResult{}, fmt.Errorf("credential backend cannot retain generated webhook secret for endpoint %s: register it out-of-band and declare webhook_signing_secret: %w", webhookURL, err)
	}
	if errors.Is(err, ErrWebhookEndpointBudgetExhausted) {
		return ManagedStripeWebhookResult{
			SecretName: secretName, WebhookURL: webhookURL,
			OperatorAction: fmt.Sprintf("stripe webhook endpoint %s could not roll over: %v — retire the superseded endpoints (they still deliver) before the account reaches Stripe's per-account limit", webhookURL, err),
		}, nil
	}
	if err != nil {
		return ManagedStripeWebhookResult{}, err
	}
	out := ManagedStripeWebhookResult{
		Result: res, SecretName: secretName, WebhookURL: webhookURL,
	}

	out.RetirePending = res.Legacy
	if len(res.Legacy) == 0 {
		if p.AllowRetire && writable && hasRetiringSecret && !res.UnqualifiedPredecessors && res.EndpointID == endpointID {
			if err := p.Publication.RetireOverlap(ctx); err != nil {
				return out, err
			}
		}
		return out, nil
	}
	if !p.AllowRetire {
		out.OperatorAction = supersededOperatorAction(webhookURL, res.Legacy, "the destructive-action kill switch is off, so nothing will be deleted automatically")
		return out, nil
	}
	ret, rerr := svc.RetireSupersededWebhookEndpoints(ctx, RetireSupersededParams{Database: p.Database, Now: p.Now, Overlap: p.RetireOverlap})
	out.Retired, out.RetirePending = ret.Retired, ret.Pending
	if rerr != nil {
		out.OperatorAction = supersededOperatorAction(webhookURL, res.Legacy, rerr.Error())
		return out, nil
	}
	if len(out.Retired) > 0 && len(out.RetirePending) == 0 && writable && !res.UnqualifiedPredecessors {
		if err := p.Publication.RetireOverlap(ctx); err != nil {
			return out, fmt.Errorf("retire published stripe webhook overlap: %w", err)
		}
	}

	if len(out.RetirePending) > 0 {
		out.OperatorAction = supersededOperatorAction(webhookURL, out.RetirePending, "still inside the delivery-overlap window")
	}
	return out, nil
}

func supersededOperatorAction(webhookURL string, legacy []SupersededEndpoint, why string) string {
	ids := make([]string, 0, len(legacy))
	for _, l := range legacy {
		ids = append(ids, fmt.Sprintf("%s (api_version %s, superseded %s, retireable after %s)",
			l.ID, l.APIVersion, l.Since.Format(time.RFC3339), l.RetireAfter.Format(time.RFC3339)))
	}
	return fmt.Sprintf("stripe webhook endpoint %s rolled over to api_version %s; %d superseded endpoint(s) are STILL ENABLED and still delivering: %s — %s",
		webhookURL, stripeapi.APIVersion, len(legacy), strings.Join(ids, "; "), why)
}
