package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	billingservice "github.com/open-rails/openrails/internal/service"
)

// ListMyAddresses handles GET /v1/me/addresses.
func ListMyAddresses(r *httprequest.Request) {
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return
	}
	answerCustomerAddress(r, http.StatusOK, func(svc *billingservice.Service) (billing.ListPage[billing.CustomerAddress], error) {
		return svc.ListCustomerAddresses(r.Request.Context(), customer)
	})
}

// CreateMyAddress handles POST /v1/me/addresses.
func CreateMyAddress(r *httprequest.Request) {
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return
	}
	var req billing.CreateCustomerAddressParams
	if !r.BindJSON(&req) {
		return
	}
	answerCustomerAddress(r, http.StatusCreated, func(svc *billingservice.Service) (*billing.CustomerAddress, error) {
		return svc.CreateCustomerAddress(r.Request.Context(), customer, req)
	})
}

// GetMyAddress handles GET /v1/me/addresses/{id}.
func GetMyAddress(r *httprequest.Request) {
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return
	}
	id, ok := addressIDParam(r, "id")
	if !ok {
		return
	}
	answerCustomerAddress(r, http.StatusOK, func(svc *billingservice.Service) (*billing.CustomerAddress, error) {
		return svc.GetCustomerAddress(r.Request.Context(), customer, id)
	})
}

// UpdateMyAddress handles PATCH /v1/me/addresses/{id}.
func UpdateMyAddress(r *httprequest.Request) {
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return
	}
	id, ok := addressIDParam(r, "id")
	if !ok {
		return
	}
	var req billing.UpdateCustomerAddressParams
	if !r.BindJSON(&req) {
		return
	}
	answerCustomerAddress(r, http.StatusOK, func(svc *billingservice.Service) (*billing.CustomerAddress, error) {
		return svc.UpdateCustomerAddress(r.Request.Context(), customer, id, req)
	})
}

// DeleteMyAddress handles DELETE /v1/me/addresses/{id}.
func DeleteMyAddress(r *httprequest.Request) {
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return
	}
	id, ok := addressIDParam(r, "id")
	if !ok {
		return
	}
	answerCustomerAddress(r, http.StatusOK, func(svc *billingservice.Service) (*billing.DeleteResult, error) {
		return svc.DeleteCustomerAddress(r.Request.Context(), customer, id)
	})
}

// SetMyDefaultAddress handles PUT /v1/me/addresses/{id}/default.
func SetMyDefaultAddress(r *httprequest.Request) {
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return
	}
	id, ok := addressIDParam(r, "id")
	if !ok {
		return
	}
	answerCustomerAddress(r, http.StatusOK, func(svc *billingservice.Service) (*billing.CustomerAddress, error) {
		return svc.SetDefaultCustomerAddress(r.Request.Context(), customer, id)
	})
}

// ListCustomerAddresses handles GET /v1/customers/{customer_id}/addresses.
func ListCustomerAddresses(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	answerCustomerAddress(r, http.StatusOK, func(svc *billingservice.Service) (billing.ListPage[billing.CustomerAddress], error) {
		return svc.ListCustomerAddresses(r.Request.Context(), customer)
	})
}

// CreateCustomerAddress handles POST /v1/customers/{customer_id}/addresses.
func CreateCustomerAddress(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	var req billing.CreateCustomerAddressParams
	if !r.BindJSON(&req) {
		return
	}
	answerCustomerAddress(r, http.StatusCreated, func(svc *billingservice.Service) (*billing.CustomerAddress, error) {
		return svc.CreateCustomerAddress(r.Request.Context(), customer, req)
	})
}

// GetCustomerAddress handles GET /v1/customers/{customer_id}/addresses/{address_id}.
func GetCustomerAddress(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	id, ok := addressIDParam(r, "address_id")
	if !ok {
		return
	}
	answerCustomerAddress(r, http.StatusOK, func(svc *billingservice.Service) (*billing.CustomerAddress, error) {
		return svc.GetCustomerAddress(r.Request.Context(), customer, id)
	})
}

// UpdateCustomerAddress handles PATCH /v1/customers/{customer_id}/addresses/{address_id}.
func UpdateCustomerAddress(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	id, ok := addressIDParam(r, "address_id")
	if !ok {
		return
	}
	var req billing.UpdateCustomerAddressParams
	if !r.BindJSON(&req) {
		return
	}
	answerCustomerAddress(r, http.StatusOK, func(svc *billingservice.Service) (*billing.CustomerAddress, error) {
		return svc.UpdateCustomerAddress(r.Request.Context(), customer, id, req)
	})
}

// DeleteCustomerAddress handles DELETE /v1/customers/{customer_id}/addresses/{address_id}.
func DeleteCustomerAddress(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	id, ok := addressIDParam(r, "address_id")
	if !ok {
		return
	}
	answerCustomerAddress(r, http.StatusOK, func(svc *billingservice.Service) (*billing.DeleteResult, error) {
		return svc.DeleteCustomerAddress(r.Request.Context(), customer, id)
	})
}

// SetCustomerDefaultAddress handles PUT /v1/customers/{customer_id}/addresses/{address_id}/default.
func SetCustomerDefaultAddress(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	id, ok := addressIDParam(r, "address_id")
	if !ok {
		return
	}
	answerCustomerAddress(r, http.StatusOK, func(svc *billingservice.Service) (*billing.CustomerAddress, error) {
		return svc.SetDefaultCustomerAddress(r.Request.Context(), customer, id)
	})
}

func answerCustomerAddress[T any](r *httprequest.Request, status int, op func(*billingservice.Service) (T, error)) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := op(svc)
	if err != nil {
		writeRefusal(r, err, "customer address operation failed")
		return
	}
	r.JSON(status, out)
}

func addressIDParam(r *httprequest.Request, name string) (billing.AddressID, bool) {
	id, err := billing.ParseAddressID(r.Param(name))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "Saved address not found.").WithParam(name))
		return billing.AddressID{}, false
	}
	return id, true
}
