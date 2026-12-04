package charge

import (
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

// FrozenInstrument is the saved method as its collection operation froze
// it at enqueue: the account the charge settles through and how the card is
// addressed there. A charge is submitted only while the method still matches
// it, and every receipt is judged against it, never the method's current row.
type FrozenInstrument struct {
	PSPID           uuid.UUID `json:"psp_id"`
	Custodian       string    `json:"custodian"`
	CustodianID     uuid.UUID `json:"custodian_id"`
	RailCustomerRef string    `json:"rail_customer_ref"`
	RailMethodRef   string    `json:"rail_method_ref"`
	// Mandate is the lineage the charge cites, as admission found it; nil
	// when the charge is its agreement's storing transaction.
	Mandate *Mandate `json:"mandate,omitempty"`
}

// ErrInstrumentChanged: the payment method no longer matches the
// instrument its operation froze. Raised before any provider traffic.
var ErrInstrumentChanged = errors.New("payment method no longer matches the operation's frozen instrument")

// ErrNotDispatched proves this call refused before attempting a provider write.
// It says nothing about any earlier call or durable submission marker.
var ErrNotDispatched = errors.New("charge refused before provider dispatch")

// FreezeInstrument freezes a saved method's instrument for a charge through
// psp: the PSP whose own vault holds the card, or the one routing picked for
// a neutral vault's card.
func FreezeInstrument(method gen.BillingPaymentMethod, psp uuid.UUID) FrozenInstrument {
	return FrozenInstrument{
		PSPID: psp, Custodian: method.Custodian, CustodianID: method.CustodianID,
		RailCustomerRef: normalize.FromPtr(method.RailCustomerRef), RailMethodRef: normalize.FromPtr(method.RailMethodRef),
	}
}

// FreezeCustody freezes who holds a saved method and how it is addressed
// there, for an operation on the instrument itself (a delete) that no PSP
// takes.
func FreezeCustody(method gen.BillingPaymentMethod) FrozenInstrument {
	return FreezeInstrument(method, uuid.Nil)
}

// ValidateCustody checks a frozen instrument's custody alone.
func (i FrozenInstrument) ValidateCustody() error {
	return i.ValidateCustodyWith(nil)
}

// ValidateCustodyWith checks a frozen instrument's custody against reg
// (falling back to the built-in custodians when reg is nil).
func (i FrozenInstrument) ValidateCustodyWith(reg *custodians.Registry) error {
	if _, ok := custodiansOrStatic(reg).Lookup(i.Custodian); !ok || i.CustodianID == uuid.Nil {
		return fmt.Errorf("frozen instrument custody %q is incomplete", i.Custodian)
	}
	return nil
}

func (i FrozenInstrument) Validate() error {
	return i.ValidateWith(nil)
}

// ValidateWith checks a frozen instrument against reg (falling back to the
// built-in custodians when reg is nil).
func (i FrozenInstrument) ValidateWith(reg *custodians.Registry) error {
	if i.PSPID == uuid.Nil {
		return errors.New("frozen instrument names no provider account")
	}
	return i.ValidateCustodyWith(reg)
}

// Proxied reports whether the frozen charge addressed the card through a
// neutral vault's proxy, so the gateway holds no vault for it.
func (i FrozenInstrument) Proxied() bool { return Proxied(i.Custodian) }

// Matches checks the method still has the custody the operation froze. The
// mandate it cites is rechecked against its own row (mandates.Recheck).
func (i FrozenInstrument) Matches(method gen.BillingPaymentMethod) error {
	cur := FreezeInstrument(method, i.PSPID)
	heldElsewhere := method.PspID != nil && *method.PspID != i.PSPID
	if heldElsewhere || cur.Custodian != i.Custodian || cur.CustodianID != i.CustodianID ||
		cur.RailCustomerRef != i.RailCustomerRef || cur.RailMethodRef != i.RailMethodRef {
		return fmt.Errorf("%w: payment method %s", ErrInstrumentChanged, method.ID)
	}
	return nil
}

// Cites is the flow of a charge citing the frozen mandate: a storing
// transaction of agreement a when none was frozen.
func (i FrozenInstrument) Cites(initiator Initiator, a Agreement) Context {
	return Context{Initiator: initiator, Agreement: a, Cites: i.Mandate}
}
