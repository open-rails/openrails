package billing

import "time"

// Connection is one PSP's link to its provider, as the console's Connections
// page shows it: the PSP (its status, and how far its record is complete),
// how its webhooks arrive and what waits for a read of it.
type Connection struct {
	PSP      PSP                `json:"psp"`
	Webhooks ConnectionWebhooks `json:"webhooks"`
	Reads    ConnectionReads    `json:"reads"`
	// ActiveSubscriptions counts non-deleted subscriptions currently active on
	// this PSP.
	ActiveSubscriptions int64 `json:"active_subscriptions"`
}

// ConnectionWebhooks is how the provider's webhooks arrive.
type ConnectionWebhooks struct {
	// LastReceivedAt is the last one OpenRails accepted; null before one.
	LastReceivedAt *time.Time `json:"last_received_at"`
	// Errors counts those refused, or out of step with what OpenRails holds,
	// since ErrorsSince: the start of the day before (UTC).
	Errors      int64     `json:"errors"`
	ErrorsSince time.Time `json:"errors_since"`
}

// ConnectionReads is what waits for a read of the provider. The last read
// and how far behind the record is are the PSP's Freshness.
type ConnectionReads struct {
	// Queued counts the subscriptions waiting for a read of their provider.
	Queued int64 `json:"queued"`
}
