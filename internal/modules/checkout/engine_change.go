package checkout

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Engine-owned subscriptions (OpenRails schedules and charges every period)
// change without any provider schedule:
//
//   - A tier upgrade, effective now: one engine charge of new price × seats −
//     unused credit (QuoteModelBUpgrade) on the subscription's saved card, run
//     as an initial_membership operation (or committed directly when credit
//     equals the new price) that mutates this membership in place — keeping its
//     SubscriptionID, checkout session, mandate, and card binding — and opens a
//     fresh period of the new cadence.
//   - More seats, effective now: one engine charge of the added seats for the
//     rest of the period, run as an initial_membership operation that changes
//     this membership in place; its period and price stay.
//   - Fewer seats, a tier downgrade, and every change by staff, effective at
//     period end: the price and seats are scheduled, nothing is charged or
//     refunded, and the renewal bills them.
//
// A charge inherits every engine charge guarantee (admission lock, frozen
// terms, idempotency, issuer authentication, decline custody, lost-submission
// recovery); on refusal nothing changes.

var (
	errTierChangeRenewalDue    = &TierChangeError{Code: billing.CodeSubscriptionChangeRenewalDue, Message: "the current period has ended or its renewal is unresolved; change after the renewal settles"}
	errTierChangeScheduled     = &TierChangeError{Code: billing.CodeSubscriptionChangeAlreadyScheduled, Message: "another plan change is already scheduled for the end of this period"}
	errTierChangeMoved         = &TierChangeError{Code: billing.CodeSubscriptionChangeRefused, Message: "the subscription changed since the change was requested; preview again"}
	errStaffImmediateCharge    = &TierChangeError{Code: billing.CodeCustomerActionRequired, Message: "staff changes take effect at renewal; the customer makes an immediate change"}
	errUpgradeNeedsPartialCard = errors.New("prepaid credit no longer covers full upgrade")
)

// engineUpgradeQuote prices an engine upgrade to target at quantity seats at
// now and freezes the in-place upgrade terms. The preview and the charge share it.
func engineUpgradeQuote(sub *models.Subscription, charged *uuid.UUID, current, target *models.Price, product *models.Product, quantity *int, paid PeriodPaid, now time.Time) (subscriptions.InitialMembershipTerms, error) {
	var terms subscriptions.InitialMembershipTerms
	if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd || (sub.CurrentPeriodEndsAt != nil && !sub.CurrentPeriodEndsAt.After(now)) {
		return terms, errTierChangeRenewalDue
	}
	if charged == nil {
		return terms, ErrPaymentMethodStale
	}
	upgrade, err := modelBUpgradeOf(sub, current, target, quantity)
	if err != nil {
		return terms, err
	}
	upgrade.Paid = paid
	quote, err := QuoteModelBUpgrade(upgrade, now)
	if err != nil {
		return terms, err
	}
	if quote.ChargeNow < 0 {
		return terms, ErrTierChangeCreditExceedsPrice
	}
	terms = subscriptions.InitialMembershipTerms{
		CollectionPolicy: models.CollectionPolicyEngine, SubscriptionID: sub.ID,
		CustomerID: sub.CustomerID, PSPID: sub.PspID, ProductID: product.ID, PriceID: target.ID, PaymentMethodID: *charged, OwnCard: sub.PaymentMethodID != nil,
		ProductName: product.DisplayName, Quantity: subscriptions.CloneQuantity(quantity), Amount: quote.ChargeNow, RecurringAmount: upgrade.New.Micros, Currency: target.Currency, AccessDurationHours: target.AccessDurationHours, RecurringIntervalHours: target.BillingIntervalHours,
		AcceptedAt: quote.PeriodStart, PeriodStart: quote.PeriodStart, PeriodEnd: quote.PeriodEnd,
		Replaces: &subscriptions.ReplacedMembership{SubscriptionID: sub.ID, PriceID: sub.PriceID, PeriodEnd: sub.CurrentPeriodEndsAt.UTC(), Credit: quote.Credit},
	}
	if quote.ChargeNow > 0 {
		terms.PaymentID = uuidutil.NewV7()
	}
	if target.BillingIntervalMonths != nil {
		months := *target.BillingIntervalMonths
		anchor := quote.PeriodStart.UTC()
		terms.RecurringIntervalMonths = &months
		terms.CalendarAnchor = &anchor
		terms.CalendarAccessDefault = target.AccessDurationHours == nil
		if terms.CalendarAccessDefault {
			terms.AccessDurationHours = new(int(quote.PeriodEnd.Sub(quote.PeriodStart) / time.Hour))
		}
	}
	return terms, terms.Validate()
}

