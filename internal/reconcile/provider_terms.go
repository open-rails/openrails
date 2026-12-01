package reconcile

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// WriteProviderTerms records the terms a read of the provider states for a
// subscription: what it charges each cycle for all seats, and the cycle. A
// rail whose record names no currency (NMI) is read in priceCurrency.
// Nothing is written unless both a charge and one cycle are stated; the same
// terms write nothing. It reports whether the terms changed.
func WriteProviderTerms(ctx context.Context, q *gen.Queries, merchant, subscription uuid.UUID, r RemoteSubscription, priceCurrency string, now time.Time) (bool, error) {
	if (r.IntervalMonths > 0) == (r.IntervalDays > 0) || r.IntervalMonths < 0 || r.IntervalDays < 0 ||
		r.IntervalMonths > math.MaxInt32 || r.IntervalDays > math.MaxInt32/24 {
		return false, nil
	}
	var (
		currency string
		minor    moneyutil.Cents
		err      error
	)
	switch {
	case r.Currency != "" && r.AmountCents > 0:
		currency, minor = moneyutil.NormalizeCurrency(r.Currency), moneyutil.Cents(r.AmountCents)
	case strings.TrimSpace(r.Amount) != "" && priceCurrency != "":
		currency = moneyutil.NormalizeCurrency(priceCurrency)
		if minor, err = moneyutil.DecimalToRailMinor(currency, strings.TrimSpace(r.Amount)); err != nil {
			return false, nil
		}
	default:
		return false, nil
	}
	amount, err := moneyutil.RailMinorToNative(currency, minor)
	if err != nil || amount < 0 {
		return false, nil
	}
	arg := gen.SetSubscriptionProviderTermsParams{Amount: amount, Currency: currency, Now: now.UTC(), MerchantID: merchant, ID: subscription}
	if r.IntervalMonths > 0 {
		months := int32(r.IntervalMonths) // #nosec G115 -- bounded above
		arg.IntervalMonths = &months
	} else {
		hours := int32(r.IntervalDays * 24) // #nosec G115 -- bounded above
		arg.IntervalHours = &hours
	}
	n, err := subscriptionlog.Write(ctx, q, arg.MerchantID, []uuid.UUID{arg.ID}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.SetSubscriptionProviderTerms(ctx, arg)
	})
	return len(n) > 0, err
}
