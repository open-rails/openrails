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
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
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

// Audience is who an incident type is for: whoever can act on it, a
// merchant's operators or the deployment's.
type Audience string

const (
	// AudienceMerchant: the merchant acts on it; its staff read and work it,
	// its operators are told and its event stream records it.
	AudienceMerchant Audience = "merchant"
	// AudienceOps: only the deployment can act on it, even when it is a
	// merchant's: only root callers read or work it, the deployment's
	// operators are told, and no merchant event records it.
	AudienceOps Audience = "ops"
)

// Valid reports a known audience.
func (a Audience) Valid() bool { return a == AudienceMerchant || a == AudienceOps }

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

// Action is a change a person may approve on an incident: "Do X? or
// dismiss". Approving one re-checks what the incident states (re-reading the
// PSP where it acts on one) and refuses when the facts moved, runs its
// provider work through provider_intents, records who approved it on each
// item, and clears the item once that work completes.
type Action string

const (
	// ActionAdoptOrRevive matches local state to what the provider reports:
	// revives a locally ended still-billing subscription, adopts an unlinked
	// provider schedule, ends a subscription the provider ended/paused/omitted,
	// or accepts the provider schedule's recurring terms.
	ActionAdoptOrRevive Action = "adopt_or_revive"
	// ActionRefundCharge refunds an item's charge: its payment, the amount
	// the item names or the whole charge.
	ActionRefundCharge Action = "refund_charge"
	// ActionCancelAndRefund cancels an item's duplicate subscription (its
	// provider schedule stops) and refunds what it charged since the
	// subscription kept began.
	ActionCancelAndRefund Action = "cancel_and_refund"
	// ActionCancelProviderSchedule stops the provider schedule of an item's
	// ended subscription, or cancels a duplicate subscription without refunding.
	ActionCancelProviderSchedule Action = "cancel_provider_schedule"
	// ActionCreditAndTakeover cancels an item's duplicate subscription, takes
	// over the kept NMI schedule to engine billing if needed, issues a prepaid
	// fiat credit grant for the full overlap overpayment, and notifies the
	// customer.
	ActionCreditAndTakeover Action = "credit_and_takeover"
	// ActionRevokeAccess ends the access an item names: a product access
	// window (as of a time it names), or what its subscription grants.
	ActionRevokeAccess Action = "revoke_access"
	// ActionGrantAccess grants the product an item names free.
	ActionGrantAccess Action = "grant_access"
	// ActionCancelOperation cancels the provider operations the items name
	// that never reached their provider.
	ActionCancelOperation Action = "cancel_operation"
	// ActionChargeFromNow passes over a stalled engine renewal's periods
	// unbilled and collects the renewal from now through the normal path.
	ActionChargeFromNow Action = "charge_from_now"
	// ActionEndSubscription ends a subscription locally: as a merchant cancel
	// when its renewal stalled (renewal.stalled), or as provider_ended
	// when its provider reports it is not on this account (drift.wrong_account).
	ActionEndSubscription Action = "end_subscription"
	// ActionSoftDeleteSubscription soft-deletes a zero-payment subscription
	// (deleted_at = now) and revokes its stale access; refused when the
	// subscription has recorded payments.
	ActionSoftDeleteSubscription Action = "soft_delete_subscription"
	// ActionReleaseHeld makes the system operations a hold holds (those
	// named, else all) the approver's requests: what holds only the system's
	// work then lets them run.
	ActionReleaseHeld Action = "release_held"
	// ActionDiscardHeld cancels the operations a hold holds (those named,
	// else all) that never reached their provider.
	ActionDiscardHeld Action = "discard_held"
	// ActionConfirmSale settles an unresolved NMI card sale from the
	// transaction a person names, read back at NMI and matched to the sale.
	ActionConfirmSale Action = "confirm_sale"
	// ActionReleaseSale releases an unresolved NMI card sale as a person
	// attests nothing was charged: NMI's order search must show no sale, or
	// its definitive decline.
	ActionReleaseSale Action = "release_sale"
)

// Target is what an action acts on.
type Target int

const (
	// OnItems: the incident's items it names, or its one open item.
	OnItems Target = iota
	// OnOperations: the operations its hold holds, those named or every one.
	OnOperations
)

