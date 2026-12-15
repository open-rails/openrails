package billing

import (
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/catalog"
)

// DisputeID names one provider dispute case; on the wire "dsp_<uuid>".
type DisputeID uuid.UUID

const disputeIDPrefix = "dsp_"

func ParseDisputeID(s string) (DisputeID, error) {
	u, err := parsePrefixedID("dispute", disputeIDPrefix, s)
	return DisputeID(u), err
}

func (id DisputeID) UUID() uuid.UUID              { return uuid.UUID(id) }
func (id DisputeID) IsZero() bool                 { return uuid.UUID(id) == uuid.Nil }
func (id DisputeID) String() string               { return formatPrefixedID(disputeIDPrefix, uuid.UUID(id)) }
func (id DisputeID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *DisputeID) UnmarshalText(b []byte) error {
	v, err := ParseDisputeID(string(b))
	*id = v
	return err
}

// DisputeKind is what a provider case is. Only a chargeback takes the money
// back; network ratios count chargebacks, and Visa's fraud warnings too.
type DisputeKind string

const (
	// DisputeInquiry is the issuer asking before it disputes: nothing is
	// withdrawn and nothing ends.
	DisputeInquiry    DisputeKind = "inquiry"
	DisputeChargeback DisputeKind = "chargeback"
	// DisputePrevented was resolved before it was filed: an RDR refund or a
	// Compelling Evidence 3.0 block.
	DisputePrevented DisputeKind = "prevented"
	// DisputeFraudWarning is an issuer's fraud report (Visa TC40, Mastercard
	// SAFE) the rail passed on, such as a Stripe early fraud warning: nothing
	// is withdrawn, and the merchant's fraud_warning_refund answers it.
	DisputeFraudWarning DisputeKind = "fraud_warning"
	// DisputeUnknownKind is a case whose status the rail had not reported
	// before: nothing is booked or ended until a known one arrives.
	DisputeUnknownKind DisputeKind = "unknown"
)

// DisputeStatus is where a case stands.
type DisputeStatus string

const (
	DisputeOpen DisputeStatus = "open"
	DisputeWon  DisputeStatus = "won"
	DisputeLost DisputeStatus = "lost"
	// DisputeClosed is an inquiry or a prevention that never became a
	// chargeback.
	DisputeClosed DisputeStatus = "closed"
	// DisputeUnreported is a case whose rail reports no outcome: an NMI or
	// CCBill chargeback, or a fraud warning.
	DisputeUnreported DisputeStatus = "unreported"
)

// DisputeResponse is what OpenRails did about a fraud warning.
type DisputeResponse string

const (
	// DisputeResponsePending awaits the merchant's fraud_warning_refund.
	DisputeResponsePending DisputeResponse = "pending"
	// DisputeResponseRecorded is the warning recorded only.
	DisputeResponseRecorded DisputeResponse = "recorded"
	// DisputeResponseRefunded refunded the charge in full.
	DisputeResponseRefunded DisputeResponse = "refunded"
	// DisputeResponseNothingToRefund found the charge refunded already; what
	// it paid for still ended.
	DisputeResponseNothingToRefund DisputeResponse = "nothing_to_refund"
	// DisputeResponseDisputed left the charge to the dispute that decides it.
	DisputeResponseDisputed DisputeResponse = "disputed"
)

// DisputeReason is the family a network reason code or a provider's reason
// belongs to.
type DisputeReason string

const (
	DisputeFraud DisputeReason = "fraud"
	// DisputeUnrecognized is a cardholder who does not recognize the charge.
	DisputeUnrecognized       DisputeReason = "unrecognized"
	DisputeNotReceived        DisputeReason = "not_received"
	DisputeCanceledRecurring  DisputeReason = "canceled_recurring"
	DisputeNotAsDescribed     DisputeReason = "not_as_described"
	DisputeCreditNotProcessed DisputeReason = "credit_not_processed"
	DisputeDuplicate          DisputeReason = "duplicate"
	DisputeProcessingError    DisputeReason = "processing_error"
	DisputeAuthorization      DisputeReason = "authorization"
	DisputeOtherReason        DisputeReason = "other"
	DisputeUnknownReason      DisputeReason = "unknown"
)

// CardNetwork is the card network a charge ran on.
type CardNetwork string

