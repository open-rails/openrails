// Package blocks is why waiting work waits: one cause, named by a key, that
// holds it until whoever owns the cause fixes it. A cause's truth stays where
// it lives (the merchant's controls, the breaker's holds, the PSP's
// credentials and sync state, the catalog's bindings, psp_customers, the
// payments and subscriptions a provider names); the work only names it
// (provider_intents.blocked_by, psp_reads.blocked_by) and polls nothing. A
// provider fact OpenRails cannot place is an orphan: a record of its cause's
// incident (Keep). Each fix path releases its cause in its own transaction
// (Release), which wakes the work and places the orphans again, and Recheck
// releases the causes that cleared by themselves or past a racing keep, at a
// cost of the open causes, not the work they hold.
package blocks

import (
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/incidents"
)

// Cause is the key of what holds waiting work: a Kind, and for a cause with
// a subject its arguments after a colon (breaker:merchant:<id>,
// psp.credentials:<psp>, price.unmapped:<psp>:<ref>).
type Cause string

// Kind is a cause's family.
type Kind string

const (
	// KindReadonly: the merchant's writes are readonly (or this database is
	// a copy of the book): every provider write waits.
	KindReadonly Kind = "merchant.readonly"
	// KindLimited: the merchant's writes are below full: the system's
	// operations no person approved wait.
	KindLimited Kind = "merchant.limited"
	// KindRebills: the merchant's rebills are held.
	KindRebills Kind = "merchant.rebills"
	// KindDestructive: the merchant's destructive actions are not armed.
	KindDestructive Kind = "merchant.destructive"
	// KindBreaker: the destructive-action breaker of a scope is tripped.
	KindBreaker Kind = "breaker"
	// KindPSPCredentials: a PSP's credentials are missing or its posture
	// refused them.
	KindPSPCredentials Kind = "psp.credentials"
	// KindPSPUnavailable: a PSP has not answered for an hour.
	KindPSPUnavailable Kind = "psp.unavailable"
	// KindPriceUnmapped: no price maps a provider price.
	KindPriceUnmapped Kind = "price.unmapped"
	// KindCustomerUnlinked: no customer is linked to a provider customer.
	KindCustomerUnlinked Kind = "customer.unlinked"
	// KindChargeUnknown: a provider event names a charge OpenRails has no
	// record of.
	KindChargeUnknown Kind = "charge.unknown"
	// KindSubscriptionUnknown: a provider event names a subscription
	// OpenRails has no record of.
	KindSubscriptionUnknown Kind = "subscription.unknown"
	// KindSolanaPlanOwner: no listed Solana cranker holds the key that owns
	// a plan (removed, or rotated away), so its pulls cannot be signed.
	KindSolanaPlanOwner Kind = "solana.plan_owner"
)

// The merchant's own controls.
const (
	MerchantReadonly    = Cause(KindReadonly)
	MerchantLimited     = Cause(KindLimited)
	MerchantRebills     = Cause(KindRebills)
	MerchantDestructive = Cause(KindDestructive)
)

// Breaker is the trip of the breaker scope scopeKey (destructive_holds).
func Breaker(scopeKey string) Cause { return with(KindBreaker, scopeKey) }

// PSPCredentials is psp's credentials.
func PSPCredentials(psp uuid.UUID) Cause { return with(KindPSPCredentials, psp.String()) }

// PSPUnavailable is psp failing to answer.
func PSPUnavailable(psp uuid.UUID) Cause { return with(KindPSPUnavailable, psp.String()) }

// PriceUnmapped is psp's price ref that no price maps.
func PriceUnmapped(psp uuid.UUID, ref string) Cause {
	return with(KindPriceUnmapped, psp.String()+":"+ref)
}

// CustomerUnlinked is psp's customer ref that no customer is linked to.
func CustomerUnlinked(psp uuid.UUID, ref string) Cause {
	return with(KindCustomerUnlinked, psp.String()+":"+ref)
}

// ChargeUnknown is psp's charge ref that OpenRails has no record of.
func ChargeUnknown(psp uuid.UUID, ref string) Cause {
	return with(KindChargeUnknown, psp.String()+":"+ref)
}

// SubscriptionUnknown is psp's subscription ref that OpenRails has no record
// of.
func SubscriptionUnknown(psp uuid.UUID, ref string) Cause {
	return with(KindSubscriptionUnknown, psp.String()+":"+ref)
}

// SolanaPlanOwner is the Solana key owning plans no listed cranker holds.
func SolanaPlanOwner(owner string) Cause { return with(KindSolanaPlanOwner, owner) }

func with(k Kind, arg string) Cause { return Cause(string(k) + ":" + arg) }

// Kind is the cause's family.
func (c Cause) Kind() Kind {
	k, _, _ := strings.Cut(string(c), ":")
	return Kind(k)
}

// arg is what follows the kind.
func (c Cause) arg() string {
	_, a, _ := strings.Cut(string(c), ":")
	return a
}

// ScopeKey is a breaker cause's scope.
func (c Cause) ScopeKey() string {
	if c.Kind() != KindBreaker {
		return ""
	}
	return c.arg()
}

// SolanaOwner is a Solana plan owner cause's key.
func (c Cause) SolanaOwner() string {
	if c.Kind() != KindSolanaPlanOwner {
		return ""
	}
	return c.arg()
}

// PSP is the PSP a PSP cause, or an orphan's, is on.
func (c Cause) PSP() (uuid.UUID, bool) {
	switch c.Kind() {
	case KindPSPCredentials, KindPSPUnavailable, KindPriceUnmapped, KindCustomerUnlinked, KindChargeUnknown, KindSubscriptionUnknown:
		id, _, _ := strings.Cut(c.arg(), ":")
		psp, err := uuid.Parse(id)
		return psp, err == nil
	}
	return uuid.Nil, false
}

