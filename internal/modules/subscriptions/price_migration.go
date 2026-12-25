package subscriptions

// A price migration is one rule (billing.price_migrations): the subscribers
// of one price, or of every version of a price key but the target that
// existed when it was made, move to another price. A subscription on a
// source, created by the rule's creation, moves at its first renewal on or
// after greatest(effective_at, notice_ends_at) and its recorded notice;
// nothing is prorated, charged
// early or re-anchored. Moves are computed from the rule, never stored, and a
// change of the subscription's own, while pending, comes first. Per rail:
//   - engine-owned (OpenRails charges): the renewal bills the target
//     (PrepareRenewalTerms).
//   - Stripe, provider-owned: in its last period before the move a push plants
//     a subscription schedule switching at period end; converge adopts it.
//   - an NMI gateway schedule: in its last period before the move a push sets
//     the schedule's amount, and the subscription moves at once.
//   - CCBill, Solana: blocked; only the customer's redirect or signature moves
//     them.
// Pushes are provider intents (price_migration_push.go). An applied move is
// the subscription's price change in subscription_changes, naming the rule.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

var (
	// ErrRebillTermsCommitted prevents a price change from revoking an accepted
	// renewal whose provider preparation or money submission may have occurred.
	ErrRebillTermsCommitted = apperr.New(http.StatusConflict, billing.CodeRebillTermsCommitted, "accepted recurring payment owns the pending price terms")
	// ErrMembershipSlotTaken: the customer already holds a subscription of the
	// product or its tier group (or one whose provider stop is pending).
	ErrMembershipSlotTaken = errors.New("membership slot taken")
	// ErrRenewalInProgress refuses a cancel while an accepted renewal payment is
	// unresolved; the cancel succeeds once the payment resolves.
	ErrRenewalInProgress = apperr.New(http.StatusConflict, billing.CodePaymentInProgress, "a renewal payment for this subscription is unresolved; cancel again once it resolves")

	ErrPriceCurrencyMismatch  = apperr.New(http.StatusUnprocessableEntity, billing.CodePriceChangeCurrencyMismatch, "the target price must be in the subscription's currency")
	ErrPriceTargetArchived    = apperr.New(http.StatusUnprocessableEntity, billing.CodePriceChangeTargetArchived, "the target price or product is archived")
	ErrPriceMigrationNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "price migration not found").WithParam("price_migration")
	// ErrPriceMigrationInProgress refuses a migration of prices a live one
	// already moves.
	ErrPriceMigrationInProgress = apperr.New(http.StatusConflict, billing.CodePriceMigrationInProgress, "a live price migration already moves these prices' subscribers; cancel it first")

	errMigrationPriceNotFound   = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "price not found").WithParam("price")
	errMigrationProductNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "product not found").WithParam("product")
	errMigrationKeyNotFound     = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "no price holds this key").WithParam("price_key")
)

// DefaultPriceIncreaseNoticeDays is the notice window for a price increase
// when the merchant configures none.
const DefaultPriceIncreaseNoticeDays = 30

// MaxPriceIncreaseNoticeDays bounds a price-increase notice window: ten years,
// matching merchant settings and far inside what time.Duration holds.
const MaxPriceIncreaseNoticeDays = 3650

// Blocked reasons, stable: a blocked move's recorded decision
// (subscription_changes_price_migration_blocked_check lists them).
const (
	migrationBlockedRailUserAction   = "rail_requires_user_action"
	migrationBlockedMissingRailPrice = "target_price_missing_rail_config"
	migrationBlockedRailPushFailed   = "rail_push_failed"
	migrationBlockedCurrency         = "price_change_currency_mismatch"
	migrationBlockedTargetArchived   = "price_change_target_archived"
	// An NMI amount update cannot change the billing interval.
	migrationBlockedNMIIntervalMismatch = "nmi_interval_mismatch"
	// NMI bills whole minor units.
	migrationBlockedNMISubCentAmount = "nmi_amount_not_cent_representable"
	// NMI moves a named plan's schedule only by a plan swap.
	migrationBlockedNMINamedPlan = "nmi_named_plan"
	// An update writes plan_payments; one NMI does not state is not guessed.
	migrationBlockedNMIPaymentsUnknown  = "nmi_plan_payments_unknown"
	migrationBlockedNMIScheduleMissing  = "nmi_schedule_missing"
	migrationBlockedItemCadenceMismatch = "subscription_item_cadence_mismatch"
)

// MigrationPushes records a move's provider push or cancel release as a
// durable operation in the caller's transaction.
type MigrationPushes interface {
	QueuePush(ctx context.Context, d *db.DB, migration uuid.UUID, sub *models.Subscription, target uuid.UUID, at time.Time) error
	QueueRelease(ctx context.Context, d *db.DB, migration uuid.UUID, sub *models.Subscription, target uuid.UUID, at time.Time) error
}

// PriceMigrationService creates, previews, reads and cancels price
// migrations, tells their subscribers and pushes their moves.
type PriceMigrationService struct {
	db            *db.DB
	prices        *catalog.PriceService
	subscriptions *SubscriptionRepo
	config        *merchantconfig.Store
	rails         *rails.Registry
	pushes        MigrationPushes
	clock         clockwork.Clock
	Log           *slog.Logger
}

func NewPriceMigrationService(d *db.DB, prices *catalog.PriceService, subscriptions *SubscriptionRepo, config *merchantconfig.Store, railReg *rails.Registry, clock clockwork.Clock) *PriceMigrationService {
	return &PriceMigrationService{db: d, prices: prices, subscriptions: subscriptions, config: config, rails: railReg, clock: timeutil.FirstClock(clock), Log: d.Log}
}

func (s *PriceMigrationService) now() time.Time { return s.clock.Now() }

// WithPushes binds where a move's provider push is recorded.
func (s *PriceMigrationService) WithPushes(p MigrationPushes) *PriceMigrationService {
	s.pushes = p
	return s
}

