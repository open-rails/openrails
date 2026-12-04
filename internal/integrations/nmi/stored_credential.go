package nmi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/presence"
)

// StoredCredential carries NMI's credential-on-file (CIT/MIT) wire fields, as
// the NMI portal's "Credential on File Information" documents them:
//
//	initiated_by                customer | merchant
//	stored_credential_indicator stored | used   (singular "credential")
//	initial_transaction_id      NMI's transactionid of the sequence's initial
//	                            CIT (NMI maps it to the network id), never a raw NTID
//	billing_method              recurring, on recurring-agreement charges only
//
// The portal's canonical combinations:
//
//	recurring initial CIT:  billing_method=recurring initiated_by=customer stored_credential_indicator=stored
//	recurring MIT:          billing_method=recurring initiated_by=merchant stored_credential_indicator=used initial_transaction_id=…
//	unscheduled initial CIT:                         initiated_by=customer stored_credential_indicator=stored
//	unscheduled CIT reuse:                           initiated_by=customer stored_credential_indicator=used
//	unscheduled MIT:                                 initiated_by=merchant stored_credential_indicator=used initial_transaction_id=…
//
// References do not cross agreement types.
type StoredCredential struct {
	InitiatedBy          string // "customer" | "merchant"
	Indicator            string // "stored" | "used"
	InitialTransactionID string // "" only on the initial customer-present transaction
	// Recurring: stamp billing_method=recurring (recurring-agreement charge).
	// False = unscheduled credential-on-file: no billing_method on the wire.
	Recurring bool
}

// StoredCredential wire values.
const (
	InitiatedByCustomer = "customer"
	InitiatedByMerchant = "merchant"
	IndicatorStored     = "stored"
	IndicatorUsed       = "used"
)

// Validate rejects absent or malformed CIT/MIT field combinations. Lanes that
// always run on a stored credential (schedules, rebills, verifications) refuse
// nil. Exported for sibling rails composing the same form.
func (sc *StoredCredential) Validate() error {
	if sc == nil {
		return errors.New("stored credential indicators are required")
	}
	if sc.InitiatedBy != InitiatedByCustomer && sc.InitiatedBy != InitiatedByMerchant {
		return errors.New("stored credential initiated_by must be customer or merchant")
	}
	if sc.Indicator != IndicatorStored && sc.Indicator != IndicatorUsed {
		return errors.New("stored credential indicator must be stored or used")
	}

	initialTransactionID := strings.TrimSpace(sc.InitialTransactionID)
	switch sc.Indicator {
	case IndicatorStored:
		if sc.InitiatedBy != InitiatedByCustomer {
			return errors.New("initial stored credential transaction must be customer initiated")
		}
		if initialTransactionID != "" {
			return errors.New("initial stored credential transaction must not carry initial_transaction_id")
		}
	case IndicatorUsed:
		if initialTransactionID == "" {
			return errors.New("subsequent stored credential transaction requires initial_transaction_id")
		}
	}
	return nil
}

// ApplyCustomerAddress sets ipaddress, the cardholder IP NMI's fraud screening
// and dispute evidence read, on a transaction the customer starts (sc nil, a
// purchase that stores nothing, or initiated_by=customer): the address of the
// customer acting in person in ctx's request. A merchant-initiated form, or
// work no customer attends, carries none. NMI documents IPv4 only.
func ApplyCustomerAddress(ctx context.Context, values url.Values, sc *StoredCredential) {
	if sc != nil && sc.InitiatedBy != InitiatedByCustomer {
		return
	}
	if addr, ok := presence.Address(ctx); ok && addr.Is4() {
		values.Set("ipaddress", addr.String())
	}
}

// ApplyToForm stamps the credential-on-file fields onto a classic Direct Post
// form. nil-safe, but money-moving callers validate first. The
// custodian-proxied transport composes the same form.
func (sc *StoredCredential) ApplyToForm(values url.Values) {
	if sc == nil {
		return
	}
	values.Set("initiated_by", sc.InitiatedBy)
	values.Set("stored_credential_indicator", sc.Indicator)
	if initialTransactionID := strings.TrimSpace(sc.InitialTransactionID); initialTransactionID != "" {
		values.Set("initial_transaction_id", initialTransactionID)
	}
	if sc.Recurring {
		values.Set("billing_method", "recurring")
	}
}

// StoredCredentialFor derives NMI's credential-on-file fields from a charge's
// flow. A purchase that stores nothing gets no fields (nil). References never
// cross the recurring and unscheduled sequences, and a merchant-initiated
// charge needs its mandate's initial reference.
func StoredCredentialFor(c charge.Context) (*StoredCredential, error) {
	switch c.Agreement {
	case charge.AgreementNone:
		if c.Initiator != charge.InitiatorCustomer || c.Cites != nil {
			return nil, errors.New("only a customer-present purchase runs without an agreement")
		}
		return nil, nil
	case charge.AgreementRecurring, charge.AgreementUnscheduled, charge.AgreementCardOnFile:
	default:
		return nil, fmt.Errorf("unknown agreement %q", c.Agreement)
	}
	sc := &StoredCredential{Recurring: c.Agreement == charge.AgreementRecurring}
	switch c.Initiator {
	case charge.InitiatorCustomer:
		sc.InitiatedBy = InitiatedByCustomer
	case charge.InitiatorMerchant:
		if c.Agreement == charge.AgreementCardOnFile {
			return nil, errors.New("card-on-file consent never covers a merchant-initiated charge")
		}
		sc.InitiatedBy = InitiatedByMerchant
	default:
		return nil, errors.New("charge initiation is not established")
	}
	if c.Cites == nil {
		sc.Indicator = IndicatorStored
		return sc, sc.Validate()
	}
	if c.Cites.Kind.Sequence() != c.Agreement.Sequence() {
		return nil, errors.New("stored-credential references do not cross the recurring and unscheduled sequences")
	}
	sc.Indicator = IndicatorUsed
	sc.InitialTransactionID = strings.TrimSpace(c.Cites.InitialTransactionID)
	return sc, sc.Validate()
}

// IsHardDecline classifies parsed gateway response codes: communication
// errors (420, 421) and duplicate-transaction detection (430) are transient,
// every other parsed failure is a hard decline.
func IsHardDecline(code int) bool {
	return !UncertainResponseCode(code)
}

// FailureCode extracts the verbatim rail failure code from a parsed NMI
// decline: its localization id, else nmi_response_<code>.
func FailureCode(err *CustomerVaultError) string {
	if err == nil {
		return "nmi_declined"
	}
	if code := strings.TrimSpace(err.LocalizationID); code != "" {
		return code
	}
	if err.ResponseCode != 0 {
		return fmt.Sprintf("nmi_response_%d", err.ResponseCode)
	}
	return "nmi_declined"
}
