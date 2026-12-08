package merchants

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shippingproviders"
)

// ShippingProviderConfigurations projects the merchant's Vault-backed external
// shipping provider documents without returning any secret credential values.
func (s *Service) ShippingProviderConfigurations(ctx context.Context, mid billing.MerchantID) ([]billing.ShippingProviderConfig, error) {
	if s == nil || s.config == nil {
		return []billing.ShippingProviderConfig{}, nil
	}
	set, err := s.config.Get(ctx, mid)
	if err != nil {
		return nil, err
	}
	out := make([]billing.ShippingProviderConfig, 0, len(set.ShippingProviders))
	for _, key := range set.ShippingProviderKeys() {
		doc := set.ShippingProviders[key]
		out = append(out, projectShippingProviderConfig(key, doc))
	}
	return out, nil
}

// ShippingProviderDocs returns the merchant's raw shipping provider documents
// (including secrets) for in-process routing by
// shippingproviders.MerchantShippingRouter.
func (s *Service) ShippingProviderDocs(ctx context.Context, mid billing.MerchantID) (map[string]shippingproviders.ProviderDoc, error) {
	if s == nil || s.config == nil {
		return nil, nil
	}
	set, err := s.config.Get(ctx, mid)
	if err != nil {
		return nil, err
	}
	if len(set.ShippingProviders) == 0 {
		return nil, nil
	}
	out := make(map[string]shippingproviders.ProviderDoc, len(set.ShippingProviders))
	for key, doc := range set.ShippingProviders {
		out[key] = shippingproviders.ProviderDoc{
			Key:         key,
			Kind:        doc.Value.Kind,
			Environment: doc.Value.Environment,
			Settings:    maps.Clone(doc.Value.Settings),
			Secrets:     maps.Clone(doc.Value.Secrets),
			Active:      doc.Value.Active,
			Archived:    doc.Value.Archived,
			Revision:    doc.Revision,
		}
	}
	return out, nil
}

func projectShippingProviderConfig(key string, doc merchantdocs.Doc[merchantdocs.ShippingProvider]) billing.ShippingProviderConfig {
	sp := doc.Value
	credentials := map[string]billing.PSPCredential{}
	if desc, ok := shippingproviders.GetDescriptor(sp.Kind); ok {
		for _, slot := range desc.Secrets {
			if slot.MerchantWritable {
				credentials[slot.Name] = billing.PSPCredential{
					Configured: strings.TrimSpace(sp.Secrets[slot.Name]) != "",
					Required:   slot.Required,
				}
			}
		}
	}
	settings := maps.Clone(sp.Settings)
	if settings == nil {
		settings = map[string]any{}
	}
	return billing.ShippingProviderConfig{
		Key:         key,
		Kind:        billing.ShippingProviderKind(sp.Kind),
		Environment: billing.Environment(sp.Environment),
		Settings:    settings,
		Credentials: credentials,
		Active:      sp.Active,
		Archived:    sp.Archived,
		Revision:    doc.Revision,
	}
}

