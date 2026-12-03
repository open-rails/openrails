package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

type CreateMembershipParams struct {
	// ProviderBill is finalized evidence; its payment and invoice are recorded atomically with these local effects.
	ProviderBill *observed.Bill
	// ExistingInvoiceID is the billing invoice being fulfilled, when one already
	// exists. Provider correlation references in metadata are not invoice IDs.
	ExistingInvoiceID *uuid.UUID

	// InitialPaymentReversal records a captured initial engine payment whose
	// refund/dispute already exists at first readback. It creates accounting and
	// a canceled agreement without granting access or announcing activation.
	InitialPaymentReversal string

	// PaymentCustodian is the frozen credential custody of the accepted payment.
	PaymentCustodian string
	// Prepared is supplied by a qualified durable initial-enrollment operation.
	// CanonicalPriceID is the provider-price projection of an accepted native
	// NMI enrollment after its catalog migration. Its qualified intent validates
	// that projection; Prepared.PriceID still owns the original financial facts.
	CanonicalPriceID      *uuid.UUID
	Prepared              *InitialMembershipTerms
	UserID                string
	PriceID               uuid.UUID
	Rail                  models.Rail
	RailSubscriptionID    *string
	CurrentPeriodStartsAt *time.Time
	CurrentPeriodEndsAt   *time.Time
	// StartedAt is when the subscription began as its provider states it,
	// for one OpenRails records after it began (nil: it begins with its first
	// period). StartUnknown is one whose provider states no start: it starts
	// at its first period, the earliest evidence. Neither begins a membership
	// here, so neither is announced as started.
	StartedAt      *time.Time
	StartUnknown   bool
	TransactionID  string
	Amount         int64
	AmountProvided bool
	Currency       string
	// PurchasedAt is the provider's transaction time; nil => the payment row
	// records now() (no provider timestamp).
	PurchasedAt     *time.Time
	PaymentMetadata map[string]any
	// ProviderOrderRef is the NMI order an enrollment sale carried.
	ProviderOrderRef string
	// Paid is what an invoice's charge took for this membership, for its
	// premium_started receipt only: the invoice records the payment.
	Paid *Paid
	// Succeeds is the membership this one replaces (a Solana tier change),
	// whose checkout it keeps; an engine upgrade names it in
	// Prepared.Replaces.
	Succeeds *uuid.UUID
}

// succeeds is the membership the new one replaces, nil when none.
func (p *CreateMembershipParams) succeeds() *uuid.UUID {
	if p.Succeeds != nil {
		return p.Succeeds
	}
	if p.Prepared != nil && p.Prepared.Replaces != nil {
		return &p.Prepared.Replaces.SubscriptionID
	}
	return nil
}

// Paid is an amount a charge took, in micros of Currency.
type Paid struct {
	Amount   int64
	Currency string
}

type RenewMembershipParams struct {
	// ProviderBill identifies a verified provider obligation and its actual settlement.
	ProviderBill *observed.Bill

	// PreviousPeriodEnd is the accepted engine obligation boundary. A recovery
	// purchase may start later; native renewals leave this nil and retain their
	// existing PeriodStart fence.
	PreviousPeriodEnd *time.Time
	// PaymentCustodian stamps the credential form actually used by an accepted
	// engine charge; empty preserves the native provider default.
	PaymentCustodian string
	// PaymentPSPID is the accepted platform renewal account, independent of
	// Prepared.PSPID, which retains the subscription identity.
	PaymentPSPID uuid.UUID
	// PaymentMethodID is the saved method an accepted engine charge used; its
	// card stamps the payment.
	PaymentMethodID uuid.UUID
	// Prepared is supplied only by an accepted durable recurring-charge operation.
	// Observed provider renewals use the ordinary catalog-convergence path.
	Prepared              *RenewalTerms
	Rail                  models.Rail
	RailSubscriptionID    string
	CurrentPeriodStartsAt *time.Time
	CurrentPeriodEndsAt   *time.Time
	TransactionID         string
	Amount                int64
	AmountProvided        bool
	Currency              string
	// PurchasedAt is the provider's transaction time; nil => the payment row
	// records now() (no provider timestamp).
	PurchasedAt               *time.Time
	PaymentMetadata           map[string]any
	AllowTerminalReactivation bool
	// KeepCanceled grants an accepted engine period without resuming renewal.
	KeepCanceled bool
}

