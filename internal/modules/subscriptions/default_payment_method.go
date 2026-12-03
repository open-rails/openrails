package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/open-rails/openrails/internal/logx"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/mandates"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// The two-level default: a priced card subscription charges its own card,
// else its customer's default card. SQL reads use the card_subscription
// column, written at insert from CardSubscription.

// FollowsDefault reports whether sub, having no card of its own, charges its
// customer's default card: an NMI subscription, or a Stripe one OpenRails
// collects.
func FollowsDefault(sub *models.Subscription) bool {
	return sub.PaymentMethodID == nil && CardSubscription(sub)
}

// CardSubscription is models.CardSubscription of sub.
func CardSubscription(sub *models.Subscription) bool {
	return models.CardSubscription(sub.Rail, sub.CollectionPolicy)
}

// PaymentMethodOf is the card sub charges: its own, else the default it
// follows; nil when it has neither.
func PaymentMethodOf(ctx context.Context, q *gen.Queries, sub *models.Subscription) (*uuid.UUID, error) {
	if !FollowsDefault(sub) {
		return sub.PaymentMethodID, nil
	}
	var price *uuid.UUID
	if sub.PriceID != uuid.Nil {
		price = &sub.PriceID
	}
	return q.ResolveSubscriptionPaymentMethodID(ctx, gen.ResolveSubscriptionPaymentMethodIDParams{
		MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, PriceID: price,
		CardSubscription: CardSubscription(sub),
	})
}

// ownCardAtPurchase is the card a subscription bought with method keeps as
// its own: none when method is already the customer's default, which it then
// follows.
func ownCardAtPurchase(ctx context.Context, d *db.DB, sub *models.Subscription, method uuid.UUID) (*uuid.UUID, error) {
	if method == uuid.Nil {
		return nil, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	following := *sub
	following.MerchantID, following.PaymentMethodID = mid.UUID(), nil
	def, err := PaymentMethodOf(ctx, d.Gen(ctx), &following)
	if err != nil || (def != nil && *def == method) {
		return nil, err
	}
	return &method, nil
}

// paymentMethodsOf is the card each of subs charges, by subscription.
func paymentMethodsOf(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, subs []*models.Subscription) (map[uuid.UUID]uuid.UUID, error) {
	out := make(map[uuid.UUID]uuid.UUID, len(subs))
	var customers []uuid.UUID
	seen := map[uuid.UUID]bool{}
	for _, s := range subs {
		switch {
		case s.PaymentMethodID != nil:
			out[s.ID] = *s.PaymentMethodID
		case followsPricedDefault(s) && !seen[s.CustomerID]:
			seen[s.CustomerID] = true
			customers = append(customers, s.CustomerID)
		}
	}
	if len(customers) == 0 {
		return out, nil
	}
	rows, err := q.ListCustomersDefaultPaymentMethods(ctx, gen.ListCustomersDefaultPaymentMethodsParams{MerchantID: merchantID, CustomerIds: customers})
	if err != nil {
		return nil, err
	}
	defaults := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, r := range rows {
		defaults[r.CustomerID] = r.DefaultPaymentMethodID
	}
	for _, s := range subs {
		if !followsPricedDefault(s) {
			continue
		}
		if id, ok := defaults[s.CustomerID]; ok {
			out[s.ID] = id
		}
	}
	return out, nil
}

// followsPricedDefault: sub follows its customer's default and has a price,
// as SQL reads of card_subscription require.
func followsPricedDefault(sub *models.Subscription) bool {
	return FollowsDefault(sub) && sub.PriceID != uuid.Nil
}

// ErrDefaultPaymentMethodRequired: the card a subscription would follow does
// not exist; the customer has no default.
var ErrDefaultPaymentMethodRequired = apperr.New(http.StatusBadRequest, billing.CodeDefaultPaymentMethodRequired, "the customer has no default card")

// ErrDefaultPaymentMethodInvalid: the card cannot be the customer's default.
var ErrDefaultPaymentMethodInvalid = apperr.New(http.StatusBadRequest, billing.CodeDefaultPaymentMethodInvalid, "the card cannot be the customer's default")

// errDefaultNeedsPayment: the card carries no agreement a default can cite.
var errDefaultNeedsPayment = apperr.New(http.StatusBadRequest, billing.CodeDefaultPaymentMethodInvalid, "Pay once with this card before making it your default.")

// DefaultCandidate is the one rule for a card becoming a customer's default,
// and the PSP and lineage it then collects through: the card
// can be charged now, its rail charges saved cards, one PSP routes it, and
// cite finds on that PSP an agreement of kinds the customer's unscheduled
// collection cites. A card that fails is ErrDefaultPaymentMethodInvalid.
func DefaultCandidate(ctx context.Context, custody *merchants.Service, merchantID uuid.UUID, card *models.PaymentMethod, cite func(psp uuid.UUID, kinds []string) (*charge.Mandate, error)) (uuid.UUID, *charge.Mandate, error) {
	if !card.Chargeable() {
		return uuid.Nil, nil, fmt.Errorf("%w: the card cannot be charged", ErrDefaultPaymentMethodInvalid)
	}
	if descriptor, ok := rails.Lookup(card.Rail); !ok || !descriptor.SupportsChargeSavedMethod {
		return uuid.Nil, nil, fmt.Errorf("%w: rail %q charges no saved card", ErrDefaultPaymentMethodInvalid, card.Rail)
	}
	psp, err := charge.RouteCard(ctx, custody, merchantID, card)
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("%w: %w", ErrDefaultPaymentMethodInvalid, err)
	}
	lineage, err := cite(psp, mandates.CitableKinds(string(card.Rail), charge.AgreementUnscheduled))
	if err != nil {
		return uuid.Nil, nil, err
	}
	if lineage == nil {
		return uuid.Nil, nil, errDefaultNeedsPayment
	}
	return psp, lineage, nil
}

