package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	billingservice "github.com/open-rails/openrails/internal/service"
)

// CreateWebhookEndpoint handles POST /v1/webhook-endpoints.
func CreateWebhookEndpoint(r *httprequest.Request) {
	var req billing.CreateWebhookEndpointParams
	if !r.BindJSON(&req) {
		return
	}
	answerWebhookEndpoint(r, http.StatusCreated, func(svc *billingservice.Service) (*billing.WebhookEndpointWithSecret, error) {
		return svc.CreateWebhookEndpoint(r.Request.Context(), req)
	})
}

// ListWebhookEndpoints handles GET /v1/webhook-endpoints.
func ListWebhookEndpoints(r *httprequest.Request) {
	var params billing.WebhookEndpointListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	answerWebhookEndpoint(r, http.StatusOK, func(svc *billingservice.Service) (billing.ListPage[billing.WebhookEndpoint], error) {
		return svc.ListWebhookEndpoints(r.Request.Context(), params)
	})
}

// GetWebhookEndpoint handles GET /v1/webhook-endpoints/{id}.
func GetWebhookEndpoint(r *httprequest.Request) {
	answerWebhookEndpoint(r, http.StatusOK, func(svc *billingservice.Service) (*billing.WebhookEndpoint, error) {
		return svc.GetWebhookEndpoint(r.Request.Context(), webhookEndpointIDParam(r))
	})
}

// UpdateWebhookEndpoint handles PATCH /v1/webhook-endpoints/{id}.
func UpdateWebhookEndpoint(r *httprequest.Request) {
	var req billing.UpdateWebhookEndpointParams
	if !r.BindJSON(&req) {
		return
	}
	answerWebhookEndpoint(r, http.StatusOK, func(svc *billingservice.Service) (*billing.WebhookEndpoint, error) {
		return svc.UpdateWebhookEndpoint(r.Request.Context(), webhookEndpointIDParam(r), req)
	})
}

// DeleteWebhookEndpoint handles DELETE /v1/webhook-endpoints/{id}.
func DeleteWebhookEndpoint(r *httprequest.Request) {
	answerWebhookEndpoint(r, http.StatusOK, func(svc *billingservice.Service) (*billing.DeleteResult, error) {
		return svc.DeleteWebhookEndpoint(r.Request.Context(), webhookEndpointIDParam(r))
	})
}

// RotateWebhookSecret handles POST /v1/webhook-endpoints/{id}/rotate-secret.
func RotateWebhookSecret(r *httprequest.Request) {
	var req billing.RotateWebhookSecretParams
	if !r.BindOptionalJSON(&req) {
		return
	}
	answerWebhookEndpoint(r, http.StatusOK, func(svc *billingservice.Service) (*billing.WebhookEndpointWithSecret, error) {
		return svc.RotateWebhookSecret(r.Request.Context(), webhookEndpointIDParam(r), req)
	})
}

// TestWebhookEndpoint handles POST /v1/webhook-endpoints/{id}/test.
func TestWebhookEndpoint(r *httprequest.Request) {
	answerWebhookEndpoint(r, http.StatusAccepted, func(svc *billingservice.Service) (*billing.WebhookDelivery, error) {
		return svc.TestWebhookEndpoint(r.Request.Context(), webhookEndpointIDParam(r))
	})
}

// ListWebhookEndpointDeliveries handles GET /v1/webhook-endpoints/{id}/deliveries.
func ListWebhookEndpointDeliveries(r *httprequest.Request) {
	var params billing.WebhookDeliveryListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	answerWebhookEndpoint(r, http.StatusOK, func(svc *billingservice.Service) (billing.ListPage[billing.WebhookDelivery], error) {
		return svc.ListWebhookEndpointDeliveries(r.Request.Context(), webhookEndpointIDParam(r), params)
	})
}

// ReplayWebhookDelivery handles POST /v1/webhook-endpoints/{id}/deliveries/{delivery_id}/replay.
func ReplayWebhookDelivery(r *httprequest.Request) {
	answerWebhookEndpoint(r, http.StatusAccepted, func(svc *billingservice.Service) (*billing.WebhookDelivery, error) {
		return svc.ReplayWebhookDelivery(r.Request.Context(), webhookEndpointIDParam(r), webhookDeliveryIDParam(r))
	})
}

func answerWebhookEndpoint[T any](r *httprequest.Request, status int, op func(*billingservice.Service) (T, error)) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := op(svc)
	if err != nil {
		writeRefusal(r, err, "webhook endpoint operation failed")
		return
	}
	r.JSON(status, out)
}

func webhookEndpointIDParam(r *httprequest.Request) billing.WebhookEndpointID {
	id, err := billing.ParseWebhookEndpointID(r.Param("id"))
	if err != nil {
		return billing.WebhookEndpointID{}
	}
	return id
}

func webhookDeliveryIDParam(r *httprequest.Request) billing.WebhookDeliveryID {
	id, err := billing.ParseWebhookDeliveryID(r.Param("delivery_id"))
	if err != nil {
		return billing.WebhookDeliveryID{}
	}
	return id
}