type ReactivateMembershipParams struct {
	Rail                      models.Rail
	RailSubscriptionID        string
	CurrentPeriodEndsAt       *time.Time
	AllowTerminalReactivation bool
	// Guard runs in the reactivation's transaction on the locked row before
	// it changes; an error refuses the reactivation.
	Guard func(ctx context.Context, d *db.DB, locked *models.Subscription) error
}

type ResumeMembershipParams struct {
	SubscriptionID uuid.UUID
	// Within runs in the resume's transaction, after the row is resumed: the
	// provider write the resume needs commits with it. canceledAt is when the
	// locked row was canceled.
	Within func(ctx context.Context, tx pgx.Tx, resumed *models.Subscription, canceledAt time.Time) error
}

var ErrTerminalTransitionBlocked = errors.New("terminal-to-active transition blocked by lifecycle policy")

type TerminalTransitionBlockedError struct {
	SubscriptionID uuid.UUID
	Rail           models.Rail
	FromStatus     models.SubscriptionStatus
	ToStatus       models.SubscriptionStatus
	CancelType     string
	Trigger        string
	Reason         string
}

func (e *TerminalTransitionBlockedError) Error() string {
	if e == nil {
		return ErrTerminalTransitionBlocked.Error()
	}
	return fmt.Sprintf("%v: trigger=%s subscription_id=%s rail=%s from=%s to=%s cancel_type=%s reason=%s",
		ErrTerminalTransitionBlocked,
		e.Trigger,
		e.SubscriptionID,
		e.Rail,
		e.FromStatus,
		e.ToStatus,
		e.CancelType,
		e.Reason,
	)
}

func (e *TerminalTransitionBlockedError) Unwrap() error {
	return ErrTerminalTransitionBlocked
}

type CancelMembershipParams struct {
	SubscriptionID     *uuid.UUID
	Rail               *models.Rail
	RailSubscriptionID *string
	CancelType         models.CancelType
	// Reason is a staff member's or the system's, kept on the cancel decision.
	Reason       *string
	RevokeAccess bool
	// EndedReason is the premium_ended fact's reason; empty is CancelType's.
	EndedReason PremiumEndReason
	// RefuseOwnedRenewal refuses a customer or merchant cancel while a Solana
	// renewal pull is submitted.
	RefuseOwnedRenewal bool
	// Requested is a cancel the customer or the merchant asked for. It is
	// their decision, not one drawn from provider evidence, so neither
	// provider recovery nor a readonly posture holds it.
	Requested bool
}

// RenewalFailureID is the FailureID of a renewal that failed for cause
// before any provider attempt: one per subscription, cause and period.
func RenewalFailureID(sub *models.Subscription, cause string) uuid.UUID {
	key, at := "renewal_failure:"+cause, uuidutil.TimeOf(sub.ID)
	if sub.CurrentPeriodEndsAt != nil {
		key, at = key+":"+sub.CurrentPeriodEndsAt.UTC().Format(time.RFC3339Nano), *sub.CurrentPeriodEndsAt
	}
	return uuidutil.DerivedV7(at, sub.ID, key)
}

// CancelIssuerDeferred is the cancel reason of a case the issuer's advice
// kept deferring until the next renewal: not paid, rather than a card that
// failed.
const CancelIssuerDeferred = "issuer_deferred"

// CancelResumeCutoff is the cancel reason of a subscription whose renewal
// missed during a pause was found unpaid more than six months after its last
// paid period began: it ends unpaid, never charged.
const CancelResumeCutoff = "unpaid_past_resume_cutoff"

