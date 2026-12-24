package checkout_test

import (
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/invoices/fulfil"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

type stubMerchantConfig struct {
	settings billing.MerchantSettings
}

func (s *stubMerchantConfig) MerchantSettings(context.Context, billing.MerchantID) (string, billing.MerchantSettings, error) {
	return "Test Shop", s.settings, nil
}
func (s *stubMerchantConfig) MerchantMessages(context.Context, billing.MerchantID) (billing.MessageSettings, error) {
	return billing.MessageSettings{}, nil
}
func (s *stubMerchantConfig) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.PricingUnit, error) {
	return nil, nil
}
func (s *stubMerchantConfig) MerchantNotifications(context.Context, billing.MerchantID) (*billing.NotificationsConfig, error) {
	return nil, nil
}
func (s *stubMerchantConfig) MerchantEventNotices(context.Context, billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return nil, nil
}
func (s *stubMerchantConfig) LoadMerchantConfig(context.Context, billing.MerchantID) error {
	return nil
}

type stubShippingCalculator struct {
	calls atomic.Int32
	fn    func(context.Context, billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error)
}

func (s *stubShippingCalculator) Quote(ctx context.Context, req billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
	s.calls.Add(1)
	return s.fn(ctx, req)
}

type stubTaxCalculator struct {
	calls atomic.Int32
	fn    func(context.Context, billing.TaxCalculationRequest) (billing.TaxCalculationResult, error)
}

func (s *stubTaxCalculator) Calculate(ctx context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
	s.calls.Add(1)
	return s.fn(ctx, req)
}

func (s *stubTaxCalculator) Commit(context.Context, billing.TaxCommitRequest) (billing.TaxCommitResult, error) {
	return billing.TaxCommitResult{TransactionID: "tx_stub"}, nil
}

func (s *stubTaxCalculator) Reverse(context.Context, billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	return billing.TaxReversalResult{ReversalID: "rev_stub"}, nil
}

type checkoutShippingEnv struct {
	pool    *pgxpool.Pool
	db      *db.DB
	clock   *clockwork.FakeClock
	mid     billing.MerchantID
	mctx    context.Context
	svc     *checkout.Service
	invSvc  *invoices.Service
	shipCal *stubShippingCalculator
	taxCal  *stubTaxCalculator
	cfg     *stubMerchantConfig
}

func newCheckoutShippingEnv(t *testing.T) *checkoutShippingEnv {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "checkout_ship_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	shipCal := &stubShippingCalculator{}
	taxCal := &stubTaxCalculator{}
	cfgStub := &stubMerchantConfig{}
	database.SetShippingCalculator(shipCal)
	database.SetTaxCalculator(taxCal)
	database.SetMerchantConfig(cfgStub)

	clk := clockwork.NewFakeClockAt(time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC))
	mid := billing.MerchantID(uuid.New())
	mctx := merchant.WithID(ctx, mid)

	// Seed merchant row.
	_, err = rawPool.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		pgx.Identifier{schema}.Sanitize(),
	), mid.UUID(), "ship-"+mid.UUID().String()[:8])
	require.NoError(t, err)

	invSvc := invoices.New(database, nil, clk)
	invSvc.RegisterFulfilment(fulfil.KindAccess, entitlements.AccessFulfilmentHandler())
	invSvc.RegisterRenewalFulfilment(entitlements.RenewalFulfilmentHandler())
	chkSvc, _ := checkout.New(checkout.Deps{
		DB:       database,
		Clock:    clk,
		Invoices: invSvc,
	})

	return &checkoutShippingEnv{
		pool:    rawPool,
		db:      database,
		clock:   clk,
		mid:     mid,
		mctx:    mctx,
		svc:     chkSvc,
		invSvc:  invSvc,
		shipCal: shipCal,
		taxCal:  taxCal,
		cfg:     cfgStub,
	}
}

