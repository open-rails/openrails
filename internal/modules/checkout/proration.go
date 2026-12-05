package checkout

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// QuoteSolanaUpgrade credits only money paid for the current period.
func QuoteSolanaUpgrade(ctx context.Context, database *db.DB, sub *models.Subscription, current, next *models.Price, now time.Time) (ModelBUpgradeQuote, error) {
	if sub.CurrentPeriodStartsAt == nil {
		return ModelBUpgradeQuote{}, ErrTierChangePeriodUnknown
	}
	ctx = db.WithPSPID(ctx, sub.PspID)
	paid, err := payments.NewPaymentService(database).GetSolanaPeriodPaidAmount(ctx, sub.ID, *sub.CurrentPeriodStartsAt, current.Currency)
	if err != nil {
		return ModelBUpgradeQuote{}, fmt.Errorf("read Solana paid period: %w", err)
	}
	kept, err := periodKept(ctx, database, sub, current.Currency)
	if err != nil {
		return ModelBUpgradeQuote{}, err
	}
	return QuoteModelBUpgrade(ModelBUpgrade{
		Old: PriceAmount{Micros: paid, Currency: current.Currency}, New: PriceAmountOf(next),
		PeriodStart: sub.CurrentPeriodStartsAt, PeriodEnd: sub.CurrentPeriodEndsAt,
		NewCycleHours: next.RecurringCycleHours(), Paid: kept,
	}, now)
}

// PeriodPaid is what a subscription's recorded charges for its current period
// took (Charged) and what they keep after refunds and chargebacks (Kept).
type PeriodPaid struct{ Charged, Kept int64 }

// periodKept reads the subscription's current period's PeriodPaid.
func periodKept(ctx context.Context, database *db.DB, sub *models.Subscription, currency string) (PeriodPaid, error) {
	if sub.CurrentPeriodStartsAt == nil {
		return PeriodPaid{}, nil
	}
	m, err := merchant.Require(ctx)
	if err != nil {
		return PeriodPaid{}, err
	}
	row, err := database.Gen(ctx).GetPeriodChargedAndKept(ctx, gen.GetPeriodChargedAndKeptParams{
		MerchantID: m.UUID(), SubscriptionID: sub.ID, Currency: moneyutil.NormalizeCurrency(currency),
		PeriodStart: *sub.CurrentPeriodStartsAt,
	})
	if err != nil {
		return PeriodPaid{}, fmt.Errorf("read the period's kept charges: %w", err)
	}
	return PeriodPaid{Charged: row.Charged, Kept: row.Kept}, nil
}

var (
	// ErrTierChangeCycleUnknown: the target price has no positive billing
	// cycle, so the reset period it would start is undefined.
	ErrTierChangeCycleUnknown = &TierChangeError{Code: billing.CodeSubscriptionChangeCycleUnknown, Message: "target price has no positive billing cycle"}
	// ErrTierChangePeriodUnknown: the subscription has no open current period
	// to measure the old plan's unused value against.
	ErrTierChangePeriodUnknown = &TierChangeError{Code: billing.CodeSubscriptionChangePeriodUnknown, Message: "subscription has no valid current period"}
	// ErrTierChangeCreditExceedsPrice: the old plan's unused value is larger
	// than the new plan's price. Model B has no stored balance to carry the
	// excess, so the change is refused rather than forfeiting it.
	ErrTierChangeCreditExceedsPrice = &TierChangeError{Code: billing.CodeSubscriptionChangeCreditExceedsPrice, Message: "unused value of the current plan exceeds the new plan's price; change at period end instead"}
)

// ModelBUpgrade is one reset-period upgrade: the subscription's current paid
// period on the old price, and the new price with its own cycle. The two
// cadences may differ.
type ModelBUpgrade struct {
	Old, New               PriceAmount
	PeriodStart, PeriodEnd *time.Time
	NewCycleHours          *int
	NewCycleMonths         *int
	// Paid scales the credit by the share of the period's charges the
	// customer kept; with no recorded charge Old stands.
	Paid PeriodPaid
}

// credited is the old plan's value the credit is measured from: Old, less
// the share of the period's charges given back.
func (u ModelBUpgrade) credited() PriceAmount {
	if u.Paid.Charged <= 0 || u.Paid.Kept >= u.Paid.Charged {
		return u.Old
	}
	scaled := new(big.Int).Mul(big.NewInt(u.Old.Micros), big.NewInt(max(u.Paid.Kept, 0)))
	scaled.Quo(scaled, big.NewInt(u.Paid.Charged))
	return PriceAmount{Micros: scaled.Int64(), Currency: u.Old.Currency}
}

