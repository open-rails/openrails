package merchants

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/providerkit"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

type setProviderParams struct {
	Kind             string
	Environment      string
	Settings         map[string]any
	Credentials      map[string]string
	Active           *bool
	Archived         *bool
	ExpectedRevision int64
}

type providerConfigOps[Out any] struct {
	label         string
	slug          string
	docName       func(key string) string
	getDescriptor func(kind string) (providerkit.Descriptor, bool)
	validateEntry func(e providerkit.Entry) error
	readAll       func(set merchantdocs.Set) (keys []string, docs map[string]providerkit.ProviderDoc)
	put           func(ctx context.Context, mid billing.MerchantID, key string, doc providerkit.ProviderDoc, expectedRev int64) (merchantdocs.Set, error)
	rollbackEdit  func(key string, refusedRev int64) any
	project       func(key string, doc providerkit.ProviderDoc, creds map[string]billing.PSPCredential, settings map[string]any) Out
}

func listProviderConfigurations[Out any](s *Service, ctx context.Context, mid billing.MerchantID, ops providerConfigOps[Out]) ([]Out, error) {
	if s == nil || s.config == nil {
		return []Out{}, nil
	}
	set, err := s.config.Get(ctx, mid)
	if err != nil {
		return nil, err
	}
	keys, docs := ops.readAll(set)
	out := make([]Out, 0, len(keys))
	for _, key := range keys {
		out = append(out, projectProviderDoc(key, docs[key], ops))
	}
	return out, nil
}

func loadProviderDocs[Out any](s *Service, ctx context.Context, mid billing.MerchantID, ops providerConfigOps[Out]) (map[string]providerkit.ProviderDoc, error) {
	if s == nil || s.config == nil {
		return nil, nil
	}
	set, err := s.config.Get(ctx, mid)
	if err != nil {
		return nil, err
	}
	_, docs := ops.readAll(set)
	if len(docs) == 0 {
		return nil, nil
	}
	return docs, nil
}

func projectProviderDoc[Out any](key string, doc providerkit.ProviderDoc, ops providerConfigOps[Out]) Out {
	credentials := map[string]billing.PSPCredential{}
	if desc, ok := ops.getDescriptor(doc.Kind); ok {
		for _, slot := range desc.Secrets {
			if slot.MerchantWritable {
				credentials[slot.Name] = billing.PSPCredential{
					Configured: strings.TrimSpace(doc.Secrets[slot.Name]) != "",
					Required:   slot.Required,
				}
			}
		}
	}
	settings := maps.Clone(doc.Settings)
	if settings == nil {
		settings = map[string]any{}
	}
	return ops.project(key, doc, credentials, settings)
}