type FailMembershipParams struct {
	// Prepared preserves the accepted engine charge cadence for retry policy.
	// Native provider failures leave this nil.
	Prepared *RenewalTerms
	// DeclinedMethodRef is the stored card handle the declined charge used.
	DeclinedMethodRef string
	Rail              models.Rail
	SubscriptionID    *uuid.UUID
	FailureReason     *string
	FailureCode       *string
	// Classified is the provider's whole answer classified
	// (decline.ClassifyEvidence: its issuer code and text with the rail's
	// code), which decides a try-again answer's quick ladder; nil classifies
	// FailureCode alone.
	Classified *decline.Result
	// FailureID is the durable identity of the provider attempt, intent or
	// decline, required: a replay keeps the same notification; distinct
	// retries use distinct IDs.
	FailureID uuid.UUID
	// DeclinedAt is when the decline happened; zero means now. The retry
	// schedule runs from it, so a decline seen late keeps the same retry days.
	DeclinedAt time.Time
	// RetryAfter is the network's earliest retry after the decline
	// (Mastercard's MAC 24 to 30); zero for none. It delays the next retry,
	// and the case's end moves with it (collection.Policy.CaseEnd), so every
	// attempt the merchant's policy allows still runs, up to the next renewal:
	// a retry advised past it ends the case as exhausted (issuer_deferred).
	RetryAfter time.Duration
	// CustomerAttempt excludes a retryable customer decline from the schedule.
	CustomerAttempt bool
	// Terminal requests immediate cancellation (entitlements revoked, no
	// further retries) without incrementing the retry count. It is a request:
	// without TerminalCertainty the row parks as `unknown` instead.
	Terminal bool
	// Decline is the dunning action of the rail's decline code
	// (decline.Classify). The zero value retries, the safe default without a
	// code. FixPaymentMethod stops charging but keeps the subscription and its
	// entitlements; NonRecoverable is terminal, still gated on
	// TerminalCertainty and TerminalBlocked. No value deletes a stored payment
	// method.
	Decline decline.Action
	// TerminalCertainty names the evidence for a terminal outcome (a
	// collection.Certainty* constant). A terminal cancel revokes entitlements
	// and queues the irreversible cancel of the rail schedule (never the stored
	// payment method), so it needs provider truth, a non-retryable decline or
	// exhausted real attempts. Empty ⇒ FailMembership parks the row as
	// `unknown`, access intact, for provider verification.
	TerminalCertainty string
	// AttemptRecorded marks a real, recorded charge attempt (payment_attempts)
	// under this failure; only such attempts can exhaust the schedule.
	AttemptRecorded bool
	// TerminalBlocked, when non-empty, is the operator kill-switch reason
	// (destructive.Gate.Check). It overrides any certainty: the row parks and no
	// provider delete is queued.
	TerminalBlocked string
	// HoldTerminal, when set, is asked once a certain terminal outcome is
	// reached and TerminalBlocked is empty: a hold with a reason holds it as
	// TerminalBlocked would.
	HoldTerminal func() TerminalHold
	// Expect, when set, must accept the locked row and its dunning case, or
	// the failure is not recorded: the row moved since the caller decided.
	Expect func(*models.Subscription, collection.Case) bool
	// GraceEndsAt dates the grace of a provider-seen decline: when NMI's own
	// next charge is the retry, the case waits for it until then.
	GraceEndsAt time.Time
}

// TerminalHold is why a terminal outcome waits, and what lets it apply.
// Stale is a record that stops short of the decision: the row awaits its
// provider, and the PSP's known-through, not a finding, reports it.
type TerminalHold struct {
	Reason string
	Remedy string
	Stale  bool
	// Cause is the merchant's control that holds it, when one does: the
	// outcome waits under that cause's finding, and its release runs the
	// due pass again.
	Cause blocks.Cause
}

// SwitchRemedy lets an outcome the destructive switch holds apply.
const SwitchRemedy = "Arm the merchant's destructive actions (`openrails merchant destructive arm --merchant <name> --by <you> --reason <why>`) to let it end, or end it by hand."

func NormalizeCancelType(cancelType *models.CancelType) string {
	if cancelType == nil {
		return ""
	}
	return string(*cancelType)
}

func TerminalCancelReason(subscription *models.Subscription) (string, bool) {
	if subscription == nil {
		return "", false
	}
	if subscription.Status != models.StatusCanceled {
		return "", false
	}
	if subscription.ProviderEndedAt != nil {
		return "provider_ended", true // OpenRails ended it at its provider
	}
	if subscription.CancelType != nil && subscription.CancelType.TerminalUnder(subscription.CollectionPolicy) {
		return fmt.Sprintf("cancel_type=%s", *subscription.CancelType), true
	}
	return "", false
}
