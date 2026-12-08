package models

import "github.com/open-rails/openrails/billing"

// SyncStatus is whether a provider-backed record has been confirmed against its
// payment service provider.
type SyncStatus = billing.RecordSyncStatus

const (
	SyncStatusVerified    = billing.SyncStatusVerified
	SyncStatusUnverified  = billing.SyncStatusUnverified
	SyncStatusUnconfirmed = billing.SyncStatusUnconfirmed
)

// NormalizeSyncStatus returns s as a valid SyncStatus, defaulting empty or
// unknown values to SyncStatusVerified.
func NormalizeSyncStatus(s string) SyncStatus {
	switch SyncStatus(s) {
	case SyncStatusUnverified:
		return SyncStatusUnverified
	case SyncStatusUnconfirmed:
		return SyncStatusUnconfirmed
	default:
		return SyncStatusVerified
	}
}