// ErrCardNotForSubscription: the card cannot pay a subscription through its
// provider account (another rail, or another account's vault).
var ErrCardNotForSubscription = apperr.New(http.StatusConflict, billing.CodePaymentMethodPSPMismatch, "the card belongs to another provider account than the subscription; add the card on the subscription's provider")

// ErrSubscriptionNotMoved: the default changes, but a subscription keeps its card.
var ErrSubscriptionNotMoved = apperr.New(http.StatusBadGateway, billing.CodePaymentMethodUpdateFailed, "Your default card was changed, but your subscription stays on its current card: the payment provider refused to move it.")

// ErrSubscriptionMoveFailed: the default changes, but a subscription cannot move.
var ErrSubscriptionMoveFailed = apperr.New(http.StatusBadGateway, billing.CodePaymentMethodUpdateFailed, "Your default card was changed, but your subscription could not be moved to it.")

// PaymentSourceSwapper repoints an NMI schedule's payment source through the
// durable swap intent: EnqueueSwap in the caller's transaction, ExecuteSwap
// once it commits.
type PaymentSourceSwapper interface {
	EnqueueSwap(ctx context.Context, tx pgx.Tx, sub *models.Subscription, target gen.BillingPaymentMethod, swap PaymentSourceSwap) (uuid.UUID, error)
	ExecuteSwap(ctx context.Context, intentID uuid.UUID) (refused, failed bool, err error)
}

// PaymentSourceSwap is one schedule's move onto a card.
type PaymentSourceSwap struct {
	// Follow: the subscription follows its customer's default once moved;
	// otherwise the card becomes its own.
	Follow bool
	// Old is the card the schedule bills now.
	Old *uuid.UUID
	// Verified is a recurring verification on the card, the storing
	// transaction the moved agreement cites when the card has no recurring
	// lineage of its own.
	Verified string
}

// DefaultPaymentMethodChange makes a saved card a customer's default.
type DefaultPaymentMethodChange struct {
	Customer        uuid.UUID
	PaymentMethodID uuid.UUID
	// Verify runs the one recurring verification the move needs when the
	// card has no recurring agreement on the subscriptions' account.
	Verify RecurringVerifier
	// Swaps follows NMI schedules onto the card.
	Swaps PaymentSourceSwapper
}