// SetShippingProviderConfiguration creates or updates one merchant-owned
// external shipping provider document in Vault
// (<prefix>/merchants/<mid>/shipping_providers/<key>) with explicit CAS
// expected_revision, write-only credentials, immutable kind/environment
// identity, and single-active enforcement.
func (s *Service) SetShippingProviderConfiguration(ctx context.Context, mid billing.MerchantID, key string, request billing.SetShippingProviderParams) (billing.ShippingProviderConfig, error) {
	var zero billing.ShippingProviderConfig
	if s == nil || s.config == nil || !s.config.Writable() {
		return zero, ErrConfigReadOnly
	}
	if !merchantdocs.KeyShape.MatchString(key) {
		return zero, apperr.Invalidf("a valid shipping provider key is required (1-63 lowercase letters, digits, - or _)").WithParam("key")
	}
	if request.ExpectedRevision < 0 {
		return zero, apperr.Invalidf("expected_revision must not be negative").WithParam("expected_revision")
	}
	kind := shippingproviders.Normalize(string(request.Kind))
	desc, ok := shippingproviders.GetDescriptor(kind)
	if !ok {
		return zero, apperr.Invalidf("unsupported shipping provider kind %q", request.Kind).WithParam("kind")
	}
	env := strings.ToLower(strings.TrimSpace(string(request.Environment)))
	if env == "" {
		env = config.ClassLive
	}
	if !desc.SupportsEnvironment(env) {
		allowed := desc.Environments
		if len(allowed) == 0 {
			allowed = []string{"live", "test"}
		}
		return zero, apperr.Invalidf("environment must be one of %s", strings.Join(allowed, ", ")).WithParam("environment")
	}

	set, err := s.config.Reload(ctx, mid)
	if err != nil {
		return zero, err
	}
	docName := merchantdocs.ShippingProviderDoc(key)
	held, existed := set.ShippingProviders[key]
	currentRev := held.Revision
	if !existed {
		currentRev = set.RefusedRevisions[docName]
	}
	if currentRev != request.ExpectedRevision {
		return zero, RevisionMismatch("shipping_provider", request.ExpectedRevision, currentRev)
	}
	if existed && (held.Value.Kind != desc.Kind || held.Value.Environment != env) {
		return zero, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "shipping provider kind and environment are immutable; configure another key")
	}

	next := merchantdocs.ShippingProvider{
		Kind:        desc.Kind,
		Environment: env,
		Active:      held.Value.Active,
		Archived:    held.Value.Archived,
		Settings:    maps.Clone(held.Value.Settings),
		Secrets:     maps.Clone(held.Value.Secrets),
	}
	if request.Archived != nil {
		next.Archived = *request.Archived
		if next.Archived && request.Active == nil {
			next.Active = false
		}
	}
	if request.Active != nil {
		next.Active = *request.Active
	}
	if next.Archived && next.Active {
		return zero, apperr.Invalidf("an archived shipping provider cannot be active").WithParam("active")
	}
	if next.Active {
		for _, otherKey := range set.ShippingProviderKeys() {
			if otherKey == key {
				continue
			}
			other := set.ShippingProviders[otherKey].Value
			if !other.Archived && other.Active {
				return zero, apperr.New(http.StatusConflict, billing.CodeResourceConflict,
					"another shipping provider ("+otherKey+") is already active; deactivate or archive it before activating "+key)
			}
		}
	}
	if request.Settings != nil {
		next.Settings = maps.Clone(request.Settings)
	}
	if next.Secrets == nil {
		next.Secrets = map[string]string{}
	}
	for name, value := range request.Credentials {
		norm := strings.ToLower(strings.TrimSpace(name))
		slot, ok := desc.Secret(norm)
		if !ok || !slot.MerchantWritable || strings.TrimSpace(value) == "" {
			return zero, apperr.Invalidf("invalid shipping provider credential slot %q", name).WithParam("credentials")
		}
		next.Secrets[norm] = strings.TrimSpace(value)
	}
	if err := shippingproviders.ValidateEntry(shippingproviders.Entry{
		Key:         key,
		Kind:        next.Kind,
		Environment: next.Environment,
		Settings:    next.Settings,
		SecretKeys:  slices.Collect(maps.Keys(next.Secrets)),
		Active:      next.Active,
		Archived:    next.Archived,
	}); err != nil {
		return zero, apperr.Invalidf("%s", err.Error()).WithParam("settings")
	}
	if desc.ValidateSecrets != nil {
		if err := desc.ValidateSecrets(next.Environment, next.Secrets); err != nil {
			return zero, apperr.Invalidf("%s", err.Error()).WithParam("credentials")
		}
	}

	written, err := s.config.PutShippingProvider(ctx, mid, key, next, request.ExpectedRevision)
	if errors.Is(err, merchantdocs.ErrRevisionMismatch) {
		return zero, ErrRevisionMismatch
	}
	if err != nil {
		return zero, err
	}
	if why, rejected := written.Rejected[docName]; rejected {
		if refusedRev := written.RefusedRevisions[docName]; refusedRev > 0 {
			s.rollbackRejectedShippingProvider(ctx, mid, key, existed, held.Value, next, refusedRev)
		}
		return zero, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "shipping provider configuration could not be applied: "+why)
	}
	if doc, ok := written.ShippingProviders[key]; ok {
		return projectShippingProviderConfig(key, doc), nil
	}
	return zero, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "shipping provider configuration unavailable")
}

// rollbackRejectedShippingProvider performs a best-effort compensating write
// when SyncConfig refuses a freshly written Vault revision (for example on a
// concurrent single-active conflict), restoring the prior served document if
// one existed or deactivating the newly written document so Vault does not
// remain stranded in RefusedRevisions.
func (s *Service) rollbackRejectedShippingProvider(ctx context.Context, id billing.MerchantID, key string, existed bool, prior, attempted merchantdocs.ShippingProvider, refusedRev int64) {
	restore := prior
	if !existed {
		restore = merchantdocs.ShippingProvider{
			Kind:        attempted.Kind,
			Environment: attempted.Environment,
			Active:      false,
			Archived:    attempted.Archived,
			Settings:    maps.Clone(attempted.Settings),
			Secrets:     maps.Clone(attempted.Secrets),
		}
	}
	rbCtx, finish, err := s.config.BeginEdit(ctx, struct {
		RollbackShippingProvider string
		Revision                 int64
	}{key, refusedRev})
	if err != nil {
		if s.Log != nil {
			s.Log.WarnContext(ctx, "merchants: failed to begin rollback for rejected shipping provider write", "merchant_id", id.String(), "shipping_provider", key, "refused_revision", refusedRev, "err", err)
		}
		return
	}
	defer finish()
	if _, err := s.config.PutShippingProvider(rbCtx, id, key, restore, refusedRev); err != nil && s.Log != nil {
		s.Log.WarnContext(ctx, "merchants: failed to roll back rejected shipping provider write", "merchant_id", id.String(), "shipping_provider", key, "refused_revision", refusedRev, "err", err)
	}
}
