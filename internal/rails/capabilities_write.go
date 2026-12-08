package rails

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// 1. ConfigPostureRegistrar

// PSPPostureConfig describes one PSP's identity and secrets for config-load
// posture registration without importing internal/merchantdocs.
type PSPPostureConfig struct {
	Key         string
	ID          uuid.UUID
	Rail        models.Rail
	Environment string
	AccountID   string
	CardVault   string
	Archived    bool
	Secrets     map[string]string
}

// ConfigPostureRegistrar synchronizes per-merchant PSP posture checks whenever
// a merchant's configuration documents load or change.
type ConfigPostureRegistrar interface {
	SyncConfigPosture(merchantID billing.MerchantID, previous, current map[string]PSPPostureConfig)
}

// 2. RefundReadinessChecker

// RefundReadinessChecker checks whether a PSP is armed to execute refunds on
// this rail before reserving a refund locally.
type RefundReadinessChecker interface {
	// CheckRefundReady returns nil when the PSP can execute refunds, or an
	// error explaining why refunds are unavailable on the rail/account.
	CheckRefundReady(ctx context.Context, target PSPTarget) error
}

// WriteReadinessChecker checks whether a PSP's credentials are armed and
// allowed to write (not disarmed by provider posture).
type WriteReadinessChecker interface {
	CheckArmed(ctx context.Context, target PSPTarget) (bool, error)
	CheckWritable(ctx context.Context, target PSPTarget) error
}

// 3. CardVaultAdapter

// CardVaultBilling holds cardholder billing fields passed when creating or
// updating a vaulted card at a rail.
type CardVaultBilling struct {
	PaymentToken string
	FirstName    string
	LastName     string
	Address1     string
	Address2     string
	City         string
	State        string
	Zip          string
	Country      string
	Phone        string
	Email        string
	Company      string
}

// VaultedCardResult is the provider-reported identity and masked card of a
// newly vaulted card.
type VaultedCardResult struct {
	CustomerRef    string
	MethodRef      string
	Card           models.Card
	HasCard        bool
	CardBIN        string
	Fingerprint    string
	BillingCountry string
	CardCountry    string
}

// CardSetupParams identifies a customer-present off-session card setup
// (e.g. Stripe SetupIntent).
type CardSetupParams struct {
	MerchantID  uuid.UUID
	PSPID       uuid.UUID
	CustomerID  uuid.UUID
	SessionID   uuid.UUID
	CustomerRef string
	MethodRef   string
}

// CardSetupResult is the provider state of a card setup or verification.
type CardSetupResult struct {
	ID            string
	Status        string
	CustomerRef   string
	MethodRef     string
	ClientSecret  string
	DeclineCode   string
	Card          *models.Card
	Fingerprint   string
	CardCountry   string
	BillingRegion string
}

// CardEditAdapter pushes cardholder expiry and billing-detail edits to the
// rail that holds the card.
type CardEditAdapter interface {
	// EditVaultedCard updates expiry and/or billing details at the card holder.
	EditVaultedCard(ctx context.Context, target PSPTarget, customerRef, methodRef string, expMonth, expYear int, details *billing.BillingDetails, idempotencyKey string) error
}

// CardVaultAdapter owns vault-per-card rail lifecycle operations (e.g. NMI):
// vault creation, ephemeral cleanup, masked-card readback by vault customer
// reference, and zero-dollar stored-credential verification.
type CardVaultAdapter interface {
	CardEditAdapter
	// CreateVaultedCard creates a vaulted card from a browser payment token.
	CreateVaultedCard(ctx context.Context, target PSPTarget, billing CardVaultBilling) (VaultedCardResult, error)
	// DeleteEphemeralVault performs best-effort cleanup of a newly created
	// vault entry before any local row references it.
	DeleteEphemeralVault(ctx context.Context, target PSPTarget, customerRef string) error
	// ReadVaultedCard reads the primary billing entry's masked card and
	// billing ID from an existing customer vault.
	ReadVaultedCard(ctx context.Context, target PSPTarget, customerRef string) (VaultedCardResult, bool, error)
	// VerifyStoredCredential runs a zero-dollar customer-present verification
	// establishing a stored-credential agreement (recurring or card-on-file).
	VerifyStoredCredential(ctx context.Context, target PSPTarget, customerRef, methodRef, orderRef string, recurring bool) (string, error)
}

// CardSetupAdapter owns PaymentMethod/SetupIntent card-setup operations
// (e.g. Stripe): masked payment-method readback by methodRef, off-session
// setup confirmation/read/cancel, and person-level remote customer creation.
type CardSetupAdapter interface {
	CardEditAdapter
	// ReadPaymentMethodCard reads the masked card details and attachment state
	// of a provider payment method (e.g. Stripe pm_*).
	ReadPaymentMethodCard(ctx context.Context, target PSPTarget, methodRef string) (VaultedCardResult, bool, error)
	// ConfirmCardSetup confirms an off-session card setup (e.g. Stripe
	// SetupIntent) for methodRef.
	ConfirmCardSetup(ctx context.Context, target PSPTarget, params CardSetupParams, methodRef string) (CardSetupResult, error)
	// ReadCardSetup reads the current state of an off-session card setup.
	ReadCardSetup(ctx context.Context, target PSPTarget, params CardSetupParams, setupID string) (CardSetupResult, bool, error)
	// CancelCardSetup cancels a pending card setup that requires authentication
	// on a non-interactive route.
	CancelCardSetup(ctx context.Context, target PSPTarget, setupID, idempotencyKey string) error
	// EnsureRemoteCustomer finds or creates the rail's person-level remote
	// customer (e.g. Stripe cus_*) and returns its reference.
	EnsureRemoteCustomer(ctx context.Context, target PSPTarget, email, name, userID string) (string, error)
}

// 4. CollectionAdapterProvider

// CollectionChargeRequest carries the frozen terms of one invoice collection
// charge on a saved payment method.
type CollectionChargeRequest struct {
	MerchantID          uuid.UUID
	CustomerID          uuid.UUID
	PaymentMethodID     uuid.UUID
	PSPID               uuid.UUID
	Rail                string
	RailCustomerRef     string
	RailMethodRef       string
	ProviderCustomerRef string
	InvoiceID           *uuid.UUID
	AmountCents         moneyutil.Cents
	Currency            string
	Description         string
	IdempotencyKey      string
	Mandate             *charge.Mandate
	// Initiator is who initiates the collection, frozen by its admission.
	Initiator charge.Initiator
}

