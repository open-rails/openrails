package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// ShouldRecoverStart reports whether a provider-stated start should update
// sub.StartedAt. It never accepts a future start (when now is provided), a
// start after sub.EndedAt, or a start later than an existing sub.StartedAt:
// it only fills a missing start or pulls an existing start earlier.
func ShouldRecoverStart(sub *models.Subscription, start *time.Time, now ...time.Time) bool {
	if sub == nil || start == nil || start.IsZero() {
		return false
	}
	for _, at := range now {
		if !at.IsZero() && start.After(at) {
			return false
		}
	}
	if sub.EndedAt != nil && start.After(*sub.EndedAt) {
		return false
	}
	if sub.StartedAt == nil {
		return true
	}
	return start.Before(*sub.StartedAt)
}

// FillSubscriptionUnknowns sets a subscription's price where no source
// recorded it, and its start where no provider read has settled it yet or
// where none is recorded or the evidence put it later, as its provider's
// record states them, in d's transaction, and restates its MRR history from
// its start. A price of another product, or OpenRails' own, is refused with
// the reason; a start after a paid bill of it is not its start and is left.
func FillSubscriptionUnknowns(ctx context.Context, d *db.DB, id uuid.UUID, price *models.Price, start *time.Time, now time.Time, clock clockwork.Clock) (string, error) {
	if mid, merr := merchant.Require(ctx); merr == nil {
		if pre, perr := d.Gen(ctx).GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: id}); perr == nil && pre.CustomerID != uuid.Nil {
			if _, lerr := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: pre.CustomerID}); lerr != nil && !errors.Is(lerr, pgx.ErrNoRows) {
				return "", lerr
			}
		}
	}
	sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, id)
	if err != nil {
		return "", err
	}
	q := d.Gen(ctx)
	changed := false
	if price != nil && sub.PriceID == uuid.Nil {
		switch {
		case price.ProductID != sub.ProductID:
			return fmt.Sprintf("price %s is of another product than the subscription grants", price.PublicID), nil
		case !price.ProviderOwned:
			return fmt.Sprintf("price %s is OpenRails' own; a provider-run subscription bills a provider price", price.PublicID), nil
		}
		if clock == nil {
			clock = clockwork.NewFakeClockAt(now)
		}
		if err := subscriptions.AdoptProviderPrice(ctx, d, sub, price, now, clock); err != nil {
			return "", fmt.Errorf("adopt the price: %w", err)
		}
		changed = true
	}
	if ShouldRecoverStart(sub, start, now) {
		n, err := subscriptionlog.RecoverStart(ctx, q, subscriptionlog.By(ctx, ""), gen.RecoverSubscriptionStartParams{MerchantID: sub.MerchantID, ID: sub.ID, StartedAt: start.UTC(), Now: now})
		if err != nil {
			return "", err
		}
		changed = changed || len(n) > 0
	}
	if changed && (sub.PriceID != uuid.Nil || price != nil) {
		return "", mrrhistory.RebuildSubscriptionsMRR(ctx, q, sub.MerchantID, []uuid.UUID{sub.ID}, now)
	}
	return "", nil
}

// unmappedPlanReason is why a subscription billed on a plan of its PSP that
// maps to no price is not placed: one reason per (PSP, plan), so the plan's
// subscriptions are counted together (import.plan.unmapped).
// UnmappedPlanReason formats the standard reason for an unmapped provider plan.
func UnmappedPlanReason(plan string, psp uuid.UUID) string {
	return unmappedPlanReason(plan, psp)
}

func unmappedPlanReason(plan string, psp uuid.UUID) string {
	return fmt.Sprintf("the provider's plan %s maps to no price of PSP %s: map it", plan, billing.PSPID(psp))
}

// providerPrice is the price the provider's record of a subscription bills:
// the PSP's provider price bound to its plan, when the record bills that
// price's amount for the subscription's product; the reason when it does
// not.
// ProviderPrice resolves the local price matching terms for sub.
func ProviderPrice(ctx context.Context, q *gen.Queries, sub *models.Subscription, terms *RemoteSubscription) (*models.Price, string, error) {
	return providerPrice(ctx, q, sub, terms)
}

func providerPrice(ctx context.Context, q *gen.Queries, sub *models.Subscription, terms *RemoteSubscription) (*models.Price, string, error) {
	plan := strings.TrimSpace(terms.PlanID)
	if plan == "" {
		return nil, "the provider's record names no plan", nil
	}
	row, err := q.GetPriceByNMIPlan(ctx, gen.GetPriceByNMIPlanParams{MerchantID: sub.MerchantID, PspID: sub.PspID, Rail: string(sub.Rail), PlanID: plan})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, unmappedPlanReason(plan, sub.PspID), nil
	} else if err != nil {
		return nil, "", err
	}
	price, err := models.PriceFromGen(row)
	if err != nil {
		return nil, "", err
	}
	billed, stated := terms.AmountCents, terms.Currency != ""
	if !stated && terms.Amount != "" {
		minor, err := moneyutil.DecimalToRailMinor(price.Currency, terms.Amount)
		billed, stated = int64(minor), err == nil && minor > 0
	} else if stated && !strings.EqualFold(terms.Currency, price.Currency) {
		stated = false
	}
	if !stated {
		return nil, fmt.Sprintf("the provider's record states no amount in %s", price.Currency), nil
	}
	if native, err := moneyutil.RailMinorToNative(price.Currency, moneyutil.Cents(billed)); err != nil || native != price.Amount {
		return nil, fmt.Sprintf("the provider bills %s on plan %s, whose price %s is %s", moneyutil.FormatAmount(native, price.Currency), plan, price.PublicID, moneyutil.FormatAmount(price.Amount, price.Currency)), nil
	}
	return price, "", nil
}
