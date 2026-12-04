package reconcile

import (
	"time"

	"github.com/open-rails/openrails/internal/incidents"
)

const (
	// NMIRebillDeadline: NMI charges once on the schedule day, and its Query
	// API indexes a charge with some lag.
	NMIRebillDeadline = 24 * time.Hour

	// FindingRebillMissed is one cycle whose rebill never happened.
	FindingRebillMissed = incidents.RenewalStalled
)
