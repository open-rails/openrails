package embedded_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/authkit/auth"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/network"
	"github.com/open-rails/openrails/openrailstest/nmimock"
)

// stubNetworkAuth is a vendor-neutral auth.Authenticator for testing /v1/network/*
// and /v1/me/* routes with bearer tokens mapped to identities.
type stubNetworkAuth struct {
	tokens map[string]auth.Identity
}

type stubVerified struct {
	id auth.Identity
}

func (v stubVerified) Identity() auth.Identity                               { return v.id }
func (v stubVerified) Can(context.Context, auth.Scope, string) (bool, error) { return false, nil }
func (v stubVerified) CheckRecentSignIn(context.Context) error               { return nil }

func (a *stubNetworkAuth) Authenticate(r *http.Request) (auth.Verified, error) {
	hdr := strings.TrimSpace(r.Header.Get("Authorization"))
	tok, ok := strings.CutPrefix(hdr, "Bearer ")
	if !ok || strings.TrimSpace(tok) == "" {
		return nil, auth.ErrUnauthenticated
	}
	id, exists := a.tokens[strings.TrimSpace(tok)]
	if !exists {
		return nil, auth.ErrUnauthenticated
	}
	return stubVerified{id: id}, nil
}

// stubNetworkVault bridges network.VaultProvider onto nmimock.Mock for real
// end-to-end checkout settlement without coupling to any concrete vault vendor.
type stubNetworkVault struct {
	gateway       *nmimock.Mock
	card          nmimock.Card
	authCalls     atomic.Int32
	removedTokens []string
}

func (v *stubNetworkVault) Namespace() string { return "test-network-vault" }

func (v *stubNetworkVault) AuthorizeCheckout(_ context.Context, _ network.AuthorizeCheckoutRequest) (network.AuthorizeCheckoutResult, error) {
	v.authCalls.Add(1)
	tok := v.gateway.Tokenize(v.card)
	return network.AuthorizeCheckoutResult{
		Token:          tok,
		VaultNamespace: v.Namespace(),
	}, nil
}

func (v *stubNetworkVault) RemoveMethod(_ context.Context, req network.RemoveMethodRequest) error {
	v.removedTokens = append(v.removedTokens, req.VaultTokenRef)
	return nil
}

type stubTermsGate struct {
	acceptedVersion string
}

func (g *stubTermsGate) Accepted(_ context.Context, _ network.Actor, version string) (bool, error) {
	return version == g.acceptedVersion, nil
}

func testPostgresPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

