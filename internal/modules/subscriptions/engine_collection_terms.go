package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// TypeSubscriptionCollection identifies an accepted engine renewal.
const TypeSubscriptionCollection = "subscription_collection"

// SubscriptionCollectionPayload is one accepted engine renewal. PreviousPeriodEnd
// fences the old obligation even when the purchased period starts after a gap.
type SubscriptionCollectionPayload struct {
	RecoveryProbe bool `json:"recovery_probe,omitempty"`
	// InvoiceCaptchaSubjects preserves the initiating request's captcha subjects
	// (no address: a keyed hash of it) for worker completion.
	InvoiceCaptchaSubjects   []string                  `json:"order_captcha_subjects,omitempty"`
	Initiator                charge.Initiator          `json:"initiator"`
	RequestedPaymentMethodID *uuid.UUID                `json:"requested_payment_method_id,omitempty"`
	Renewal                  RenewalTerms              `json:"renewal"`
	PreviousPeriodEnd        time.Time                 `json:"previous_period_end"`
	AcceptedAt               time.Time                 `json:"accepted_at"`
	PaymentMethodID          uuid.UUID                 `json:"payment_method_id"`
	Instrument               payments.FrozenInstrument `json:"instrument"`
	CustodianBinding         custodians.FrozenBinding  `json:"custodian_binding,omitempty"`
	Attempt                  int                       `json:"attempt"`
	FailureCount             int                       `json:"failure_count"`
	CreditedAmount           int64                     `json:"credited_amount,omitempty"`
	AmountMinor              moneyutil.Cents           `json:"amount_minor,string"`
	OrderReference           string                    `json:"order_reference"`
	// InvoiceID is the renewal invoice this collection is an attempt on.
	InvoiceID uuid.UUID `json:"order_id,omitzero"`
}

// ChargeAmount returns the net cash charge sent to the rail after any prepaid
// fiat credit offset drawn onto the renewal invoice.
func (p SubscriptionCollectionPayload) ChargeAmount() int64 {
	return max(p.Renewal.Amount-p.CreditedAmount, 0)
}

// SubscriptionCollectionDescription correlates a gateway transaction with one
// attempt while OrderReference remains shared by every attempt of the period.
func SubscriptionCollectionDescription(operationID uuid.UUID) string {
	return subscriptionCollectionDescriptionPrefix + operationID.String()
}

const subscriptionCollectionDescriptionPrefix = "OpenRails renewal "