const (
	NetworkVisa       CardNetwork = "visa"
	NetworkMastercard CardNetwork = "mastercard"
	NetworkAmex       CardNetwork = "amex"
	NetworkDiscover   CardNetwork = "discover"
	NetworkJCB        CardNetwork = "jcb"
	NetworkDiners     CardNetwork = "diners"
	NetworkUnionPay   CardNetwork = "unionpay"
	NetworkOther      CardNetwork = "other"
	NetworkUnknown    CardNetwork = "unknown"
)

// RefundReason is why a refund was made.
type RefundReason string

const (
	RefundRequestedByCustomer RefundReason = "requested_by_customer"
	RefundDuplicate           RefundReason = "duplicate"
	RefundFraudulent          RefundReason = "fraudulent"
	// RefundFraudWarning answered an issuer's fraud report.
	RefundFraudWarning RefundReason = "fraud_warning"
	// RefundDisputePrevention resolved a dispute before it was filed.
	RefundDisputePrevention RefundReason = "dispute_prevention"
	// RefundChargedAfterCancel returned a charge taken after cancellation.
	RefundChargedAfterCancel RefundReason = "charged_after_cancel"
	// RefundOverpayment returned what a payment brought beyond what its
	// invoice had due. OpenRails alone sets it; a staff refund naming it is
	// refused.
	RefundOverpayment RefundReason = "overpayment"
	RefundOther       RefundReason = "other"
	// RefundUnknown is a provider dashboard refund that names no reason.
	RefundUnknown RefundReason = "unknown"
)

// Valid reports whether r is one of the reasons.
func (r RefundReason) Valid() bool {
	switch r {
	case RefundRequestedByCustomer, RefundDuplicate, RefundFraudulent, RefundFraudWarning, RefundDisputePrevention,
		RefundChargedAfterCancel, RefundOverpayment, RefundOther, RefundUnknown:
		return true
	}
	return false
}

// Dispute is one case a processor reports about a charge: an issuer's
// inquiry, a chargeback, a dispute resolved before it was filed or a fraud
// warning. Its money is the payments it names.
type Dispute struct {
	ID DisputeID `json:"id"`
	// ProviderRef is the case as its rail names it: a Stripe dispute or early
	// fraud warning id, an NMI chargeback id or a CCBill transaction id.
	ProviderRef string `json:"provider_ref"`
	Rail        Rail   `json:"rail"`
	PSPID       PSPID  `json:"psp_id"`
	// CustomerID and PaymentID are the disputed charge's; null when the rail's
	// report matched no single charge.
	CustomerID *CustomerID   `json:"customer_id"`
	PaymentID  *PaymentID    `json:"payment_id"`
	Kind       DisputeKind   `json:"kind"`
	Status     DisputeStatus `json:"status"`
	// SyncStatus is whether the stored dispute has been confirmed against its
	// PSP, orthogonal to Status.
	SyncStatus RecordSyncStatus `json:"sync_status"`
	Network    CardNetwork      `json:"network"`
	Reason     DisputeReason    `json:"reason"`
	// ReasonCode is the network's code (Visa 10.4, Mastercard 4853) and
	// ProviderReason the provider's reason (a fraud warning's fraud type),
	// each verbatim.
	ReasonCode     string `json:"reason_code"`
	ProviderReason string `json:"provider_reason"`
	// Amount is null when the report named no currency it could be matched in.
	Amount   *catalog.Decimal  `json:"amount"`
	Currency *catalog.Currency `json:"currency"`
	// DisputedAt is when the case opened (a fraud warning was reported) at the
	// provider; ChargebackAt when it became a chargeback, the date the network
	// ratios count it at.
	DisputedAt   time.Time  `json:"disputed_at"`
	ChargebackAt *time.Time `json:"chargeback_at"`
	ClosedAt     *time.Time `json:"closed_at"`
	// ReversalPaymentID identifies the first movement that took money back: a
	// chargeback, an RDR refund or a fraud warning's refund;
	// RecoveryPaymentID is the first issuer credit, when one has been booked.
	// The original payment detail lists all credits and their chargeback links.
	ReversalPaymentID *PaymentID `json:"reversal_payment_id"`
	RecoveryPaymentID *PaymentID `json:"recovery_payment_id"`
	// Actionable and Response are a fraud warning's, null on other cases:
	// whether the charge could still be refunded to head off a dispute, and
	// what OpenRails did.
	Actionable *bool            `json:"actionable"`
	Response   *DisputeResponse `json:"response"`
}

