//go:build integration

package critical_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
)

func TestCustomerSessions(t *testing.T) {
	t.Run("lifecycle-scopes-isolation-expiry-revocation-and-delete-cascade", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		alice := customerOf(a.alice)
		_, err := a.alpha.Customers().Create(ctx, billing.CreateCustomerParams{CustomerID: alice})
		require.NoError(t, err)

		supportCred := consoleStaff(t, a, "session-support", billing.MerchantCustomerRead, billing.MerchantCustomerManage)

		// Missing customer returns 404 resource_not_found (param: customer).
		status, rawMissing := a.request(t, http.MethodPost, "/v1/customer-sessions", supportCred, map[string]any{
			"customer_id": uuid.NewString(),
		})
		require.Equal(t, http.StatusNotFound, status, string(rawMissing))
		require.Contains(t, string(rawMissing), `"code":"resource_not_found"`)
		require.Contains(t, string(rawMissing), `"param":"customer"`)

		// Invalid scopes / TTL rejected cleanly (including explicit empty scopes array).
		status, rawEmptyScope := a.request(t, http.MethodPost, "/v1/customer-sessions", supportCred, map[string]any{
			"customer_id": alice.String(),
			"scopes":      []string{},
		})
		require.Equal(t, http.StatusBadRequest, status, string(rawEmptyScope))
		require.Contains(t, string(rawEmptyScope), `"param":"scopes"`)

		status, rawBadScope := a.request(t, http.MethodPost, "/v1/customer-sessions", supportCred, map[string]any{
			"customer_id": alice.String(),
			"scopes":      []string{"read_only", "portal"},
		})
		require.Equal(t, http.StatusBadRequest, status, string(rawBadScope))
		require.Contains(t, string(rawBadScope), `"param":"scopes"`)

		status, rawBadTTL := a.request(t, http.MethodPost, "/v1/customer-sessions", supportCred, map[string]any{
			"customer_id":        alice.String(),
			"expires_in_seconds": 30,
		})
		require.Equal(t, http.StatusBadRequest, status, string(rawBadTTL))
		require.Contains(t, string(rawBadTTL), `"param":"expires_in_seconds"`)

		// Create default [portal, checkout] session via HTTP -> 201 with csess_ client_secret.
		status, rawCreated := a.request(t, http.MethodPost, "/v1/customer-sessions", supportCred, map[string]any{
			"customer_id": alice.String(),
		})
		require.Equal(t, http.StatusCreated, status, string(rawCreated))

		var session billing.CustomerSession
		require.NoError(t, json.Unmarshal(rawCreated, &session))
		require.True(t, strings.HasPrefix(session.ID.String(), "cs_"))
		require.Equal(t, alice, session.CustomerID)
		require.True(t, strings.HasPrefix(session.ClientSecret, "csess_"))
		require.Len(t, session.ClientSecret, 49)
		require.Equal(t, []billing.CustomerSessionScope{billing.CustomerSessionScopePortal, billing.CustomerSessionScopeCheckout}, session.Scopes)
		require.Equal(t, time.Duration(billing.DefaultCustomerSessionTTLSeconds)*time.Second, session.ExpiresAt.Sub(session.CreatedAt))

		// Verify DB row stores ONLY the 32-byte SHA-256 digest, never plaintext csess_.
		var storedHash []byte
		var rowText string
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT secret_hash, to_jsonb(t)::text FROM "+pgx.Identifier{a.schema, "customer_sessions"}.Sanitize()+" t WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), session.ID.UUID()).Scan(&storedHash, &rowText))
		wantHash := sha256.Sum256([]byte(session.ClientSecret))
		require.Equal(t, wantHash[:], storedHash)
		require.NotContains(t, rowText, "csess_")
		require.NotContains(t, rowText, session.ClientSecret)

		// Call /v1/me and /v1/me/invoices with Authorization: Bearer csess_... -> 200.
		status, rawMe := a.request(t, http.MethodGet, "/v1/me", session.ClientSecret, nil)
		require.Equal(t, http.StatusOK, status, string(rawMe))

		status, rawInvoices := a.request(t, http.MethodGet, "/v1/me/invoices", session.ClientSecret, nil)
		require.Equal(t, http.StatusOK, status, string(rawInvoices))

		// csess_ MUST be rejected on merchant / admin / access / programmatic routes.
		for _, tc := range []struct {
			method string
			path   string
			body   any
		}{
			{http.MethodGet, "/v1/customers", nil},
			{http.MethodGet, "/v1/access", nil},
			{http.MethodPost, "/v1/customer-sessions", map[string]any{"customer_id": alice.String()}},
			{http.MethodPost, "/v1/invoices", map[string]any{}},
		} {
			st, body := a.request(t, tc.method, tc.path, session.ClientSecret, tc.body)
			require.Equal(t, http.StatusUnauthorized, st, "%s %s must refuse csess_: %s", tc.method, tc.path, string(body))
			require.Contains(t, string(body), `"code":"authentication_required"`)
		}

		// Cross-merchant expected header refused with 412 merchant_mismatch.
		status, rawCross := a.request(t, http.MethodGet, "/v1/me", session.ClientSecret, nil, map[string]string{
			merchant.ExpectedHeader: a.beta.MerchantID().String(),
		})
		require.Equal(t, http.StatusPreconditionFailed, status, string(rawCross))
		require.Contains(t, string(rawCross), `"code":"merchant_mismatch"`)

		// Beta merchant cannot revoke alpha's session -> 404 resource_not_found (param: customer_session).
		status, rawBetaRevoke := a.request(t, http.MethodDelete, "/v1/customer-sessions/"+session.ID.String(), a.betaKey.Secret, nil)
		require.Equal(t, http.StatusNotFound, status, string(rawBetaRevoke))
		require.Contains(t, string(rawBetaRevoke), `"code":"resource_not_found"`)
		require.Contains(t, string(rawBetaRevoke), `"param":"customer_session"`)

		// read_only session allows GET /v1/me & GET /v1/me/invoices, rejects writes with 403 permission_required.
		readOnly, err := a.alpha.Customers().CreateSession(ctx, billing.CreateCustomerSessionParams{
			CustomerID: alice,
			Scopes:     []billing.CustomerSessionScope{billing.CustomerSessionScopeReadOnly},
		})
		require.NoError(t, err)

		status, rawRO := a.request(t, http.MethodGet, "/v1/me", readOnly.ClientSecret, nil)
		require.Equal(t, http.StatusOK, status, string(rawRO))

		status, rawROWrite := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", readOnly.ClientSecret, map[string]any{})
		require.Equal(t, http.StatusForbidden, status, string(rawROWrite))
		require.Contains(t, string(rawROWrite), `"code":"permission_required"`)

		status, rawROPut := a.request(t, http.MethodPut, "/v1/me/default-payment-method", readOnly.ClientSecret, map[string]any{})
		require.Equal(t, http.StatusForbidden, status, string(rawROPut))
		require.Contains(t, string(rawROPut), `"code":"permission_required"`)

		// checkout-only session allows /v1/me/config and /v1/me/checkout-sessions, rejects portal-only routes with 403.
		checkoutOnly, err := a.alpha.Customers().CreateSession(ctx, billing.CreateCustomerSessionParams{
			CustomerID: alice,
			Scopes:     []billing.CustomerSessionScope{billing.CustomerSessionScopeCheckout},
		})
		require.NoError(t, err)

		status, rawCfg := a.request(t, http.MethodGet, "/v1/me/config", checkoutOnly.ClientSecret, nil)
		require.Equal(t, http.StatusOK, status, string(rawCfg))

		status, rawCS := a.request(t, http.MethodGet, "/v1/me/checkout-sessions", checkoutOnly.ClientSecret, nil)
		require.Equal(t, http.StatusOK, status, string(rawCS))

		for _, portalPath := range []string{"/v1/me", "/v1/me/invoices", "/v1/me/subscriptions"} {
			st, rawPortal := a.request(t, http.MethodGet, portalPath, checkoutOnly.ClientSecret, nil)
			require.Equal(t, http.StatusForbidden, st, "checkout-only must reject %s: %s", portalPath, string(rawPortal))
			require.Contains(t, string(rawPortal), `"code":"permission_required"`)
		}
		// checkout-only session cannot delete or patch saved payment methods.
		stDelPM, rawDelPM := a.request(t, http.MethodDelete, "/v1/me/payment-methods/pm_"+uuid.NewString(), checkoutOnly.ClientSecret, nil)
		require.Equal(t, http.StatusForbidden, stDelPM, string(rawDelPM))
		require.Contains(t, string(rawDelPM), `"code":"permission_required"`)

		// DELETE /v1/customer-sessions/{id} returns 200 {id, deleted: true} and immediately revokes the secret.
		status, rawDel := a.request(t, http.MethodDelete, "/v1/customer-sessions/"+session.ID.String(), supportCred, nil)
		require.Equal(t, http.StatusOK, status, string(rawDel))
		var delRes billing.DeleteResult
		require.NoError(t, json.Unmarshal(rawDel, &delRes))
		require.Equal(t, session.ID.String(), delRes.ID)
		require.True(t, delRes.Deleted)

		status, rawRevoked := a.request(t, http.MethodGet, "/v1/me", session.ClientSecret, nil)
		require.Equal(t, http.StatusUnauthorized, status, string(rawRevoked))
		require.Contains(t, string(rawRevoked), `"code":"credential_revoked"`)

		// Second revoke returns 404 resource_not_found (param: customer_session).
		status, rawDelAgain := a.request(t, http.MethodDelete, "/v1/customer-sessions/"+session.ID.String(), supportCred, nil)
		require.Equal(t, http.StatusNotFound, status, string(rawDelAgain))
		require.Contains(t, string(rawDelAgain), `"code":"resource_not_found"`)
		require.Contains(t, string(rawDelAgain), `"param":"customer_session"`)

		// Expiry: create a 60s session, advance clock by 60s -> 401 credential_expired.
		ttl := 60
		shortLived, err := a.alpha.Customers().CreateSession(ctx, billing.CreateCustomerSessionParams{
			CustomerID:       alice,
			ExpiresInSeconds: &ttl,
		})
		require.NoError(t, err)
		status, rawBeforeExp := a.request(t, http.MethodGet, "/v1/me", shortLived.ClientSecret, nil)
		require.Equal(t, http.StatusOK, status, string(rawBeforeExp))

		a.clock.Advance(60 * time.Second)
		status, rawExpired := a.request(t, http.MethodGet, "/v1/me", shortLived.ClientSecret, nil)
		require.Equal(t, http.StatusUnauthorized, status, string(rawExpired))
		require.Contains(t, string(rawExpired), `"code":"credential_expired"`)

		// DeleteCustomer cascade: mint session for bob, verify 200, delete bob -> session immediately invalid & row gone.
		bob := customerOf(a.bob)
		_, err = a.alpha.Customers().Create(ctx, billing.CreateCustomerParams{CustomerID: bob})
		require.NoError(t, err)
		bobSession, err := a.alpha.Customers().CreateSession(ctx, billing.CreateCustomerSessionParams{CustomerID: bob})
		require.NoError(t, err)

		status, rawBobOK := a.request(t, http.MethodGet, "/v1/me", bobSession.ClientSecret, nil)
		require.Equal(t, http.StatusOK, status, string(rawBobOK))

		_, err = a.alpha.Customers().Delete(ctx, bob)
		require.NoError(t, err)

		status, rawBobAfter := a.request(t, http.MethodGet, "/v1/me", bobSession.ClientSecret, nil)
		require.Equal(t, http.StatusUnauthorized, status, string(rawBobAfter))
		require.Contains(t, string(rawBobAfter), `"code":"authentication_required"`)

		var remaining int
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "customer_sessions"}.Sanitize()+" WHERE merchant_id = $1 AND customer_id = $2",
			a.alpha.MerchantID().UUID(), bob.UUID()).Scan(&remaining))
		require.Zero(t, remaining)
	})

	t.Run("public-pricing-table-redaction-and-caching", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.Environment = billing.MerchantEnvironmentLive
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		ctx := t.Context()
		rt := internalengine.Graph(a.engine).Runtime

		// Read alpha's slug from directory.
		var alphaSlug string
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT slug FROM "+pgx.Identifier{a.schema, "merchants"}.Sanitize()+" WHERE id = $1",
			a.alpha.MerchantID().UUID()).Scan(&alphaSlug))
		require.NotEmpty(t, alphaSlug)

		// Create an active product with an active monthly price and an archived price, plus an archived product.
		tierGroup := "plans"
		activeProd, err := a.alpha.Catalog().CreateProduct(ctx, billing.CreateProductParams{
			Key:          "pro-tier",
			DisplayName:  "Pro Tier",
			Description:  "Full access",
			Entitlements: []string{"pro", "priority"},
			TierGroup:    &tierGroup,
			TierRank:     1,
		})
		require.NoError(t, err)

		months := 1
		activePrice, err := a.alpha.Catalog().CreatePrice(ctx, billing.CreatePriceParams{
			Key:       "monthly",
			ProductID: activeProd.ID,
			Kind:      catalog.PriceFixed,
			Currency:  catalog.Currency("USD"),
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:            catalog.Decimal("29.99"),
				BillingIntervalMonths: &months,
			},
		})
		require.NoError(t, err)

		archivedPrice, err := a.alpha.Catalog().CreatePrice(ctx, billing.CreatePriceParams{
			Key:       "legacy-promo",
			ProductID: activeProd.ID,
			Kind:      catalog.PriceFixed,
			Currency:  catalog.Currency("USD"),
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:            catalog.Decimal("9.00"),
				BillingIntervalMonths: &months,
			},
		})
		require.NoError(t, err)
		_, err = a.alpha.Catalog().UpdatePrice(ctx, archivedPrice.ID, billing.UpdatePriceParams{
			Archived: catalog.Value(true),
		})
		require.NoError(t, err)

		archivedProd, err := a.alpha.Catalog().CreateProduct(ctx, billing.CreateProductParams{
			Key:         "retired-plan",
			DisplayName: "Retired Plan",
			Archived:    true,
		})
		require.NoError(t, err)
		_, err = a.alpha.Catalog().CreatePrice(ctx, billing.CreatePriceParams{
			Key:       "old-monthly",
			ProductID: archivedProd.ID,
			Kind:      catalog.PriceFixed,
			Currency:  catalog.Currency("USD"),
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:            catalog.Decimal("5.00"),
				BillingIntervalMonths: &months,
			},
		})
		require.NoError(t, err)

		// Unauthenticated request (empty credential) -> 200 with ONLY active product & active price.
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.server.URL+"/v1/merchants/"+alphaSlug+"/pricing", nil)
		require.NoError(t, err)
		resp, err := a.server.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		etag := resp.Header.Get("ETag")
		require.NotEmpty(t, etag)
		require.Contains(t, resp.Header.Get("Cache-Control"), "public")

		var rawPricing json.RawMessage
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&rawPricing))
		bodyStr := string(rawPricing)

		var table billing.PublicPricingTable
		require.NoError(t, json.Unmarshal(rawPricing, &table))
		require.Equal(t, alphaSlug, table.MerchantSlug)
		require.NotEmpty(t, table.MerchantName)

		// Find our pro-tier product and verify archived product/price are excluded.
		var foundPro *billing.PublicPricingProduct
		for i := range table.Products {
			require.NotEqual(t, "retired-plan", table.Products[i].Key, "archived product must not appear in public pricing")
			if table.Products[i].Key == "pro-tier" {
				foundPro = &table.Products[i]
			}
		}
		require.NotNil(t, foundPro)
		require.Equal(t, activeProd.ID, foundPro.ID)
		require.Equal(t, "Pro Tier", foundPro.DisplayName)
		require.Equal(t, []string{"priority", "pro"}, foundPro.Entitlements)
		require.Len(t, foundPro.Prices, 1)
		require.Equal(t, activePrice.ID, foundPro.Prices[0].ID)
		require.Equal(t, billing.PublicPriceRecurring, foundPro.Prices[0].BillingType)
		require.Equal(t, catalog.Decimal("29.99"), foundPro.Prices[0].Amount)
		require.Equal(t, catalog.Currency("USD"), foundPro.Prices[0].Currency)

		// Zero internal PSP/config/archived leakage.
		for _, forbidden := range []string{"legacy-promo", "retired-plan", "psp_id", "solana_plan", "sell_via", "provider", "secret"} {
			require.NotContains(t, bodyStr, forbidden)
		}

		// Conditional GET with matching weak/comma-listed ETag returns 304 Not Modified.
		req304, err := http.NewRequestWithContext(ctx, http.MethodGet, a.server.URL+"/v1/merchants/"+alphaSlug+"/pricing", nil)
		require.NoError(t, err)
		req304.Header.Set("If-None-Match", `"stale-tag", W/`+etag)
		resp304, err := a.server.Client().Do(req304)
		require.NoError(t, err)
		resp304.Body.Close()
		require.Equal(t, http.StatusNotModified, resp304.StatusCode)

		// Unknown slug returns 404 resource_not_found (param: merchant).
		status, rawUnknown := a.request(t, http.MethodGet, "/v1/merchants/no-such-merchant-slug/pricing", "", nil)
		require.Equal(t, http.StatusNotFound, status, string(rawUnknown))
		require.Contains(t, string(rawUnknown), `"code":"resource_not_found"`)
		require.Contains(t, string(rawUnknown), `"param":"merchant"`)
		_ = rt
	})

	t.Run("customer-cancel-reason-via-customer-session", func(t *testing.T) {
		a, p := newNMIWorld(t)
		ctx := t.Context()
		rt := internalengine.Graph(a.engine).Runtime

		sub, _ := importNMISchedule(t, a, p, catalog.Field[int]{}, nil)
		alice := customerOf(a.alice)

		sess, err := a.alpha.Customers().CreateSession(ctx, billing.CreateCustomerSessionParams{
			CustomerID: alice,
			Scopes:     []billing.CustomerSessionScope{billing.CustomerSessionScopePortal},
		})
		require.NoError(t, err)

		// NUL byte in reason rejected with 400 invalid_param (param: reason).
		status, rawNUL := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", sess.ClientSecret, map[string]any{
			"reason": "bad\x00reason",
		})
		require.Equal(t, http.StatusBadRequest, status, string(rawNUL))
		require.Contains(t, string(rawNUL), `"param":"reason"`)

		// Over-long reason (> 500 chars) rejected with 400 invalid_param (param: reason).
		status, rawTooLong := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", sess.ClientSecret, map[string]any{
			"reason": strings.Repeat("x", 501),
		})
		require.Equal(t, http.StatusBadRequest, status, string(rawTooLong))
		require.Contains(t, string(rawTooLong), `"param":"reason"`)

		// PAN in reason rejected with 400 invalid_param (param: reason).
		status, rawPAN := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", sess.ClientSecret, map[string]any{
			"reason": "please cancel card 4111 1111 1111 1111",
		})
		require.Equal(t, http.StatusBadRequest, status, string(rawPAN))
		require.Contains(t, string(rawPAN), `"param":"reason"`)

		// Valid cancel reason via csess_ persists in cancel decision (subscription_changes).
		status, rawCanceled := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", sess.ClientSecret, map[string]any{
			"reason": "  switching to annual plan  ",
		})
		require.Equal(t, http.StatusOK, status, string(rawCanceled))

		var storedReason *string
		mctx := merchant.WithID(ctx, a.alpha.MerchantID())
		require.NoError(t, rt.DB.RunInMerchantConn(mctx, func(mctx context.Context) error {
			var err error
			storedReason, err = mrrhistory.CancelReason(mctx, rt.DB.Gen(mctx), a.alpha.MerchantID().UUID(), sub.ID.UUID())
			return err
		}))
		require.NotNil(t, storedReason)
		require.Equal(t, "switching to annual plan", *storedReason)
	})
}
