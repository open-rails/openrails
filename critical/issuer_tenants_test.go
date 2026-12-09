//go:build integration

package critical_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/stretchr/testify/require"
)

// One AuthKit signs every tenant's users as one issuer, the tenant a claim of
// the token: merchants sharing the issuer each name the tenants whose users
// are theirs. It is configuration; nothing is stored.
func TestIssuerTenants(t *testing.T) {
	t.Run("OR-J01-S68/merchants-sharing-an-issuer-serve-only-the-tenants-they-name", func(t *testing.T) {
		a := newAuthorityWorld(t)
		users := map[iam.TenantID]authtest.User{a.tenant: a.alice}
		tokens := map[iam.TenantID]string{a.tenant: a.aliceToken}
		wholesale, artists, stranger := iam.NewTenantID(), iam.NewTenantID(), iam.NewTenantID()
		for _, tenant := range []iam.TenantID{wholesale, artists, stranger} {
			slug := "critical-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
			require.NoError(t, a.auth.Tenants().Create(t.Context(), iam.Tenant{ID: tenant, Slug: slug}))
			view, err := a.auth.ForTenant(t.Context(), tenant)
			require.NoError(t, err)
			name := "user" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			email := name + "@example.com"
			u, err := view.Users().Create(t.Context(), iam.NewUser{Email: email, Username: name, Password: authtest.Password, EmailVerified: true})
			require.NoError(t, err)
			users[tenant] = authtest.User{User: u, Email: email, Password: authtest.Password}
			tokens[tenant] = signInOn(t, a.auth.APIBase(), a.auth.PublicAPIBase(), view.Handler(), users[tenant]).AccessToken
		}
		// alpha takes two tenants' users, beta a third's; the fourth is no one's.
		for slug, tenants := range map[string][]iam.TenantID{"alpha": {a.tenant, wholesale}, "beta": {artists}} {
			m := cfgMerchant(a.cfg, slug)
			m.Issuer, m.Tenants = authtest.Issuer, nil
			for _, tenant := range tenants {
				m.Tenants = append(m.Tenants, tenant.String())
			}
			setCfgMerchant(&a.cfg, slug, m)
		}
		a.restart(t)

		for tenant, merchant := range map[iam.TenantID]*openrails.Client{a.tenant: a.alpha, wholesale: a.alpha, artists: a.beta} {
			status, raw := a.request(t, http.MethodGet, "/v1/me", tokens[tenant], nil)
			require.Equal(t, http.StatusOK, status, "tenant %s: %s", tenant, raw)
			customer := billing.CustomerID(uuid.MustParse(users[tenant].ID))
			for _, other := range []*openrails.Client{a.alpha, a.beta} {
				_, err := other.Customers().Get(t.Context(), customer)
				if other.MerchantID() == merchant.MerchantID() {
					require.NoError(t, err, "tenant %s's user is the customer of the merchant naming it", tenant)
				} else {
					require.ErrorIs(t, err, billing.ErrNotFound, "tenant %s's user is no other merchant's customer", tenant)
				}
			}
		}
		status, raw := a.request(t, http.MethodGet, "/v1/me", tokens[stranger], nil)
		require.Equal(t, http.StatusForbidden, status, "a tenant no merchant names reaches none: %s", raw)
		require.Contains(t, string(raw), `"code":"merchant_unresolved"`)
	})
	t.Run("OR-J01-S69/an-issuer-that-does-not-pick-one-merchant-refuses-new", func(t *testing.T) {
		w := newWorld(t)
		const issuer = "https://accounts.critical.invalid"
		one, two := uuid.NewString(), uuid.NewString()
		for _, refused := range []struct {
			name         string
			alpha, beta  []string
			alphaIssuer  string
			wantContains string
		}{
			{"two merchants name one tenant", []string{one}, []string{two, one}, issuer, "both name tenant " + one},
			{"one names no tenants beside another", nil, []string{two}, issuer, "names no tenants"},
			{"neither names a tenant", nil, nil, issuer, "names no tenants"},
			{"a tenant that is not a canonical UUID", []string{strings.ToUpper(one)}, []string{two}, issuer, "is not a canonical UUID"},
			{"a tenant without an issuer", []string{one}, nil, "", "without an issuer"},
			{"one issuer spelled two ways", nil, []string{two}, "https://ACCOUNTS.critical.invalid/", "names no tenants"},
		} {
			cfg := tenantConfig(w, refused.alphaIssuer, refused.alpha, issuer, refused.beta)
			engine, err := embedded.New(t.Context(), cfg, w.deps)
			require.Nil(t, engine, refused.name)
			require.ErrorContains(t, err, refused.wantContains, refused.name)
		}
		// Different tenants of one issuer start.
		cfg := tenantConfig(w, issuer, []string{one}, issuer, []string{two})
		require.NoError(t, w.engine.Close(t.Context()))
		var err error
		w.engine, err = embedded.New(t.Context(), cfg, w.deps)
		require.NoError(t, err)
		for _, slug := range []string{"alpha", "beta"} {
			_, err := declaredMerchant(w.engine, slug)
			require.NoError(t, err, slug)
		}
	})
}

// tenantConfig is w's configuration with alpha and beta, their units kept,
// signing in at these issuers' tenants.
func tenantConfig(w *world, alphaIssuer string, alphaTenants []string, betaIssuer string, betaTenants []string) embedded.Config {
	cfg := w.cfg
	cfg.Merchants = nil
	for _, m := range []struct {
		slug, issuer string
		tenants      []string
	}{{"alpha", alphaIssuer, alphaTenants}, {"beta", betaIssuer, betaTenants}} {
		declaration := cfgMerchant(w.cfg, m.slug)
		declaration.Issuer, declaration.Tenants = m.issuer, m.tenants
		setCfgMerchant(&cfg, m.slug, declaration)
	}
	return cfg
}