// seatIncreaseQuote prices more seats on the current price for the rest of the
// period at now and freezes the terms. Amount zero (the period is ending) adds
// them free.
func seatIncreaseQuote(sub *models.Subscription, charged *uuid.UUID, current *models.Price, product *models.Product, quantity *int, now time.Time) (subscriptions.InitialMembershipTerms, error) {
	var terms subscriptions.InitialMembershipTerms
	if current.BillingIntervalMonths != nil {
		return terms, &TierChangeError{Code: billing.CodeSubscriptionChangeRefused, Message: "calendar subscription seat changes are not supported"}
	}
	if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.After(now) {
		return terms, errTierChangeRenewalDue
	}
	if sub.CurrentPeriodStartsAt == nil || !sub.CurrentPeriodEndsAt.After(*sub.CurrentPeriodStartsAt) {
		return terms, ErrTierChangePeriodUnknown
	}
	if charged == nil {
		return terms, ErrPaymentMethodStale
	}
	if sub.Quantity == nil || quantity == nil || *quantity <= *sub.Quantity {
		return terms, errors.New("a seat increase needs more seats than the subscription has")
	}
	added, err := seatPriceAmount(current, *quantity-*sub.Quantity)
	if err != nil {
		return terms, err
	}
	charge, err := QuoteSeatIncrease(added, *sub.CurrentPeriodStartsAt, *sub.CurrentPeriodEndsAt, now)
	if err != nil {
		return terms, err
	}
	recurring, err := seatPrice(current, quantity)
	if err != nil {
		return terms, err
	}
	terms = subscriptions.InitialMembershipTerms{
		CollectionPolicy: models.CollectionPolicyEngine, SubscriptionID: sub.ID,
		CustomerID: sub.CustomerID, PSPID: sub.PspID, ProductID: product.ID, PriceID: current.ID, PaymentMethodID: *charged,
		ProductName: product.DisplayName, Quantity: subscriptions.CloneQuantity(quantity), Amount: charge, RecurringAmount: recurring, Currency: current.Currency, AccessDurationHours: sub.AccessDurationHoursSnapshot, RecurringIntervalHours: current.BillingIntervalHours,
		AcceptedAt: now, PeriodStart: now, PeriodEnd: sub.CurrentPeriodEndsAt.UTC(),
		Adds: &subscriptions.AddedSeats{FromQuantity: *sub.Quantity},
	}
	if charge == 0 {
		return terms, nil
	}
	terms.PaymentID = uuidutil.NewV7()
	return terms, terms.Validate()
}

func (s *Collector) processEngineUpgrade(ctx context.Context, req *SubscriptionChangeRequest, user *CustomerIdentity, c *changeTarget) (*TierChangeResponse, error) {
	paid, err := periodKept(ctx, s.deps.db, c.sub, c.currentPrice.Currency)
	if err != nil {
		return nil, err
	}
	terms, err := engineUpgradeQuote(c.sub, c.charged, c.currentPrice, c.price, c.product, c.quantity, paid, s.now())
	if err != nil {
		return nil, err
	}
	fullyCredited := false
	if terms.Amount > 0 && !req.Staff {
		creditAvail, cerr := previewFiatCredit(ctx, s.deps.db.Gen(ctx), c.sub.MerchantID, c.sub.CustomerID, terms.Currency, singleProductAllocation(billing.InvoiceOriginSubscription, terms.ProductID, terms.Amount), s.now())
		if cerr != nil {
			return nil, cerr
		}
		if creditAvail >= terms.Amount {
			fullyCredited = true
		} else {
			return s.enqueueEngineChange(ctx, req, user, c.sub, terms)
		}
	} else if terms.Amount > 0 {
		return s.enqueueEngineChange(ctx, req, user, c.sub, terms)
	}
	if req.Staff {
		return nil, errStaffImmediateCharge
	}
	key := tierChangeIdempotencyKey(tierChangeCustomer(user), req.IdempotencyKey)
	database := s.deps.db
	var replayed *TierChangeResponse
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := database.NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: c.sub.MerchantID, ID: c.sub.CustomerID}); err != nil {
			return err
		}
		if existing, found, err := s.replayZeroChargeEngineUpgrade(ctx, d, key, req, user); err != nil {
			return err
		} else if found {
			replayed = existing
			return nil
		}
		if _, err := subscriptions.LockReplacedMembership(ctx, d, terms, c.sub.Rail, true); err != nil {
			return err
		}
		slot := intents.MembershipSlot{MerchantID: c.sub.MerchantID, CustomerID: c.sub.CustomerID, ProductID: terms.ProductID, At: terms.AcceptedAt, Changes: &c.sub.ID}
		if err := slot.Refuse(ctx, d.Gen(ctx)); err != nil {
			return err
		}
		appliedTerms := terms
		if fullyCredited && appliedTerms.Amount > 0 {
			drawn, derr := drawFiatCredit(ctx, d, s.now(), c.sub.CustomerID, appliedTerms.Currency, singleProductAllocation(billing.InvoiceOriginSubscription, appliedTerms.ProductID, appliedTerms.Amount), "upgrade", ledger.Coord{
				Operation: ledger.OpInvoice,
				Source:    "upgrade_credit",
				SourceID:  "upgrade:" + key,
			}, nil)
			if derr != nil {
				return derr
			}
			if drawn < appliedTerms.Amount {
				return errUpgradeNeedsPartialCard
			}
			appliedTerms.CreditedAmount = drawn
			appliedTerms.Amount = 0
			appliedTerms.PaymentID = uuid.Nil
		}
		_, err := s.deps.lifecycle.UpgradeEngineInPlaceTx(ctx, d, appliedTerms, c.sub.Rail, "", "", key, staffChange(req), nil)
		return err
	})
	if errors.Is(err, errUpgradeNeedsPartialCard) {
		return s.enqueueEngineChange(ctx, req, user, c.sub, terms)
	}
	if err != nil {
		return nil, s.engineUpgradeRefusal(ctx, err, c.sub)
	}
	if replayed != nil {
		return replayed, nil
	}
	subID := billing.SubscriptionID(c.sub.ID)
	end := terms.PeriodEnd
	money := moneyutil.Wire{}
	resp := &TierChangeResponse{
		Status: "succeeded", Effective: "now", PriceID: c.price.PublicID, Quantity: subscriptions.CloneQuantity(terms.Quantity), Rail: billing.Rail(c.sub.Rail), SubscriptionID: &subID,
		Currency: catalog.Currency(terms.Currency), AmountDueNow: "0", NextChargeAmount: money.Amount(terms.RecurringAmount, terms.Currency), NextChargeDate: &end,
		Message: "Upgraded to " + terms.ProductName,
	}
	if money.Err != nil {
		return nil, money.Err
	}
	return resp, nil
}