// SetRails binds the runtime rail capability registry.
func (s *PriceMigrationService) SetRails(reg *rails.Registry) {
	s.rails = reg
}

// migrationPlan is a resolved request.
type migrationPlan struct {
	fromPrice      *models.Price
	product        *models.Product
	productID      uuid.UUID
	key            string
	sources        map[uuid.UUID]*models.Price
	target         *models.Price // nil only in a preview by key
	effectiveAt    time.Time
	effectiveGiven bool
	acknowledge    bool
	archive        bool
}

func (s *PriceMigrationService) resolve(ctx context.Context, p billing.CreatePriceMigrationParams, preview bool) (*migrationPlan, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	byKey := strings.TrimSpace(p.ProductKey) != "" || strings.TrimSpace(p.PriceKey) != ""
	if byKey == !p.FromPriceID.IsZero() || (byKey && (strings.TrimSpace(p.ProductKey) == "" || strings.TrimSpace(p.PriceKey) == "")) {
		return nil, apperr.Invalidf("name from_price_id, or product_key and price_key")
	}
	plan := &migrationPlan{sources: map[uuid.UUID]*models.Price{}, effectiveAt: p.EffectiveAt.UTC(), effectiveGiven: !p.EffectiveAt.IsZero(),
		acknowledge: p.AcknowledgeShortNotice, archive: p.ArchiveSource == nil || *p.ArchiveSource}
	if !plan.effectiveGiven {
		plan.effectiveAt = s.now()
	}
	if p.ToPriceID.IsZero() {
		if !preview || !byKey {
			return nil, apperr.Invalidf("to_price_id is required")
		}
	} else {
		if plan.target, err = s.price(ctx, p.ToPriceID); err != nil {
			return nil, err
		}
		if plan.target.Archived {
			return nil, ErrPriceTargetArchived
		}
		if !plan.target.IsRecurring() {
			return nil, apperr.Invalidf("to_price_id must be a recurring price")
		}
	}
	if !byKey {
		if plan.fromPrice, err = s.price(ctx, p.FromPriceID); err != nil {
			return nil, err
		}
		if plan.target != nil && plan.fromPrice.ID == plan.target.ID {
			return nil, apperr.Invalidf("from_price_id and to_price_id name the same price")
		}
		if plan.target != nil && !sameCurrency(plan.fromPrice, plan.target) {
			return nil, ErrPriceCurrencyMismatch
		}
		plan.sources[plan.fromPrice.ID] = plan.fromPrice
		plan.productID = plan.fromPrice.ProductID
		if err := s.resolveProducts(ctx, plan); err != nil {
			return nil, err
		}
		return plan, nil
	}
	plan.key = strings.TrimSpace(p.PriceKey)
	plan.product, err = catalog.NewProductService(s.db).GetByKey(ctx, strings.TrimSpace(p.ProductKey))
	if db.IsNotFound(err) {
		return nil, errMigrationProductNotFound
	}
	if err != nil {
		return nil, err
	}
	plan.productID = plan.product.ID
	if err := s.resolveProducts(ctx, plan); err != nil {
		return nil, err
	}
	chain, err := s.prices.ListChainByKey(ctx, mid.UUID(), plan.product.ID, plan.key)
	if err != nil {
		return nil, err
	}
	if len(chain) == 0 {
		return nil, errMigrationKeyNotFound
	}
	for _, price := range chain {
		if plan.target == nil || price.ID != plan.target.ID {
			// Read again with its PSP links: a Stripe move needs its price.
			if plan.sources[price.ID], err = s.prices.GetByID(ctx, price.ID); err != nil {
				return nil, err
			}
		}
	}
	return plan, nil
}

// resolveProducts loads plan's source and target products, enforces that
// cross-product migrations never involve a credit product, and attaches
// target.Product so moveOf can guard non-engine moves onto credit products.
func (s *PriceMigrationService) resolveProducts(ctx context.Context, plan *migrationPlan) error {
	if plan.target == nil {
		return nil
	}
	products := catalog.NewProductService(s.db)
	source := plan.product
	if source == nil {
		var err error
		source, err = products.GetByID(ctx, plan.productID)
		if db.IsNotFound(err) {
			return errMigrationProductNotFound
		}
		if err != nil {
			return err
		}
		plan.product = source
	}
	target := source
	if plan.target.ProductID != source.ID {
		var err error
		target, err = products.GetByID(ctx, plan.target.ProductID)
		if db.IsNotFound(err) {
			return errMigrationProductNotFound
		}
		if err != nil {
			return err
		}
	}
	if target.Archived {
		return ErrPriceTargetArchived
	}
	if err := validateMigrationProducts(source, target); err != nil {
		return err
	}
	plan.target.Product = target
	return nil
}

// validateMigrationProducts refuses cross-product migrations where either
// product carries a credit_grant so a renewal cannot silently flip between
// service credit and access (or across distinct credit products).
func validateMigrationProducts(source, target *models.Product) error {
	if source == nil || target == nil || source.ID == target.ID {
		return nil
	}
	if source.CreditGrant != nil || target.CreditGrant != nil {
		return apperr.Invalidf("credit subscriptions cannot migrate across products; migrate within the same product or cancel and subscribe to the new plan")
	}
	return nil
}

func (s *PriceMigrationService) price(ctx context.Context, id billing.PriceID) (*models.Price, error) {
	price, err := s.prices.GetByPublicID(ctx, id)
	if db.IsNotFound(err) || err == nil && price.Metered != nil {
		return nil, errMigrationPriceNotFound
	}
	return price, err
}

func sameCurrency(a, b *models.Price) bool {
	return strings.EqualFold(strings.TrimSpace(a.Currency), strings.TrimSpace(b.Currency))
}

func (p *migrationPlan) sourceIDs() []uuid.UUID {
	return sortedIDs(p.sources)
}

func sortedIDs(prices map[uuid.UUID]*models.Price) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(prices))
	for id := range prices {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	return ids
}

// Bounds of a calendar month, in hours.
const (
	monthMinHours = 28 * 24
	monthMaxHours = 31 * 24
)

