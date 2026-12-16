package intents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/jobargs"

	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/shared/apperr"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// Store persists intents on the ledger. Producers call Enqueue/Supersede from
// request contexts (merchant-pinned connections, explicit merchant stamp);
// the Runner's claims and transitions run on the worker pool.
type Store struct {
	db *db.DB
}

func NewStore(d *db.DB) *Store { return &Store{db: d} }

// withTxDB rebinds this Store onto a tx-scoped DB.
func (s *Store) withTxDB(txdb *db.DB) *Store {
	return &Store{db: txdb}
}

// EnqueueParams describes one logical intent. MerchantID is stamped explicitly;
// IdempotencyKey makes the enqueue effectively-once (see the query's conflict
// semantics: pending refreshed, superseded/expired revived, rest untouched).
type EnqueueParams struct {
	// DestructiveActionID preserves the original staff command across provider effects.
	DestructiveActionID *uuid.UUID
	// operationID is set only after validating a new engine renewal or sale
	// admission. Existing operations always retain their stored identity.
	operationID uuid.UUID
	// OperationID is a sale's id, derived from its payable and request key so
	// a replayed key finds its collection. Other types take none.
	OperationID     uuid.UUID
	MerchantID      uuid.UUID
	Provider        string
	IntentType      string
	SubscriptionID  *uuid.UUID
	PaymentID       *uuid.UUID
	PriceID         *uuid.UUID
	PaymentMethodID *uuid.UUID
	CustomerID      *uuid.UUID
	InvoiceID       *uuid.UUID
	Amount          *int64
	Currency        string
	// PspID is the PSP the outbound write is addressed to. Required unless the
	// intent is custodian-addressed: an intent nobody can attribute cannot be
	// executed against the right credentials.
	PspID uuid.UUID
	// CustodianID addresses the write to a custodian instead (the batch account
	// updater uploads to a custodian that backs many PSPs). Per
	// actions_addressed_check, every action requires psp_id or card_vault_id.
	CustodianID    uuid.UUID
	Payload        any
	IdempotencyKey string
	NextAttemptAt  time.Time
	Origin         Origin
	OriginReason   string
	// Actor is the authenticated principal id (admin user id / self-service
	// customer id) that produced this intent, stamped on the row. Empty =
	// resolved from the admitted principal on the context; system/background
	// paths carry none.
	Actor     string
	ExpiresAt *time.Time
	// Inline is set by a producer that runs the operation itself once its
	// admission commits. The new row holds that first attempt for one
	// DefaultLease from NextAttemptAt, so its River wake defers to the producer
	// and runs the operation only when the producer died before claiming it.
	Inline bool
	// FailoverGroupID links hop 0 and any cascaded backup hops into one chain.
	FailoverGroupID *uuid.UUID
	// FailoverHop is the zero-based hop ordinal (0 = primary, 1..2 = backup).
	FailoverHop int16
	// FailoverFromActionID references the terminal prior hop for FailoverHop > 0.
	FailoverFromActionID *uuid.UUID
}

