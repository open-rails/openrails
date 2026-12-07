package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

func ListCustodians(r *httprequest.Request) {
	svc, id, ok := pspContext(r)
	if !ok {
		return
	}
	items, err := svc.CustodianConfigurations(r.Request.Context(), id)
	if err != nil {
		writeRefusal(r, err, "Custodian configuration unavailable")
		return
	}
	r.JSON(http.StatusOK, billing.ListPage[billing.CardVault]{Items: items})
}

func ListCardVaultStats(r *httprequest.Request) {
	svc, id, ok := pspContext(r)
	if !ok {
		return
	}
	items, err := svc.CardVaultStats(r.Request.Context(), id)
	if err != nil {
		writeRefusal(r, err, "Card vault stats unavailable")
		return
	}
	r.JSON(http.StatusOK, billing.ListPage[billing.CardVaultStats]{Items: items})
}

func SetCustodian(r *httprequest.Request) {
	svc, id, ok := pspContext(r)
	if !ok {
		return
	}
	var request billing.SetCardVaultParams
	if !r.BindJSON(&request) {
		return
	}
	value, err := svc.SetCustodianConfiguration(r.Request.Context(), id, r.Param("key"), request)
	if err != nil {
		writeRefusal(r, err, "Custodian configuration failed")
		return
	}
	r.JSON(http.StatusOK, value)
}