// addEngineSeats charges more seats now. Seats that cost nothing (the period
// is ending) are added without a charge.
func (s *Collector) addEngineSeats(ctx context.Context, req *SubscriptionChangeRequest, user *CustomerIdentity, c *changeTarget) (*TierChangeResponse, error) {
	terms, err := seatIncreaseQuote(c.sub, c.charged, c.currentPrice, c.product, c.quantity, s.now())
	if err != nil {
		return nil, err
	}
	fullyCredited := false
	if terms.Amount > 0 && !req.Staff {
		creditAvail, cerr := previewFiatCredit(ctx, s.deps.db.Gen(ctx), c.sub.MerchantID, c.sub.CustomerID, terms.Currency, singleProductAllocation(billing.InvoiceOriginSubscription, terms.ProductID, terms.Amount), s.now())
		if cerr != nil {
			return nil, cerr
		}
		if creditAvail >= terms.Amount {
			fullyCredited = true
		} else {
			return s.enqueueEngineChange(ctx, req, user, c.sub, terms)
		}
	} else if terms.Amount > 0 {
		return s.enqueueEngineChange(ctx, req, user, c.sub, terms)
	}
	key := tierChangeIdempotencyKey(tierChangeCustomer(user), req.IdempotencyKey)
	database := s.deps.db
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := database.NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: c.sub.MerchantID, ID: c.sub.CustomerID}); err != nil {
			return err
		}
		if _, err := subscriptions.LockSeatMembership(ctx, d, terms, c.sub.Rail, true); err != nil {
			return err
		}
		appliedTerms := terms
		if fullyCredited && appliedTerms.Amount > 0 {
			drawn, derr := drawFiatCredit(ctx, d, s.now(), c.sub.CustomerID, appliedTerms.Currency, singleProductAllocation(billing.InvoiceOriginSubscription, appliedTerms.ProductID, appliedTerms.Amount), "upgrade", ledger.Coord{
				Operation: ledger.OpInvoice,
				Source:    "upgrade_credit",
				SourceID:  "seats:" + key,
			}, nil)
			if derr != nil {
				return derr
			}
			if drawn < appliedTerms.Amount {
				return errUpgradeNeedsPartialCard
			}
			appliedTerms.CreditedAmount = drawn
			appliedTerms.Amount = 0
			appliedTerms.PaymentID = uuid.Nil
		}
		return s.deps.lifecycle.AddSeatsTx(ctx, d, appliedTerms, c.sub.Rail, "", "", staffChange(req))
	})
	if errors.Is(err, errUpgradeNeedsPartialCard) {
		return s.enqueueEngineChange(ctx, req, user, c.sub, terms)
	}
	if err != nil {
		return nil, s.engineUpgradeRefusal(ctx, err, c.sub)
	}
	subID := billing.SubscriptionID(c.sub.ID)
	end := terms.PeriodEnd
	money := moneyutil.Wire{}
	resp := &TierChangeResponse{
		Status: "succeeded", Effective: "now", PriceID: c.currentPrice.PublicID, Quantity: subscriptions.CloneQuantity(terms.Quantity), Rail: billing.Rail(c.sub.Rail), SubscriptionID: &subID,
		Currency: catalog.Currency(terms.Currency), AmountDueNow: "0", NextChargeAmount: money.Amount(terms.RecurringAmount, terms.Currency), NextChargeDate: &end,
		Message: fmt.Sprintf("Now %d seats; nothing is due before %s.", *terms.Quantity, end.UTC().Format("January 2, 2006")),
	}
	if money.Err != nil {
		return nil, money.Err
	}
	return resp, nil
}

