package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	billingservice "github.com/open-rails/openrails/internal/service"
)

// CreateDiscount handles POST /v1/discounts.
func CreateDiscount(r *httprequest.Request) {
	var req billing.CreateDiscountParams
	if !r.BindJSON(&req) {
		return
	}
	answerDiscount(r, http.StatusCreated, func(svc *billingservice.Service) (*billing.Discount, error) {
		return svc.CreateDiscount(r.Request.Context(), req)
	})
}

// ListDiscounts handles GET /v1/discounts.
func ListDiscounts(r *httprequest.Request) {
	var params billing.DiscountListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	answerDiscount(r, http.StatusOK, func(svc *billingservice.Service) (billing.ListPage[billing.Discount], error) {
		return svc.ListDiscounts(r.Request.Context(), params)
	})
}

// GetDiscount handles GET /v1/discounts/{id}.
func GetDiscount(r *httprequest.Request) {
	id, ok := discountIDParam(r)
	if !ok {
		return
	}
	answerDiscount(r, http.StatusOK, func(svc *billingservice.Service) (*billing.Discount, error) {
		return svc.GetDiscount(r.Request.Context(), id)
	})
}

// UpdateDiscount handles PATCH /v1/discounts/{id}.
func UpdateDiscount(r *httprequest.Request) {
	id, ok := discountIDParam(r)
	if !ok {
		return
	}
	var req billing.UpdateDiscountParams
	if !r.BindJSON(&req) {
		return
	}
	answerDiscount(r, http.StatusOK, func(svc *billingservice.Service) (*billing.Discount, error) {
		return svc.UpdateDiscount(r.Request.Context(), id, req)
	})
}

// CreateDiscountCode handles POST /v1/discount-codes.
func CreateDiscountCode(r *httprequest.Request) {
	var req billing.CreateDiscountCodeParams
	if !r.BindJSON(&req) {
		return
	}
	answerDiscount(r, http.StatusCreated, func(svc *billingservice.Service) (*billing.DiscountCode, error) {
		return svc.CreateDiscountCode(r.Request.Context(), req)
	})
}

// ListDiscountCodes handles GET /v1/discount-codes.
func ListDiscountCodes(r *httprequest.Request) {
	var params billing.DiscountCodeListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	answerDiscount(r, http.StatusOK, func(svc *billingservice.Service) (billing.ListPage[billing.DiscountCode], error) {
		return svc.ListDiscountCodes(r.Request.Context(), params)
	})
}

// GetDiscountCode handles GET /v1/discount-codes/{id}.
func GetDiscountCode(r *httprequest.Request) {
	id, ok := discountCodeIDParam(r)
	if !ok {
		return
	}
	answerDiscount(r, http.StatusOK, func(svc *billingservice.Service) (*billing.DiscountCode, error) {
		return svc.GetDiscountCode(r.Request.Context(), id)
	})
}

// UpdateDiscountCode handles PATCH /v1/discount-codes/{id}.
func UpdateDiscountCode(r *httprequest.Request) {
	id, ok := discountCodeIDParam(r)
	if !ok {
		return
	}
	var req billing.UpdateDiscountCodeParams
	if !r.BindJSON(&req) {
		return
	}
	answerDiscount(r, http.StatusOK, func(svc *billingservice.Service) (*billing.DiscountCode, error) {
		return svc.UpdateDiscountCode(r.Request.Context(), id, req)
	})
}

func answerDiscount[T any](r *httprequest.Request, status int, op func(*billingservice.Service) (T, error)) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := op(svc)
	if err != nil {
		writeRefusal(r, err, "discount operation failed")
		return
	}
	r.JSON(status, out)
}

func discountIDParam(r *httprequest.Request) (billing.DiscountID, bool) {
	id, err := billing.ParseDiscountID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "Discount not found.").WithParam("discount"))
		return billing.DiscountID{}, false
	}
	return id, true
}

func discountCodeIDParam(r *httprequest.Request) (billing.DiscountCodeID, bool) {
	id, err := billing.ParseDiscountCodeID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "Discount code not found.").WithParam("discount_code"))
		return billing.DiscountCodeID{}, false
	}
	return id, true
}