// Enqueue records the intent (idempotent) and returns the canonical row for
// its idempotency key.
func (s *Store) Enqueue(ctx context.Context, p EnqueueParams) (gen.BillingAction, error) {
	scope, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingAction{}, err
	}
	if scope.UUID() != p.MerchantID {
		return gen.BillingAction{}, errors.New("intent merchant does not match context")
	}
	if p.IntentType == subscriptions.TypeInitialMembership {
		return s.enqueueInitialMembership(ctx, p)
	}
	if p.IntentType == TypeMethodDelete {
		if p.Provider == string(models.RailNMI) && p.CustodianID == uuid.Nil {
			return s.enqueueNMIMethodDelete(ctx, p)
		}
		return gen.BillingAction{}, errors.New("custodian deletion requires owned method admission")
	}
	if p.IntentType == "card_sale" {
		return s.enqueueSale(ctx, p)
	}
	if p.OperationID != uuid.Nil {
		return gen.BillingAction{}, errors.New("only a sale names its operation id")
	}
	if p.IntentType == TypeInvoiceCollection {
		if p.InvoiceID == nil || *p.InvoiceID == uuid.Nil {
			return gen.BillingAction{}, errors.New("invoice collection requires an invoice")
		}
		target := p.PspID
		if target == uuid.Nil {
			target, err = db.RequirePSPID(ctx)
			if err != nil {
				return gen.BillingAction{}, fmt.Errorf("intents: enqueue %s: %w", p.IntentType, err)
			}
			p.PspID = target
		}
		if p.FailoverHop > 0 && p.FailoverGroupID != nil {
			p.operationID = FailoverHopOperationID(*p.FailoverGroupID, p.FailoverHop)
		} else {
			p.operationID = InvoiceCollectionOperationID(p.MerchantID, target, *p.InvoiceID, p.IdempotencyKey)
		}
	}
	isNMITierChange := p.IntentType == TypeTierChange && p.Provider == string(models.RailNMI)
	if !isNMITierChange && p.IntentType != subscriptions.TypeManualRebill && p.IntentType != subscriptions.TypeSubscriptionCollection {
		return s.enqueue(ctx, p)
	}
	if p.SubscriptionID == nil {
		return gen.BillingAction{}, errors.New("recurring operation requires a subscription")
	}
	var engineCustomer uuid.UUID
	if p.IntentType == subscriptions.TypeSubscriptionCollection {
		observed, err := subscriptions.NewSubscriptionRepo(s.db).GetByID(ctx, *p.SubscriptionID)
		if err != nil {
			return gen.BillingAction{}, err
		}
		engineCustomer = observed.CustomerID
	}
	var row gen.BillingAction
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		if engineCustomer != uuid.Nil {
			if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: p.MerchantID, ID: engineCustomer}); err != nil {
				return err
			}
		}
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, *p.SubscriptionID)
		if err != nil {
			return err
		}
		if sub.MerchantID != p.MerchantID {
			return errors.New("recurring operation merchant does not match subscription")
		}
		bound := s.withTxDB(d)
		// Existing keys still return their original operation; the caller's owned
		// payload validation decides whether it is the same accepted request.
		prior, err := bound.GetByIdempotencyKey(ctx, p.IdempotencyKey)
		if err == nil {
			row = prior
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if p.IntentType == subscriptions.TypeSubscriptionCollection {
			if sub.CollectionPolicy != "engine" || sub.CustomerID != engineCustomer {
				return errors.New("engine operation requires engine scheduling ownership")
			}
			owner, err := d.Gen(ctx).GetUnresolvedSubscriptionCollection(ctx, gen.GetUnresolvedSubscriptionCollectionParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
			if err == nil {
				return fmt.Errorf("subscription already owned by accepted engine operation %s", owner.ID)
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			payload, ok := p.Payload.(subscriptions.SubscriptionCollectionPayload)
			if !ok || p.PspID == uuid.Nil || ((p.Origin != OriginSystem || payload.Initiator != charge.InitiatorMerchant) && (p.Origin != OriginUser || payload.Initiator != charge.InitiatorCustomer || p.Actor != engineCustomer.String())) {
				return errors.New("engine admission requires typed system-owned terms")
			}
			if p.CustodianID != uuid.Nil {
				handle := payments.CustodianHandle{Custodian: p.CustodianID, Method: payload.Instrument.RailMethodRef}
				if err := payments.LockCustodianHandles(ctx, d.Gen(ctx), p.MerchantID, handle); err != nil {
					return err
				}
				if err := payments.RequireCustodianHandleAvailable(ctx, d.Gen(ctx), p.MerchantID, handle); err != nil {
					return err
				}
			}
			method, err := d.Gen(ctx).GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: p.MerchantID, ID: payload.PaymentMethodID})
			if err != nil {
				return err
			}
			charged, err := subscriptions.PaymentMethodOf(ctx, d.Gen(ctx), sub)
			if err != nil {
				return err
			}
			if charged == nil || method.ID != *charged || method.CustomerID != engineCustomer || !payments.Chargeable(method) {
				return errors.New("engine admission payment method changed")
			}
			if err := payload.Instrument.Matches(method); err != nil {
				return err
			}
			if err := payments.RecheckMandate(ctx, d.Gen(ctx), p.MerchantID, payload.Instrument.Mandate); err != nil {
				return err
			}
			c, hasCase, err := subscriptions.LockCase(ctx, d, sub)
			if err != nil {
				return err
			}
			if !subscriptions.EngineCollectionDue(sub, c, hasCase, payload.AcceptedAt, p.Origin == OriginUser) || !sub.CurrentPeriodEndsAt.Equal(payload.PreviousPeriodEnd) {
				return errors.New("engine admission is not a due obligation")
			}
			failures := c.Declines
			if payload.FailureCount != failures {
				return errors.New("engine admission changed the accepted failure count")
			}
			terms, err := subscriptions.PrepareRenewalTerms(ctx, d, sub, payload.AcceptedAt)
			if err != nil {
				return err
			}
			terms, err = subscriptions.SelectEngineRenewalPeriod(terms, sub.Status, payload.AcceptedAt)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(terms, payload.Renewal) {
				return errors.New("engine admission differs from the accepted recurring agreement")
			}
			latest, err := d.Gen(ctx).GetLatestSubscriptionCollectionForPeriod(ctx, gen.GetLatestSubscriptionCollectionForPeriodParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, PreviousPeriodEnd: payload.PreviousPeriodEnd})
			ordinal := 0
			if err == nil {
				if latest.Status != StatusFailedTerminal && latest.Status != StatusDiscarded && latest.Status != StatusSuperseded {
					return errors.New("previous engine obligation has not been released")
				}
				if err := ValidateSubscriptionCollectionTerminal(latest); err != nil {
					return err
				}
				previous, err := subscriptions.DecodeSubscriptionCollectionPayload(latest)
				if err != nil {
					return err
				}
				ordinal = previous.Attempt + 1
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if payload.Attempt != ordinal {
				return errors.New("engine admission changed its accepted attempt ordinal")
			}
			if p.FailoverHop > 0 && p.FailoverGroupID != nil {
				p.operationID = FailoverHopOperationID(*p.FailoverGroupID, p.FailoverHop)
			} else {
				p.operationID = subscriptions.SubscriptionCollectionOperationID(p.MerchantID, p.PspID, payload)
			}
		}
		// A price migration push writing the schedule finishes first.
		if pushing, err := d.Gen(ctx).SubscriptionSchedulePushInFlight(ctx, gen.SubscriptionSchedulePushInFlightParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, BeforeID: uuid.Max}); err != nil {
			return err
		} else if pushing {
			return subscriptions.ErrRebillTermsCommitted
		}
		if isNMITierChange {
			if err := subscriptions.RefuseOwnedRebillTerms(ctx, d, sub); err != nil {
				return err
			}
		} else {
			_, err := d.Gen(ctx).GetLiveTierChangeAction(ctx, gen.GetLiveTierChangeActionParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
			if err == nil {
				return subscriptions.ErrRebillTermsCommitted
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		row, err = bound.enqueue(ctx, p)
		if err == nil && p.IntentType == subscriptions.TypeSubscriptionCollection {
			accepted, decodeErr := subscriptions.DecodeSubscriptionCollectionPayload(row)
			if decodeErr != nil {
				return decodeErr
			}
			charged, err := subscriptions.PaymentMethodOf(ctx, d.Gen(ctx), sub)
			if err != nil {
				return err
			}
			if accepted.Renewal.CustomerID != sub.CustomerID || charged == nil || accepted.PaymentMethodID != *charged || accepted.Renewal.PSPID != sub.PspID {
				return errors.New("engine admission contradicts locked subscription")
			}
		}
		if err != nil || !isNMITierChange {
			return err
		}
		// A different subscription can win the merchant-wide key while this
		// subscription is locked. Return its untouched canonical row to the
		// caller's mandatory ownership check before reading its instrument.
		if row.IntentType != p.IntentType || row.SubscriptionID == nil || *row.SubscriptionID != *p.SubscriptionID ||
			(p.PriceID != nil && (row.PriceID == nil || *row.PriceID != *p.PriceID)) {
			return nil
		}
		accepted, err := subscriptions.DecodeNMIUpgradePayload(row)
		if err != nil {
			return err
		}
		// This share lock participates in the same short admission transaction.
		// A remap that won first causes rollback; a later remap observes the
		// committed operation and cannot alter its accepted instrument.
		method, err := d.Gen(ctx).GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: row.MerchantID, ID: accepted.PaymentMethodID})
		if err != nil {
			return err
		}
		if method.CustomerID.String() != accepted.UserID || method.Rail != row.Rail || !payments.Chargeable(method) {
			return apperr.Conflictf("payment method changed before upgrade admission")
		}
		if accepted.Instrument.Matches(method) != nil || payments.RecheckMandate(ctx, d.Gen(ctx), row.MerchantID, accepted.Instrument.Mandate) != nil {
			return apperr.Conflictf("payment method changed before upgrade admission")
		}
		return nil
	})
	return row, err
}

// ErrSubscriptionOperationInFlight is returned when an unresolved subscription
// change, item mutation, or provider cancel already owns the subscription.
var ErrSubscriptionOperationInFlight = errors.New("intents: subscription operation already in flight")

