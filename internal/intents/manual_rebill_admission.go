package intents

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/rails"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// EnqueueScheduledManualRebill accepts one immutable dunning attempt while
// holding the subscription lock, for its operation's own job to run. The same
// operation owns preparation, submission, recovery and lifecycle effects;
// there is no second dunning lease to infer ownership.
func EnqueueScheduledManualRebill(ctx context.Context, database *db.DB, clock clockwork.Clock, subscriptionID uuid.UUID) (gen.BillingAction, error) {
	row, _, err := enqueueManualRebill(ctx, database, clock, subscriptionID, uuid.Nil, "", nil)
	return row, err
}

// ResumedRecoveryReason is the origin reason of a resumed case's attempt the
// due pass admits at, naming its budget day (UTC): the merchant's daily
// budget counts them (CountResumedAttempts).
func ResumedRecoveryReason(at time.Time) string {
	return "resumed recurring recovery, budget day " + at.UTC().Format(time.DateOnly)
}

var (
	ErrRebillNotRetryable     = errors.New("subscription is not retryable")
	ErrRebillNearNextBill     = errors.New("scheduled rebill is within 72 hours of NMI's next scheduled rebill")
	ErrRebillInProgress       = errors.New("subscription has an unresolved payment operation")
	ErrRebillKeyConflict      = errors.New("retry key belongs to a different accepted request")
	ErrRebillUnsupported      = errors.New("customer-present retry is unsupported for this subscription")
	ErrDuplicateSiblingActive = fmt.Errorf("%w: customer already holds another live active sibling subscription for this product or tier group", ErrRebillNotRetryable)
)

// EnqueueCustomerManualRebill shares the scheduled admission lock and
// ownership. The HTTP command supplies customerID only after verifying the
// customer's own action.
func EnqueueCustomerManualRebill(ctx context.Context, database *db.DB, clock clockwork.Clock, subscriptionID, customerID uuid.UUID, clientKey string, method *uuid.UUID) (gen.BillingAction, bool, error) {
	if customerID == uuid.Nil || strings.TrimSpace(clientKey) == "" || len(clientKey) > 255 {
		return gen.BillingAction{}, false, errors.New("customer and a 1-255 byte idempotency key required")
	}
	if method != nil && *method == uuid.Nil {
		return gen.BillingAction{}, false, errors.New("payment method is invalid")
	}
	return enqueueManualRebill(ctx, database, clock, subscriptionID, customerID, payments.CustomerPaymentKey(subscriptions.TypeManualRebill, customerID, strings.TrimSpace(clientKey)), method)
}