// Ref is an orphan cause's provider reference: the price, customer, charge
// or subscription it names.
func (c Cause) Ref() string { return c.ref() }

func (c Cause) ref() string {
	_, ref, _ := strings.Cut(c.arg(), ":")
	return ref
}

// Everywhere reports a cause that holds every merchant's work, not one's:
// the deployment's breaker.
func (c Cause) Everywhere() bool {
	return c.Kind() == KindBreaker && strings.HasSuffix(c.ScopeKey(), "deployment")
}

// Owner is who fixes a cause.
type Owner string

const (
	// OwnerOperator: a person changes something; a cause in force with work
	// waiting raises one incident.
	OwnerOperator Owner = "operator"
	// OwnerTime: it clears by itself; Recheck releases it.
	OwnerTime Owner = "time"
)

// spec is what a kind is: who fixes it, the incident it raises while work
// waits on it, whether it is one of the merchant's controls, whose release
// also runs the merchant's due work, and whether what waits on it is orphans
// (provider facts kept as its incident's items) rather than operations and
// reads.
type spec struct {
	owner    Owner
	incident string
	label    string
	merchant bool
	orphans  bool
}

var specs = map[Kind]spec{
	KindReadonly:    {owner: OwnerOperator, incident: incidents.HoldControls, label: "the merchant's readonly writes", merchant: true},
	KindLimited:     {owner: OwnerOperator, incident: incidents.HoldControls, label: "the merchant's limited writes", merchant: true},
	KindRebills:     {owner: OwnerOperator, incident: incidents.HoldControls, label: "the merchant's rebills", merchant: true},
	KindDestructive: {owner: OwnerOperator, incident: incidents.HoldControls, label: "the merchant's destructive arming", merchant: true},
	// A trip ends by itself a day after it opened, or when a person resets
	// it; until then a person reviews it.
	KindBreaker:        {owner: OwnerOperator, incident: incidents.HoldBreaker, label: "the destructive-action breaker"},
	KindPSPCredentials: {owner: OwnerOperator, incident: incidents.HoldPSPCredentials, label: "the PSP's credentials"},
	KindPSPUnavailable: {owner: OwnerTime, label: "the PSP's availability"},
	// What waits on these is the provider facts OpenRails could not place
	// (Keep). An unknown charge or subscription is placed once it appears;
	// a person looks for it only once its race is over (RaceWindow).
	KindPriceUnmapped:       {owner: OwnerOperator, incident: incidents.OrphanUnplaced, label: "an unmapped provider price", orphans: true},
	KindCustomerUnlinked:    {owner: OwnerOperator, incident: incidents.OrphanUnplaced, label: "an unlinked provider customer", orphans: true},
	KindChargeUnknown:       {owner: OwnerOperator, incident: incidents.OrphanUnplaced, label: "an unknown provider charge", orphans: true},
	KindSubscriptionUnknown: {owner: OwnerOperator, incident: incidents.OrphanUnplaced, label: "an unknown provider subscription", orphans: true},
	KindSolanaPlanOwner:     {owner: OwnerOperator, incident: incidents.SolanaCranker, label: "the Solana cranker key that owns the plan"},
}

// Parse reads a stored cause key.
func Parse(s string) (Cause, error) {
	c := Cause(s)
	if _, ok := specs[c.Kind()]; !ok {
		return "", fmt.Errorf("unknown cause %q", s)
	}
	switch c.Kind() {
	case KindReadonly, KindLimited, KindRebills, KindDestructive:
		if strings.Contains(s, ":") {
			return "", fmt.Errorf("cause %q takes no argument", s)
		}
	case KindBreaker:
		if c.arg() == "" {
			return "", fmt.Errorf("cause %q names no breaker scope", s)
		}
	case KindSolanaPlanOwner:
		if c.arg() == "" {
			return "", fmt.Errorf("cause %q names no key", s)
		}
	default:
		if _, ok := c.PSP(); !ok {
			return "", fmt.Errorf("cause %q names no PSP", s)
		}
		if c.Orphans() && c.ref() == "" {
			return "", fmt.Errorf("cause %q names no provider reference", s)
		}
	}
	return c, nil
}

// Owner is who fixes the cause.
func (c Cause) Owner() Owner { return specs[c.Kind()].owner }

// IncidentType is the incident the cause raises while work waits on it,
// its subject the cause; empty for one no person fixes.
func (c Cause) IncidentType() string { return specs[c.Kind()].incident }

// Label names the cause in plain words.
func (c Cause) Label() string { return specs[c.Kind()].label }

// MerchantControl reports one of the merchant's own controls.
func (c Cause) MerchantControl() bool { return specs[c.Kind()].merchant }

// Orphans reports a cause what waits on is orphans: its incident's items.
func (c Cause) Orphans() bool { return specs[c.Kind()].orphans }

// IncidentTypes are the incidents causes of operations and reads raise,
// sorted.
func IncidentTypes() []string { return incidentTypes(false) }

// OrphanIncidentTypes are the incidents orphan causes raise, sorted.
func OrphanIncidentTypes() []string { return incidentTypes(true) }

func incidentTypes(orphans bool) []string {
	var out []string
	for _, s := range specs {
		if s.incident != "" && s.orphans == orphans && !slices.Contains(out, s.incident) {
			out = append(out, s.incident)
		}
	}
	slices.Sort(out)
	return out
}
