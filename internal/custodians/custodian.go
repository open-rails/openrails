package custodians

import "github.com/open-rails/openrails/internal/db/models"

// DeleteMethod is the removal operation (provider_intents.intent_type), persisted.
const DeleteMethod = "method_delete"

// CaptureMode describes how a browser captures a card into this custodian.
type CaptureMode string

const (
	// CaptureNone: cards are captured through the PSP's native flow rather than
	// a third-party custodian capture flow.
	CaptureNone CaptureMode = ""
	// CaptureTokenIntent: the browser tokenizes into a short-lived token intent
	// which the server inspects, verifies, and converts into a durable token.
	CaptureTokenIntent CaptureMode = "token_intent"
	// CaptureSession: the server opens a stateful capture session and confirms
	// the resulting payment method handle against that session.
	CaptureSession CaptureMode = "session"
)

// Adapter is one kind of card vault: which PSPs may charge a card it holds,
// which operation erases it, whether it must be asked for reissues, and its
// full Descriptor. Concrete adapters under internal/custodians/<kind> embed
// StaticAdapter and may implement additional capabilities such as webhook
// ingestion, proxy charging, card capture, or account updating.
type Adapter interface {
	Kind() string
	Descriptor() Descriptor
	// Bound reports a PSP's own vault: only the PSP it is bound to charges
	// its cards.
	Bound() bool
	// Reaches reports whether a PSP on rail can charge a card it holds.
	Reaches(rail models.Rail) bool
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
func (a StaticAdapter) DeleteOperation() string       { return a.desc.DeleteOperation }
func (a StaticAdapter) AsksForUpdates() bool          { return a.desc.AsksForUpdates }

var _ Adapter = StaticAdapter{}

// Of is the custodian of kind across all known custodian kinds (both PSP vaults
// and neutral vaults).
func Of(kind string) (Custodian, bool) {
	return DefaultStatic().Lookup(kind)
}
