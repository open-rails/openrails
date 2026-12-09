package providerkit

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

type testDriver struct {
	desc Descriptor
}

func (d testDriver) Descriptor() Descriptor { return d.desc }

func TestSchemaTableAndValidateEntry(t *testing.T) {
	schemas := NewSchemaTable("testpkg", "test provider")
	_, err := schemas.Require("")
	require.ErrorContains(t, err, "kind is required")
	_, err = schemas.Require("missing")
	require.ErrorContains(t, err, `unknown test provider kind "missing"`)

	schemas.Register(Descriptor{
		Kind:         "Alpha",
		DisplayName:  "Alpha",
		Environments: []string{"live", "sandbox"},
		Settings: []SettingKey{
			{Name: "code", Kind: ValueString, Required: true},
			{Name: "retries", Kind: ValueInt},
			{Name: "enabled", Kind: ValueBool},
			{Name: "meta", Kind: ValueObject},
		},
		Secrets: []SecretKey{
			{Name: "api_key", Required: true, MerchantWritable: true},
		},
	})

	desc, ok := schemas.Get("alpha")
	require.True(t, ok)
	require.Equal(t, []string{"code", "enabled", "meta", "retries"}, desc.SettingNames())

	require.NoError(t, schemas.ValidateEntry(Entry{
		Key:         "primary",
		Kind:        "alpha",
		Environment: "sandbox",
		Settings: map[string]any{
			"code":    "A1",
			"retries": json.Number("3"),
			"enabled": true,
			"meta":    map[string]any{"k": "v"},
		},
		SecretKeys: []string{"api_key"},
		Active:     true,
	}))

	require.ErrorContains(t, schemas.ValidateEntry(Entry{
		Kind:        "alpha",
		Environment: "test",
		Settings:    map[string]any{"code": "A1"},
		SecretKeys:  []string{"api_key"},
	}), "environment must be one of live, sandbox")

	require.ErrorContains(t, schemas.ValidateEntry(Entry{
		Kind:       "alpha",
		Settings:   map[string]any{"code": "A1", "retries": 1.5},
		SecretKeys: []string{"api_key"},
	}), "must be an integer")

	require.ErrorContains(t, schemas.ValidateEntry(Entry{
		Kind:       "alpha",
		Settings:   map[string]any{"code": "A1"},
		SecretKeys: []string{"api_key"},
		Active:     true,
		Archived:   true,
	}), "an archived test provider cannot be active")
}

func TestRegistryAndRouter(t *testing.T) {
	schemas := NewSchemaTable("testpkg", "test provider")
	reg := NewRegistry[testDriver]("testpkg", schemas,
		testDriver{desc: Descriptor{Kind: "beta"}},
		testDriver{desc: Descriptor{Kind: "alpha"}},
	)
	all := reg.All()
	require.Len(t, all, 2)
	require.Equal(t, "alpha", all[0].Kind)
	require.Equal(t, "beta", all[1].Kind)

	sentinel := errors.New("no test provider")
	mid := billing.MerchantID(uuid.New())
	builds := 0
	docs := map[string]ProviderDoc{
		"primary": {Key: "primary", Kind: "alpha", Environment: "test", Active: true, Revision: 1},
	}
	router := NewRouter(RouterOptions[any]{
		PkgName:       "testpkg",
		Domain:        "test provider",
		NoProviderErr: sentinel,
		Endpoints:     map[string]string{"alpha": "http://127.0.0.1:18080"},
		Config: func(context.Context, billing.MerchantID) (map[string]ProviderDoc, error) {
			return docs, nil
		},
		Build: func(_ context.Context, p BuildParams) (any, error) {
			builds++
			return p.EndpointOverride, nil
		},
	})

	val, key, err := router.ResolveActive(context.Background(), mid)
	require.NoError(t, err)
	require.Equal(t, "primary", key)
	require.Equal(t, "http://127.0.0.1:18080", val)
	require.Equal(t, 1, router.CacheLen())

	// Cached hit on same revision.
	_, _, err = router.ResolveActive(context.Background(), mid)
	require.NoError(t, err)
	require.Equal(t, 1, builds)

	// Deleting document prunes cache and returns NoProviderErr when no fallback.
	delete(docs, "primary")
	_, _, err = router.ResolveActive(context.Background(), mid)
	require.ErrorIs(t, err, sentinel)
	require.Equal(t, 0, router.CacheLen())
}
