package merchants

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/providerkit"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

type fakeTaxProviderSource struct {
	merchantdocs.FileSource
	mu   sync.Mutex
	docs map[string]merchantdocs.Doc[merchantdocs.TaxProvider]
}

func (f *fakeTaxProviderSource) Load(_ context.Context, _ billing.MerchantID) (merchantdocs.Set, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := merchantdocs.Set{
		HasMerchant:  true,
		Merchant:     merchantdocs.Doc[merchantdocs.Merchant]{Revision: 1},
		TaxProviders: make(map[string]merchantdocs.Doc[merchantdocs.TaxProvider], len(f.docs)),
	}
	for k, v := range f.docs {
		out.TaxProviders[k] = v
	}
	return out, nil
}

func (f *fakeTaxProviderSource) Writable() bool { return true }

func (f *fakeTaxProviderSource) PutMerchant(context.Context, billing.MerchantID, merchantdocs.Merchant, int64) (merchantdocs.Doc[merchantdocs.Merchant], error) {
	return merchantdocs.Doc[merchantdocs.Merchant]{}, nil
}
func (f *fakeTaxProviderSource) PutPSP(context.Context, billing.MerchantID, string, merchantdocs.PSP, int64) (merchantdocs.Doc[merchantdocs.PSP], error) {
	return merchantdocs.Doc[merchantdocs.PSP]{}, nil
}
func (f *fakeTaxProviderSource) DeletePSP(context.Context, billing.MerchantID, string) error {
	return nil
}
func (f *fakeTaxProviderSource) PutCustodian(context.Context, billing.MerchantID, string, merchantdocs.Custodian, int64) (merchantdocs.Doc[merchantdocs.Custodian], error) {
	return merchantdocs.Doc[merchantdocs.Custodian]{}, nil
}

func (f *fakeTaxProviderSource) PutTaxProvider(_ context.Context, _ billing.MerchantID, key string, doc merchantdocs.TaxProvider, cas int64) (merchantdocs.Doc[merchantdocs.TaxProvider], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.docs == nil {
		f.docs = map[string]merchantdocs.Doc[merchantdocs.TaxProvider]{}
	}
	cur := f.docs[key]
	if cur.Revision != cas {
		return merchantdocs.Doc[merchantdocs.TaxProvider]{}, merchantdocs.ErrRevisionMismatch
	}
	next := merchantdocs.Doc[merchantdocs.TaxProvider]{
		Value: merchantdocs.TaxProvider{
			Kind:        doc.Kind,
			Environment: doc.Environment,
			Active:      doc.Active,
			Archived:    doc.Archived,
			Settings:    maps.Clone(doc.Settings),
			Secrets:     maps.Clone(doc.Secrets),
		},
		Revision: cur.Revision + 1,
	}
	f.docs[key] = next
	return next, nil
}

func (f *fakeTaxProviderSource) PutShippingProvider(context.Context, billing.MerchantID, string, merchantdocs.ShippingProvider, int64) (merchantdocs.Doc[merchantdocs.ShippingProvider], error) {
	return merchantdocs.Doc[merchantdocs.ShippingProvider]{}, nil
}

func (f *fakeTaxProviderSource) Delete(context.Context, billing.MerchantID) error { return nil }

func TestDocumentNamesIncludesTaxProviders(t *testing.T) {
	set := merchantdocs.Set{
		HasMerchant: true,
		TaxProviders: map[string]merchantdocs.Doc[merchantdocs.TaxProvider]{
			"primary": {Revision: 1},
			"backup":  {Revision: 2},
		},
	}
	names := documentNames(set)
	require.Equal(t, []string{"merchant", "tax_providers/backup", "tax_providers/primary"}, names)
}

func TestSetTaxProviderRejectsNonCanonicalKey(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cache := merchantdocs.NewCache(logger, &fakeTaxProviderSource{})
	t.Cleanup(cache.Close)
	svc := &Service{Log: logger, config: cache}
	mid := billing.MerchantID(uuid.New())
	activeTrue := true

	// L10: Non-canonical keys (uppercase or whitespace) must be refused directly.
	for _, badKey := range []string{"Primary", " primary ", "BAD_KEY"} {
		_, err := svc.SetTaxProviderConfiguration(t.Context(), mid, badKey, billing.SetTaxProviderParams{
			Kind:        billing.TaxProviderHTTP,
			Environment: billing.EnvironmentTest,
			Settings:    map[string]any{"endpoint_url": "https://tax.example.com"},
			Credentials: map[string]string{"api_key": "sk_test"},
			Active:      &activeTrue,
		})
		require.Error(t, err, badKey)
		var ae *apperr.Error
		require.ErrorAs(t, err, &ae)
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, "key", ae.Param)
	}
}

