package custodians

import "github.com/open-rails/openrails/internal/db/models"

// Removal operations (provider_intents.intent_type), persisted: never renamed.
const (
	DeleteNMIVault          = "nmi_vault_delete"
	DeletePlatformMethod    = "platform_method_delete"
	DeleteHyperSwitchMethod = "hyperswitch_method_delete"
)

// Protocol is how a charge presents a card its custodian holds.
type Protocol string

const (
	// ProtocolPSP: the PSP charges the credential its own vault stores.
	ProtocolPSP Protocol = "psp"
	// ProtocolBasisTheory: Basis Theory's proxy detokenizes the card into the
	// gateway (a basis_theory or platform vault).
	ProtocolBasisTheory Protocol = "basis_theory"
	// ProtocolHyperSwitch: HyperSwitch charges its stored method through the
	// gateway.
	ProtocolHyperSwitch Protocol = "hyperswitch"
)

// Adapter is one kind of card vault: which PSPs may charge a card it holds,
// how a charge presents it, which operation erases it, whether it must be
// asked for reissues, and its full Descriptor. Concrete adapters under
// internal/custodians/<kind> embed StaticAdapter and may implement additional
// capabilities such as webhook ingestion.
type Adapter interface {
	Kind() string
	Descriptor() Descriptor
	// Bound reports a PSP's own vault: only the PSP it is bound to charges
	// its cards.
	Bound() bool
	// Reaches reports whether a PSP on rail can charge a card it holds.
	Reaches(rail models.Rail) bool
	Protocol() Protocol
	// DeleteOperation is the request-only operation that erases a card from
	// it; "" where OpenRails erases none.
	DeleteOperation() string
	// AsksForUpdates reports a vault that must be asked whether a card was
	// reissued; every other updates its cards in place.
	AsksForUpdates() bool
}

// Custodian aliases Adapter for callers that speak in vault terms.
type Custodian = Adapter

// StaticAdapter implements Adapter purely from a Descriptor.
type StaticAdapter struct {
	desc Descriptor
}

// NewStaticAdapter wraps a Descriptor as a StaticAdapter.
func NewStaticAdapter(desc Descriptor) StaticAdapter {
	return StaticAdapter{desc: desc}
}

// StaticAdapterFor wraps the registered static Descriptor for kind. It panics
// if kind is unknown.
func StaticAdapterFor(kind string) StaticAdapter {
	d, ok := DescriptorOf(kind)
	if !ok {
		panic("custodians: unknown custodian kind " + kind)
	}
	return StaticAdapter{desc: d}
}

func (a StaticAdapter) Kind() string                  { return a.desc.Kind }
func (a StaticAdapter) Descriptor() Descriptor        { return a.desc }
func (a StaticAdapter) Bound() bool                   { return a.desc.Bound }
func (a StaticAdapter) Reaches(rail models.Rail) bool { return a.desc.SupportsRail(rail) }
func (a StaticAdapter) Protocol() Protocol            { return a.desc.Protocol }
func (a StaticAdapter) DeleteOperation() string       { return a.desc.DeleteOperation }
func (a StaticAdapter) AsksForUpdates() bool          { return a.desc.AsksForUpdates }

var _ Adapter = StaticAdapter{}

// Of is the custodian of kind across all known custodian kinds (both PSP vaults
// and neutral vaults).
func Of(kind string) (Custodian, bool) {
	return DefaultStatic().Lookup(kind)
}

// ProtocolOf is kind's protocol; "" for an unknown kind.
func ProtocolOf(kind string) Protocol {
	if c, ok := Of(kind); ok {
		return c.Protocol()
	}
	return ""
}