func enqueueManualRebill(ctx context.Context, database *db.DB, clock clockwork.Clock, subscriptionID, customerID uuid.UUID, customerKey string, requestedMethod *uuid.UUID) (gen.BillingAction, bool, error) {
	var accepted gen.BillingAction
	replayed := false
	var skippedErr error
	customer := customerKey != ""
	now := timeutil.FirstClock(clock).Now()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return accepted, replayed, err
	}
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := database.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, subscriptionID)
		if err != nil {
			return err
		}
		if customer {
			if sub.CustomerID != customerID {
				return pgx.ErrNoRows
			}
			prior, err := d.Gen(ctx).GetActionByIdempotencyKey(ctx, gen.GetActionByIdempotencyKeyParams{MerchantID: mid.UUID(), IdempotencyKey: customerKey})
			if err == nil {
				if prior.IntentType != subscriptions.TypeManualRebill {
					return ErrRebillKeyConflict
				}
				p, err := subscriptions.DecodeManualRebillPayload(prior)
				if err != nil {
					return err
				}
				if p.Renewal.SubscriptionID != subscriptionID || p.Renewal.CustomerID != customerID || p.Initiator != charge.InitiatorCustomer || !sameOptionalID(p.RequestedPaymentMethodID, requestedMethod) {
					return ErrRebillKeyConflict
				}
				accepted, replayed = prior, true
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		// An unresolved attempt retains ownership even if a webhook or an
		// operator has changed the current lifecycle meanwhile.
		active, err := d.Gen(ctx).GetUnresolvedManualRebill(ctx, gen.GetUnresolvedManualRebillParams{MerchantID: mid.UUID(), SubscriptionID: subscriptionID})
		if err == nil {
			res, cerr := ResolveConflict(ctx, d.Gen(ctx), mid.UUID(), active, ConflictPolicy{
				CustomerInitiated: customer,
				SupersedeReason:   "superseded by customer self-service retry",
				InProgressError:   ErrRebillInProgress,
				SkipCheck: func(ctx context.Context) (string, error, error) {
					return manualRebillSkipReason(ctx, d, mid.UUID(), sub, active, now)
				},
			})
			switch res {
			case ConflictSuperseded:
				// Superseded cleanly; fall through to admit customer retry.
			case ConflictSkipped:
				skippedErr = cerr
				return nil
			default:
				if cerr != nil {
					return cerr
				}
				accepted = active
				return nil
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		c, _, err := subscriptions.LockCase(ctx, d, sub)
		if err != nil {
			return err
		}
		if !customer && c.ResumedAt != nil && !c.Attempted() {
			// A resumed case's window runs from its first own attempt; do not
			// advance it while readonly or limited writes hold execution.
			if !(controls.View{DB: d}).Posture(ctx, mid.UUID()).Limited() {
				at := now
				c.ResumedAt = &at
				if err := subscriptions.SaveCase(ctx, d, sub.MerchantID, c, now); err != nil {
					return err
				}
			}
		}
		quote, err := quoteRebill(ctx, d, sub, now, customer, requestedMethod)
		if err != nil {
			return err
		}
		if customer {
			if err := AdmitCustomerRetry(ctx, d, sub, quote.method.ID); err != nil {
				return err
			}
		}
		key := subscriptions.ManualRebillIdempotencyKey(sub.ID, *sub.CurrentPeriodEndsAt, string(sub.Rail), quote.payload.Attempt)
		origin, reason := OriginSystem, "scheduled recurring recovery"
		if c.ResumedAt != nil {
			reason = ResumedRecoveryReason(now)
		}
		actor := ""
		var subjects []string
		if customer {
			key, origin, reason = customerKey, OriginUser, "verified customer subscription retry"
			actor = customerID.String()
			subjects = InvoiceCaptchaSubjects(ctx)
		}
		p := quote.payload
		p.InvoiceCaptchaSubjects = subjects
		store := NewStore(d)
		terms, windowEnd, initiator, ordinal := p.Renewal, quote.windowEnd, p.Initiator, p.Attempt
		amount := terms.Amount
		methodID := quote.method.ID
		custID := sub.CustomerID
		invID := p.InvoiceID
		if invID == nil {
			if inv, ok, invErr := subscriptions.CaseInvoiceFor(ctx, d, sub); invErr == nil && ok {
				id := inv.ID
				invID = &id
			}
		}
		accepted, err = store.Enqueue(ctx, EnqueueParams{
			MerchantID: mid.UUID(), Provider: p.Rail, IntentType: subscriptions.TypeManualRebill,
			SubscriptionID: &sub.ID, PriceID: &terms.PriceID,
			PaymentMethodID: &methodID, CustomerID: &custID, InvoiceID: invID,
			Amount: &amount, Currency: terms.Currency,
			PspID: sub.PspID, Payload: p, IdempotencyKey: key, NextAttemptAt: now,
			Origin: origin, OriginReason: reason, Actor: actor, ExpiresAt: &windowEnd, Inline: customer,
		})
		if err != nil {
			return err
		}
		if accepted.IntentType != subscriptions.TypeManualRebill {
			return ErrRebillKeyConflict
		}
		canonical, err := subscriptions.DecodeManualRebillPayload(accepted)
		if err != nil {
			return err
		}
		if canonical.Renewal.SubscriptionID != sub.ID || canonical.Renewal.CustomerID != sub.CustomerID || canonical.Initiator != initiator || (customer && !sameOptionalID(canonical.RequestedPaymentMethodID, requestedMethod)) || (!customer && canonical.Attempt != ordinal) || !canonical.Renewal.PeriodStart.Equal(*sub.CurrentPeriodEndsAt) {
			return ErrRebillKeyConflict
		}
		return nil
	})
	if err == nil && skippedErr != nil {
		return gen.BillingAction{}, false, skippedErr
	}
	return accepted, replayed, err
}

func manualRebillSkipReason(ctx context.Context, d *db.DB, merchantID uuid.UUID, sub *models.Subscription, active gen.BillingAction, now time.Time) (string, error, error) {
	hasSibling, err := d.Gen(ctx).HasActiveSiblingSubscription(ctx, gen.HasActiveSiblingSubscriptionParams{
		MerchantID:     merchantID,
		CustomerID:     sub.CustomerID,
		SubscriptionID: sub.ID,
	})
	if err != nil {
		return "", nil, err
	}
	if hasSibling {
		return "manual rebill skipped: customer already holds another live active sibling subscription", ErrDuplicateSiblingActive, nil
	}
	if sub.CurrentPeriodEndsAt != nil {
		if c, ok, cerr := subscriptions.LockCase(ctx, d, sub); cerr != nil {
			return "", nil, cerr
		} else if ok {
			nextBillingAt, nerr := subscriptions.NMINextBillingAt(ctx, d, sub, sub.CurrentPeriodEndsAt.UTC(), c.PeriodEnd)
			if nerr != nil {
				return "", nil, nerr
			}
			if !nextBillingAt.IsZero() && collection.WithinNMIDunningCutoff(now, nextBillingAt) {
				return "nmi dunning skipped within 72h of next scheduled rebill", ErrRebillNearNextBill, nil
			}
		}
	}
	if sub.CancelAtPeriodEnd {
		return "manual rebill skipped: subscription is canceled at period end", ErrRebillNotRetryable, nil
	}
	if psStatus, psErr := providerScheduleRebillBlocked(ctx, d, merchantID, sub, false); psErr != nil {
		return "", nil, psErr
	} else if psStatus != "" {
		return "manual rebill skipped: provider schedule is " + psStatus, ErrRebillNotRetryable, nil
	}
	if activePayload, decErr := subscriptions.DecodeManualRebillPayload(active); decErr == nil {
		if paid, pErr := rebillPaymentAlreadyObserved(ctx, d, merchantID, activePayload); pErr != nil {
			return "", nil, pErr
		} else if paid {
			return "manual rebill skipped: renewal cycle payment already observed", ErrRebillNotRetryable, nil
		}
	}
	return "", nil, nil
}

// rebillQuote is one recovery charge of an NMI schedule's missed rebill,
// frozen: its payload, the card and the end of the window it may run in.
type rebillQuote struct {
	payload   subscriptions.ManualRebillPayload
	method    *models.PaymentMethod
	windowEnd time.Time
}

// quoteRebill freezes one recovery charge of sub, locked in d's transaction,
// at now, and writes nothing: whether it is retryable, its attempt ordinal,
// the terms, the card and the case's window. Stage-first: limited or readonly
// writes do not block staging here — the action parks on hold.controls in billing.actions.
func quoteRebill(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time, customer bool, requestedMethod *uuid.UUID) (rebillQuote, error) {
	var quote rebillQuote
	mid, err := merchant.Require(ctx)
	if err != nil {
		return quote, err
	}
	// Only an NMI schedule whose recovery OpenRails qualified to own is
	// rebilled here; engine and provider-owned periods are never charged.
	if sub.CollectionPolicy != models.CollectionPolicyNMISchedule {
		return quote, ErrRebillUnsupported
	}
	c, hasCase, err := subscriptions.CaseFor(ctx, d, sub)
	if err != nil {
		return quote, err
	}
	awaiting := collection.DeriveDunningState(sub.Status, sub.CollectionPolicy, c, hasCase) == models.DunningStateAwaitingMethod
	retryable := sub.Status == models.StatusPastDue && !sub.CancelAtPeriodEnd && (!awaiting || customer)
	if !retryable || sub.CurrentPeriodEndsAt == nil || (!customer && c.NextAttemptAt != nil && c.NextAttemptAt.After(now)) {
		return quote, ErrRebillNotRetryable
	}
	if blockedStatus, err := providerScheduleRebillBlocked(ctx, d, mid.UUID(), sub, customer); err != nil {
		return quote, err
	} else if blockedStatus != "" {
		return quote, ErrRebillNotRetryable
	}
	hasSibling, err := d.Gen(ctx).HasActiveSiblingSubscription(ctx, gen.HasActiveSiblingSubscriptionParams{
		MerchantID:     mid.UUID(),
		CustomerID:     sub.CustomerID,
		SubscriptionID: sub.ID,
	})
	if err != nil {
		return quote, err
	}
	if hasSibling {
		return quote, ErrDuplicateSiblingActive
	}
	ordinal := 0
	previous, err := d.Gen(ctx).GetLatestManualRebillForPeriod(ctx, gen.GetLatestManualRebillForPeriodParams{MerchantID: mid.UUID(), SubscriptionID: sub.ID, PeriodStart: sub.CurrentPeriodEndsAt.UTC()})
	if err == nil {
		// A discarded retry stays suppressed until a verified outcome schedules work.
		if previous.Status == StatusDiscarded && !customer && Origin(previous.Origin) == OriginSystem && c.NextAttemptAt == nil {
			return quote, ErrRebillNotRetryable
		}
		prior, err := subscriptions.DecodeManualRebillPayload(previous)
		if err != nil {
			return quote, err
		}
		ordinal = prior.Attempt + 1
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return quote, err
	}
	failures := c.Declines
	initiator := charge.InitiatorMerchant
	if customer {
		initiator = charge.InitiatorCustomer
	}
	terms, err := subscriptions.PrepareRenewalTerms(ctx, d, sub, now)
	if err != nil {
		return quote, err
	}
	var nextBillingAt time.Time
	{
		periodEnd := terms.PeriodEnd
		if hasCase && !c.PeriodEnd.IsZero() && c.PeriodEnd.Before(periodEnd) {
			periodEnd = c.PeriodEnd
		}
		nextBillingAt, err = subscriptions.NMINextBillingAt(ctx, d, sub, terms.PeriodStart, periodEnd)
		if err != nil {
			return quote, err
		}
		if !nextBillingAt.IsZero() && collection.WithinNMIDunningCutoff(now, nextBillingAt) {
			return quote, ErrRebillNearNextBill
		}
	}
	// The retry pays the cycle's own invoice, the case's: its total is the
	// terms in force for that cycle, what NMI's schedule charges, never the
	// catalog's price now. Stamp the exact invoice_id onto OrderReference so
	// NMI orderid matches the target invoice idempotently.
	var caseInvoiceID *uuid.UUID
	orderRef := subscriptions.ObligationOrderReference(sub.ID, terms.PeriodStart)
	if inv, ok, err := subscriptions.CaseInvoiceFor(ctx, d, sub); err != nil {
		return quote, err
	} else if ok {
		terms.Amount, terms.Currency = inv.Total, inv.Currency
		id := inv.ID
		caseInvoiceID = &id
		orderRef = id.String()
	}
	if customer && terms.PeriodEnd.Sub(terms.PeriodStart)%(24*time.Hour) != 0 {
		return quote, ErrRebillUnsupported
	}
	charged, err := subscriptions.PaymentMethodOf(ctx, d.Gen(ctx), sub)
	if err != nil {
		return quote, err
	}
	if requestedMethod != nil && (charged == nil || *requestedMethod != *charged) {
		return quote, ErrRebillUnsupported
	}
	if charged == nil {
		return quote, errors.New("rebill has no payment method")
	}
	methodRow, err := d.Gen(ctx).GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: mid.UUID(), ID: *charged})
	if err != nil {
		return quote, err
	}
	method, err := models.PaymentMethodFromGen(methodRow)
	if err != nil {
		return quote, err
	}
	if method.CustomerID != sub.CustomerID || method.Rail != sub.Rail {
		return quote, errors.New("rebill method is not owned by this customer and provider account")
	}
	if err := payments.MayCharge(ctx, d.Gen(ctx), methodRow, sub.PspID); err != nil {
		return quote, err
	}
	if customer && (!rails.IsNMI(sub.Rail) || sub.CollectionPolicy != models.CollectionPolicyNMISchedule || method.Custodian != models.CustodianNMI) {
		return quote, ErrRebillUnsupported
	}
	minor, err := moneyutil.NativeToRailMinorExact(terms.Currency, terms.Amount)
	if err != nil {
		return quote, err
	}
	instrument := payments.FreezeInstrument(methodRow, sub.PspID)
	if instrument.Mandate, err = payments.MandateForSubscription(ctx, d.Gen(ctx), mid.UUID(), sub.CustomerID, sub.ID, method.ID, sub.PspID); err != nil {
		return quote, fmt.Errorf("rebill: %w", err)
	}
	p := subscriptions.ManualRebillPayload{Initiator: initiator, RequestedPaymentMethodID: requestedMethod, Renewal: terms, PaymentMethodID: method.ID, Instrument: instrument, Rail: string(sub.Rail), RailSubscriptionID: sub.RailSubscriptionID, InvoiceID: caseInvoiceID, OrderReference: orderRef, Attempt: ordinal, FailureCount: failures, AmountMinor: minor}
	if paid, err := rebillPaymentAlreadyObserved(ctx, d, mid.UUID(), p); err != nil {
		return quote, err
	} else if paid {
		return quote, ErrRebillNotRetryable
	}
	policy, err := subscriptions.DunningPolicy(ctx, d)
	if err != nil {
		return quote, err
	}
	if !hasCase {
		c = collection.Case{Due: terms.PeriodStart, PeriodStart: terms.PeriodStart, PeriodEnd: terms.PeriodEnd, Renewal: true}
	}
	windowEnd, err := c.End(policy)
	if err != nil {
		return quote, err
	}
	if !nextBillingAt.IsZero() {
		// Cap the action's relevance window at 72h before NMI's next scheduled
		// rebill so even a parked action expires instead of firing inside the
		// proximity cutoff once writes flip to full.
		if cutoff := nextBillingAt.Add(-collection.NMIDunningCutoffBeforeNextBill); cutoff.Before(windowEnd) {
			windowEnd = cutoff
		}
	}
	if !windowEnd.After(now) {
		return quote, ErrRebillNotRetryable
	}
	return rebillQuote{payload: p, method: method, windowEnd: windowEnd}, nil
}

func providerScheduleRebillBlocked(ctx context.Context, d *db.DB, merchantID uuid.UUID, sub *models.Subscription, customer bool) (string, error) {
	if sub == nil || strings.TrimSpace(sub.RailSubscriptionID) == "" || sub.PspID == uuid.Nil {
		return "", nil
	}
	ps, err := d.Gen(ctx).GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
		MerchantID:         merchantID,
		PspID:              sub.PspID,
		Rail:               string(sub.Rail),
		RailSubscriptionID: sub.RailSubscriptionID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	switch ps.Status {
	case "absent", "canceled":
		return ps.Status, nil
	}
	return "", nil
}

func sameOptionalID(a, b *uuid.UUID) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}
