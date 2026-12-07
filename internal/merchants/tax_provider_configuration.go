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
	"github.com/open-rails/openrails/internal/taxproviders"
)

// TaxProviderConfigurations projects the merchant's Vault-backed external tax
// provider documents without returning any secret credential values.
func (s *Service) TaxProviderConfigurations(ctx context.Context, mid billing.MerchantID) ([]billing.TaxProviderConfig, error) {
	if s == nil || s.config == nil {
		return []billing.TaxProviderConfig{}, nil
	}
	set, err := s.config.Get(ctx, mid)
	if err != nil {
		return nil, err
	}
	out := make([]billing.TaxProviderConfig, 0, len(set.TaxProviders))
	for _, key := range set.TaxProviderKeys() {
		doc := set.TaxProviders[key]
		out = append(out, projectTaxProviderConfig(key, doc))
	}
	return out, nil
}

// TaxProviderDocs returns the merchant's raw tax provider documents (including
// secrets) for in-process routing by taxproviders.MerchantTaxRouter.
func (s *Service) TaxProviderDocs(ctx context.Context, mid billing.MerchantID) (map[string]taxproviders.ProviderDoc, error) {
	if s == nil || s.config == nil {
		return nil, nil
	}
	set, err := s.config.Get(ctx, mid)
	if err != nil {
		return nil, err
	}
	if len(set.TaxProviders) == 0 {
		return nil, nil
	}
	out := make(map[string]taxproviders.ProviderDoc, len(set.TaxProviders))
	for key, doc := range set.TaxProviders {
		out[key] = taxproviders.ProviderDoc{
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

func projectTaxProviderConfig(key string, doc merchantdocs.Doc[merchantdocs.TaxProvider]) billing.TaxProviderConfig {
	tp := doc.Value
	credentials := map[string]billing.PSPCredential{}
	if desc, ok := taxproviders.GetDescriptor(tp.Kind); ok {
		for _, slot := range desc.Secrets {
			if slot.MerchantWritable {
				credentials[slot.Name] = billing.PSPCredential{
					Configured: strings.TrimSpace(tp.Secrets[slot.Name]) != "",
					Required:   slot.Required,
				}
			}
		}
	}
	settings := maps.Clone(tp.Settings)
	if settings == nil {
		settings = map[string]any{}
	}
	return billing.TaxProviderConfig{
		Key:         key,
		Kind:        billing.TaxProviderKind(tp.Kind),
		Environment: billing.Environment(tp.Environment),
		Settings:    settings,
		Credentials: credentials,
		Active:      tp.Active,
		Archived:    tp.Archived,
		Revision:    doc.Revision,
	}
}

// SetTaxProviderConfiguration creates or updates one merchant-owned external
// tax provider document in Vault (<prefix>/merchants/<mid>/tax_providers/<key>)
// with explicit CAS expected_revision, write-only credentials, immutable
// kind/environment identity, single-active enforcement, and archived-key
// retention for historical Commit/Reverse operations.
func (s *Service) SetTaxProviderConfiguration(ctx context.Context, mid billing.MerchantID, key string, request billing.SetTaxProviderParams) (billing.TaxProviderConfig, error) {
	var zero billing.TaxProviderConfig
	if s == nil || s.config == nil || !s.config.Writable() {
		return zero, ErrConfigReadOnly
	}
	if !merchantdocs.KeyShape.MatchString(key) {
		return zero, apperr.Invalidf("a valid tax provider key is required (1-63 lowercase letters, digits, - or _)").WithParam("key")
	}
	if request.ExpectedRevision < 0 {
		return zero, apperr.Invalidf("expected_revision must not be negative").WithParam("expected_revision")
	}
	kind := taxproviders.Normalize(string(request.Kind))
	desc, ok := taxproviders.GetDescriptor(kind)
	if !ok {
		return zero, apperr.Invalidf("unsupported tax provider kind %q", request.Kind).WithParam("kind")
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
	docName := merchantdocs.TaxProviderDoc(key)
	held, existed := set.TaxProviders[key]
	currentRev := held.Revision
	if !existed {
		currentRev = set.RefusedRevisions[docName]
	}
	if currentRev != request.ExpectedRevision {
		return zero, RevisionMismatch("tax_provider", request.ExpectedRevision, currentRev)
	}
	if existed && (held.Value.Kind != desc.Kind || held.Value.Environment != env) {
		return zero, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "tax provider kind and environment are immutable; configure another key")
	}

	next := merchantdocs.TaxProvider{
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
		return zero, apperr.Invalidf("an archived tax provider cannot be active").WithParam("active")
	}
	if next.Active {
		for _, otherKey := range set.TaxProviderKeys() {
			if otherKey == key {
				continue
			}
			other := set.TaxProviders[otherKey].Value
			if !other.Archived && other.Active {
				return zero, apperr.New(http.StatusConflict, billing.CodeResourceConflict,
					"another tax provider ("+otherKey+") is already active; deactivate or archive it before activating "+key)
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
			return zero, apperr.Invalidf("invalid tax provider credential slot %q", name).WithParam("credentials")
		}
		next.Secrets[norm] = strings.TrimSpace(value)
	}
	if err := taxproviders.ValidateEntry(taxproviders.Entry{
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

	written, err := s.config.PutTaxProvider(ctx, mid, key, next, request.ExpectedRevision)
	if errors.Is(err, merchantdocs.ErrRevisionMismatch) {
		return zero, ErrRevisionMismatch
	}
	if err != nil {
		return zero, err
	}
	if why, rejected := written.Rejected[docName]; rejected {
		if refusedRev := written.RefusedRevisions[docName]; refusedRev > 0 {
			s.rollbackRejectedTaxProvider(ctx, mid, key, existed, held.Value, next, refusedRev)
		}
		return zero, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "tax provider configuration could not be applied: "+why)
	}
	if doc, ok := written.TaxProviders[key]; ok {
		return projectTaxProviderConfig(key, doc), nil
	}
	return zero, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "tax provider configuration unavailable")
}

// rollbackRejectedTaxProvider performs a best-effort compensating write when
// SyncConfig refuses a freshly written Vault revision (for example on a
// concurrent single-active conflict), restoring the prior served document if
// one existed or deactivating the newly written document so Vault does not
// remain stranded in RefusedRevisions.
func (s *Service) rollbackRejectedTaxProvider(ctx context.Context, id billing.MerchantID, key string, existed bool, prior, attempted merchantdocs.TaxProvider, refusedRev int64) {
	restore := prior
	if !existed {
		restore = merchantdocs.TaxProvider{
			Kind:        attempted.Kind,
			Environment: attempted.Environment,
			Active:      false,
			Archived:    attempted.Archived,
			Settings:    maps.Clone(attempted.Settings),
			Secrets:     maps.Clone(attempted.Secrets),
		}
	}
	rbCtx, finish, err := s.config.BeginEdit(ctx, struct {
		RollbackTaxProvider string
		Revision            int64
	}{key, refusedRev})
	if err != nil {
		if s.Log != nil {
			s.Log.WarnContext(ctx, "merchants: failed to begin rollback for rejected tax provider write", "merchant_id", id.String(), "tax_provider", key, "refused_revision", refusedRev, "err", err)
		}
		return
	}
	defer finish()
	if _, err := s.config.PutTaxProvider(rbCtx, id, key, restore, refusedRev); err != nil && s.Log != nil {
		s.Log.WarnContext(ctx, "merchants: failed to roll back rejected tax provider write", "merchant_id", id.String(), "tax_provider", key, "refused_revision", refusedRev, "err", err)
	}
}