// SetDefaultPaymentMethod makes a saved card the customer's default: it
// collects their usage invoices in every fiat currency (its unscheduled
// mandate) and pays every card subscription without a card of its own. One
// transaction moves those subscriptions' recurring mandates onto it, each
// OpenRails-run one first to the merchant's preferred PSP for the card
// (preferPSP), citing a storing verification run there first if the card has
// no recurring lineage on that account (one the preferred PSP refuses leaves
// them where they are); NMI schedules follow through durable swap intents,
// run after it commits. A
// subscription the card cannot pay, such as one on another PSP account,
// refuses the change. Setting a default restores a revoked collection.
func (s *SubscriptionLifecycleService) SetDefaultPaymentMethod(ctx context.Context, c DefaultPaymentMethodChange) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	if c.Customer == uuid.Nil || c.PaymentMethodID == uuid.Nil {
		return errors.New("default payment method: customer and card are required")
	}
	// The routing of the subscriptions it moves, read before its transaction.
	var preferred map[renewalRoute][]uuid.UUID
	if rows, err := s.DB.Gen(ctx).ListDefaultFollowerRoutes(ctx, gen.ListDefaultFollowerRoutesParams{MerchantID: mid.UUID(), CustomerID: c.Customer}); err != nil {
		s.Log.WarnContext(ctx, "routing preference unread: subscriptions stay on their PSP", logx.Err(err))
	} else {
		routes := make([]renewalRoute, 0, len(rows))
		for _, r := range rows {
			routes = append(routes, renewalRoute{r.PriceID, models.Rail(r.Rail)})
		}
		preferred = s.preference(ctx, routes...)
	}
	verified := map[uuid.UUID]*charge.Mandate{}
	for {
		var needs *verification
		var swaps []uuid.UUID
		err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			needs, swaps, err = s.setDefault(ctx, tx, mid.UUID(), c, verified, preferred)
			return err
		})
		if err != nil {
			return err
		}
		if needs == nil {
			refused, failed := false, false
			for _, id := range swaps {
				// Durable: the executor finishes what does not settle inline.
				if refusal, failure, err := c.Swaps.ExecuteSwap(ctx, id); err != nil {
					s.Log.WarnContext(ctx, "default payment method: schedule swap left to the executor", logx.Err(err), "intent_id", id)
				} else {
					refused = refused || refusal
					failed = failed || failure
				}
			}
			if refused {
				return ErrSubscriptionNotMoved
			}
			if failed {
				return ErrSubscriptionMoveFailed
			}
			return nil
		}
		mandate, err := s.verifyRecurring(ctx, c.Verify, *needs)
		if err != nil && needs.move {
			s.Log.WarnContext(ctx, "preferred PSP refused the verification: subscriptions stay on their PSP", logx.Err(err), "psp_id", needs.psp)
			preferred = nil
			continue
		}
		if err != nil {
			return err
		}
		verified[needs.psp] = mandate
	}
}

// followMove is one subscription a default change moves.
type followMove struct {
	sub     *models.Subscription
	lineage *charge.Mandate
	swap    bool
}

