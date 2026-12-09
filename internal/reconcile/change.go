package reconcile

import (
	"fmt"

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

// MarshalText spells a transition by name, so a recorded decision survives a
// reordering of the enum.
func (k TransitionKind) MarshalText() ([]byte, error) { return []byte(k.String()), nil }

func (k *TransitionKind) UnmarshalText(b []byte) error {
	for _, v := range []TransitionKind{TransitionNone, TransitionRenew, TransitionAdoptPeriodEnd, TransitionPastDue, TransitionParkUnknown, TransitionCancel, TransitionAwaitMethod, TransitionResume, TransitionFirstPeriod} {
		if v.String() == string(b) {
			*k = v
			return nil
		}
	}
	return fmt.Errorf("unknown transition %q", b)
}