func schemaExists(t *testing.T, pool *pgxpool.Pool, schema string) bool {
	t.Helper()
	var exists bool
	err := pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM information_schema.schemata WHERE schema_name = $1)`, schema).Scan(&exists)
	require.NoError(t, err)
	return exists
}

func dropTestSchemas(pool *pgxpool.Pool, schemas ...string) {
	for _, s := range schemas {
		_, _ = pool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{s}.Sanitize()))
	}
}

func mountRouteMux(routes []embedded.Route) http.Handler {
	mux := http.NewServeMux()
	for _, r := range routes {
		mux.Handle(r.Method+" "+r.Path, r.Handler)
	}
	return mux
}

func doJSON(t *testing.T, handler http.Handler, method, path, bearer, idempKey string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if idempKey != "" {
		req.Header.Set("Idempotency-Key", idempKey)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestNetworkDisabledByDefaultAndMisconfigValidation(t *testing.T) {
	pool := testPostgresPool(t)
	ctx := t.Context()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	baseSchema := "netoff_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	t.Cleanup(func() {
		dropTestSchemas(pool, baseSchema, baseSchema+"_river", baseSchema+"_network")
	})

	t.Run("Network.Enabled true without Deps.Network.Auth fails loudly", func(t *testing.T) {
		_, err := embedded.New(ctx, embedded.Config{
			Database: billing.DatabaseConfig{Schema: baseSchema},
			Network:  billing.NetworkConfig{Enabled: true},
		}, embedded.Deps{
			Postgres: pool,
			Logger:   logger,
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "Deps.Network.Auth")
	})

	t.Run("shared merchant refused when Network.Enabled is false", func(t *testing.T) {
		_, err := embedded.New(ctx, embedded.Config{
			Database: billing.DatabaseConfig{Schema: baseSchema},
			Merchants: []billing.MerchantDeclaration{{
				MerchantDocument: billing.MerchantDocument{
					Slug:        "bad-shared",
					DisplayName: "Bad Shared",
					MerchantSettings: billing.MerchantSettings{
						CustomerAccountMode: billing.CustomerAccountModeShared,
					},
				},
			}},
		}, embedded.Deps{
			Postgres: pool,
			Logger:   logger,
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "Config.Network.Enabled")
	})

	t.Run("default Network.Enabled false creates no sibling schema and mounts no /v1/network routes", func(t *testing.T) {
		eng, err := embedded.New(ctx, embedded.Config{
			Database: billing.DatabaseConfig{Schema: baseSchema},
			Merchants: []billing.MerchantDeclaration{{
				MerchantDocument: billing.MerchantDocument{
					Slug:        "solo",
					DisplayName: "Solo Shop",
				},
				Issuer: "https://solo.issuer.test",
			}},
		}, embedded.Deps{
			Postgres: pool,
			Logger:   logger,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = eng.Close(context.Background()) })

		require.True(t, schemaExists(t, pool, baseSchema))
		require.False(t, schemaExists(t, pool, baseSchema+"_network"), "<schema>_network must NOT be created when network.enabled is false")

		authStub := &stubNetworkAuth{tokens: map[string]auth.Identity{}}
		routes, err := eng.Routes(embedded.Routes{Auth: authStub})
		require.NoError(t, err)
		for _, r := range routes {
			require.False(t, strings.HasPrefix(r.Path, "/v1/network"), "unexpected network route mounted when disabled: %s %s", r.Method, r.Path)
		}

		pubCfg, err := eng.PublicConfig(embedded.Routes{Auth: authStub})
		require.NoError(t, err)
		require.False(t, pubCfg.Capabilities.Features["network"])
	})
}

func TestNetworkShopPayEndToEndAndLifecycleHygiene(t *testing.T) {
	pool := testPostgresPool(t)
	ctx := t.Context()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clk := clockwork.NewFakeClockAt(time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC))

	baseSchema := "neton_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	netSchema := baseSchema + "_network"
	t.Cleanup(func() {
		dropTestSchemas(pool, baseSchema, baseSchema+"_river", netSchema)
	})

	gw := nmimock.New(nmimock.Options{Clock: clk.Now})
	t.Cleanup(gw.Close)

	vault := &stubNetworkVault{
		gateway: gw,
		card:    nmimock.Card{Brand: "visa", Last4: "4242"},
	}
	terms := &stubTermsGate{acceptedVersion: "2026-12"}

	shopperSubj := uuid.New()
	tenantID := uuid.New()
	netIssuer := "https://network.auth.test"
	shopperToken := "shopper-tok"

	merchantAToken := "cust-a-tok"
	merchantCToken := "cust-c-tok"
	authStub := &stubNetworkAuth{
		tokens: map[string]auth.Identity{
			shopperToken: {
				Issuer:        netIssuer,
				TenantID:      tenantID.String(),
				Subject:       shopperSubj.String(),
				SubjectKind:   auth.SubjectUser,
				Invoker:       auth.Invoker{Issuer: netIssuer, ID: shopperSubj.String()},
				Credential:    auth.Credential{Kind: auth.CredentialSession, ID: "sess-shopper"},
				Email:         "buyer@example.com",
				EmailVerified: true,
			},
			merchantAToken: {
				Issuer:      "https://shop-a.issuer.test",
				Subject:     uuid.NewString(),
				SubjectKind: auth.SubjectUser,
				Invoker:     auth.Invoker{Issuer: "https://shop-a.issuer.test", ID: "u1"},
				Credential:  auth.Credential{Kind: auth.CredentialSession, ID: "sess-a"},
			},
			merchantCToken: {
				Issuer:      "https://shop-c.issuer.test",
				Subject:     uuid.NewString(),
				SubjectKind: auth.SubjectUser,
				Invoker:     auth.Invoker{Issuer: "https://shop-c.issuer.test", ID: "u2"},
				Credential:  auth.Credential{Kind: auth.CredentialSession, ID: "sess-c"},
			},
		},
	}
	// Fix self-acting invoker IDs for merchantAToken and merchantCToken.
	for _, tok := range []string{merchantAToken, merchantCToken} {
		id := authStub.tokens[tok]
		id.Invoker.ID = id.Subject
		authStub.tokens[tok] = id
	}

	makeNMI := func(gatewayID string) billing.PSPConfig {
		return embedded.NMIPSP{
			Environment:          billing.EnvironmentSandbox,
			GatewayID:            gatewayID,
			SecurityKey:          "sec_" + gatewayID,
			WebhookSigningSecret: "whsec_" + gatewayID,
			TokenizationKey:      "tok_" + gatewayID,
		}.PSPConfig()
	}

	eng, err := embedded.New(ctx, embedded.Config{
		Database: billing.DatabaseConfig{Schema: baseSchema},
		Network:  billing.NetworkConfig{Enabled: true},
		Merchants: []billing.MerchantDeclaration{
			{
				MerchantDocument: billing.MerchantDocument{
					Slug:        "shop-a",
					DisplayName: "Shop Alpha",
					Environment: billing.MerchantEnvironmentTest,
					PSPs:        billing.PSPs{"nmi": makeNMI("gw-alpha")},
					MerchantSettings: billing.MerchantSettings{
						CustomerAccountMode: billing.CustomerAccountModeShared,
						// Owner decision (2026-12-06): built-in manual tax rates were retired;
						// exercise external TaxCalculator on Shop A with the same 10% US/CA rate.
						Tax: &billing.TaxSettings{
							Mode:            billing.TaxModeExternal,
							DefaultBehavior: billing.TaxBehaviorExclusive,
						},
						Shipping: &billing.ShippingSettings{
							Mode:            billing.ShippingModeManual,
							Taxable:         true,
							QuoteTTLSeconds: 900,
						},
					},
				},
				Issuer: "https://shop-a.issuer.test",
			},
			{
				MerchantDocument: billing.MerchantDocument{
					Slug:        "shop-b",
					DisplayName: "Shop Beta",
					Environment: billing.MerchantEnvironmentTest,
					PSPs:        billing.PSPs{"nmi": makeNMI("gw-beta")},
					MerchantSettings: billing.MerchantSettings{
						CustomerAccountMode: billing.CustomerAccountModeShared,
					},
				},
				Issuer: "https://shop-b.issuer.test",
			},
			{
				MerchantDocument: billing.MerchantDocument{
					Slug:        "shop-c",
					DisplayName: "Shop Charlie Isolated",
					Environment: billing.MerchantEnvironmentTest,
					PSPs:        billing.PSPs{"nmi": makeNMI("gw-charlie")},
					MerchantSettings: billing.MerchantSettings{
						CustomerAccountMode: billing.CustomerAccountModeIsolated,
					},
				},
				Issuer: "https://shop-c.issuer.test",
			},
		},
	}, embedded.Deps{
		Postgres:          pool,
		Logger:            logger,
		Clock:             clk,
		TaxCalculator:     networkCA10PctTaxCalculator{},
		ProviderEndpoints: embedded.ProviderEndpoints{NMIGatewayURL: gw.URL()},
		Network: embedded.NetworkDeps{
			Auth:  authStub,
			Vault: vault,
			Terms: terms,
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = eng.Close(context.Background()) })

	require.True(t, schemaExists(t, pool, netSchema), "<schema>_network must be created when network.enabled is true")

	midA, err := eng.DeclaredMerchant("shop-a")
	require.NoError(t, err)
	midB, err := eng.DeclaredMerchant("shop-b")
	require.NoError(t, err)
	midC, err := eng.DeclaredMerchant("shop-c")
	require.NoError(t, err)

	shopA, err := eng.Merchant(midA)
	require.NoError(t, err)
	shopB, err := eng.Merchant(midB)
	require.NoError(t, err)
	shopC, err := eng.Merchant(midC)
	require.NoError(t, err)

	require.NoError(t, eng.ArmBook(ctx, billing.ArmBookParams{By: "network-test"}))
	for _, client := range []*openrails.Client{shopA, shopB, shopC} {
		_, err := client.Merchant().UpdateControls(ctx, ops.UpdateMerchantControlsParams{
			Writes: catalog.Value(ops.ProviderWritesFull),
			Reason: "network integration test",
		})
		require.NoError(t, err)
	}

	// Mount HTTP routes.
	routes, err := eng.Routes(embedded.Routes{Auth: authStub})
	require.NoError(t, err)
	mux := mountRouteMux(routes)

	// Verify /v1/me/config exposes network_enabled=true for Shop A (shared) and omits it for Shop C (isolated).
	cfgARec := doJSON(t, mux, http.MethodGet, "/v1/me/config", merchantAToken, "", nil)
	require.Equal(t, http.StatusOK, cfgARec.Code, cfgARec.Body.String())
	var cfgA billing.CustomerConfig
	require.NoError(t, json.Unmarshal(cfgARec.Body.Bytes(), &cfgA))
	require.True(t, cfgA.Merchant.NetworkEnabled)
	require.Equal(t, billing.CustomerAccountModeShared, cfgA.Merchant.CustomerAccountMode)

	cfgCRec := doJSON(t, mux, http.MethodGet, "/v1/me/config", merchantCToken, "", nil)
	require.Equal(t, http.StatusOK, cfgCRec.Code, cfgCRec.Body.String())
	var rawCfgC map[string]any
	require.NoError(t, json.Unmarshal(cfgCRec.Body.Bytes(), &rawCfgC))
	merchCMap := rawCfgC["merchant"].(map[string]any)
	_, hasNetEnabled := merchCMap["network_enabled"]
	_, hasAcctMode := merchCMap["customer_account_mode"]
	require.False(t, hasNetEnabled, "isolated merchant must omit network_enabled")
	require.False(t, hasAcctMode, "isolated merchant must omit customer_account_mode")

	// Seed catalog + manual shipping + external 10% US/CA tax on Shop A, and digital products on Shop B & Shop C.
	applyYAML := func(client *openrails.Client, raw string) billing.PriceID {
		t.Helper()
		appDoc, err := catalog.ParseApplicationYAML([]byte(raw))
		require.NoError(t, err)
		_, err = client.Catalog().Apply(ctx, appDoc)
		require.NoError(t, err)
		for p, err := range client.Catalog().ListPrices(ctx, billing.PriceListParams{}) {
			require.NoError(t, err)
			return p.ID
		}
		t.Fatal("expected at least one price")
		return ""
	}

	priceHoodie := applyYAML(shopA, `
