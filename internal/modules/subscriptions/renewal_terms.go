package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// RenewalTerms is the accepted local effect of one recurring charge. It is
// internal persisted intent data, not a caller-supplied catalog override.
// Preparation reads the subscription, its price version and its pending
// change before admission; settlement consumes these facts without
// reinterpreting a subsequently edited catalog.
type RenewalTerms struct {
	Rail                  models.Rail `json:"rail,omitempty"`
	ProviderAccessDefault bool        `json:"provider_access_default,omitempty"`
	AccessDurationHours   *int        `json:"access_duration_hours"`
	PSPID                 uuid.UUID   `json:"psp_id"`
	SubscriptionID        uuid.UUID   `json:"subscription_id"`
	CustomerID            uuid.UUID   `json:"customer_id"`
	FromPriceID           uuid.UUID   `json:"from_price_id"`
	FromProductID         uuid.UUID   `json:"from_product_id"`
	PriceID               uuid.UUID   `json:"price_id"`
	ProductID             uuid.UUID   `json:"product_id"`
	ProductName           string      `json:"product_name"`
	// Quantity is the seats of a per-seat price, nil otherwise; Amount is the
	// unit price times Quantity.
	Quantity                *int       `json:"quantity,omitempty"`
	Amount                  int64      `json:"amount,string"`
	Currency                string     `json:"currency"`
	PeriodStart             time.Time  `json:"period_start"`
	PeriodEnd               time.Time  `json:"period_end"`
	RecurringIntervalMonths *int       `json:"recurring_interval_months,omitempty"`
	CalendarAnchor          *time.Time `json:"calendar_anchor,omitempty"`
	CalendarAccessDefault   bool       `json:"calendar_access_default,omitempty"`
	// ScheduledChangeAt names the pending change this renewal applies: when
	// it was scheduled.
	ScheduledChangeAt *time.Time `json:"scheduled_change_at,omitempty"`
	// PriceMigrationID is the price migration whose move this renewal makes.
	PriceMigrationID *uuid.UUID `json:"price_migration_id,omitempty"`
}

// RenewalQuote is one charge a due renewal or retry would make: its terms,
// the card it charges, the PSP it goes through and which attempt it is.
type RenewalQuote struct {
	Terms           RenewalTerms
	PaymentMethodID uuid.UUID
	PSPID           uuid.UUID
	Rail            string
	Attempt         int
}

// UnitAmount is the price of one seat.
func (t RenewalTerms) UnitAmount() int64 { return t.Amount / int64(SeatCount(t.Quantity)) }

func (t RenewalTerms) Validate() error {
	if t.RecurringIntervalMonths != nil {
		if t.CalendarAnchor == nil {
			return errors.New("calendar renewal has no original anchor")
		}
		end, err := calendarutil.NextBoundary(*t.CalendarAnchor, t.PeriodStart, *t.RecurringIntervalMonths)
		if err != nil || !end.Equal(t.PeriodEnd) {
			return errors.New("calendar renewal contradicts its original anchor")
		}
		if t.CalendarAccessDefault && (t.AccessDurationHours == nil || *t.AccessDurationHours != int(t.PeriodEnd.Sub(t.PeriodStart)/time.Hour)) {
			return errors.New("calendar renewal access does not match its accepted period")
		}
	} else if t.CalendarAnchor != nil || t.CalendarAccessDefault {
		return errors.New("calendar anchor requires a calendar cadence")
	}
	if err := validateAccessChoice(t.AccessDurationHours, t.ProviderAccessDefault); err != nil {
		return err
	}
	if t.PSPID == uuid.Nil || t.SubscriptionID == uuid.Nil || t.CustomerID == uuid.Nil || t.FromPriceID == uuid.Nil || t.FromProductID == uuid.Nil || t.PriceID == uuid.Nil || t.ProductID == uuid.Nil || t.Amount <= 0 || t.PeriodStart.IsZero() || !t.PeriodEnd.After(t.PeriodStart) {
		return errors.New("renewal terms are incomplete")
	}
	if t.Currency != strings.ToUpper(strings.TrimSpace(t.Currency)) {
		return errors.New("renewal currency must be canonical")
	}
	if t.Quantity != nil && *t.Quantity < 1 || t.Amount%int64(SeatCount(t.Quantity)) != 0 {
		return errors.New("renewal seats contradict its amount")
	}
	if t.Rail == models.RailSolana {
		if err := moneyutil.ValidateCurrency(t.Currency); err != nil {
			return err
		}
	} else if _, err := moneyutil.NativeToRailMinorExact(t.Currency, t.Amount); err != nil {
		return fmt.Errorf("renewal amount: %w", err)
	}
	if t.PriceMigrationID != nil && *t.PriceMigrationID == uuid.Nil {
		return errors.New("renewal names an empty price migration")
	}
	if t.ScheduledChangeAt != nil && t.PriceMigrationID != nil {
		return errors.New("renewal applies a scheduled change and a price migration")
	}
	return nil
}

