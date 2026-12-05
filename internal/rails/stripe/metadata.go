package stripe

import (
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/modules/webhooks"
)

const (
	// Canonical Stripe metadata keys written alongside legacy aliases during
	// the 1-release dual-write window.
	StripeMetadataInvoiceID   = "invoice_id"
	StripeMetadataOperationID = "operation_id"

	// Legacy Stripe metadata keys preserved for 1-release rolling deploys.
	StripeMetadataLegacyOrderID        = "order_id"
	StripeMetadataLegacyOrderAttemptID = "order_attempt_id"
)

// stripeMetadataInvoiceID reads the canonical invoice_id metadata key, falling
// back to the legacy order_id key.
func stripeMetadataInvoiceID(metadata map[string]string) string {
	if metadata == nil {
		return ""
	}
	if v := strings.TrimSpace(metadata[StripeMetadataInvoiceID]); v != "" {
		return v
	}
	return strings.TrimSpace(metadata[StripeMetadataLegacyOrderID])
}

// stripeMetadataOperationIDRaw reads the canonical operation_id metadata key,
// falling back to the legacy order_attempt_id key.
func stripeMetadataOperationIDRaw(metadata map[string]string) string {
	if metadata == nil {
		return ""
	}
	if v := strings.TrimSpace(metadata[StripeMetadataOperationID]); v != "" {
		return v
	}
	return strings.TrimSpace(metadata[StripeMetadataLegacyOrderAttemptID])
}

// parseOperationID parses the OpenRails provider operation ID from Stripe
// metadata, preferring canonical operation_id with fallback to legacy
// order_attempt_id.
func parseOperationID(metadata map[string]string) uuid.UUID {
	if metadata == nil {
		return uuid.Nil
	}
	id, _ := webhooks.ProviderOperationID(stripeMetadataOperationIDRaw(metadata))
	return id
}
