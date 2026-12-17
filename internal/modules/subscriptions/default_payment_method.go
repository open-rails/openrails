package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/open-rails/openrails/internal/logx"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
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

// ownCardAtPurchase is the card a new subscription keeps as its own: the one
// its terms choose (OwnCard), else none when the card it was bought with is
// its customer's default, which it then follows. A purchase makes its card
// the default first (AdoptPurchaseCard): a card of its own is the customer's
// choice, or keeps the subscription on the card its agreement is on.
func ownCardAtPurchase(ctx context.Context, d *db.DB, sub *models.Subscription, terms *InitialMembershipTerms) (*uuid.UUID, error) {
	method := terms.PaymentMethodID
	if method == uuid.Nil {
		return nil, nil
	}
	if terms.OwnCard {
		return &method, nil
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
func DefaultCandidate(ctx context.Context, custody payments.CardCustody, merchantID uuid.UUID, card *models.PaymentMethod, cite func(psp uuid.UUID, kinds []string) (*charge.Mandate, error)) (uuid.UUID, *charge.Mandate, error) {
	if !card.Chargeable() {
		return uuid.Nil, nil, fmt.Errorf("%w: the card cannot be charged", ErrDefaultPaymentMethodInvalid)
	}
	if descriptor, ok := rails.Lookup(card.Rail); !ok || !descriptor.SupportsChargeSavedMethod {
		return uuid.Nil, nil, fmt.Errorf("%w: rail %q charges no saved card", ErrDefaultPaymentMethodInvalid, card.Rail)
	}
	psp, err := payments.RouteCard(ctx, custody, merchantID, card)
	if err != nil {
		if errors.Is(err, payments.ErrNoRoute) && card.PspID == nil {
			cands, cerr := payments.RoutePSPCandidates(ctx, custody, gen.BillingPaymentMethod{
				MerchantID:  merchantID,
				Rail:        string(card.Rail),
				PspID:       card.PspID,
				Custodian:   card.Custodian,
				CardVaultID: card.CustodianID,
			})
			if cerr == nil && len(cands) > 0 {
				kinds := payments.CitableMandateKinds(string(card.Rail), charge.AgreementUnscheduled)
				for _, cand := range cands {
					lineage, lerr := cite(cand, kinds)
					if lerr != nil {
						return uuid.Nil, nil, lerr
					}
					if lineage != nil {
						return cand, lineage, nil
					}
				}
				return uuid.Nil, nil, errDefaultNeedsPayment
			}
		}
		return uuid.Nil, nil, fmt.Errorf("%w: %w", ErrDefaultPaymentMethodInvalid, err)
	}
	lineage, err := cite(psp, payments.CitableMandateKinds(string(card.Rail), charge.AgreementUnscheduled))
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
// durable swap intent: EnqueueSwap in the caller's transaction, then
// ExecuteSwap once it commits (Inline), or the operation executor runs it.
type PaymentSourceSwapper interface {
	EnqueueSwap(ctx context.Context, d *db.DB, sub *models.Subscription, target gen.BillingPaymentMethod, swap PaymentSourceSwap) (uuid.UUID, error)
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
	// Inline: its producer runs it (ExecuteSwap) once its transaction
	// commits; otherwise the operation executor does, at once.
	Inline bool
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
	// ByPayment: paying with the card makes the change, not the customer's
	// choice of a default; it restores no revoked collection.
	ByPayment bool
}

// errCollectionRevoked: the customer revoked their collection agreement; only
// their own choice of a default restores it.
var errCollectionRevoked = apperr.Conflictf("the customer revoked their collection agreement")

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
			d := s.DB.NewWithPgxTx(tx)
			var plan *defaultPlan
			if plan, needs, err = s.planDefault(ctx, d, mid.UUID(), c, verified, preferred); err != nil || needs != nil {
				return err
			}
			swaps, err = s.applyDefault(ctx, d, plan, c.Swaps, true)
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

// defaultPlan is a default change checked under the customer's lock, before
// anything is written.
type defaultPlan struct {
	merchantID, customer uuid.UUID
	previous             *uuid.UUID
	method               gen.BillingPaymentMethod
	psp                  uuid.UUID
	unscheduled          *charge.Mandate
	moves                []followMove
	verified             map[uuid.UUID]*charge.Mandate
}

// errSwapsUnavailable: an NMI schedule follows the default, and no swap can be
// queued here.
var errSwapsUnavailable = errors.New("default payment method: NMI schedule swaps are not wired")

// planDefault checks every move a default change makes; it writes nothing.
// It returns the verification the change needs first when the card has no
// recurring lineage on a moving subscription's account and verified has none
// run there.
func (s *SubscriptionLifecycleService) planDefault(ctx context.Context, d *db.DB, merchantID uuid.UUID, c DefaultPaymentMethodChange, verified map[uuid.UUID]*charge.Mandate, preferred map[renewalRoute][]uuid.UUID) (*defaultPlan, *verification, error) {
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
	if c.ByPayment && customer.CollectionRevokedAt != nil {
		return nil, nil, errCollectionRevoked
	}
	plan := &defaultPlan{merchantID: merchantID, customer: c.Customer, previous: customer.DefaultPaymentMethodID, verified: verified}
	method, err := q.GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: merchantID, ID: c.PaymentMethodID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && method.CustomerID != c.Customer) {
		return nil, nil, notFound
	}
	if err != nil {
		return nil, nil, err
	}
	plan.method = method
	card, err := models.PaymentMethodFromGen(method)
	if err != nil {
		return nil, nil, err
	}
	// The default carries the customer's consent to collection: its
	// unscheduled mandate cites the card's own lineage.
	if plan.psp, plan.unscheduled, err = DefaultCandidate(ctx, payments.CustodyOf(d), merchantID, card, func(psp uuid.UUID, kinds []string) (*charge.Mandate, error) {
		return payments.CitableMandateOf(ctx, q, merchantID, c.Customer, method.ID, psp, kinds)
	}); err != nil {
		return nil, nil, err
	}
	rows, err := q.ListSubscriptionsFollowingDefault(ctx, gen.ListSubscriptionsFollowingDefaultParams{MerchantID: merchantID, CustomerID: c.Customer})
	if err != nil {
		return nil, nil, err
	}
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
			if !sub.Status.Live() || (plan.previous != nil && *plan.previous == method.ID) {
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
				return nil, nil, errSwapsUnavailable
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
			return nil, needs, nil
		}
		move.lineage = lineage
		plan.moves = append(plan.moves, move)
	}
	return plan, nil, nil
}

// applyDefault writes a checked default change; it returns the schedule
// swaps it queued: inline, the caller runs them once it commits; otherwise
// the operation executor does.
func (s *SubscriptionLifecycleService) applyDefault(ctx context.Context, d *db.DB, plan *defaultPlan, swapper PaymentSourceSwapper, inline bool) ([]uuid.UUID, error) {
	q := d.Gen(ctx)
	merchantID, customer, method := plan.merchantID, plan.customer, plan.method
	now := s.now()
	if err := q.SetCustomerDefaultPaymentMethod(ctx, gen.SetCustomerDefaultPaymentMethodParams{MerchantID: merchantID, CustomerID: customer, PaymentMethodID: &method.ID}); err != nil {
		return nil, err
	}
	if plan.previous == nil || *plan.previous != method.ID {
		if err := hostevents.RecordCustomerUpdated(ctx, q, merchantID, customer, []string{"default_payment_method"}, now,
			"customer.updated:"+customer.String()+":default_pm:"+method.ID.String()+":"+now.UTC().Format(time.RFC3339Nano)); err != nil {
			return nil, err
		}
	}
	if err := subscriptionlog.DefaultCardChanged(ctx, q, merchantID, customer, plan.previous, &method.ID, subscriptionlog.By(ctx, "")); err != nil {
		return nil, err
	}
	if _, err := payments.ReplaceMandate(ctx, q, payments.MandateAgreement{MerchantID: merchantID, CustomerID: customer, PaymentMethodID: method.ID, PSPID: plan.psp, Rail: method.Rail,
		Kind: charge.AgreementUnscheduled, Lineage: plan.unscheduled, AcceptedAt: now}, now); err != nil {
		return nil, err
	}
	// A new collection agreement: the merchant's billing modes apply again,
	// so every balance's thresholds can change.
	if restored, err := q.RestoreCustomerCollection(ctx, gen.RestoreCustomerCollectionParams{MerchantID: merchantID, CustomerID: customer}); err != nil {
		return nil, err
	} else if restored > 0 {
		currencies, err := q.ListCustomerMoneyCurrencies(ctx, gen.ListCustomerMoneyCurrenciesParams{MerchantID: merchantID, CustomerID: customer})
		if err != nil {
			return nil, err
		}
		for _, currency := range currencies {
			if err := db.MarkBalanceChanged(ctx, q, merchantID, customer, currency); err != nil {
				return nil, err
			}
		}
	}
	var swaps []uuid.UUID
	for _, m := range plan.moves {
		if !m.swap {
			if err := s.moveRecurring(ctx, d, m.sub, method.ID, m.lineage, now, true); err != nil {
				return nil, err
			}
			continue
		}
		swap := PaymentSourceSwap{Follow: true, Old: plan.previous, Inline: inline}
		if v := plan.verified[m.sub.PspID]; v != nil && m.lineage == v {
			swap.Verified = v.InitialTransactionID
		}
		id, err := swapper.EnqueueSwap(ctx, d, m.sub, method, swap)
		if err != nil {
			return nil, err
		}
		swaps = append(swaps, id)
	}
	// Choosing a card is what a stopped collection waited for.
	if _, err := q.ResumeStoppedUsageCollection(ctx, gen.ResumeStoppedUsageCollectionParams{MerchantID: merchantID, CustomerID: customer, Now: now}); err != nil {
		return nil, err
	}
	return swaps, nil
}

// PurchaseCard is a card a customer just paid a purchase with, settled in
// the purchase's transaction.
type PurchaseCard struct {
	Customer, Card uuid.UUID
	// PSP charged it. Recurring is the recurring agreement that charge
	// established on the card there: the lineage subscriptions following the
	// default on that account move onto; nil for a purchase of no
	// subscription.
	PSP       uuid.UUID
	Recurring *charge.Mandate
	// KeepDefault: the customer keeps the default card they have.
	KeepDefault bool
	// Swaps queues the swap of each NMI schedule following the default onto
	// the card; the operation executor runs it once the purchase commits.
	Swaps PaymentSourceSwapper
}

// AdoptPurchaseCard makes the card a customer just paid with their default
// when they have none or, unless they keep theirs, in place of it: the most
// recent card wins, and every subscription following the default moves to
// it, an NMI schedule by a swap queued here and run by the operation
// executor. own reports that the purchase's subscriptions keep the card as
// their own instead: the customer kept their default, or the default cannot
// move to the card here (it holds no collection agreement, or a subscription
// following the default needs a verification or another rail's card, a
// schedule cannot be swapped, or the customer revoked their collection
// agreement). It makes no provider call and refuses nothing.
func (s *SubscriptionLifecycleService) AdoptPurchaseCard(ctx context.Context, d *db.DB, p PurchaseCard) (own bool, err error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	customer, err := d.Gen(ctx).LockCustomerCollection(ctx, gen.LockCustomerCollectionParams{MerchantID: mid.UUID(), CustomerID: p.Customer})
	if err != nil {
		return false, err
	}
	if current := customer.DefaultPaymentMethodID; current != nil && (*current == p.Card || p.KeepDefault) {
		return *current != p.Card, nil
	}
	verified := map[uuid.UUID]*charge.Mandate{}
	if p.Recurring != nil {
		verified[p.PSP] = p.Recurring
	}
	plan, needs, err := s.planDefault(ctx, d, mid.UUID(), DefaultPaymentMethodChange{Customer: p.Customer, PaymentMethodID: p.Card, ByPayment: true, Swaps: p.Swaps}, verified, nil)
	if err == nil && needs != nil {
		err = ErrRecurringAgreementRequired
	}
	if err == nil {
		// In a savepoint: a swap that cannot be queued (another of its
		// schedule is unresolved) leaves the default as it was.
		err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := s.applyDefault(ctx, d.NewWithPgxTx(tx), plan, p.Swaps, false)
			return err
		})
	}
	if err != nil {
		s.Log.InfoContext(ctx, "the card paid with stays its purchase's own: the default cannot move to it", logx.Err(err), "payment_method_id", p.Card)
		return true, nil
	}
	return false, nil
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
		now := s.now()
		q := d.Gen(ctx)
		by := subscriptionlog.By(ctx, "")
		factAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, now, subscriptionlog.FactPaymentMethodUpdated)
		if err != nil {
			return err
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:      sub.MerchantID,
			SubscriptionID:  sub.ID,
			FactType:        subscriptionlog.FactPaymentMethodUpdated,
			EffectiveAt:     factAt,
			ObservedAt:      now.UTC(),
			DedupeKey:       "nmi_schedule_move_pm:" + sub.ID.String() + ":" + uuidutil.NewV7().String(),
			Source:          subscriptionlog.NormalizeFactSource(by.Origin, "api"),
			Actor:           by.Actor,
			Executor:        by.Executor,
			OperationID:     by.OperationID,
			PaymentMethodID: methodID,
			Payload: map[string]any{
				"payment_method_id": methodID,
				"replaced":          false,
				"clear":             methodID == nil,
			},
		}); err != nil {
			return err
		}
		_, err = ReprojectEngine(ctx, d, sub, maxTime(now, factAt), by, subscriptionlog.WithSkipVerification())
		return err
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
		if !payments.Chargeable(method) {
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
