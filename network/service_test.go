package network_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/network"
)

type stubStore struct {
	network.Store
	profile        network.Profile
	savedPM        network.PaymentMethod
	gotPM          network.PaymentMethod
	ensuredLink    network.CustomerLink
	saveCalled     bool
	ensureCalled   bool
	purgeDeletedAt time.Time
}

func (s *stubStore) Schema() string { return "billing_network" }
func (s *stubStore) GetProfile(context.Context, network.ProfileID) (network.Profile, error) {
	return s.profile, nil
}
func (s *stubStore) SavePaymentMethod(_ context.Context, _ network.ProfileID, p network.SavePaymentMethodParams) (network.PaymentMethod, error) {
	s.saveCalled = true
	s.savedPM = network.PaymentMethod{
		ID:             network.PaymentMethodID(uuid.New()),
		ProfileID:      s.profile.ID,
		VaultNamespace: p.VaultNamespace,
		VaultTokenRef:  p.VaultTokenRef,
		Status:         network.PaymentMethodStatusActive,
	}
	return s.savedPM, nil
}
func (s *stubStore) GetPaymentMethod(context.Context, network.ProfileID, network.PaymentMethodID) (network.PaymentMethod, error) {
	return s.gotPM, nil
}
func (s *stubStore) EnsureLink(_ context.Context, p network.EnsureLinkParams) (network.CustomerLink, error) {
	s.ensureCalled = true
	s.ensuredLink = network.CustomerLink{
		ID:         network.LinkID(uuid.New()),
		ProfileID:  p.ProfileID,
		MerchantID: p.MerchantID,
		CustomerID: billing.CustomerID(uuid.New()),
		Method:     p.Method,
		Status:     network.LinkStatusActive,
	}
	return s.ensuredLink, nil
}
func (s *stubStore) PurgeProfile(_ context.Context, _ network.ProfileID, deletedAt time.Time, _ func(context.Context, network.ProvisionedMethod) error) error {
	s.purgeDeletedAt = deletedAt
	return nil
}

type stubTerms struct {
	accepted bool
	gotVer   string
}

func (t *stubTerms) Accepted(_ context.Context, _ network.Actor, version string) (bool, error) {
	t.gotVer = version
	return t.accepted, nil
}

type stubVault struct {
	ns  string
	tok string
}

func (v *stubVault) Namespace() string { return v.ns }
func (v *stubVault) AuthorizeCheckout(_ context.Context, _ network.AuthorizeCheckoutRequest) (network.AuthorizeCheckoutResult, error) {
	return network.AuthorizeCheckoutResult{Token: v.tok, VaultNamespace: v.ns}, nil
}
func (v *stubVault) RemoveMethod(context.Context, network.RemoveMethodRequest) error { return nil }

func TestServiceTermsAndVaultEnforcement(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	subj := uuid.New()
	profile := network.Profile{
		ID:        network.ProfileID(uuid.New()),
		Issuer:    "https://auth.example",
		TenantID:  uuid.New(),
		Subject:   &subj,
		ClaimedAt: &now,
		Status:    network.ProfileStatusActive,
	}

	t.Run("terms gate refuses unaccepted terms on SavePaymentMethod and EnsureLink", func(t *testing.T) {
		st := &stubStore{profile: profile}
		terms := &stubTerms{accepted: false}
		vault := &stubVault{ns: "net-vault", tok: "tok_single"}
		svc, err := network.NewService(network.ServiceOptions{
			Store: st,
			Vault: vault,
			Terms: terms,
			Now:   func() time.Time { return now },
		})
		require.NoError(t, err)

		_, err = svc.SavePaymentMethod(t.Context(), profile.ID, network.SavePaymentMethodParams{
			VaultTokenRef: "vref_1",
			TermsVersion:  "2026-12",
		})
		require.ErrorIs(t, err, network.ErrTermsNotAccepted)
		require.False(t, st.saveCalled)
		require.Equal(t, "2026-12", terms.gotVer)

		_, err = svc.EnsureLink(t.Context(), network.EnsureLinkParams{
			ProfileID:    profile.ID,
			MerchantID:   billing.MerchantID(uuid.New()),
			Method:       network.LinkMethodCheckout,
			TermsVersion: "2026-12",
		})
		require.ErrorIs(t, err, network.ErrTermsNotAccepted)
		require.False(t, st.ensureCalled)

		terms.accepted = true
		pm, err := svc.SavePaymentMethod(t.Context(), profile.ID, network.SavePaymentMethodParams{
			VaultTokenRef: "vref_1",
			TermsVersion:  "2026-12",
		})
		require.NoError(t, err)
		require.Equal(t, "net-vault", pm.VaultNamespace)
	})

	t.Run("AuthorizeCheckout requires vault and active method", func(t *testing.T) {
		pmID := network.PaymentMethodID(uuid.New())
		st := &stubStore{
			profile: profile,
			gotPM: network.PaymentMethod{
				ID:             pmID,
				ProfileID:      profile.ID,
				VaultNamespace: "net-vault",
				VaultTokenRef:  "vref_active",
				Status:         network.PaymentMethodStatusActive,
			},
		}
		svcNoVault, err := network.NewService(network.ServiceOptions{Store: st})
		require.NoError(t, err)
		_, _, err = svcNoVault.AuthorizeCheckout(t.Context(), profile.ID, pmID, billing.MerchantID(uuid.New()), billing.CustomerID(uuid.New()), false, "k1")
		require.True(t, errors.Is(err, network.ErrVaultRequired))

		svcWithVault, err := network.NewService(network.ServiceOptions{
			Store: st,
			Vault: &stubVault{ns: "net-vault", tok: "tok_ok"},
			Now:   func() time.Time { return now },
		})
		require.NoError(t, err)
		_, res, err := svcWithVault.AuthorizeCheckout(t.Context(), profile.ID, pmID, billing.MerchantID(uuid.New()), billing.CustomerID(uuid.New()), false, "k1")
		require.NoError(t, err)
		require.Equal(t, "tok_ok", res.Token)

		require.NoError(t, svcWithVault.PurgeProfile(t.Context(), profile.ID, time.Time{}, nil))
		require.True(t, now.Equal(st.purgeDeletedAt))
	})
}