// stripeScheduleWrite names the operations that set a Stripe subscription's
// cancel_at_period_end, which run in the order they commit.
func stripeScheduleWrite(intentType, rail string) bool {
	return (intentType == TypeProviderCancel && rail == string(models.RailStripe)) || intentType == TypeStripeResumeSubscription
}

func (s *Store) enqueue(ctx context.Context, p EnqueueParams) (gen.BillingAction, error) {
	if p.IntentType == TypeMethodDelete {
		if err := validatePaymentMethodDeleteAuthority(ctx, p); err != nil {
			return gen.BillingAction{}, err
		}
	}
	if p.IntentType == "" || p.IdempotencyKey == "" {
		return gen.BillingAction{}, fmt.Errorf("intents: enqueue requires intent_type and idempotency_key")
	}
	// The action names the external account it will execute against: a PSP or
	// a custodian. An explicit value wins; otherwise the PSP the caller already
	// pinned on ctx.
	if p.CustodianID == uuid.Nil {
		p.CustodianID = db.CustodianIDFromContext(ctx)
	}
	if p.PspID == uuid.Nil && p.CustodianID == uuid.Nil {
		psp, err := db.RequirePSPID(ctx)
		if err != nil {
			return gen.BillingAction{}, fmt.Errorf("intents: enqueue %s: %w", p.IntentType, err)
		}
		p.PspID = psp
	}
	var payload []byte
	if p.Payload != nil {
		b, err := json.Marshal(p.Payload)
		if err != nil {
			return gen.BillingAction{}, fmt.Errorf("intents: marshal payload: %w", err)
		}
		payload = b
	}
	var originReason *string
	if p.OriginReason != "" {
		originReason = &p.OriginReason
	}
	// Resolve the actor (explicit override, else the admitted invoker) up
	// front: it is stamped on the row. The subject and credential it acted
	// with are audit only.
	actor := ResolveActor(ctx, p.Actor)
	var subject, credential *string
	if who, ok := admitted(ctx); ok {
		subject, credential = textOrNil(who.Subject), textOrNil(billingauth.CredentialName(who))
	}

	if _, ok := destructive.ActionFromContext(ctx); p.DestructiveActionID != nil && !ok {
		return gen.BillingAction{}, errors.New("destructive action requires its internal admission context")
	}
	if action, ok := destructive.ActionFromContext(ctx); ok {
		if action.MerchantID != p.MerchantID {
			return gen.BillingAction{}, errors.New("destructive action merchant mismatch")
		}
		if p.DestructiveActionID != nil && *p.DestructiveActionID != action.ID {
			return gen.BillingAction{}, errors.New("destructive action identity mismatch")
		}
		p.DestructiveActionID = &action.ID
	}
	if p.Origin == OriginAdmin && staffDestructiveIntent(p.IntentType) && p.DestructiveActionID == nil {
		return gen.BillingAction{}, errors.New("staff destructive intent requires command admission")
	}

	var actorPtr *string
	if actor != "" {
		actorPtr = &actor
	}
	var held *float64
	if p.Inline {
		hold := DefaultLease.Seconds()
		held = &hold
	}
	// psp_id is stamped only when the producer already has observed
	// provenance (for example an existing subscription pinned to an account).
	var row gen.BillingAction
	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// A Stripe cancel, resume, or subscription item mutation is inserted
		// under its subscription's row lock so concurrent mutations serialize.
		if (stripeScheduleWrite(p.IntentType, p.Provider) || p.IntentType == TypeStripeSubscriptionItem) && p.SubscriptionID != nil {
			if _, err := subscriptions.NewSubscriptionRepo(s.db.NewWithPgxTx(tx)).GetByIDForUpdate(ctx, *p.SubscriptionID); err != nil {
				return fmt.Errorf("intents: lock subscription for %s: %w", p.IntentType, err)
			}
		}
		q := s.db.NewWithPgxTx(tx).Gen(ctx)
		if p.IntentType == TypeStripeSubscriptionItem && p.SubscriptionID != nil {
			if existing, kerr := q.GetActionByIdempotencyKey(ctx, gen.GetActionByIdempotencyKeyParams{
				MerchantID:     p.MerchantID,
				IdempotencyKey: p.IdempotencyKey,
			}); kerr == nil {
				row = existing
				return nil
			} else if !errors.Is(kerr, pgx.ErrNoRows) {
				return fmt.Errorf("intents: check idempotency key for %s: %w", p.IntentType, kerr)
			}
			if _, lerr := q.GetLiveTierChangeAction(ctx, gen.GetLiveTierChangeActionParams{
				MerchantID:     p.MerchantID,
				SubscriptionID: *p.SubscriptionID,
			}); lerr == nil {
				return ErrSubscriptionOperationInFlight
			} else if !errors.Is(lerr, pgx.ErrNoRows) {
				return fmt.Errorf("intents: check live subscription operation for %s: %w", p.IntentType, lerr)
			}
			if openCancel, cerr := q.HasOpenStripeOperation(ctx, gen.HasOpenStripeOperationParams{
				MerchantID:     p.MerchantID,
				SubscriptionID: *p.SubscriptionID,
				IntentType:     TypeProviderCancel,
			}); cerr != nil {
				return fmt.Errorf("intents: check open provider cancel for %s: %w", p.IntentType, cerr)
			} else if openCancel {
				return ErrSubscriptionOperationInFlight
			}
		}
		id := p.operationID
		if id == uuid.Nil {
			var idErr error
			if id, idErr = uuid.NewV7(); idErr != nil {
				return fmt.Errorf("intents: allocate action id: %w", idErr)
			}
		}
		// Stage-time blocked_by: when the merchant's controls (or an already-open
		// hold.controls incident) hold this work, ensure the holding incident is
		// open, share-lock it so a concurrent release sees this row, stamp
		// blocked_by and its hold reason at insert time, and skip enqueuing an
		// immediate River wakeup.
		var blockedBy *uuid.UUID
		var blockedReason *string
		candidate := gen.BillingAction{
			ID:             id,
			MerchantID:     p.MerchantID,
			Rail:           p.Provider,
			IntentType:     p.IntentType,
			SubscriptionID: p.SubscriptionID,
			Payload:        payload,
			Origin:         string(p.Origin),
			PspID:          uuidPtrOrNil(p.PspID),
			CardVaultID:    uuidPtrOrNil(p.CustodianID),
			Actor:          actorPtr,
		}
		work := Work(ctx, candidate)
		c, cerr := controls.Load(ctx, q, p.MerchantID)
		if cerr != nil {
			return cerr
		}
		if c.Writes != controls.Full {
			if ctrlHolds := holds.Controls(c, work); len(ctrlHolds) > 0 && ctrlHolds[0].Type == incidents.HoldControls {
				h := ctrlHolds[0]
				if lockedID, lerr := holds.Park(ctx, q, h); lerr == nil {
					blockedBy = &lockedID
					blockedReason = textOrNil(h.Reason)
				} else if !errors.Is(lerr, pgx.ErrNoRows) {
					return lerr
				}
			}
		}
		if blockedBy == nil {
			if openHolds, herr := q.ListOpenHolds(ctx, gen.ListOpenHoldsParams{
				MerchantID:    p.MerchantID,
				MerchantTypes: []string{incidents.HoldControls},
			}); herr != nil {
				return herr
			} else if matched, ok := matchOpenControlHold(openHolds, work); ok {
				if lockedID, lerr := q.LockOpenHold(ctx, matched.ID); lerr == nil {
					blockedBy = &lockedID
					blockedReason = textOrNil(holds.Of(matched).Reason)
				} else if !errors.Is(lerr, pgx.ErrNoRows) {
					return lerr
				}
			}
		}
		var err error
		row, err = q.EnqueueAction(ctx, gen.EnqueueActionParams{
			ID:                   &id,
			DestructiveActionID:  p.DestructiveActionID,
			MerchantID:           p.MerchantID,
			Rail:                 p.Provider,
			IntentType:           p.IntentType,
			SubscriptionID:       p.SubscriptionID,
			PaymentID:            p.PaymentID,
			PriceID:              p.PriceID,
			PaymentMethodID:      p.PaymentMethodID,
			CustomerID:           p.CustomerID,
			InvoiceID:            p.InvoiceID,
			Amount:               p.Amount,
			Currency:             textOrNil(p.Currency),
			Payload:              payload,
			IdempotencyKey:       p.IdempotencyKey,
			NextAttemptAt:        p.NextAttemptAt.UTC(),
			Origin:               string(p.Origin),
			OriginReason:         originReason,
			Actor:                actorPtr,
			LastFailureReason:    blockedReason,
			Subject:              subject,
			Credential:           credential,
			ExpiresAt:            p.ExpiresAt,
			PspID:                uuidPtrOrNil(p.PspID),
			CardVaultID:          uuidPtrOrNil(p.CustodianID),
			BlockedBy:            blockedBy,
			HoldSeconds:          held,
			FailoverGroupID:      p.FailoverGroupID,
			FailoverHop:          p.FailoverHop,
			FailoverFromActionID: p.FailoverFromActionID,
		})
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(row.DestructiveActionID, p.DestructiveActionID) && !(p.DestructiveActionID == nil && row.ApprovedAt != nil) {
			return errors.New("provider operation belongs to another destructive command")
		}
		if row.Status == StatusDiscarded {
			return nil
		}
		if err := incidents.Queued(ctx, q, p.MerchantID, row.ID); err != nil {
			return fmt.Errorf("intents: record the approval that queued %s: %w", p.IntentType, err)
		}
		if OperationTerminal(row.Status) {
			return nil
		}
		if row.BlockedBy != nil {
			// Held at stage time: skip immediate River wakeup; hold release
			// wakes it when controls lift. Keep an expiry wake if bounded.
			if row.ExpiresAt != nil {
				_, err = s.db.InsertRiverJobTx(ctx, tx, jobargs.ProviderOperationArgs{MerchantID: row.MerchantID, IntentID: row.ID}, jobargs.ProviderOperationOpts(*row.ExpiresAt))
				return err
			}
			return nil
		}
		return jobargs.QueueProviderOperation(ctx, s.db, tx, row)
	})
	return row, err
}

