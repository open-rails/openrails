//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/stretchr/testify/require"
)

const (
	ccbillToken         = "critical-ccbill-webhook-token-0123456789"
	ccbillPreviousToken = "critical-ccbill-previous-token-0123456789"
	ccbillWrongToken    = "critical-ccbill-wrong-webhook-token-0123"
)

// ccbillTokenWorld is ccbillWebhookWorld behind the merchant's own proxy
// (loopback), its CCBill PSP declared by declare.
func ccbillTokenWorld(t *testing.T, declare func(w *world, psp *billing.CCBillPSP)) *authorityWorld {
	t.Helper()
	return ccbillWebhookWorld(t, func(w *world) {
		w.cfg.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
		psp := billing.CCBillPSP{ClientAccnum: "999999", Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentSandbox, Salts: map[string]string{"0000": "critical-ccbill-salt"}}
		declare(w, &psp)
		m := cfgMerchant(w.cfg, "alpha")
		m.PSPs = billing.PSPs{"ccbill": psp.PSPConfig()}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
}

// ccbillTokenNotice posts a CCBill webhook for 999999 (subaccount 0000) to its URL with
// token as the last path segment ("" posts to the tokenless URL), from the
// address forwardedFor names ("" the loopback proxy itself).
func ccbillTokenNotice(t *testing.T, a *authorityWorld, rail, token, forwardedFor, eventType string, fields map[string]any) (int, string) {
	t.Helper()
	headers := map[string]string{}
	if forwardedFor != "" {
		headers["X-Forwarded-For"] = forwardedFor
	}
	return ccbillNoticeWithHeaders(t, a, rail, token, headers, eventType, fields)
}

// ccbillNoticeWithHeaders is ccbillTokenNotice with the request's proxy
// headers given whole.
func ccbillNoticeWithHeaders(t *testing.T, a *authorityWorld, rail, token string, headers map[string]string, eventType string, fields map[string]any) (int, string) {
	t.Helper()
	body := map[string]any{"clientAccnum": "999999", "clientSubacc": "0000", "timestamp": a.clock.Now().UTC().Format(time.DateTime)}
	for k, v := range fields {
		body[k] = v
	}
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	path := "/v1/webhooks/" + rail + "/999999"
	if token != "" {
		path += "/" + token
	}
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.server.URL+path+"?eventType="+eventType, bytes.NewReader(raw))
	require.NoError(t, err)
	r.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	response, err := a.server.Client().Do(r)
	require.NoError(t, err)
	defer response.Body.Close()
	out, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, string(out)
}

// ccbillProbe is a delivery of an event type OpenRails takes no action on:
// accepted once the delivery is authenticated.
func ccbillProbe(t *testing.T, a *authorityWorld, token string) (int, string) {
	t.Helper()
	return ccbillTokenNotice(t, a, "ccbill", token, "", "UserReactivationProbe", nil)
}

// webhookAccepted are the PSPs a verified webhook reached.
func webhookAccepted(t *testing.T, w *world) []uuid.UUID {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT psp_id FROM "+pgx.Identifier{w.schema, "psp_sync_state"}.Sanitize()+" WHERE last_webhook_at IS NOT NULL AND psp_id IS NOT NULL ORDER BY psp_id")
	require.NoError(t, err)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	return ids
}

func requireInvalidToken(t *testing.T, status int, body string) {
	t.Helper()
	require.Equal(t, http.StatusUnauthorized, status, body)
	require.Contains(t, body, `"authentication_required"`)
	require.Contains(t, body, "Invalid webhook token")
}

func TestCCBillWebhookToken(t *testing.T) {
	t.Run("OR-J28-S17/a-declared-webhook-token-is-required-and-the-source-address-still-is", func(t *testing.T) {
		a := ccbillTokenWorld(t, func(_ *world, psp *billing.CCBillPSP) { psp.WebhookToken = ccbillToken })
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		due := now.Add(-time.Hour)
		tokened := func(event string, fields map[string]any) (int, string) {
			return ccbillTokenNotice(t, a, "ccbill", ccbillToken, "", event, fields)
		}
		importLegacyCCBillVia(t, a, now, tokened)(legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", due))
		next := due.Add(720 * time.Hour)
		renewal := map[string]any{"subscriptionId": ccbillProvider, "transactionId": "0912233445566778801", "billedAmount": "10.00", "billedCurrencyCode": "840",
			"timestamp": now.Format(time.DateTime), "nextRenewalDate": next.Format(time.DateOnly), "cardType": "VISA", "last4": "1111"}

		status, body := ccbillTokenNotice(t, a, "ccbill", "", "", "RenewalSuccess", renewal)
		requireInvalidToken(t, status, body)
		status, body = ccbillTokenNotice(t, a, "ccbill", ccbillWrongToken, "", "RenewalSuccess", renewal)
		requireInvalidToken(t, status, body)
		status, body = ccbillTokenNotice(t, a, "ccbill", ccbillToken, "203.0.113.5", "RenewalSuccess", renewal)
		require.Equal(t, http.StatusForbidden, status, "the token never replaces the source address: %s", body)
		require.True(t, onlySubscription(t, a.alpha, alice).CurrentPeriodEndsAt.Equal(ccbillPaidThrough(due)), "a refused renewal extends nothing")
		require.Empty(t, ccbillPayments(t, a.world, alice)["912233445566778801"])

		status, body = ccbillTokenNotice(t, a, "ccbill", ccbillToken, "", "RenewalSuccess", renewal)
		require.Equal(t, http.StatusOK, status, body)
		sub := onlySubscription(t, a.alpha, alice)
		require.True(t, sub.CurrentPeriodEndsAt.Equal(time.Date(next.Year(), next.Month(), next.Day(), 23, 59, 59, 0, time.UTC)), "paid through %s", sub.CurrentPeriodEndsAt)
		require.EqualValues(t, 10_000_000, ccbillPayments(t, a.world, alice)["912233445566778801"])
	})
	t.Run("OR-J28-S18/a-rotated-out-webhook-token-verifies-only-inside-its-overlap", func(t *testing.T) {
		a := ccbillTokenWorld(t, func(w *world, psp *billing.CCBillPSP) {
			psp.WebhookToken = ccbillToken
			psp.RetiringWebhookSecrets = []billing.RetiringSecret{{
				Value:     ccbillPreviousToken,
				ExpiresAt: w.clock.Now().Add(time.Hour),
			}}
		})
		status, body := ccbillProbe(t, a, ccbillPreviousToken)
		require.Equal(t, http.StatusOK, status, body)
		status, body = ccbillProbe(t, a, ccbillToken)
		require.Equal(t, http.StatusOK, status, body)
		a.clock.Advance(time.Hour)
		status, body = ccbillProbe(t, a, ccbillPreviousToken)
		requireInvalidToken(t, status, body)
		status, body = ccbillProbe(t, a, ccbillToken)
		require.Equal(t, http.StatusOK, status, body)
	})
	t.Run("OR-J28-S19/without-a-declared-token-the-tokenless-url-works-and-the-token-url-is-refused", func(t *testing.T) {
		a := ccbillTokenWorld(t, func(*world, *billing.CCBillPSP) {})
		status, body := ccbillProbe(t, a, "")
		require.Equal(t, http.StatusOK, status, body)
		status, body = ccbillProbe(t, a, ccbillToken)
		requireInvalidToken(t, status, body)
	})
	t.Run("OR-J28-S20/require-webhook-token-false-admits-a-tokenless-delivery-never-a-wrong-token", func(t *testing.T) {
		a := ccbillTokenWorld(t, func(_ *world, psp *billing.CCBillPSP) {
			psp.WebhookToken, psp.RequireWebhookToken = ccbillToken, ptr(false)
		})
		status, body := ccbillProbe(t, a, "")
		require.Equal(t, http.StatusOK, status, body)
		status, body = ccbillProbe(t, a, ccbillToken)
		require.Equal(t, http.StatusOK, status, body)

		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		due := now.Add(-time.Hour)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", due))
		status, body = ccbillTokenNotice(t, a, "ccbill", ccbillWrongToken, "", "RenewalSuccess", map[string]any{"subscriptionId": ccbillProvider,
			"transactionId": "0912233445566778801", "billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": now.Format(time.DateTime),
			"nextRenewalDate": due.Add(720 * time.Hour).Format(time.DateOnly), "cardType": "VISA", "last4": "1111"})
		requireInvalidToken(t, status, body)
		require.True(t, onlySubscription(t, a.alpha, alice).CurrentPeriodEndsAt.Equal(ccbillPaidThrough(due)), "a wrong token's renewal extends nothing")
		require.Empty(t, ccbillPayments(t, a.world, alice)["912233445566778801"])
	})
	t.Run("OR-J28-S22/a-tokenless-delivery-is-never-handed-to-a-sibling-psp-without-a-token", func(t *testing.T) {
		a := newAccountClassWorld(t, billing.PSPs{
			"ccbill-live": billing.CCBillPSP{ClientAccnum: "999999", Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentLive, Salts: map[string]string{"0000": "critical-ccbill-salt"}, WebhookToken: ccbillToken}.PSPConfig(),
		}, nil, func(w *world) {
			w.cfg.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
			w.cfg.Merchants = append(w.cfg.Merchants, billing.MerchantDeclaration{MerchantDocument: billing.MerchantDocument{
				Slug: "alpha", Environment: billing.MerchantEnvironmentTest, DisplayName: "Alpha Test",
				PSPs: billing.PSPs{
					"ccbill-sandbox": billing.CCBillPSP{ClientAccnum: "999999", Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentSandbox, Salts: map[string]string{"0000": "critical-ccbill-salt"}}.PSPConfig(),
				},
			}})
		})
		alphaTest, err := declaredMerchant(a.engine, "alpha:test")
		require.NoError(t, err)
		liveIDs := pspIDs(t, a.alpha)
		testIDs := pspIDs(t, alphaTest)
		require.Len(t, liveIDs, 1)
		require.Len(t, testIDs, 1)
		const fromCCBill = "64.38.212.10"
		status, body := ccbillTokenNotice(t, a, "ccbill", "", fromCCBill, "UserReactivationProbe", nil)
		requireInvalidToken(t, status, body)
		require.Empty(t, webhookAccepted(t, a.world), "neither PSP took the tokenless delivery")
		status, body = ccbillTokenNotice(t, a, "ccbill", ccbillToken, fromCCBill, "UserReactivationProbe", nil)
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, []uuid.UUID{liveIDs["ccbill-live"]}, webhookAccepted(t, a.world))
	})
	t.Run("OR-J28-S24/through-cloudflare-the-source-address-is-cf-connecting-ip-never-a-written-x-forwarded-for", func(t *testing.T) {
		a := ccbillTokenWorld(t, func(w *world, psp *billing.CCBillPSP) {
			psp.WebhookToken = ccbillToken
			w.deps.ProviderEndpoints.CCBillWebhookSources = nil // CCBill's published ranges
		})
		const fromCCBill = "64.38.212.10"
		// A Worker sends through Cloudflare, writing CCBill's address into
		// X-Forwarded-For; Cloudflare appends its edge and writes the
		// Worker's own address into CF-Connecting-IP.
		status, body := ccbillNoticeWithHeaders(t, a, "ccbill", ccbillToken, map[string]string{
			"X-Forwarded-For": viaCloudflare(fromCCBill), "CF-Connecting-IP": "2a06:98c0:3600::103"}, "UserReactivationProbe", nil)
		require.Equal(t, http.StatusForbidden, status, "an address the sender wrote is not where the delivery came from: %s", body)
		require.Empty(t, webhookAccepted(t, a.world))
		status, body = ccbillNoticeWithHeaders(t, a, "ccbill", ccbillToken, map[string]string{
			"X-Forwarded-For": viaCloudflare(fromCCBill), "CF-Connecting-IP": fromCCBill}, "UserReactivationProbe", nil)
		require.Equal(t, http.StatusOK, status, "CCBill's own delivery through Cloudflare is taken: %s", body)

		for _, tc := range []struct{ cidr, diagnostic string }{
			{"10.0.0.0/99", `trusted_proxies: invalid CIDR "10.0.0.0/99"`},
			{"0.0.0.0/0", `trusted_proxies: CIDR "0.0.0.0/0" matches every address`},
		} {
			for _, role := range []string{"run-server", "run-worker"} {
				out, err := hostCLICommand(t, a.world, map[string]any{
					"trusted_proxies": []string{"127.0.0.1/32", tc.cidr},
				}, role).CombinedOutput()
				require.Error(t, err, "%s: %s", role, out)
				require.Equal(t, 1, strings.Count(string(out), tc.diagnostic), "%s: %s", role, out)
			}
		}
	})
	t.Run("OR-J28-S23/rotating-the-webhook-token-over-the-api-keeps-the-old-one-for-its-overlap", func(t *testing.T) {
		const (
			second = "critical-ccbill-rotated-token-0123456789"
			third  = "critical-ccbill-third-token-0123456789ab"
		)
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		a, _ := newPSPWorld(t, func(w *world) {
			w.deps.ProviderEndpoints = embedded.ProviderEndpoints{CCBillDataLinkURL: dataLink.URL(), CCBillWebhookSources: []string{"127.0.0.1/32"}}
		})
		dataLink.SetClock(a.clock.Now)
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", billing.CreatePSPParams{Key: "ccbill", Rail: billing.RailCCBill, Environment: billing.EnvironmentSandbox,
			PSPAccount:  billing.PSPAccount{ClientAccnum: "999999"},
			Subaccounts: []billing.CCBillSubaccountParams{{Subaccount: "0000", Default: true, Salt: ptr("critical-ccbill-salt")}},
			Credentials: map[string]string{"datalink_username": "critical-datalink", "datalink_password": "critical-datalink-password", "webhook_token": ccbillToken}})
		require.NoError(t, err)
		require.NotNil(t, psp.WebhookSecretRing)
		require.NotNil(t, psp.WebhookSecretRing.Current)
		require.Equal(t, "…6789", psp.WebhookSecretRing.Current.Hint)
		require.Equal(t, ccbillToken, psp.WebhookSecretRing.Current.Value)

		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{Credentials: map[string]string{"webhook_token_previous": ccbillPreviousToken}})
		status, _ := refusalCode(t, err)
		require.Equal(t, http.StatusBadRequest, status, "removed webhook_token_previous slot must be refused")

		// First rotation: ccbillToken -> second.
		rotated1, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{
			ExpectedRevision: &psp.Revision,
			Credentials:      map[string]string{"webhook_token": second},
		})
		require.NoError(t, err)
		require.NotNil(t, rotated1.WebhookSecretRing)
		require.Equal(t, second, rotated1.WebhookSecretRing.Current.Value)
		require.Len(t, rotated1.WebhookSecretRing.Retiring, 1)
		require.Equal(t, ccbillToken, rotated1.WebhookSecretRing.Retiring[0].Value)

		// Second rotation within 24h: second -> third; ALL THREE tokens stay valid!
		a.clock.Advance(time.Hour)
		rotated2, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{
			ExpectedRevision: &rotated1.Revision,
			Credentials:      map[string]string{"webhook_token": third},
		})
		require.NoError(t, err)
		require.NotNil(t, rotated2.WebhookSecretRing)
		require.Equal(t, "…89ab", rotated2.WebhookSecretRing.Current.Hint)
		require.Equal(t, third, rotated2.WebhookSecretRing.Current.Value)
		require.Len(t, rotated2.WebhookSecretRing.Retiring, 2)
		require.Equal(t, second, rotated2.WebhookSecretRing.Retiring[0].Value)
		require.Equal(t, ccbillToken, rotated2.WebhookSecretRing.Retiring[1].Value)
		secondRetiringID := rotated2.WebhookSecretRing.Retiring[0].ID

		for _, token := range []string{ccbillToken, second, third} {
			status, body := ccbillProbe(t, a, token)
			require.Equal(t, http.StatusOK, status, body)
		}

		// Revoking current is refused 400; revoking unknown ID is refused 404.
		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{
			ExpectedRevision:      &rotated2.Revision,
			RevokeWebhookSecretID: rotated2.WebhookSecretRing.Current.ID,
		})
		status, _ = refusalCode(t, err)
		require.Equal(t, http.StatusBadRequest, status, "current token cannot be revoked directly")

		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{
			ExpectedRevision:      &rotated2.Revision,
			RevokeWebhookSecretID: "sec_missing",
		})
		status, _ = refusalCode(t, err)
		require.Equal(t, http.StatusNotFound, status, "unknown retiring token ID returns 404")

		// Revoking ONLY second invalidates second while keeping third (current) and ccbillToken (retiring) valid.
		revoked, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{
			ExpectedRevision:      &rotated2.Revision,
			RevokeWebhookSecretID: secondRetiringID,
		})
		require.NoError(t, err)
		require.NotNil(t, revoked.WebhookSecretRing)
		require.Len(t, revoked.WebhookSecretRing.Retiring, 1)

		status, body := ccbillProbe(t, a, second)
		requireInvalidToken(t, status, body)
		for _, token := range []string{ccbillToken, third} {
			status, body = ccbillProbe(t, a, token)
			require.Equal(t, http.StatusOK, status, body)
		}

		// Advancing 23h reaches ccbillToken's 24h expiry; only third stays valid.
		a.clock.Advance(23 * time.Hour)
		status, body = ccbillProbe(t, a, ccbillToken)
		requireInvalidToken(t, status, body)
		status, body = ccbillProbe(t, a, third)
		require.Equal(t, http.StatusOK, status, body)
	})
	t.Run("OR-J28-S27/a-declared-source-never-sends-a-live-accounts-webhook-and-is-checked-before-the-body", func(t *testing.T) {
		a := newAccountClassWorld(t, billing.PSPs{
			"ccbill-live": billing.CCBillPSP{ClientAccnum: "999999", Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentLive, Salts: map[string]string{"0000": "critical-ccbill-salt"}, WebhookToken: ccbillToken}.PSPConfig(),
		}, nil, func(w *world) {
			w.cfg.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
			w.deps.ProviderEndpoints.CCBillWebhookSources = []string{"127.0.0.1/32"}
		})
		const fromCCBill = "64.38.212.10"
		pastCap := map[string]any{"padding": strings.Repeat("x", 16<<10)}
		status, body := ccbillTokenNotice(t, a, "ccbill", ccbillToken, "", "UserReactivationProbe", nil)
		require.Equal(t, http.StatusForbidden, status, "the declared source sends no live account's webhook: %s", body)
		status, body = ccbillTokenNotice(t, a, "ccbill", ccbillToken, "", "UserReactivationProbe", pastCap)
		require.Equal(t, http.StatusForbidden, status, "the source is refused before the body is read: %s", body)
		require.Empty(t, webhookAccepted(t, a.world))
		status, body = ccbillTokenNotice(t, a, "ccbill", ccbillToken, fromCCBill, "UserReactivationProbe", pastCap)
		require.Equal(t, http.StatusRequestEntityTooLarge, status, "CCBill's own address is read up to 16 KiB: %s", body)
		require.Contains(t, body, `"request_body_too_large"`)
		status, body = ccbillTokenNotice(t, a, "ccbill", ccbillToken, fromCCBill, "UserReactivationProbe", nil)
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, []uuid.UUID{pspIDs(t, a.alpha)["ccbill-live"]}, webhookAccepted(t, a.world))
	})
	t.Run("OR-J28-S21/the-token-url-exists-only-for-ccbill", func(t *testing.T) {
		a := ccbillTokenWorld(t, func(_ *world, psp *billing.CCBillPSP) { psp.WebhookToken = ccbillToken })
		for _, rail := range []string{"nmi", "stripe", "solana", "basistheory"} {
			status, body := ccbillTokenNotice(t, a, rail, ccbillToken, "", "Probe", nil)
			require.Equal(t, http.StatusNotFound, status, "%s: %s", rail, body)
			require.Contains(t, body, `"route_not_found"`)
		}
	})
}