func (s *SubscriptionLifecycleService) setDefault(ctx context.Context, tx pgx.Tx, merchantID uuid.UUID, c DefaultPaymentMethodChange, verified map[uuid.UUID]*charge.Mandate, preferred map[renewalRoute][]uuid.UUID) (*verification, []uuid.UUID, error) {
	d := s.DB.NewWithPgxTx(tx)
	q := d.Gen(ctx)
	notFound := apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "payment method not found")
	// The customer's spend lock, which its default and collection change under.
	customer, err := q.LockCustomerCollection(ctx, gen.LockCustomerCollectionParams{MerchantID: merchantID, CustomerID: c.Customer})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, notFound
	}
	if err != nil {
		return nil, nil, err
	}
	previous := customer.DefaultPaymentMethodID
	method, err := q.GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: merchantID, ID: c.PaymentMethodID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && method.CustomerID != c.Customer) {
		return nil, nil, notFound
	}
	if err != nil {
		return nil, nil, err
	}
	card, err := models.PaymentMethodFromGen(method)
	if err != nil {
		return nil, nil, err
	}
	// The default carries the customer's consent to collection: its
	// unscheduled mandate cites the card's own lineage.
	psp, unscheduled, err := DefaultCandidate(ctx, charge.CustodyOf(d), merchantID, card, func(psp uuid.UUID, kinds []string) (*charge.Mandate, error) {
		return mandates.CitableOf(ctx, q, merchantID, c.Customer, method.ID, psp, kinds)
	})
	if err != nil {
		return nil, nil, err
	}
	rows, err := q.ListSubscriptionsFollowingDefault(ctx, gen.ListSubscriptionsFollowingDefaultParams{MerchantID: merchantID, CustomerID: c.Customer})
	if err != nil {
		return nil, nil, err
	}
	// Every move is checked before anything is written.
	moves := make([]followMove, 0, len(rows))
	for _, row := range rows {
		sub, err := models.SubscriptionFromGen(row)
		if err != nil {
			return nil, nil, err
		}
		move, from := followMove{sub: sub}, sub.PspID
		switch sub.CollectionPolicy {
		case models.CollectionPolicyEngine:
			if err := RefuseOwnedRebillTerms(ctx, d, sub); err != nil {
				return nil, nil, err
			}
			if err := s.preferPSP(ctx, q, sub, method.ID, preferred[routeOf(sub)]); err != nil {
				return nil, nil, err
			}
			if _, err := s.engineCard(ctx, d, sub, method.ID); err != nil {
				return nil, nil, err
			}
		case models.CollectionPolicyNMISchedule:
			if !sub.Status.Live() || (previous != nil && *previous == method.ID) {
				continue
			}
			if err := ValidatePaymentMethodProviderAccount(ctx, q, card, sub); errors.Is(err, ErrPaymentMethodProviderAccountMismatch) {
				return nil, nil, fmt.Errorf("%w: subscription %s: %w", ErrCardNotForSubscription, billing.SubscriptionID(sub.ID), err)
			} else if err != nil {
				return nil, nil, err
			}
			if err := ValidatePaymentMethodSourceCustody(card); err != nil {
				return nil, nil, err
			}
			if c.Swaps == nil {
				return nil, nil, errors.New("default payment method: NMI schedule swaps are not wired")
			}
			move.swap = true
		default:
			continue
		}
		lineage, needs, err := recurringLineage(ctx, q, sub, method, verified[sub.PspID])
		if err != nil {
			return nil, nil, err
		}
		if needs != nil {
			needs.move = sub.PspID != from
			return needs, nil, nil
		}
		move.lineage = lineage
		moves = append(moves, move)
	}

	now := s.now()
	if err := q.SetCustomerDefaultPaymentMethod(ctx, gen.SetCustomerDefaultPaymentMethodParams{MerchantID: merchantID, CustomerID: c.Customer, PaymentMethodID: &method.ID}); err != nil {
		return nil, nil, err
	}
	if err := subscriptionlog.DefaultCardChanged(ctx, q, merchantID, c.Customer, previous, &method.ID, subscriptionlog.By(ctx, "")); err != nil {
		return nil, nil, err
	}
	if _, err := mandates.Replace(ctx, q, mandates.Agreement{MerchantID: merchantID, CustomerID: c.Customer, PaymentMethodID: method.ID, PSPID: psp, Rail: method.Rail,
		Kind: charge.AgreementUnscheduled, Lineage: unscheduled, AcceptedAt: now}, now); err != nil {
		return nil, nil, err
	}
	// A new collection agreement: the merchant's billing modes apply again,
	// so every balance's thresholds can change.
	if restored, err := q.RestoreCustomerCollection(ctx, gen.RestoreCustomerCollectionParams{MerchantID: merchantID, CustomerID: c.Customer}); err != nil {
		return nil, nil, err
	} else if restored > 0 {
		currencies, err := q.ListMoneyAccountCurrencies(ctx, gen.ListMoneyAccountCurrenciesParams{MerchantID: merchantID, CustomerID: c.Customer})
		if err != nil {
			return nil, nil, err
		}
		for _, currency := range currencies {
			if err := db.MarkBalanceChanged(ctx, q, merchantID, c.Customer, currency); err != nil {
				return nil, nil, err
			}
		}
	}
	var swaps []uuid.UUID
	for _, m := range moves {
		if !m.swap {
			if err := s.moveRecurring(ctx, d, m.sub, method.ID, m.lineage, now, true); err != nil {
				return nil, nil, err
			}
			continue
		}
		swap := PaymentSourceSwap{Follow: true, Old: previous}
		if v := verified[m.sub.PspID]; v != nil && m.lineage == v {
			swap.Verified = v.InitialTransactionID
		}
		id, err := c.Swaps.EnqueueSwap(ctx, tx, m.sub, method, swap)
		if err != nil {
			return nil, nil, err
		}
		swaps = append(swaps, id)
	}
	// Choosing a card is what a stopped collection waited for.
	if _, err := q.ResumeStoppedUsageCollection(ctx, gen.ResumeStoppedUsageCollectionParams{MerchantID: merchantID, CustomerID: c.Customer, Now: now}); err != nil {
		return nil, nil, err
	}
	return nil, swaps, nil
}