// cadence is a recurring price's billing interval: hours, else months.
func cadence(p *models.Price) (n int64, months, ok bool) {
	switch {
	case p.BillingIntervalHours != nil && *p.BillingIntervalHours > 0:
		return int64(*p.BillingIntervalHours), false, true
	case p.BillingIntervalMonths != nil && *p.BillingIntervalMonths > 0:
		return int64(*p.BillingIntervalMonths), true, true
	}
	return 0, false, false
}

// priceRises reports whether a renewal at to bills more per unit of time than
// one at from: amount × seats over the cadence, compared exactly. Per-seat
// prices on both sides bill the same seats; one per-seat side bills its
// minimum, the least a subscriber of it pays. Hours against months take a
// month at its least favourable length; a price without a cadence counts as
// a rise.
func priceRises(from, to *models.Price) bool {
	fromN, fromMonths, ok := cadence(from)
	toN, toMonths, toOK := cadence(to)
	if !ok || !toOK {
		return true
	}
	fromHi, toLo := big.NewInt(fromN), big.NewInt(toN)
	if fromMonths != toMonths {
		if fromMonths {
			fromHi.Mul(fromHi, big.NewInt(monthMaxHours))
		}
		if toMonths {
			toLo.Mul(toLo, big.NewInt(monthMinHours))
		}
	}
	fromSeats, toSeats := int64(1), int64(1)
	switch {
	case from.Quantity != nil && to.Quantity != nil:
	case from.Quantity != nil:
		fromSeats = int64(max(from.Quantity.Min, 1))
	case to.Quantity != nil:
		toSeats = int64(max(to.Quantity.Min, 1))
	}
	fromCost := new(big.Int).Mul(big.NewInt(from.Amount), big.NewInt(fromSeats))
	toCost := new(big.Int).Mul(big.NewInt(to.Amount), big.NewInt(toSeats))
	// to/toLo > from/fromHi, cross-multiplied.
	return new(big.Int).Mul(toCost, fromHi).Cmp(new(big.Int).Mul(fromCost, toLo)) > 0
}

// noticeDays is the merchant's notice window for a price increase.
func (s *PriceMigrationService) noticeDays(ctx context.Context) (int, error) {
	days := DefaultPriceIncreaseNoticeDays
	if s.config != nil {
		cfg, _, err := s.config.Get(ctx)
		if err != nil {
			return 0, fmt.Errorf("price migration: notice window: %w", err)
		}
		if cfg.RepriceNoticeWindowDays != nil {
			days = *cfg.RepriceNoticeWindowDays
		}
	}
	if days < 0 || days > MaxPriceIncreaseNoticeDays {
		return 0, fmt.Errorf("price migration: notice window %d must be 0 to %d days", days, MaxPriceIncreaseNoticeDays)
	}
	return days, nil
}

// noticeEnds is when the merchant's notice window from at ends, for an
// unacknowledged migration that raises a source's price or cuts a
// subscriber's credit; nil otherwise. d reads the product as it stands: a
// creation's, under its lock.
func (p *migrationPlan) noticeEnds(ctx context.Context, d *db.DB, merchantID uuid.UUID, at time.Time, days int) (*time.Time, error) {
	if days < 0 || days > MaxPriceIncreaseNoticeDays {
		return nil, fmt.Errorf("price migration: notice window %d must be 0 to %d days", days, MaxPriceIncreaseNoticeDays)
	}
	if p.acknowledge || days == 0 || p.target == nil {
		return nil, nil
	}
	end := at.Add(time.Duration(days) * 24 * time.Hour).UTC()
	for _, id := range p.sourceIDs() {
		if priceRises(p.sources[id], p.target) {
			return &end, nil
		}
	}
	if cut, err := p.creditCut(ctx, d, merchantID); err != nil || !cut {
		return nil, err
	}
	return &end, nil
}

// creditCut reports whether a renewal at the target, under its product's
// credit as it stands, promises any subscriber the move takes less than the
// credit its renewals carry (models.CreditCut). A product with recurring
// prices never drops its credit, so one without has nothing to cut.
func (p *migrationPlan) creditCut(ctx context.Context, d *db.DB, merchantID uuid.UUID) (bool, error) {
	product, err := catalog.NewProductService(d).GetByID(ctx, p.target.ProductID)
	if err != nil || product.CreditGrant == nil {
		return false, err
	}
	next, err := priceCredit(ctx, d, merchantID, product.CreditGrant, p.target)
	if err != nil {
		return false, fmt.Errorf("price migration: target credit: %w", err)
	}
	accepted, err := d.Gen(ctx).ListPriceCohortCredits(ctx, gen.ListPriceCohortCreditsParams{MerchantID: merchantID, PriceIds: p.sourceIDs()})
	if err != nil {
		return false, err
	}
	for _, raw := range accepted {
		var credit *models.CreditGrantSnapshot
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &credit); err != nil {
				return false, fmt.Errorf("price migration: accepted credit is unreadable: %w", err)
			}
		}
		if models.CreditCut(credit, next) {
			return true, nil
		}
	}
	return false, nil
}

// errMigrationCreditCut: a live migration's notice was decided on the credit
// its target granted then.
var errMigrationCreditCut = apperr.New(http.StatusConflict, billing.CodeResourceConflict,
	"a live price migration still moves subscribers onto this product; cancel it before cutting the credit, and migrate again to give the cut its notice")