// PrepareRenewalTerms must run under the admission transaction's subscription
// lock. It does not mutate the subscription or mark a scheduled change applied:
// those effects belong to settlement of the accepted charge.
//
// A renewal bills the subscription's price version (immutable: a terms edit
// writes the next version) for its seats. An engine renewal on its own price
// also keeps the name its customer accepted, which every paid period's
// invoice line carries forward, and a calendar cadence counts
// from its start; a due plan change or price migration takes the new price's
// as they stand.
func PrepareRenewalTerms(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) (RenewalTerms, error) {
	var terms RenewalTerms
	if d == nil || d.Pool() != nil || sub == nil || sub.CurrentPeriodEndsAt == nil {
		return terms, errors.New("renewal preparation requires a locked subscription and transaction")
	}
	engine := sub.CollectionPolicy == models.CollectionPolicyEngine
	terms = RenewalTerms{
		PSPID: sub.PspID, SubscriptionID: sub.ID, CustomerID: sub.CustomerID, FromPriceID: sub.PriceID, FromProductID: sub.ProductID,
		PriceID: sub.PriceID, ProductID: sub.ProductID, PeriodStart: sub.CurrentPeriodEndsAt.UTC(), Quantity: CloneQuantity(sub.Quantity),
	}
	if change := sub.Pending; change.IsDue(now) {
		if change.FromPriceID != sub.PriceID {
			return terms, errors.New("renewal scheduled change contradicts the current subscription")
		}
		terms.ScheduledChangeAt = new(change.CreatedAt)
		terms.PriceID = change.PriceID
		if change.Quantity != nil {
			terms.Quantity = CloneQuantity(change.Quantity)
		}
	} else if change == nil && engine {
		// No change of its own pending: a price migration moves it at its
		// first renewal from the move's instant.
		move, err := migrationMove(ctx, d, sub)
		if err != nil {
			return terms, fmt.Errorf("prepare renewal price migration: %w", err)
		}
		if move != nil && move.Blocked == "" && !move.EffectiveAt.After(terms.PeriodStart) {
			terms.PriceMigrationID = &move.Migration.ID
			terms.PriceID = move.Migration.ToPriceID
		}
	}
	prices := catalog.NewPriceService(d)
	price, err := prices.GetByID(ctx, terms.PriceID)
	if err != nil {
		return terms, fmt.Errorf("prepare renewal price: %w", err)
	}
	moved := terms.PriceID != sub.PriceID
	var current *models.Price
	if moved && engine && price.BillingIntervalMonths != nil {
		current, err = prices.GetByID(ctx, sub.PriceID)
		if err != nil {
			return terms, fmt.Errorf("prepare renewal current price: %w", err)
		}
	}
	terms.Quantity = renewalQuantity(sub, price, terms.Quantity)
	if terms.Amount, err = SeatAmount(price.Amount, terms.Quantity); err != nil {
		return terms, err
	}
	terms.ProductID, terms.Currency = price.ProductID, price.Currency
	terms.AccessDurationHours, terms.ProviderAccessDefault = price.AccessDurationHours, price.ProviderAccessDefault
	if months := price.BillingIntervalMonths; engine && months != nil {
		accessFollowsPeriod := price.AccessDurationHours == nil
		if moved && (current == nil || current.BillingIntervalMonths == nil || *current.BillingIntervalMonths != *months) {
			if err := calendarRenewalFromAnchor(&terms, terms.PeriodStart, *months, accessFollowsPeriod); err != nil {
				return terms, err
			}
		} else if err := calendarRenewal(ctx, d, &terms, sub, *months, accessFollowsPeriod); err != nil {
			return terms, err
		}
	} else {
		cycle := price.RecurringCycleHours()
		if cycle == nil || *cycle <= 0 || int64(*cycle) > math.MaxInt64/int64(time.Hour) {
			return terms, errors.New("renewal price has no valid recurring cadence")
		}
		terms.PeriodEnd = terms.PeriodStart.Add(time.Duration(*cycle) * time.Hour)
	}
	if engine && !moved {
		if found, err := acceptedRenewalLine(ctx, d, sub, &terms); err != nil {
			return terms, err
		} else if found {
			return terms, terms.Validate()
		} else if sub.Rail != models.RailSolana {
			return terms, errors.New("engine renewal has no accepted invoice line")
		}
	}
	product, err := catalog.NewProductService(d).GetByID(ctx, terms.ProductID)
	if err != nil {
		return terms, fmt.Errorf("prepare renewal product: %w", err)
	}
	terms.ProductName = product.DisplayName
	return terms, terms.Validate()
}

