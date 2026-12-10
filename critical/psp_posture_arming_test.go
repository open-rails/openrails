//go:build integration

package critical_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/providerposture"
	nmirail "github.com/open-rails/openrails/internal/rails/nmi"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/stretchr/testify/require"
)

// A PSP's environment is proven when its credentials are given or change and
// when it is armed again; the verdict stands until then. An account switched
// to another environment afterwards is its merchant's to correct.
func TestPSPPostureArming(t *testing.T) {
	t.Run("OR-J06-S08/an-armed-verdict-stands-until-the-credentials-change-or-the-psp-is-armed-again", func(t *testing.T) {
		t.Run("live-account-enters-test-mode", func(t *testing.T) {
			// A live PSP never runs beside a fake provider in an engine, so its
			// arming and write gate are driven directly against the gateway fixture.
			clock := newBusinessClock(t)
			t.Cleanup(providerposture.Process().SetClock(clock.Now))
			gateway := nmimock.NewUnstarted(nmimock.Options{Clock: clock.Now})
			gateway.SetTestMode(false)
			merchantID, pspID := uuid.New(), uuid.New()
			client := func(securityKey string) *nmi.NMIClient {
				c, err := nmi.NewAccountClient(slog.Default(), merchantID, pspID, "critical-live-gateway", &billing.NMIPSP{SecurityKey: securityKey, Environment: billing.EnvironmentLive})
				require.NoError(t, err)
				c.UseTransport(gateway)
				return c
			}
			sale := func(c *nmi.NMIClient) error {
				_, err := c.RunSale(t.Context(), nmi.SaleParams{PaymentToken: gateway.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), Amount: 999, Currency: "USD"})
				return err
			}
			refused := func(c *nmi.NMIClient) {
				t.Helper()
				err := sale(c)
				require.ErrorIs(t, err, providerposture.ErrDisarmed, "a live PSP whose account is in test mode would approve without moving money")
				require.ErrorIs(t, err, nmi.ErrNotDispatched)
			}
			probes := func() int { return gateway.Reads()["query:test_mode_status"] }
			verdict := func(c *nmi.NMIClient) providerposture.Verdict {
				t.Helper()
				status, known := providerposture.Process().Lookup(c.PostureKey())
				require.True(t, known)
				return status.Verdict
			}

			// Armed as its credentials are given (CreatePSP), the PSP writes on that proof.
			armed := client("critical-live-key")
			require.NoError(t, nmi.CheckEnvironmentArm(t.Context(), armed))
			require.NoError(t, sale(armed))
			require.Equal(t, 1, probes())

			// The account enters test mode: no write asks again, however long after.
			gateway.SetTestMode(true)
			clock.Advance(30 * 24 * time.Hour)
			require.NoError(t, sale(armed), "an armed verdict stands until the credentials change or the PSP is armed again")
			require.Equal(t, 1, probes())
			require.Equal(t, providerposture.Live, verdict(armed))
			require.Len(t, gateway.Sales(), 2)

			// Armed again (UpdatePSP with its credentials), the account is proven
			// and refused, and its writes stop before any bytes.
			require.ErrorIs(t, nmi.CheckEnvironmentArm(t.Context(), armed), nmi.ErrEnvironmentMismatch)
			require.Equal(t, 2, probes())
			require.Equal(t, providerposture.Simulated, verdict(armed))
			refused(armed)
			require.Equal(t, 2, probes(), "a disagreeing verdict stands until the PSP is armed again")

			// A changed key is proven as its configuration loads, and refused while
			// the account is in test mode.
			rotated := client("critical-live-key-rotated")
			status := rotated.VerifyPosture(t.Context())
			require.Equal(t, providerposture.Simulated, status.Verdict)
			require.ErrorIs(t, status.Error(), nmi.ErrEnvironmentMismatch)
			refused(rotated)
			require.Equal(t, 3, probes())
			require.Len(t, gateway.Sales(), 2)

			// Out of test mode, arming again proves it live and its writes resume.
			gateway.SetTestMode(false)
			require.NoError(t, nmi.CheckEnvironmentArm(t.Context(), rotated))
			require.NoError(t, sale(rotated))
			require.Equal(t, 4, probes())
			require.Len(t, gateway.Sales(), 3)
			require.Empty(t, gateway.Unexpected())
		})
		t.Run("test-account-leaves-test-mode", func(t *testing.T) {
			t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
			t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
			vault := vaulttest.New(t)
			a, journal := newNMIWorld(t, func(w *world) {
				t.Cleanup(providerposture.Process().SetClock(w.clock.Now))
				w.cfg.Vault = vault.Config()
				w.deps.Vault = vault.Client()
				for i := range w.cfg.Merchants {
					w.cfg.Merchants[i].MerchantDocument = billing.MerchantDocument{Slug: w.cfg.Merchants[i].Slug}
				}
			})
			probes := func() int { return journal.core.Reads()["query:test_mode_status"] }
			// The start-up verification, with no PSP yet, has finished.
			eventually(t, func() bool {
				for _, probe := range a.engine.Probes() {
					if probe.Name == "openrails_psp_posture" {
						return probe.Check(t.Context()) == nil
					}
				}
				return false
			}, 10*time.Second, 10*time.Millisecond)
			const securityKey = "critical-nmi-key"
			psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", billing.CreatePSPParams{
				Key: "nmi", Rail: billing.RailNMI, Environment: billing.EnvironmentTest, PSPAccount: billing.PSPAccount{GatewayID: "critical-gateway"},
				TokenizationKey: "critical-collect-key", Credentials: map[string]string{"security_key": securityKey, "webhook_signing_secret": "critical-nmi-webhook"},
			})
			require.NoError(t, err)
			// Arming proves the account, and so does the replica as it loads the new PSP.
			eventually(t, func() bool { return probes() == 2 }, 10*time.Second, 10*time.Millisecond)
			// A changed declaration is proven again as it loads.
			_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{TakesNewPayments: ptr(true)})
			require.NoError(t, err)
			eventually(t, func() bool { return probes() == 3 }, 10*time.Second, 10*time.Millisecond)

			product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "posture-download", DisplayName: "Download", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"download:owned"}})
			require.NoError(t, err)
			price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "posture-download", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(9_990_000)}})
			require.NoError(t, err)
			buy := func(key string, want int) {
				t.Helper()
				input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(9_990_000)), Reusable: ptr(false),
					Payment: &billing.PaymentParams{Token: journal.core.Tokenize(nmimock.Card{Brand: "mastercard", Last4: "5454", Exp: "1235"}), BillingDetails: billedTo("US", "10001")}}
				status, raw, err := a.do(t.Context(), http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
				require.NoError(t, err)
				require.Equal(t, want, status, string(raw))
			}
			buy("armed", http.StatusCreated)

			// The account leaves test mode: sales go on with no new proof.
			journal.core.SetTestMode(false)
			a.clock.Advance(2 * time.Hour)
			buy("still-armed", http.StatusCreated)
			require.Equal(t, 3, probes(), "an armed verdict stands until the credentials change or the PSP is armed again")
			journal.money(t, 2, 1998)

			// Armed again with its credentials, the account is proven and refused:
			// the PSP is no longer offered and sends nothing.
			_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{Credentials: map[string]string{"security_key": securityKey}})
			pspRefusal(t, err, http.StatusBadRequest, billing.CodePSPCredentialsRejected)
			require.Equal(t, 4, probes())
			buy("re-armed", http.StatusUnprocessableEntity)

			// A changed key is proven before it is written, and refused too.
			_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{Credentials: map[string]string{"security_key": "critical-nmi-key-rotated"}})
			pspRefusal(t, err, http.StatusBadRequest, billing.CodePSPCredentialsRejected)
			require.Equal(t, 5, probes())
			buy("rotation-refused", http.StatusUnprocessableEntity)
			require.Equal(t, 5, probes(), "a disagreeing verdict stands until the PSP is armed again")
			journal.money(t, 2, 1998)
			require.Len(t, journal.core.Sales(), 2)
		})
	})
	t.Run("OR-J06-S189/a-proven-live-verdict-survives-a-restart-while-the-query-api-is-down", func(t *testing.T) {
		// A restarted process starts with no verdict in memory: a live NMI key
		// proven before the restart stays armed while NMI's Query API cannot
		// prove it again. A later answer that disagrees ends the proof, and a
		// key never proven is not armed by another's proof.
		a, _ := newNMIWorld(t)
		rt := internalengine.Graph(a.engine).Runtime
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		var pspID uuid.UUID
		require.NoError(t, a.pool.QueryRow(ctx, "SELECT id FROM "+pgx.Identifier{a.schema, "psps"}.Sanitize()+" WHERE merchant_id = $1 AND rail = 'nmi'", a.alpha.MerchantID().UUID()).Scan(&pspID))
		// A live PSP never runs beside a fake provider in an engine, so its
		// client is driven directly against the gateway fixture.
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: a.clock.Now})
		gateway.SetTestMode(false)
		queryDown := false
		gateway.Intercept(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/query.php") }, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			if !queryDown {
				return serve(), nil
			}
			response := httptest.NewRecorder()
			response.WriteHeader(http.StatusServiceUnavailable)
			return response.Result(), nil
		})
		client := func(securityKey string) *nmi.NMIClient {
			c, err := nmi.NewAccountClient(slog.Default(), a.alpha.MerchantID().UUID(), pspID, "critical-live-gateway", &billing.NMIPSP{SecurityKey: securityKey, Environment: billing.EnvironmentLive})
			require.NoError(t, err)
			c.UseTransport(gateway)
			c.PostureProofs = nmirail.NewPostureProofs(rt.DB)
			return c
		}
		restarted := func(c *nmi.NMIClient) error {
			t.Helper()
			return providerposture.NewRegistry(func(int) time.Duration { return time.Minute }).Require(ctx, c.PostureKey(), c.PostureCheck())
		}
		live := client("critical-live-key-proven")
		require.Equal(t, providerposture.Live, live.VerifyPosture(ctx).Verdict)

		queryDown = true
		require.NoError(t, restarted(live), "a restart during a Query API outage keeps the proven live verdict")
		require.ErrorIs(t, restarted(client("critical-live-key-unproven")), providerposture.ErrDisarmed, "a proof arms only its own key")

		// NMI answers that the account is in test mode: the proof ends, and a
		// restart during the next outage is disarmed.
		queryDown = false
		gateway.SetTestMode(true)
		require.Equal(t, providerposture.Simulated, live.VerifyPosture(ctx).Verdict)
		queryDown = true
		require.ErrorIs(t, restarted(live), providerposture.ErrDisarmed)
		require.Empty(t, gateway.Unexpected())
	})
	t.Run("OR-J06-S190/a-custodian-proxy-keeps-a-proven-live-verdict-across-a-restart", func(t *testing.T) {
		a, _ := newNMIWorld(t)
		rt := internalengine.Graph(a.engine).Runtime
		mid := a.alpha.MerchantID()
		ctx := merchant.WithID(t.Context(), mid)
		var pspID uuid.UUID
		require.NoError(t, a.pool.QueryRow(ctx, "SELECT id FROM "+pgx.Identifier{a.schema, "psps"}.Sanitize()+" WHERE merchant_id = $1 AND rail = 'nmi'", mid.UUID()).Scan(&pspID))

		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: a.clock.Now})
		gateway.SetTestMode(false)
		const accountID = "critical-live-gateway"
		settings := &billing.NMIPSP{SecurityKey: "critical-live-key-proven", Environment: billing.EnvironmentLive}
		direct, err := nmi.NewAccountClient(slog.Default(), mid.UUID(), pspID, accountID, settings)
		require.NoError(t, err)
		direct.UseTransport(gateway)
		direct.PostureProofs = nmirail.NewPostureProofs(rt.DB)
		require.Equal(t, providerposture.Live, direct.VerifyPosture(ctx).Verdict)

		factory := &nmirail.NMIFactory{Proofs: nmirail.NewPostureProofs(rt.DB), Log: slog.Default()}
		proxy, err := factory.ProxyPosture(mid, merchants.PSPScope{ID: pspID, AccountID: accountID}, settings)
		require.NoError(t, err)
		proxy.UseTransport(gateway)
		require.Equal(t, direct.PostureKey(), proxy.PostureKey())
		gateway.Intercept(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/query.php") }, func(*http.Request, func() *http.Response) (*http.Response, error) {
			response := httptest.NewRecorder()
			response.WriteHeader(http.StatusServiceUnavailable)
			return response.Result(), nil
		})
		restarted := providerposture.NewRegistry(func(int) time.Duration { return time.Minute })
		require.NoError(t, restarted.Require(ctx, proxy.PostureKey(), proxy.PostureCheck()))
	})
}
