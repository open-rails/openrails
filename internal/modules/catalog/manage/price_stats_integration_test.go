//go:build integration

package manage

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func TestPriceSubscribersRollupIncludesArchivedAndNormalizesMRR(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "svc_pstats_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:18]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
	})

	dbConn, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	merchantID := uuid.New()
	pspID := uuid.New()
	productID := uuid.New()
	archivedLegacyID := uuid.New()
	currentMonthlyID := uuid.New()
	annualID := uuid.New()
	oneTimeID := uuid.New()
	now := time.Now().UTC()

	pool := dbConn.DataPool()
	_, err = pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, status, environment, catalog_source) VALUES ($1, $2, 'active', 'test', 'dashboard')`, merchantID, "m-"+merchantID.String()[:8])
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'mobius', 'nmi', 'test', 'acct1')`, merchantID, pspID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_rank, archived, revision) VALUES ($1, $2, 'pro', 'Pro', 1, false, 1)`, merchantID, productID)
	require.NoError(t, err)

	// 1. Archived grandfathered $19/mo (720h) price.
	_, err = pool.Exec(ctx, `INSERT INTO billing.prices (id, merchant_id, product_id, archived, amount, currency, billing_interval_hours, key, provider_owned, provider_access_default, revision, public_id, kind, edits) VALUES ($1, $2, $3, true, 19000000, 'USD', 720, 'monthly', false, false, 0, 'pro:monthly:v1', 'fixed', 0)`, archivedLegacyID, merchantID, productID)
	require.NoError(t, err)
	// 2. Current live $23/mo (1 calendar month) price.
	_, err = pool.Exec(ctx, `INSERT INTO billing.prices (id, merchant_id, product_id, archived, amount, currency, billing_interval_months, key, provider_owned, provider_access_default, revision, public_id, kind, edits) VALUES ($1, $2, $3, false, 23000000, 'USD', 1, 'monthly', false, false, 1, 'pro:monthly:v2', 'fixed', 0)`, currentMonthlyID, merchantID, productID)
	require.NoError(t, err)
	// 3. Annual $120/yr (12 calendar months -> $10/mo per seat) price.
	_, err = pool.Exec(ctx, `INSERT INTO billing.prices (id, merchant_id, product_id, archived, amount, currency, billing_interval_months, key, provider_owned, provider_access_default, revision, public_id, kind, edits) VALUES ($1, $2, $3, false, 120000000, 'USD', 12, 'annual', false, false, 0, 'pro:annual:v1', 'fixed', 0)`, annualID, merchantID, productID)
	require.NoError(t, err)
	// 4. One-time $50 price (no recurring MRR).
	_, err = pool.Exec(ctx, `INSERT INTO billing.prices (id, merchant_id, product_id, archived, amount, currency, key, provider_owned, provider_access_default, revision, public_id, kind, edits) VALUES ($1, $2, $3, false, 50000000, 'USD', 'lifetime', false, false, 0, 'pro:lifetime:v1', 'fixed', 0)`, oneTimeID, merchantID, productID)
	require.NoError(t, err)

	insertSub := func(priceID uuid.UUID, status string, qty *int, deleted bool) {
		custID := uuid.New()
		_, err := pool.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, merchantID, custID)
		require.NoError(t, err)
		var deletedAt, endedAt *time.Time
		var endReason *string
		if deleted {
			deletedAt = &now
		}
		if status == "ended" {
			endedAt = &now
			er := "user"
			endReason = &er
		}
		periodEnd := now.Add(24 * time.Hour)
		_, err = pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, status, quantity, current_period_ends_at, ended_at, end_reason, deleted_at, provider_access_default_snapshot) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'engine', true, $7, $8, $9, $10, $11, $12, false)`,
			merchantID, uuid.New(), custID, productID, priceID, pspID, status, qty, periodEnd, endedAt, endReason, deletedAt)
		require.NoError(t, err)
	}

	// Archived $19/mo: 2 active + 1 past_due + 1 ended (ignored) + 1 deleted active (ignored) => 2 active, 1 past_due, $57 MRR.
	insertSub(archivedLegacyID, "active", nil, false)
	insertSub(archivedLegacyID, "active", nil, false)
	insertSub(archivedLegacyID, "past_due", nil, false)
	insertSub(archivedLegacyID, "ended", nil, false)
	insertSub(archivedLegacyID, "active", nil, true)

	// Current $23/mo: 1 active (qty=2) => 1 active, 0 past_due, $46 MRR.
	qty2 := 2
	insertSub(currentMonthlyID, "active", &qty2, false)

	// Annual $120/yr: 1 active + 1 past_due => 1 active, 1 past_due, $20 MRR.
	insertSub(annualID, "active", nil, false)
	insertSub(annualID, "past_due", nil, false)

	svc := New(logger, Deps{
		DB:             dbConn,
		ProductService: catalog.NewProductService(dbConn),
		PriceService:   catalog.NewPriceService(dbConn),
	})
	mctx := merchant.WithID(ctx, billing.MerchantID(merchantID))

	// ListPrices must include archived prices and hydrate subscriber counts & MRR for all of them.
	page, err := svc.ListPrices(mctx, billing.PriceListParams{})
	require.NoError(t, err)
	byID := make(map[billing.PriceID]billing.Price, len(page.Items))
	for _, p := range page.Items {
		byID[p.ID] = p
	}

	legacy := byID[billing.PriceID("pro:monthly:v1")]
	require.True(t, legacy.Archived)
	require.NotNil(t, legacy.Subscribers)
	require.Equal(t, int64(2), legacy.Subscribers.Active)
	require.Equal(t, int64(1), legacy.Subscribers.PastDue)
	require.NotNil(t, legacy.Subscribers.MRR)
	require.Equal(t, catalogwire.Decimal("57"), *legacy.Subscribers.MRR)

	current := byID[billing.PriceID("pro:monthly:v2")]
	require.NotNil(t, current.Subscribers)
	require.Equal(t, int64(1), current.Subscribers.Active)
	require.Equal(t, int64(0), current.Subscribers.PastDue)
	require.NotNil(t, current.Subscribers.MRR)
	require.Equal(t, catalogwire.Decimal("46"), *current.Subscribers.MRR)

	annual := byID[billing.PriceID("pro:annual:v1")]
	require.NotNil(t, annual.Subscribers)
	require.Equal(t, int64(1), annual.Subscribers.Active)
	require.Equal(t, int64(1), annual.Subscribers.PastDue)
	require.NotNil(t, annual.Subscribers.MRR)
	require.Equal(t, catalogwire.Decimal("20"), *annual.Subscribers.MRR)

	oneTime := byID[billing.PriceID("pro:lifetime:v1")]
	require.NotNil(t, oneTime.Subscribers)
	require.Equal(t, int64(0), oneTime.Subscribers.Active)
	require.Equal(t, int64(0), oneTime.Subscribers.PastDue)
	require.Nil(t, oneTime.Subscribers.MRR)

	// GetPrice on the archived legacy price must return the exact same summary.
	detail, err := svc.GetPrice(mctx, billing.PriceID("pro:monthly:v1"))
	require.NoError(t, err)
	require.NotNil(t, detail.Subscribers)
	require.Equal(t, int64(2), detail.Subscribers.Active)
	require.Equal(t, int64(1), detail.Subscribers.PastDue)
	require.NotNil(t, detail.Subscribers.MRR)
	require.Equal(t, catalogwire.Decimal("57"), *detail.Subscribers.MRR)

	// Distinct customer counting & live-PSP test exclusion:
	// 1) A single customer holding 2 active subscriptions on the same price counts
	//    as 1 distinct active subscriber while summing both subscriptions' MRR.
	// 2) Once a live PSP exists on the merchant, subscriptions on the test PSP are
	//    excluded from both subscriber counts and MRR.
	livePSPID := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'mobius-live', 'nmi', 'live', 'acct-live')`, merchantID, livePSPID)
	require.NoError(t, err)
	dupCustID := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, merchantID, dupCustID)
	require.NoError(t, err)
	periodEnd := now.Add(24 * time.Hour)
	for range 2 {
		_, err = pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, status, current_period_ends_at, provider_access_default_snapshot) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'active', $7, false)`,
			merchantID, uuid.New(), dupCustID, productID, currentMonthlyID, livePSPID, periodEnd)
		require.NoError(t, err)
	}

	pageLive, err := svc.ListPrices(mctx, billing.PriceListParams{})
	require.NoError(t, err)
	byIDLive := make(map[billing.PriceID]billing.Price, len(pageLive.Items))
	for _, p := range pageLive.Items {
		byIDLive[p.ID] = p
	}
	// Legacy price only had test-PSP subs -> excluded once live PSP exists.
	require.Equal(t, int64(0), byIDLive[billing.PriceID("pro:monthly:v1")].Subscribers.Active)
	require.Equal(t, int64(0), byIDLive[billing.PriceID("pro:monthly:v1")].Subscribers.PastDue)
	require.Equal(t, catalogwire.Decimal("0"), *byIDLive[billing.PriceID("pro:monthly:v1")].Subscribers.MRR)
	// Current price has 1 distinct live customer with 2 active $23 subs -> Active=1, MRR=$46 (test-PSP sub excluded).
	require.Equal(t, int64(1), byIDLive[billing.PriceID("pro:monthly:v2")].Subscribers.Active)
	require.Equal(t, int64(0), byIDLive[billing.PriceID("pro:monthly:v2")].Subscribers.PastDue)
	require.Equal(t, catalogwire.Decimal("46"), *byIDLive[billing.PriceID("pro:monthly:v2")].Subscribers.MRR)
}