schema_version: 1
products:
  hoodie:
    display_name: OpenRails Hoodie
    shipping_profile: parcel
    prices:
      once:
        kind: fixed
        fixed:
          amount: 20.00 USD
`)
	parcel := "parcel"
	hMin1, hMax2, tMin3, tMax5 := 1, 2, 3, 5
	hMin0, hMax1, tMin1, tMax2 := 0, 1, 1, 2
	_, err = shopA.ShippingRates().Create(ctx, billing.CreateShippingRateParams{
		Code:            "standard",
		DisplayName:     "Standard Ground",
		ShippingProfile: &parcel,
		Currency:        "USD",
		Country:         "US",
		BaseAmount:      "5.99",
		HandlingDaysMin: &hMin1,
		HandlingDaysMax: &hMax2,
		TransitDaysMin:  &tMin3,
		TransitDaysMax:  &tMax5,
	})
	require.NoError(t, err)
	_, err = shopA.ShippingRates().Create(ctx, billing.CreateShippingRateParams{
		Code:            "express",
		DisplayName:     "Express Air",
		ShippingProfile: &parcel,
		Currency:        "USD",
		Country:         "US",
		BaseAmount:      "14.99",
		HandlingDaysMin: &hMin0,
		HandlingDaysMax: &hMax1,
		TransitDaysMin:  &tMin1,
		TransitDaysMax:  &tMax2,
	})
	require.NoError(t, err)

	pricePack := applyYAML(shopB, `