// ModelBUpgradeQuote is what an upgrade charges now and the period it opens.
type ModelBUpgradeQuote struct {
	Credit      int64 // unused old-plan value, internal units
	ChargeNow   int64 // New - Credit, internal units
	PeriodStart time.Time
	PeriodEnd   time.Time
}

// QuoteModelBUpgrade prices a Model B upgrade: the customer pays New - Credit
// now for a fresh period [now, now+New's cycle], where
//
//	Credit = Old × (PeriodEnd − max(now, PeriodStart)) / (PeriodEnd − PeriodStart)
//
// measured against the actual current period at nanosecond precision, so the
// old plan's cadence governs its credit. Credit is rounded once, up to a whole
// rail minor unit (customer-favored), and never exceeds Old. Unknown cycles or
// periods and a credit larger than New are typed refusals, never defaults.
func QuoteModelBUpgrade(u ModelBUpgrade, now time.Time) (ModelBUpgradeQuote, error) {
	if err := RequireSameCurrency(u.Old, u.New); err != nil {
		return ModelBUpgradeQuote{}, err
	}
	if (u.NewCycleHours == nil) == (u.NewCycleMonths == nil) ||
		u.NewCycleHours != nil && (*u.NewCycleHours <= 0 || int64(*u.NewCycleHours) > math.MaxInt64/int64(time.Hour)) ||
		u.NewCycleMonths != nil && (*u.NewCycleMonths <= 0 || *u.NewCycleMonths > 1200) {
		return ModelBUpgradeQuote{}, ErrTierChangeCycleUnknown
	}
	var newEnd time.Time
	if u.NewCycleMonths != nil {
		var err error
		newEnd, err = calendarutil.NextBoundary(now, now, *u.NewCycleMonths)
		if err != nil {
			return ModelBUpgradeQuote{}, ErrTierChangeCycleUnknown
		}
	} else {
		newEnd = now.Add(time.Duration(*u.NewCycleHours) * time.Hour)
	}
	if u.PeriodStart == nil || u.PeriodEnd == nil || u.PeriodStart.IsZero() || !u.PeriodEnd.After(*u.PeriodStart) {
		return ModelBUpgradeQuote{}, ErrTierChangePeriodUnknown
	}
	if u.Old.Micros < 0 || u.New.Micros < 0 {
		return ModelBUpgradeQuote{}, errors.New("prices must be nonnegative")
	}
	from := now
	if from.Before(*u.PeriodStart) {
		from = *u.PeriodStart
	}
	remaining := u.PeriodEnd.Sub(from)
	if remaining < 0 {
		remaining = 0
	}
	credit, err := prorateCredit(u.credited(), remaining, u.PeriodEnd.Sub(*u.PeriodStart))
	if err != nil {
		return ModelBUpgradeQuote{}, err
	}
	if credit > u.New.Micros {
		return ModelBUpgradeQuote{}, fmt.Errorf("%w (credit %d, price %d)", ErrTierChangeCreditExceedsPrice, credit, u.New.Micros)
	}
	return ModelBUpgradeQuote{
		Credit:      credit,
		ChargeNow:   u.New.Micros - credit,
		PeriodStart: now,
		PeriodEnd:   newEnd,
	}, nil
}

// prorateCredit is ceil(amount × remaining / period) in rail minor units,
// widened back to internal units and capped at amount.
func prorateCredit(amount PriceAmount, remaining, period time.Duration) (int64, error) {
	return prorate(amount, remaining, period, true)
}