// SupersedeBySubject marks every live (pending / failed_retryable /
// unknown_needs_verify) intent of the type for the subscription superseded.
// in_flight rows are left to their executor, whose relevance re-check is the
// authoritative guard.
func (s *Store) SupersedeBySubject(ctx context.Context, intentType string, subscriptionID uuid.UUID, reason string) (int64, error) {
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return 0, scopeErr
	}
	return s.db.Gen(ctx).SupersedeActionsBySubject(ctx, gen.SupersedeActionsBySubjectParams{
		MerchantID:     scopeMerchantID.UUID(),
		IntentType:     intentType,
		SubscriptionID: &subscriptionID,
		Reason:         &reason,
	})
}

// ClaimFirstByID leases ONE specific intent for its producer's first attempt.
// ok=false means the row is not claimable (attempted already, terminal,
// expired, or leased by a live executor): its retries belong to its scheduled
// wake, and the caller inspects the canonical row instead. now is business
// time (the next attempt, the relevance window); the lease runs for lease on
// the database's clock, as every lease does.
func (s *Store) ClaimFirstByID(ctx context.Context, id uuid.UUID, now time.Time, lease time.Duration) (gen.BillingAction, bool, error) {
	return s.claimByID(ctx, id, now, lease, "first")
}

// ClaimDueByID leases ONE specific intent for its scheduled wake: ok=false also
// when the next attempt or a producer's hold is not yet due.
func (s *Store) ClaimDueByID(ctx context.Context, id uuid.UUID, now time.Time, lease time.Duration) (gen.BillingAction, bool, error) {
	return s.claimByID(ctx, id, now, lease, "due")
}

// ClaimNowByID leases ONE specific intent whatever its backoff, for an
// explicit retry by its owner or an operator.
func (s *Store) ClaimNowByID(ctx context.Context, id uuid.UUID, now time.Time, lease time.Duration) (gen.BillingAction, bool, error) {
	return s.claimByID(ctx, id, now, lease, "now")
}

func (s *Store) claimByID(ctx context.Context, id uuid.UUID, now time.Time, lease time.Duration, claim string) (gen.BillingAction, bool, error) {
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return gen.BillingAction{}, false, scopeErr
	}
	row, err := s.db.Gen(ctx).ClaimActionByID(ctx, gen.ClaimActionByIDParams{
		MerchantID:   scopeMerchantID.UUID(),
		ID:           id,
		Now:          now.UTC(),
		LeaseSeconds: lease.Seconds(),
		Claim:        claim,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return gen.BillingAction{}, false, nil
		}
		return gen.BillingAction{}, false, err
	}
	return row, true, nil
}

// Get returns the intent row by id.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (gen.BillingAction, error) {
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return gen.BillingAction{}, scopeErr
	}
	return s.db.Gen(ctx).GetAction(ctx, gen.GetActionParams{MerchantID: scopeMerchantID.UUID(), ID: id})
}