func TestSetTaxProviderNumeralEnvironmentAndKeyPrefixValidation(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cache := merchantdocs.NewCache(logger, &fakeTaxProviderSource{})
	t.Cleanup(cache.Close)
	svc := &Service{Log: logger, config: cache}
	mid := billing.MerchantID(uuid.New())
	activeTrue := true

	// Numeral refuses "test" environment with dynamic message listing live, sandbox.
	_, err := svc.SetTaxProviderConfiguration(t.Context(), mid, "numeral-sbx", billing.SetTaxProviderParams{
		Kind:        billing.TaxProviderNumeral,
		Environment: billing.EnvironmentTest,
		Credentials: map[string]string{"api_key": "sk_test_abc123"},
		Active:      &activeTrue,
	})
	require.Error(t, err)
	var ae *apperr.Error
	require.ErrorAs(t, err, &ae)
	require.Equal(t, http.StatusBadRequest, ae.Status)
	require.Equal(t, "environment", ae.Param)
	require.Contains(t, ae.Message, "sandbox")

	// Numeral refuses sk_test_ key in live environment without echoing the secret.
	const leakedKey = "sk_test_must_not_leak_42"
	_, err = svc.SetTaxProviderConfiguration(t.Context(), mid, "numeral-live", billing.SetTaxProviderParams{
		Kind:        billing.TaxProviderNumeral,
		Environment: billing.EnvironmentLive,
		Credentials: map[string]string{"api_key": leakedKey},
		Active:      &activeTrue,
	})
	require.Error(t, err)
	require.ErrorAs(t, err, &ae)
	require.Equal(t, http.StatusBadRequest, ae.Status)
	require.Equal(t, "credentials", ae.Param)
	require.NotContains(t, err.Error(), leakedKey)

	// Document sync validation accepts valid sandbox Numeral config and refuses mismatched key prefix.
	require.NoError(t, validateTaxProviderDocument("numeral-sbx", merchantdocs.TaxProvider{
		Kind:        string(billing.TaxProviderNumeral),
		Environment: string(billing.EnvironmentSandbox),
		Settings:    map[string]any{"ip_resolution": "lenient"},
		Secrets:     map[string]string{"api_key": "sk_test_good_sandbox_1"},
		Active:      true,
	}))
	syncErr := validateTaxProviderDocument("numeral-live", merchantdocs.TaxProvider{
		Kind:        string(billing.TaxProviderNumeral),
		Environment: string(billing.EnvironmentLive),
		Secrets:     map[string]string{"api_key": leakedKey},
		Active:      true,
	})
	require.Error(t, syncErr)
	require.NotContains(t, syncErr.Error(), leakedKey)
}