// enqueueEngineChange runs an accepted engine charge as the durable operation
// the request's Idempotency-Key names. Only the customer, present, charges a
// change now, so limited writes never hold it.
func (s *Collector) enqueueEngineChange(ctx context.Context, req *SubscriptionChangeRequest, user *CustomerIdentity, sub *models.Subscription, terms subscriptions.InitialMembershipTerms) (*TierChangeResponse, error) {
	if req.Staff {
		return nil, errStaffImmediateCharge
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if s.deps.intents == nil || s.deps.lifecycle == nil || s.deps.config == nil || s.deps.subscriptions == nil {
		return nil, errors.New("engine subscription change services unavailable")
	}
	ctx = db.WithPSPID(ctx, sub.PspID)
	key := tierChangeIdempotencyKey(tierChangeCustomer(user), req.IdempotencyKey)
	requested := strings.TrimSpace(req.PriceID)
	fingerprint := sha256.Sum256([]byte(strings.Join([]string{terms.CustomerID.String(), sub.ID.String(), terms.PriceID.String(), strconv.Itoa(subscriptions.SeatCount(terms.Quantity)), key}, "\x00")))
	reason := "customer tier upgrade"
	if terms.Adds != nil {
		reason = "customer seat increase"
	} else if terms.ItemChange != nil {
		if terms.ItemChange.Action == subscriptions.ItemMutationAdd {
			reason = "customer add subscription item"
		} else {
			reason = "customer update subscription item"
		}
	}
	database := s.deps.db
	var operation gen.BillingAction
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := database.NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: terms.CustomerID}); err != nil {
			return err
		}
		method, err := d.Gen(ctx).GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: mid.UUID(), ID: terms.PaymentMethodID})
		if err != nil {
			return err
		}
		if method.CustomerID != terms.CustomerID || method.Rail != string(sub.Rail) || !payments.Chargeable(method) {
			return payments.ErrInstrumentChanged
		}
		if err := payments.MayCharge(ctx, d.Gen(ctx), method, terms.PSPID); errors.Is(err, payments.ErrPSPCannotCharge) {
			return fmt.Errorf("%w: %w", payments.ErrInstrumentChanged, err)
		} else if err != nil {
			return err
		}
		var deploymentURL string
		if cfg := s.deps.effectiveConfig(); cfg != nil {
			deploymentURL = cfg.HyperSwitch.APIBaseURL
		}
		binding, err := payments.FreezeCustodianBinding(ctx, s.deps.custodians, d.Gen(ctx), payments.CustodyOf(d), method, terms.PSPID, deploymentURL)
		if err != nil {
			return err
		}
		if err := payments.ValidateEngineInstrumentWith(s.deps.custodians, method.Rail, payments.FreezeInstrument(method, terms.PSPID), binding); err != nil {
			return err
		}
		if _, err := d.Gen(ctx).GetPSPForCutoverWrite(ctx, gen.GetPSPForCutoverWriteParams{MerchantID: mid.UUID(), ID: terms.PSPID}); err != nil {
			return err
		}
		psp, live, err := merchants.Of(d).PSPScopeByID(ctx, mid, terms.PSPID)
		if err != nil {
			return err
		}
		if !live || psp.Archived || psp.Rail != method.Rail {
			return &TierChangeError{Code: billing.CodeSubscriptionChangeRefused, Message: "the subscription's payment provider account is no longer available"}
		}
		instrument, err := enrollmentInstrument(ctx, d.Gen(ctx), method, terms.PSPID)
		if err != nil {
			return err
		}
		email := ""
		if user.Email != nil {
			email = strings.TrimSpace(*user.Email)
		}
		// Apply any partial same-currency fiat prepaid credit balance before
		// enqueueing the remaining card charge (leaving at least 1 minor unit
		// for the card when balance grew concurrently, since 100% credit-covered
		// upgrades settle inline above).
		if terms.Amount > 0 && terms.ItemChange == nil {
			creditNeed := terms.Amount
			now := s.now()
			avail, cerr := previewFiatCredit(ctx, d.Gen(ctx), mid.UUID(), terms.CustomerID, terms.Currency, singleProductAllocation(billing.InvoiceOriginSubscription, terms.ProductID, creditNeed), now)
			if cerr != nil {
				return cerr
			}
			if avail > 0 && avail < terms.Amount {
				if _, minErr := moneyutil.NativeToRailMinorExact(terms.Currency, terms.Amount-avail); minErr == nil {
					drawn, derr := drawFiatCredit(ctx, d, now, terms.CustomerID, terms.Currency, singleProductAllocation(billing.InvoiceOriginSubscription, terms.ProductID, avail), "upgrade", upgradeCreditDraw(key).Coord, nil)
					if derr != nil {
						return derr
					}
					if drawn > 0 {
						terms.CreditedAmount = drawn
						terms.Amount -= drawn
					}
				}
			}
		}
		payload := subscriptions.InitialMembershipPayload{Terms: terms, Instrument: instrument, RequestFingerprint: fmt.Sprintf("%x", fingerprint), PurchaseIdempotencyKey: key, CustodianBinding: binding, PSP: psp.Key, Email: email, RequestedPrice: requested}
		expires := engineChangeExpiry(terms)
		operation, err = intents.NewStore(d).Enqueue(ctx, intents.EnqueueParams{MerchantID: mid.UUID(), Provider: method.Rail, PspID: terms.PSPID, IntentType: TypeInitialMembership, SubscriptionID: &sub.ID, PriceID: &terms.PriceID, Payload: payload, IdempotencyKey: InitialMembershipIdempotencyKey(key), NextAttemptAt: terms.AcceptedAt, Origin: intents.OriginUser, Actor: terms.CustomerID.String(), OriginReason: reason, ExpiresAt: &expires, Inline: true})
		return err
	})
	var conflict *pgconn.PgError
	if errors.As(err, &conflict) && conflict.Code == "23505" && conflict.ConstraintName == tierChangeSubjectConstraint {
		return nil, s.tierChangeInFlight(ctx, sub.ID)
	}
	if err != nil {
		return nil, s.engineUpgradeRefusal(ctx, err, sub)
	}
	subject := tierChangeSubject{UserID: terms.CustomerID.String(), SubscriptionID: sub.ID, RequestedPrice: requested, PriceID: terms.PriceID, Quantity: subscriptions.CloneQuantity(terms.Quantity)}
	current, err := s.deps.intents.EnqueueOwnedAndExecute(ctx, initialMembershipReplayParams(operation), func(in gen.BillingAction) error { return tierChangeOwnedBy(in, subject) })
	if err != nil {
		return nil, err
	}
	return s.tierChangeResponse(ctx, current)
}