// ParseSubscriptionCollectionDescription is the operation an engine renewal's
// provider description names.
func ParseSubscriptionCollectionDescription(description string) (uuid.UUID, bool) {
	rest, ok := strings.CutPrefix(description, subscriptionCollectionDescriptionPrefix)
	if !ok {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(rest)
	return id, err == nil && id != uuid.Nil && SubscriptionCollectionDescription(id) == description
}

func SubscriptionCollectionKey(id uuid.UUID, previousPeriodEnd time.Time, attempt int) string {
	return fmt.Sprintf("%s:%s:%s:attempt-%d", TypeSubscriptionCollection, id, previousPeriodEnd.UTC().Format(time.RFC3339Nano), attempt)
}

// RenewalCollectionInProgress reports whether sub's renewal at its current
// period end has a collection that did not fail, nor was discarded or superseded.
func RenewalCollectionInProgress(ctx context.Context, q *gen.Queries, sub *models.Subscription) (bool, error) {
	previous, err := q.GetLatestSubscriptionCollectionForPeriod(ctx, gen.GetLatestSubscriptionCollectionForPeriodParams{
		MerchantID: sub.MerchantID, SubscriptionID: sub.ID, PreviousPeriodEnd: sub.CurrentPeriodEndsAt.UTC(),
	})
	if db.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch previous.Status {
	case models.OperationFailed, "discarded", "superseded":
		return false, nil
	default:
		return true, nil
	}
}

var ErrRenewalElapsed = errors.New("the renewal period and its grace elapsed; automatic collection requires operator reconciliation")

// SelectEngineRenewalPeriod preserves the original due period through a short
// outage, admitted until EngineRenewalAdmissionEnd. Past it, recovery requires
// an explicit decision; a due scan must not silently reset the billing schedule
// or collect old debt. Already accepted operations retain their frozen terms for
// receipt recovery.
func SelectEngineRenewalPeriod(terms RenewalTerms, status models.SubscriptionStatus, admittedAt time.Time) (RenewalTerms, error) {
	if err := terms.Validate(); err != nil {
		return terms, err
	}
	if admittedAt.IsZero() || admittedAt.Before(terms.PeriodStart) {
		return terms, errors.New("engine renewal is not due")
	}
	end, err := EngineRenewalAdmissionEnd(status, terms.PeriodStart, terms.PeriodEnd)
	if err != nil {
		return terms, err
	}
	if !end.After(admittedAt) {
		return terms, ErrRenewalElapsed
	}
	return terms, nil
}

// EngineRenewalAdmissionEnd is when the due period from start to end of a
// subscription in status can no longer be collected: its end, or, for an
// active subscription, start plus its renewal grace when later. An active
// member's renewal grace keeps access from start to at least that instant,
// so a late pass charges only a period its member held. A dunned one's access
// may have ended at its decline, and its case ends with the period.
func EngineRenewalAdmissionEnd(status models.SubscriptionStatus, start, end time.Time) (time.Time, error) {
	if status != models.StatusActive {
		return end, nil
	}
	grace, err := EngineRenewalGrace(end.Sub(start))
	if err != nil {
		return time.Time{}, err
	}
	if graceEnd := start.Add(grace); graceEnd.After(end) {
		return graceEnd, nil
	}
	return end, nil
}

func DecodeSubscriptionCollectionPayload(in gen.BillingAction) (SubscriptionCollectionPayload, error) {
	var p SubscriptionCollectionPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return p, err
	}
	if p.InvoiceID == uuid.Nil && in.InvoiceID != nil && *in.InvoiceID != uuid.Nil {
		p.InvoiceID = *in.InvoiceID
	}
	if err := p.Renewal.Validate(); err != nil {
		return p, err
	}
	if err := p.Instrument.Validate(); err != nil {
		return p, err
	}
	if err := payments.ValidateEngineInstrument(in.Rail, p.Instrument, p.CustodianBinding); err != nil {
		return p, err
	}
	if err := payments.ValidateRenewalMandate(p.Instrument); err != nil {
		return p, err
	}
	// A renewal through a neutral vault's proxy is addressed to that vault;
	// one a PSP's own vault holds, to none.
	sameCustodian := in.CardVaultID == nil
	if p.Instrument.Proxied() {
		sameCustodian = in.CardVaultID != nil && *in.CardVaultID == p.Instrument.CustodianID
	}
	if in.ID == uuid.Nil || in.MerchantID == uuid.Nil || in.IntentType != TypeSubscriptionCollection || in.SubscriptionID == nil || *in.SubscriptionID != p.Renewal.SubscriptionID || in.PriceID == nil || *in.PriceID != p.Renewal.PriceID || in.PspID == nil || *in.PspID != p.Instrument.PSPID || !sameCustodian {
		return p, errors.New("engine renewal operation contradicts accepted scope")
	}
	if desc, ok := custodians.DescriptorOf(p.Instrument.Custodian); (!ok || (!desc.PortableAcrossPSPs && (desc.Bound || in.FailoverGroupID == nil))) && p.Instrument.PSPID != p.Renewal.PSPID {
		return p, errors.New("provider held renewal cannot change its account")
	}
	if p.PaymentMethodID == uuid.Nil || p.Attempt < 0 || p.FailureCount < 0 || p.AcceptedAt.IsZero() || p.PreviousPeriodEnd.IsZero() || p.AcceptedAt.Before(p.PreviousPeriodEnd) {
		return p, errors.New("engine renewal lacks recurring custody or admission identity")
	}
	if !p.Renewal.PeriodStart.Equal(p.PreviousPeriodEnd) {
		return p, errors.New("engine renewal period is not the accepted due period")
	}

	baseAttempt := p.Attempt
	if in.FailoverHop > 0 {
		baseAttempt = p.Attempt - int(in.FailoverHop)
		if baseAttempt < 0 {
			return p, errors.New("engine renewal failover hop exceeds attempt ordinal")
		}
	}
	key := SubscriptionCollectionKey(p.Renewal.SubscriptionID, p.PreviousPeriodEnd, baseAttempt)
	if in.FailoverHop > 0 {
		key = fmt.Sprintf("%s:hop:%d", key, in.FailoverHop)
	}
	if p.Initiator == charge.InitiatorCustomer {
		baseKey := in.IdempotencyKey
		if in.FailoverHop > 0 {
			suffix := fmt.Sprintf(":hop:%d", in.FailoverHop)
			if !strings.HasSuffix(baseKey, suffix) {
				return p, errors.New("engine customer retry failover key lacks hop suffix")
			}
			baseKey = strings.TrimSuffix(baseKey, suffix)
		}
		if in.Origin != "user" || in.Actor == nil || *in.Actor != p.Renewal.CustomerID.String() || !payments.CustomerPaymentKeyValid(TypeManualRebill, p.Renewal.CustomerID, baseKey) {
			return p, errors.New("engine customer retry lacks its accepted customer action")
		}
		key = in.IdempotencyKey
		if p.RequestedPaymentMethodID != nil && *p.RequestedPaymentMethodID != p.PaymentMethodID {
			return p, errors.New("engine customer retry substituted its method")
		}
	} else if p.Initiator != charge.InitiatorMerchant || in.Origin != "system" || p.RequestedPaymentMethodID != nil {
		return p, errors.New("engine renewal initiation is invalid")
	}
	if in.IdempotencyKey != key || p.OrderReference != ObligationOrderReference(p.Renewal.SubscriptionID, p.PreviousPeriodEnd) {
		return p, errors.New("engine renewal key contradicts accepted attempt")
	}
	if err := moneyutil.RequireFiatCurrency(p.Renewal.Currency); err != nil {
		return p, err
	}
	if p.CreditedAmount < 0 || p.CreditedAmount >= p.Renewal.Amount {
		return p, errors.New("engine renewal credited amount contradicts accepted terms")
	}
	minor, err := moneyutil.NativeToRailMinorExact(p.Renewal.Currency, p.ChargeAmount())
	if err != nil || minor != p.AmountMinor {
		return p, errors.New("engine renewal amount contradicts accepted terms")
	}
	return p, nil
}

