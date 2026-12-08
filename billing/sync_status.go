package billing

// RecordSyncStatus is whether a provider-backed record (such as a subscription,
// payment method, or dispute) has been confirmed against its payment service
// provider. Orthogonal to the record's lifecycle status.
type RecordSyncStatus string

const (
	// SyncStatusVerified: confirmed against the PSP or created live.
	SyncStatusVerified RecordSyncStatus = "verified"
	// SyncStatusUnverified: imported or flagged dirty; needs a PSP read to
	// pull ground truth.
	SyncStatusUnverified RecordSyncStatus = "unverified"
	// SyncStatusUnconfirmed: a PSP read ran, but state was missing, ambiguous,
	// or errored; still needs confirmation.
	SyncStatusUnconfirmed RecordSyncStatus = "unconfirmed"
)

// RecordSyncStatuses is every RecordSyncStatus.
func RecordSyncStatuses() []RecordSyncStatus {
	return []RecordSyncStatus{SyncStatusVerified, SyncStatusUnverified, SyncStatusUnconfirmed}
}