// RefuseMigrationCreditCut refuses changing product's credit from from to to
// when a live price migration still moves an engine subscriber onto one of
// its prices and its target would then promise less (models.CreditCut). It
// takes the product's row lock a migration's creation takes: d is the edit's
// transaction.
func RefuseMigrationCreditCut(ctx context.Context, d *db.DB, product uuid.UUID, from, to *models.CreditGrant) error {
	// A top-up is never recurring: the price checks refuse it.
	if from == nil || to != nil && to.FromPayment {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := d.Gen(ctx)
	if _, err := q.LockMigrationProduct(ctx, gen.LockMigrationProductParams{MerchantID: mid.UUID(), ID: product}); err != nil {
		return err
	}
	live, err := q.ListLiveProductMigrations(ctx, gen.ListLiveProductMigrationsParams{MerchantID: mid.UUID(), ProductID: product})
	if err != nil {
		return err
	}
	for _, m := range live {
		groups, err := q.CountMigrationCohort(ctx, gen.CountMigrationCohortParams{MerchantID: mid.UUID(), ID: m.ID})
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(groups, func(g gen.CountMigrationCohortRow) bool {
			return g.Subscriptions > 0 && g.CollectionPolicy == string(models.CollectionPolicyEngine) && g.Rail != string(models.RailCCBill) && g.Rail != string(models.RailSolana)
		}) {
			continue
		}
		target, err := catalog.NewPriceService(d).GetByID(ctx, m.ToPriceID)
		if err != nil {
			return err
		}
		before, err := priceCredit(ctx, d, mid.UUID(), from, target)
		if err != nil {
			return err
		}
		after, err := priceCredit(ctx, d, mid.UUID(), to, target)
		if err != nil {
			return apperr.Invalidf("credit_grant: %v", err).WithParam("credit_grant")
		}
		if models.CreditCut(before, after) {
			return errMigrationCreditCut
		}
	}
	return nil
}

// moveClass is what a migration does with one subscription.
type moveClass int

const (
	moveRenewal moveClass = iota // the engine renewal bills the target
	movePush                     // a provider push carries it
	moveBlocked
)

// moveOf is what a migration to target does with a subscription on source,
// billed on rail by policy (railRef: it names its provider's record), whose
// push stands at push (empty when none was queued), and whether it has live
// non-primary add-ons: its class, and why it is blocked. It reads nothing.
func moveOf(source, target *models.Price, pspID uuid.UUID, rail models.Rail, policy models.CollectionPolicy, railRef bool, push string, hasLiveAddons bool) (moveClass, string) {
	switch {
	case rail == models.RailCCBill || rail == models.RailSolana:
		// A redirect flow or the customer's on-chain signature.
		return moveBlocked, migrationBlockedRailUserAction
	case source == nil || !sameCurrency(source, target):
		return moveBlocked, migrationBlockedCurrency
	case target.Archived || target.Product.Archived:
		return moveBlocked, migrationBlockedTargetArchived
	case policy == models.CollectionPolicyEngine:
		if hasLiveAddons && !SamePriceCadence(source, target) {
			return moveBlocked, migrationBlockedItemCadenceMismatch
		}
		return moveRenewal, ""
	case target.Product.CreditGrant != nil:
		// Recurring credit lots are delivered only by engine-owned renewals
		// (never by provider-owned schedules or legacy NMI gateway schedules).
		return moveBlocked, migrationBlockedRailUserAction
	case !railRef:
		return moveBlocked, migrationBlockedRailUserAction
	case rail == models.RailStripe:
		if !stripeMapped(source.ForPSP(pspID)) || !stripeMapped(target.ForPSP(pspID)) {
			return moveBlocked, migrationBlockedMissingRailPrice
		}
	case policy == models.CollectionPolicyNMISchedule:
		// A gateway schedule keeps charging its own amount: it is pushed.
		if !nmiCyclesCompatible(source, target) {
			return moveBlocked, migrationBlockedNMIIntervalMismatch
		}
		if !railMinorRepresentable(target.Currency, target.Amount) {
			return moveBlocked, migrationBlockedNMISubCentAmount
		}
	default:
		return moveBlocked, migrationBlockedRailUserAction
	}
	switch push {
	case "failed_terminal", "superseded", "expired":
		return moveBlocked, migrationBlockedRailPushFailed
	}
	return movePush, ""
}

// stripeMapped reports whether a price names its Stripe price.
func stripeMapped(p *models.Price) bool {
	id, ok := p.GetStripeConfig()
	return ok && strings.TrimSpace(id) != ""
}

// nmiCyclesCompatible: an NMI amount update never touches the schedule.
func nmiCyclesCompatible(source, target *models.Price) bool {
	src, tgt := source.RecurringCycleDays(), target.RecurringCycleDays()
	return src != nil && tgt != nil && *src == *tgt
}

// railMinorRepresentable: the amount lands on a whole NMI minor unit.
func railMinorRepresentable(currency string, amountNative int64) bool {
	_, err := moneyutil.NativeToRailMinorExact(currency, amountNative)
	return err == nil
}

// moveInstant is when a rule's moves start: the first renewal on or after it
// bills the target.
func moveInstant(m gen.BillingPriceMigration) time.Time {
	at := m.EffectiveAt.UTC()
	if m.NoticeEndsAt != nil && m.NoticeEndsAt.After(at) {
		at = m.NoticeEndsAt.UTC()
	}
	return at
}

// Move is a price migration's move of one subscription, computed from its
// rule.
type Move struct {
	Migration      gen.BillingPriceMigration
	SubscriptionID uuid.UUID
	FromPriceID    uuid.UUID
	Target         *models.Price
	// EffectiveAt: the first renewal on or after it bills the target.
	EffectiveAt time.Time
	// NoticeRecordedAt is when the notice was recorded for this subscriber.
	NoticeRecordedAt *time.Time
	// Pushed: the provider holds the move (a planted Stripe schedule).
	Pushed bool
	// Blocked is why it cannot be made from OpenRails; empty when it can.
	Blocked string
}

func (m *Move) readyAt(boundary time.Time) bool {
	return m.NoticeRecordedAt != nil && !boundary.Before(*m.NoticeRecordedAt) && !boundary.Before(m.EffectiveAt)
}

// Change is the move as the subscription's scheduled change.
func (m *Move) Change() *models.ScheduledChange {
	id := m.Migration.ID
	return &models.ScheduledChange{FromPriceID: m.FromPriceID, PriceID: m.Target.ID, PublicPriceID: m.Target.PublicID, EffectiveAt: m.EffectiveAt,
		Source: billing.ScheduledChangeMigration, PriceMigrationID: &id, CreatedAt: m.Migration.CreatedAt}
}

// MigrationMoves are the live migrations' moves of subs, by subscription; a
// subscription no rule moves has none.
func MigrationMoves(ctx context.Context, d *db.DB, subs []*models.Subscription) (map[uuid.UUID]*Move, error) {
	out := map[uuid.UUID]*Move{}
	byID := map[uuid.UUID]*models.Subscription{}
	ids := make([]uuid.UUID, 0, len(subs))
	for _, sub := range subs {
		if sub != nil && sub.PriceID != uuid.Nil && (sub.Status == models.StatusActive || sub.Status == models.StatusPastDue) && !sub.CancelAtPeriodEnd {
			byID[sub.ID] = sub
			ids = append(ids, sub.ID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := d.Gen(ctx).ListSubscriptionMigrations(ctx, gen.ListSubscriptionMigrationsParams{MerchantID: mid.UUID(), SubscriptionIds: ids})
	if err != nil || len(rows) == 0 {
		return out, err
	}
	priceIDs := make([]uuid.UUID, 0, 2*len(rows))
	for _, row := range rows {
		priceIDs = append(priceIDs, byID[row.SubscriptionID].PriceID, row.BillingPriceMigration.ToPriceID)
	}
	prices, err := catalog.NewPriceService(d).GetWithProductByIDs(ctx, priceIDs)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		sub, m := byID[row.SubscriptionID], row.BillingPriceMigration
		target := prices[m.ToPriceID]
		if target == nil {
			return nil, fmt.Errorf("price migration %s: target price is gone", m.ID)
		}
		class, blocked := moveOf(prices[sub.PriceID], target, sub.PspID, sub.Rail, sub.CollectionPolicy, strings.TrimSpace(sub.RailSubscriptionID) != "", row.PushStatus, row.HasLiveAddons)
		out[sub.ID] = &Move{Migration: m, SubscriptionID: sub.ID, FromPriceID: sub.PriceID, Target: target, EffectiveAt: moveInstant(m),
			NoticeRecordedAt: row.NoticeRecordedAt, Pushed: class == movePush && row.PushStatus == "succeeded", Blocked: blocked}
	}
	return out, nil
}

// recordBlocked records the migration's move of subscription, from price
// from, as blocked for reason: its outcome, once, among the subscription's
// changes.
func recordBlocked(ctx context.Context, q *gen.Queries, merchantID, migration, subscription, from uuid.UUID, reason string, at time.Time) error {
	by := history.FromContext(ctx)
	if err := q.RecordBlockedMigrationMove(ctx, gen.RecordBlockedMigrationMoveParams{MerchantID: merchantID, SubscriptionID: subscription, OccurredAt: at.UTC(),
		Reason: reason, FromPriceID: from, PriceMigrationID: migration, Origin: optional(by.Origin), Actor: optional(by.Actor), Executor: optional(by.Executor)}); err != nil {
		return fmt.Errorf("price migration %s: record the blocked move of %s: %w", migration, subscription, err)
	}
	return nil
}

// migrationMove is the live migration's move of sub, or nil.
func migrationMove(ctx context.Context, d *db.DB, sub *models.Subscription) (*Move, error) {
	moves, err := MigrationMoves(ctx, d, []*models.Subscription{sub})
	if err != nil {
		return nil, err
	}
	return moves[sub.ID], nil
}

// Preview is what Create would do, with nothing written, for every current
// subscriber.
func (s *PriceMigrationService) Preview(ctx context.Context, p billing.CreatePriceMigrationParams) (*billing.PriceMigrationPreview, error) {
	plan, err := s.resolve(ctx, p, true)
	if err != nil {
		return nil, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	groups, err := s.db.Gen(ctx).CountPriceCohort(ctx, gen.CountPriceCohortParams{MerchantID: mid.UUID(), PriceIds: plan.sourceIDs()})
	if err != nil {
		return nil, err
	}
	out := &billing.PriceMigrationPreview{EffectiveAt: plan.effectiveAt, ByRail: map[string]*billing.PriceMigrationRailCounts{}}
	for _, g := range groups {
		out.Matched += int(g.Subscriptions)
	}
	if plan.target == nil {
		return out, nil
	}
	target := plan.target.PublicID
	out.ToPriceID = &target
	days, err := s.noticeDays(ctx)
	if err != nil {
		return nil, err
	}
	if out.NoticeEndsAt, err = plan.noticeEnds(ctx, s.db, mid.UUID(), s.now(), days); err != nil {
		return nil, err
	}
	for _, g := range groups {
		n := int(g.Subscriptions)
		rail := out.ByRail[g.Rail]
		if rail == nil {
			rail = &billing.PriceMigrationRailCounts{}
			out.ByRail[g.Rail] = rail
		}
		if class, _ := moveOf(plan.sources[derefID(g.PriceID)], plan.target, g.PspID, models.Rail(g.Rail), models.CollectionPolicy(g.CollectionPolicy), g.HasRailReference, "", g.HasLiveAddons); class == moveBlocked {
			out.Blocked += n
			rail.RequiresAction += n
		} else {
			out.Scheduled += n
			rail.Auto += n
		}
	}
	return out, nil
}

func derefID(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}

// PendingMigration is a migration recorded: its sources still on sale, which
// the catalog archives, and whether this request recorded it.
type PendingMigration struct {
	Migration *billing.PriceMigration
	ID        uuid.UUID
	Archive   []billing.PriceID
	Created   bool
}

// Create records the rule under its sources' product lock, with the job that
// tells its subscribers (Notify) in the same transaction. The same request
// again answers the live rule it recorded; a rule whose sources a live one
// already moves is refused. Queueing its pushes follows (PushDue).
func (s *PriceMigrationService) Create(ctx context.Context, p billing.CreatePriceMigrationParams) (*PendingMigration, error) {
	plan, err := s.resolve(ctx, p, false)
	if err != nil {
		return nil, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	days, err := s.noticeDays(ctx)
	if err != nil {
		return nil, err
	}
	out := &PendingMigration{}
	if plan.archive {
		for _, id := range plan.sourceIDs() {
			if source := plan.sources[id]; !source.Archived {
				out.Archive = append(out.Archive, source.PublicID)
			}
		}
	}
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if _, err := q.LockMigrationProduct(ctx, gen.LockMigrationProductParams{MerchantID: mid.UUID(), ID: plan.productID}); err != nil {
			return err
		}
		live, err := q.ListLiveProductMigrations(ctx, gen.ListLiveProductMigrationsParams{MerchantID: mid.UUID(), ProductID: plan.productID})
		if err != nil {
			return err
		}
		for _, m := range live {
			sources, err := q.ListPriceMigrationSources(ctx, gen.ListPriceMigrationSourcesParams{MerchantID: mid.UUID(), ID: m.ID})
			if err != nil {
				return err
			}
			same, overlap := len(sources) == len(plan.sources), false
			for _, source := range sources {
				_, in := plan.sources[source.ID]
				same, overlap = same && in, overlap || in
			}
			if !overlap {
				continue
			}
			if same && m.ToPriceID == plan.target.ID && m.AcknowledgedShortNotice == plan.acknowledge && (!plan.effectiveGiven || m.EffectiveAt.Equal(plan.effectiveAt)) {
				out.ID = m.ID
				return nil
			}
			return ErrPriceMigrationInProgress
		}
		unit, err := PriceUnitMRR(ctx, q, mid.UUID(), plan.target.ID)
		if err != nil {
			return err
		}
		now := s.now()
		notice, err := plan.noticeEnds(ctx, d, mid.UUID(), now, days)
		if err != nil {
			return err
		}
		params := gen.CreatePriceMigrationParams{MerchantID: mid.UUID(), ToPriceID: plan.target.ID, UnitMrr: unit, EffectiveAt: plan.effectiveAt,
			NoticeEndsAt: notice, AcknowledgedShortNotice: plan.acknowledge, Now: now}
		if plan.fromPrice != nil {
			params.FromPriceID = &plan.fromPrice.ID
		} else {
			params.FromProductID, params.FromPriceKey = &plan.product.ID, &plan.key
		}
		row, err := q.CreatePriceMigration(ctx, params)
		if err != nil {
			return fmt.Errorf("price migration: create: %w", err)
		}
		out.ID, out.Created = row.ID, true
		// No push or renewal ever reaches a CCBill or Solana subscriber: its
		// outcome is known now.
		by := history.FromContext(ctx)
		if _, err := q.RecordRailBlockedMigrationMoves(ctx, gen.RecordRailBlockedMigrationMovesParams{MerchantID: mid.UUID(), ID: row.ID, OccurredAt: now,
			Origin: optional(by.Origin), Actor: optional(by.Actor), Executor: optional(by.Executor)}); err != nil {
			return fmt.Errorf("price migration: record its rail-blocked moves: %w", err)
		}
		// The notices commit with the rule: no move applies untold.
		_, err = s.db.InsertRiverJobTx(ctx, tx, PriceMigrationNoticesArgs{MerchantID: mid.UUID(), PriceMigrationID: row.ID}, nil)
		return err
	})
	if err != nil {
		return nil, err
	}
	if out.Created {
		s.Log.InfoContext(ctx, "price migration recorded", "price_migration_id", out.ID, "to_price_id", plan.target.ID, "effective_at", plan.effectiveAt)
	}
	if out.Migration, err = s.Get(ctx, billing.PriceMigrationID(out.ID)); err != nil {
		return nil, err
	}
	return out, nil
}

// KindPriceMigrationNotices tells a migration's subscribers; its creation
// commits the first job.
const KindPriceMigrationNotices = "openrails.price_migration_notices"

// PriceMigrationNoticesArgs tells the cohort after After, or one subscriber
// that became eligible after the cohort scan.
type PriceMigrationNoticesArgs struct {
	MerchantID       uuid.UUID  `json:"merchant_id"`
	PriceMigrationID uuid.UUID  `json:"price_migration_id"`
	After            uuid.UUID  `json:"after"`
	SubscriptionID   *uuid.UUID `json:"subscription_id,omitempty"`
}

func (PriceMigrationNoticesArgs) Kind() string { return KindPriceMigrationNotices }

func (PriceMigrationNoticesArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: 25, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled,
	}}}
}

