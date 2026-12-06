package service

import (
	"context"
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/webhookendpoints"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

var errWebhookEndpointsUnwired = apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "webhook endpoints unavailable")

func webhookEndpointCall[T any](s *Service, ctx context.Context, op func(context.Context, *webhookendpoints.Service, billing.MerchantID) (T, error)) (T, error) {
	var zero T
	if s.rt.WebhookEndpoints == nil {
		return zero, errWebhookEndpointsUnwired
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return zero, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return zero, err
	}
	return op(ctx, s.rt.WebhookEndpoints, mid)
}

// CreateWebhookEndpoint creates a new outbound webhook endpoint and returns its
// signing secret once.
func (s *Service) CreateWebhookEndpoint(ctx context.Context, params billing.CreateWebhookEndpointParams) (*billing.WebhookEndpointWithSecret, error) {
	return webhookEndpointCall(s, ctx, func(ctx context.Context, svc *webhookendpoints.Service, mid billing.MerchantID) (*billing.WebhookEndpointWithSecret, error) {
		return svc.Create(ctx, mid, params)
	})
}

// ListWebhookEndpoints lists a merchant's active webhook endpoints, newest first.
func (s *Service) ListWebhookEndpoints(ctx context.Context, params billing.WebhookEndpointListParams) (billing.ListPage[billing.WebhookEndpoint], error) {
	return webhookEndpointCall(s, ctx, func(ctx context.Context, svc *webhookendpoints.Service, mid billing.MerchantID) (billing.ListPage[billing.WebhookEndpoint], error) {
		return svc.List(ctx, mid, params)
	})
}

// GetWebhookEndpoint reads one active webhook endpoint without secret material.
func (s *Service) GetWebhookEndpoint(ctx context.Context, id billing.WebhookEndpointID) (*billing.WebhookEndpoint, error) {
	return webhookEndpointCall(s, ctx, func(ctx context.Context, svc *webhookendpoints.Service, mid billing.MerchantID) (*billing.WebhookEndpoint, error) {
		return svc.Get(ctx, mid, id)
	})
}

// UpdateWebhookEndpoint changes mutable fields on an outbound webhook endpoint.
func (s *Service) UpdateWebhookEndpoint(ctx context.Context, id billing.WebhookEndpointID, params billing.UpdateWebhookEndpointParams) (*billing.WebhookEndpoint, error) {
	return webhookEndpointCall(s, ctx, func(ctx context.Context, svc *webhookendpoints.Service, mid billing.MerchantID) (*billing.WebhookEndpoint, error) {
		return svc.Update(ctx, mid, id, params)
	})
}

// DeleteWebhookEndpoint soft-deletes an outbound webhook endpoint and removes
// its signing secret from Vault.
func (s *Service) DeleteWebhookEndpoint(ctx context.Context, id billing.WebhookEndpointID) (*billing.DeleteResult, error) {
	return webhookEndpointCall(s, ctx, func(ctx context.Context, svc *webhookendpoints.Service, mid billing.MerchantID) (*billing.DeleteResult, error) {
		return svc.Delete(ctx, mid, id)
	})
}

// RotateWebhookSecret rotates an outbound webhook endpoint's signing secret,
// optionally retaining the previous secret for dual-key signing during a grace window.
func (s *Service) RotateWebhookSecret(ctx context.Context, id billing.WebhookEndpointID, params billing.RotateWebhookSecretParams) (*billing.WebhookEndpointWithSecret, error) {
	return webhookEndpointCall(s, ctx, func(ctx context.Context, svc *webhookendpoints.Service, mid billing.MerchantID) (*billing.WebhookEndpointWithSecret, error) {
		return svc.RotateSecret(ctx, mid, id, params)
	})
}

// TestWebhookEndpoint enqueues a single-attempt test ping delivery for an
// enabled outbound webhook endpoint.
func (s *Service) TestWebhookEndpoint(ctx context.Context, id billing.WebhookEndpointID) (*billing.WebhookDelivery, error) {
	return webhookEndpointCall(s, ctx, func(ctx context.Context, svc *webhookendpoints.Service, mid billing.MerchantID) (*billing.WebhookDelivery, error) {
		return svc.Test(ctx, mid, id)
	})
}

// ListWebhookEndpointDeliveries lists outbound webhook deliveries for an
// active endpoint, newest first.
func (s *Service) ListWebhookEndpointDeliveries(ctx context.Context, id billing.WebhookEndpointID, params billing.WebhookDeliveryListParams) (billing.ListPage[billing.WebhookDelivery], error) {
	return webhookEndpointCall(s, ctx, func(ctx context.Context, svc *webhookendpoints.Service, mid billing.MerchantID) (billing.ListPage[billing.WebhookDelivery], error) {
		return svc.ListDeliveries(ctx, mid, id, params)
	})
}

// ReplayWebhookDelivery enqueues a new delivery attempt for an existing
// delivery on an enabled outbound webhook endpoint.
func (s *Service) ReplayWebhookDelivery(ctx context.Context, id billing.WebhookEndpointID, deliveryID billing.WebhookDeliveryID) (*billing.WebhookDelivery, error) {
	return webhookEndpointCall(s, ctx, func(ctx context.Context, svc *webhookendpoints.Service, mid billing.MerchantID) (*billing.WebhookDelivery, error) {
		return svc.ReplayDelivery(ctx, mid, id, deliveryID)
	})
}