// CollectionChargeResult is the outcome of one prepared invoice collection.
type CollectionChargeResult struct {
	Rail              string
	TransactionID     string
	ExternalInvoiceID string
	TokenType         string
	Declined          bool
	FailureCode       *string
	FailureMessage    *string
	Advice            string
	NetworkAdvice     string
	IssuerCode        string
}

// PreparedCollectionCharge executes one already-validated invoice collection.
type PreparedCollectionCharge func(ctx context.Context) (CollectionChargeResult, error)

// SaleEvidence is qualified provider evidence for one NMI sale. Field JSON
// tags are persisted in billing_provider_intents.result_evidence and must
// remain wire-compatible.
type SaleEvidence struct {
	VaultBillingID       string          `json:"vault_billing_id,omitempty"`
	TransactionID        string          `json:"transaction_id"`
	OrderReference       string          `json:"order_reference"`
	CustomerVaultID      string          `json:"customer_vault_id"`
	Amount               moneyutil.Cents `json:"amount,string"`
	Currency             string          `json:"currency"`
	Approved             bool            `json:"approved"`
	CardBrand            string          `json:"card_brand,omitempty"`
	CardLast4            string          `json:"card_last4,omitempty"`
	NetworkTransactionID string          `json:"network_transaction_id,omitempty"`
}

// InvoiceSaleEvidence is one observed full invoice sale read from the
// authenticated account.
type InvoiceSaleEvidence struct {
	InvoiceID uuid.UUID
	Sale      SaleEvidence
	PaidAt    time.Time
}

// StripeCollectionReceipt is one Stripe invoice read back for reconciliation.
// Field JSON tags are persisted in billing_provider_intents.result_evidence.
type StripeCollectionReceipt struct {
	ChargeInvoiceID       string `json:"charge_invoice_id"`
	ChargePaymentIntentID string `json:"charge_payment_intent_id"`
	ChargedAmount         int64  `json:"charged_amount,string"`
	ChargeCurrency        string `json:"charge_currency"`
	ChargeCustomerID      string `json:"charge_customer_id"`
	ChargePaid            bool   `json:"charge_paid"`
	ChargeCaptured        bool   `json:"charge_captured"`
	ChargeStatus          string `json:"charge_status"`
	CustomerID            string `json:"customer_id"`
	PaymentMethodID       string `json:"payment_method_id"`
	InvoiceID             string `json:"invoice_id"`
	Status                string `json:"status"`
	AmountPaid            int64  `json:"amount_paid,string"`
	Currency              string `json:"currency"`
	ChargeID              string `json:"charge_id"`
	PaymentIntentID       string `json:"payment_intent_id"`
	CollectionKey         string `json:"collection_key"`
}

// MatchesOperation validates that a Stripe collection receipt matches the
// frozen operation key, amount, and currency.
func (r StripeCollectionReceipt) MatchesOperation(key string, amount moneyutil.Cents, currency string) error {
	key = strings.TrimSpace(key)
	switch {
	case key == "" || r.CollectionKey != key:
		return fmt.Errorf("%w: invoice %s does not carry this operation's collection key", ErrReceiptMismatch, r.InvoiceID)
	case !strings.EqualFold(r.Status, "paid"):
		return fmt.Errorf("%w: invoice %s is %s, not paid", ErrReceiptMismatch, r.InvoiceID, r.Status)
	case strings.TrimSpace(currency) == "" || !strings.EqualFold(strings.TrimSpace(r.Currency), strings.TrimSpace(currency)):
		return fmt.Errorf("%w: invoice %s is in %s, not %s", ErrReceiptMismatch, r.InvoiceID, r.Currency, currency)
	case amount <= 0 || moneyutil.Cents(r.AmountPaid) != amount:
		return fmt.Errorf("%w: invoice %s paid %d, not %d", ErrReceiptMismatch, r.InvoiceID, r.AmountPaid, amount)
	}
	return nil
}

// CollectionReceiptRead holds provider-specific collection receipt facts read
// back by CollectionAdapterProvider.
type CollectionReceiptRead struct {
	NMI    *SaleEvidence
	Stripe *StripeCollectionReceipt
}

// CollectionReceiptQuery specifies the frozen parameters for reading back a
// collection receipt from its accepted PSP.
type CollectionReceiptQuery struct {
	OrderReference  string
	Reference       string
	CustomerRef     string
	MethodRef       string
	EngineRecurring bool
	Proxied         bool
}

// CollectionAdapterProvider prepares and reconciles saved-method invoice
// collections on one rail.
type CollectionAdapterProvider interface {
	// PrepareCollection validates and prepares an invoice collection charge.
	PrepareCollection(ctx context.Context, target PSPTarget, req CollectionChargeRequest) (PreparedCollectionCharge, error)
	// ReadCollectionReceipt reads back qualified provider evidence for a
	// collection operation on its accepted PSP.
	ReadCollectionReceipt(ctx context.Context, target PSPTarget, query CollectionReceiptQuery) (CollectionReceiptRead, bool, error)
	// ConfirmCollectionNotExecuted closes only provider-provable nonexecution
	// (e.g. cleaning up Stripe collection objects under the same key).
	ConfirmCollectionNotExecuted(ctx context.Context, target PSPTarget, providerCustomerRef, operationKey string, query CollectionReceiptQuery) error
	// ReadObservedUsageReceipt reads one observed invoice transaction from the
	// authenticated account for usage recovery.
	ReadObservedUsageReceipt(ctx context.Context, target PSPTarget, transactionID string) (InvoiceSaleEvidence, error)
	// FindObservedUsageReceipt searches the authenticated account's transaction
	// history for an invoice payment during usage recovery.
	FindObservedUsageReceipt(ctx context.Context, target PSPTarget, invoiceID uuid.UUID) (InvoiceSaleEvidence, bool, error)
}

// 5. RecurringEngineAdapter & CardEngineAdapter

// RecurringRefusal is a sanitized, structured refusal from a recurring engine
// charge attempt.
type RecurringRefusal = CardRefusal

// RecurringCharger executes one direct recurring engine charge on an armed
// account.
type RecurringCharger interface {
	ChargeInitialRecurring(ctx context.Context, req charge.Request) (charge.Result, *RecurringRefusal, error)
	ChargeRecurringMIT(ctx context.Context, req charge.Request) (charge.Result, *RecurringRefusal, error)
}