// RenewClaim extends a live lease the caller still owns by lease on the
// database's clock: the row must still carry the claim's status and token.
// false means the lease lapsed or another executor claimed the row; this one
// must send nothing more.
func (s *Store) RenewClaim(ctx context.Context, id uuid.UUID, status string, token int32, lease time.Duration) (bool, error) {
	ctx, release, err := s.db.WithIndependentMerchantConn(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return false, scopeErr
	}
	n, err := s.db.Gen(ctx).RenewActionClaim(ctx, gen.RenewActionClaimParams{
		MerchantID: scopeMerchantID.UUID(),
		ID:         id, Status: status, ClaimToken: token, LeaseSeconds: lease.Seconds(),
	})
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// ClaimUnknownByID leases one unknown operation for operator resolution, for
// lease on the database's clock. ok=false means it is not unknown or another
// worker holds its lease.
func (s *Store) ClaimUnknownByID(ctx context.Context, id uuid.UUID, lease time.Duration) (gen.BillingAction, bool, error) {
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return gen.BillingAction{}, false, scopeErr
	}
	row, err := s.db.Gen(ctx).ClaimUnknownActionByID(ctx, gen.ClaimUnknownActionByIDParams{
		MerchantID: scopeMerchantID.UUID(),
		ID:         id, LeaseSeconds: lease.Seconds(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.BillingAction{}, false, nil
	}
	if err != nil {
		return gen.BillingAction{}, false, err
	}
	return row, true, nil
}

// ClaimDueUnknownForPSP atomically leases up to limit due unknown_needs_verify
// operations on pspID for one batched provider verification pass, prioritizing
// triggerID when claimable.
func (s *Store) ClaimDueUnknownForPSP(ctx context.Context, pspID, triggerID uuid.UUID, dueBefore time.Time, lease time.Duration, limit int32) ([]gen.BillingAction, error) {
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return nil, scopeErr
	}
	if pspID == uuid.Nil || limit <= 0 {
		return nil, nil
	}
	var claimed []gen.BillingAction
	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.db.NewWithPgxTx(tx).Gen(ctx)
		if err := q.LockUnknownBatchForPSP(ctx, gen.LockUnknownBatchForPSPParams{
			MerchantID: scopeMerchantID.UUID(),
			PspID:      pspID,
		}); err != nil {
			return err
		}
		var err error
		claimed, err = q.ClaimDueUnknownActionsForPSP(ctx, gen.ClaimDueUnknownActionsForPSPParams{
			MerchantID:   scopeMerchantID.UUID(),
			PspID:        pspID,
			TriggerID:    triggerID,
			DueBefore:    dueBefore,
			LeaseSeconds: lease.Seconds(),
			RowLimit:     limit,
		})
		return err
	})
	return claimed, err
}

// ReleaseUnknownClaim atomically drops the resolver lease claimed holds and
// wakes verification at the operation's retained due time, without changing
// its status or evidence.
func (s *Store) ReleaseUnknownClaim(ctx context.Context, claimed gen.BillingAction) (bool, error) {
	id := claimed.ID
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return false, scopeErr
	}
	rows, err := s.transitionAndWake(ctx, id, func(ctx context.Context, txs *Store) (int64, time.Time, error) {
		next, err := txs.db.Gen(ctx).ReleaseUnknownActionClaim(ctx, gen.ReleaseUnknownActionClaimParams{MerchantID: scopeMerchantID.UUID(), ID: id, ClaimToken: claimed.ClaimToken})
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, time.Time{}, nil
		}
		if err != nil {
			return 0, time.Time{}, err
		}
		return 1, next, nil
	})
	return rows == 1 && err == nil, err
}

// MarkSucceeded and the outcome transitions after it take the claimed row:
// only the claim whose token the row still carries writes one. A lapsed
// claim's answer is kept beside the row (fenced) and its transition answers
// ErrClaimFenced.
func (s *Store) MarkSucceeded(ctx context.Context, in gen.BillingAction, now time.Time, evidence map[string]any) error {
	id := in.ID
	if err := refuseCustodyKeys(evidence); err != nil {
		return err
	}

	var ev []byte
	if len(evidence) > 0 {
		b, err := json.Marshal(evidence)
		if err != nil {
			return fmt.Errorf("intents: marshal evidence: %w", err)
		}
		ev = b
	}
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return scopeErr
	}
	err := s.finishIntentAction(ctx, id, func(ctx context.Context, local *Store) error {
		q := local.db.Gen(ctx)
		if err := oneTerminal(q.MarkActionSucceeded(ctx, gen.MarkActionSucceededParams{MerchantID: scopeMerchantID.UUID(), ID: id, Now: now.UTC(), ResultEvidence: ev, ClaimToken: in.ClaimToken})); err != nil {
			return err
		}
		// An incident item whose approved action queued it clears now.
		return incidents.WorkDone(ctx, q, scopeMerchantID.UUID(), id)
	}, destructive.OutcomeSucceeded)
	if errors.Is(err, errTerminalNotCommitted) {
		return s.fenced(ctx, in, StatusSucceeded, "", evidence, err)
	}
	return err
}

// pruneEvidenceKeys are the evidence a slimmed succeeded intent keeps: the
// provider's pointers and who resolved it by hand. The subscription, payment
// or price it names holds the provider's own reference.
var pruneEvidenceKeys = []string{"transaction_id", "response_code", "operator_resolution"}

// PruneSucceeded slims a just-succeeded intent to a dedupe tombstone: the
// payload is dropped and result_evidence reduced to pruneEvidenceKeys, unless
// the handler's PrunePolicy keeps them. The row itself stays: it is the record
// of the write and the effectively-once tombstone (UNIQUE
// merchant_id+idempotency_key); deleting it would let a re-enqueue re-run the
// provider mutation. A no-op unless the row is still succeeded; a failed
// prune leaves the full row, which is safe.
func (s *Store) PruneSucceeded(ctx context.Context, id uuid.UUID, evidence map[string]any, keepPayload, keepEvidence bool) error {
	if err := refuseCustodyKeys(evidence); err != nil {
		return err
	}
	if keepPayload && keepEvidence {
		return nil // nothing to slim
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return fmt.Errorf("intents: prune succeeded intent: %w", err)
	}
	q := s.db.Gen(ctx)
	if keepEvidence {
		// Drop the payload only; leave result_evidence intact for the handler's
		// post-success readers.
		return q.PruneSucceededActionPayload(ctx, gen.PruneSucceededActionPayloadParams{ID: id, MerchantID: mid.UUID()})
	}
	var ev []byte
	if slim := slimEvidence(evidence); len(slim) > 0 {
		b, err := json.Marshal(slim)
		if err != nil {
			return fmt.Errorf("intents: marshal slim evidence: %w", err)
		}
		ev = b
	}
	if keepPayload {
		return q.PruneSucceededActionEvidence(ctx, gen.PruneSucceededActionEvidenceParams{ID: id, MerchantID: mid.UUID(), Evidence: ev})
	}
	return q.PruneSucceededAction(ctx, gen.PruneSucceededActionParams{ID: id, MerchantID: mid.UUID(), Evidence: ev})
}

