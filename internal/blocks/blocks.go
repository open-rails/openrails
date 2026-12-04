// Package blocks is the provider facts OpenRails cannot place: an orphan is
// kept as an item of its cause's incident (Keep) until the cause is fixed. A
// cause's truth stays where it lives (the catalog's bindings, psp_customers,
// the payments and subscriptions a provider names); each fix path releases
// its cause in its own transaction (ReleaseOrphans), which places its orphans
// again, and PlaceOrphans places those of the causes that cleared by
// themselves or past a racing keep, at a cost of the open causes.
//
// Work a hold stops (a merchant's control, a breaker trip, a PSP's
// credentials) is internal/holds'.
package blocks

import (
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/incidents"
)

// Cause is the key of what keeps orphans unplaced: a Kind, its PSP and the
// provider reference it names (price.unmapped:<psp>:<ref>).
type Cause string

// Kind is a cause's family.
type Kind string

const (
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
)

// PriceUnmapped is psp's price ref that no price maps.
func PriceUnmapped(psp uuid.UUID, ref string) Cause {
	return with(KindPriceUnmapped, psp, ref)
}

// CustomerUnlinked is psp's customer ref that no customer is linked to.
func CustomerUnlinked(psp uuid.UUID, ref string) Cause {
	return with(KindCustomerUnlinked, psp, ref)
}

// ChargeUnknown is psp's charge ref that OpenRails has no record of.
func ChargeUnknown(psp uuid.UUID, ref string) Cause {
	return with(KindChargeUnknown, psp, ref)
}

// SubscriptionUnknown is psp's subscription ref that OpenRails has no record
// of.
func SubscriptionUnknown(psp uuid.UUID, ref string) Cause {
	return with(KindSubscriptionUnknown, psp, ref)
}

func with(k Kind, psp uuid.UUID, ref string) Cause {
	return Cause(string(k) + ":" + psp.String() + ":" + ref)
}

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

// PSP is the PSP the cause is on.
func (c Cause) PSP() (uuid.UUID, bool) {
	id, _, _ := strings.Cut(c.arg(), ":")
	psp, err := uuid.Parse(id)
	return psp, err == nil
}

// Ref is the cause's provider reference: the price, customer, charge or
// subscription it names.
func (c Cause) Ref() string { return c.ref() }

func (c Cause) ref() string {
	_, ref, _ := strings.Cut(c.arg(), ":")
	return ref
}

// labels name each kind in plain words.
var labels = map[Kind]string{
	KindPriceUnmapped:       "an unmapped provider price",
	KindCustomerUnlinked:    "an unlinked provider customer",
	KindChargeUnknown:       "an unknown provider charge",
	KindSubscriptionUnknown: "an unknown provider subscription",
}

// Parse reads a stored cause key.
func Parse(s string) (Cause, error) {
	c := Cause(s)
	if _, ok := labels[c.Kind()]; !ok {
		return "", fmt.Errorf("unknown cause %q", s)
	}
	if _, ok := c.PSP(); !ok {
		return "", fmt.Errorf("cause %q names no PSP", s)
	}
	if c.ref() == "" {
		return "", fmt.Errorf("cause %q names no provider reference", s)
	}
	return c, nil
}

// IncidentType is the incident whose items the cause's orphans are.
func (c Cause) IncidentType() string { return incidents.OrphanUnplaced }

// Label names the cause in plain words.
func (c Cause) Label() string { return labels[c.Kind()] }

// OrphanIncidentTypes are the incidents orphan causes raise.
func OrphanIncidentTypes() []string { return []string{incidents.OrphanUnplaced} }

// Remedy is what fixes cause, in plain words.
func Remedy(cause Cause) string {
	switch cause.Kind() {
	case KindPriceUnmapped:
		return fmt.Sprintf("Provider price %s maps to no price, so what bills it cannot land: map it with a provider price and they land, or dismiss this incident if it is not ours.", cause.ref())
	case KindCustomerUnlinked:
		return fmt.Sprintf("Provider customer %s is linked to no customer, so what bills it cannot land: link it (a PSP import's link, or the customer's checkout) and they land.", cause.ref())
	case KindChargeUnknown:
		return fmt.Sprintf("The provider reported events on charge %s, which OpenRails has no record of: they apply once it is recorded. Find where it was taken; nothing was refunded, ended or blocked.", cause.ref())
	}
	return fmt.Sprintf("The provider reported events on subscription %s, which OpenRails has no record of: they apply once it lands. Find where it was taken; nothing was refunded, ended or blocked.", cause.ref())
}
