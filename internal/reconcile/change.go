package reconcile

import (
	"github.com/open-rails/openrails/internal/incidents"
)

// The pull/drift types a verification raises outside a pull pass.
const (
	// FindingChargeAfterCancel: a provider charge landed after OpenRails
	// canceled its subscription for good; a person refunds it
	// (refund_charge) or dismisses it.
	FindingChargeAfterCancel FindingType = "pull.charge.after_cancel"
	// FindingOrphanedSchedule: a locally ended subscription whose provider
	// schedule still bills; an operator adopts/revives or stops it.
	FindingOrphanedSchedule FindingType = incidents.DriftStillBillingCanceled
)