// engineChangeExpiry is when a change charged now expires unsent: its frozen
// quote holds as long as a checkout session's, and never past the period it
// prorates. An operation already submitted is verified, never expired.
func engineChangeExpiry(terms subscriptions.InitialMembershipTerms) time.Time {
	expires := terms.AcceptedAt.Add(lifetime)
	if terms.PeriodEnd.Before(expires) {
		return terms.PeriodEnd
	}
	return expires
}

// engineUpgradeRefusal types an admission refusal; nothing was charged.
func (s *Collector) engineUpgradeRefusal(ctx context.Context, err error, sub *models.Subscription) error {
	var typed *TierChangeError
	switch {
	case errors.As(err, &typed):
		return err
	case errors.Is(err, subscriptions.ErrSubscriptionItemCadenceMismatch):
		return err
	case errors.Is(err, subscriptions.ErrUpgradeRenewalDue):
		return errTierChangeRenewalDue
	case errors.Is(err, subscriptions.ErrUpgradeReplacedChanged):
		return errTierChangeMoved
	case errors.Is(err, payments.ErrInstrumentChanged):
		return ErrPaymentMethodStale
	}
	var inFlight *TierChangeInFlightError
	if owner := s.refuseTierChangeInFlight(ctx, sub); errors.As(owner, &inFlight) {
		return owner
	}
	return err
}

// scheduleEngineChange makes the change the subscription's pending change
// for the end of the current period; nothing is charged. Repeating it answers
// the same result.
func (s *Collector) scheduleEngineChange(ctx context.Context, c *changeTarget) (*TierChangeResponse, error) {
	if err := s.engineScheduleAdmissible(c); err != nil {
		return nil, err
	}
	next, product, quantity, err := s.renewalTarget(ctx, c)
	if err != nil {
		return nil, err
	}
	sub := c.sub
	// Once the renewal is due no change is scheduled into it; the one already
	// pending is answered again.
	scheduled := sub.Pending != nil && sub.Pending.PriceID == next.ID && subscriptions.SameQuantity(sub.Pending.Quantity, quantity)
	if !scheduled && !sub.CurrentPeriodEndsAt.After(s.now()) {
		return nil, errTierChangeRenewalDue
	}
	err = subscriptions.NewSubscriptionRepo(s.deps.db).ReplaceScheduledChange(ctx, sub.ID, subscriptions.RenewalChange{
		ExpectedPriceID: sub.PriceID, ExpectedQuantity: subscriptions.CloneQuantity(sub.Quantity), ExpectedPending: sub.Pending,
		PriceID: next.ID, Quantity: quantity, Staff: c.staff,
	}, s.now())
	if err := scheduleRefusal(err); err != nil {
		return nil, err
	}
	amount, err := seatPrice(next, quantity)
	if err != nil {
		return nil, err
	}
	end := *sub.CurrentPeriodEndsAt
	subID := billing.SubscriptionID(sub.ID)
	money := moneyutil.Wire{}
	resp := &TierChangeResponse{
		Status: "succeeded", Effective: "period_end", PriceID: next.PublicID, Quantity: quantity,
		Rail: billing.Rail(sub.Rail), SubscriptionID: &subID, DelayedStart: &end,
		Currency: catalog.Currency(next.Currency), AmountDueNow: "0", NextChargeAmount: money.Amount(amount, next.Currency), NextChargeDate: &end,
		Message: fmt.Sprintf("Scheduled: %s%s from %s. Nothing is charged now.", product.DisplayName, seatsText(quantity), end.UTC().Format("January 2, 2006")),
	}
	if money.Err != nil {
		return nil, money.Err
	}
	return resp, nil
}