// EngineCollectionDue checks current scheduling eligibility for a fresh
// attempt; c/hasCase is its open renewal invoice case. Customer retries bypass
// a future backoff, never the absence of a retry schedule.
func EngineCollectionDue(sub *models.Subscription, c collection.Case, hasCase bool, at time.Time, customer bool) bool {
	if !EngineRenewalDue(sub, at) {
		return false
	}
	awaiting := collection.DeriveDunningState(sub.Status, sub.CollectionPolicy, c, hasCase) == models.DunningStateAwaitingMethod
	next := c.NextAttemptAt
	if customer {
		return sub.Status == models.StatusPastDue && (next != nil || awaiting)
	}
	// An active renewal waits for its invoice's next attempt when set: a held
	// refusal's backoff.
	if sub.Status == models.StatusActive {
		return next == nil || !next.After(at)
	}
	return sub.Status == models.StatusPastDue && !awaiting && next != nil && !next.After(at)
}

// EngineRenewalDue reports a live engine renewal whose period has ended.
// Subscriptions configured with ConsolidateWithUsage renew onto the customer's
// period usage invoice instead of standalone renewal collection.
func EngineRenewalDue(sub *models.Subscription, at time.Time) bool {
	return sub != nil && !sub.ConsolidateWithUsage && !sub.CancelAtPeriodEnd && sub.CanceledAt == nil && sub.DeletionScheduledAt == nil && sub.CurrentPeriodEndsAt != nil && !sub.CurrentPeriodEndsAt.After(at) &&
		(sub.Status == models.StatusActive || sub.Status == models.StatusPastDue)
}

// AuthenticationDeadline is when an unanswered issuer challenge on this
// renewal is abandoned: acceptance plus the grace of the renewal's period.
func (p SubscriptionCollectionPayload) AuthenticationDeadline() (time.Time, error) {
	grace, err := EngineRenewalGrace(p.Renewal.PeriodEnd.Sub(p.Renewal.PeriodStart))
	if err != nil {
		return time.Time{}, err
	}
	return p.AcceptedAt.Add(grace), nil
}
