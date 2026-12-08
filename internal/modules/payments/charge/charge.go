// Package charge is the rail-agnostic charge seam: charge an instrument an
// amount under a flow. Callers state the flow (initiator and agreement); each
// rail derives its network and stored-credential flags from it, never from
// callers.
//
// A charge on a stored credential is customer- (CIT) or merchant-initiated
// (MIT), and either its agreement's storing transaction or a later use. An
// agreement is a mandate (internal/modules/payments): recurring for one
// subscription, unscheduled for collection on the default card,
// card_on_file for one-click reuse. The storing transaction's references are
// its lineage, scoped to the gateway account that ran it; later charges send
// them. The networks keep the recurring and unscheduled sequences apart;
// card_on_file rides the unscheduled one.
//
// The NMI schedule lanes (add_subscription, rebill_subscription) derive their
// wire fields from a Context through nmidirect instead of calling Charger.
package charge

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// ErrNotDispatched proves this call refused before attempting a provider write.
// It says nothing about any earlier call or durable submission marker.
var ErrNotDispatched = errors.New("charge refused before provider dispatch")

// ValidateRecurringAccount keeps NMI references on their source gateway account
// until cross-account reference handling is confirmed. Vault access alone does
// not establish that a destination can continue an existing recurring payment.
func ValidateRecurringAccount(source, destination uuid.UUID) error {
	if source == uuid.Nil || source != destination {
		return errors.New("NMI recurring reference requires its original gateway account")
	}
	return nil
}

// ValidateContext validates a charge flow's agreement, initiator, and cited
// stored-credential mandate before submitting to a provider.
func ValidateContext(c Context) error {
	switch c.Agreement {
	case AgreementNone:
		if c.Initiator != InitiatorCustomer || c.Cites != nil {
			return errors.New("only a customer-present purchase runs without an agreement")
		}
		return nil
	case AgreementRecurring, AgreementUnscheduled, AgreementCardOnFile:
	default:
		return fmt.Errorf("unknown agreement %q", c.Agreement)
	}
	switch c.Initiator {
	case InitiatorCustomer:
	case InitiatorMerchant:
		if c.Agreement == AgreementCardOnFile {
			return errors.New("card-on-file consent never covers a merchant-initiated charge")
		}
		if c.Cites == nil || strings.TrimSpace(c.Cites.InitialTransactionID) == "" {
			return errors.New("merchant-initiated charge requires stored credential initial transaction id")
		}
	default:
		return errors.New("charge initiation is not established")
	}
	if c.Cites != nil {
		if c.Cites.Kind.Sequence() != c.Agreement.Sequence() {
			return errors.New("stored-credential references do not cross the recurring and unscheduled sequences")
		}
		if strings.TrimSpace(c.Cites.InitialTransactionID) == "" {
			return errors.New("reused stored credential requires initial transaction id")
		}
	}
	return nil
}

// Initiator is who initiates a charge on a stored credential.
type Initiator string

const (
	// InitiatorCustomer: the cardholder is present and acting (CIT).
	InitiatorCustomer Initiator = "customer"
	// InitiatorMerchant: the engine charges off-session (MIT) — renewals,
	// dunning retries and collection.
	InitiatorMerchant Initiator = "merchant"
)

// Agreement is the kind of mandate a charge runs under.
type Agreement string

const (
	// AgreementNone: a purchase that keeps nothing for reuse; no stored-
	// credential indicator.
	AgreementNone Agreement = ""
	// AgreementRecurring: one subscription's fixed-cadence charges.
	AgreementRecurring Agreement = "recurring"
	// AgreementUnscheduled: collection on the customer's default card, in every
	// currency (invoices, top-ups).
	AgreementUnscheduled Agreement = "unscheduled"
	// AgreementCardOnFile: the customer's own one-click reuse; never
	// merchant-initiated.
	AgreementCardOnFile Agreement = "card_on_file"
)

// Sequence is the network credential-on-file sequence an agreement's
// references belong to: recurring, or unscheduled for the other two.
func (a Agreement) Sequence() Agreement {
	if a == AgreementCardOnFile {
		return AgreementUnscheduled
	}
	return a
}

// Mandate is an agreement's lineage as a charge cites it.
type Mandate struct {
	ID   uuid.UUID `json:"id"`
	Kind Agreement `json:"kind"`
	// InitialTransactionID is the provider's id of the storing transaction.
	InitialTransactionID string `json:"initial_transaction_id"`
	NetworkTransactionID string `json:"network_transaction_id,omitempty"`
	TransactionLinkID    string `json:"transaction_link_id,omitempty"`
}

// Context is the flow of one charge.
type Context struct {
	Initiator Initiator
	Agreement Agreement
	// Cites is the lineage a later charge references; nil when the charge is
	// its agreement's storing transaction.
	Cites *Mandate
}

// Purchase is a customer-present charge that stores nothing.
func Purchase() Context { return Context{Initiator: InitiatorCustomer} }

// Customer is a customer-present charge under an agreement: the storing
// transaction when cites is nil, else a use of the cited lineage.
func Customer(a Agreement, cites *Mandate) Context {
	return Context{Initiator: InitiatorCustomer, Agreement: a, Cites: cites}
}