// NMIScheduleMove is the move of an NMI schedule onto a card.
type NMIScheduleMove struct {
	Target uuid.UUID
	Swap   PaymentSourceSwap
}

// PlanNMIScheduleMove resolves the card an NMI schedule moves to: methodID,
// or, with methodID nil, the customer's default it then follows. A move onto
// the card the schedule already bills only changes whether that card is the
// subscription's own; it is applied here and the plan is nil.
func (s *SubscriptionLifecycleService) PlanNMIScheduleMove(ctx context.Context, subscriptionID uuid.UUID, methodID *uuid.UUID) (*NMIScheduleMove, error) {
	var plan *NMIScheduleMove
	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.DB.NewWithPgxTx(tx)
		repo := NewSubscriptionRepo(d)
		sub, err := repo.GetByIDForUpdate(ctx, subscriptionID)
		if err != nil {
			return err
		}
		billed, err := PaymentMethodOf(ctx, d.Gen(ctx), sub)
		if err != nil {
			return err
		}
		wanted := *sub
		wanted.PaymentMethodID = methodID
		target, err := PaymentMethodOf(ctx, d.Gen(ctx), &wanted)
		if err != nil {
			return err
		}
		if target == nil {
			return ErrDefaultPaymentMethodRequired
		}
		if billed == nil || *billed != *target {
			plan = &NMIScheduleMove{Target: *target, Swap: PaymentSourceSwap{Follow: methodID == nil, Old: billed}}
			return nil
		}
		if equalID(sub.PaymentMethodID, methodID) {
			return nil
		}
		sub.PaymentMethodID = methodID
		return repo.UpdateAt(ctx, sub, s.now())
	})
	return plan, err
}

// VerifyNMIScheduleMove runs the recurring verification a schedule's move
// needs when the target card has no recurring lineage on its account; the
// moved agreement cites it.
func (s *SubscriptionLifecycleService) VerifyNMIScheduleMove(ctx context.Context, sub *models.Subscription, move *NMIScheduleMove, verify RecurringVerifier) error {
	var needs *verification
	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.DB.NewWithPgxTx(tx).Gen(ctx)
		method, err := q.GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: sub.MerchantID, ID: move.Target})
		if err != nil {
			return err
		}
		if !paymentmethods.Chargeable(method) {
			return ErrCardUnusable
		}
		_, needs, err = recurringLineage(ctx, q, sub, method, nil)
		return err
	})
	if err != nil || needs == nil {
		return err
	}
	verified, err := s.verifyRecurring(ctx, verify, *needs)
	if err != nil {
		return err
	}
	move.Swap.Verified = verified.InitialTransactionID
	return nil
}

func equalID(a, b *uuid.UUID) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}