func (e *checkoutShippingEnv) setMerchantSettings(t *testing.T, ship billing.ShippingSettings, tx billing.TaxSettings) {
	t.Helper()
	shipCopy := ship
	txCopy := tx
	e.cfg.settings = billing.MerchantSettings{
		Shipping: &shipCopy,
		Tax:      &txCopy,
	}
	got, ok, err := merchantconfig.NewStore(e.db).Get(e.mctx)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, ship.Mode, got.Shipping.Mode)
}

func (e *checkoutShippingEnv) seedProductAndPrice(t *testing.T, key, name string, shippingProfile *string, amount int64) (uuid.UUID, billing.PriceID) {
	t.Helper()
	prodID := uuid.New()
	priceID := uuid.New()
	priceKey := "default"
	pricePub, err := billing.ParsePriceID(key + ":" + priceKey + ":v1")
	require.NoError(t, err)
	own := string(catalog.OwnershipConsumable)
	err = e.db.MerchantTx(e.mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := e.db.NewWithPgxTx(tx).Gen(ctx)
		if _, err := q.CreateProduct(ctx, gen.CreateProductParams{
			MerchantID:           e.mid.UUID(),
			ID:                   prodID,
			Key:                  key,
			DisplayName:          name,
			Description:          &name,
			Ownership:            &own,
			ShippingProfile:      shippingProfile,
			RequiredEntitlements: []string{},
			Entitlements:         []string{},
			CreatedAt:            e.clock.Now(),
			UpdatedAt:            e.clock.Now(),
		}); err != nil {
			return err
		}
		cur := "USD"
		_, err := q.CreatePrice(ctx, gen.CreatePriceParams{
			MerchantID: e.mid.UUID(),
			ID:         priceID,
			ProductID:  prodID,
			Key:        priceKey,
			PublicID:   pricePub.String(),
			Kind:       "fixed",
			Revision:   1,
			Currency:   &cur,
			Amount:     &amount,
			SellVia:    []string{string(catalog.SellViaCard)},
			CreatedAt:  e.clock.Now(),
			UpdatedAt:  e.clock.Now(),
		})
		return err
	})
	require.NoError(t, err)
	return prodID, pricePub
}

func (e *checkoutShippingEnv) seedCustomerWithDefaultAddress(t *testing.T, addr billing.PostalAddress, recipient string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	custID := uuid.New()
	addrID := uuid.New()
	addrRaw, err := json.Marshal(addr)
	require.NoError(t, err)
	err = e.db.MerchantTx(e.mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := e.db.NewWithPgxTx(tx).Gen(ctx)
		if err := db.EnsureCustomerRowQ(ctx, q, e.mid.UUID(), custID); err != nil {
			return err
		}
		if _, err := q.CreateCustomerAddress(ctx, gen.CreateCustomerAddressParams{
			MerchantID:    e.mid.UUID(),
			ID:            addrID,
			CustomerID:    custID,
			RecipientName: recipient,
			Address:       addrRaw,
			Now:           e.clock.Now(),
		}); err != nil {
			return err
		}
		return q.SetCustomerDefaultAddress(ctx, gen.SetCustomerDefaultAddressParams{
			MerchantID: e.mid.UUID(),
			CustomerID: custID,
			AddressID:  &addrID,
		})
	})
	require.NoError(t, err)
	return custID, addrID
}