func queueMigrationNotice(ctx context.Context, q *gen.Queries, migration, merchantID, subscriptionID uuid.UUID) error {
	_, err := db.InsertRiverJobWith(ctx, q, PriceMigrationNoticesArgs{
		MerchantID: merchantID, PriceMigrationID: migration, SubscriptionID: &subscriptionID,
	}, nil)
	return err
}

// Bounds of telling a migration's subscribers: a transaction's page, and the
// pages one job sends before the next job takes over.
const (
	noticePage  = 100
	noticePages = 50
)

// Notify tells the migration's subscribers after after, but CCBill's and
// Solana's, of the change: a page per transaction, up to noticePages, each
// subscriber once however often it runs. It answers the last subscriber
// told, and whether none is left. A canceled migration, or one gone, tells
// no one more.
func (s *PriceMigrationService) Notify(ctx context.Context, id billing.PriceMigrationID, after uuid.UUID, subscriptionID *uuid.UUID) (uuid.UUID, bool, error) {
	last, done, err := s.notify(ctx, id, after, subscriptionID)
	if err == nil && done {
		err = s.pushDue(ctx, id, subscriptionID)
	}
	if err != nil {
		err = fmt.Errorf("price migration %s: notices: %w", id.UUID(), err)
	}
	return last, done, err
}

