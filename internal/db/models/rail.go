package models

// Rail is a payment GATEWAY integration OpenRails codes against. There is one
// adapter per rail under internal/integrations/<rail>. A rail hosts 1..N
// credentialed PSPs (billing.psps); e.g. "nmi-primary"
// and "nmi-backup" are PSP NAMES on rail "nmi", not rails themselves.
type Rail string

const (
	RailNMI    Rail = "nmi"    // Card payments via the NMI gateway (PSPs: nmi-primary, nmi-backup, …)
	RailCCBill Rail = "ccbill" // CCBill gateway (self-contained)
	RailSolana Rail = "solana" // Solana crypto payments (self-contained)
	RailStripe Rail = "stripe" // Stripe gateway (subscriptions + one-time)
)

// EventSource is who sent an inbound provider event: usually a rail, but a
// custodian (Basis Theory token lifecycle) sends its own. Rail and custodian
// names are disjoint; the type keeps the two axes from being interchanged.
type EventSource string

// EventSource returns the rail as an inbound-event source.
func (r Rail) EventSource() EventSource { return EventSource(r) }

// EventSourceBasisTheory: the custodian, not the NMI rail it proxies into.
const EventSourceBasisTheory EventSource = EventSource(CustodianBasisTheory)

// Channel is how a payment's money arrived: through a PSP on a rail, or
// recorded by the merchant with no provider (cash, bank transfer). A manual
// payment has no rail and no PSP.
type Channel string

const (
	ChannelRail   Channel = "rail"
	ChannelManual Channel = "manual"
)
