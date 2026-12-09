//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"
)

// A webhook URL names a PSP's account but not its money class. A live PSP is
// never declared beside a fake provider or a test seam, so these worlds wire
// none: provider writes stay read-only and no worker runs, so nothing reaches a
// provider, and the clock is the real one. A delivery's effect is the wake it
// queues, which names the PSP it was routed to.
func newAccountClassWorld(t *testing.T, alpha, beta billing.PSPs, configure ...func(*world)) *authorityWorld {
	t.Helper()
	return newAuthorityWorld(t, func(w *world) {
		w.deps.Clock, w.deps.FXTransport = nil, nil
		for slug, psps := range map[string]billing.PSPs{"alpha": alpha, "beta": beta} {
			declaration := cfgMerchant(w.cfg, slug)
			declaration.PSPs = psps
			setCfgMerchant(&w.cfg, slug, declaration)
		}
		for _, change := range configure {
			change(w)
		}
	})
}

// restartWith boots the world's engine again with change applied to its
// configuration, behind a new server the remote clients follow.
func (a *authorityWorld) restartWith(t *testing.T, change func(*embedded.Config)) {
	t.Helper()
	a.server.Close()
	require.NoError(t, a.engine.Close(context.Background()))
	change(&a.cfg)
	var err error
	a.engine, err = embedded.New(t.Context(), a.cfg, a.deps)
	require.NoError(t, err)
	a.alpha, err = declaredMerchant(a.engine, "alpha")
	require.NoError(t, err)
	a.beta, err = declaredMerchant(a.engine, "beta")
	require.NoError(t, err)
	a.serve(t)
	a.alphaRemote = a.remote(t, a.alpha.MerchantID(), a.alphaKey.Secret)
	a.betaRemote = a.remote(t, a.beta.MerchantID(), a.betaKey.Secret)
}

func pspIDs(t *testing.T, c *openrails.Client) map[string]uuid.UUID {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), c, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	out := map[string]uuid.UUID{}
	for _, psp := range page.Items {
		out[psp.Key] = uuid.UUID(psp.ID)
	}
	return out
}

func stripeCatalogNotice(t *testing.T, id, product string, livemode bool) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{"id": id, "object": "event", "type": "product.updated", "created": time.Now().Unix(), "livemode": livemode,
		"data": map[string]any{"object": map[string]any{"id": product, "object": "product"}}})
	require.NoError(t, err)
	return body
}

func nmiRecurringNotice(t *testing.T, a *authorityWorld, gateway, id, schedule, secret string) (int, string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"event_id": id, "event_type": "recurring.subscription.update", "event_body": map[string]any{"subscription_id": schedule, "merchant": map[string]string{"id": gateway}}})
	require.NoError(t, err)
	at := fmt.Sprint(time.Now().Unix())
	h := hmac.New(sha256.New, []byte(secret))
	_, _ = h.Write([]byte(at + "."))
	_, _ = h.Write(body)
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.server.URL+"/v1/webhooks/nmi/"+gateway, bytes.NewReader(body))
	require.NoError(t, err)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Webhook-Signature", "t="+at+",s="+hex.EncodeToString(h.Sum(nil)))
	response, err := a.server.Client().Do(r)
	require.NoError(t, err)
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, string(raw)
}

// woken is the PSP each queued wake of kind names, by the object it reads.
func woken(t *testing.T, fleet *river.Client[pgx.Tx], kind string) map[string]uuid.UUID {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(kind).First(100))
	require.NoError(t, err)
	out := map[string]uuid.UUID{}
	for _, job := range jobs.Jobs {
		var args struct {
			PSPID     uuid.UUID `json:"psp_id"`
			Ref       string    `json:"ref"`
			Reference string    `json:"subscription_reference"`
		}
		require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
		out[args.Ref+args.Reference] = args.PSPID
	}
	return out
}