func TestCatalogDashboardEditPathsAndEqualNoInvalidation(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "svc_catfix_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
	})

	dbConn, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	dbConn.SetEventStore(&eventstore.Store{})

	mid := billing.MerchantID(uuid.New())
	slug := "catfix-" + mid.UUID().String()[:8]
	pool := dbConn.DataPool()
	_, err = pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, status, environment, catalog_source) VALUES ($1, $2, 'active', 'test', 'dashboard')`, mid.UUID(), slug)
	require.NoError(t, err)

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Catfix"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"card": {
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "test",
					AccountID:   "gw_catfix",
					Secrets:     map[string]string{"security_key": "sec_test_catfix"},
				},
			},
		},
	})
	docCache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(docCache.Close)
	merchSvc, err := merchants.NewService(logger, pool, docCache, &billing.Config{})
	require.NoError(t, err)
	merchSvc.WithRails(rails.DefaultStatic())
	dbConn.SetMerchantConfig(merchSvc)
	docCache.SetSync(merchSvc.SyncConfig)
	_, err = docCache.Reload(ctx, mid)
	require.NoError(t, err)

	clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
	var merchantChanged atomic.Int64
	svc := New(logger, Deps{
		DB:                    dbConn,
		Clock:                 clock,
		Merchants:             merchSvc,
		ProductService:        catalog.NewProductService(dbConn),
		PriceService:          catalog.NewPriceService(dbConn),
		DestructiveAdmissions: destructive.NewAdmissions(dbConn, clock, destructive.ProviderOperations{}),
		EventStore:            &eventstore.Store{},
		RequireEventStore:     func(string) error { return nil },
		MerchantChanged: func(id billing.MerchantID) {
			if id == mid {
				merchantChanged.Add(1)
			}
		},
	})
	svc.publicPricing.now = clock.Now

	mctx := merchant.WithID(ctx, mid)
	mctx = billingauth.BindStaff(mctx, billingauth.Staff{
		Merchant: mid,
		Identity: billingauth.Identity{
			Issuer:      "test-issuer",
			Subject:     "staff-1",
			SubjectKind: billingauth.SubjectUser,
			Invoker:     billingauth.Invoker{Issuer: "test-issuer", ID: "staff-1"},
			Credential:  billingauth.Credential{Kind: billingauth.CredentialSession, ID: "sess-1"},
		},
	})

	seedCache := func() {
		svc.publicPricing.set(mid, slug, &billing.PublicPricingTable{MerchantSlug: slug, MerchantName: "Catfix"})
	}
	cacheHit := func() bool {
		_, ok := svc.publicPricing.get(mid, slug)
		return ok
	}

	// 1. Create a product and verify shipping-only and tax-only dashboard PATCHes succeed
	//    with current ExpectedRevision and are recorded in history.
	prod, err := svc.CreateProduct(mctx, billing.CreateProductParams{
		Key:         "book",
		DisplayName: "Book",
	})
	require.NoError(t, err)

	// Equal edit produces zero invalidation and zero MerchantChanged signal.
	seedCache()
	merchantChanged.Store(0)
	sameProd, err := svc.UpdateProduct(mctx, prod.ID, billing.UpdateProductParams{
		DisplayName:      catalogwire.Value("Book"),
		ExpectedRevision: &prod.Revision,
	})
	require.NoError(t, err)
	require.Equal(t, prod.Revision, sameProd.Revision)
	require.True(t, cacheHit(), "equal edit must not invalidate public pricing cache")
	require.Zero(t, merchantChanged.Load(), "equal edit must not trigger MerchantChanged")

	// Shipping-profile-only PATCH succeeds with current revision and invalidates.
	prod, err = svc.UpdateProduct(mctx, prod.ID, billing.UpdateProductParams{
		ShippingProfile:  catalogwire.Value("books"),
		ExpectedRevision: &prod.Revision,
	})
	require.NoError(t, err)
	require.NotNil(t, prod.ShippingProfile)
	require.Equal(t, "books", *prod.ShippingProfile)
	require.False(t, cacheHit(), "substantive edit must invalidate public pricing cache")
	require.Equal(t, int64(1), merchantChanged.Load())

	// Shipping-spec-only PATCH (set, then explicit null clear).
	spec := catalogwire.ShippingSpec{WeightGrams: new(450), RequiresSignature: true}
	prod, err = svc.UpdateProduct(mctx, prod.ID, billing.UpdateProductParams{
		ShippingSpec:     catalogwire.Value(spec),
		ExpectedRevision: &prod.Revision,
	})
	require.NoError(t, err)
	require.Equal(t, &spec, prod.ShippingSpec)

	prod, err = svc.UpdateProduct(mctx, prod.ID, billing.UpdateProductParams{
		ShippingSpec:     catalogwire.Null[catalogwire.ShippingSpec](),
		ExpectedRevision: &prod.Revision,
	})
	require.NoError(t, err)
	require.Nil(t, prod.ShippingSpec)

	// Tax-code-only PATCH succeeds, advances revision, and appears in merchant_config_changes history.
	prod, err = svc.UpdateProduct(mctx, prod.ID, billing.UpdateProductParams{
		TaxCode:          catalogwire.Value("physical_books"),
		ExpectedRevision: &prod.Revision,
	})
	require.NoError(t, err)
	require.NotNil(t, prod.TaxCode)
	require.Equal(t, "physical_books", *prod.TaxCode)

	var historyChanges string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT changes::text FROM billing.merchant_config_changes WHERE merchant_id = $1 AND object_type = 'product' AND object_id = 'book' ORDER BY id DESC LIMIT 1`,
		mid.UUID(),
	).Scan(&historyChanges))
	require.Contains(t, historyChanges, `"tax_code"`)
	require.Contains(t, historyChanges, `"physical_books"`)

	// Explicit null clears tax_code and records the change in history.
	prod, err = svc.UpdateProduct(mctx, prod.ID, billing.UpdateProductParams{
		TaxCode:          catalogwire.Null[string](),
		ExpectedRevision: &prod.Revision,
	})
	require.NoError(t, err)
	require.Nil(t, prod.TaxCode)

	// Equal tax_code edit produces no invalidation.
	seedCache()
	merchantChanged.Store(0)
	_, err = svc.UpdateProduct(mctx, prod.ID, billing.UpdateProductParams{
		TaxCode:          catalogwire.Null[string](),
		ExpectedRevision: &prod.Revision,
	})
	require.NoError(t, err)
	require.True(t, cacheHit(), "equal tax_code clear must not invalidate public pricing cache")
	require.Zero(t, merchantChanged.Load())

	// 2. End-date-only PATCH on a metered price succeeds (set and clear) with current ExpectedRevision.
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.catalog_meters (merchant_id, key, event_type, value_property, aggregation, unit, dimensions) VALUES ($1, 'tokens', 'chat', 'value', 'sum', 'token', '{}')`,
		mid.UUID(),
	)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.catalog_meters (merchant_id, key, event_type, value_property, aggregation, unit, dimensions) VALUES ($1, 'peak_tokens', 'chat', 'value', 'max', 'token', '{}')`,
		mid.UUID(),
	)
	require.NoError(t, err)

	from := clock.Now().Add(time.Hour)
	meteredPrice, err := svc.CreatePrice(mctx, billing.CreatePriceParams{
		ProductID:     prod.ID,
		Key:           "usage",
		Kind:          catalogwire.PriceMetered,
		Currency:      "USD",
		EffectiveFrom: &from,
		Metered: &catalogwire.MeteredPrice{
			Meter: "tokens",
			MeteredTerms: catalogwire.MeteredTerms{
				Pricing: catalogwire.RatePrice{
					Model:   catalogwire.ModelPerUnit,
					PerUnit: &catalogwire.PerUnitPrice{UnitAmount: "0.01"},
				},
			},
		},
	})
	require.NoError(t, err)

	until := from.Add(24 * time.Hour)
	meteredPrice, err = svc.UpdatePrice(mctx, meteredPrice.ID, billing.UpdatePriceParams{
		EffectiveUntil:   catalogwire.Value(until),
		ExpectedRevision: &meteredPrice.Revision,
	})
	require.NoError(t, err)
	require.NotNil(t, meteredPrice.EffectiveUntil)
	require.True(t, meteredPrice.EffectiveUntil.Equal(until))

	// Equal end-date PATCH produces no invalidation.
	seedCache()
	merchantChanged.Store(0)
	_, err = svc.UpdatePrice(mctx, meteredPrice.ID, billing.UpdatePriceParams{
		EffectiveUntil:   catalogwire.Value(until),
		ExpectedRevision: &meteredPrice.Revision,
	})
	require.NoError(t, err)
	require.True(t, cacheHit(), "equal effective_until PATCH must not invalidate cache")
	require.Zero(t, merchantChanged.Load())

	// Clearing effective_until to explicit null also succeeds.
	meteredPrice, err = svc.UpdatePrice(mctx, meteredPrice.ID, billing.UpdatePriceParams{
		EffectiveUntil:   catalogwire.Null[time.Time](),
		ExpectedRevision: &meteredPrice.Revision,
	})
	require.NoError(t, err)
	require.Nil(t, meteredPrice.EffectiveUntil)

	// 3. writeAllowance keyed meter lookup: valid sum meter succeeds, undeclared and max meters fail,
	//    and equal SetAllowance skips invalidation.
	allow, err := svc.SetAllowance(mctx, "token_cap", billing.SetAllowanceParams{
		Meter:       "tokens",
		Amount:      "1000",
		UsagePeriod: &catalogwire.UsagePeriod{Interval: "1 month"},
	})
	require.NoError(t, err)

	seedCache()
	merchantChanged.Store(0)
	_, err = svc.SetAllowance(mctx, "token_cap", billing.SetAllowanceParams{
		Meter:            "tokens",
		Amount:           "1000",
		UsagePeriod:      &catalogwire.UsagePeriod{Interval: "1 month"},
		ExpectedRevision: &allow.Revision,
	})
	require.NoError(t, err)
	require.True(t, cacheHit(), "equal SetAllowance must not invalidate cache")
	require.Zero(t, merchantChanged.Load())

	_, err = svc.SetAllowance(mctx, "bad_missing", billing.SetAllowanceParams{
		Meter:  "does_not_exist",
		Amount: "100",
	})
	var appErr *apperr.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, billing.CodeInvalidParam, appErr.Code)

	_, err = svc.SetAllowance(mctx, "bad_agg", billing.SetAllowanceParams{
		Meter:  "peak_tokens",
		Amount: "100",
	})
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, billing.CodeInvalidParam, appErr.Code)

	// 4. Tombstone revival refused when product is deleted and recreated with consumable ownership,
	//    leaving the price tombstone intact.
	subProd, err := svc.CreateProduct(mctx, billing.CreateProductParams{
		Key:         "access",
		DisplayName: "Access",
		Ownership:   catalogwire.OwnershipUnique,
	})
	require.NoError(t, err)
	months := 1
	recurringParams := billing.CreatePriceParams{
		ProductID:       subProd.ID,
		Key:             "monthly",
		Kind:            catalogwire.PriceFixed,
		Currency:        "USD",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: "10", BillingIntervalMonths: &months},
	}
	_, err = svc.CreatePrice(mctx, recurringParams)
	require.NoError(t, err)
	require.NoError(t, svc.DeleteProduct(mctx, subProd.ID, billing.DeleteProductParams{}))

	recreated, err := svc.CreateProduct(mctx, billing.CreateProductParams{
		Key:         "access",
		DisplayName: "Access",
		Ownership:   catalogwire.OwnershipConsumable,
	})
	require.NoError(t, err)
	require.Equal(t, subProd.ID, recreated.ID)

	_, err = svc.CreatePrice(mctx, recurringParams)
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, billing.CodeInvalidParam, appErr.Code)

	var deletedAt *time.Time
	var archived bool
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT archived, deleted_at FROM billing.prices WHERE merchant_id = $1 AND product_id = $2 AND key = 'monthly'`,
		mid.UUID(), recreated.ID.UUID(),
	).Scan(&archived, &deletedAt))
	require.True(t, archived)
	require.NotNil(t, deletedAt, "tombstone must remain soft-deleted after refused revival")
}