// DisputeListParams selects disputes, newest first; every field is optional,
// and a list matches any of its values. From and To bound disputed_at to
// [From, To).
type DisputeListParams struct {
	PageRequest
	Kind       []DisputeKind   `form:"kind,comma"`
	Status     []DisputeStatus `form:"status,comma"`
	Reason     []DisputeReason `form:"reason,comma"`
	Network    []CardNetwork   `form:"network,comma"`
	PSPID      PSPID           `form:"psp_id"`
	CustomerID CustomerID      `form:"customer_id"`
	PaymentID  PaymentID       `form:"payment_id"`
	From       time.Time       `form:"from"`
	To         time.Time       `form:"to"`
}

// DisputeProgram is a dispute monitoring program OpenRails evaluates.
type DisputeProgram string

const (
	// ProgramVisaVAMP is the Visa Acquirer Monitoring Program: fraud reports
	// and disputes over settled sales, same month, by count.
	ProgramVisaVAMP DisputeProgram = "visa_vamp"
	// ProgramMastercardECP is Mastercard's Excessive Chargeback Program:
	// chargebacks over the previous month's sales, by count.
	ProgramMastercardECP DisputeProgram = "mastercard_ecp"
	// ProgramMastercardEFM is Mastercard's Excessive Fraud Merchant program:
	// fraud chargebacks over the previous month's sales, by amount.
	ProgramMastercardEFM DisputeProgram = "mastercard_efm"
	// ProgramStripe is Stripe's own dispute-rate guidance.
	ProgramStripe DisputeProgram = "stripe"
	// ProgramAcquirer is the PSP's declared dispute_ratio_limit.
	ProgramAcquirer DisputeProgram = "acquirer"
)

// DisputeLevel is how far a program's projected ratio reaches.
type DisputeLevel string

const (
	DisputeLevelNone          DisputeLevel = "none"
	DisputeLevelWarning       DisputeLevel = "warning"
	DisputeLevelExcessive     DisputeLevel = "excessive"
	DisputeLevelHighExcessive DisputeLevel = "high_excessive"
)

// DisputeThreshold is one level of a program in force in the month.
type DisputeThreshold struct {
	Level DisputeLevel `json:"level"`
	// Ratio is a fraction (0.015 is 1.5%).
	Ratio float64 `json:"ratio"`
	// MinCount is the month's least count; MinAmount the least amount in USD
	// native units (the amount basis); MinPriorSales the previous month's
	// least settled sales.
	MinCount      int64           `json:"min_count,string"`
	MinAmount     catalog.Decimal `json:"min_amount"`
	MinPriorSales int64           `json:"min_prior_sales,string"`
	Source        string          `json:"source"`
}

// DisputeStanding is one PSP's standing in one program for a month.
type DisputeStanding struct {
	PSPID   PSPID          `json:"psp_id"`
	Rail    Rail           `json:"rail"`
	Program DisputeProgram `json:"program"`
	// Month is the first instant of the UTC month.
	Month time.Time `json:"month"`
	// Count is what the program counts so far: chargebacks, plus fraud
	// warnings for VAMP, or the USD amount of fraud chargebacks for EFM.
	// Denominator is the sales (or USD amount) it divides by.
	Count       catalog.Decimal `json:"count"`
	Denominator catalog.Decimal `json:"denominator"`
	// Ratio is the month so far; ProjectedRatio and ProjectedCount the whole
	// month, from the month so far (the last 30 days before its 7th day).
	Ratio          float64         `json:"ratio"`
	ProjectedRatio float64         `json:"projected_ratio"`
	ProjectedCount catalog.Decimal `json:"projected_count"`
	Level          DisputeLevel    `json:"level"`
	// Thresholds are the program's levels in force in the month.
	Thresholds []DisputeThreshold `json:"thresholds"`
	// FraudReportsVisible is false where the rail passes on no issuer fraud
	// reports as fraud warnings (NMI, CCBill): VAMP's count is then a lower
	// bound.
	FraudReportsVisible bool `json:"fraud_reports_visible"`
	// DisputesReported is false until the PSP's rail has reported a dispute:
	// some processors report none, which reads as a clean 0%.
	DisputesReported bool `json:"disputes_reported"`
}

// DisputeProgramListParams selects the month containing At (default now), as
// it stands now, and optionally one PSP.
type DisputeProgramListParams struct {
	At    *time.Time `form:"at"`
	PSPID PSPID      `form:"psp_id"`
}
