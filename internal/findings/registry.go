// Package findings is the registry of finding types and the store every
// finding is raised, cleared and resolved through.
//
// A finding is an incident: one cause, keyed by (type, PSP, cause key), with
// the records it affects (operator_finding_records) and an episode per opening. It
// closes when its last record clears or a person resolves it, alerts once per
// episode after a digest window, and a person acknowledges an episode or
// snoozes it until a time.
package findings

import (
	"fmt"
	"slices"
	"time"
)

// Class is what a finding is to an operator.
type Class string

const (
	// ClassIssue needs a person: it counts in the bell and the queue and
	// alerts once per episode.
	ClassIssue Class = "issue"
	// ClassInfo is state an operator may read; it never counts or alerts.
	ClassInfo Class = "info"
	// ClassProposal is one change a person approves or dismisses on the
	// proposals page; it alerts but never counts in the bell.
	ClassProposal Class = "proposal"
)

// Cause names what one finding of a type stands for.
const (
	// CauseType: one finding per type and PSP; every record it affects is a
	// subject of it.
	CauseType = ""
	// CauseSubject: each record is its own cause (a proposal, a hold).
	CauseSubject = "subject"
	// Any other value names the cause key the raiser passes (a plan, a price,
	// an import).
)

// Resolver is how an open finding of a type closes.
type Resolver string

const (
	// ResolvedByPass: the pass that raises it clears the records it no
	// longer sees.
	ResolvedByPass Resolver = "pass"
	// ResolvedByRecovery: its raiser clears a record when it recovers.
	ResolvedByRecovery Resolver = "recovery"
	// ResolvedByRead: a complete read of its PSP clears what it no longer
	// lists.
	ResolvedByRead Resolver = "read"
	// ResolvedByPerson: a person resolves it (approve, dismiss or resolve);
	// nothing OpenRails reads can tell it is over.
	ResolvedByPerson Resolver = "person"
)

// Alert is where an episode's alert goes.
type Alert string

const (
	// AlertNone: the console only.
	AlertNone Alert = "none"
	// AlertWebhook: the merchant's alert webhooks.
	AlertWebhook Alert = "webhook"
	// AlertEmail: the alert email and the webhooks.
	AlertEmail Alert = "email"
)

// Severities, gravest first.
const (
	SeverityCritical = "critical"
	SeverityHigh     = "high"
	SeverityMedium   = "medium"
	SeverityLow      = "low"
)

// SeverityRank orders severities, the gravest first.
func SeverityRank(s string) int {
	switch s {
	case SeverityCritical:
		return 0
	case SeverityHigh:
		return 1
	case SeverityMedium:
		return 2
	}
	return 3
}

// Spec is what a finding type is.
type Spec struct {
	Type string
	// Label names it in plain words.
	Label    string
	Severity string
	Class    Class
	// Cause is CauseType, CauseSubject or the name of the key its raiser
	// passes.
	Cause    string
	Resolver Resolver
	Alert    Alert
	// Hold quiets a flapping finding: an episode opening within Hold of the
	// end of one that alerted carries that one's alert and acknowledgement.
	Hold time.Duration
	// Group alerts the type's findings once per type and PSP while one stays
	// open, as findings of one subject do: a cause one of many alike (an
	// unlinked customer, an unknown charge).
	Group bool
	// Kept: its records are provider facts no read restores (orphans,
	// blocks.Keep). A person cannot resolve the finding whole, discards a
	// record only by dismissing it with why, and a dismissed record still
	// stores what it is seen with.
	Kept bool
}

// Grouped reports a type whose findings alert once per type and PSP.
func (s Spec) Grouped() bool { return s.Cause == CauseSubject || s.Group }

func (s Spec) causeKey(o Observation) (string, error) {
	switch s.Cause {
	case CauseType:
		return "", nil
	case CauseSubject:
		if o.SubjectKey == "" {
			return "", fmt.Errorf("finding type %s names its subject", s.Type)
		}
		return o.SubjectKey, nil
	}
	if o.CauseKey == "" {
		return "", fmt.Errorf("finding type %s needs its %s as the cause key", s.Type, s.Cause)
	}
	return o.CauseKey, nil
}

var byType = func() map[string]Spec {
	m := make(map[string]Spec, len(registry))
	for _, s := range registry {
		if _, dup := m[s.Type]; dup {
			panic("findings: " + s.Type + " registered twice")
		}
		m[s.Type] = s
	}
	return m
}()

// Lookup is the registered spec of a finding type.
func Lookup(findingType string) (Spec, bool) {
	s, ok := byType[findingType]
	return s, ok
}

// Specs lists every registered finding type.
func Specs() []Spec { return slices.Clone(registry) }

// TypesOf lists the registered types of a class.
func TypesOf(c Class) []string {
	var out []string
	for _, s := range registry {
		if s.Class == c {
			out = append(out, s.Type)
		}
	}
	return out
}

// LabelOf is a type's plain label, or the type itself when unregistered.
func LabelOf(findingType string) string {
	if s, ok := byType[findingType]; ok && s.Label != "" {
		return s.Label
	}
	return findingType
}
