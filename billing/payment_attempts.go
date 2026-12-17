package billing

import (
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/catalog"
)

// PaymentAttempt is one authorization a PSP answered: a card verification, a
// sale, a rebill or a retry, approved or not. Outcome, DeclineCause, Reason
// and Action are the one decline classifier's (DeclineCause and Reason are
// empty on approvals); the codes and texts are the PSP's verbatim. Amount is
// native units ("0" for a verification).
type PaymentAttempt struct {
	ID PaymentAttemptID `json:"id"`
	// Kind is verify, initial, upgrade, rebill, dunning_retry, customer_retry
	// or collection (a usage invoice's).
	Kind string `json:"kind"`
	// Owner is who collects the subscription: engine, nmi_schedule, provider
	// or none.
	Owner string `json:"owner"`
	// CardEntry is new (entered in this checkout or card add) or saved.
	CardEntry string `json:"card_entry"`
	// Source is openrails, provider_schedule or external; ObservedVia is how
	// OpenRails learned the answer: response, webhook or pull.
	Source       string         `json:"source"`
	ObservedVia  string         `json:"observed_via"`
	Outcome      AttemptOutcome `json:"outcome"`
	DeclineCause DeclineCause   `json:"decline_cause"`
	Reason       DeclineReason  `json:"reason"`
	Action       string         `json:"action"`
	ResponseCode string         `json:"response_code"`
	ResponseText string         `json:"response_text"`
	// IssuerCode and IssuerText are the issuer's raw answer, when the PSP's
	// transaction report supplied them.
	IssuerCode string `json:"issuer_code"`
	IssuerText string `json:"issuer_text"`
	// AdviceCode is the PSP's advice on a refusal (Stripe's advice_code), and
	// NetworkAdviceCode the card network's (Mastercard's Merchant Advice
	// Code), verbatim.
	AdviceCode        string `json:"advice_code"`
	NetworkAdviceCode string `json:"network_advice_code"`
	AVSResult         string `json:"avs_result"`
	CVVResult         string `json:"cvv_result"`
	// Card is the card the PSP answered for; CardBIN its leading digits.
	Card          *CardDetails `json:"card"`
	CardBIN       string       `json:"card_bin"`
	TokenType     string       `json:"token_type"`
	TransactionID string       `json:"transaction_id"`
	Rail          Rail         `json:"rail"`
	PSPID         PSPID        `json:"psp_id"`
	CustomerID    CustomerID   `json:"customer_id"`
	// CustomerContact is the customer's directory contact on a staff list;
	// null when the directory holds none or could not answer.
	CustomerContact *CustomerContact `json:"customer_contact"`
	Amount          catalog.Decimal  `json:"amount"`
	Currency        catalog.Currency `json:"currency"`
	AttemptedAt     time.Time        `json:"attempted_at"`
	// InvoiceID is the invoice the attempt tried to pay.
	InvoiceID *InvoiceID `json:"invoice_id"`
	// RenewalDueAt is the renewal a rebill or retry attempted: its
	// subscription's paid period that came due then.
	RenewalDueAt    *time.Time       `json:"renewal_due_at"`
	SubscriptionID  *SubscriptionID  `json:"subscription_id"`
	PaymentMethodID *PaymentMethodID `json:"payment_method_id"`
	PaymentID       *PaymentID       `json:"payment_id"`
	// MandateID is the mandate whose references the attempt sent, and
	// SentInitialTransactionID the initial transaction id it sent verbatim
	// (empty where the provider links its own, as Stripe does).
	MandateID                *MandateID `json:"mandate_id"`
	SentInitialTransactionID string     `json:"sent_initial_transaction_id"`
	// FailoverGroupID links attempts belonging to one cascading failover chain.
	FailoverGroupID *uuid.UUID `json:"failover_group_id"`
	// AttemptIndex is the zero-based position of this attempt within its failover chain.
	AttemptIndex int `json:"attempt_index"`
	// FailoverFromAttemptID is the prior attempt whose refusal triggered this attempt.
	FailoverFromAttemptID *PaymentAttemptID `json:"failover_from_attempt_id"`
	// OutcomeCertainty records whether the outcome is definitive, pre_dispatch_refused, or unknown.
	OutcomeCertainty AttemptCertainty `json:"outcome_certainty"`
}