// ActionSpec is what approving an action needs, besides the incident
// route's own permission, and what it acts on.
type ActionSpec struct {
	Merchant billing.Permission
	Root     billing.Permission
	On       Target
}

var actionSpecs = map[Action]ActionSpec{
	ActionAdoptOrRevive:          {billing.MerchantCustomerManage, billing.RootCustomerManage, OnItems},
	ActionRefundCharge:           {billing.MerchantCustomerManage, billing.RootCustomerManage, OnItems},
	ActionCancelAndRefund:        {billing.MerchantCustomerManage, billing.RootCustomerManage, OnItems},
	ActionCancelProviderSchedule: {billing.MerchantCustomerManage, billing.RootCustomerManage, OnItems},
	ActionCreditAndTakeover:      {billing.MerchantCustomerManage, billing.RootCustomerManage, OnItems},
	ActionRevokeAccess:           {billing.MerchantCustomerManage, billing.RootCustomerManage, OnItems},
	ActionGrantAccess:            {billing.MerchantCustomerManage, billing.RootCustomerManage, OnItems},
	ActionCancelOperation:        {billing.MerchantPendingActionsManage, billing.RootPendingActionsManage, OnItems},
	ActionChargeFromNow:          {billing.MerchantCustomerManage, billing.RootCustomerManage, OnItems},
	ActionEndSubscription:        {billing.MerchantCustomerManage, billing.RootCustomerManage, OnItems},
	ActionSoftDeleteSubscription: {billing.MerchantCustomerManage, billing.RootCustomerManage, OnItems},
	ActionReleaseHeld:            {billing.MerchantPendingActionsManage, billing.RootPendingActionsManage, OnOperations},
	ActionDiscardHeld:            {billing.MerchantPendingActionsManage, billing.RootPendingActionsManage, OnOperations},
	ActionConfirmSale:            {billing.MerchantCustomerManage, billing.RootCustomerManage, OnItems},
	ActionReleaseSale:            {billing.MerchantCustomerManage, billing.RootCustomerManage, OnItems},
}

// IsRenewalRecovery reports whether a decides a stalled renewal.
func (a Action) IsRenewalRecovery() bool {
	return a == ActionChargeFromNow || a == ActionEndSubscription
}

// Spec is action's spec; false for an unknown action.
func Spec(action Action) (ActionSpec, bool) {
	s, ok := actionSpecs[action]
	return s, ok
}

// Offers reports whether a type offers action for subject.
func (t Type) Offers(action Action, subject string) bool {
	if t.Name == RenewalStalled && subject == RenewalHeld && action.IsRenewalRecovery() {
		return false
	}
	if (action == ActionConfirmSale || action == ActionReleaseSale) && subject != OperationSale {
		return false
	}
	return slices.Contains(t.Actions, action)
}

// Type is what an incident type is.
type Type struct {
	Name     string
	Label    string
	Severity Severity
	Audience Audience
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
	// Actions are what a person may approve on it.
	Actions []Action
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
		if !t.Severity.Valid() || !t.Audience.Valid() || t.Label == "" || t.Fix == "" || t.Resolver == "" {
			panic("incidents: " + t.Name + " needs a severity, audience, label, fix and resolver")
		}
		for _, a := range t.Actions {
			if _, ok := actionSpecs[a]; !ok {
				panic("incidents: " + t.Name + " offers unknown action " + string(a))
			}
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

// OpsTypes lists every registered type whose audience is AudienceOps.
func OpsTypes() []string {
	var out []string
	for _, t := range registry {
		if t.Audience == AudienceOps {
			out = append(out, t.Name)
		}
	}
	return out
}

// IsOps reports whether name is a registered type with AudienceOps.
func IsOps(name string) bool {
	t, ok := byName[name]
	return ok && t.Audience == AudienceOps
}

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

// Label is a type's label, or its name when unregistered.
func Label(name string) string {
	if t, ok := byName[name]; ok {
		return t.Label
	}
	return name
}

// DiscardedRenewalKey identifies the unpaid period within the merchant's incident.
func DiscardedRenewalKey(subscription uuid.UUID, due time.Time) string {
	return subscription.String() + ":" + due.UTC().Format(time.RFC3339Nano)
}