// cancelEngineChange answers a change back to what the subscription bills
// now: its pending change is canceled and nothing is charged.
func (s *Collector) cancelEngineChange(ctx context.Context, c *changeTarget) (*TierChangeResponse, error) {
	sub := c.sub
	if sub.CurrentPeriodEndsAt == nil || sub.CurrentPeriodEndsAt.IsZero() {
		return nil, ErrTierChangePeriodUnknown
	}
	err := subscriptions.NewSubscriptionRepo(s.deps.db).ReplaceScheduledChange(ctx, sub.ID, subscriptions.RenewalChange{
		ExpectedPriceID: sub.PriceID, ExpectedQuantity: subscriptions.CloneQuantity(sub.Quantity), ExpectedPending: sub.Pending,
		PriceID: sub.PriceID, Quantity: subscriptions.CloneQuantity(sub.Quantity), Staff: c.staff,
	}, s.now())
	if err := scheduleRefusal(err); err != nil {
		return nil, err
	}
	amount, err := seatPrice(c.currentPrice, sub.Quantity)
	if err != nil {
		return nil, err
	}
	end := *sub.CurrentPeriodEndsAt
	subID := billing.SubscriptionID(sub.ID)
	money := moneyutil.Wire{}
	resp := &TierChangeResponse{
		Status: "succeeded", Effective: "now", PriceID: c.currentPrice.PublicID, Quantity: subscriptions.CloneQuantity(sub.Quantity),
		Rail: billing.Rail(sub.Rail), SubscriptionID: &subID,
		Currency: catalog.Currency(c.currentPrice.Currency), AmountDueNow: "0", NextChargeAmount: money.Amount(amount, c.currentPrice.Currency), NextChargeDate: &end,
		Message: "The scheduled change is canceled; nothing is charged.",
	}
	if money.Err != nil {
		return nil, money.Err
	}
	return resp, nil
}

func scheduleRefusal(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, subscriptions.ErrRebillTermsCommitted), errors.Is(err, subscriptions.ErrUpgradeRenewalDue):
		return errTierChangeRenewalDue
	case errors.Is(err, subscriptions.ErrUpgradeReplacedChanged):
		return errTierChangeMoved
	case errors.Is(err, subscriptions.ErrChangeAlreadyScheduled):
		return errTierChangeScheduled
	}
	return err
}

// engineScheduleAdmissible refuses what the period-end renewal could not
// honour, and a change to another tier while one is pending: a pending tier
// change is canceled by changing back.
func (s *Collector) engineScheduleAdmissible(c *changeTarget) error {
	sub := c.sub
	if sub.CurrentPeriodEndsAt == nil || sub.CurrentPeriodEndsAt.IsZero() {
		return ErrTierChangePeriodUnknown
	}
	if c.sub.Pending != nil && c.tier && c.sub.Pending.PriceID != c.price.ID {
		return errTierChangeScheduled
	}
	if !c.tier {
		if c.currentPrice.BillingIntervalMonths != nil {
			return &TierChangeError{Code: billing.CodeSubscriptionChangeRefused, Message: "calendar subscription seat changes are not supported"}
		}
		return nil
	}
	if !hasValidRecurringCycle(c.price) {
		return ErrTierChangeCycleUnknown
	}
	return nil
}

func hasValidRecurringCycle(p *models.Price) bool {
	if p == nil {
		return false
	}
	hasHours := p.BillingIntervalHours != nil
	hasMonths := p.BillingIntervalMonths != nil
	if hasHours == hasMonths {
		return false
	}
	if hasMonths {
		return *p.BillingIntervalMonths >= 1 && *p.BillingIntervalMonths <= 1200
	}
	return *p.BillingIntervalHours > 0
}

