//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/iam"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

func TestMerchantEnvironments(t *testing.T) {
	t.Run("OR-J04-S140/live-and-test-books-share-slug-and-are-completely-firewalled", func(t *testing.T) {
		a := newAuthorityWorld(t, fullWrites, func(w *world) {
			alpha := cfgMerchant(w.cfg, "alpha")
			alpha.Environment = billing.MerchantEnvironmentLive
			setCfgMerchant(&w.cfg, "alpha", alpha)
			w.cfg.Merchants = append(w.cfg.Merchants, billing.MerchantDeclaration{
				MerchantDocument: billing.MerchantDocument{
					Slug:             "alpha",
					Environment:      billing.MerchantEnvironmentTest,
					DisplayName:      "Alpha Test",
					MerchantSettings: billing.MerchantSettings{PricingUnits: []billing.PricingUnit{creditsUnit}},
				},
			})
		})

		ctx := t.Context()
		liveID, err := a.engine.DeclaredMerchant("alpha")
		require.NoError(t, err)
		liveExplicitID, err := a.engine.DeclaredMerchant("alpha:live")
		require.NoError(t, err)
		require.Equal(t, liveID, liveExplicitID)

		testID, err := a.engine.DeclaredMerchant("alpha:test")
		require.NoError(t, err)
		require.NotEqual(t, liveID, testID, "live and test environments must be distinct merchant books")

		// Provision an AuthKit group and API key bound strictly to the test book.
		owner := iam.UserSubject(a.alice.ID)
		testGroup, err := a.auth.Groups().Create(ctx, iam.NewGroup{ID: testID.String(), TenantID: a.tenant, Persona: a.merchant.Persona, Owner: &owner})
		require.NoError(t, err)
		testKey, err := a.auth.APIKeys().Create(ctx, iam.SystemIdentity(), iam.GroupByID(testGroup.ID), iam.NewAPIKey{Name: "test-backend", Role: a.merchant.Owner})
		require.NoError(t, err)
		testRemote := a.remote(t, testID, testKey.Secret)

		// Configuration responses report environment and bidirectional pairing.
		liveCfg, err := invoke[*billing.MerchantConfigurationState](ctx, a.alphaRemote, "GetMerchantConfiguration")
		require.NoError(t, err)
		require.Equal(t, billing.MerchantEnvironmentLive, liveCfg.Environment)
		require.NotNil(t, liveCfg.PairedMerchantID)
		require.Equal(t, testID, *liveCfg.PairedMerchantID)

		testCfg, err := invoke[*billing.MerchantConfigurationState](ctx, testRemote, "GetMerchantConfiguration")
		require.NoError(t, err)
		require.Equal(t, billing.MerchantEnvironmentTest, testCfg.Environment)
		require.NotNil(t, testCfg.PairedMerchantID)
		require.Equal(t, liveID, *testCfg.PairedMerchantID)

		// Cross-environment API key precondition is refused before execution.
		status, raw := a.request(t, http.MethodGet, "/v1/configuration", testKey.Secret, nil, map[string]string{
			merchant.ExpectedHeader: liveID.String(),
		})
		require.Equal(t, http.StatusPreconditionFailed, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeMerchantMismatch))

		status, raw = a.request(t, http.MethodGet, "/v1/configuration", a.alphaKey.Secret, nil, map[string]string{
			merchant.ExpectedHeader: testID.String(),
		})
		require.Equal(t, http.StatusPreconditionFailed, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeMerchantMismatch))

		start := a.clock.Now().Add(-time.Hour)
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		fleetUSD := func() int64 {
			rows, err := database.GenDirectory().FleetRevenueByCurrency(ctx, gen.FleetRevenueByCurrencyParams{Since: start})
			require.NoError(t, err)
			for _, r := range rows {
				if r.Currency == "USD" {
					return r.SettledAmount
				}
			}
			return 0
		}
		cashMetric := func(client *openrails.Client) int64 {
			var sum int64
			for _, row := range metricTable(t, client, billing.QueryMetricsParams{
				Measures: []string{"cash"},
				Filters:  map[string][]string{"currency": {"USD"}},
				Range:    &billing.MetricsRange{From: start.Format(time.RFC3339), To: a.clock.Now().Add(time.Minute).Format(time.RFC3339)},
			}) {
				if row["cash"] != nil {
					sum += whole(t, row["cash"])
				}
			}
			return sum
		}

		// Write customer, catalog product/price, invoice and $15 payment into the TEST book.
		testCustomer := billing.CustomerID(uuid.New())
		_, err = testRemote.Customers().Create(ctx, billing.CreateCustomerParams{CustomerID: testCustomer})
		require.NoError(t, err)
		testProd, err := testRemote.Catalog().CreateProduct(ctx, billing.CreateProductParams{Key: "test-pack", DisplayName: "Test Pack"})
		require.NoError(t, err)
		testPrice, err := testRemote.Catalog().CreatePrice(ctx, billing.CreatePriceParams{
			Key: "test-once", ProductID: testProd.ID, Kind: catalog.PriceFixed, Currency: "USD",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(15_000_000)},
		})
		require.NoError(t, err)
		testInv, err := testRemote.Invoices().Create(ctx, billing.CreateInvoiceParams{
			CustomerID: testCustomer,
			Lines:      []billing.LineParams{{PriceID: testPrice.ID}},
		}, openrails.WithIdempotencyKey("env-test-inv"))
		require.NoError(t, err)
		_, err = invoke[*billing.Payment](ctx, testRemote, "RecordExternalPayment", billing.RecordExternalPaymentParams{
			InvoiceID: testInv.ID, Amount: decUSD(15_000_000), TransactionID: "env-test-pay",
		})
		require.NoError(t, err)

		// Live book sees nothing from the test book.
		_, err = a.alphaRemote.Customers().Get(ctx, testCustomer)
		require.Error(t, err, "live book must not see test customer")
		liveProds, err := invoke[*billing.ListPage[billing.Product]](ctx, a.alphaRemote, "ListProducts", billing.ProductListParams{})
		require.NoError(t, err)
		require.Empty(t, liveProds.Items, "live book must not see test catalog")
		require.Zero(t, cashMetric(a.alphaRemote), "live metrics must not include test cash")
		require.EqualValues(t, 15_000_000, cashMetric(testRemote), "test metrics record test cash")
		require.Zero(t, fleetUSD(), "live fleet revenue must never include test-environment payments")

		// Public pricing routes resolve bare slug to live and <slug>:test to test.
		status, raw = a.request(t, http.MethodGet, "/v1/merchants/alpha/pricing", "", nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var livePricing billing.PublicPricingTable
		require.NoError(t, json.Unmarshal(raw, &livePricing))
		require.Empty(t, livePricing.Products)

		status, raw = a.request(t, http.MethodGet, "/v1/merchants/alpha:test/pricing", "", nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var testPricing billing.PublicPricingTable
		require.NoError(t, json.Unmarshal(raw, &testPricing))
		require.Len(t, testPricing.Products, 1)
		require.Equal(t, "test-pack", testPricing.Products[0].Key)

		// Test event log stamps environment = "test" and live log is still empty.
		testEvents, err := invoke[*billing.EventPage](ctx, testRemote, "ListEvents", billing.EventListParams{Limit: 50})
		require.NoError(t, err)
		require.NotEmpty(t, testEvents.Data)
		for _, evt := range testEvents.Data {
			require.Equal(t, testID, evt.MerchantID)
			require.Equal(t, billing.MerchantEnvironmentTest, evt.Environment)
		}
		liveEventsBefore, err := invoke[*billing.EventPage](ctx, a.alphaRemote, "ListEvents", billing.EventListParams{Limit: 50})
		require.NoError(t, err)
		require.Empty(t, liveEventsBefore.Data)

		// Now write customer, catalog product/price, invoice and $25 payment into the LIVE book.
		liveCustomer := billing.CustomerID(uuid.New())
		_, err = a.alphaRemote.Customers().Create(ctx, billing.CreateCustomerParams{CustomerID: liveCustomer})
		require.NoError(t, err)
		liveProd, err := a.alphaRemote.Catalog().CreateProduct(ctx, billing.CreateProductParams{Key: "live-pack", DisplayName: "Live Pack"})
		require.NoError(t, err)
		livePrice, err := a.alphaRemote.Catalog().CreatePrice(ctx, billing.CreatePriceParams{
			Key: "live-once", ProductID: liveProd.ID, Kind: catalog.PriceFixed, Currency: "USD",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(25_000_000)},
		})
		require.NoError(t, err)
		liveInv, err := a.alphaRemote.Invoices().Create(ctx, billing.CreateInvoiceParams{
			CustomerID: liveCustomer,
			Lines:      []billing.LineParams{{PriceID: livePrice.ID}},
		}, openrails.WithIdempotencyKey("env-live-inv"))
		require.NoError(t, err)
		_, err = invoke[*billing.Payment](ctx, a.alphaRemote, "RecordExternalPayment", billing.RecordExternalPaymentParams{
			InvoiceID: liveInv.ID, Amount: decUSD(25_000_000), TransactionID: "env-live-pay",
		})
		require.NoError(t, err)

		// Test book still sees nothing from the live book; metrics and fleet remain strictly separated.
		_, err = testRemote.Customers().Get(ctx, liveCustomer)
		require.Error(t, err, "test book must not see live customer")
		require.EqualValues(t, 25_000_000, cashMetric(a.alphaRemote))
		require.EqualValues(t, 15_000_000, cashMetric(testRemote))
		require.EqualValues(t, 25_000_000, fleetUSD(), "fleet revenue counts live book only")

		liveEvents, err := invoke[*billing.EventPage](ctx, a.alphaRemote, "ListEvents", billing.EventListParams{Limit: 50})
		require.NoError(t, err)
		require.NotEmpty(t, liveEvents.Data)
		for _, evt := range liveEvents.Data {
			require.Equal(t, liveID, evt.MerchantID)
			require.Equal(t, billing.MerchantEnvironmentLive, evt.Environment)
		}
	})

	t.Run("OR-J04-S141/live-and-test-books-enforce-strict-psp-and-solana-firewall", func(t *testing.T) {
		treasuryLive := solanago.NewWallet().PublicKey().String()
		treasuryDev := solanago.NewWallet().PublicKey().String()
		treasuryTestnet := solanago.NewWallet().PublicKey().String()

		// Part A: Declaration-level firewall refuses cross-environment card PSPs and Solana networks.
		t.Run("declaration-firewall", func(t *testing.T) {
			a := newAccountClassWorld(t, billing.PSPs{
				"stripe-live":    embedded.StripePSP{AccountID: "acct_fw", Environment: billing.EnvironmentLive, SecretKey: "sk_live_fw", WebhookSigningSecret: "whsec_live_fw"}.PSPConfig(),
				"stripe-test":    embedded.StripePSP{AccountID: "acct_fw_bad", Environment: billing.EnvironmentTest, SecretKey: "sk_test_fw", WebhookSigningSecret: "whsec_test_fw"}.PSPConfig(),
				"nmi-test":       embedded.NMIPSP{GatewayID: "gw_fw_bad", Environment: billing.EnvironmentTest, SecurityKey: "nmi-test-key", WebhookSigningSecret: "nmi-test-wh"}.PSPConfig(),
				"ccbill-sandbox": embedded.CCBillPSP{ClientAccnum: "999999", Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentSandbox, Salts: map[string]string{"0000": "critical-salt"}}.PSPConfig(),
				"solana-mainnet": embedded.SolanaPSP{Environment: billing.EnvironmentMainnet, Treasury: treasuryLive}.PSPConfig(),
				"solana-devnet":  embedded.SolanaPSP{Environment: billing.EnvironmentDevnet, Treasury: treasuryDev}.PSPConfig(),
				"solana-testnet": embedded.SolanaPSP{Environment: billing.EnvironmentTestnet, Treasury: treasuryTestnet}.PSPConfig(),
			}, nil, func(w *world) {
				w.cfg.Merchants = append(w.cfg.Merchants, billing.MerchantDeclaration{
					MerchantDocument: billing.MerchantDocument{
						Slug:        "alpha",
						Environment: billing.MerchantEnvironmentTest,
						DisplayName: "Alpha Test",
						PSPs: billing.PSPs{
							"stripe-live":    embedded.StripePSP{AccountID: "acct_fw_bad_live", Environment: billing.EnvironmentLive, SecretKey: "sk_live_bad", WebhookSigningSecret: "whsec_live_bad"}.PSPConfig(),
							"nmi-live":       embedded.NMIPSP{GatewayID: "gw_fw_bad_live", Environment: billing.EnvironmentLive, SecurityKey: "nmi-live-key", WebhookSigningSecret: "nmi-live-wh"}.PSPConfig(),
							"ccbill-live":    embedded.CCBillPSP{ClientAccnum: "999998", Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentLive, Salts: map[string]string{"0000": "critical-salt"}}.PSPConfig(),
							"solana-mainnet": embedded.SolanaPSP{Environment: billing.EnvironmentMainnet, Treasury: treasuryLive}.PSPConfig(),
							"stripe-test":    embedded.StripePSP{AccountID: "acct_fw", Environment: billing.EnvironmentTest, SecretKey: "sk_test_fw", WebhookSigningSecret: "whsec_test_fw"}.PSPConfig(),
							"nmi-test":       embedded.NMIPSP{GatewayID: "gw_fw_test", Environment: billing.EnvironmentTest, SecurityKey: "nmi-test-key", WebhookSigningSecret: "nmi-test-wh"}.PSPConfig(),
							"ccbill-sandbox": embedded.CCBillPSP{ClientAccnum: "999999", Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentSandbox, Salts: map[string]string{"0000": "critical-salt"}}.PSPConfig(),
							"solana-devnet":  embedded.SolanaPSP{Environment: billing.EnvironmentDevnet, Treasury: treasuryDev}.PSPConfig(),
							"solana-testnet": embedded.SolanaPSP{Environment: billing.EnvironmentTestnet, Treasury: treasuryTestnet}.PSPConfig(),
						},
					},
				})
			})

			livePSPs := pspIDs(t, a.alpha)
			require.Contains(t, livePSPs, "stripe-live")
			require.Contains(t, livePSPs, "solana-mainnet")
			for _, rejected := range []string{"stripe-test", "nmi-test", "ccbill-sandbox", "solana-devnet", "solana-testnet"} {
				require.NotContains(t, livePSPs, rejected, "live book must refuse %s", rejected)
			}

			alphaTest, err := declaredMerchant(a.engine, "alpha:test")
			require.NoError(t, err)
			testPSPs := pspIDs(t, alphaTest)
			for _, allowed := range []string{"stripe-test", "nmi-test", "ccbill-sandbox", "solana-devnet", "solana-testnet"} {
				require.Contains(t, testPSPs, allowed, "test book must accept %s", allowed)
			}
			for _, rejected := range []string{"stripe-live", "nmi-live", "ccbill-live", "solana-mainnet"} {
				require.NotContains(t, testPSPs, rejected, "test book must refuse %s", rejected)
			}
		})

		// Part B: CreatePSP API firewall over Vault refuses cross-environment card PSPs and Solana networks.
		t.Run("api-create-psp-firewall", func(t *testing.T) {
			a, _ := newPSPWorld(t, func(w *world) {
				alpha := cfgMerchant(w.cfg, "alpha")
				alpha.Environment = billing.MerchantEnvironmentLive
				setCfgMerchant(&w.cfg, "alpha", alpha)
				w.cfg.Merchants = append(w.cfg.Merchants, billing.MerchantDeclaration{
					MerchantDocument: billing.MerchantDocument{
						Slug:        "alpha",
						Environment: billing.MerchantEnvironmentTest,
						DisplayName: "Alpha Test",
					},
				})
			})

			ctx := t.Context()
			testID, err := a.engine.DeclaredMerchant("alpha:test")
			require.NoError(t, err)
			owner := iam.UserSubject(a.alice.ID)
			testGroup, err := a.auth.Groups().Create(ctx, iam.NewGroup{ID: testID.String(), TenantID: a.tenant, Persona: a.merchant.Persona, Owner: &owner})
			require.NoError(t, err)
			testKey, err := a.auth.APIKeys().Create(ctx, iam.SystemIdentity(), iam.GroupByID(testGroup.ID), iam.NewAPIKey{Name: "test-backend", Role: a.merchant.Owner})
			require.NoError(t, err)
			testRemote := a.remote(t, testID, testKey.Secret)

			// Live book refuses test Stripe, test/sandbox NMI, sandbox CCBill, and Solana devnet/testnet.
			for _, bad := range []billing.CreatePSPParams{
				{Key: "stripe-test", Rail: billing.RailStripe, Environment: billing.EnvironmentTest, PSPAccount: billing.PSPAccount{AccountID: "acct_e2e"}, Credentials: map[string]string{"secret_key": "sk_test_critical", "webhook_signing_secret": "whsec_critical"}},
				{Key: "nmi-test", Rail: billing.RailNMI, Environment: billing.EnvironmentTest, PSPAccount: billing.PSPAccount{GatewayID: "gw-test"}, Credentials: map[string]string{"security_key": "critical-nmi-key", "webhook_signing_secret": "critical-nmi-wh"}},
				{Key: "nmi-sandbox", Rail: billing.RailNMI, Environment: billing.EnvironmentSandbox, PSPAccount: billing.PSPAccount{GatewayID: "gw-sbx"}, Credentials: map[string]string{"security_key": "critical-nmi-key", "webhook_signing_secret": "critical-nmi-wh"}},
				{Key: "ccbill-sbx", Rail: billing.RailCCBill, Environment: billing.EnvironmentSandbox, PSPAccount: billing.PSPAccount{ClientAccnum: "999999"}, Subaccounts: []billing.CCBillSubaccountParams{{Subaccount: "0000", Default: true, Salt: ptr("critical-salt")}}},
				{Key: "sol-devnet", Rail: billing.RailSolana, Environment: billing.EnvironmentDevnet, PSPAccount: billing.PSPAccount{Treasury: treasuryDev}},
				{Key: "sol-testnet", Rail: billing.RailSolana, Environment: billing.EnvironmentTestnet, PSPAccount: billing.PSPAccount{Treasury: treasuryTestnet}},
			} {
				_, err := invoke[*billing.PSP](ctx, a.alphaRemote, "CreatePSP", bad)
				status, code := refusalCode(t, err)
				require.Equal(t, http.StatusConflict, status, "live book CreatePSP %s", bad.Key)
				require.Equal(t, billing.CodePSPEnvironmentRefused, code, "live book CreatePSP %s", bad.Key)
			}

			// Test book refuses live Stripe, live NMI, live CCBill, and Solana mainnet.
			for _, bad := range []billing.CreatePSPParams{
				{Key: "stripe-live", Rail: billing.RailStripe, Environment: billing.EnvironmentLive, PSPAccount: billing.PSPAccount{AccountID: "acct_live"}, Credentials: map[string]string{"secret_key": "sk_live_critical", "webhook_signing_secret": "whsec_critical"}},
				{Key: "nmi-live", Rail: billing.RailNMI, Environment: billing.EnvironmentLive, PSPAccount: billing.PSPAccount{GatewayID: "gw-live"}, Credentials: map[string]string{"security_key": "critical-nmi-key", "webhook_signing_secret": "critical-nmi-wh"}},
				{Key: "ccbill-live", Rail: billing.RailCCBill, Environment: billing.EnvironmentLive, PSPAccount: billing.PSPAccount{ClientAccnum: "999999"}, Subaccounts: []billing.CCBillSubaccountParams{{Subaccount: "0000", Default: true, Salt: ptr("critical-salt")}}},
				{Key: "sol-mainnet", Rail: billing.RailSolana, Environment: billing.EnvironmentMainnet, PSPAccount: billing.PSPAccount{Treasury: treasuryLive}},
			} {
				_, err := invoke[*billing.PSP](ctx, testRemote, "CreatePSP", bad)
				status, code := refusalCode(t, err)
				require.Equal(t, http.StatusConflict, status, "test book CreatePSP %s", bad.Key)
				require.Equal(t, billing.CodePSPEnvironmentRefused, code, "test book CreatePSP %s", bad.Key)
			}

			// Test book accepts valid Solana devnet PSP cleanly.
			solPSP, err := invoke[*billing.PSP](ctx, testRemote, "CreatePSP", billing.CreatePSPParams{
				Key:         "sol-devnet",
				Rail:        billing.RailSolana,
				Environment: billing.EnvironmentDevnet,
				PSPAccount:  billing.PSPAccount{Treasury: treasuryDev},
			})
			require.NoError(t, err)
			require.Equal(t, billing.RailSolana, solPSP.Rail)
			require.Equal(t, billing.EnvironmentDevnet, solPSP.Environment)
		})
	})

	t.Run("OR-J04-S142/boot-backfills-unpaired-live-merchant-and-skips-deleted-group-members", func(t *testing.T) {
		w := bareWorld(t)
		keys := staffKeys(t)
		overlay := vaultOverlay(t)
		overlay["trusted_proxies"] = []string{"127.0.0.1/32"}
		overlay["clickhouse"] = map[string]string{"url": ""}
		boot := func() (*staffServer, func()) {
			t.Helper()
			base, log, cmd := runServer(t, w, keys, overlay)
			eventually(t, func() bool {
				return strings.Contains(log.String(), "OpenRails background work running")
			}, 90*time.Second, 200*time.Millisecond, "the server starts its background work: %s", log)
			stop := func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Signal(syscall.SIGTERM)
					_ = cmd.Wait()
				}
			}
			return &staffServer{base: base, log: log}, stop
		}

		// 1. Provision a merchant with an owner, a Vault display name, and a second live-group member.
		s1, stop1 := boot()
		owner, session := s1.owner(t)
		ownerID := owner.userID(t, session)
		status, raw := owner.call(t, http.MethodPost, "/admin/merchants", session, map[string]string{
			"name":         "legacy-shop",
			"display_name": "Legacy Shop",
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var created consoleMerchant
		require.NoError(t, json.Unmarshal(raw, &created))
		require.NotNil(t, created.PairedMerchantID)
		former := s1.invitee(t, owner, session, created.ID, "merchant:support", "former@critical.invalid", "former", "203.0.113.9")
		formerID := former.b.userID(t, former.session)
		stop1()

		// 2. Simulate an upgraded deployment with an unpaired live merchant whose
		// AuthKit group still contains a soft-deleted member.
		merchantsTbl := pgx.Identifier{w.schema, "merchants"}.Sanitize()
		authUsersTbl := pgx.Identifier{w.schema + "_auth", "users"}.Sanitize()
		authGroupsTbl := pgx.Identifier{w.schema + "_auth", "permission_groups"}.Sanitize()
		_, err := w.pool.Exec(t.Context(), "UPDATE "+merchantsTbl+" SET paired_merchant_id = NULL WHERE id = $1::uuid", created.ID)
		require.NoError(t, err)
		_, err = w.pool.Exec(t.Context(),
			"UPDATE "+merchantsTbl+" SET status = 'deleted', deleted_at = now(), permission_group_deleted_at = now(), paired_merchant_id = NULL WHERE id = $1::uuid",
			*created.PairedMerchantID)
		require.NoError(t, err)
		_, err = w.pool.Exec(t.Context(), "DELETE FROM "+authGroupsTbl+" WHERE id = $1::uuid", *created.PairedMerchantID)
		require.NoError(t, err)
		_, err = w.pool.Exec(t.Context(), "UPDATE "+authUsersTbl+" SET deleted_at = now() WHERE id = $1::uuid", formerID)
		require.NoError(t, err)

		// 3. Reboot: startup reconciler backfills the paired test book, mirrors only
		// live group members, skips the soft-deleted user, and copies the Vault display name.
		s2, stop2 := boot()
		require.Contains(t, s2.log.String(), "backfilled paired test books", "boot log must record the backfill: %s", s2.log)
		owner.s = s2
		after := owner.consoleMerchants(t, session)
		require.Len(t, after, 2)
		liveEntry := after[created.ID]
		require.NotNil(t, liveEntry.PairedMerchantID)
		require.NotEqual(t, *created.PairedMerchantID, *liveEntry.PairedMerchantID)
		testEntry := after[*liveEntry.PairedMerchantID]
		require.Equal(t, "legacy-shop", testEntry.Slug)
		require.Equal(t, "test", testEntry.Environment)
		require.NotNil(t, testEntry.PairedMerchantID)
		require.Equal(t, created.ID, *testEntry.PairedMerchantID)
		require.Equal(t, "Legacy Shop", testEntry.DisplayName)

		testMembers := owner.groupMembers(t, session, testEntry.ID)
		require.Equal(t, "merchant:owner", testMembers[ownerID], "live owner must be mirrored onto the backfilled test book")
		_, hasFormer := testMembers[formerID]
		require.False(t, hasFormer, "soft-deleted user in the live group must not be mirrored onto the backfilled test book")
		stop2()

		// 4. Subsequent reboot is a no-op and preserves the paired IDs.
		s3, stop3 := boot()
		defer stop3()
		require.NotContains(t, s3.log.String(), "backfilled paired test books")
		owner.s = s3
		rechecked := owner.consoleMerchants(t, session)
		require.Len(t, rechecked, 2)
		require.Equal(t, liveEntry.PairedMerchantID, rechecked[created.ID].PairedMerchantID)
	})
}