// Merchant is a merchant-initiated charge under its mandate.
func Merchant(a Agreement, mandate *Mandate) Context {
	return Context{Initiator: InitiatorMerchant, Agreement: a, Cites: mandate}
}

// Collection is the flow of an invoice collection on a saved card. A customer
// present cites the card's lineage, or stores it when it has none; the
// merchant needs the customer's unscheduled mandate.
func Collection(initiator Initiator, mandate *Mandate) (Context, error) {
	switch initiator {
	case InitiatorCustomer:
		return Customer(AgreementCardOnFile, mandate), nil
	case InitiatorMerchant:
		if mandate == nil || mandate.Kind != AgreementUnscheduled || strings.TrimSpace(mandate.InitialTransactionID) == "" {
			return Context{}, errors.New("collection requires the currency's active unscheduled mandate")
		}
		return Merchant(AgreementUnscheduled, mandate), nil
	}
	return Context{}, errors.New("collection initiation is not established")
}

// Storing reports whether the charge establishes its agreement's lineage.
func (c Context) Storing() bool {
	return c.Initiator == InitiatorCustomer && c.Agreement != AgreementNone && c.Cites == nil
}

// SentInitialTransactionID is the reference the charge sends, if any.
func (c Context) SentInitialTransactionID() string {
	if c.Cites == nil {
		return ""
	}
	return c.Cites.InitialTransactionID
}

// SentNetworkTransactionID returns the scheme network transaction ID to send on
// a merchant-initiated charge, preferring the cited mandate's value and falling
// back to the card's recorded network transaction ID.
func (c Context) SentNetworkTransactionID(cardNetworkTransactionID string) string {
	if c.Cites != nil && strings.TrimSpace(c.Cites.NetworkTransactionID) != "" {
		return strings.TrimSpace(c.Cites.NetworkTransactionID)
	}
	return strings.TrimSpace(cardNetworkTransactionID)
}

// Instrument identifies the stored payment credential to charge, by its
// rail-scoped handles (mirrors billing.payment_methods).
type Instrument struct {
	// PaymentMethodID is the local payment_methods row id (uuid.Nil when the
	// caller only holds rail handles).
	PaymentMethodID uuid.UUID
	Rail            string
	// CustomerRef is the customer-scope rail handle (NMI customer_vault_id).
	CustomerRef string
	// MethodRef is the instrument-scope rail handle (NMI billing_id; "" =
	// the vault's priority-1 entry).
	MethodRef string
	// NetworkTransactionID is the card's scheme transaction ID from its first
	// customer-initiated charge across any gateway.
	NetworkTransactionID string
}

// Request charges one instrument for one amount under one CIT/MIT context.
type Request struct {
	Instrument Instrument
	// AmountMinor is in rail minor units (cents), not micros.
	AmountMinor moneyutil.Cents
	Currency    string
	Description string
	// OrderRef is the rail correlation handle (NMI order id) — the reference
	// verify legs answer "did this charge land?" by.
	OrderRef string
	Context  Context
	// CustodianBinding is the opaque frozen custody policy binding when the
	// instrument's custodian requires one.
	CustodianBinding custodians.FrozenBinding
}

// TokenType is the credential form the rail presented to the network for one
// charge, stamped by the rail at charge time; "" = unknown.
const (
	// TokenTypePSPToken: the PSP holds the card and charged its own stored
	// credential (NMI customer vault, a Stripe pm_).
	TokenTypePSPToken = "psp_token"
	// TokenTypePANViaProxy: a custodian-held FPAN detokenized through its
	// proxy into the gateway (charge_via=pan_proxy).
	TokenTypePANViaProxy = "pan_via_proxy"
	// TokenTypeNetworkToken: a network token (DPAN) was presented.
	TokenTypeNetworkToken = "network_token"
)

// Result is the normalized outcome of an executed charge. A (Result, nil)
// return means the gateway answered: either an approval or a parsed hard
// decline. Transport failures and transient gateway errors return an error
// (callers classify ambiguity rail-side, e.g. nmi.IsTransportAmbiguous).
type Result struct {
	// TransactionID is the gateway's id of the approval or the parsed decline.
	TransactionID string

	// TokenType is the credential form presented (TokenType* consts), set on
	// approvals and parsed declines; "" when the rail does not report it.
	TokenType string

	// CapturedRef is the initial transaction id an approved storing charge
	// established; the caller records it on the agreement's mandate. "" =
	// nothing to record.
	CapturedRef string

	// NetworkTransactionID is the scheme transaction id (Visa TID, Mastercard
	// Trace ID) returned by the gateway on an approved charge, if reported.
	NetworkTransactionID string

	// Declined: parsed hard decline — do not retry with the same instrument.
	Declined       bool
	FailureCode    *string
	FailureMessage *string
}

// Charger is the seam: one interface per card rail. Implementations derive
// the rail's stored-credential wire fields from Context and normalize the
// outcome.
type Charger interface {
	Charge(ctx context.Context, req Request) (Result, error)
}
