package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
)

// webhookEndpointsRoutes manages a merchant's typed outbound webhook endpoints
// and their Vault-backed signing secrets.
var webhookEndpointsRoutes = []Route{
	{Method: POST, Path: "/v1/webhook-endpoints", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "CreateWebhookEndpoint", When: FeatureMerchantConfigManages,
		Doc: "CreateWebhookEndpoint registers a typed outbound webhook endpoint and returns its signing secret once. " +
			"The endpoint cursor starts at the merchant's current event log head so historical events are not backfilled. " +
			"It needs merchant configuration held in Vault.",
		Request: billing.CreateWebhookEndpointParams{}, Responses: []Reply{{201, billing.WebhookEndpointWithSecret{}}},
		Errors: codes("merchant_config_read_only", "resource_conflict", "service_unavailable", "webhook_endpoint_limit_reached", "webhook_invalid"), Handler: h(handlers.CreateWebhookEndpoint)},
	{Method: GET, Path: "/v1/webhook-endpoints", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListWebhookEndpoints",
		Doc:   "ListWebhookEndpoints lists the merchant's active outbound webhook endpoints, newest first. Signing secrets are never returned.",
		Query: billing.WebhookEndpointListParams{}, Responses: []Reply{{200, billing.ListPage[billing.WebhookEndpoint]{}}},
		Errors: codes("invalid_cursor", "invalid_query", "service_unavailable"), Handler: h(handlers.ListWebhookEndpoints)},
	{Method: GET, Path: "/v1/webhook-endpoints/{id}", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "GetWebhookEndpoint",
		Doc:       "GetWebhookEndpoint reads one active outbound webhook endpoint without its signing secret.",
		Responses: []Reply{{200, billing.WebhookEndpoint{}}},
		Errors:    codes("invalid_param", "resource_not_found", "service_unavailable"), Handler: h(handlers.GetWebhookEndpoint)},
	{Method: PATCH, Path: "/v1/webhook-endpoints/{id}", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "UpdateWebhookEndpoint", When: FeatureMerchantConfigManages,
		Doc:     "UpdateWebhookEndpoint updates an outbound webhook endpoint's URL, description, status or subscribed event types.",
		Request: billing.UpdateWebhookEndpointParams{}, Responses: []Reply{{200, billing.WebhookEndpoint{}}},
		Errors: codes("invalid_param", "merchant_config_read_only", "resource_not_found", "service_unavailable", "webhook_invalid"), Handler: h(handlers.UpdateWebhookEndpoint)},
	{Method: DELETE, Path: "/v1/webhook-endpoints/{id}", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "DeleteWebhookEndpoint", When: FeatureMerchantConfigManages,
		Doc:       "DeleteWebhookEndpoint soft-deletes an outbound webhook endpoint and deletes its signing secret from Vault.",
		Responses: []Reply{{200, billing.DeleteResult{}}},
		Errors:    codes("invalid_param", "merchant_config_read_only", "resource_not_found", "service_unavailable"), Handler: h(handlers.DeleteWebhookEndpoint)},
	{Method: POST, Path: "/v1/webhook-endpoints/{id}/rotate-secret", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "RotateWebhookSecret", When: FeatureMerchantConfigManages,
		Doc: "RotateWebhookSecret mints a new signing secret and returns it once. The previous secret remains valid for " +
			"dual-key signing until previous_secret_expires_at (default 24 hours; 0 drops it immediately).",
		Request: billing.RotateWebhookSecretParams{}, Responses: []Reply{{200, billing.WebhookEndpointWithSecret{}}},
		Errors: codes("invalid_param", "merchant_config_read_only", "resource_conflict", "resource_not_found", "service_unavailable", "webhook_invalid"), Handler: h(handlers.RotateWebhookSecret)},
	{Method: POST, Path: "/v1/webhook-endpoints/{id}/test", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "TestWebhookEndpoint", When: FeatureMerchantConfigManages,
		Doc:       "TestWebhookEndpoint enqueues a single-attempt webhook.test delivery to an enabled outbound webhook endpoint.",
		Responses: []Reply{{202, billing.WebhookDelivery{}}},
		Errors:    codes("invalid_param", "merchant_config_read_only", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.TestWebhookEndpoint)},
	{Method: GET, Path: "/v1/webhook-endpoints/{id}/deliveries", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListWebhookEndpointDeliveries",
		Doc:   "ListWebhookEndpointDeliveries lists outbound webhook delivery attempts for an active endpoint, newest first.",
		Query: billing.WebhookDeliveryListParams{}, Responses: []Reply{{200, billing.ListPage[billing.WebhookDelivery]{}}},
		Errors: codes("invalid_cursor", "invalid_param", "invalid_query", "resource_not_found", "service_unavailable"), Handler: h(handlers.ListWebhookEndpointDeliveries)},
	{Method: POST, Path: "/v1/webhook-endpoints/{id}/deliveries/{delivery_id}/replay", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "ReplayWebhookDelivery", When: FeatureMerchantConfigManages,
		Doc:       "ReplayWebhookDelivery creates a new pending delivery for the same event as an existing delivery on an enabled outbound webhook endpoint.",
		Responses: []Reply{{202, billing.WebhookDelivery{}}},
		Errors:    codes("invalid_param", "merchant_config_read_only", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.ReplayWebhookDelivery)},
}