// PruneTerminalPayload removes a short-lived credential from a terminal
// intent while retaining its status, reason, and non-sensitive evidence.
func (s *Store) PruneTerminalPayload(ctx context.Context, id uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return fmt.Errorf("intents: prune terminal intent: %w", err)
	}
	return s.db.Gen(ctx).PruneTerminalActionPayload(ctx, gen.PruneTerminalActionPayloadParams{ID: id, MerchantID: mid.UUID()})
}

// slimEvidence keeps only pruneEvidenceKeys (when present) off a succeeded
// intent's evidence; returns nil when none are present so the column is set
// NULL rather than to an empty object.
func slimEvidence(evidence map[string]any) map[string]any {
	if len(evidence) == 0 {
		return nil
	}
	slim := map[string]any{}
	for _, k := range pruneEvidenceKeys {
		if v, ok := evidence[k]; ok {
			slim[k] = v
		}
	}
	if len(slim) == 0 {
		return nil
	}
	return slim
}

// RecordProgress merges keys into result_evidence on a claimed
// (in_flight/unknown_needs_verify) intent. Handlers use it to pin provider
// references (e.g. a signed Solana tx signature) before the side effect is
// sent, so a crash mid-send resolves via a provider read keyed on the recorded
// reference. Postgres enforces the caller's active claim_token directly; a
// lapsed claim receives ErrClaimLost with result_evidence untouched.
func (s *Store) RecordProgress(ctx context.Context, id uuid.UUID, keys map[string]any) error {
	if _, ok := keys["initial_submitted"]; ok {
		return errors.New("initial submission fence is write-once")
	}
	if _, ok := keys["sale_submitted"]; ok {
		return errors.New("sale submission fence is write-once")
	}
	if err := refuseCustodyKeys(keys); err != nil {
		return err
	}

	if len(keys) == 0 {
		return nil
	}
	status, token, err := claimFor(ctx, id)
	if err != nil {
		return err
	}
	b, err := json.Marshal(keys)
	if err != nil {
		return fmt.Errorf("intents: marshal progress evidence: %w", err)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return fmt.Errorf("intents: record progress: %w", err)
	}
	n, err := s.db.Gen(ctx).RecordActionProgress(ctx, gen.RecordActionProgressParams{ID: id, MerchantID: mid.UUID(), Progress: b, Status: status, ClaimToken: token})
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrClaimLost
	}
	return nil
}

// MarkInvoiceClosed marks an unresolved sale/collection action whose invoice
// closed while awaiting the customer so the next verify abandons the challenge.
func (s *Store) MarkInvoiceClosed(ctx context.Context, id uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return fmt.Errorf("intents: mark invoice closed: %w", err)
	}
	return s.db.Gen(ctx).MarkActionInvoiceClosed(ctx, gen.MarkActionInvoiceClosedParams{ID: id, MerchantID: mid.UUID()})
}

// TakeBackProgress removes progress markers in's claim wrote while it still holds the operation.
func (s *Store) TakeBackProgress(ctx context.Context, in gen.BillingAction, keys ...string) error {
	token, err := ClaimTokenForRow(ctx, in)
	if err != nil {
		return err
	}
	n, err := s.db.Gen(ctx).TakeBackActionProgress(ctx, gen.TakeBackActionProgressParams{Keys: keys, ID: in.ID, MerchantID: in.MerchantID, ClaimToken: token})
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrClaimLost
	}
	return nil
}

// RecordProgressIfAbsent writes one write-ahead progress marker atomically
// under the caller's active claim. It is intentionally narrower than
// RecordProgress: a provider step's "started" marker must never be overwritten
// by a racing executor or by a retry with a different operation identity, and
// Postgres enforces status, claim_token, and a live lease so a lapsed claim
// receives ErrClaimLost with result_evidence untouched. The returned boolean is
// false with nil error only when the claim still holds and the key already
// exists (or a contradicting refusal marker already exists); the caller must
// reconcile instead of sending.
func (s *Store) RecordProgressIfAbsent(ctx context.Context, id uuid.UUID, key string, value any) (bool, error) {
	status, token, err := claimFor(ctx, id)
	if err != nil {
		return false, err
	}
	return s.recordProgressIfAbsentWithClaim(ctx, id, status, token, key, value)
}

func (s *Store) recordProgressIfAbsentWithClaim(ctx context.Context, id uuid.UUID, status string, claimToken int32, key string, value any) (bool, error) {
	key = strings.TrimSpace(key)
	if key == "initial_submitted" && value != true {
		return false, errors.New("initial submission fence must be true")
	}
	if key == "sale_submitted" && value != true {
		return false, errors.New("sale submission fence must be true")
	}
	if err := refuseCustodyKeys(map[string]any{key: value}); err != nil {
		return false, err
	}
	if key == "" {
		return false, fmt.Errorf("intents: progress key is required")
	}
	if claimToken <= 0 || (status != StatusInFlight && status != StatusUnknownNeedsVerify) {
		return false, ErrClaimLost
	}
	b, err := json.Marshal(value)
	if err != nil {
		return false, fmt.Errorf("intents: marshal progress value: %w", err)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, fmt.Errorf("intents: record progress: %w", err)
	}
	res, err := s.db.Gen(ctx).RecordActionProgressIfAbsent(ctx, gen.RecordActionProgressIfAbsentParams{
		Status:     status,
		ClaimToken: claimToken,
		ID:         id,
		MerchantID: mid.UUID(),
		Key:        key,
		Value:      b,
	})
	if err != nil {
		return false, err
	}
	if !res.ClaimMatches {
		return false, ErrClaimLost
	}
	return res.Written, nil
}

func (s *Store) MarkFailedRetryable(ctx context.Context, in gen.BillingAction, nextAttemptAt time.Time, reason string) error {
	id := in.ID
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return scopeErr
	}
	rows, err := s.transitionAndWake(ctx, id, func(ctx context.Context, txs *Store) (int64, time.Time, error) {
		rows, err := txs.db.Gen(ctx).MarkActionFailedRetryable(ctx, gen.MarkActionFailedRetryableParams{
			MerchantID: scopeMerchantID.UUID(), ID: id, NextAttemptAt: nextAttemptAt.UTC(), Reason: &reason, ClaimToken: in.ClaimToken,
		})
		return rows, nextAttemptAt, err
	})
	if err != nil {
		return err
	}
	if rows != 1 {
		return s.fenced(ctx, in, StatusFailedRetryable, reason, nil, errors.New("intent retry transition did not commit"))
	}
	return nil
}

