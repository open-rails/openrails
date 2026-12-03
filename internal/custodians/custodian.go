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

// Custodian is one kind of card vault: which PSPs may charge a card it holds,
// how a charge presents it, which operation erases it and whether it must be
// asked for reissues. Of answers for a card's custodian kind; the operations
// themselves are the ones it names.
type Custodian interface {
	Kind() string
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

// Of is the custodian of kind.
func Of(kind string) (Custodian, bool) {
	c, ok := kinds[Normalize(kind)]
	return c, ok
}

var kinds = map[string]Custodian{
	models.CustodianNMI:         pspVault{rail: models.RailNMI, delete: DeleteNMIVault},
	models.CustodianStripe:      pspVault{rail: models.RailStripe},
	models.CustodianBasisTheory: basisTheory{kind: models.CustodianBasisTheory},
	models.CustodianPlatform:    basisTheory{kind: models.CustodianPlatform},
	models.CustodianHyperSwitch: hyperSwitch{},
}

// pspVault is a PSP's own vault: NMI's customer vault or a Stripe account's
// customers. Its cards never leave the PSP.
type pspVault struct {
	rail   models.Rail
	delete string
}

func (v pspVault) Kind() string                  { return string(v.rail) }
func (pspVault) Bound() bool                     { return true }
func (v pspVault) Reaches(rail models.Rail) bool { return rail == v.rail }
func (pspVault) Protocol() Protocol              { return ProtocolPSP }
func (v pspVault) DeleteOperation() string       { return v.delete }
func (pspVault) AsksForUpdates() bool            { return false }

// basisTheory is a Basis Theory tenant: the merchant's own or its partition of
// the deployment's platform vault.
type basisTheory struct{ kind string }

func (b basisTheory) Kind() string { return b.kind }
func (basisTheory) Bound() bool    { return false }
func (basisTheory) Reaches(rail models.Rail) bool {
	return registry[models.CustodianBasisTheory].SupportsRail(rail)
}
func (basisTheory) Protocol() Protocol      { return ProtocolBasisTheory }
func (basisTheory) DeleteOperation() string { return DeletePlatformMethod }
func (basisTheory) AsksForUpdates() bool    { return true }

type hyperSwitch struct{}

func (hyperSwitch) Kind() string { return models.CustodianHyperSwitch }
func (hyperSwitch) Bound() bool  { return false }
func (hyperSwitch) Reaches(rail models.Rail) bool {
	return registry[models.CustodianHyperSwitch].SupportsRail(rail)
}
func (hyperSwitch) Protocol() Protocol      { return ProtocolHyperSwitch }
func (hyperSwitch) DeleteOperation() string { return DeleteHyperSwitchMethod }
func (hyperSwitch) AsksForUpdates() bool    { return false }

// ProtocolOf is kind's protocol; "" for an unknown kind.
func ProtocolOf(kind string) Protocol {
	if c, ok := Of(kind); ok {
		return c.Protocol()
	}
	return ""
}