func TestWebhookAccountClasses(t *testing.T) {
	t.Run("OR-J28-S06/another-merchants-claim-in-the-other-class-is-refused-and-the-owners-webhooks-keep-working", func(t *testing.T) {
		a := newAccountClassWorld(t, billing.PSPs{
			"stripe": embedded.StripePSP{AccountID: "acct_owned", Environment: billing.EnvironmentLive, SecretKey: "sk_live_owner", WebhookSigningSecret: "whsec_owner"}.PSPConfig(),
		}, nil, func(w *world) {
			declaration := cfgMerchant(w.cfg, "alpha")
			declaration.CardVaults = billing.CardVaults{"cards": {Kind: "basis_theory", Environment: "live", AccountID: "00000000-0000-4000-8000-0000000000c1",
				Settings: map[string]any{"public_api_key": "public-owner"}, Secrets: map[string]string{"api_key": "private-owner"}}}
			setCfgMerchant(&w.cfg, "alpha", declaration)
		})
		owner := pspIDs(t, a.alpha)["stripe"]
		require.NotEqual(t, uuid.Nil, owner)
		delivered := func(id, product string) {
			t.Helper()
			body := stripeCatalogNotice(t, id, product, true)
			status, raw := callback(t, a, "acct_owned", body, stripeSignature(body, "whsec_owner"))
			require.Equal(t, http.StatusOK, status, raw)
		}
		delivered("evt_before_claims", "prod_before_claims")

		a.restartWith(t, func(cfg *embedded.Config) {
			declaration := cfgMerchant(*cfg, "beta")
			declaration.Environment = billing.MerchantEnvironmentTest
			declaration.PSPs = billing.PSPs{"squat": embedded.StripePSP{AccountID: "acct_owned", Environment: billing.EnvironmentTest, SecretKey: "sk_test_squat", WebhookSigningSecret: "whsec_squat"}.PSPConfig()}
			declaration.CardVaults = billing.CardVaults{"cards": {Kind: "basis_theory", Environment: "test", AccountID: "00000000-0000-4000-8000-0000000000c1",
				Settings: map[string]any{"public_api_key": "public-squat"}, Secrets: map[string]string{"api_key": "private-squat"}}}
			setCfgMerchant(cfg, "beta", declaration)
		})
		betaTest, err := declaredMerchant(a.engine, "beta:test")
		require.NoError(t, err)
		require.Empty(t, pspIDs(t, betaTest), "a file-declared claim of another merchant's account in the other class is not served")
		require.Equal(t, map[string]uuid.UUID{"stripe": owner}, pspIDs(t, a.alpha))
		betaTestRemote := a.remote(t, betaTest.MerchantID(), a.betaKey.Secret)
		_ = betaTestRemote
		custodians, err := invoke[*billing.ListPage[billing.CardVault]](t.Context(), betaTest, "ListCardVaults")
		require.NoError(t, err)
		require.Empty(t, custodians.Items, "a custodian tenant another merchant holds in the other class is not served")
		custodians, err = invoke[*billing.ListPage[billing.CardVault]](t.Context(), a.alphaRemote, "ListCardVaults")
		require.NoError(t, err)
		require.Len(t, custodians.Items, 1)

		fleet := hostFleet(t, a.world)
		delivered("evt_after_claims", "prod_after_claims")
		squat := stripeCatalogNotice(t, "evt_squat", "prod_squat", false)
		status, raw := callback(t, a, "acct_owned", squat, stripeSignature(squat, "whsec_squat"))
		require.Equal(t, http.StatusUnauthorized, status, raw)
		require.Equal(t, map[string]uuid.UUID{"prod_before_claims": owner, "prod_after_claims": owner}, woken(t, fleet, "openrails.provider_object_observe"))
	})
	t.Run("OR-J28-S07/one-merchants-live-and-test-psps-on-one-account-each-receive-their-own-events", func(t *testing.T) {
		t.Run("stripe", func(t *testing.T) {
			a := newAccountClassWorld(t, billing.PSPs{
				"stripe-live": embedded.StripePSP{AccountID: "acct_classes", Environment: billing.EnvironmentLive, SecretKey: "sk_live_classes", WebhookSigningSecret: "whsec_live_classes"}.PSPConfig(),
				"one-live":    embedded.StripePSP{AccountID: "acct_one_secret", Environment: billing.EnvironmentLive, SecretKey: "sk_live_one", WebhookSigningSecret: "whsec_one_secret"}.PSPConfig(),
			}, nil, func(w *world) {
				w.cfg.Merchants = append(w.cfg.Merchants, billing.MerchantDeclaration{MerchantDocument: billing.MerchantDocument{
					Slug: "alpha", Environment: billing.MerchantEnvironmentTest, DisplayName: "Alpha Test",
					PSPs: billing.PSPs{
						"stripe-test": embedded.StripePSP{AccountID: "acct_classes", Environment: billing.EnvironmentTest, SecretKey: "sk_test_classes", WebhookSigningSecret: "whsec_test_classes"}.PSPConfig(),
						"one-test":    embedded.StripePSP{AccountID: "acct_one_secret", Environment: billing.EnvironmentTest, SecretKey: "sk_test_one", WebhookSigningSecret: "whsec_one_secret"}.PSPConfig(),
					},
				}})
			})
			alphaTest, err := declaredMerchant(a.engine, "alpha:test")
			require.NoError(t, err)
			liveIDs := pspIDs(t, a.alpha)
			testIDs := pspIDs(t, alphaTest)
			require.Len(t, liveIDs, 2)
			require.Len(t, testIDs, 2)
			fleet := hostFleet(t, a.world)
			for _, d := range []struct {
				account, id, product, secret string
				livemode                     bool
			}{
				{"acct_classes", "evt_live", "prod_live", "whsec_live_classes", true},
				{"acct_classes", "evt_test", "prod_test", "whsec_test_classes", false},
				// One secret verifies both: Stripe's livemode says which.
				{"acct_one_secret", "evt_one_live", "prod_one_live", "whsec_one_secret", true},
				{"acct_one_secret", "evt_one_test", "prod_one_test", "whsec_one_secret", false},
			} {
				body := stripeCatalogNotice(t, d.id, d.product, d.livemode)
				status, raw := callback(t, a, d.account, body, stripeSignature(body, d.secret))
				require.Equal(t, http.StatusOK, status, raw)
			}
			for _, refused := range []struct{ id, secret string }{{"evt_forged", "whsec_foreign"}, {"evt_unsigned", ""}} {
				body := stripeCatalogNotice(t, refused.id, "prod_refused", true)
				signature := ""
				if refused.secret != "" {
					signature = stripeSignature(body, refused.secret)
				}
				status, raw := callback(t, a, "acct_classes", body, signature)
				require.Equal(t, http.StatusUnauthorized, status, raw)
			}
			require.Equal(t, map[string]uuid.UUID{
				"prod_live": liveIDs["stripe-live"], "prod_test": testIDs["stripe-test"],
				"prod_one_live": liveIDs["one-live"], "prod_one_test": testIDs["one-test"],
			}, woken(t, fleet, "openrails.provider_object_observe"))
		})
		t.Run("nmi", func(t *testing.T) {
			a := newAccountClassWorld(t, billing.PSPs{
				"nmi-live": embedded.NMIPSP{GatewayID: "classes-gateway", Environment: billing.EnvironmentLive, SecurityKey: "live-security-key", WebhookSigningSecret: "nmi-live-secret"}.PSPConfig(),
			}, nil, func(w *world) {
				w.cfg.Merchants = append(w.cfg.Merchants, billing.MerchantDeclaration{MerchantDocument: billing.MerchantDocument{
					Slug: "alpha", Environment: billing.MerchantEnvironmentTest, DisplayName: "Alpha Test",
					PSPs: billing.PSPs{
						"nmi-test": embedded.NMIPSP{GatewayID: "classes-gateway", Environment: billing.EnvironmentTest, SecurityKey: "test-security-key", WebhookSigningSecret: "nmi-test-secret"}.PSPConfig(),
					},
				}})
			})
			alphaTest, err := declaredMerchant(a.engine, "alpha:test")
			require.NoError(t, err)
			liveIDs := pspIDs(t, a.alpha)
			testIDs := pspIDs(t, alphaTest)
			require.Len(t, liveIDs, 1)
			require.Len(t, testIDs, 1)
			fleet := hostFleet(t, a.world)
			status, raw := nmiRecurringNotice(t, a, "classes-gateway", "evt_nmi_live", "schedule-live", "nmi-live-secret")
			require.Equal(t, http.StatusOK, status, raw)
			status, raw = nmiRecurringNotice(t, a, "classes-gateway", "evt_nmi_test", "schedule-test", "nmi-test-secret")
			require.Equal(t, http.StatusOK, status, raw)
			status, raw = nmiRecurringNotice(t, a, "classes-gateway", "evt_nmi_forged", "schedule-forged", "nmi-foreign-secret")
			require.Equal(t, http.StatusUnauthorized, status, raw)
			require.Equal(t, map[string]uuid.UUID{"schedule-live": liveIDs["nmi-live"], "schedule-test": testIDs["nmi-test"]}, woken(t, fleet, "openrails.subscription_converge"))
		})
	})
	t.Run("OR-J28-S28/each-rail-reads-a-webhook-up-to-its-cap-and-solana-or-an-unknown-rail-takes-none", func(t *testing.T) {
		a := newAccountClassWorld(t, nil, nil)
		// sized is a JSON body of exactly n bytes that names no account.
		sized := func(n int) json.RawMessage {
			return json.RawMessage(`{"p":"` + strings.Repeat("x", n-len(`{"p":""}`)) + `"}`)
		}
		for _, rail := range []struct {
			path   string
			cap    int
			atCap  int
			reason string
		}{
			{"/v1/webhooks/nmi/caps-gateway", 64 << 10, http.StatusBadRequest, "NMI webhook payload is missing merchant account identity"},
			{"/v1/webhooks/stripe/acct_caps", 256 << 10, http.StatusUnauthorized, "Invalid webhook signature"},
			{"/v1/webhooks/basis_theory/00000000-0000-4000-8000-0000000000ca", 64 << 10, http.StatusBadRequest, "Basis Theory webhook payload is missing tenant identity"},
		} {
			t.Run(strings.Split(rail.path, "/")[3], func(t *testing.T) {
				status, raw := a.request(t, http.MethodPost, rail.path, "", sized(rail.cap+1))
				require.Equal(t, http.StatusRequestEntityTooLarge, status, string(raw))
				require.Contains(t, string(raw), `"request_body_too_large"`)
				status, raw = a.request(t, http.MethodPost, rail.path, "", sized(rail.cap))
				require.Equal(t, rail.atCap, status, "a body at the cap is read: %s", raw)
				require.Contains(t, string(raw), rail.reason)
			})
		}
		t.Run("no-ingestor", func(t *testing.T) {
			for _, path := range []string{"/v1/webhooks/solana/caps-treasury", "/v1/webhooks/paypal/caps-account"} {
				status, raw := a.request(t, http.MethodPost, path, "", sized(64))
				require.Equal(t, http.StatusUnauthorized, status, "%s: %s", path, raw)
				require.Contains(t, string(raw), `"authentication_required"`)
			}
		})
	})
	t.Run("OR-J28-S26/a-ccbill-account-another-merchant-holds-in-the-other-class-is-refused-archived-or-superseded", func(t *testing.T) {
		// A CCBill postback is signed by nothing and names no money class:
		// another merchant's PSP of the account in the other class would
		// verify alpha's tokenless postbacks too, archived or not.
		// Owner decision (2026-12-06): Disabled (archived) PSPs stop all reads,
		// writes, and webhook processing immediately (returning 200 ignored) while
		// still holding the CCBill account against another merchant;
		// takes_new_payments=false is the draining control.
		owned := func(accnum string, archived bool, takesNew *bool) billing.PSPConfig {
			return embedded.CCBillPSP{ClientAccnum: accnum, Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentLive, Salts: map[string]string{"0000": "critical-ccbill-salt"}, Archived: archived, TakesNewPayments: takesNew}.PSPConfig()
		}
		for name, release := range map[string]billing.PSPs{
			// Alpha drains it: its members' postbacks still come.
			"draining": {"ccbill": owned("999999", false, ptr(false))},
			// Alpha archives it: another merchant still cannot claim it, and its postbacks are ignored.
			"archived": {"ccbill": owned("999999", true, nil)},
			// Alpha's label names another account: the account is superseded.
			"superseded": {"ccbill": owned("999998", false, nil)},
			// Alpha's documents no longer declare it.
			"undeclared": {},
		} {
			t.Run(name, func(t *testing.T) {
				a := newAccountClassWorld(t, billing.PSPs{"ccbill": owned("999999", false, nil)}, nil, func(w *world) { w.cfg.TrustedProxies = []string{"127.0.0.1/32", "::1/128"} })
				owner := pspIDs(t, a.alpha)["ccbill"]
				require.NotEqual(t, uuid.Nil, owner)
				a.restartWith(t, func(cfg *embedded.Config) {
					declaration := cfgMerchant(*cfg, "alpha")
					declaration.PSPs = release
					setCfgMerchant(cfg, "alpha", declaration)
				})
				a.restartWith(t, func(cfg *embedded.Config) {
					declaration := cfgMerchant(*cfg, "beta")
					declaration.Environment = billing.MerchantEnvironmentTest
					declaration.PSPs = billing.PSPs{"squat": embedded.CCBillPSP{ClientAccnum: "999999", Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentSandbox, Salts: map[string]string{"0000": "critical-ccbill-squat"}}.PSPConfig()}
					setCfgMerchant(cfg, "beta", declaration)
				})
				betaTest, err := declaredMerchant(a.engine, "beta:test")
				require.NoError(t, err)
				require.Empty(t, pspIDs(t, betaTest), "another merchant's claim of the account in the other class is not served")

				status, body := ccbillTokenNotice(t, a, "ccbill", "", "64.38.212.10", "UserReactivationProbe", nil)
				switch name {
				case "draining":
					require.Equal(t, http.StatusOK, status, "the draining owner takes its postback: %s", body)
					require.Equal(t, []uuid.UUID{owner}, webhookAccepted(t, a.world))
					return
				case "archived":
					require.Equal(t, http.StatusOK, status, "archived PSP returns 200 ignored: %s", body)
					require.Contains(t, body, `"status":"ignored"`)
					require.Empty(t, webhookAccepted(t, a.world), "archived PSP stops webhook processing immediately")
					return
				}
				require.NotEqual(t, http.StatusOK, status, body)
				require.Empty(t, webhookAccepted(t, a.world), "no other merchant takes the account's postbacks")
			})
		}
	})
}
