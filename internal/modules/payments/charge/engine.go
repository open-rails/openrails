package charge

import (
	"errors"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
)

// ValidateEngineInstrument checks an accepted engine operation's execution
// binding. A card's custody selects its transport, never its schedule owner.
// Admission separately validates that the saved row and account are usable.
func ValidateEngineInstrument(rail string, instrument FrozenInstrument, binding *HyperSwitchBinding) error {
	if err := instrument.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(instrument.RailMethodRef) == "" {
		return errors.New("engine collection requires an exact saved method")
	}
	protocol := custodians.ProtocolOf(instrument.Custodian)
	if protocol != custodians.ProtocolBasisTheory && strings.TrimSpace(instrument.RailCustomerRef) == "" {
		return errors.New("engine collection requires an exact saved customer")
	}
	switch protocol {
	case custodians.ProtocolPSP:
		if binding != nil || instrument.Custodian != rail || (rail != string(models.RailNMI) && rail != string(models.RailStripe)) {
			return errors.New("engine collection has an unsupported provider instrument")
		}
	case custodians.ProtocolHyperSwitch:
		if rail != string(models.RailNMI) || binding == nil {
			return errors.New("engine collection requires its accepted HyperSwitch binding")
		}
		return binding.Validate()
	case custodians.ProtocolBasisTheory:
		if rail != string(models.RailNMI) || binding != nil || instrument.RailCustomerRef != "" {
			return errors.New("platform engine collection requires an NMI proxy token")
		}
	default:
		return errors.New("custodian has no qualified engine collection transport")
	}
	return nil
}

// ErrNoRecurringMandate: a renewal needs its subscription's active recurring
// mandate with references.
var ErrNoRecurringMandate = fmt.Errorf("engine renewal requires an active recurring mandate: %w", ErrAgreementRequired)

// ValidateRenewalMandate checks a frozen renewal cites its recurring mandate.
func ValidateRenewalMandate(instrument FrozenInstrument) error {
	if m := instrument.Mandate; m == nil || m.Kind != AgreementRecurring || strings.TrimSpace(m.InitialTransactionID) == "" {
		return ErrNoRecurringMandate
	}
	return nil
}
