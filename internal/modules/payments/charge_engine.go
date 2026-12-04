package payments

import (
	"errors"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
)

// ValidateEngineInstrument checks an accepted engine operation's execution
// binding. A card's custody selects its transport, never its schedule owner.
// Admission separately validates that the saved row and account are usable.
func ValidateEngineInstrument(rail string, instrument FrozenInstrument, binding custodians.FrozenBinding) error {
	return ValidateEngineInstrumentWith(nil, rail, instrument, binding)
}

// ValidateEngineInstrumentWith checks an accepted engine operation's execution
// binding against the registered custodians in reg (defaulting when reg is nil).
func ValidateEngineInstrumentWith(reg *custodians.Registry, rail string, instrument FrozenInstrument, binding custodians.FrozenBinding) error {
	r := custodiansOrDefault(reg)
	if err := instrument.ValidateWith(r); err != nil {
		return err
	}
	if strings.TrimSpace(instrument.RailMethodRef) == "" {
		return errors.New("engine collection requires an exact saved method")
	}
	adapter, ok := r.Lookup(instrument.Custodian)
	if !ok {
		return errors.New("custodian has no qualified engine collection transport")
	}
	if !adapter.Reaches(models.Rail(rail)) {
		return errors.New("engine collection has an unsupported provider instrument")
	}
	desc := adapter.Descriptor()
	if desc.RequiresCustomerRef && strings.TrimSpace(instrument.RailCustomerRef) == "" {
		return errors.New("engine collection requires an exact saved customer")
	}
	if err := ValidateCustodianBinding(reg, instrument.Custodian, binding); err != nil {
		return err
	}
	if desc.Bound {
		if instrument.Custodian != rail || (rail != string(models.RailNMI) && rail != string(models.RailStripe)) {
			return errors.New("engine collection has an unsupported provider instrument")
		}
		return nil
	}
	if desc.CaptureMode == custodians.CaptureNone {
		return errors.New("custodian has no qualified engine collection transport")
	}
	if !desc.RequiresCustomerRef && instrument.RailCustomerRef != "" {
		return errors.New("platform engine collection requires an NMI proxy token")
	}
	return nil
}

// ErrNoRecurringMandate: a renewal needs its subscription's active recurring
// mandate with references.
var ErrNoRecurringMandate = fmt.Errorf("engine renewal requires an active recurring mandate: %w", ErrAgreementRequired)

// ValidateRenewalMandate checks a frozen renewal cites its recurring mandate.
func ValidateRenewalMandate(instrument FrozenInstrument) error {
	if m := instrument.Mandate; m == nil || m.Kind != charge.AgreementRecurring || strings.TrimSpace(m.InitialTransactionID) == "" {
		return ErrNoRecurringMandate
	}
	return nil
}