schema_version: 1
products:
  pack:
    display_name: Digital Pack
    prices:
      once:
        kind: fixed
        fixed:
          amount: 12.00 USD
`)
	priceIso := applyYAML(shopC, `
schema_version: 1
products:
  iso:
    display_name: Isolated Item
    prices:
      once:
        kind: fixed
        fixed:
          amount: 9.00 USD
`)

	// Wait for NMI sandbox posture checks so payments are admitted immediately.
	require.Eventually(t, func() bool {
		for _, p := range eng.Probes() {
			if p.Name == "openrails_psp_posture" {
				return p.Check(ctx) == nil
			}
		}
		return true
	}, 5*time.Second, 50*time.Millisecond)

	// 1. Network Profile + Address + Payment Method CRUD via /v1/network/*.
	profRec := doJSON(t, mux, http.MethodGet, "/v1/network/profile", shopperToken, "", nil)
	require.Equal(t, http.StatusOK, profRec.Code, profRec.Body.String())

	patchProfRec := doJSON(t, mux, http.MethodPatch, "/v1/network/profile", shopperToken, "", map[string]any{
		"full_name":     "Ada Lovelace",
		"phone":         "+15551234567",
		"terms_version": "2026-12",
	})
	require.Equal(t, http.StatusOK, patchProfRec.Code, patchProfRec.Body.String())

	// Create two addresses; second promoted to default.
	addr1Rec := doJSON(t, mux, http.MethodPost, "/v1/network/addresses", shopperToken, "", map[string]any{
		"label":          "Home",
		"recipient_name": "Ada Lovelace",
		"address": map[string]any{
			"line1":       "100 Main St",
			"city":        "San Francisco",
			"state":       "CA",
			"postal_code": "94105",
			"country":     "US",
		},
	})
	require.Equal(t, http.StatusCreated, addr1Rec.Code, addr1Rec.Body.String())
	var addr1 map[string]any
	require.NoError(t, json.Unmarshal(addr1Rec.Body.Bytes(), &addr1))
	addr1ID := addr1["id"].(string)

	// Terms gate refuses unaccepted terms version when saving card.
	badTermsPM := doJSON(t, mux, http.MethodPost, "/v1/network/payment-methods", shopperToken, "", map[string]any{
		"vault_token_ref": "vref_secret_tok_1",
		"card_brand":      "visa",
		"card_last4":      "4242",
		"card_exp_month":  12,
		"card_exp_year":   2030,
		"terms_version":   "old-terms",
	})
	require.Equal(t, http.StatusForbidden, badTermsPM.Code, badTermsPM.Body.String())

	// Save card with accepted terms; assert vault_token_ref is NEVER echoed!
	pmRec := doJSON(t, mux, http.MethodPost, "/v1/network/payment-methods", shopperToken, "", map[string]any{
		"vault_token_ref": "vref_secret_tok_1",
		"card_brand":      "visa",
		"card_last4":      "4242",
		"card_exp_month":  12,
		"card_exp_year":   2030,
		"terms_version":   "2026-12",
		"set_default":     true,
		"billing_details": map[string]any{
			"name": "Ada Lovelace",
			"address": map[string]any{
				"line1":       "100 Main St",
				"postal_code": "94105",
				"country":     "US",
			},
		},
	})
	require.Equal(t, http.StatusCreated, pmRec.Code, pmRec.Body.String())
	require.NotContains(t, pmRec.Body.String(), "vref_secret_tok_1", "vault_token_ref must never appear on the wire")
	var savedPM map[string]any
	require.NoError(t, json.Unmarshal(pmRec.Body.Bytes(), &savedPM))
	savedPMID := savedPM["id"].(string)

	// 2. Isolated merchant C is REFUSED on both prepare and pay.
	isoSession, err := shopC.Checkouts().Create(ctx, billing.CreateCheckoutSessionParams{
		Lines: []billing.LineParams{{PriceID: priceIso}},
	}, openrails.WithIdempotencyKey("iso-cs-1"))
	require.NoError(t, err)

	isoPrep := doJSON(t, mux, http.MethodPost, "/v1/network/checkout-sessions/"+isoSession.ID.String()+"/prepare", shopperToken, "", map[string]any{})
	require.Equal(t, http.StatusForbidden, isoPrep.Code, isoPrep.Body.String())
	require.Contains(t, isoPrep.Body.String(), string(billing.CodeNetworkCheckoutNotEnabled))

	isoPay := doJSON(t, mux, http.MethodPost, "/v1/network/checkout-sessions/"+isoSession.ID.String()+"/pay", shopperToken, "iso-pay-1", map[string]any{
		"expected_total": "9.00",
	})
	require.Equal(t, http.StatusForbidden, isoPay.Code, isoPay.Body.String())
	require.Contains(t, isoPay.Body.String(), string(billing.CodeNetworkCheckoutNotEnabled))

	// 3. Shop A (shared): pre-login checkout -> Shop Pay prepare (auto-quotes default address shipping + tax) -> drift guard -> 1-click pay!
	sessA, err := shopA.Checkouts().Create(ctx, billing.CreateCheckoutSessionParams{
		Lines:           []billing.LineParams{{PriceID: priceHoodie}},
		CollectShipping: true,
	}, openrails.WithIdempotencyKey("shop-a-cs-1"))
	require.NoError(t, err)
	require.True(t, sessA.CustomerID.IsZero(), "pre-login checkout session starts unbound")

	prepARec := doJSON(t, mux, http.MethodPost, "/v1/network/checkout-sessions/"+sessA.ID.String()+"/prepare", shopperToken, "", map[string]any{})
	require.Equal(t, http.StatusOK, prepARec.Code, prepARec.Body.String())
	var prepA struct {
		CheckoutSession         billing.CheckoutSession `json:"checkout_session"`
		SelectedAddressID       string                  `json:"selected_address_id"`
		SelectedPaymentMethodID string                  `json:"selected_payment_method_id"`
		Addresses               []map[string]any        `json:"addresses"`
		PaymentMethods          []map[string]any        `json:"payment_methods"`
	}
	require.NoError(t, json.Unmarshal(prepARec.Body.Bytes(), &prepA))
	require.Equal(t, addr1ID, prepA.SelectedAddressID)
	require.Equal(t, savedPMID, prepA.SelectedPaymentMethodID)
	require.Len(t, prepA.Addresses, 1)
	require.Len(t, prepA.PaymentMethods, 1)
	require.Equal(t, catalog.Decimal("5.99"), prepA.CheckoutSession.ShippingAmount, prepARec.Body.String())
	require.NotNil(t, prepA.CheckoutSession.ShippingOption)
	require.Equal(t, "standard", prepA.CheckoutSession.ShippingOption.Code)
	require.Equal(t, catalog.Decimal("2.6"), prepA.CheckoutSession.TaxAmount) // 10% of (20.00 + 5.99) = 2.599 -> 2.60
	require.Equal(t, catalog.Decimal("28.59"), prepA.CheckoutSession.Total)

	// Drift guard: stale expected_total returns 409 total_changed with zero vault authorizations!
	driftRec := doJSON(t, mux, http.MethodPost, "/v1/network/checkout-sessions/"+sessA.ID.String()+"/pay", shopperToken, "pay-a-drift", map[string]any{
		"expected_total": "20.00",
	})
	require.Equal(t, http.StatusConflict, driftRec.Code, driftRec.Body.String())
	require.Contains(t, driftRec.Body.String(), string(billing.CodeTotalChanged))
	require.Equal(t, int32(0), vault.authCalls.Load(), "drift must refuse before minting any vault token")

	// 1-click Shop Pay settle on Shop A!
	payARec := doJSON(t, mux, http.MethodPost, "/v1/network/checkout-sessions/"+sessA.ID.String()+"/pay", shopperToken, "pay-a-1", map[string]any{
		"expected_total": "28.59",
	})
	require.Equal(t, http.StatusOK, payARec.Code, payARec.Body.String())
	var payA struct {
		CheckoutSession billing.CheckoutSession `json:"checkout_session"`
		Link            struct {
			ID         string             `json:"id"`
			MerchantID billing.MerchantID `json:"merchant_id"`
			CustomerID billing.CustomerID `json:"customer_id"`
		} `json:"link"`
	}
	require.NoError(t, json.Unmarshal(payARec.Body.Bytes(), &payA))
	require.Equal(t, billing.CheckoutSessionComplete, payA.CheckoutSession.Status)
	require.NotNil(t, payA.CheckoutSession.InvoiceID)
	require.Equal(t, int32(1), vault.authCalls.Load())
	custA := payA.Link.CustomerID
	require.False(t, custA.IsZero())

	// Verify immutable billing.invoice carries frozen shipping address, shipping option, and totals!
	invA, err := shopA.Invoices().Get(ctx, *payA.CheckoutSession.InvoiceID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoicePaid, invA.Status)
	require.Equal(t, custA, invA.CustomerID)
	require.Equal(t, catalog.Decimal("5.99"), invA.ShippingAmount)
	require.Equal(t, catalog.Decimal("2.6"), invA.TaxAmount)
	require.Equal(t, catalog.Decimal("28.59"), invA.Total)
	require.NotNil(t, invA.ShippingAddress)
	require.Equal(t, "100 Main St", invA.ShippingAddress.Line1)
	require.NotNil(t, invA.ShippingOption)
	require.Equal(t, "standard", invA.ShippingOption.Code)

	// 4. Shop B (shared): same shopper gets a DISTINCT random customer_id (zero cross-merchant correlation!).
	sessB, err := shopB.Checkouts().Create(ctx, billing.CreateCheckoutSessionParams{
		Lines: []billing.LineParams{{PriceID: pricePack}},
	}, openrails.WithIdempotencyKey("shop-b-cs-1"))
	require.NoError(t, err)

	prepBRec := doJSON(t, mux, http.MethodPost, "/v1/network/checkout-sessions/"+sessB.ID.String()+"/prepare", shopperToken, "", map[string]any{})
	require.Equal(t, http.StatusOK, prepBRec.Code, prepBRec.Body.String())

	payBRec := doJSON(t, mux, http.MethodPost, "/v1/network/checkout-sessions/"+sessB.ID.String()+"/pay", shopperToken, "pay-b-1", map[string]any{
		"expected_total": "12.00",
	})
	require.Equal(t, http.StatusOK, payBRec.Code, payBRec.Body.String())
	var payB struct {
		CheckoutSession billing.CheckoutSession `json:"checkout_session"`
		Link            struct {
			ID         string             `json:"id"`
			MerchantID billing.MerchantID `json:"merchant_id"`
			CustomerID billing.CustomerID `json:"customer_id"`
		} `json:"link"`
	}
	require.NoError(t, json.Unmarshal(payBRec.Body.Bytes(), &payB))
	require.Equal(t, billing.CheckoutSessionComplete, payB.CheckoutSession.Status)
	custB := payB.Link.CustomerID
	require.False(t, custB.IsZero())
	require.NotEqual(t, custA, custB, "Merchant A customer_id must NEVER equal Merchant B customer_id")

	// GET /v1/network/addresses and /v1/network/payment-methods return ListPage with per-item default flag.
	listAddrsRec := doJSON(t, mux, http.MethodGet, "/v1/network/addresses", shopperToken, "", nil)
	require.Equal(t, http.StatusOK, listAddrsRec.Code, listAddrsRec.Body.String())
	var addrsPage struct {
		Data []struct {
			ID      string `json:"id"`
			Default bool   `json:"default"`
		} `json:"data"`
		HasMore    bool    `json:"has_more"`
		NextCursor *string `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal(listAddrsRec.Body.Bytes(), &addrsPage))
	require.Len(t, addrsPage.Data, 1)
	require.True(t, addrsPage.Data[0].Default)
	require.False(t, addrsPage.HasMore)
	require.Nil(t, addrsPage.NextCursor)

	listPMsRec := doJSON(t, mux, http.MethodGet, "/v1/network/payment-methods", shopperToken, "", nil)
	require.Equal(t, http.StatusOK, listPMsRec.Code, listPMsRec.Body.String())
	var pmsPage struct {
		Data []struct {
			ID      string `json:"id"`
			Default bool   `json:"default"`
		} `json:"data"`
		HasMore    bool    `json:"has_more"`
		NextCursor *string `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal(listPMsRec.Body.Bytes(), &pmsPage))
	require.Len(t, pmsPage.Data, 1)
	require.Equal(t, savedPMID, pmsPage.Data[0].ID)
	require.True(t, pmsPage.Data[0].Default)
	require.False(t, pmsPage.HasMore)
	require.Nil(t, pmsPage.NextCursor)

	// GET /v1/network/links lists both active links.
	linksRec := doJSON(t, mux, http.MethodGet, "/v1/network/links", shopperToken, "", nil)
	require.Equal(t, http.StatusOK, linksRec.Code, linksRec.Body.String())
	var linksResp struct {
		Data []struct {
			ID         string             `json:"id"`
			MerchantID billing.MerchantID `json:"merchant_id"`
			Status     string             `json:"status"`
		} `json:"data"`
		HasMore    bool    `json:"has_more"`
		NextCursor *string `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal(linksRec.Body.Bytes(), &linksResp))
	require.Len(t, linksResp.Data, 2)
	require.False(t, linksResp.HasMore)
	require.Nil(t, linksResp.NextCursor)

	// 5. Lifecycle hygiene: customer.erased on Shop A revokes ONLY Shop A's link!
	_, err = shopA.Customers().Delete(ctx, custA)
	require.NoError(t, err)

	linksAfterEraseRec := doJSON(t, mux, http.MethodGet, "/v1/network/links", shopperToken, "", nil)
	require.Equal(t, http.StatusOK, linksAfterEraseRec.Code, linksAfterEraseRec.Body.String())
	require.NoError(t, json.Unmarshal(linksAfterEraseRec.Body.Bytes(), &linksResp))
	require.Len(t, linksResp.Data, 1)
	require.Equal(t, midB, linksResp.Data[0].MerchantID, "Shop A erasure must revoke Shop A link without touching Shop B")

	// 6. Lifecycle hygiene: merchant.retired on Shop B revokes links & marks provisioned_methods.removed=true
	// so subsequent card deletion and GDPR profile purge NEVER deadlock!
	graph := engine.Graph(eng)
	require.NotNil(t, graph)
	require.NotNil(t, graph.Runtime.Network)

	var profResp struct {
		ID network.ProfileID `json:"id"`
	}
	require.NoError(t, json.Unmarshal(profRec.Body.Bytes(), &profResp))
	parsedNetPMID, err := network.ParsePaymentMethodID(savedPMID)
	require.NoError(t, err)
	_, err = graph.Runtime.Network.RecordProvisionedMethod(ctx, network.ProvisionedMethod{
		ProfileID:              profResp.ID,
		NetworkPaymentMethodID: parsedNetPMID,
		MerchantID:             midB,
		CustomerID:             custB,
		PaymentMethodID:        billing.PaymentMethodID(uuid.New()),
	})
	require.NoError(t, err)

	// Retire Shop B via SoftDelete.
	_, err = graph.Runtime.Merchants.SoftDelete(ctx, midB)
	require.NoError(t, err)

	// Verify active provisioned methods for Shop B are now empty (marked removed=true).
	activeProv, err := graph.Runtime.Network.ListActiveProvisionedMethods(ctx, profResp.ID, parsedNetPMID)
	require.NoError(t, err)
	require.Empty(t, activeProv, "merchant retirement must mark provisioned_methods removed=true")

	// Card deletion and GDPR profile purge now succeed cleanly with ZERO ErrMerchantUnresolved deadlock!
	delPMRec := doJSON(t, mux, http.MethodDelete, "/v1/network/payment-methods/"+savedPMID, shopperToken, "", nil)
	require.Equal(t, http.StatusOK, delPMRec.Code, delPMRec.Body.String())
	var delPMRes billing.DeleteResult
	require.NoError(t, json.Unmarshal(delPMRec.Body.Bytes(), &delPMRes))
	require.True(t, delPMRes.Deleted)
	require.Equal(t, savedPMID, delPMRes.ID)
	require.Contains(t, vault.removedTokens, "vref_secret_tok_1")

	delProfRec := doJSON(t, mux, http.MethodDelete, "/v1/network/profile", shopperToken, "", nil)
	require.Equal(t, http.StatusOK, delProfRec.Code, delProfRec.Body.String())
}