// RecurringEngineAdapter prepares direct recurring engine charges on a rail.
type RecurringEngineAdapter interface {
	PrepareRecurringCharge(ctx context.Context, target PSPTarget, customerRef, methodRef string) (RecurringCharger, error)
}

// EngineInstrument carries the frozen instrument identity for engine payment
// operations without importing internal/modules/payments.
type EngineInstrument struct {
	PSPID                uuid.UUID
	Custodian            string
	CustodianID          uuid.UUID
	RailCustomerRef      string
	RailMethodRef        string
	NetworkTransactionID string
	Mandate              *charge.Mandate
}

// Proxied reports whether the instrument is held by a neutral vault rather than
// the PSP's own vault.
func (i EngineInstrument) Proxied() bool {
	return i.Custodian != "" && !models.PSPVault(i.Custodian)
}

// EngineRenewal carries the frozen renewal identity for an engine renewal
// attempt.
type EngineRenewal struct {
	Obligation        string
	Attempt           int
	TermsSHA256       string
	PreviousPeriodEnd time.Time
	PeriodStart       time.Time
}

// EnginePaymentParams carries the immutable accepted operation for a card
// engine PaymentIntent (Stripe).
type EnginePaymentParams struct {
	CustomerInitiated bool
	OneTime           bool
	SavesNewCard      bool
	MerchantInitiated bool
	Unscheduled       bool

	MerchantID, PSPID, CustomerID, OperationID uuid.UUID
	Instrument                                 EngineInstrument
	AmountMinor                                moneyutil.Cents
	Currency                                   string
	Initial                                    bool
	Renewal                                    *EngineRenewal
}

// EnginePaymentState classifies the outcome of an engine PaymentIntent.
type EnginePaymentState string

const (
	EnginePaymentPending                EnginePaymentState = "pending"
	EnginePaymentAuthenticationRequired EnginePaymentState = "authentication_required"
	EnginePaymentDeclined               EnginePaymentState = "declined"
	EnginePaymentSucceeded              EnginePaymentState = "succeeded"
)

// EngineReceipt is qualified provider evidence for one Stripe engine
// PaymentIntent. Field JSON tags are persisted in
// billing_provider_intents.result_evidence.
type EngineReceipt struct {
	CustomerInitiated    bool            `json:"customer_initiated,omitempty"`
	OneTime              bool            `json:"one_time,omitempty"`
	RefundedAmountMinor  moneyutil.Cents `json:"refunded_amount_minor,string,omitempty"`
	Refunded             bool            `json:"refunded,omitempty"`
	Disputed             bool            `json:"disputed,omitempty"`
	PaymentIntentID      string          `json:"payment_intent_id"`
	ChargeID             string          `json:"charge_id"`
	CustomerRef          string          `json:"customer_ref"`
	MethodRef            string          `json:"method_ref"`
	AmountMinor          moneyutil.Cents `json:"amount_minor,string"`
	Currency             string          `json:"currency"`
	MerchantID           uuid.UUID       `json:"merchant_id"`
	PSPID                uuid.UUID       `json:"psp_id"`
	CustomerID           uuid.UUID       `json:"customer_id"`
	OperationID          uuid.UUID       `json:"operation_id"`
	Initial              bool            `json:"initial"`
	RenewalTermsSHA256   string          `json:"renewal_terms_sha256,omitempty"`
	NetworkTransactionID string          `json:"network_transaction_id,omitempty"`
}

// EnginePaymentResult is the normalized outcome of creating or reading an
// engine PaymentIntent. No client secret is carried here.
type EnginePaymentResult struct {
	DeclineCode        string             `json:"decline_code,omitempty"`
	State              EnginePaymentState `json:"state"`
	PaymentIntentID    string             `json:"payment_intent_id"`
	FailureCode        string             `json:"failure_code,omitempty"`
	Receipt            *EngineReceipt     `json:"receipt,omitempty"`
	AdviceCode         string             `json:"advice_code,omitempty"`
	NetworkAdviceCode  string             `json:"network_advice_code,omitempty"`
	NetworkDeclineCode string             `json:"network_decline_code,omitempty"`
}

// StripeAgreementRef reports whether a cited mandate's storing transaction is
// a Stripe PaymentIntent or SetupIntent that saved the card off session.
func StripeAgreementRef(m *charge.Mandate) bool {
	return m != nil && (stripeEngineID(m.InitialTransactionID, "pi_") || stripeEngineID(m.InitialTransactionID, "seti_"))
}