func (s *PriceMigrationService) notify(ctx context.Context, id billing.PriceMigrationID, after uuid.UUID, subscriptionID *uuid.UUID) (uuid.UUID, bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return after, false, err
	}
	row, err := s.db.Gen(ctx).GetPriceMigration(ctx, gen.GetPriceMigrationParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if errors.Is(err, pgx.ErrNoRows) {
		return after, true, nil
	}
	if err != nil {
		return after, false, err
	}
	m := row.BillingPriceMigration
	target, err := s.prices.GetByID(ctx, m.ToPriceID)
	if err != nil {
		return after, false, err
	}
	targetProduct, err := catalog.NewProductService(s.db).GetByID(ctx, target.ProductID)
	if err != nil {
		return after, false, err
	}
	effective := moveInstant(m)
	for range noticePages {
		page, err := s.db.Gen(ctx).ListMigrationNoticeCohort(ctx, gen.ListMigrationNoticeCohortParams{MerchantID: mid.UUID(), ID: m.ID, AfterID: after, SubscriptionID: subscriptionID, RowLimit: noticePage})
		if err != nil || len(page) == 0 {
			return after, err == nil, err
		}
		err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			d := s.db.NewWithPgxTx(tx)
			q := d.Gen(ctx)
			if _, err := q.LockLivePriceMigration(ctx, gen.LockLivePriceMigrationParams{MerchantID: m.MerchantID, ID: m.ID}); errors.Is(err, pgx.ErrNoRows) {
				return nil
			} else if err != nil {
				return err
			}
			now := s.now()
			// Claim every notice key before taking the event stream lock:
			// a catch-up job may hold one of the keys while taking that lock.
			var untold []gen.ListMigrationNoticeCohortRow
			for _, row := range page {
				inserted, err := q.RecordPriceMigrationNotice(ctx, gen.RecordPriceMigrationNoticeParams{
					MerchantID: m.MerchantID, PriceMigrationID: m.ID, SubscriptionID: row.ID, RecordedAt: now,
				})
				if err != nil {
					return err
				}
				if inserted > 0 {
					untold = append(untold, row)
				}
			}
			startsAt := effective
			if now.After(startsAt) {
				startsAt = now
			}
			for _, row := range untold {
				if err := notifyMove(ctx, d, m.ID, row, target, targetProduct, startsAt, now); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return after, false, err
		}
		after = page[len(page)-1].ID
		if len(page) < noticePage {
			return after, true, nil
		}
	}
	return after, false, nil
}