// renewalTarget is the price and seats the next renewal bills after a
// deferred change: the target of a tier change, else the pending change's
// price unless the request names one; seats within that price's bounds.
func (s *Collector) renewalTarget(ctx context.Context, c *changeTarget) (*models.Price, *models.Product, *int, error) {
	if c.tier || c.priceGiven || c.sub.Pending == nil || c.sub.Pending.PriceID == c.price.ID {
		return c.price, c.product, subscriptions.CloneQuantity(c.quantity), nil
	}
	price, err := s.deps.prices.GetByID(ctx, c.sub.Pending.PriceID)
	if err != nil {
		return nil, nil, nil, err
	}
	product, err := s.deps.products.GetByID(ctx, price.ProductID)
	if err != nil {
		return nil, nil, nil, err
	}
	quantity, err := changeQuantity(&SubscriptionChangeRequest{Quantity: c.requested}, c.sub, price)
	return price, product, quantity, err
}

// previewEngineSchedule quotes what scheduleEngineChange records.
func (s *Collector) previewEngineSchedule(ctx context.Context, resp *TierChangePreviewResponse, c *changeTarget) (*TierChangePreviewResponse, error) {
	if err := s.engineScheduleAdmissible(c); err != nil {
		return nil, err
	}
	if !c.sub.CurrentPeriodEndsAt.After(s.now()) {
		return nil, errTierChangeRenewalDue
	}
	next, product, quantity, err := s.renewalTarget(ctx, c)
	if err != nil {
		return nil, err
	}
	amount, err := seatPrice(next, quantity)
	if err != nil {
		return nil, err
	}
	end := *c.sub.CurrentPeriodEndsAt
	money := moneyutil.Wire{}
	resp.PriceID, resp.Quantity, resp.Effective, resp.CreditedAmount, resp.AmountDue, resp.NextChargeAmount, resp.NextChargeDate = next.PublicID, quantity, "period_end", money.Amount(0, next.Currency), money.Amount(0, next.Currency), money.Amount(amount, next.Currency), &end
	resp.Message = fmt.Sprintf("No charge now. From %s: %s%s at %s.", end.UTC().Format("January 2, 2006"), product.DisplayName, seatsText(quantity), formatMinorAmount(amount, next.Currency))
	return resp, money.Err
}

// previewEngineCancel quotes a change back to what the subscription bills.
func previewEngineCancel(resp *TierChangePreviewResponse, c *changeTarget) (*TierChangePreviewResponse, error) {
	amount, err := seatPrice(c.currentPrice, c.sub.Quantity)
	if err != nil {
		return nil, err
	}
	money := moneyutil.Wire{}
	resp.Effective, resp.CreditedAmount, resp.AmountDue, resp.NextChargeAmount, resp.NextChargeDate = "now", money.Amount(0, c.currentPrice.Currency), money.Amount(0, c.currentPrice.Currency), money.Amount(amount, c.currentPrice.Currency), c.sub.CurrentPeriodEndsAt
	resp.Message = "No charge. The scheduled change is canceled."
	return resp, money.Err
}

// previewEngineUpgrade quotes exactly what processEngineUpgrade charges.
func (s *Collector) previewEngineUpgrade(ctx context.Context, resp *TierChangePreviewResponse, c *changeTarget) (*TierChangePreviewResponse, error) {
	paid, err := periodKept(ctx, s.deps.db, c.sub, c.currentPrice.Currency)
	if err != nil {
		return nil, err
	}
	terms, err := engineUpgradeQuote(c.sub, c.charged, c.currentPrice, c.price, c.product, c.quantity, paid, s.now())
	if err != nil {
		return nil, err
	}
	creditApply, err := previewFiatCredit(ctx, s.deps.db.Gen(ctx), c.sub.MerchantID, c.sub.CustomerID, terms.Currency, singleProductAllocation(billing.InvoiceOriginSubscription, terms.ProductID, terms.Amount), s.now())
	if err != nil {
		return nil, err
	}
	amountDue := max(terms.Amount-creditApply, 0)
	end := terms.PeriodEnd
	money := moneyutil.Wire{}
	dueWire := money.Amount(amountDue, terms.Currency)
	resp.Effective, resp.CreditedAmount, resp.AmountDue, resp.AmountDueNow, resp.NextChargeAmount, resp.NextChargeDate = "now", money.Amount(creditApply, terms.Currency), dueWire, dueWire, money.Amount(terms.RecurringAmount, terms.Currency), &end
	if amountDue == 0 {
		resp.Message = fmt.Sprintf("No charge now. You'll be charged %s on %s.", formatMinorAmount(terms.RecurringAmount, terms.Currency), end.UTC().Format("January 2, 2006"))
	} else {
		resp.Message = fmt.Sprintf("You'll be charged %s now and %s on %s.", formatMinorAmount(amountDue, terms.Currency), formatMinorAmount(terms.RecurringAmount, terms.Currency), end.UTC().Format("January 2, 2006"))
	}
	return resp, money.Err
}