func setProviderConfiguration[Out any](s *Service, ctx context.Context, mid billing.MerchantID, key string, request setProviderParams, ops providerConfigOps[Out]) (Out, error) {
	var zero Out
	if s == nil || s.config == nil || !s.config.Writable() {
		return zero, ErrConfigReadOnly
	}
	if !merchantdocs.KeyShape.MatchString(key) {
		return zero, apperr.Invalidf("a valid %s key is required (1-63 lowercase letters, digits, - or _)", ops.label).WithParam("key")
	}
	if request.ExpectedRevision < 0 {
		return zero, apperr.Invalidf("expected_revision must not be negative").WithParam("expected_revision")
	}
	kind := providerkit.Normalize(request.Kind)
	desc, ok := ops.getDescriptor(kind)
	if !ok {
		return zero, apperr.Invalidf("unsupported %s kind %q", ops.label, request.Kind).WithParam("kind")
	}
	env := cmp.Or(providerkit.Normalize(request.Environment), config.ClassLive)
	if !desc.SupportsEnvironment(env) {
		return zero, apperr.Invalidf("environment must be one of %s", strings.Join(desc.AllowedEnvironments(), ", ")).WithParam("environment")
	}

	set, err := s.config.Reload(ctx, mid)
	if err != nil {
		return zero, err
	}
	docName := ops.docName(key)
	keys, docs := ops.readAll(set)
	held, existed := docs[key]
	currentRev := held.Revision
	if !existed {
		currentRev = set.RefusedRevisions[docName]
	}
	if currentRev != request.ExpectedRevision {
		return zero, RevisionMismatch(ops.slug, request.ExpectedRevision, currentRev)
	}
	if existed && (held.Kind != desc.Kind || held.Environment != env) {
		return zero, apperr.New(http.StatusConflict, billing.CodeResourceConflict, ops.label+" kind and environment are immutable; configure another key")
	}

	next := providerkit.ProviderDoc{
		Key:         key,
		Kind:        desc.Kind,
		Environment: env,
		Active:      held.Active,
		Archived:    held.Archived,
		Settings:    maps.Clone(held.Settings),
		Secrets:     maps.Clone(held.Secrets),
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
		return zero, apperr.Invalidf("an archived %s cannot be active", ops.label).WithParam("active")
	}
	if next.Active {
		for _, otherKey := range keys {
			if otherKey == key {
				continue
			}
			other := docs[otherKey]
			if !other.Archived && other.Active {
				return zero, apperr.New(http.StatusConflict, billing.CodeResourceConflict,
					"another "+ops.label+" ("+otherKey+") is already active; deactivate or archive it before activating "+key)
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
		norm := providerkit.Normalize(name)
		slot, ok := desc.Secret(norm)
		if !ok || !slot.MerchantWritable || strings.TrimSpace(value) == "" {
			return zero, apperr.Invalidf("invalid %s credential slot %q", ops.label, name).WithParam("credentials")
		}
		next.Secrets[norm] = strings.TrimSpace(value)
	}
	if err := ops.validateEntry(providerkit.Entry{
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

	written, err := ops.put(ctx, mid, key, next, request.ExpectedRevision)
	if errors.Is(err, merchantdocs.ErrRevisionMismatch) {
		return zero, ErrRevisionMismatch
	}
	if err != nil {
		return zero, err
	}
	if why, rejected := written.Rejected[docName]; rejected {
		if refusedRev := written.RefusedRevisions[docName]; refusedRev > 0 {
			rollbackRejectedProvider(s, ctx, mid, key, existed, held, next, refusedRev, ops)
		}
		return zero, apperr.New(http.StatusConflict, billing.CodeResourceConflict, ops.label+" configuration could not be applied: "+why)
	}
	_, writtenDocs := ops.readAll(written)
	if doc, ok := writtenDocs[key]; ok {
		return projectProviderDoc(key, doc, ops), nil
	}
	return zero, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, ops.label+" configuration unavailable")
}

// rollbackRejectedProvider performs a best-effort compensating write when
// SyncConfig refuses a freshly written Vault revision (for example on a
// concurrent single-active conflict), restoring the prior served document if
// one existed or deactivating the newly written document so Vault does not
// remain stranded in RefusedRevisions.
func rollbackRejectedProvider[Out any](s *Service, ctx context.Context, id billing.MerchantID, key string, existed bool, prior, attempted providerkit.ProviderDoc, refusedRev int64, ops providerConfigOps[Out]) {
	restore := prior
	if !existed {
		restore = providerkit.ProviderDoc{
			Key:         key,
			Kind:        attempted.Kind,
			Environment: attempted.Environment,
			Active:      false,
			Archived:    attempted.Archived,
			Settings:    maps.Clone(attempted.Settings),
			Secrets:     maps.Clone(attempted.Secrets),
		}
	}
	rbCtx, finish, err := s.config.BeginEdit(ctx, ops.rollbackEdit(key, refusedRev))
	if err != nil {
		if s.Log != nil {
			s.Log.WarnContext(ctx, "merchants: failed to begin rollback for rejected "+ops.label+" write", "merchant_id", id.String(), ops.slug, key, "refused_revision", refusedRev, "err", err)
		}
		return
	}
	defer finish()
	if _, err := ops.put(rbCtx, id, key, restore, refusedRev); err != nil && s.Log != nil {
		s.Log.WarnContext(ctx, "merchants: failed to roll back rejected "+ops.label+" write", "merchant_id", id.String(), ops.slug, key, "refused_revision", refusedRev, "err", err)
	}
}