func stripeEngineID(id, prefix string) bool {
	if !strings.HasPrefix(id, prefix) || len(id) <= len(prefix) || len(id) > 255 {
		return false
	}
	for _, c := range id[len(prefix):] {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// Flow derives the stored-credential charge flow for p.
func (p EnginePaymentParams) Flow() charge.Context {
	switch {
	case p.MerchantInitiated:
		return charge.Merchant(charge.AgreementRecurring, p.Instrument.Mandate)
	case p.Initial:
		return charge.Customer(charge.AgreementRecurring, p.Instrument.Mandate)
	case p.OneTime && p.SavesNewCard:
		return charge.Customer(charge.AgreementCardOnFile, nil)
	case p.OneTime && p.Instrument.Mandate == nil:
		return charge.Purchase()
	case p.OneTime:
		return charge.Customer(charge.AgreementCardOnFile, p.Instrument.Mandate)
	case p.Unscheduled && p.CustomerInitiated:
		return charge.Customer(charge.AgreementCardOnFile, p.Instrument.Mandate)
	case p.Unscheduled:
		return charge.Merchant(charge.AgreementUnscheduled, p.Instrument.Mandate)
	case p.CustomerInitiated:
		return charge.Customer(charge.AgreementRecurring, p.Instrument.Mandate)
	}
	return charge.Merchant(charge.AgreementRecurring, p.Instrument.Mandate)
}

// Metadata returns the canonical Stripe PaymentIntent metadata binding for p.
func (p EnginePaymentParams) Metadata() map[string]string {
	values := map[string]string{
		"openrails_engine_operation": p.OperationID.String(),
		"openrails_merchant":         p.MerchantID.String(),
		"openrails_psp":              p.PSPID.String(),
		"openrails_customer":         p.CustomerID.String(),
		"openrails_initial":          fmt.Sprintf("%t", p.Initial),
	}
	if m := p.Instrument.Mandate; m != nil {
		values["openrails_agreement"] = m.InitialTransactionID
		values["openrails_mandate"] = m.ID.String()
	}
	if p.CustomerInitiated {
		values["openrails_customer_retry"] = "true"
	}
	if p.OneTime {
		values["openrails_one_time"] = "true"
	}
	if p.MerchantInitiated {
		values["openrails_merchant_initiated"] = "true"
	}
	if p.Renewal != nil {
		values["openrails_renewal_obligation"] = p.Renewal.Obligation
		values["openrails_renewal_attempt"] = fmt.Sprintf("%d", p.Renewal.Attempt)
		values["openrails_renewal_terms"] = p.Renewal.TermsSHA256
	}
	return values
}

func engineMandateQualified(p EnginePaymentParams) bool {
	if p.Instrument.Proxied() {
		return p.Instrument.Mandate != nil && strings.TrimSpace(p.Instrument.Mandate.InitialTransactionID) != ""
	}
	return StripeAgreementRef(p.Instrument.Mandate)
}

// Validate checks that EnginePaymentParams carries complete, consistent terms.
func (p EnginePaymentParams) Validate() error {
	if p.Initial && p.CustomerInitiated {
		return errors.New("initial enrollment cannot be a customer retry")
	}
	if p.OneTime && (p.Initial || p.CustomerInitiated) {
		return errors.New("one-time purchase cannot be a recurring payment")
	}
	if p.SavesNewCard && (!p.OneTime || p.Instrument.Mandate != nil) {
		return errors.New("only a one-time purchase saves a new card")
	}
	if p.Unscheduled && (p.Initial || p.OneTime || p.SavesNewCard || p.MerchantInitiated || p.Renewal != nil) {
		return errors.New("unscheduled collection conflicts with other engine payment modes")
	}
	if p.MerchantInitiated && (!p.Initial || !engineMandateQualified(p)) {
		return errors.New("a merchant-initiated change requires the card's recurring agreement")
	}
	if p.MerchantID == uuid.Nil || p.PSPID == uuid.Nil || p.CustomerID == uuid.Nil || p.OperationID == uuid.Nil || p.Instrument.PSPID != p.PSPID || p.Instrument.CustodianID == uuid.Nil || p.AmountMinor <= 0 || p.AmountMinor > 99999999 {
		return errors.New("incomplete Stripe engine operation binding")
	}
	if p.Instrument.Proxied() {
		if !p.OneTime && !p.Initial && strings.TrimSpace(p.Instrument.RailMethodRef) == "" {
			return errors.New("incomplete Stripe engine operation binding")
		}
	} else {
		if p.Instrument.Custodian != models.CustodianStripe || !stripeEngineID(p.Instrument.RailCustomerRef, "cus_") || !stripeEngineID(p.Instrument.RailMethodRef, "pm_") {
			return errors.New("incomplete Stripe engine operation binding")
		}
	}
	if err := moneyutil.RequireFiatCurrency(p.Currency); err != nil {
		return err
	}
	if !p.Initial && !p.OneTime && !(p.Unscheduled && p.CustomerInitiated) && !engineMandateQualified(p) {
		return errors.New("Stripe engine payment lacks a qualified recurring agreement")
	}
	if p.Renewal != nil {
		if p.Initial || p.OneTime || p.Renewal.Attempt < 0 {
			return errors.New("invalid Stripe renewal binding")
		}
		if id, err := uuid.Parse(p.Renewal.Obligation); err != nil || id == uuid.Nil || id.String() != p.Renewal.Obligation {
			return errors.New("invalid Stripe renewal obligation")
		}
		if len(p.Renewal.TermsSHA256) != 64 || strings.Trim(p.Renewal.TermsSHA256, "0123456789abcdef") != "" {
			return errors.New("invalid Stripe renewal terms")
		}
	}
	return nil
}

// Matches validates r against the immutable accepted operation parameters.
func (r EngineReceipt) Matches(p EnginePaymentParams) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if r.RefundedAmountMinor < 0 || r.RefundedAmountMinor > r.AmountMinor || (r.Refunded && r.RefundedAmountMinor != r.AmountMinor) {
		return errors.New("Stripe charge reversal facts are inconsistent")
	}
	if !stripeEngineID(r.PaymentIntentID, "pi_") || !stripeEngineID(r.ChargeID, "ch_") || r.CustomerRef != p.Instrument.RailCustomerRef || r.MethodRef != p.Instrument.RailMethodRef || r.AmountMinor != p.AmountMinor || r.Currency != p.Currency || r.MerchantID != p.MerchantID || r.PSPID != p.PSPID || r.CustomerID != p.CustomerID || r.OperationID != p.OperationID || r.Initial != p.Initial || r.CustomerInitiated != p.CustomerInitiated || r.OneTime != p.OneTime {
		return errors.New("Stripe engine receipt differs from accepted operation")
	}
	if p.Renewal != nil && r.RenewalTermsSHA256 != p.Renewal.TermsSHA256 || p.Renewal == nil && r.RenewalTermsSHA256 != "" {
		return errors.New("Stripe engine receipt differs from accepted renewal coverage")
	}
	return nil
}

// ReversalKind preserves the original capture while withholding fresh access.
func (r EngineReceipt) ReversalKind() string {
	if r.Disputed {
		return "dispute"
	}
	if r.Refunded || (r.AmountMinor > 0 && r.RefundedAmountMinor == r.AmountMinor) {
		return "refund"
	}
	return ""
}

// CardEngineAdapter executes engine PaymentIntent operations (Stripe).
type CardEngineAdapter interface {
	CreateEnginePayment(ctx context.Context, target PSPTarget, params EnginePaymentParams) (EnginePaymentResult, error)
	ReadEnginePayment(ctx context.Context, target PSPTarget, params EnginePaymentParams, reference string) (EnginePaymentResult, bool, error)
	ReadEngineRenewal(ctx context.Context, target PSPTarget, params EnginePaymentParams) (EnginePaymentResult, bool, error)
	FinalizeEngineDecline(ctx context.Context, target PSPTarget, params EnginePaymentParams, reference string) (EnginePaymentResult, error)
	CancelAbandonedEnginePayment(ctx context.Context, target PSPTarget, params EnginePaymentParams, reference string) (EnginePaymentResult, error)
	ReadEngineAuthenticationSecret(ctx context.Context, target PSPTarget, params EnginePaymentParams, reference string, customerID uuid.UUID) (string, error)
	// VerifyPaymentMethod runs a customer-present zero-amount setup verification
	// (e.g. Stripe SetupIntent) for card reconsent.
	VerifyPaymentMethod(ctx context.Context, target PSPTarget, customerRef, methodRef, idempotencyKey string) (CardSetupResult, error)
}

// 6. CardCheckoutAdapter

// OrderAttempts describes the visible transactions for one accepted attempt.
type OrderAttempts struct {
	Transactions         int
	Declined             bool
	DeclineCode          int
	DeclineIsSaleRefusal bool
	DeclineTransactionID string
	DeclineCardBrand     string
	DeclineCardLast4     string
	DeclineIssuer        decline.Evidence
	DeclineAt            time.Time
}

// VaultTransaction is one transaction on a customer vault read back for
// duplicate/history inspection.
type VaultTransaction struct {
	TransactionID string
	OrderID       string
	At            time.Time
	ApprovedMinor int64
}

// EnrollmentPlan is the schedule plan fields persisted inside an
// EnrollmentEvidence receipt. JSON tags match NMI v5 wire format.
type EnrollmentPlan struct {
	Object         string `json:"object"`
	ID             string `json:"id"`
	PlanName       string `json:"plan_name"`
	PlanAmount     string `json:"plan_amount"`
	PlanPayments   string `json:"plan_payments"`
	DayFrequency   string `json:"day_frequency"`
	MonthFrequency string `json:"month_frequency"`
	DayOfMonth     string `json:"day_of_month"`
}

// EnrollmentSubscription is the subscription fields persisted inside an
// EnrollmentEvidence receipt. JSON tags match NMI v5 wire format.
type EnrollmentSubscription struct {
	Object                string            `json:"object"`
	ID                    string            `json:"id"`
	StartDate             string            `json:"start_date"`
	NextBillingDate       string            `json:"next_billing_date"`
	Amount                string            `json:"amount"`
	CustomerVaultID       string            `json:"customer_vault_id"`
	DelayedCondition      string            `json:"delayed_condition"`
	MerchantDefinedFields map[string]string `json:"merchant_defined_fields"`
	PausedSubscription    any               `json:"paused_subscription"`
	Plan                  *EnrollmentPlan   `json:"plan"`
}

// EnrollmentEvidence joins an exact live schedule with its recurring report.
// Field JSON tags are persisted in billing_provider_intents.result_evidence.
type EnrollmentEvidence struct {
	VaultBillingID string                 `json:"vault_billing_id,omitempty"`
	Subscription   EnrollmentSubscription `json:"subscription"`
	OrderReference string                 `json:"order_reference"`
	PONumber       string                 `json:"po_number"`
	NextChargeDate string                 `json:"next_charge_date"`
}

// ScheduleAmountMinor parses the schedule's decimal recurring amount in currency.
func (e EnrollmentEvidence) ScheduleAmountMinor(currency string) (moneyutil.Cents, error) {
	amount := strings.TrimSpace(e.Subscription.Amount)
	if amount == "" && e.Subscription.Plan != nil {
		amount = strings.TrimSpace(e.Subscription.Plan.PlanAmount)
	}
	minor, err := moneyutil.DecimalToRailMinor(currency, amount)
	if err != nil || minor < 0 {
		return 0, fmt.Errorf("%w: schedule has no exact nonnegative amount", ErrReceiptMismatch)
	}
	return minor, nil
}

// CardSaleParams carries the inputs for a direct card sale on a rail (token or
// saved vault card).
type CardSaleParams struct {
	PaymentToken     string
	CustomerRef      string
	MethodRef        string
	AmountMinor      moneyutil.Cents
	Currency         string
	OrderRef         string
	OrderDescription string
	SaveCard         bool
	Billing          *CardVaultBilling
	ChargeContext    charge.Context
	// Card is optional server-entered card data (never set beside PaymentToken).
	Card *cardguard.Card
}

// CardSaleResult is the provider's synchronous response to a card sale.
type CardSaleResult struct {
	TransactionID        string
	NetworkTransactionID string
	CustomerVaultID      string
	BillingID            string
	Card                 models.Card
}

// RemoteSubscriptionMatch is one matching remote schedule returned by
// ScanRemoteSubscriptions.
type RemoteSubscriptionMatch struct {
	ID              string
	CustomerVaultID string
	PlanID          string
}

// ProxyGatewayTarget carries the armed gateway destination, credential, and
// opaque posture handle needed by a neutral custodian's ProxyCharger.
type ProxyGatewayTarget struct {
	Rail        models.Rail
	Destination string
	Secret      string
	Gateway     any
}

// RawCardChargeRequest describes one charge of a neutral-vault card forwarded
// through a custodian's DetokenizingTransport into a gateway that accepts raw
// card fields.
type RawCardChargeRequest struct {
	Target         PSPTarget
	Transport      custodians.DetokenizingTransport
	Source         custodians.ProxyChargeSource
	Request        charge.Request
	IdempotencyKey string
	Metadata       map[string]string
	// Recurring marks a recurring-flow charge (initial enrollment or MIT
	// renewal) requiring a saved card and recurring agreement.
	Recurring bool
	// Sale marks a customer-present sale returning the gateway refusal directly.
	Sale bool
}

// RawCardChargeResult is the normalized outcome of one raw-card charge.
type RawCardChargeResult struct {
	Result               charge.Result
	Refusal              *CardRefusal
	PaymentIntentID      string
	ChargeID             string
	ClientSecret         string
	RequiresAction       bool
	NetworkTransactionID string
	AdviceCode           string
	NetworkAdviceCode    string
	NetworkDeclineCode   string
}

// RawCardCharger is the gateway half of neutral-vault card charging: it builds
// a charge request whose card fields carry placeholders from
// DetokenizingTransport, forwards it through that transport, parses the
// gateway's answer into the rail's decline taxonomy, and verifies cards or
// ambiguous outcomes by reference.
type RawCardCharger interface {
	ChargeRawCard(ctx context.Context, req RawCardChargeRequest) (RawCardChargeResult, error)
	VerifyRawCard(ctx context.Context, target PSPTarget, transport custodians.DetokenizingTransport, src custodians.ProxyChargeSource, orderRef string, recurring bool) (string, error)
}

// CardCheckoutAdapter owns direct card-gateway checkout operations: account
// arming checks, direct sales, receipt/attempt/vault reads, issuer decline
// reads, remote schedule scans, enrollment receipts, and custodian proxy
// target arming.
type CardCheckoutAdapter interface {
	// CheckArmed verifies whether target can be armed for writes. Returns
	// (false, nil) when no account is declared; returns an error (preserving
	// *psphold.Held) when declared but unarmable.
	CheckArmed(ctx context.Context, target PSPTarget) (bool, error)
	// CheckWritable verifies that target is armed and not in readonly mode.
	CheckWritable(ctx context.Context, target PSPTarget) error
	// ProxyTarget arms the gateway destination and posture handle for a neutral
	// custodian proxy targeting target.
	ProxyTarget(ctx context.Context, target PSPTarget) (ProxyGatewayTarget, error)
	// SubmitCardSale submits one direct card sale (token or vaulted card).
	SubmitCardSale(ctx context.Context, target PSPTarget, params CardSaleParams) (CardSaleResult, error)
	// ReadCardSaleReceipt reads back qualified sale evidence by order reference
	// and optional transaction reference.
	ReadCardSaleReceipt(ctx context.Context, target PSPTarget, query CollectionReceiptQuery) (SaleEvidence, bool, error)
	// ReadOrderAttempts reads visible transactions under one accepted attempt.
	ReadOrderAttempts(ctx context.Context, target PSPTarget, orderRef, description string, amountMinor moneyutil.Cents, currency, customerRef, methodRef string, proxied bool) (OrderAttempts, error)
	// ReadVaultTransactions reads every transaction on customerRef since since.
	ReadVaultTransactions(ctx context.Context, target PSPTarget, customerRef string, since time.Time) ([]VaultTransaction, error)
	// ReadIssuerAnswer reads issuer decline evidence for one declined transaction.
	ReadIssuerAnswer(ctx context.Context, target PSPTarget, transactionID string, customerWaiting bool) decline.Evidence
	// ReadEnrollmentReceipt reads qualified schedule enrollment evidence.
	ReadEnrollmentReceipt(ctx context.Context, target PSPTarget, reference string, requireSingleBilling bool, customerRef, methodRef string) (EnrollmentEvidence, bool, error)
	// ScanRemoteSubscriptions scans the provider roster for live schedules
	// matching customerRef and planID.
	ScanRemoteSubscriptions(ctx context.Context, target PSPTarget, customerRef, planID string) ([]RemoteSubscriptionMatch, error)
	// ValidateNativeDecline verifies that a structured refusal matches a parsed
	// provider decline for the given frozen amount and currency.
	ValidateNativeDecline(refusal *CardRefusal, amountMinor moneyutil.Cents, currency string) (*CardRefusal, error)
	// VaultGone reports whether refusal indicates a missing vault confirmed by
	// a readback of customerRef.
	VaultGone(ctx context.Context, target PSPTarget, refusal *CardRefusal, customerRef string) bool
	// ReadTransactionCard returns the brand and last four digits reported by
	// the gateway for a declined transaction.
	ReadTransactionCard(ctx context.Context, target PSPTarget, transactionID string) (brand, last4 string, err error)
	// VerifySingleCardVault confirms that customerRef holds exactly one billing
	// entry matching methodRef and returns its billing ID.
	VerifySingleCardVault(ctx context.Context, target PSPTarget, customerRef, methodRef string) (string, error)
	// FindSuccessfulSaleByOrder finds an approved sale transaction ID by order ID.
	FindSuccessfulSaleByOrder(ctx context.Context, target PSPTarget, orderID string) (string, bool, error)
}

// 7. HostedCheckoutAdapter

// HostedCheckoutLine is one priced line on a hosted checkout session.
type HostedCheckoutLine struct {
	Name          string
	UnitAmount    moneyutil.Cents
	Currency      string
	Quantity      int64
	ProductID     string
	PriceID       string
	StripePriceID string
}

// HostedCheckoutRequest carries the inputs to open a provider-hosted checkout
// page (Stripe Checkout Session or CCBill FlexForm).
type HostedCheckoutRequest struct {
	OperationID        uuid.UUID
	MerchantID         uuid.UUID
	CustomerID         uuid.UUID
	UserID             string
	OrderID            string
	CustomerRef        string
	CustomerEmail      string
	CustomerUsername   string
	Mode               string // "payment" or "subscription"
	Currency           string
	AmountMinor        moneyutil.Cents
	Lines              []HostedCheckoutLine
	SuccessURL         string
	CancelURL          string
	ExpiresAt          time.Time
	IdempotencyKey     string
	Metadata           map[string]string
	FlexID             string
	RecurringOptionID  string
	BillingCycleDays   int
	SubscriptionPeriod time.Duration
}

// HostedCheckoutResult is the opened hosted checkout session/link.
type HostedCheckoutResult struct {
	SessionID string
	URL       string
	ExpiresAt time.Time
}

// HostedCheckoutSession is the provider state of a hosted checkout session.
type HostedCheckoutSession struct {
	ID            string
	Status        string
	PaymentStatus string
	PaymentIntent string
	Currency      string
	AmountTotal   int64
}

// HostedUpgradeRequest carries the inputs to open a provider-hosted
// subscription upgrade page (CCBill FlexForm upgrade).
type HostedUpgradeRequest struct {
	ExistingSubscriptionRef string
	FlexID                  string
	RecurringOptionID       string
	Currency                string
	CustomerID              string
	Email                   string
	Username                string
	PriceID                 string
	ProductID               string
	OldSubscriptionID       string
}

// HostedCheckoutAdapter opens, reads, expires, and upgrades provider-hosted
// checkout pages (Stripe Checkout Sessions and CCBill FlexForm).
type HostedCheckoutAdapter interface {
	CreateHostedCheckout(ctx context.Context, target PSPTarget, req HostedCheckoutRequest) (HostedCheckoutResult, error)
	ReadHostedCheckout(ctx context.Context, target PSPTarget, sessionID string) (HostedCheckoutSession, error)
	ExpireHostedCheckout(ctx context.Context, target PSPTarget, sessionID string) (HostedCheckoutSession, error)
	CreateHostedUpgrade(ctx context.Context, target PSPTarget, req HostedUpgradeRequest) (string, error)
	SaleSubscriptionMetadataKey() string
}

// 8. SubscriptionChangeAdapter & PriceMigrationPusher

// StripeSubscriptionSummary is a lightweight summary of a Stripe subscription
// (used for duplicate checks and migration reads).
type StripeSubscriptionSummary struct {
	ID              string
	Status          string
	PriceID         string
	LookupKey       string
	ItemID          string
	InternalPriceID string
	PeriodStart     int64
	PeriodEnd       int64
	ScheduleID      string
}

// StripeSubscriptionItemState is one Stripe subscription item (si_…) read back
// or returned by Stripe's Subscription Items API.
type StripeSubscriptionItemState struct {
	ID             string `json:"id"`
	SubscriptionID string `json:"subscription_id,omitempty"`
	PriceID        string `json:"price_id,omitempty"`
	Quantity       *int   `json:"quantity,omitempty"`
	Deleted        bool   `json:"deleted,omitempty"`
}

// StripeSubscriptionState is one Stripe subscription read back by its exact id.
// Field JSON tags are persisted in tier-change operation evidence.
type StripeSubscriptionState struct {
	ID              string                        `json:"id"`
	Status          string                        `json:"status"`
	ItemID          string                        `json:"item_id"`
	PriceID         string                        `json:"price_id"`
	Items           []StripeSubscriptionItemState `json:"items,omitempty"`
	InternalPriceID string                        `json:"internal_price_id,omitempty"`
	TierChangeKey   string                        `json:"tier_change_key,omitempty"`
	ScheduleID      string                        `json:"schedule_id,omitempty"`
	LatestInvoiceID string                        `json:"latest_invoice_id,omitempty"`
	PeriodStart     int64                         `json:"period_start,omitempty"`
	PeriodEnd       int64                         `json:"period_end,omitempty"`
}

// ErrTierChangeMismatch reports a provider object that exists but does not
// match the tier change operation's frozen terms.
var ErrTierChangeMismatch = errors.New("provider object does not match the tier change operation")

// MatchesPriceChange checks that s matches the frozen subscription, operation
// key, provider price, and local price.
func (s StripeSubscriptionState) MatchesPriceChange(subscriptionID, key, stripePriceID, internalPriceID string) error {
	switch {
	case subscriptionID == "" || s.ID != subscriptionID:
		return fmt.Errorf("%w: subscription %q is not %q", ErrTierChangeMismatch, s.ID, subscriptionID)
	case key == "" || s.TierChangeKey != key:
		return fmt.Errorf("%w: subscription %s does not carry this operation's key", ErrTierChangeMismatch, s.ID)
	case stripePriceID == "" || s.PriceID != stripePriceID:
		return fmt.Errorf("%w: subscription %s bills %q, not %q", ErrTierChangeMismatch, s.ID, s.PriceID, stripePriceID)
	case internalPriceID == "" || s.InternalPriceID != internalPriceID:
		return fmt.Errorf("%w: subscription %s maps to local price %q, not %q", ErrTierChangeMismatch, s.ID, s.InternalPriceID, internalPriceID)
	}
	return nil
}

// Period returns the subscription's current billing period, or ok=false.
func (s StripeSubscriptionState) Period() (start, end time.Time, ok bool) {
	if s.PeriodStart <= 0 || s.PeriodEnd <= s.PeriodStart {
		return time.Time{}, time.Time{}, false
	}
	return time.Unix(s.PeriodStart, 0).UTC(), time.Unix(s.PeriodEnd, 0).UTC(), true
}

// StripeSchedulePhase is one phase of a Stripe subscription schedule.
type StripeSchedulePhase struct {
	StartDate int64  `json:"start_date"`
	EndDate   int64  `json:"end_date"`
	PriceID   string `json:"price_id"`
	Quantity  int64  `json:"quantity"`
}

// StripeScheduleState is one Stripe subscription schedule read back by its
// exact id. Field JSON tags are persisted in tier-change operation evidence.
type StripeScheduleState struct {
	ID                string                `json:"id"`
	SubscriptionID    string                `json:"subscription_id"`
	Status            string                `json:"status"`
	EndBehavior       string                `json:"end_behavior,omitempty"`
	TierChangeKey     string                `json:"tier_change_key,omitempty"`
	PriceMigrationKey string                `json:"price_migration_key,omitempty"`
	Phases            []StripeSchedulePhase `json:"phases"`
}

// MatchesCreation checks a schedule adopted from the frozen subscription.
func (s StripeScheduleState) MatchesCreation(subscriptionID, currentPriceID string) error {
	switch {
	case subscriptionID == "" || s.SubscriptionID != subscriptionID:
		return fmt.Errorf("%w: schedule %s governs %q, not %q", ErrTierChangeMismatch, s.ID, s.SubscriptionID, subscriptionID)
	case s.Status == "canceled" || s.Status == "released" || s.Status == "completed":
		return fmt.Errorf("%w: schedule %s is %s", ErrTierChangeMismatch, s.ID, s.Status)
	case len(s.Phases) == 0 || currentPriceID == "" || s.Phases[0].PriceID != currentPriceID:
		return fmt.Errorf("%w: schedule %s does not start on price %q", ErrTierChangeMismatch, s.ID, currentPriceID)
	}
	return nil
}

// MatchesPhases checks a two-phase scheduled downgrade against frozen terms.
func (s StripeScheduleState) MatchesPhases(subscriptionID, key, currentPriceID, newPriceID string, periodEnd int64) error {
	if err := s.MatchesCreation(subscriptionID, currentPriceID); err != nil {
		return err
	}
	switch {
	case key == "" || s.TierChangeKey != key:
		return fmt.Errorf("%w: schedule %s does not carry this operation's key", ErrTierChangeMismatch, s.ID)
	case len(s.Phases) < 2 || newPriceID == "" || s.Phases[1].PriceID != newPriceID:
		return fmt.Errorf("%w: schedule %s does not continue on price %q", ErrTierChangeMismatch, s.ID, newPriceID)
	case s.Phases[1].Quantity != s.Phases[0].Quantity:
		return fmt.Errorf("%w: schedule %s continues with %d seats, not %d", ErrTierChangeMismatch, s.ID, s.Phases[1].Quantity, s.Phases[0].Quantity)
	case periodEnd <= 0 || s.Phases[0].EndDate != periodEnd:
		return fmt.Errorf("%w: schedule %s switches at %d, not %d", ErrTierChangeMismatch, s.ID, s.Phases[0].EndDate, periodEnd)
	}
	return nil
}

// StripePriceChangeParams carries frozen inputs for an immediate Stripe
// subscription price change.
type StripePriceChangeParams struct {
	SubscriptionID     string
	ItemID             string
	StripePriceID      string
	InternalPriceID    string
	Key                string
	ProrationBehavior  string
	BillingCycleAnchor string
	PaymentBehavior    string
}

// StripeSchedulePhasesParams carries frozen inputs for a two-phase Stripe
// schedule downgrade.
type StripeSchedulePhasesParams struct {
	ScheduleID            string
	Key                   string
	Current               StripeSchedulePhase
	NewPriceID            string
	BillingCycleDays      *int
	BillingIntervalMonths *int
}

// ScheduleCheckResult reports whether a legacy NMI gateway schedule can move
// to a new recurring amount.
type ScheduleCheckResult struct {
	ID              string
	CustomerVaultID string
	NextBillingDate string
	NamedPlanID     string
	PlanPayments    int
	PlanPaymentsRaw string
	AmountMinor     moneyutil.Cents
	AmountRaw       string
	AmountKnown     bool
	ReadOnly        bool
	Found           bool
}

// SubscriptionChangeAdapter executes provider-billed subscription changes
// (Stripe subscription/schedule updates & proration previews, NMI legacy
// schedule checks & amount updates).
type SubscriptionChangeAdapter interface {
	// Stripe provider-billed subscription changes:
	GetSubscriptionState(ctx context.Context, target PSPTarget, subscriptionID string) (StripeSubscriptionState, error)
	ChangeSubscriptionPrice(ctx context.Context, target PSPTarget, params StripePriceChangeParams) (StripeSubscriptionState, error)
	CreateScheduleFromSubscription(ctx context.Context, target PSPTarget, subscriptionID, key string) (StripeScheduleState, error)
	GetScheduleState(ctx context.Context, target PSPTarget, scheduleID string) (StripeScheduleState, error)
	SetSchedulePhases(ctx context.Context, target PSPTarget, params StripeSchedulePhasesParams) (StripeScheduleState, error)
	ListActiveSubscriptions(ctx context.Context, target PSPTarget, customerRef string) ([]StripeSubscriptionSummary, error)
	// NMI legacy schedule inspection and amount/plan push:
	InspectSchedule(ctx context.Context, target PSPTarget, subscriptionRef, currency string) (ScheduleCheckResult, error)
	UpdateScheduleAmount(ctx context.Context, target PSPTarget, subscriptionRef, currency string, amountMinor moneyutil.Cents, planPayments int) error
	UpdateSchedulePlan(ctx context.Context, target PSPTarget, subscriptionRef, planID string) error
	VerifyNamedPlan(ctx context.Context, target PSPTarget, planID, currency string, amountMinor moneyutil.Cents, hours, months *int) (bool, error)
}

// StripeCreateSubscriptionItemParams carries frozen inputs for POST /v1/subscription_items.
type StripeCreateSubscriptionItemParams struct {
	SubscriptionID    string
	StripePriceID     string
	Quantity          *int
	ProrationBehavior string
	IdempotencyKey    string
}

// StripeUpdateSubscriptionItemParams carries frozen inputs for POST /v1/subscription_items/{si_id}.
type StripeUpdateSubscriptionItemParams struct {
	ItemID            string
	StripePriceID     string
	Quantity          *int
	ProrationBehavior string
	IdempotencyKey    string
}

// StripeDeleteSubscriptionItemParams carries frozen inputs for DELETE /v1/subscription_items/{si_id}.
type StripeDeleteSubscriptionItemParams struct {
	ItemID            string
	ProrationBehavior string
	IdempotencyKey    string
}

// StripeSubscriptionItemAdapter executes provider-billed Stripe subscription
// item mutations (add, update, remove) through Stripe's Subscription Items API.
type StripeSubscriptionItemAdapter interface {
	CreateSubscriptionItem(ctx context.Context, target PSPTarget, params StripeCreateSubscriptionItemParams) (StripeSubscriptionItemState, error)
	UpdateSubscriptionItem(ctx context.Context, target PSPTarget, params StripeUpdateSubscriptionItemParams) (StripeSubscriptionItemState, error)
	DeleteSubscriptionItem(ctx context.Context, target PSPTarget, params StripeDeleteSubscriptionItemParams) (StripeSubscriptionItemState, error)
}

// PriceMigrationBlockedError reports a deterministic provider refusal when
// pushing a price migration to a provider-billed schedule.
type PriceMigrationBlockedError struct {
	Reason string
	Detail string
}

func (e *PriceMigrationBlockedError) Error() string {
	if e == nil {
		return "price migration push blocked"
	}
	if e.Detail != "" {
		return e.Reason + ": " + e.Detail
	}
	return e.Reason
}

// PriceMigrationPusher pushes a price migration to a provider-billed
// subscription schedule (Stripe schedule-at-period-end, NMI plan_amount flip).
type PriceMigrationPusher interface {
	PushPriceMigration(ctx context.Context, target PSPTarget, req PriceMigrationPushRequest) error
}

// PriceMigrationReleaser releases a provider-billed subscription schedule
// planted by a price migration when that migration is canceled, and reads
// subscription and schedule state for verification.
type PriceMigrationReleaser interface {
	GetSubscriptionState(ctx context.Context, target PSPTarget, subscriptionID string) (StripeSubscriptionState, error)
	GetScheduleState(ctx context.Context, target PSPTarget, scheduleID string) (StripeScheduleState, error)
	ReleaseSubscriptionSchedule(ctx context.Context, target PSPTarget, scheduleID, idempotencyKey string) (StripeScheduleState, error)
}

// PriceMigrationPushRequest carries the frozen terms of one subscription price
// migration push.
type PriceMigrationPushRequest struct {
	Subscription          *models.Subscription
	SourceProviderRef     string // Stripe current price ID when pushing to Stripe
	TargetProviderRef     string // Stripe target price ID when pushing to Stripe
	TargetCurrency        string
	TargetAmountNative    int64
	BillingCycleDays      *int
	BillingIntervalMonths *int
	IdempotencyKey        string
}