func (s *Store) MarkUnknown(ctx context.Context, in gen.BillingAction, nextAttemptAt time.Time, reason string, evidence map[string]any) error {
	id := in.ID
	if err := refuseCustodyKeys(evidence); err != nil {
		return err
	}

	var raw []byte
	if len(evidence) > 0 {
		var err error
		raw, err = json.Marshal(evidence)
		if err != nil {
			return fmt.Errorf("marshal provider receipt: %w", err)
		}
	}
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return scopeErr
	}
	rows, err := s.transitionAndWake(ctx, id, func(ctx context.Context, txs *Store) (int64, time.Time, error) {
		rows, err := txs.db.Gen(ctx).MarkActionUnknown(ctx, gen.MarkActionUnknownParams{
			MerchantID: scopeMerchantID.UUID(), ID: id, NextAttemptAt: nextAttemptAt.UTC(), Reason: &reason, ResultEvidence: raw, ClaimToken: in.ClaimToken,
		})
		return rows, nextAttemptAt, err
	})
	if err == nil && rows == 0 {
		return s.fenced(ctx, in, StatusUnknownNeedsVerify, reason, evidence, nil)
	}
	return err
}

// MarkFailedTerminal records an unretryable failure. evidence (optional)
// carries structured forensics — e.g. the gateway decline response code that
// the dunning worker's decline classification reads back off the ledger.
func (s *Store) MarkFailedTerminal(ctx context.Context, in gen.BillingAction, reason string, evidence map[string]any) error {
	id := in.ID
	if err := refuseCustodyKeys(evidence); err != nil {
		return err
	}

	var ev []byte
	if len(evidence) > 0 {
		b, err := json.Marshal(evidence)
		if err != nil {
			return fmt.Errorf("intents: marshal evidence: %w", err)
		}
		ev = b
	}
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return scopeErr
	}
	outcome := destructive.OutcomeUncertain
	if noEffect, _ := evidence["destructive_no_effect"].(bool); noEffect {
		outcome = destructive.OutcomeNoEffect
	}
	err := s.finishIntentAction(ctx, id, func(ctx context.Context, local *Store) error {
		if err := oneTerminal(local.db.Gen(ctx).MarkActionFailedTerminal(ctx, gen.MarkActionFailedTerminalParams{MerchantID: scopeMerchantID.UUID(), ID: id, Reason: &reason, ResultEvidence: ev, ClaimToken: in.ClaimToken})); err != nil {
			return err
		}
		if in.IntentType == TypeMethodDelete {
			if _, err := local.db.Gen(ctx).ClearPaymentMethodErasureFence(ctx, gen.ClearPaymentMethodErasureFenceParams{
				MerchantID:   scopeMerchantID.UUID(),
				OperationIds: []uuid.UUID{id},
				Now:          time.Now().UTC(), //openrails:clock erasure fence clear audit timestamp
			}); err != nil {
				return err
			}
		}
		return nil
	}, outcome)
	if errors.Is(err, errTerminalNotCommitted) {
		return s.fenced(ctx, in, StatusFailedTerminal, reason, evidence, err)
	}
	return err
}

// Park returns the intent to pending until nextAttemptAt with the hold's
// reason; an empty reason records no failure.
func (s *Store) Park(ctx context.Context, in gen.BillingAction, nextAttemptAt time.Time, reason string) error {
	return s.park(ctx, in, nextAttemptAt, reason, nil)
}

// Defer returns the intent to pending until it is due. A wait is neither an
// attempt, a failure nor a hold.
func (s *Store) Defer(ctx context.Context, in gen.BillingAction, until time.Time) error {
	return s.park(ctx, in, until, "", nil)
}

func (s *Store) park(ctx context.Context, in gen.BillingAction, nextAttemptAt time.Time, reason string, recovery []byte) error {
	id := in.ID
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return scopeErr
	}
	var failure *string
	if reason != "" {
		failure = &reason
	}
	rows, err := s.transitionAndWake(ctx, id, func(ctx context.Context, txs *Store) (int64, time.Time, error) {
		wake := nextAttemptAt
		rows, err := txs.db.Gen(ctx).ParkAction(ctx, gen.ParkActionParams{
			MerchantID: scopeMerchantID.UUID(), ID: id, NextAttemptAt: nextAttemptAt.UTC(), Reason: failure,
			RecoveryEvidence: recovery, ClaimToken: in.ClaimToken,
		})
		if err != nil || rows != 0 {
			return rows, wake, err
		}
		// The SQL fence refuses to return a submitted payment to pending.
		// Retain it as unknown inside this same transition/wakeup transaction.
		current, err := txs.Get(ctx, id)
		if db.IsNotFound(err) {
			return 0, time.Time{}, nil
		}
		if err != nil || current.Status != StatusInFlight || current.ClaimToken != in.ClaimToken {
			return 0, time.Time{}, err
		}
		submitted, err := hasSubmissionEvidence(current)
		if err != nil {
			return 0, time.Time{}, err
		}
		if submitted {
			// The live-state predicate still protects a concurrently sealed outcome.
			rows, err := txs.db.Gen(ctx).MarkActionUnknown(ctx, gen.MarkActionUnknownParams{
				MerchantID: scopeMerchantID.UUID(), ID: id, NextAttemptAt: nextAttemptAt.UTC(), Reason: failure,
				ResultEvidence: recovery, ClaimToken: in.ClaimToken,
			})
			return rows, wake, err
		}
		return 0, time.Time{}, nil
	})
	if err == nil && rows == 0 {
		return s.fenced(ctx, in, StatusPending, reason, nil, nil)
	}
	return err
}

// ErrHoldClosed is a block on a holding incident that closed before it.
var ErrHoldClosed = errors.New("the holding incident is no longer open")