// notifyMove queues one subscriber's notice of the move, in d's transaction:
// a plan change when the product changes (the legal content differs), else a
// price change.
func notifyMove(ctx context.Context, d *db.DB, migration uuid.UUID, from gen.ListMigrationNoticeCohortRow, to *models.Price, toProduct *models.Product, effectiveAt, now time.Time) error {
	effective := effectiveAt.UTC()
	data := models.NotificationData{
		SubscriptionID: billing.SubscriptionID(from.ID), FromPriceID: billing.PriceID(from.FromPriceID), ToPriceID: to.PublicID, PriceMigrationID: billing.PriceMigrationID(migration),
		OldAmount: new(models.DerefInt64(from.OldAmount)), NewAmount: &to.Amount, Currency: catalogwire.Currency(to.Currency), EffectiveAt: &effective,
	}
	event := models.NotificationSubscriptionRepriceScheduled
	if to.ProductID != from.FromProductID {
		event = models.NotificationSubscriptionPlanChangeScheduled
		data.ToProductID, data.ToProductName = billing.ProductID(toProduct.ID), toProduct.DisplayName
	}
	n := &models.NotificationEvent{ID: uuidutil.ChildV7(migration, "notice:"+from.ID.String()), CustomerID: from.CustomerID, EventType: event, Data: data, CreatedAt: now}
	return CreateNotificationIfAbsent(ctx, d, n)
}

// sources are a rule's sources, with their PSP links.
func (s *PriceMigrationService) sources(ctx context.Context, m gen.BillingPriceMigration) (map[uuid.UUID]*models.Price, error) {
	rows, err := s.db.Gen(ctx).ListPriceMigrationSources(ctx, gen.ListPriceMigrationSourcesParams{MerchantID: m.MerchantID, ID: m.ID})
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return s.prices.GetWithProductByIDs(ctx, ids)
}

// Get reads one migration with its moves counted.
func (s *PriceMigrationService) Get(ctx context.Context, id billing.PriceMigrationID) (*billing.PriceMigration, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	row, err := s.db.Gen(ctx).GetPriceMigration(ctx, gen.GetPriceMigrationParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrPriceMigrationNotFound
	}
	if err != nil {
		return nil, err
	}
	out, err := s.view(ctx, row.BillingPriceMigration, row.FromPricePublicID, row.ToPricePublicID, row.ProductKey)
	return &out, err
}

// List is one page of the merchant's migrations, newest first.
func (s *PriceMigrationService) List(ctx context.Context, p billing.PriceMigrationListParams) (billing.ListPage[billing.PriceMigration], error) {
	var page billing.ListPage[billing.PriceMigration]
	mid, err := merchant.Require(ctx)
	if err != nil {
		return page, err
	}
	if p.IDs != nil {
		rows, err := s.db.Gen(ctx).ListPriceMigrationsByIDs(ctx, gen.ListPriceMigrationsByIDsParams{MerchantID: mid.UUID(), Ids: uuidutil.Of(p.IDs)})
		if err != nil {
			return page, err
		}
		for _, r := range rows {
			m, err := s.view(ctx, r.BillingPriceMigration, r.FromPricePublicID, r.ToPricePublicID, r.ProductKey)
			if err != nil {
				return page, err
			}
			page.Items = append(page.Items, m)
		}
		return page, nil
	}
	if (strings.TrimSpace(p.ProductKey) == "") != (strings.TrimSpace(p.PriceKey) == "") {
		return page, apperr.Invalidf("product_key and price_key go together")
	}
	limit, err := pagination.Limit(p.PageRequest)
	if err != nil {
		return page, err
	}
	afterAt, afterID, err := pagination.After(p.Cursor)
	if err != nil {
		return page, err
	}
	params := gen.ListPriceMigrationsPageParams{MerchantID: mid.UUID(), AfterAt: afterAt, AfterID: afterID, RowLimit: pagination.Fetch(limit)}
	if key := strings.TrimSpace(p.PriceKey); key != "" {
		product, err := catalog.NewProductService(s.db).GetByKey(ctx, strings.TrimSpace(p.ProductKey))
		if db.IsNotFound(err) {
			return page, nil
		}
		if err != nil {
			return page, err
		}
		params.FromProductID, params.FromPriceKey = &product.ID, &key
	}
	rows, err := s.db.Gen(ctx).ListPriceMigrationsPage(ctx, params)
	if err != nil {
		return page, err
	}
	items := make([]billing.PriceMigration, 0, len(rows))
	for _, r := range rows {
		m, err := s.view(ctx, r.BillingPriceMigration, r.FromPricePublicID, r.ToPricePublicID, r.ProductKey)
		if err != nil {
			return page, err
		}
		items = append(items, m)
	}
	return pagination.Cut(items, limit, func(m billing.PriceMigration) any {
		return pagination.TimeID{At: m.CreatedAt, ID: m.ID.UUID()}
	}), nil
}