func TestSetTaxProviderAvalaraConfigurationAndEnvironmentValidation(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cache := merchantdocs.NewCache(logger, &fakeTaxProviderSource{})
	t.Cleanup(cache.Close)
	svc := &Service{Log: logger, config: cache}
	mid := billing.MerchantID(uuid.New())
	activeTrue := true

	// Unsupported environment ("test") must report Avalara's valid environments.
	_, err := svc.SetTaxProviderConfiguration(t.Context(), mid, "avalara-sbx", billing.SetTaxProviderParams{
		Kind:        billing.TaxProviderAvalara,
		Environment: billing.EnvironmentTest,
		Settings:    map[string]any{"company_code": "DEFAULT"},
		Credentials: map[string]string{"account_id": "20001", "license_key": "lic_1"},
		Active:      &activeTrue,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "live, sandbox")

	// Invalid origin_address country must be refused before any Vault write.
	_, err = svc.SetTaxProviderConfiguration(t.Context(), mid, "avalara-sbx", billing.SetTaxProviderParams{
		Kind:        billing.TaxProviderAvalara,
		Environment: billing.EnvironmentSandbox,
		Settings: map[string]any{
			"company_code":   "DEFAULT",
			"origin_address": map[string]any{"country": "USA"},
		},
		Credentials: map[string]string{"account_id": "20001", "license_key": "lic_1"},
		Active:      &activeTrue,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "origin_address.country")

	// Valid sandbox Avalara document passes sync validation and projects both
	// write-only credential slots without leaking raw secrets.
	doc := merchantdocs.TaxProvider{
		Kind:        string(billing.TaxProviderAvalara),
		Environment: string(billing.EnvironmentSandbox),
		Active:      true,
		Settings: map[string]any{
			"company_code": "DEFAULT",
			"origin_address": map[string]any{
				"country":     "US",
				"state":       "CA",
				"postal_code": "94105",
			},
		},
		Secrets: map[string]string{
			"account_id":  "20001",
			"license_key": "lic_secret_1",
		},
	}
	require.NoError(t, validateTaxProviderDocument("avalara-sbx", doc))

	cfg := projectProviderDoc("avalara-sbx", providerkit.ProviderDocument(doc).ToDoc("avalara-sbx", 1), (&Service{}).taxProviderOps(), "")
	require.Equal(t, billing.TaxProviderAvalara, cfg.Kind)
	require.Equal(t, billing.EnvironmentSandbox, cfg.Environment)
	require.Equal(t, "DEFAULT", cfg.Settings["company_code"])
	require.True(t, cfg.Credentials["account_id"].Configured)
	require.True(t, cfg.Credentials["account_id"].Required)
	require.True(t, cfg.Credentials["license_key"].Configured)
	require.True(t, cfg.Credentials["license_key"].Required)
	require.True(t, cfg.Active)
}

func TestSetTaxProviderRollsBackRejectedConcurrentActiveWrite(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "taxprov_rb_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = rawPool.Exec(bg, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema + "_river"}.Sanitize()+" CASCADE")
		_, _ = rawPool.Exec(bg, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
	})
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })

	mid := billing.MerchantID(uuid.New())
	_, err = rawPool.Exec(ctx, "INSERT INTO "+pgx.Identifier{schema, "merchants"}.Sanitize()+" (id, slug, status) VALUES ($1, $2, 'active')", mid.UUID(), "taxprov-rb")
	require.NoError(t, err)

	src := &fakeTaxProviderSource{}
	cache := merchantdocs.NewCache(logger, src)
	t.Cleanup(cache.Close)
	fpKey := make([]byte, 32)
	for i := range fpKey {
		fpKey[i] = byte(i + 1)
	}
	require.NoError(t, cache.SetDestructiveAdmissions(destructive.NewAdmissions(database, clockwork.NewRealClock(), destructive.ProviderOperations{}), fpKey))

	// Simulate SyncConfig rejecting "secondary" as active: true (for example due to
	// a concurrent single-active write race), populating Rejected + RefusedRevisions.
	cache.SetSync(func(_ context.Context, _ billing.MerchantID, _, loaded merchantdocs.Set) (merchantdocs.Set, error) {
		doc, ok := loaded.TaxProviders["secondary"]
		if ok && doc.Value.Active {
			if loaded.Rejected == nil {
				loaded.Rejected = map[string]string{}
			}
			if loaded.RefusedRevisions == nil {
				loaded.RefusedRevisions = map[string]int64{}
			}
			docName := merchantdocs.TaxProviderDoc("secondary")
			loaded.Rejected[docName] = "multiple active tax providers configured"
			loaded.RefusedRevisions[docName] = doc.Revision
			delete(loaded.TaxProviders, "secondary")
		}
		return loaded, nil
	})

	svc := &Service{Log: logger, config: cache}
	writeCtx := merchantdocs.WithAutonomousWrites(ctx, "startup_configuration")
	activeTrue := true
	activeFalse := false

	// If application refuses a saved active revision, the caller gets its receipt
	// and the compensating write makes the key usable again.
	saved, err := svc.SetTaxProviderConfiguration(writeCtx, mid, "secondary", billing.SetTaxProviderParams{
		ExpectedRevision: 0,
		Kind:             billing.TaxProviderHTTP,
		Environment:      billing.EnvironmentTest,
		Settings:         map[string]any{"endpoint_url": "https://tax.example.com"},
		Credentials:      map[string]string{"api_key": "sk_test_sec"},
		Active:           &activeTrue,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, saved.Revision)
	require.Equal(t, billing.ConfigurationRefused, saved.ApplicationStatus)

	// Verify compensating rollback wrote rev 2 with Active=false, making key usable via API!
	src.mu.Lock()
	rolled := src.docs["secondary"]
	src.mu.Unlock()
	require.Equal(t, int64(2), rolled.Revision)
	require.False(t, rolled.Value.Active)

	// Subsequent update at revision 2 succeeds cleanly (key is not bricked).
	updated, err := svc.SetTaxProviderConfiguration(writeCtx, mid, "secondary", billing.SetTaxProviderParams{
		ExpectedRevision: 2,
		Kind:             billing.TaxProviderHTTP,
		Environment:      billing.EnvironmentTest,
		Settings:         map[string]any{"endpoint_url": "https://tax2.example.com"},
		Active:           &activeFalse,
	})
	require.NoError(t, err)
	require.Equal(t, int64(3), updated.Revision)
	require.False(t, updated.Active)
}