// Block returns the intent to pending waiting on the open holding incident
// incident, with no next attempt of its own: the incident closing wakes it.
// attempted keeps the claim's attempt (a failure the hold outlasts);
// otherwise it is undone, as a park's. An expiry keeps one wake, at the
// expiry. A submitted payment never blocks: like a park, it is read back
// instead, from now+ParkRetryInterval. An incident no longer open is
// ErrHoldClosed, nothing written.
func (s *Store) Block(ctx context.Context, in gen.BillingAction, incident uuid.UUID, reason string, recovery []byte, attempted bool, now time.Time) error {
	id := in.ID
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return scopeErr
	}
	rows, err := s.transitionAndWake(ctx, id, func(ctx context.Context, txs *Store) (int64, time.Time, error) {
		// Share-locked to commit: its release, after, sees this block.
		if _, err := txs.db.Gen(ctx).LockOpenHold(ctx, incident); errors.Is(err, pgx.ErrNoRows) {
			return 0, time.Time{}, ErrHoldClosed
		} else if err != nil {
			return 0, time.Time{}, err
		}
		rows, err := txs.db.Gen(ctx).BlockAction(ctx, gen.BlockActionParams{
			IncidentID: incident, RecoveryEvidence: recovery, Attempted: attempted, Reason: reason, MerchantID: scopeMerchantID.UUID(), ID: id, ClaimToken: in.ClaimToken,
		})
		if err != nil {
			return 0, time.Time{}, err
		}
		if rows > 0 {
			row, err := txs.Get(ctx, id)
			if err != nil || row.ExpiresAt == nil {
				return rows, time.Time{}, err
			}
			return rows, *row.ExpiresAt, nil
		}
		current, err := txs.Get(ctx, id)
		if db.IsNotFound(err) {
			return 0, time.Time{}, nil
		}
		if err != nil || current.Status != StatusInFlight || current.ClaimToken != in.ClaimToken {
			return 0, time.Time{}, err
		}
		submitted, err := hasSubmissionEvidence(current)
		if err != nil || !submitted {
			return 0, time.Time{}, err
		}
		next := now.Add(ParkRetryInterval)
		failure := reason
		rows, err = txs.db.Gen(ctx).MarkActionUnknown(ctx, gen.MarkActionUnknownParams{
			MerchantID: scopeMerchantID.UUID(), ID: id, NextAttemptAt: next.UTC(), Reason: &failure, ResultEvidence: recovery, ClaimToken: in.ClaimToken,
		})
		return rows, next, err
	})
	if err == nil && rows == 0 {
		return s.fenced(ctx, in, StatusPending, reason, nil, nil)
	}
	return err
}

func (s *Store) MarkSuperseded(ctx context.Context, in gen.BillingAction, reason string) error {
	id := in.ID
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return scopeErr
	}
	superseded := false
	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		local := s.withTxDB(s.db.NewWithPgxTx(tx))
		rows, err := local.db.Gen(ctx).MarkActionSuperseded(ctx, gen.MarkActionSupersededParams{MerchantID: scopeMerchantID.UUID(), ID: id, Reason: &reason, ClaimToken: in.ClaimToken})
		if err != nil || rows == 0 {
			return err
		}
		superseded = true
		if in.IntentType == TypeMethodDelete {
			if _, err := local.db.Gen(ctx).ClearPaymentMethodErasureFence(ctx, gen.ClearPaymentMethodErasureFenceParams{
				MerchantID:   scopeMerchantID.UUID(),
				OperationIds: []uuid.UUID{id},
				Now:          time.Now().UTC(), //openrails:clock erasure fence clear audit timestamp
			}); err != nil {
				return err
			}
		}
		row, err := local.Get(ctx, id)
		if err != nil {
			return err
		}
		if row.DestructiveActionID == nil {
			return nil
		}
		action, ok := destructive.ActionFromContext(ctx)
		if !ok || action.ID != *row.DestructiveActionID {
			return errors.New("superseded command has no original admission")
		}
		outcome := destructive.OutcomeUncertain
		if action.State == destructive.StateReserved {
			outcome = destructive.OutcomeNoEffect
		} else if action.Kind == destructive.CancelSubscription || cancelIntent(row.IntentType) {
			outcome = destructive.OutcomeSucceeded
		}
		return finishIntentActionTx(ctx, tx, row, outcome)
	})
	if err == nil && !superseded {
		return s.fenced(ctx, in, StatusSuperseded, reason, nil, nil)
	}
	return err
}

var errTerminalNotCommitted = errors.New("intent terminal transition did not commit")

// Terminal transitions must actually commit one row; a stale or prohibited
// update is not a successful operation and must not trigger result pruning.
func oneTerminal(rows int64, err error) error {
	if err != nil {
		return err
	}
	if rows != 1 {
		return errTerminalNotCommitted
	}
	return nil
}

// uuidPtrOrNil maps the zero uuid to a NULL column: the two addressing columns
// are nullable and constrained as a pair, so "unset" must reach the DB as NULL
// rather than as a zero uuid no row could ever reference.
func uuidPtrOrNil(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

// GetByIdempotencyKey reads the immutable operation for a request replay.
func (s *Store) GetByIdempotencyKey(ctx context.Context, key string) (gen.BillingAction, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingAction{}, err
	}
	return s.db.Gen(ctx).GetActionByIdempotencyKey(ctx, gen.GetActionByIdempotencyKeyParams{MerchantID: mid.UUID(), IdempotencyKey: key})
}

// LiveTierChange returns the unresolved tier change (NMI upgrade, Stripe tier
// change or engine upgrade) that owns the subscription; db.IsNotFound when none does.
func (s *Store) LiveTierChange(ctx context.Context, subscriptionID uuid.UUID) (gen.BillingAction, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingAction{}, err
	}
	return s.db.Gen(ctx).GetLiveTierChangeAction(ctx, gen.GetLiveTierChangeActionParams{MerchantID: mid.UUID(), SubscriptionID: subscriptionID})
}

// CountInFlightByPSP returns the number of currently leased in_flight actions
// addressed to pspID for the scoped merchant.
func (s *Store) CountInFlightByPSP(ctx context.Context, pspID uuid.UUID) (int64, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return 0, err
	}
	return s.db.Gen(ctx).CountInFlightActionsByPSP(ctx, gen.CountInFlightActionsByPSPParams{
		MerchantID: mid.UUID(),
		PspID:      pspID,
	})
}

// matchOpenControlHold returns the highest-priority open hold.controls incident
// matching work (readonly > limited > disarmed), or uuid.Nil.
func matchOpenControlHold(open []gen.BillingIncident, w holds.Work) (gen.BillingIncident, bool) {
	for _, subject := range []string{incidents.ControlReadonly, incidents.ControlLimited, incidents.ControlDisarmed} {
		for _, inc := range open {
			if inc.Subject == subject && holds.MatchControlHold(inc, w) {
				return inc, true
			}
		}
	}
	return gen.BillingIncident{}, false
}

// textOrNil is v, or nil when it is blank.
func textOrNil(v string) *string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	return &v
}
