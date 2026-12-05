package service

import (
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/stretchr/testify/require"
)

func TestValidateCreditPriceRecurringGrants(t *testing.T) {
	hours720 := 720
	months1 := 1
	days90 := 90

	usdFixed := wireCreditSale(&catalogwire.CreditGrantSpec{
		Currency:         "USD",
		Amount:           new(catalogwire.Decimal("25")),
		ExpiresAfterDays: &days90,
	})
	usdTopUp := wireCreditSale(&catalogwire.CreditGrantSpec{
		Currency:    "USD",
		FromPayment: true,
	})
	resetsFixed := wireCreditSale(&catalogwire.CreditGrantSpec{
		Currency:         "RESETS",
		Amount:           new(catalogwire.Decimal("5")),
		ExpiresAfterDays: &days90,
	})
	creditsTopUp := wireCreditSale(&catalogwire.CreditGrantSpec{
		Currency:    "CREDITS",
		FromPayment: true,
		UnitPrice:   &catalogwire.UnitPrice{Amount: "1", Currency: "USD"},
	})

	t.Run("real currency fixed credit_grant on recurring 30-day and calendar-month prices", func(t *testing.T) {
		require.NoError(t, validateCreditPrice(usdFixed, billing.CreatePriceParams{
			Currency: "USD",
			Kind:     "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:           "20",
				BillingIntervalHours: &hours720,
			},
		}))
		require.NoError(t, validateCreditPrice(usdFixed, billing.CreatePriceParams{
			Currency: "USD",
			Kind:     "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:            "20",
				BillingIntervalMonths: &months1,
			},
		}))
	})

	t.Run("discrete merchant unit fixed credit_grant on recurring prices", func(t *testing.T) {
		require.NoError(t, validateCreditPrice(resetsFixed, billing.CreatePriceParams{
			Currency: "USD",
			Kind:     "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:            "20",
				BillingIntervalMonths: &months1,
			},
		}))
		require.NoError(t, validateCreditPrice(resetsFixed, billing.CreatePriceParams{
			Currency: "EUR",
			Kind:     "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:           "18",
				BillingIntervalHours: &hours720,
			},
		}))
	})

	t.Run("real currency credit_grant still requires matching price currency", func(t *testing.T) {
		err := validateCreditPrice(usdFixed, billing.CreatePriceParams{
			Currency: "EUR",
			Kind:     "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:            "20",
				BillingIntervalMonths: &months1,
			},
		})
		require.ErrorContains(t, err, "a USD credit product is priced in USD")
	})

	t.Run("from_payment refused on recurring prices for both currency and unit", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			credit *creditSale
			terms  *billing.FixedPriceTerms
		}{
			{
				name:   "usd hours",
				credit: usdTopUp,
				terms:  &billing.FixedPriceTerms{UnitAmount: "20", BillingIntervalHours: &hours720},
			},
			{
				name:   "usd months with customer_amount",
				credit: usdTopUp,
				terms: &billing.FixedPriceTerms{
					CustomerAmount:        &catalogwire.CustomerAmount{MinAmount: "5", MaxAmount: "500"},
					BillingIntervalMonths: &months1,
				},
			},
			{
				name:   "unit months",
				credit: creditsTopUp,
				terms:  &billing.FixedPriceTerms{UnitAmount: "20", BillingIntervalMonths: &months1},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := validateCreditPrice(tc.credit, billing.CreatePriceParams{
					Currency:        "USD",
					Kind:            "fixed",
					FixedPriceTerms: tc.terms,
				})
				require.ErrorContains(t, err, "credit_grant.from_payment only applies to one-off deposit prices")
			})
		}
	})

	t.Run("customer_amount refused on recurring fixed credit price", func(t *testing.T) {
		err := validateCreditPrice(usdFixed, billing.CreatePriceParams{
			Currency: "USD",
			Kind:     "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				CustomerAmount:        &catalogwire.CustomerAmount{MinAmount: "5", MaxAmount: "500"},
				BillingIntervalMonths: &months1,
			},
		})
		require.ErrorContains(t, err, "customer_amount requires credit_grant.from_payment")
	})

	t.Run("per-seat recurring price refused on credit product", func(t *testing.T) {
		err := validateCreditPrice(usdFixed, billing.CreatePriceParams{
			Currency: "USD",
			Kind:     "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:            "20",
				BillingIntervalMonths: &months1,
				Quantity:              &catalogwire.Quantity{Min: 1, Max: 10},
			},
		})
		require.ErrorContains(t, err, "credit products do not support per-seat prices")
	})

	t.Run("scale 0 discrete merchant unit stores exact integer count", func(t *testing.T) {
		unit, err := currency.Unit("RESETS", "Resets", "", 0)
		require.NoError(t, err)
		reg, err := currency.NewRegistry([]currency.Units{unit})
		require.NoError(t, err)
		norm, err := normalizeCreditGrant(&catalogwire.CreditGrantSpec{
			Currency:         "RESETS",
			Amount:           new(catalogwire.Decimal("5")),
			ExpiresAfterDays: &days90,
		})
		require.NoError(t, err)
		stored, err := models.StoredCreditGrant(reg, norm)
		require.NoError(t, err)
		require.NotNil(t, stored.Amount)
		require.Equal(t, int64(5), *stored.Amount)
		require.Equal(t, 90, *stored.ExpiresAfterDays)

		frac, err := normalizeCreditGrant(&catalogwire.CreditGrantSpec{
			Currency:         "RESETS",
			Amount:           new(catalogwire.Decimal("5.5")),
			ExpiresAfterDays: &days90,
		})
		require.NoError(t, err)
		_, err = models.StoredCreditGrant(reg, frac)
		require.Error(t, err)
	})

	t.Run("provider-owned recurring credit prices refused across validation, prepare, and write", func(t *testing.T) {
		err := validateCreditPriceTerms(usdFixed, billing.CreatePriceParams{
			Currency: "USD",
			Kind:     "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:           "20",
				BillingIntervalHours: &hours720,
			},
		}, true)
		require.ErrorContains(t, err, "recurring credit_grant products require an engine-owned price")

		// Calendar-month provider price via providerCreditRequest must not mutate input FixedPriceTerms.
		base := billing.CreatePriceParams{
			Currency:        "USD",
			Kind:            "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: "20"},
		}
		withMonths := providerCreditRequest(base, &months1)
		require.Nil(t, base.BillingIntervalMonths, "providerCreditRequest must not mutate caller FixedPriceTerms")
		err = validateCreditPriceTerms(resetsFixed, withMonths, true)
		require.ErrorContains(t, err, "recurring credit_grant products require an engine-owned price")

		// One-off provider-owned fixed credit price obeys credit currency rules.
		require.NoError(t, validateCreditPriceTerms(usdFixed, billing.CreatePriceParams{
			Currency:        "USD",
			Kind:            "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: "20"},
		}, true))
		err = validateCreditPriceTerms(usdFixed, billing.CreatePriceParams{
			Currency:        "EUR",
			Kind:            "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: "20"},
		}, true)
		require.ErrorContains(t, err, "a USD credit product is priced in USD")

		// prepareProviderPrice and writeProviderPrice refuse recurring provider prices on credit products.
		svc := &Service{}
		ccbillAccount := merchants.PSPScope{ID: uuid.New(), Key: "ccbill", Rail: string(models.RailCCBill), Declared: true}
		creditProduct := &models.Product{
			ID:  uuid.New(),
			Key: "pro-usd",
			CreditGrant: &models.CreditGrant{
				Currency:         "USD",
				Amount:           new(int64(25_000_000)),
				ExpiresAfterDays: &days90,
			},
		}
		_, err = svc.prepareProviderPrice(t.Context(), []merchants.PSPScope{ccbillAccount}, creditProduct, "ccbill-monthly", catalogwire.ApplyProviderPrice{
			PSP:                      "ccbill",
			FlexID:                   "flex-1",
			RecurringBillingOptionID: "opt-1",
			Currency:                 "USD",
			UnitAmount:               new(catalogwire.Decimal("20")),
			BillingIntervalHours:     &hours720,
		}, nil)
		require.ErrorContains(t, err, "recurring credit_grant products require an engine-owned price")

		_, _, err = svc.writeProviderPrice(t.Context(), creditProduct, &providerPrice{
			key:     "stripe-monthly",
			account: merchants.PSPScope{ID: uuid.New(), Key: "stripe", Rail: string(models.RailStripe), Declared: true},
			request: base,
			months:  &months1,
		})
		require.ErrorContains(t, err, "recurring credit_grant products require an engine-owned price")
	})

	t.Run("sell_via solana refused on recurring credit prices but allowed on one-off credit packs", func(t *testing.T) {
		err := validateCreditPrice(usdFixed, billing.CreatePriceParams{
			Currency: "USD",
			Kind:     "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:           "20",
				BillingIntervalHours: &hours720,
				SellVia:              []catalogwire.SellVia{catalogwire.SellViaSolana},
			},
		})
		require.ErrorContains(t, err, "recurring credit_grant prices cannot sell via solana")

		err = validateCreditPrice(resetsFixed, billing.CreatePriceParams{
			Currency: "USD",
			Kind:     "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:            "20",
				BillingIntervalMonths: &months1,
				SellVia:               []catalogwire.SellVia{catalogwire.SellViaCard, catalogwire.SellViaSolana},
			},
		})
		require.ErrorContains(t, err, "recurring credit_grant prices cannot sell via solana")

		// sell_via: [card] and unrestricted sell_via are accepted on recurring credit prices.
		require.NoError(t, validateCreditPrice(usdFixed, billing.CreatePriceParams{
			Currency: "USD",
			Kind:     "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:           "20",
				BillingIntervalHours: &hours720,
				SellVia:              []catalogwire.SellVia{catalogwire.SellViaCard},
			},
		}))

		// One-off credit packs can still sell via Solana.
		require.NoError(t, validateCreditPrice(usdFixed, billing.CreatePriceParams{
			Currency: "USD",
			Kind:     "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount: "20",
				SellVia:    []catalogwire.SellVia{catalogwire.SellViaSolana},
			},
		}))

		// sellViaRefusal also refuses Solana for recurring credit prices even with a live Solana PSP.
		accounts := []merchants.PSPScope{
			{ID: uuid.New(), Key: "stripe", Rail: string(models.RailStripe), Declared: true},
			{ID: uuid.New(), Key: "solana", Rail: string(models.RailSolana), Declared: true},
		}
		why := sellViaRefusal(billing.CreatePriceParams{
			Currency: "USD",
			Kind:     "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:           "20",
				BillingIntervalHours: &hours720,
				SellVia:              []catalogwire.SellVia{catalogwire.SellViaSolana},
			},
		}, accounts, true)
		require.Contains(t, why, "cannot sell on Solana")

		require.Empty(t, sellViaRefusal(billing.CreatePriceParams{
			Currency: "USD",
			Kind:     "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:           "20",
				BillingIntervalHours: &hours720,
				SellVia:              []catalogwire.SellVia{catalogwire.SellViaCard},
			},
		}, accounts, true))

		require.Empty(t, sellViaRefusal(billing.CreatePriceParams{
			Currency: "USD",
			Kind:     "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount: "20",
				SellVia:    []catalogwire.SellVia{catalogwire.SellViaSolana},
			},
		}, accounts, true))
	})
}
