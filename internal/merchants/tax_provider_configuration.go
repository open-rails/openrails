package merchants

import (
	"context"
	"maps"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/providerkit"
	"github.com/open-rails/openrails/internal/taxproviders"
)

func (s *Service) taxProviderOps() providerConfigOps[billing.TaxProviderConfig] {
	return providerConfigOps[billing.TaxProviderConfig]{
		label:         "tax provider",
		slug:          "tax_provider",
		docName:       merchantdocs.TaxProviderDoc,
		getDescriptor: taxproviders.GetDescriptor,
		validateEntry: taxproviders.ValidateEntry,
		readAll: func(set merchantdocs.Set) ([]string, map[string]providerkit.ProviderDoc) {
			keys := set.TaxProviderKeys()
			if len(set.TaxProviders) == 0 {
				return keys, nil
			}
			out := make(map[string]providerkit.ProviderDoc, len(set.TaxProviders))
			for key, doc := range set.TaxProviders {
				out[key] = taxProviderDocToKit(key, doc)
			}
			return keys, out
		},
		put: func(ctx context.Context, mid billing.MerchantID, key string, doc providerkit.ProviderDoc, expectedRev int64) (merchantdocs.Set, error) {
			return s.config.PutTaxProvider(ctx, mid, key, merchantdocs.TaxProvider{
				Kind:        doc.Kind,
				Environment: doc.Environment,
				Active:      doc.Active,
				Archived:    doc.Archived,
				Settings:    doc.Settings,
				Secrets:     doc.Secrets,
			}, expectedRev)
		},
		rollbackEdit: func(key string, refusedRev int64) any {
			return struct {
				RollbackTaxProvider string
				Revision            int64
			}{key, refusedRev}
		},
		project: func(key string, doc providerkit.ProviderDoc, creds map[string]billing.PSPCredential, settings map[string]any) billing.TaxProviderConfig {
			return billing.TaxProviderConfig{
				Key:         key,
				Kind:        billing.TaxProviderKind(doc.Kind),
				Environment: billing.Environment(doc.Environment),
				Settings:    settings,
				Credentials: creds,
				Active:      doc.Active,
				Archived:    doc.Archived,
				Revision:    doc.Revision,
			}
		},
	}
}

func taxProviderDocToKit(key string, doc merchantdocs.Doc[merchantdocs.TaxProvider]) providerkit.ProviderDoc {
	return providerkit.ProviderDoc{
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

func projectTaxProviderConfig(key string, doc merchantdocs.Doc[merchantdocs.TaxProvider]) billing.TaxProviderConfig {
	return projectProviderDoc(key, taxProviderDocToKit(key, doc), (*Service)(nil).taxProviderOps())
}

// TaxProviderConfigurations projects the merchant's Vault-backed external tax
// provider documents without returning any secret credential values.
func (s *Service) TaxProviderConfigurations(ctx context.Context, mid billing.MerchantID) ([]billing.TaxProviderConfig, error) {
	return listProviderConfigurations(s, ctx, mid, s.taxProviderOps())
}

// TaxProviderDocs returns the merchant's raw tax provider documents (including
// secrets) for in-process routing by taxproviders.MerchantTaxRouter.
func (s *Service) TaxProviderDocs(ctx context.Context, mid billing.MerchantID) (map[string]taxproviders.ProviderDoc, error) {
	return loadProviderDocs(s, ctx, mid, s.taxProviderOps())
}

// SetTaxProviderConfiguration creates or updates one merchant-owned external
// tax provider document in Vault (<prefix>/merchants/<mid>/tax_providers/<key>)
// with explicit CAS expected_revision, write-only credentials, immutable
// kind/environment identity, single-active enforcement, and archived-key
// retention for historical Commit/Reverse operations.
func (s *Service) SetTaxProviderConfiguration(ctx context.Context, mid billing.MerchantID, key string, request billing.SetTaxProviderParams) (billing.TaxProviderConfig, error) {
	return setProviderConfiguration(s, ctx, mid, key, setProviderParams{
		Kind:             string(request.Kind),
		Environment:      string(request.Environment),
		Settings:         request.Settings,
		Credentials:      request.Credentials,
		Active:           request.Active,
		Archived:         request.Archived,
		ExpectedRevision: request.ExpectedRevision,
	}, s.taxProviderOps())
}
