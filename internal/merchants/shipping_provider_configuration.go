package merchants

import (
	"context"
	"maps"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/providerkit"
	"github.com/open-rails/openrails/internal/shippingproviders"
)

func (s *Service) shippingProviderOps() providerConfigOps[billing.ShippingProviderConfig] {
	return providerConfigOps[billing.ShippingProviderConfig]{
		label:         "shipping provider",
		slug:          "shipping_provider",
		docName:       merchantdocs.ShippingProviderDoc,
		getDescriptor: shippingproviders.GetDescriptor,
		validateEntry: shippingproviders.ValidateEntry,
		readAll: func(set merchantdocs.Set) ([]string, map[string]providerkit.ProviderDoc) {
			keys := set.ShippingProviderKeys()
			if len(set.ShippingProviders) == 0 {
				return keys, nil
			}
			out := make(map[string]providerkit.ProviderDoc, len(set.ShippingProviders))
			for key, doc := range set.ShippingProviders {
				out[key] = shippingProviderDocToKit(key, doc)
			}
			return keys, out
		},
		put: func(ctx context.Context, mid billing.MerchantID, key string, doc providerkit.ProviderDoc, expectedRev int64) (merchantdocs.Set, error) {
			return s.config.PutShippingProvider(ctx, mid, key, merchantdocs.ShippingProvider{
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
				RollbackShippingProvider string
				Revision                 int64
			}{key, refusedRev}
		},
		project: func(key string, doc providerkit.ProviderDoc, creds map[string]billing.PSPCredential, settings map[string]any) billing.ShippingProviderConfig {
			return billing.ShippingProviderConfig{
				Key:         key,
				Kind:        billing.ShippingProviderKind(doc.Kind),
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

func shippingProviderDocToKit(key string, doc merchantdocs.Doc[merchantdocs.ShippingProvider]) providerkit.ProviderDoc {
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

func projectShippingProviderConfig(key string, doc merchantdocs.Doc[merchantdocs.ShippingProvider]) billing.ShippingProviderConfig {
	return projectProviderDoc(key, shippingProviderDocToKit(key, doc), (*Service)(nil).shippingProviderOps())
}

// ShippingProviderConfigurations projects the merchant's Vault-backed external
// shipping provider documents without returning any secret credential values.
func (s *Service) ShippingProviderConfigurations(ctx context.Context, mid billing.MerchantID) ([]billing.ShippingProviderConfig, error) {
	return listProviderConfigurations(s, ctx, mid, s.shippingProviderOps())
}

// ShippingProviderDocs returns the merchant's raw shipping provider documents
// (including secrets) for in-process routing by
// shippingproviders.MerchantShippingRouter.
func (s *Service) ShippingProviderDocs(ctx context.Context, mid billing.MerchantID) (map[string]shippingproviders.ProviderDoc, error) {
	return loadProviderDocs(s, ctx, mid, s.shippingProviderOps())
}

// SetShippingProviderConfiguration creates or updates one merchant-owned
// external shipping provider document in Vault
// (<prefix>/merchants/<mid>/shipping_providers/<key>) with explicit CAS
// expected_revision, write-only credentials, immutable kind/environment
// identity, and single-active enforcement.
func (s *Service) SetShippingProviderConfiguration(ctx context.Context, mid billing.MerchantID, key string, request billing.SetShippingProviderParams) (billing.ShippingProviderConfig, error) {
	return setProviderConfiguration(s, ctx, mid, key, setProviderParams{
		Kind:             string(request.Kind),
		Environment:      string(request.Environment),
		Settings:         request.Settings,
		Credentials:      request.Credentials,
		Active:           request.Active,
		Archived:         request.Archived,
		ExpectedRevision: request.ExpectedRevision,
	}, s.shippingProviderOps())
}
