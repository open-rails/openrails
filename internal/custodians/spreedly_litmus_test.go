package custodians_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
)

const spreedlyKind = "spreedly"

type spreedlyBinding struct {
	EnvironmentKey string `json:"environment_key"`
	AccountID      string `json:"account_id"`
}

// mockSpreedlyAdapter exercises the "Add Spreedly" litmus test: a brand-new
// neutral card vault registered solely through Layer-0 custodian interfaces
// with zero edits to internal/custodians core.
type mockSpreedlyAdapter struct {
	custodians.StaticAdapter
	expectedSecret  string
	expectedAccount string
}

func newMockSpreedlyAdapter() *mockSpreedlyAdapter {
	desc := custodians.Descriptor{
		Kind:                spreedlyKind,
		DisplayName:         "Spreedly",
		MerchantDeclarable:  true,
		ProxyRails:          []models.Rail{models.RailNMI},
		CaptureMode:         custodians.CaptureTokenIntent,
		RequiresCustomerRef: false,
		DeleteOperation:     "spreedly_method_delete",
		AsksForUpdates:      true,
		RequiresBinding:     true,
		Secrets: []custodians.SecretKey{
			{Name: custodians.SecretAPIKey, Required: true, MerchantWritable: true},
		},
		Settings: []custodians.SettingKey{
			{Name: custodians.SettingPublicAPIKey, Kind: custodians.ValueString, Required: true, Public: true, PublicField: "environment_key"},
			{Name: custodians.SettingAccountUpdater, Kind: custodians.ValueBool},
			{Name: custodians.SettingNetworkTokens, Kind: custodians.ValueBool},
		},
		BrowserFlow: custodians.FlowTokenize,
		BrowserCSP: custodians.CSPSources{
			ScriptSrc:  []string{"https://core.spreedly.com"},
			FrameSrc:   []string{"https://core.spreedly.com"},
			ConnectSrc: []string{"https://core.spreedly.com"},
		},
		CardChangeSource: "spreedly_updater",
	}
	return &mockSpreedlyAdapter{
		StaticAdapter:   custodians.NewStaticAdapter(desc),
		expectedSecret:  "spreedly-access-secret",
		expectedAccount: "env_spreedly_123",
	}
}

func (a *mockSpreedlyAdapter) VerifyCredentials(_ context.Context, creds custodians.Credentials) error {
	if creds.Transport != nil && creds.Environment != "test" {
		return custodians.ErrTestWireLiveRefused
	}
	if creds.Secret(custodians.SecretAPIKey) != a.expectedSecret {
		return custodians.ErrCredentialRefused
	}
	if creds.AccountID != a.expectedAccount {
		return custodians.ErrAccountMismatch
	}
	return nil
}

func (a *mockSpreedlyAdapter) FreezeBinding(creds custodians.Credentials) (custodians.FrozenBinding, error) {
	envKey, _ := creds.Settings[custodians.SettingPublicAPIKey].(string)
	envKey = strings.TrimSpace(envKey)
	if envKey == "" || strings.TrimSpace(creds.AccountID) == "" {
		return nil, custodians.ErrInvalidBinding
	}
	raw, err := json.Marshal(spreedlyBinding{
		EnvironmentKey: envKey,
		AccountID:      strings.TrimSpace(creds.AccountID),
	})
	if err != nil {
		return nil, err
	}
	return custodians.FrozenBinding(raw), nil
}

func (a *mockSpreedlyAdapter) ValidateBinding(raw custodians.FrozenBinding) error {
	if custodians.BindingEmpty(raw) {
		return custodians.ErrInvalidBinding
	}
	var b spreedlyBinding
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return custodians.ErrInvalidBinding
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return custodians.ErrInvalidBinding
	}
	if b.EnvironmentKey == "" || b.AccountID == "" {
		return custodians.ErrInvalidBinding
	}
	return nil
}

type mockSpreedlyUpdater struct {
	methodRef string
}

func (u mockSpreedlyUpdater) Update(_ context.Context, _ string) (custodians.AccountUpdateResult, error) {
	return custodians.AccountUpdateResult{
		ResultCode:  "UPDATED",
		Card:        models.Card{Brand: "visa", Last4: "4242", ExpMonth: 12, ExpYear: 2030},
		Fingerprint: "fp_spreedly_reissued",
		MethodRef:   u.methodRef + "_v2",
	}, nil
}

func (a *mockSpreedlyAdapter) NewAccountUpdater(_ context.Context, creds custodians.Credentials, methodRef string) (custodians.CardAccountUpdater, error) {
	if creds.ReadOnly {
		return nil, custodians.ErrProviderReadOnly
	}
	return mockSpreedlyUpdater{methodRef: methodRef}, nil
}

func (a *mockSpreedlyAdapter) ProvisionNetworkToken(_ context.Context, creds custodians.Credentials, methodRef, _ string) (custodians.NetworkTokenResult, error) {
	if creds.ReadOnly {
		return custodians.NetworkTokenResult{}, custodians.ErrProviderReadOnly
	}
	return custodians.NetworkTokenResult{
		ID:     "nt_" + methodRef,
		Status: "active",
		PAR:    "PAR_SPREEDLY_001",
	}, nil
}

type stubRoundTripper struct{}

func (stubRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unused")
}