type networkCA10PctTaxCalculator struct{}

func (networkCA10PctTaxCalculator) Calculate(_ context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
	if req.Address == nil || req.Address.Country != "US" || req.Address.State != "CA" {
		return billing.TaxCalculationResult{CalculationID: "calc_net_zero", TaxAmount: "0.00", TaxInclusiveAmount: "0.00"}, nil
	}
	var (
		lines         []billing.TaxCalculatedLine
		totalTaxMinor int64
	)
	for _, ln := range req.Lines {
		amt, err := moneyutil.DecimalToRailMinor(string(req.Currency), string(ln.Amount))
		if err != nil {
			return billing.TaxCalculationResult{}, err
		}
		taxMinor := (int64(amt)*100_000 + 500_000) / 1_000_000
		totalTaxMinor += taxMinor
		pos := ln.Position
		lines = append(lines, billing.TaxCalculatedLine{
			LinePosition:     &pos,
			DisplayName:      "CA Sales Tax",
			Jurisdiction:     "US-CA",
			TaxType:          billing.TaxTypeSalesTax,
			RatePPM:          100_000,
			TaxableAmount:    ln.Amount,
			TaxAmount:        catalog.Decimal(fmt.Sprintf("%d.%02d", taxMinor/100, taxMinor%100)),
			TaxabilityReason: billing.TaxabilityStandard,
		})
	}
	if req.ShippingAmount != "" && req.ShippingAmount != "0.00" {
		shipAmt, err := moneyutil.DecimalToRailMinor(string(req.Currency), string(req.ShippingAmount))
		if err != nil {
			return billing.TaxCalculationResult{}, err
		}
		shipTax := (int64(shipAmt)*100_000 + 500_000) / 1_000_000
		totalTaxMinor += shipTax
		lines = append(lines, billing.TaxCalculatedLine{
			DisplayName:      "CA Sales Tax",
			Jurisdiction:     "US-CA",
			TaxType:          billing.TaxTypeSalesTax,
			RatePPM:          100_000,
			TaxableAmount:    req.ShippingAmount,
			TaxAmount:        catalog.Decimal(fmt.Sprintf("%d.%02d", shipTax/100, shipTax%100)),
			TaxabilityReason: billing.TaxabilityStandard,
		})
	}
	return billing.TaxCalculationResult{
		CalculationID:      "calc_net_ca",
		TaxAmount:          catalog.Decimal(fmt.Sprintf("%d.%02d", totalTaxMinor/100, totalTaxMinor%100)),
		TaxInclusiveAmount: "0.00",
		Lines:              lines,
	}, nil
}

func (networkCA10PctTaxCalculator) Commit(context.Context, billing.TaxCommitRequest) (billing.TaxCommitResult, error) {
	return billing.TaxCommitResult{TransactionID: "tx_net_ca"}, nil
}

func (networkCA10PctTaxCalculator) Reverse(context.Context, billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	return billing.TaxReversalResult{ReversalID: "rev_net_ca"}, nil
}
