package service

import (
	"context"
	"encoding/base64"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func TestValidateCreateAndUpdateShippingRate(t *testing.T) {
	freeAt := catalog.Decimal("50.00")
	hMin, hMax := 1, 2
	tMin, tMax := 3, 5
	state := "ca"
	postal := "94105"
	profile := "apparel"
	desc := "3-5 business days"

	norm, err := shipping.ValidateCreateShippingRate(billing.CreateShippingRateParams{
		Code:                "standard",
		DisplayName:         "US Standard",
		Description:         &desc,
		ShippingProfile:     &profile,
		Currency:            "usd",
		Country:             "us",
		State:               &state,
		PostalCodePrefix:    &postal,
		BaseAmount:          "5.99",
		PerExtraUnitAmount:  "1.50",
		FreeThresholdAmount: &freeAt,
		HandlingDaysMin:     &hMin,
		HandlingDaysMax:     &hMax,
		TransitDaysMin:      &tMin,
		TransitDaysMax:      &tMax,
	})
	require.NoError(t, err)
	require.Equal(t, "USD", norm.Currency)
	require.Equal(t, "US", norm.Country)
	require.Equal(t, "CA", *norm.State)
	require.Equal(t, "94105", *norm.PostalCodePrefix)
	require.Equal(t, int64(5_990_000), norm.BaseAmount)
	require.Equal(t, int64(1_500_000), norm.PerExtraUnitAmount)
	require.Equal(t, int64(50_000_000), *norm.FreeThresholdAmount)
	require.True(t, norm.Active)

	// Safe int32 conversion succeeds for valid day ranges.
	cMin, err := optionalInt32Ptr(norm.HandlingDaysMin)
	require.NoError(t, err)
	require.Equal(t, int32(1), *cMin)
	cNil, err := optionalInt32Ptr(nil)
	require.NoError(t, err)
	require.Nil(t, cNil)

	// Wildcard country "*" refuses state or postal_code_prefix.
	_, err = shipping.ValidateCreateShippingRate(billing.CreateShippingRateParams{
		Code:        "intl",
		DisplayName: "Intl",
		Currency:    "USD",
		Country:     "*",
		State:       &state,
		BaseAmount:  "15.00",
	})
	var appErr *apperr.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, billing.CodeInvalidParam, appErr.Code)

	// Sub-cent fiat amount is refused.
	_, err = shipping.ValidateCreateShippingRate(billing.CreateShippingRateParams{
		Code:        "standard",
		DisplayName: "Bad",
		Currency:    "USD",
		Country:     "US",
		BaseAmount:  "5.999",
	})
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, billing.CodeInvalidParam, appErr.Code)

	// Min > max delivery days is refused.
	badMin, badMax := 5, 2
	_, err = shipping.ValidateCreateShippingRate(billing.CreateShippingRateParams{
		Code:           "standard",
		DisplayName:    "Bad Days",
		Currency:       "USD",
		Country:        "US",
		BaseAmount:     "5.00",
		TransitDaysMin: &badMin,
		TransitDaysMax: &badMax,
	})
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, billing.CodeInvalidParam, appErr.Code)

	// Update requires at least one mutable field; description supports explicit null clear.
	_, err = shipping.ValidateUpdateShippingRate(billing.UpdateShippingRateParams{})
	require.ErrorAs(t, err, &appErr)

	upd, err := shipping.ValidateUpdateShippingRate(billing.UpdateShippingRateParams{
		Description: catalog.Null[string](),
	})
	require.NoError(t, err)
	require.True(t, upd.SetDescription)
	require.Nil(t, upd.Description)
}

func TestShippingRateServiceZeroIDs(t *testing.T) {
	svc := &Service{}
	_, err := svc.GetShippingRate(context.Background(), billing.ShippingRateID{})
	var appErr *apperr.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, http.StatusNotFound, appErr.Status)
	require.Equal(t, billing.CodeResourceNotFound, appErr.Code)

	active := false
	_, err = svc.UpdateShippingRate(context.Background(), billing.ShippingRateID{}, billing.UpdateShippingRateParams{Active: &active})
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, http.StatusNotFound, appErr.Status)
}

func TestMerchantShippingSettingsNormalizeAndSecretIsolation(t *testing.T) {
	secret := "whsec_" + base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	hMin, hMax := 1, 2
	in := billing.MerchantSettings{
		Shipping: &billing.ShippingSettings{
			Mode:                   billing.ShippingModeExternal,
			FallbackOnError:        billing.ShippingFallbackManual,
			FreeShippingBasis:      billing.FreeShippingBasisPreDiscount,
			DefaultSelection:       billing.ShippingDefaultFirst,
			Taxable:                true,
			TaxCode:                "txcd_92010001",
			QuoteTTLSeconds:        600,
			DefaultHandlingDaysMin: &hMin,
			DefaultHandlingDaysMax: &hMax,
			OriginAddress: &billing.ShippingAddress{
				Line1:      "100 Warehouse Way",
				City:       "Austin",
				State:      "tx",
				PostalCode: "78701",
				Country:    "us",
			},
			Webhook: &billing.ShippingWebhookConfig{
				URL:            "https://shipping.example.com/v1/quote",
				SigningSecret:  secret,
				TimeoutSeconds: 4,
			},
		},
	}

	norm, err := merchantconfig.Normalize("Acme", in)
	require.NoError(t, err)
	require.Equal(t, billing.ShippingModeExternal, norm.Config.Shipping.Mode)
	require.Equal(t, billing.ShippingFallbackManual, norm.Config.Shipping.FallbackOnError)
	require.Equal(t, billing.FreeShippingBasisPreDiscount, norm.Config.Shipping.FreeShippingBasis)
	require.Equal(t, billing.ShippingDefaultFirst, norm.Config.Shipping.DefaultSelection)
	require.True(t, norm.Config.Shipping.Taxable)
	require.Equal(t, "txcd_92010001", norm.Config.Shipping.TaxCode)
	require.Equal(t, "US", norm.Config.Shipping.OriginAddress.Country)
	require.Equal(t, "TX", norm.Config.Shipping.OriginAddress.State)

	// History document extraction must never put the signing secret in plaintext Fields.
	doc := merchantdocs.DocumentOf(merchantdocs.MerchantDoc, merchantdocs.Merchant{
		DisplayName:      "Acme",
		MerchantSettings: in,
	}, 1)
	require.Equal(t, secret, doc.Secrets["shipping.webhook.signing_secret"])
	require.NotContains(t, string(doc.Fields["shipping"]), secret)
	require.NotContains(t, string(doc.Fields["shipping"]), "whsec_")

	// Merging a Shipping patch with the same webhook URL and empty SigningSecret preserves the stored secret.
	merged := mergeMerchantSettings(in, billing.MerchantSettings{
		Shipping: &billing.ShippingSettings{
			Mode: billing.ShippingModeExternal,
			Webhook: &billing.ShippingWebhookConfig{
				URL:            "https://shipping.example.com/v1/quote",
				TimeoutSeconds: 8,
			},
		},
	})
	require.Equal(t, secret, merged.Shipping.Webhook.SigningSecret)
	require.Equal(t, 8, merged.Shipping.Webhook.TimeoutSeconds)
}