// QuoteKeepBoundaryUpgrade prices an upgrade that keeps the current period's
// end (a provider-billed schedule whose next billing date does not move):
// the new price's share of the remaining time, rounded down, less the old
// price's unused credit, rounded up, never below zero. Both prices must share
// the period's cadence. The new price is billed in full from PeriodEnd.
func QuoteKeepBoundaryUpgrade(u ModelBUpgrade, now time.Time) (ModelBUpgradeQuote, error) {
	if err := RequireSameCurrency(u.Old, u.New); err != nil {
		return ModelBUpgradeQuote{}, err
	}
	if u.PeriodStart == nil || u.PeriodEnd == nil || u.PeriodStart.IsZero() || !u.PeriodEnd.After(*u.PeriodStart) {
		return ModelBUpgradeQuote{}, ErrTierChangePeriodUnknown
	}
	if u.Old.Micros < 0 || u.New.Micros < 0 {
		return ModelBUpgradeQuote{}, errors.New("prices must be nonnegative")
	}
	from := now
	if from.Before(*u.PeriodStart) {
		from = *u.PeriodStart
	}
	remaining := max(u.PeriodEnd.Sub(from), 0)
	period := u.PeriodEnd.Sub(*u.PeriodStart)
	credit, err := prorate(u.credited(), remaining, period, true)
	if err != nil {
		return ModelBUpgradeQuote{}, err
	}
	share, err := prorate(u.New, remaining, period, false)
	if err != nil {
		return ModelBUpgradeQuote{}, err
	}
	return ModelBUpgradeQuote{Credit: credit, ChargeNow: max(share-credit, 0), PeriodStart: now, PeriodEnd: *u.PeriodEnd}, nil
}

// QuoteSeatIncrease prices added seats (their unit price × count) for the rest
// of the period [start, end) from now, rounded down to a rail minor unit
// (customer-favored).
func QuoteSeatIncrease(added PriceAmount, start, end, now time.Time) (int64, error) {
	if !end.After(start) {
		return 0, ErrTierChangePeriodUnknown
	}
	if added.Micros < 0 {
		return 0, errors.New("prices must be nonnegative")
	}
	from := now
	if from.Before(start) {
		from = start
	}
	return prorate(added, max(end.Sub(from), 0), end.Sub(start), false)
}

// prorate is amount × remaining / period in rail minor units, rounded up
// (ceil) or down, widened back to internal units and capped at amount.
func prorate(amount PriceAmount, remaining, period time.Duration, ceil bool) (int64, error) {
	cur, ok := moneyutil.LookupCurrency(amount.Currency)
	if !ok {
		return 0, fmt.Errorf("money: unknown currency %q", amount.Currency)
	}
	num := new(big.Int).Mul(big.NewInt(amount.Micros), big.NewInt(int64(remaining)))
	den := big.NewInt(int64(period))
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(abs(cur.NativeShift()))), nil)
	if cur.NativeShift() >= 0 {
		den.Mul(den, scale)
	} else {
		num.Mul(num, scale)
	}
	minor, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	if ceil && rem.Sign() > 0 {
		minor.Add(minor, big.NewInt(1))
	}
	if !minor.IsInt64() {
		return 0, errors.New("unused subscription value exceeds int64 precision")
	}
	credit, err := moneyutil.RailMinorToNative(amount.Currency, moneyutil.Cents(minor.Int64()))
	if err != nil {
		return 0, err
	}
	return min(credit, amount.Micros), nil
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// modelBUpgradeOf reads the upgrade inputs from the subscription's current
// period on its current price and seats, and the target price's cycle at
// quantity seats.
func modelBUpgradeOf(sub *models.Subscription, current, target *models.Price, quantity *int) (ModelBUpgrade, error) {
	old, err := seatPriceAmount(current, subscriptions.SeatCount(sub.Quantity))
	if err != nil {
		return ModelBUpgrade{}, err
	}
	next, err := seatPriceAmount(target, subscriptions.SeatCount(quantity))
	if err != nil {
		return ModelBUpgrade{}, err
	}
	u := providerUpgradeOf(sub, current, target)
	u.Old, u.New = old, next
	return u, nil
}

// providerUpgradeOf is a provider-owned subscription's upgrade, which always
// bills one seat.
func providerUpgradeOf(sub *models.Subscription, current, target *models.Price) ModelBUpgrade {
	return ModelBUpgrade{
		Old: PriceAmountOf(current), New: PriceAmountOf(target),
		PeriodStart: sub.CurrentPeriodStartsAt, PeriodEnd: sub.CurrentPeriodEndsAt,
		NewCycleHours: target.RecurringCycleHours(), NewCycleMonths: target.BillingIntervalMonths,
	}
}

// seatPriceAmount is a price for quantity seats.
func seatPriceAmount(p *models.Price, quantity int) (PriceAmount, error) {
	amount := PriceAmountOf(p)
	total, err := subscriptions.Seats(amount.Micros, quantity)
	amount.Micros = total
	return amount, err
}