func TestCheckoutShippingEndToEndPipeline(t *testing.T) {
	env := newCheckoutShippingEnv(t)

	stdProfile := "standard"
	_, digitalPrice := env.seedProductAndPrice(t, "ebook", "Digital Ebook", nil, 10_000_000)             // $10.00
	_, physicalPrice := env.seedProductAndPrice(t, "hoodie", "Physical Hoodie", &stdProfile, 25_000_000) // $25.00

	// 1. Digital-only zero-overhead short-circuit + shipping_not_configured error when shipping.mode = "none".
	t.Run("digital_zero_overhead_and_shipping_not_configured", func(t *testing.T) {
		env.setMerchantSettings(t, billing.ShippingSettings{Mode: billing.ShippingModeNone}, billing.TaxSettings{Mode: billing.TaxModeNone})
		custID := uuid.New()

		// Digital checkout succeeds with zero shipping calls and zero wire shipping fields.
		sess, _, err := env.svc.Create(env.mctx, checkout.CreateInput{
			CustomerID: custID,
			Origin:     billing.CheckoutSessionOriginMerchant,
			Lines:      []billing.LineParams{{PriceID: digitalPrice}},
			Key:        "merchant:dig-1",
			Digest:     []byte("dig-1"),
		})
		require.NoError(t, err)
		require.Zero(t, env.shipCal.calls.Load())
		require.False(t, sess.CollectShipping)
		require.Zero(t, sess.ShippingAmount)
		require.Equal(t, string(billing.ShippingProviderNone), sess.ShippingProvider)

		// Physical product while shipping.mode == "none" fails loudly with 400 shipping_not_configured.
		_, _, err = env.svc.Create(env.mctx, checkout.CreateInput{
			CustomerID: custID,
			Origin:     billing.CheckoutSessionOriginMerchant,
			Lines:      []billing.LineParams{{PriceID: physicalPrice}},
			Key:        "merchant:phys-none",
			Digest:     []byte("phys-none"),
		})
		var ae *apperr.Error
		require.ErrorAs(t, err, &ae)
		require.Equal(t, billing.CodeShippingNotConfigured, ae.Code)
	})

	// 2. Pre-login checkout create -> DB CHECK constraints -> customer bind + auto-quote from default_address_id
	//    -> PATCH option switch (0 carrier calls inside TTL) -> PATCH address switch (preserves speed code, then falls back)
	//    -> quote expiry (silent refresh vs 409 total_changed).
	t.Run("prelogin_autoquote_cache_address_switch_and_expiry_drift", func(t *testing.T) {
		env.setMerchantSettings(t,
			billing.ShippingSettings{
				Mode:             billing.ShippingModeExternal,
				FallbackOnError:  billing.ShippingFallbackFailClosed,
				DefaultSelection: billing.ShippingDefaultCheapest,
				Taxable:          true,
				TaxCode:          "txcd_shipping",
				QuoteTTLSeconds:  900,
			},
			billing.TaxSettings{Mode: billing.TaxModeExternal},
		)

		// Owner decision (2026-12-06): built-in manual tax rates were retired;
		// preserve the exact 10% CA / 8% NY sales-tax + shipping-taxability invariant
		// via the external TaxCalculator stub.
		env.taxCal.fn = func(_ context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
			ratePPM := 0
			display := "Tax"
			jurisdiction := "US"
			if req.Address != nil && req.Address.Country == "US" {
				switch req.Address.State {
				case "CA":
					ratePPM = 100_000
					display = "CA Tax"
					jurisdiction = "US-CA"
				case "NY":
					ratePPM = 80_000
					display = "NY Tax"
					jurisdiction = "US-NY"
				}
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
				taxMinor := (int64(amt)*int64(ratePPM) + 500_000) / 1_000_000
				totalTaxMinor += taxMinor
				pos := ln.Position
				lines = append(lines, billing.TaxCalculatedLine{
					LinePosition:     &pos,
					DisplayName:      display,
					Jurisdiction:     jurisdiction,
					TaxType:          billing.TaxTypeSalesTax,
					RatePPM:          ratePPM,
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
				shipTax := (int64(shipAmt)*int64(ratePPM) + 500_000) / 1_000_000
				totalTaxMinor += shipTax
				lines = append(lines, billing.TaxCalculatedLine{
					DisplayName:      display,
					Jurisdiction:     jurisdiction,
					TaxType:          billing.TaxTypeSalesTax,
					RatePPM:          ratePPM,
					TaxableAmount:    req.ShippingAmount,
					TaxAmount:        catalog.Decimal(fmt.Sprintf("%d.%02d", shipTax/100, shipTax%100)),
					TaxabilityReason: billing.TaxabilityStandard,
				})
			}
			return billing.TaxCalculationResult{
				CalculationID:      "calc_ship_test",
				TaxAmount:          catalog.Decimal(fmt.Sprintf("%d.%02d", totalTaxMinor/100, totalTaxMinor%100)),
				TaxInclusiveAmount: "0.00",
				Lines:              lines,
			}, nil
		}

		quoteSeq := 0
		priceMultiplier := int64(1)
		includeExpress := true
		env.shipCal.calls.Store(0)
		env.shipCal.fn = func(_ context.Context, req billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
			quoteSeq++
			exp := env.clock.Now().Add(15 * time.Minute)
			opts := []billing.ShippingQuotedOption{
				{
					OptionID:    fmt.Sprintf("opt_std_%d", quoteSeq),
					Code:        "standard",
					DisplayName: "Standard",
					Amount:      catalog.Decimal(fmt.Sprintf("%d.00", 5*priceMultiplier)),
				},
			}
			if includeExpress {
				opts = append(opts, billing.ShippingQuotedOption{
					OptionID:    fmt.Sprintf("opt_exp_%d", quoteSeq),
					Code:        "express",
					DisplayName: "Express",
					Amount:      catalog.Decimal(fmt.Sprintf("%d.00", 15*priceMultiplier)),
				})
			}
			return billing.ShippingQuoteResult{
				QuoteID:   fmt.Sprintf("q_%d", quoteSeq),
				ExpiresAt: &exp,
				Options:   opts,
			}, nil
		}

		// Create pre-login merchant checkout session (customer_id = nil, no address yet).
		sess, _, err := env.svc.Create(env.mctx, checkout.CreateInput{
			CustomerID:      uuid.Nil,
			Origin:          billing.CheckoutSessionOriginMerchant,
			Lines:           []billing.LineParams{{PriceID: physicalPrice}},
			CollectShipping: true,
			Key:             "merchant:prelogin-1",
			Digest:          []byte("prelogin-1"),
		})
		require.NoError(t, err)
		require.Nil(t, sess.CustomerID)
		require.True(t, sess.CollectShipping)
		require.Equal(t, int32(0), env.shipCal.calls.Load(), "no address yet so zero carrier calls on pre-login create")

		// Customer-origin checkout without customer_id MUST be rejected.
		_, _, err = env.svc.Create(env.mctx, checkout.CreateInput{
			CustomerID: uuid.Nil,
			Origin:     billing.CheckoutSessionOriginCustomer,
			Lines:      []billing.LineParams{{PriceID: physicalPrice}},
		})
		require.Error(t, err)

		// Customer with a saved default address (CA) is bound onto the pre-login session -> auto-quotes shipping + CA tax!
		custID, _ := env.seedCustomerWithDefaultAddress(t, billing.PostalAddress{
			Line1: "123 Market St", City: "San Francisco", State: "CA", PostalCode: "94105", Country: "US",
		}, "Jane Doe")

		bound, err := env.svc.UpdateSession(env.mctx, checkout.UpdateSessionInput{
			ID:             billing.CheckoutSessionID(sess.ID),
			AllowUnbound:   true,
			BindCustomerID: custID,
		})
		require.NoError(t, err)
		require.NotNil(t, bound.CustomerID)
		require.Equal(t, custID, *bound.CustomerID)
		require.Equal(t, int32(1), env.shipCal.calls.Load(), "auto-quoted shipping from default_address_id")
		// Subtotal $25 + Shipping $5 (cheapest default) = $30; 10% CA tax on both ($2.50 + $0.50 = $3.00); Total = $33.00.
		require.Equal(t, int64(5_000_000), bound.ShippingAmount)
		require.Equal(t, int64(3_000_000), *bound.TaxAmount)
		require.Equal(t, int64(33_000_000), *bound.Total)
		require.Len(t, bound.TaxLines, 2)
		require.Nil(t, bound.TaxLines[1].LinePosition, "shipping tax line is order-level (line_position = NULL)")

		// PATCH switching shipping option from Standard -> Express while now < shipping_quote_expires_at: ZERO carrier calls!
		callsBeforeSwitch := env.shipCal.calls.Load()
		cachedOpts := shipping.ParseStoredOptions(bound.ShippingOptions)
		require.Len(t, cachedOpts, 2)
		expOptID := cachedOpts[1].OptionID

		switched, err := env.svc.UpdateSession(env.mctx, checkout.UpdateSessionInput{
			ID:               billing.CheckoutSessionID(bound.ID),
			CustomerScope:    custID,
			ShippingOptionID: expOptID,
		})
		require.NoError(t, err)
		require.Equal(t, callsBeforeSwitch, env.shipCal.calls.Load(), "switching option inside TTL MUST make ZERO external carrier calls")
		// Subtotal $25 + Express $15 = $40; 10% CA tax = $4.00; Total = $44.00.
		require.Equal(t, int64(15_000_000), switched.ShippingAmount)
		require.Equal(t, int64(4_000_000), *switched.TaxAmount)
		require.Equal(t, int64(44_000_000), *switched.Total)

		// PATCH switching shipping_address to NY: re-quotes and PRESERVES speed code "express"!
		nyAddr := &billing.ShippingAddress{
			RecipientName: "Jane Doe", Line1: "350 5th Ave", City: "New York", State: "NY", PostalCode: "10118", Country: "US",
		}
		nySwitched, err := env.svc.UpdateSession(env.mctx, checkout.UpdateSessionInput{
			ID:              billing.CheckoutSessionID(switched.ID),
			CustomerScope:   custID,
			ShippingAddress: nyAddr,
		})
		require.NoError(t, err)
		require.Equal(t, callsBeforeSwitch+1, env.shipCal.calls.Load())
		nySnap := shipping.ParseStoredSnapshot(nySwitched.ShippingOption)
		require.NotNil(t, nySnap)
		require.Equal(t, "express", nySnap.Code, "address switch must preserve previously selected speed code")
		// Subtotal $25 + Express $15 = $40; 8% NY tax = $3.20; Total = $43.20.
		require.Equal(t, int64(3_200_000), *nySwitched.TaxAmount)
		require.Equal(t, int64(43_200_000), *nySwitched.Total)

		// PATCH switching shipping_address where "express" is unavailable -> falls back to merchant default ("cheapest" = "standard")!
		includeExpress = false
		waAddr := &billing.ShippingAddress{
			RecipientName: "Jane Doe", Line1: "400 Broad St", City: "Seattle", State: "WA", PostalCode: "98109", Country: "US",
		}
		waSwitched, err := env.svc.UpdateSession(env.mctx, checkout.UpdateSessionInput{
			ID:              billing.CheckoutSessionID(nySwitched.ID),
			CustomerScope:   custID,
			ShippingAddress: waAddr,
		})
		require.NoError(t, err)
		waSnap := shipping.ParseStoredSnapshot(waSwitched.ShippingOption)
		require.NotNil(t, waSnap)
		require.Equal(t, "standard", waSnap.Code, "must fall back to merchant default when previous code unavailable")
		require.Equal(t, int64(5_000_000), waSwitched.ShippingAmount)
		require.Equal(t, int64(30_000_000), *waSwitched.Total)

		// Quote expiry with UNCHANGED total -> silent refresh (changed == false)!
		env.clock.Advance(20 * time.Minute)
		refreshedSame, changed, err := env.svc.RefreshExpiredShippingQuote(env.mctx, waSwitched)
		require.NoError(t, err)
		require.False(t, changed, "unchanged total after quote expiry must refresh silently")
		require.Equal(t, int64(30_000_000), *refreshedSame.Total)
		require.True(t, refreshedSame.ShippingQuoteExpiresAt.After(env.clock.Now()))

		// Quote expiry with CHANGED total -> persists refreshed options/totals, increments revision, returns changed == true!
		prevRev := refreshedSame.Revision
		priceMultiplier = 2 // Standard jumps from $5 to $10
		env.clock.Advance(20 * time.Minute)
		refreshedDiff, changed, err := env.svc.RefreshExpiredShippingQuote(env.mctx, refreshedSame)
		require.NoError(t, err)
		require.True(t, changed, "changed total after quote expiry must flag 409 total_changed")
		require.Greater(t, refreshedDiff.Revision, prevRev)
		require.Equal(t, int64(10_000_000), refreshedDiff.ShippingAmount)
		require.Equal(t, int64(35_000_000), *refreshedDiff.Total)

		// Materialize invoice via CreateCheckoutInvoice -> verify immutable snapshot + guard_finalized_invoice_facts + GDPR erasure!
		invID := uuid.New()
		err = env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := env.db.NewWithPgxTx(tx).Gen(ctx)
			num, err := q.NextInvoiceNumber(ctx, env.mid.UUID())
			if err != nil {
				return err
			}
			n, err := q.CreateCheckoutInvoice(ctx, gen.CreateCheckoutInvoiceParams{
				MerchantID:        env.mid.UUID(),
				CheckoutSessionID: refreshedDiff.ID,
				InvoiceID:         invID,
				Number:            num,
				Now:               env.clock.Now(),
			})
			require.NoError(t, err)
			require.Equal(t, int64(1), n)
			return nil
		})
		require.NoError(t, err)

		// Read invoice and verify shipping snapshot was copied cleanly.
		inv, err := env.db.Gen(env.mctx).GetInvoice(env.mctx, gen.GetInvoiceParams{MerchantID: env.mid.UUID(), ID: invID})
		require.NoError(t, err)
		require.Equal(t, int64(10_000_000), inv.ShippingAmount)
		require.Equal(t, string(billing.ShippingProviderExternal), inv.ShippingProvider)
		require.NotNil(t, shipping.ParseStoredAddress(inv.ShippingAddress))
		require.NotNil(t, shipping.ParseStoredSnapshot(inv.ShippingOption))

		// guard_finalized_invoice_facts() MUST forbid mutating shipping_amount on a finalized invoice.
		err = env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, execErr := tx.Exec(ctx, `UPDATE billing.invoices SET shipping_amount = 0, total = subtotal - discount_amount + tax_amount WHERE merchant_id = $1 AND id = $2`, env.mid.UUID(), invID)
			return execErr
		})
		require.Error(t, err, "guard_finalized_invoice_facts must forbid mutating shipping_amount on finalized invoice")

		// GDPR erasure MUST scrub shipping_address and billing_address on both checkout_sessions and invoices
		// while preserving shipping_amount, shipping_provider, and shipping_option metadata!
		err = env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := env.db.NewWithPgxTx(tx).Gen(ctx)
			if err := q.EraseCustomerCheckoutAttribution(ctx, gen.EraseCustomerCheckoutAttributionParams{MerchantID: env.mid.UUID(), CustomerID: custID}); err != nil {
				return err
			}
			return q.EraseCustomerInvoiceBillingContacts(ctx, gen.EraseCustomerInvoiceBillingContactsParams{MerchantID: env.mid.UUID(), CustomerID: custID})
		})
		require.NoError(t, err)

		erasedSess, err := env.db.Gen(env.mctx).GetCheckoutSession(env.mctx, gen.GetCheckoutSessionParams{MerchantID: env.mid.UUID(), ID: refreshedDiff.ID})
		require.NoError(t, err)
		require.Nil(t, erasedSess.ShippingAddress)
		require.Nil(t, erasedSess.BillingAddress)
		require.Equal(t, int64(10_000_000), erasedSess.ShippingAmount)
		require.NotNil(t, shipping.ParseStoredSnapshot(erasedSess.ShippingOption))

		erasedInv, err := env.db.Gen(env.mctx).GetInvoice(env.mctx, gen.GetInvoiceParams{MerchantID: env.mid.UUID(), ID: invID})
		require.NoError(t, err)
		require.Nil(t, erasedInv.ShippingAddress)
		require.Nil(t, erasedInv.BillingAddress)
		require.Equal(t, int64(10_000_000), erasedInv.ShippingAmount)
		require.Equal(t, string(billing.ShippingProviderExternal), erasedInv.ShippingProvider)
		require.NotNil(t, shipping.ParseStoredSnapshot(erasedInv.ShippingOption))
	})
}
