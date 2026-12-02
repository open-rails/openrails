// Package blocks is why waiting work waits: one cause, named by a key, that
// holds it until whoever owns the cause fixes it. A cause's truth stays where
// it lives (the merchant's controls, the breaker's holds, the PSP's
// credentials and sync state, the catalog's bindings, psp_customers); the
// work only names it (provider_intents.blocked_by) and polls nothing. Each
// fix path releases its cause in its own transaction (Release), and Recheck
// releases the causes that cleared by themselves, at a cost of the open
// causes, not the work they hold.
package blocks

import (
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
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

// PSP is the PSP a PSP, price or customer cause is on.
func (c Cause) PSP() (uuid.UUID, bool) {
	switch c.Kind() {
	case KindPSPCredentials, KindPSPUnavailable, KindPriceUnmapped, KindCustomerUnlinked:
		id, _, _ := strings.Cut(c.arg(), ":")
		psp, err := uuid.Parse(id)
		return psp, err == nil
	}
	return uuid.Nil, false
}

// ref is a price or customer cause's provider reference.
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
	// waiting raises one finding.
	OwnerOperator Owner = "operator"
	// OwnerTime: it clears by itself; Recheck releases it.
	OwnerTime Owner = "time"
)

// spec is what a kind is: who fixes it, the finding it raises while work
// waits on it, and whether it is one of the merchant's controls, whose
// release also runs the merchant's due work.
type spec struct {
	owner    Owner
	finding  string
	label    string
	merchant bool
}

var specs = map[Kind]spec{
	KindReadonly:    {owner: OwnerOperator, finding: "life.block.writes", label: "the merchant's readonly writes", merchant: true},
	KindLimited:     {owner: OwnerOperator, finding: "life.block.writes", label: "the merchant's limited writes", merchant: true},
	KindRebills:     {owner: OwnerOperator, finding: "life.block.rebills", label: "the merchant's rebills", merchant: true},
	KindDestructive: {owner: OwnerOperator, finding: "life.block.destructive", label: "the merchant's destructive arming", merchant: true},
	// A trip ends by itself a day after it opened, or when a person resets
	// it; until then a person reviews it.
	KindBreaker:        {owner: OwnerOperator, finding: "life.block.breaker", label: "the destructive-action breaker"},
	KindPSPCredentials: {owner: OwnerOperator, finding: "life.block.psp_credentials", label: "the PSP's credentials"},
	KindPSPUnavailable: {owner: OwnerTime, label: "the PSP's availability"},
	// Nothing waits on these yet: their work is the provider facts an import
	// or a read could not place.
	KindPriceUnmapped:    {owner: OwnerOperator, label: "an unmapped provider price"},
	KindCustomerUnlinked: {owner: OwnerOperator, label: "an unlinked provider customer"},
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
	default:
		if _, ok := c.PSP(); !ok {
			return "", fmt.Errorf("cause %q names no PSP", s)
		}
		if (c.Kind() == KindPriceUnmapped || c.Kind() == KindCustomerUnlinked) && c.ref() == "" {
			return "", fmt.Errorf("cause %q names no provider reference", s)
		}
	}
	return c, nil
}

// Owner is who fixes the cause.
func (c Cause) Owner() Owner { return specs[c.Kind()].owner }

// FindingType is the finding the cause raises while work waits on it; empty
// for one no person fixes.
func (c Cause) FindingType() string { return specs[c.Kind()].finding }

// Label names the cause in plain words.
func (c Cause) Label() string { return specs[c.Kind()].label }

// MerchantControl reports one of the merchant's own controls.
func (c Cause) MerchantControl() bool { return specs[c.Kind()].merchant }

// FindingTypes are the findings causes raise, sorted.
func FindingTypes() []string {
	var out []string
	for _, s := range specs {
		if s.finding != "" && !slices.Contains(out, s.finding) {
			out = append(out, s.finding)
		}
	}
	slices.Sort(out)
	return out
}
