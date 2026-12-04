package rails

import (
	"errors"

	"github.com/open-rails/openrails/internal/db/models"
)

// Rail is one payment rail registered in a Registry. Concrete adapters embed
// StaticRail and implement optional capability interfaces (PostureVerifier,
// CredentialProber, CatalogReaderProvider, ImportSourceProvider,
// WebhookIngestor, OrphanEventReplayer).
type Rail interface {
	ID() models.Rail
	Descriptor() Descriptor
}

// StaticRail implements Rail and all static Layer-0 capabilities from a
// Descriptor without deployment wiring.
type StaticRail struct {
	desc Descriptor
}

// NewStaticRail wraps a Descriptor as a StaticRail.
func NewStaticRail(desc Descriptor) StaticRail {
	return StaticRail{desc: desc}
}

// StaticRailFor wraps the registered static Descriptor for rail. It panics if
// rail is unknown, because concrete adapters must correspond to a declared
// Descriptor.
func StaticRailFor(rail models.Rail) StaticRail {
	d, ok := Lookup(rail)
	if !ok {
		panic("rails: unknown rail " + string(rail))
	}
	return StaticRail{desc: d}
}

func (r StaticRail) ID() models.Rail        { return r.desc.Rail }
func (r StaticRail) Descriptor() Descriptor { return r.desc }

func (r StaticRail) AccountCredentialKey() string { return r.desc.AccountCredentialKey }

func (r StaticRail) WebhookSecretKey() string { return r.desc.WebhookSecretKey }

func (r StaticRail) PreviousWebhookSecretKey() string {
	if r.desc.WebhookSecretKey == "" {
		return ""
	}
	return r.desc.WebhookSecretKey + "_previous"
}

func (r StaticRail) BrowserProfile() (BrowserProfile, bool) {
	if r.desc.BrowserProfile == nil {
		return BrowserProfile{}, false
	}
	return *r.desc.BrowserProfile, true
}

func (r StaticRail) NormalizeRef(ref string) string {
	if r.desc.NormalizeRef != nil {
		return r.desc.NormalizeRef(ref)
	}
	return ref
}

func (r StaticRail) ValidateCredentialValue(key, value string) error {
	if value == "" {
		return errors.New("empty")
	}
	if r.desc.ValidateCredential != nil {
		return r.desc.ValidateCredential(key, value)
	}
	return nil
}

var (
	_ Rail                    = StaticRail{}
	_ CredentialFingerprinter = StaticRail{}
	_ WebhookOverlapMatcher   = StaticRail{}
	_ BrowserProfileProvider  = StaticRail{}
	_ RefNormalizer           = StaticRail{}
	_ CredentialValidator     = StaticRail{}
)