// previewEngineSeats quotes exactly what addEngineSeats charges.
func (s *Collector) previewEngineSeats(ctx context.Context, resp *TierChangePreviewResponse, c *changeTarget) (*TierChangePreviewResponse, error) {
	terms, err := seatIncreaseQuote(c.sub, c.charged, c.currentPrice, c.product, c.quantity, s.now())
	if err != nil {
		return nil, err
	}
	creditApply, err := previewFiatCredit(ctx, s.deps.db.Gen(ctx), c.sub.MerchantID, c.sub.CustomerID, terms.Currency, singleProductAllocation(billing.InvoiceOriginSubscription, terms.ProductID, terms.Amount), s.now())
	if err != nil {
		return nil, err
	}
	amountDue := max(terms.Amount-creditApply, 0)
	end := terms.PeriodEnd
	money := moneyutil.Wire{}
	dueWire := money.Amount(amountDue, terms.Currency)
	resp.Effective, resp.CreditedAmount, resp.AmountDue, resp.AmountDueNow, resp.NextChargeAmount, resp.NextChargeDate = "now", money.Amount(creditApply, terms.Currency), dueWire, dueWire, money.Amount(terms.RecurringAmount, terms.Currency), &end
	resp.Message = fmt.Sprintf("You'll be charged %s now for %d more seats and %s on %s.", formatMinorAmount(amountDue, terms.Currency), *c.quantity-*c.sub.Quantity, formatMinorAmount(terms.RecurringAmount, terms.Currency), end.UTC().Format("January 2, 2006"))
	return resp, money.Err
}

// seatsText names a quantity's seats in copy: "" for a price without seats.
func seatsText(q *int) string {
	if q == nil {
		return ""
	}
	return fmt.Sprintf(" for %d seats", *q)
}

// engineChangeResponse renders an engine change charged now: the same
// membership while unresolved and once paid, mutated in place with its new
// plan or seats.
func (s *Collector) engineChangeResponse(ctx context.Context, in gen.BillingAction, priceID billing.PriceID) (*TierChangeResponse, error) {
	p, err := subscriptions.DecodeInitialMembershipPayload(in)
	if err != nil {
		return nil, err
	}
	changed, ok := p.Terms.Changed()
	if !ok {
		return nil, fmt.Errorf("intent %s is not a subscription change", in.ID)
	}
	subID := billing.SubscriptionID(changed)
	end := p.Terms.PeriodEnd
	money := moneyutil.Wire{}
	resp := &TierChangeResponse{
		Effective: "now", PriceID: priceID, Quantity: subscriptions.CloneQuantity(p.Terms.Quantity),
		Rail: billing.Rail(in.Rail), SubscriptionID: &subID,
		Currency: catalog.Currency(p.Terms.Currency), AmountDueNow: money.Amount(p.Terms.Amount, p.Terms.Currency), NextChargeAmount: money.Amount(p.Terms.RecurringAmount, p.Terms.Currency), NextChargeDate: &end,
	}
	if money.Err != nil {
		return nil, money.Err
	}
	switch in.Status {
	case intents.StatusSucceeded:
		if err := intents.ValidateInitialMembershipTerminal(in); err != nil {
			return nil, err
		}
		// The membership its completion recorded (a Successor upgrade's
		// successor, when it completed before upgrades kept their membership).
		landed, err := uuid.Parse(intents.EvidenceString(in, "subscription_id"))
		if err != nil {
			return nil, err
		}
		sub, err := s.deps.subscriptions.GetByID(ctx, landed)
		if err != nil {
			return nil, err
		}
		if sub.CancelAtPeriodEnd || sub.Status == models.StatusEnded {
			resp.NextChargeAmount, resp.NextChargeDate = money.Amount(0, p.Terms.Currency), nil
		}
		id := billing.SubscriptionID(landed)
		resp.Status, resp.SubscriptionID = "succeeded", &id
		if tx := intents.EvidenceString(in, "transaction_id"); tx != "" {
			resp.TransactionID = &tx
		}
		resp.Message = intents.EvidenceString(in, "message")
		return resp, money.Err
	case intents.StatusFailedTerminal, intents.StatusExpired, intents.StatusSuperseded, intents.StatusDiscarded:
		var evidence struct {
			Declined bool `json:"declined"`
		}
		_ = json.Unmarshal(in.ResultEvidence, &evidence)
		if evidence.Declined {
			return nil, &TierChangeDeclinedError{Reason: operationReason(in), Message: operationFailure(in).Message}
		}
		return nil, tierChangeRefused(in, "", 0, "")
	default:
		if authenticationRequired(in) {
			// The customer's answer carries the issuer challenge as next_action.
			resp.Status = "requires_action"
			resp.Message = "The card issuer requires authentication: complete next_action, then confirm the change"
			return resp, nil
		}
		return tierChangeProcessing(resp)
	}
}