// PaymentAttemptListParams selects attempts, newest first; every field is
// optional, and a list matches any of its values. From and To bound
// attempted_at to [From, To).
//
// IDs instead reads 1 to MaxBatchItems named attempts in one page; unknown
// ones are absent.
type PaymentAttemptListParams struct {
	PageRequest
	IDs             []PaymentAttemptID `form:"ids,comma"`
	Kind            []string           `form:"kind,comma"`
	Owner           []string           `form:"owner,comma"`
	Outcome         []AttemptOutcome   `form:"outcome,comma"`
	DeclineCause    []DeclineCause     `form:"decline_cause,comma"`
	Reason          []string           `form:"reason,comma"`
	ResponseCode    []string           `form:"response_code,comma"`
	CardEntry       []string           `form:"card_entry,comma"`
	Source          []string           `form:"source,comma"`
	ObservedVia     []string           `form:"observed_via,comma"`
	AVSResult       []string           `form:"avs_result,comma"`
	CVVResult       []string           `form:"cvv_result,comma"`
	PSPID           PSPID              `form:"psp_id"`
	CustomerID      CustomerID         `form:"customer_id"`
	PaymentID       PaymentID          `form:"payment_id"`
	InvoiceID       InvoiceID          `form:"invoice_id"`
	SubscriptionID  SubscriptionID     `form:"subscription_id"`
	FailoverGroupID *uuid.UUID         `form:"failover_group_id"`
	RenewalDueAt    time.Time          `form:"renewal_due_at"`
	TransactionID   []string           `form:"transaction_id,comma"`
	From            time.Time          `form:"from"`
	To              time.Time          `form:"to"`
}

// Renewal is one paid period that came due and what its attempts decided: a
// subscription's attempts for that due, its recorded miss, or an engine
// renewal nothing attempted by its deadline. Its ID names the subscription
// and the due. Outcome is collected, lost (closed without a collection) or
// open; a renewal closes when collected, when its subscription is canceled,
// or 15 days past due. Amount is its first attempt's stated charge, else the
// provider terms in force at its due, else the subscription's price for its
// seats.
type Renewal struct {
	ID             RenewalID        `json:"id"`
	SubscriptionID SubscriptionID   `json:"subscription_id"`
	CustomerID     CustomerID       `json:"customer_id"`
	PSPID          PSPID            `json:"psp_id"`
	Rail           Rail             `json:"rail"`
	Owner          string           `json:"owner"`
	DueAt          time.Time        `json:"due_at"`
	Amount         catalog.Decimal  `json:"amount"`
	Currency       catalog.Currency `json:"currency"`
	// FirstOutcome is the first attempt's outcome (approved, declined,
	// refused or error), else missed or pending.
	FirstOutcome string     `json:"first_outcome"`
	Outcome      string     `json:"outcome"`
	MissedAt     *time.Time `json:"missed_at"`
	MissReason   string     `json:"miss_reason"`
	CollectedAt  *time.Time `json:"collected_at"`
	// RecoveredBy is what collected a cycle whose first outcome failed:
	// dunning_retry, customer_retry, updated_card or late_provider_charge.
	RecoveredBy string    `json:"recovered_by"`
	ClosesAt    time.Time `json:"closes_at"`
	// Attempts are the renewal's attempts, oldest first: read with a single
	// renewal, null in lists.
	Attempts []PaymentAttempt `json:"attempts"`
}

// RenewalListParams selects renewals, latest due first; every field is
// optional, and a list matches any of its values. DueFrom and DueTo bound
// due_at to [DueFrom, DueTo).
//
// IDs instead reads 1 to MaxBatchItems named renewals in one page; unknown
// ones are absent.
type RenewalListParams struct {
	PageRequest
	IDs            []RenewalID    `form:"ids,comma"`
	Owner          []string       `form:"owner,comma"`
	FirstOutcome   []string       `form:"first_outcome,comma"`
	MissReason     []string       `form:"miss_reason,comma"`
	Outcome        []string       `form:"outcome,comma"`
	PSPID          PSPID          `form:"psp_id"`
	SubscriptionID SubscriptionID `form:"subscription_id"`
	DueFrom        time.Time      `form:"due_from"`
	DueTo          time.Time      `form:"due_to"`
}