// view is the migration with its moves counted now: its cohort still on a
// source, grouped by what decides each move, and its applied moves.
func (s *PriceMigrationService) view(ctx context.Context, m gen.BillingPriceMigration, fromID *string, toID string, productKey *string) (billing.PriceMigration, error) {
	out := billing.PriceMigration{
		ID: billing.PriceMigrationID(m.ID), FromPriceID: (*billing.PriceID)(fromID), PriceKey: m.FromPriceKey, ToPriceID: billing.PriceID(toID),
		EffectiveAt: m.EffectiveAt, NoticeEndsAt: m.NoticeEndsAt, AcknowledgedShortNotice: m.AcknowledgedShortNotice,
		CreatedAt: m.CreatedAt, CanceledAt: m.CanceledAt, Warnings: []string{},
	}
	if m.FromPriceKey != nil {
		out.ProductKey = productKey
	}
	targets, err := s.prices.GetWithProductByIDs(ctx, []uuid.UUID{m.ToPriceID})
	if err != nil {
		return out, err
	}
	target, ok := targets[m.ToPriceID]
	if !ok {
		return out, pgx.ErrNoRows
	}
	sources, err := s.sources(ctx, m)
	if err != nil {
		return out, err
	}
	q := s.db.Gen(ctx)
	groups, err := q.CountMigrationCohort(ctx, gen.CountMigrationCohortParams{MerchantID: m.MerchantID, ID: m.ID})
	if err != nil {
		return out, err
	}
	for _, g := range groups {
		n := int(g.Subscriptions)
		class, _ := moveOf(sources[derefID(g.PriceID)], target, g.PspID, models.Rail(g.Rail), models.CollectionPolicy(g.CollectionPolicy), g.HasRailReference, g.PushStatus, g.HasLiveAddons)
		switch {
		case class == moveBlocked:
			if m.CanceledAt == nil {
				out.Blocked += n
			}
		case m.CanceledAt != nil:
			out.Canceled += n
		case class == movePush && g.PushStatus == "succeeded":
			out.Pushed += n
		default:
			out.Scheduled += n
		}
	}
	applied, err := q.CountAppliedMigrationMoves(ctx, gen.CountAppliedMigrationMovesParams{MerchantID: m.MerchantID, PriceMigrationID: m.ID})
	if err != nil {
		return out, err
	}
	out.Applied = int(applied)
	out.Matched = out.Scheduled + out.Pushed + out.Blocked + out.Applied + out.Canceled
	return out, nil
}

// Cancel stops the migration: moves not yet applied or pushed never happen,
// and its pushes still waiting find it canceled. A renewal already accepted
// at the target, and an NMI schedule already pushed, stay moved. A pushed
// Stripe subscription still on a source price whose schedule carries its
// move's key has a price_migration_release queued in the cancel's
// transaction; any other is in RailReleaseRequired, its schedule for the
// merchant to release. Canceled counts the moves this call stopped; a second
// cancel stops none.
func (s *PriceMigrationService) Cancel(ctx context.Context, id billing.PriceMigrationID) (*billing.PriceMigrationCancel, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.Get(ctx, id); err != nil {
		return nil, err
	}
	now := s.now()
	var (
		stopped             bool
		queuedReleases      int
		railReleaseRequired []billing.SubscriptionID
	)
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		m, err := d.Gen(ctx).CancelPriceMigration(ctx, gen.CancelPriceMigrationParams{MerchantID: mid.UUID(), ID: id.UUID(), Now: now})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		stopped = true
		pushed, err := d.Gen(ctx).ListPushedStripeMigrationMoves(ctx, gen.ListPushedStripeMigrationMovesParams{MerchantID: mid.UUID(), ID: id.UUID()})
		if err != nil {
			return err
		}
		if len(pushed) == 0 {
			return nil
		}
		subRepo := NewSubscriptionRepo(d)
		for _, row := range pushed {
			sub, err := subRepo.GetByID(ctx, row.ID)
			if err != nil {
				return err
			}
			if row.Tagged && s.pushes != nil && s.canRelease(sub.Rail) {
				if err := s.pushes.QueueRelease(ctx, d, m.ID, sub, m.ToPriceID, now); err != nil {
					return err
				}
				queuedReleases++
				continue
			}
			railReleaseRequired = append(railReleaseRequired, billing.SubscriptionID(row.ID))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	migration, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if railReleaseRequired == nil {
		railReleaseRequired = []billing.SubscriptionID{}
	}
	out := &billing.PriceMigrationCancel{PriceMigration: *migration, RailReleaseRequired: railReleaseRequired}
	if !stopped {
		return out, nil
	}
	out.Canceled = migration.Canceled
	s.Log.InfoContext(ctx, "price migration canceled", "price_migration_id", id.UUID(), "canceled", out.Canceled, "queued_releases", queuedReleases, "rail_release_required", len(out.RailReleaseRequired))
	return out, nil
}
