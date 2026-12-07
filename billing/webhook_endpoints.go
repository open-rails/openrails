package billing

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"strings"
	"time"
)

// Outbound webhook endpoint limits and secret-rotation defaults.
const (
	// MaxWebhookEndpoints is the maximum number of active (non-deleted)
	// outbound webhook endpoints a single merchant may hold.
	MaxWebhookEndpoints = 16
	// DefaultWebhookSecretGracePeriodSeconds is the default dual-key grace
	// window (24 hours) during secret rotation.
	DefaultWebhookSecretGracePeriodSeconds = 86400
	// MaxWebhookSecretGracePeriodSeconds is the maximum dual-key grace window
	// (7 days) allowed on secret rotation.
	MaxWebhookSecretGracePeriodSeconds = 604800
)

// WebhookEndpointStatus is whether an outbound webhook endpoint dispatches events.
type WebhookEndpointStatus string

const (
	WebhookEndpointStatusEnabled  WebhookEndpointStatus = "enabled"
	WebhookEndpointStatusDisabled WebhookEndpointStatus = "disabled"
)

// WebhookDeliveryStatus is the delivery state of one outbound webhook attempt sequence.
type WebhookDeliveryStatus string

const (
	WebhookDeliveryStatusPending   WebhookDeliveryStatus = "pending"
	WebhookDeliveryStatusSucceeded WebhookDeliveryStatus = "succeeded"
	WebhookDeliveryStatusFailed    WebhookDeliveryStatus = "failed"
)

// WebhookEndpoint is one merchant-configured outbound webhook destination.
// Signing secret material is never included here; only SecretHint (last 4
// characters) and rotation metadata are returned.
type WebhookEndpoint struct {
	ID                      WebhookEndpointID     `json:"id"`
	URL                     string                `json:"url"`
	Description             *string               `json:"description,omitempty"`
	Status                  WebhookEndpointStatus `json:"status"`
	EventTypes              []string              `json:"event_types"`
	SecretHint              string                `json:"secret_hint"`
	SecretVersion           int32                 `json:"secret_version"`
	SecretRotatedAt         *time.Time            `json:"secret_rotated_at,omitempty"`
	PreviousSecretExpiresAt *time.Time            `json:"previous_secret_expires_at,omitempty"`
	ConsecutiveFailures     int32                 `json:"consecutive_failures"`
	LastDeliveryAt          *time.Time            `json:"last_delivery_at,omitempty"`
	LastFailureAt           *time.Time            `json:"last_failure_at,omitempty"`
	CreatedAt               time.Time             `json:"created_at"`
	UpdatedAt               time.Time             `json:"updated_at"`
}

// WebhookEndpointWithSecret is returned only on creation and secret rotation;
// SigningSecret is the full whsec_ signing secret and is never readable again.
type WebhookEndpointWithSecret struct {
	WebhookEndpoint
	SigningSecret string `json:"signing_secret"`
}

// CreateWebhookEndpointParams configures a new outbound webhook endpoint.
type CreateWebhookEndpointParams struct {
	URL         string   `json:"url"`
	Description *string  `json:"description,omitempty"`
	EventTypes  []string `json:"event_types"`
}

// UpdateWebhookEndpointParams edits an existing outbound webhook endpoint;
// omitted fields keep their current values. Passing an empty Description clears it.
type UpdateWebhookEndpointParams struct {
	URL         *string                `json:"url,omitempty"`
	Description *string                `json:"description,omitempty"`
	Status      *WebhookEndpointStatus `json:"status,omitempty"`
	EventTypes  *[]string              `json:"event_types,omitempty"`
}

// RotateWebhookSecretParams controls the dual-key grace period when rotating
// an endpoint's signing secret.
type RotateWebhookSecretParams struct {
	// GracePeriodSeconds keeps the previous secret active for signing alongside
	// the new secret for this duration. Nil defaults to 86400 (24h); 0 drops
	// the previous secret immediately; max is 604800 (7d).
	GracePeriodSeconds *int `json:"grace_period_seconds,omitempty"`
}

// WebhookEndpointListParams filters and paginates a merchant's webhook endpoints.
type WebhookEndpointListParams struct {
	PageRequest
	Status *WebhookEndpointStatus `form:"status"`
}

// WebhookDelivery records one outbound webhook delivery for an endpoint.
type WebhookDelivery struct {
	ID                  WebhookDeliveryID     `json:"id"`
	EndpointID          WebhookEndpointID     `json:"endpoint_id"`
	EventID             string                `json:"event_id"`
	EventType           string                `json:"event_type"`
	IsTest              bool                  `json:"is_test"`
	Status              WebhookDeliveryStatus `json:"status"`
	Attempts            int32                 `json:"attempts"`
	LastStatusCode      *int32                `json:"last_status_code,omitempty"`
	LastErrorDetail     *string               `json:"last_error_detail,omitempty"`
	LastResponseExcerpt *string               `json:"last_response_excerpt,omitempty"`
	LastAttemptAt       *time.Time            `json:"last_attempt_at,omitempty"`
	NextRetryAt         *time.Time            `json:"next_retry_at,omitempty"`
	DeliveredAt         *time.Time            `json:"delivered_at,omitempty"`
	CreatedAt           time.Time             `json:"created_at"`
}

// WebhookDeliveryListParams filters and paginates deliveries for an endpoint.
type WebhookDeliveryListParams struct {
	PageRequest
	Status    *WebhookDeliveryStatus `form:"status"`
	EventType *string                `form:"event_type"`
}

const standardWebhookSecretPrefix = "whsec_"

// SignStandardWebhook produces a Standard Webhooks webhook-signature header
// value ("v1,<base64(HMAC-SHA256)>") over "<msgID>.<unix_ts>.<payload>".
// When multiple valid secrets are supplied (e.g., active + non-expired previous
// secret during rotation), their signatures are joined with a single space.
func SignStandardWebhook(msgID string, ts time.Time, payload []byte, secrets ...string) string {
	prefix := msgID + "." + strconv.FormatInt(ts.Unix(), 10) + "."
	signed := make([]byte, 0, len(prefix)+len(payload))
	signed = append(signed, prefix...)
	signed = append(signed, payload...)

	sigs := make([]string, 0, len(secrets))
	for _, raw := range secrets {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		s = strings.TrimPrefix(s, standardWebhookSecretPrefix)
		key, err := base64.StdEncoding.DecodeString(s)
		if err != nil || len(key) == 0 {
			continue
		}
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write(signed)
		sigs = append(sigs, "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	}
	return strings.Join(sigs, " ")
}