func TestSpreedlyLitmusTest(t *testing.T) {
	spreedly := newMockSpreedlyAdapter()
	reg := custodians.NewRegistry(
		custodians.StaticAdapterFor(models.CustodianNMI),
		custodians.StaticAdapterFor(models.CustodianStripe),
		custodians.StaticAdapterFor(models.CustodianBasisTheory),
		custodians.StaticAdapterFor(models.CustodianHyperSwitch),
		custodians.StaticAdapterFor(models.CustodianPlatform),
		spreedly,
	)

	t.Run("descriptor discovery and rail reachability", func(t *testing.T) {
		found, ok := reg.Lookup("  SPREEDLY ")
		require.True(t, ok)
		require.Equal(t, spreedlyKind, found.Kind())
		require.False(t, found.Bound())
		require.True(t, found.Reaches(models.RailNMI))
		require.False(t, found.Reaches(models.RailStripe))
		require.True(t, found.AsksForUpdates())
		require.Equal(t, "spreedly_method_delete", found.DeleteOperation())

		pub, reason, ok := found.Descriptor().PublicSettings(map[string]any{
			custodians.SettingPublicAPIKey: "env_pub_spreedly",
		})
		require.True(t, ok, reason)
		require.Equal(t, map[string]string{"environment_key": "env_pub_spreedly"}, pub)
	})

	t.Run("dynamic BrowserCSP aggregation deduplicates built-ins and includes spreedly", func(t *testing.T) {
		csp := reg.BrowserCSP()
		require.Equal(t, []string{"https://*.basistheory.com", "https://core.spreedly.com"}, csp.ScriptSrc)
		require.Equal(t, []string{"https://*.basistheory.com", "https://core.spreedly.com"}, csp.FrameSrc)
		require.Equal(t, []string{"https://*.basistheory.com", "https://core.spreedly.com"}, csp.ConnectSrc)
	})

	t.Run("credential verification capability", func(t *testing.T) {
		verifier, ok := custodians.As[custodians.CredentialVerifier](reg, spreedlyKind)
		require.True(t, ok)

		valid := custodians.Credentials{
			Kind:        spreedlyKind,
			Environment: "test",
			AccountID:   "env_spreedly_123",
			Secrets:     map[string]string{custodians.SecretAPIKey: "spreedly-access-secret"},
			ReadOnly:    true,
		}
		require.NoError(t, verifier.VerifyCredentials(t.Context(), valid))

		badSecret := valid
		badSecret.Secrets = map[string]string{custodians.SecretAPIKey: "wrong"}
		require.ErrorIs(t, verifier.VerifyCredentials(t.Context(), badSecret), custodians.ErrCredentialRefused)

		wrongAccount := valid
		wrongAccount.AccountID = "env_other"
		require.ErrorIs(t, verifier.VerifyCredentials(t.Context(), wrongAccount), custodians.ErrAccountMismatch)

		liveWithWire := valid
		liveWithWire.Environment = "live"
		liveWithWire.Transport = stubRoundTripper{}
		require.ErrorIs(t, verifier.VerifyCredentials(t.Context(), liveWithWire), custodians.ErrTestWireLiveRefused)
	})

	t.Run("binding freeze and strict validation", func(t *testing.T) {
		freezer, ok := custodians.As[custodians.BindingFreezer](reg, spreedlyKind)
		require.True(t, ok)

		binding, err := freezer.FreezeBinding(custodians.Credentials{
			Kind:      spreedlyKind,
			AccountID: "env_spreedly_123",
			Settings:  map[string]any{custodians.SettingPublicAPIKey: "env_pub_spreedly"},
		})
		require.NoError(t, err)
		require.False(t, custodians.BindingEmpty(binding))
		require.NoError(t, freezer.ValidateBinding(binding))

		reordered := custodians.FrozenBinding(`{"account_id":"env_spreedly_123","environment_key":"env_pub_spreedly"}`)
		require.True(t, custodians.BindingEqual(binding, reordered))

		require.ErrorIs(t, freezer.ValidateBinding(nil), custodians.ErrInvalidBinding)
		require.ErrorIs(t, freezer.ValidateBinding(custodians.FrozenBinding(`{"environment_key":"k","account_id":"a","extra":"nope"}`)), custodians.ErrInvalidBinding)
		require.ErrorIs(t, freezer.ValidateBinding(custodians.FrozenBinding(`{"environment_key":"","account_id":"a"}`)), custodians.ErrInvalidBinding)
	})

	t.Run("account updater and network token capabilities", func(t *testing.T) {
		updaterProvider, ok := custodians.As[custodians.AccountUpdaterProvider](reg, spreedlyKind)
		require.True(t, ok)
		updater, err := updaterProvider.NewAccountUpdater(t.Context(), custodians.Credentials{Kind: spreedlyKind}, "pm_tok_1")
		require.NoError(t, err)
		res, err := updater.Update(t.Context(), "idem-1")
		require.NoError(t, err)
		require.Equal(t, "pm_tok_1_v2", res.MethodRef)
		require.Equal(t, "4242", res.Card.Last4)

		ntProvider, ok := custodians.As[custodians.NetworkTokenProvider](reg, spreedlyKind)
		require.True(t, ok)
		nt, err := ntProvider.ProvisionNetworkToken(t.Context(), custodians.Credentials{Kind: spreedlyKind}, "pm_tok_1", "idem-nt-1")
		require.NoError(t, err)
		require.Equal(t, "nt_pm_tok_1", nt.ID)
		require.Equal(t, "PAR_SPREEDLY_001", nt.PAR)
	})

	t.Run("unified custodian transports map", func(t *testing.T) {
		var transports custodians.Transports
		rt := stubRoundTripper{}
		transports = transports.With("  SPREEDLY ", rt)
		require.Equal(t, rt, transports.TransportFor(spreedlyKind))
		require.Nil(t, transports.TransportFor(models.CustodianBasisTheory))
	})
}