// calendarRenewal dates an engine calendar renewal from the start of the
// subscription's current uninterrupted run on this calendar cadence (its
// original start when it never changed cadence, or the renewal boundary where
// this calendar cadence began). A current period off that calendar renews
// nothing.
func calendarRenewal(ctx context.Context, d *db.DB, terms *RenewalTerms, sub *models.Subscription, months int, accessFollowsPeriod bool) error {
	if sub.StartedAt == nil || sub.CurrentPeriodStartsAt == nil {
		return errors.New("calendar renewal has no anchor")
	}
	rows, err := d.Gen(ctx).ListSubscriptionPaidPeriods(ctx, gen.ListSubscriptionPaidPeriodsParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
	if err != nil {
		return fmt.Errorf("calendar renewal periods: %w", err)
	}
	anchor, err := calendarAnchorFromPeriods(sub.StartedAt.UTC(), sub.CurrentPeriodStartsAt.UTC(), terms.PeriodStart.UTC(), months, rows)
	if err != nil {
		return err
	}
	return calendarRenewalFromAnchor(terms, anchor, months, accessFollowsPeriod)
}

// calendarRenewalFromAnchor dates a calendar renewal period starting at
// terms.PeriodStart against anchor.
func calendarRenewalFromAnchor(terms *RenewalTerms, anchor time.Time, months int, accessFollowsPeriod bool) error {
	anchor = anchor.UTC()
	end, err := calendarutil.NextBoundary(anchor, terms.PeriodStart, months)
	if err != nil {
		return err
	}
	terms.PeriodEnd, terms.RecurringIntervalMonths, terms.CalendarAnchor, terms.CalendarAccessDefault = end, &months, &anchor, accessFollowsPeriod
	if accessFollowsPeriod {
		terms.AccessDurationHours = new(int(end.Sub(terms.PeriodStart) / time.Hour))
	}
	return nil
}

// calendarAnchorFromPeriods recovers the UTC anchor of a subscription's current
// calendar cadence from its paid initial and renewal periods (newest first) and
// verifies that [currentStart, periodStart) belongs to that calendar schedule.
func calendarAnchorFromPeriods(startedAt, currentStart, periodStart time.Time, months int, rows []gen.ListSubscriptionPaidPeriodsRow) (time.Time, error) {
	startedAt, currentStart, periodStart = startedAt.UTC(), currentStart.UTC(), periodStart.UTC()
	var initialMonths *int
	for _, row := range rows {
		isInitial := row.Origin == "checkout" || row.Origin == "merchant" || (row.SubscriptionBillKind != nil && *row.SubscriptionBillKind == "initial")
		if isInitial && initialMonths == nil && row.BillingIntervalMonths != nil {
			m := int(*row.BillingIntervalMonths)
			initialMonths = &m
		}
	}
	cursor := periodStart
	var anchor time.Time
	matchedAny := false
	stoppedAtOtherCadence := false
	for _, row := range rows {
		if row.PeriodStartsAt == nil || row.PeriodEndsAt == nil {
			continue
		}
		rowStart, rowEnd := row.PeriodStartsAt.UTC(), row.PeriodEndsAt.UTC()
		if rowEnd.After(cursor) {
			continue
		}
		if !rowEnd.Equal(cursor) {
			break
		}
		if row.BillingIntervalMonths == nil || int(*row.BillingIntervalMonths) != months {
			stoppedAtOtherCadence = true
			break
		}
		matchedAny = true
		anchor = rowStart
		cursor = rowStart
	}
	switch {
	case !matchedAny:
		anchor = startedAt
	case !stoppedAtOtherCadence && cursor.After(startedAt):
		if initialMonths != nil && *initialMonths == months {
			anchor = startedAt
		}
	}
	if end, err := calendarutil.NextBoundary(anchor, currentStart, months); err != nil || !end.Equal(periodStart) {
		return time.Time{}, errors.New("calendar renewal contradicts its original anchor")
	}
	return anchor, nil
}

// acceptedRenewalLine takes the name of an engine renewal from the
// subscription's latest invoice line of its product: the purchase's, then
// each renewal's, which carry what its customer accepted forward. A Solana
// downgrade's successor, which nothing has charged yet, has none (false): it
// takes its product's as they stand, as a plan change does.
func acceptedRenewalLine(ctx context.Context, d *db.DB, sub *models.Subscription, terms *RenewalTerms) (bool, error) {
	line, err := d.Gen(ctx).GetSubscriptionLastLine(ctx, gen.GetSubscriptionLastLineParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, ProductID: sub.ProductID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	terms.ProductName = line.Description
	return true, nil
}

// renewalQuantity is the seats a renewal at price bills sub, which holds
// held: the price decides whether it has seats. A price newly per seat starts
// at its minimum; one without seats, or a subscription whose seats cannot
// change, drops them.
func renewalQuantity(sub *models.Subscription, price *models.Price, held *int) *int {
	switch {
	case price.Quantity == nil || !SeatsChangeable(sub):
		return nil
	case held == nil:
		return CloneQuantity(&price.Quantity.Min)
	}
	return held
}

// applyRenewalTerms moves sub to the accepted terms, applying its pending
// change when they do, and answers whether sub already had them.
func applyRenewalTerms(ctx context.Context, d *db.DB, sub *models.Subscription, terms RenewalTerms, previousPeriodEnd *time.Time) (bool, error) {
	if err := terms.Validate(); err != nil {
		return false, err
	}
	if sub.ID != terms.SubscriptionID || sub.CustomerID != terms.CustomerID || sub.PspID != terms.PSPID || sub.CurrentPeriodEndsAt == nil {
		return false, errors.New("subscription no longer matches the accepted renewal")
	}
	previous := terms.PeriodStart
	if previousPeriodEnd != nil {
		if sub.CollectionPolicy != models.CollectionPolicyEngine || previousPeriodEnd.IsZero() || previousPeriodEnd.After(terms.PeriodStart) {
			return false, errors.New("accepted previous boundary is not an engine renewal")
		}
		previous = previousPeriodEnd.UTC()
	} else if sub.CollectionPolicy == models.CollectionPolicyEngine {
		return false, errors.New("engine renewal requires its accepted previous boundary")
	}
	alreadyAdvanced := sub.CurrentPeriodEndsAt.Equal(terms.PeriodEnd) && sub.PriceID == terms.PriceID && sub.ProductID == terms.ProductID && SameQuantity(sub.Quantity, terms.Quantity)
	if !alreadyAdvanced && (!sub.CurrentPeriodEndsAt.Equal(previous) || sub.PriceID != terms.FromPriceID || sub.ProductID != terms.FromProductID) {
		return false, errors.New("subscription period no longer matches the accepted renewal")
	}
	// A replay finds the change it applied gone.
	if change := sub.Pending; terms.ScheduledChangeAt != nil && (change != nil || !alreadyAdvanced) {
		if change == nil || !change.CreatedAt.Equal(*terms.ScheduledChangeAt) || change.FromPriceID != terms.FromPriceID || change.PriceID != terms.PriceID {
			return false, errors.New("scheduled change no longer matches the accepted renewal")
		}
		if err := ApplyChange(ctx, d, sub, terms.PeriodStart); err != nil {
			return false, fmt.Errorf("apply accepted renewal change: %w", err)
		}
	}
	if err := blockedRenewalMove(ctx, d, sub, terms); err != nil {
		return false, err
	}
	sub.PriceID, sub.ProductID, sub.Quantity = terms.PriceID, terms.ProductID, CloneQuantity(terms.Quantity)
	sub.AccessDurationHoursSnapshot = terms.AccessDurationHours
	sub.ProviderAccessDefaultSnapshot = terms.ProviderAccessDefault
	return alreadyAdvanced, nil
}

// blockedRenewalMove records the move a price migration could not make at
// this engine renewal: the renewal keeps the subscription's price, though it
// is at or after the move's instant, with no change of its own pending.
func blockedRenewalMove(ctx context.Context, d *db.DB, sub *models.Subscription, terms RenewalTerms) error {
	if sub.CollectionPolicy != models.CollectionPolicyEngine || terms.PriceMigrationID != nil || terms.ScheduledChangeAt != nil || terms.PriceID != sub.PriceID || sub.Pending != nil {
		return nil
	}
	move, err := migrationMove(ctx, d, sub)
	if err != nil || move == nil || move.Blocked == "" || move.EffectiveAt.After(terms.PeriodStart) {
		return err
	}
	return recordBlocked(ctx, d.Gen(ctx), sub.MerchantID, move.Migration.ID, sub.ID, sub.PriceID, move.Blocked, terms.PeriodStart)
}

// Prepared renewals name the local obligation. Native calls must still match
// their immutable remote binding; an engine call must carry its prior boundary.
func lockedRenewalSubscription(ctx context.Context, d *db.DB, params *RenewMembershipParams) (*models.Subscription, error) {
	if desc, ok := custodians.DescriptorOf(params.PaymentCustodian); params.PaymentPSPID != uuid.Nil && (params.Prepared == nil || params.PreviousPeriodEnd == nil || !ok || !desc.PortableAcrossPSPs || params.ProviderBill != nil) {
		return nil, errors.New("payment account requires an accepted platform renewal")
	}
	repo := NewSubscriptionRepo(d)
	if params.Prepared == nil {
		if params.PreviousPeriodEnd != nil {
			return nil, errors.New("previous boundary requires accepted renewal terms")
		}
		return repo.GetByPSPSubscriptionIDForUpdate(ctx, string(params.Rail), params.RailSubscriptionID)
	}
	sub, err := repo.GetByIDForUpdate(ctx, params.Prepared.SubscriptionID)
	if err != nil {
		return nil, err
	}
	if sub.Rail != params.Rail || sub.PspID != params.Prepared.PSPID || sub.RailSubscriptionID != params.RailSubscriptionID {
		return nil, errors.New("accepted renewal provider binding changed")
	}
	if sub.CollectionPolicy == models.CollectionPolicyEngine {
		if _, known := custodians.Of(params.PaymentCustodian); params.PreviousPeriodEnd == nil || !known || sub.RailSubscriptionID != "" {
			return nil, errors.New("engine renewal lacks accepted boundary or custody")
		}
	} else if params.PreviousPeriodEnd != nil || params.PaymentCustodian != "" {
		return nil, errors.New("native renewal cannot change its accepted boundary or custody")
	}
	return sub, nil
}

// renewalPaymentCustodian is the vault a renewal charged: the one it names,
// else, for a provider's own renewal, its PSP's own.
func renewalPaymentCustodian(params *RenewMembershipParams) string {
	if params.PaymentCustodian != "" {
		return params.PaymentCustodian
	}
	return string(params.Rail)
}

// renewalPaymentPSPID preserves native account binding while an accepted
// platform renewal records the account that actually took the payment.
func renewalPaymentPSPID(params *RenewMembershipParams, sub *models.Subscription) uuid.UUID {
	if params.PaymentPSPID != uuid.Nil {
		return params.PaymentPSPID
	}
	return sub.PspID
}
