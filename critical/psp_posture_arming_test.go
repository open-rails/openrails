//go:build integration

package critical_test

import (
	"log/slog"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/providerposture"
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
			clock := clockwork.NewFakeClock()
			t.Cleanup(providerposture.Process().SetClock(clock.Now))
			gateway := nmimock.NewUnstarted(nmimock.Options{Clock: clock.Now})
			gateway.SetTestMode(false)
			merchantID, pspID := uuid.New(), uuid.New()
			client := func(securityKey string) *nmi.NMIClient {
				c, err := nmi.NewAccountClient(slog.Default(), merchantID, pspID, "critical-live-gateway", &config.NMIProviderSettings{SecurityKey: securityKey, Environment: config.EnvironmentLive})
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
			require.Eventually(t, func() bool {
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
			require.Eventually(t, func() bool { return probes() == 2 }, 10*time.Second, 10*time.Millisecond)
			// A changed declaration is proven again as it loads.
			_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{TakesNewPayments: ptr(true)})
			require.NoError(t, err)
			require.Eventually(t, func() bool { return probes() == 3 }, 10*time.Second, 10*time.Millisecond)

			product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "posture-download", DisplayName: "Download", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"download:owned"}})
			require.NoError(t, err)
			price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "posture-download", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 9_990_000}})
			require.NoError(t, err)
			buy := func(key string, want int) {
				t.Helper()
				input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(int64(9_990_000)), Reusable: ptr(false),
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
}
