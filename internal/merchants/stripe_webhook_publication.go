package merchants

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/secretset"
)

// StripeWebhookCredentialState is private operator state, never a public DTO.
type StripeWebhookCredentialState struct {
	SecretKey, CurrentSecret, EndpointID string
	HasRetiringSecret                    bool
	Writable                             bool
}

// managedWebhookPublicationKey marks PutPSP writes issued by
// StripeWebhookPublication so RecordConfigWrite preserves the managed
// webhook_endpoint_id binding instead of treating the rollover as an
// operator-supplied secret rotation.
type managedWebhookPublicationKey struct{}

func withManagedWebhookPublication(ctx context.Context) context.Context {
	return context.WithValue(ctx, managedWebhookPublicationKey{}, true)
}

func isManagedWebhookPublication(ctx context.Context) bool {
	v, _ := ctx.Value(managedWebhookPublicationKey{}).(bool)
	return v
}

// StripeWebhookPublication writes a provider-created webhook signing secret
// into one Stripe PSP's document, at the revision it loaded. Each reconcile
// pass owns one instance.
type StripeWebhookPublication struct {
	service  *Service
	merchant billing.MerchantID
	pspID    uuid.UUID
	scope    PSPScope
	loaded   bool
}

func (s *Service) StripeWebhookPublication(id billing.MerchantID, pspID uuid.UUID) *StripeWebhookPublication {
	return &StripeWebhookPublication{service: s, merchant: id, pspID: pspID}
}

// Load reads the PSP's endpoint binding from PostgreSQL, not the identity
// cache: a replica may have cached it while another pass was publishing, and
// a stale binding would send this pass to create an endpoint again.
func (p *StripeWebhookPublication) Load(ctx context.Context) (StripeWebhookCredentialState, error) {
	j, err := p.service.load(ctx, p.merchant)
	if err != nil {
		return StripeWebhookCredentialState{}, err
	}
	scope, ok := j.byID(p.pspID)
	if !ok || scope.Archived || scope.Rail != string(models.RailStripe) {
		return StripeWebhookCredentialState{}, ErrPSPNotFound
	}
	p.scope, p.loaded = scope, true
	creds := p.service.stripeCredentials(scope)
	summary := creds.WebhookSigningRing.Summary(creds.Now)
	return StripeWebhookCredentialState{
		SecretKey: creds.SecretKey, CurrentSecret: creds.WebhookSigningSecret, HasRetiringSecret: len(summary.Retiring) > 0,
		EndpointID: scope.WebhookEndpointID, Writable: p.service.config.Writable() && scope.Revision > 0,
	}, nil
}

// Revision is the revision of the PSP's document the pass loaded or last
// wrote; false before Load.
func (p *StripeWebhookPublication) Revision() (int64, bool) {
	return p.scope.Revision, p.loaded
}

// Publish writes the signing secret of the endpoint the provider created; the
// outgoing secret keeps verifying for managedEndpointOverlap.
func (p *StripeWebhookPublication) Publish(ctx context.Context, endpoint, secret string) error {
	endpoint, secret = strings.TrimSpace(endpoint), strings.TrimSpace(secret)
	if !p.loaded || endpoint == "" || secret == "" {
		return fmt.Errorf("managed webhook publication requires qualified endpoint and signing secret")
	}
	if err := validateCredentialValue("stripe", "webhook_signing_secret", secret); err != nil {
		return fmt.Errorf("managed webhook signing secret: %w", err)
	}
	return p.write(ctx, endpoint, func(next *merchantdocs.PSP) error {
		now := p.service.now()
		ring := resolveWebhookRing(*next, now)
		if ring == nil {
			ring = &secretset.Ring{}
		}
		current := strings.TrimSpace(next.Secrets["webhook_signing_secret"])
		grace := time.Duration(0)
		if current != "" && current != secret {
			grace = managedEndpointOverlap
		}
		if current != secret || ring.Current == nil {
			if _, err := ring.Rotate(secret, now, grace); err != nil {
				return err
			}
		} else {
			ring.Prune(now)
		}
		next.WebhookSecretRing = ring
		next.Secrets["webhook_signing_secret"] = secret
		return nil
	})
}

// RetireOverlap is called only after qualified provider endpoint retirement:
// all retiring signing secrets stop verifying.
func (p *StripeWebhookPublication) RetireOverlap(ctx context.Context) error {
	if !p.loaded || p.scope.WebhookEndpointID == "" {
		return fmt.Errorf("managed webhook retirement requires published endpoint identity")
	}
	return p.write(ctx, p.scope.WebhookEndpointID, func(next *merchantdocs.PSP) error {
		if next.WebhookSecretRing != nil {
			next.WebhookSecretRing.Retiring = nil
			if next.WebhookSecretRing.IsEmpty() {
				next.WebhookSecretRing = nil
			}
		}
		return nil
	})
}

func (p *StripeWebhookPublication) write(ctx context.Context, endpoint string, change func(*merchantdocs.PSP) error) error {
	s := p.service
	if !s.config.Writable() {
		return ErrConfigReadOnly
	}
	// OpenRails' own reconciliation writes the secret, admitted as such: no
	// person or credential asked for it.
	ctx = withManagedWebhookPublication(merchantdocs.WithAutonomousWrites(ctx, "reconciliation"))
	// Shared with PSP edits and held alone by a deletion: a PSP deleted since
	// the load has no row, and its document is not written again.
	unlock, err := s.database.LockMerchantConfiguration(ctx, p.merchant, true)
	if err != nil {
		return err
	}
	defer unlock()
	if _, ok, err := s.pspRowByID(ctx, p.merchant, p.pspID); err != nil {
		return err
	} else if !ok {
		return ErrRevisionMismatch
	}
	set, err := s.config.Get(ctx, p.merchant)
	if err != nil {
		return err
	}
	held, ok := set.PSPs[strings.ToLower(p.scope.Key)]
	if !ok || held.Revision != p.scope.Revision || held.Value.Archived || PspID(held.Value.Rail, held.Value.Environment, held.Value.AccountID) != p.pspID {
		return ErrRevisionMismatch
	}
	next := clonePSP(held.Value)
	if next.Secrets == nil {
		next.Secrets = map[string]string{}
	}
	if err := change(&next); err != nil {
		return err
	}
	if len(next.Settings) == 0 {
		next.Settings = nil
	}
	if _, err := s.config.PutPSP(ctx, p.merchant, p.scope.Key, next, held.Revision); err != nil {
		return err
	}
	if err := s.database.RunInMerchantConn(merchant.WithID(ctx, p.merchant), func(ctx context.Context) error {
		return s.database.Gen(ctx).SetPSPWebhookEndpoint(ctx, gen.SetPSPWebhookEndpointParams{MerchantID: p.merchant.UUID(), ID: p.scope.ID, EndpointID: &endpoint})
	}); err != nil {
		return err
	}
	s.InvalidateCache(p.merchant)
	scope, ok, err := s.PSPScopeByID(ctx, p.merchant, p.scope.ID)
	if err == nil && ok {
		p.scope = scope
	}
	return err
}
