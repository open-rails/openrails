// Package incidents is OpenRails' one problem object: the registry of
// incident types and the store every incident is raised, cleared and closed
// through.
//
// An incident is one episode of one problem type about one subject, the
// merchant's or the deployment's (merchant_id NULL), with the items it is
// about (incident_items), each open until it clears. It resolves when its
// last item clears, when its raiser says its cause is gone, or when a person
// resolves it; a person may dismiss it, with why. Seen again once resolved,
// it opens a new episode. Opening, or growing graver, tells its audience
// through the notice job; closing withdraws the notice.
package incidents

import (
	"slices"
)

// Severity is how grave an incident is.
type Severity string

const (
	Critical Severity = "critical"
	High     Severity = "high"
	Medium   Severity = "medium"
	Low      Severity = "low"
)

// Rank orders severities, the gravest first.
func (s Severity) Rank() int32 {
	switch s {
	case Critical:
		return 0
	case High:
		return 1
	case Medium:
		return 2
	}
	return 3
}

// Graver reports s graver than o.
func (s Severity) Graver(o Severity) bool { return s.Rank() < o.Rank() }

// Valid reports a known severity.
func (s Severity) Valid() bool { return s == Critical || s == High || s == Medium || s == Low }

// Resolver is who resolves an open incident of a type.
type Resolver string

const (
	// ByCondition: the code that watches its condition clears it.
	ByCondition Resolver = "condition"
	// ByRecovery: the code that failed clears it when it recovers.
	ByRecovery Resolver = "recovery"
	// ByPerson: only a person can tell it is over.
	ByPerson Resolver = "person"
	// ByTimeout: it ends after a set time, or a person ends it sooner.
	ByTimeout Resolver = "timeout"
)

// Hold is the class of work an open incident of a type holds (internal/holds
// is the gate that reads it); work it parks waits on the incident, and closing
// the incident releases it.
type Hold string

const (
	// HoldsControl: what the merchant's control its subject names holds;
	// the gate reads the control itself.
	HoldsControl Hold = "control"
	// HoldsWrites: every provider write of the merchant.
	HoldsWrites Hold = "writes"
	// HoldsPSP: every provider write to its PSP.
	HoldsPSP Hold = "psp"
	// HoldsPSPActing: the writes to its PSP that act on OpenRails' view of
	// it: those OpenRails initiates and the destructive ones. A customer's
	// purchase, or a person's other write, runs.
	HoldsPSPActing Hold = "psp_acting"
	// HoldsDestructive: new destructive actions and irreversible provider
	// writes of the breaker class its subject names.
	HoldsDestructive Hold = "destructive"
	// HoldsErasures: the merchant's contact erasures.
	HoldsErasures Hold = "erasures"
	// HoldsSolanaPlan: renewal pulls of the Solana plans its subject's key
	// owns.
	HoldsSolanaPlan Hold = "solana_plan"
)

// Action is a change a person may approve on an incident. Declared only:
// approving one is not built yet.
type Action string

const (
	ActionReleaseHeld            Action = "release_held"
	ActionCancelOperation        Action = "cancel_operation"
	ActionRefundCharge           Action = "refund_charge"
	ActionCancelProviderSchedule Action = "cancel_provider_schedule"
	ActionCancelAndRefund        Action = "cancel_and_refund"
	ActionGrantAccess            Action = "grant_access"
	ActionRevokeAccess           Action = "revoke_access"
	ActionDeliverEnvelope        Action = "deliver_envelope"
	ActionDiscardEnvelope        Action = "discard_envelope"
)

// Type is what an incident type is.
type Type struct {
	Name     string
	Label    string
	Severity Severity
	Resolver Resolver
	// Fix is who acts and what they do.
	Fix string
	// Deployment: it may be the deployment's (no merchant) as well as a
	// merchant's.
	Deployment bool
	// Hold is what an open incident of it holds; empty for one that holds
	// nothing.
	Hold Hold
	// Everywhere: the deployment's incident of it holds every merchant's
	// work, not only the merchant's own.
	Everywhere bool
	Actions    []Action
	// Proposal: a pull.* change approved or dismissed through
	// internal/proposals, never resolved directly.
	Proposal bool
	// Kept: its items are provider facts no read restores (orphans,
	// blocks.Keep). It is never resolved whole; a person discards an item
	// only by dismissing it with why.
	Kept bool
	// Grouped: one notice per type and PSP while any is open, as each is one
	// of many alike (one per provider object).
	Grouped bool
	// Exclusive: an item is open on one of the type's incidents at a time;
	// raised on another, it leaves the first.
	Exclusive bool
}

var byName = func() map[string]Type {
	m := make(map[string]Type, len(registry))
	for _, t := range registry {
		if _, dup := m[t.Name]; dup {
			panic("incidents: " + t.Name + " registered twice")
		}
		if !t.Severity.Valid() || t.Label == "" || t.Fix == "" || t.Resolver == "" {
			panic("incidents: " + t.Name + " needs a severity, label, fix and resolver")
		}
		m[t.Name] = t
	}
	return m
}()

// Lookup is the registered type of name.
func Lookup(name string) (Type, bool) {
	t, ok := byName[name]
	return t, ok
}

// Types lists every registered type.
func Types() []Type { return slices.Clone(registry) }

// Holding lists the types that hold work: those a merchant's open incident
// holds its work for, and those a deployment's holds every merchant's for.
func Holding() (merchant, everywhere []string) {
	for _, t := range registry {
		if t.Hold == "" {
			continue
		}
		merchant = append(merchant, t.Name)
		if t.Everywhere {
			everywhere = append(everywhere, t.Name)
		}
	}
	return merchant, everywhere
}

// Proposals lists the proposal types.
func Proposals() []string {
	var out []string
	for _, t := range registry {
		if t.Proposal {
			out = append(out, t.Name)
		}
	}
	return out
}

// Label is a type's label, or its name when unregistered.
func Label(name string) string {
	if t, ok := byName[name]; ok {
		return t.Label
	}
	return name
}
