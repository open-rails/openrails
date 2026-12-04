package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// ListUnits answers the merchant's own units, which its catalog prices in:
// no secret, so catalog staff read them without its configuration.
func ListUnits(r *httprequest.Request) {
	ctx := r.Request.Context()
	mid, ok := merchant.FromContext(ctx)
	if !ok || r.State == nil || r.State.Merchants == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "merchant configuration is unavailable")
		return
	}
	_, settings, err := r.State.Merchants.MerchantSettings(ctx, mid)
	if err == nil {
		var units currency.Registry
		if units, err = merchantconfig.NormalizeCurrencies(settings.Currencies); err == nil {
			r.JSON(http.StatusOK, billing.ListPage[billing.MerchantCurrency]{Items: merchantconfig.Currencies(units)})
			return
		}
	}
	r.Log.ErrorContext(ctx, "catalog units: merchant settings could not be loaded", logx.Err(err), "merchant_id", mid.String())
	r.ErrorCode(billing.CodeServiceUnavailable, "the merchant's units are unavailable")
}
