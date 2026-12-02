package service

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	identity "github.com/open-rails/openrails/internal/billingidentity"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// limitReader reads the stored tiers and product allowances from the same
// connection as the limit windows.
func (s *Service) limitReader(ctx context.Context, database *db.DB, q *gen.Queries, merchantID, customerID uuid.UUID, now time.Time) (limits.Customer, error) {
	money := s.moneyService().WithDatabase(database)
	levels, err := money.CustomersTrustLevels(ctx, []uuid.UUID{customerID})
	if err != nil {
		return limits.Customer{}, err
	}
	tiers := []string{merchantconfig.DefaultTrustLevel}
	currencies := map[string]string{}
	for _, level := range levels[customerID] {
		if !slices.Contains(tiers, level.TrustLevel) {
			tiers = append(tiers, level.TrustLevel)
		}
		currencies[string(level.Currency)] = level.TrustLevel
	}
	return limits.Customer{Q: q, Events: s.rt.EventStore, MerchantID: merchantID, CustomerID: customerID,
		Tiers: tiers, CurrencyTiers: currencies, Now: now,
		Period: func(ctx context.Context, unit string, at time.Time) (time.Time, time.Time, error) {
			return money.PricingPeriod(ctx, q, merchantID, customerID, unit, at)
		}}, nil
}

// ListCustomerLimits is where the customer stands on every declared limit
// and on balance in each currency it holds one in, by key, in one page.
func (s *Service) ListCustomerLimits(ctx context.Context, customer identity.CustomerID) (billing.ListPage[billing.CustomerLimit], error) {
	var out billing.ListPage[billing.CustomerLimit]
	if customer.IsZero() {
		return out, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return out, err
	}
	database := s.rt.DB
	err = database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		reader, err := s.limitReader(ctx, database, q, mid.UUID(), customer.UUID(), s.now())
		if err != nil {
			return err
		}
		items, err := reader.List(ctx)
		if err != nil {
			return err
		}
		balances, err := s.moneyService().BalanceLimits(ctx, q, customer.UUID())
		if err != nil {
			return err
		}
		out.Items = append(items, balances...)
		slices.SortStableFunc(out.Items, func(a, b billing.CustomerLimit) int {
			return cmp.Or(cmp.Compare(a.Limit, b.Limit), cmp.Compare(a.Unit, b.Unit))
		})
		return nil
	})
	return out, err
}

// ResetCustomerLimit restarts the customer's current calendar window of a
// limit now; reset reports whether this call did, false when its source_id
// replayed an earlier reset.
func (s *Service) ResetCustomerLimit(ctx context.Context, customer identity.CustomerID, params billing.ResetCustomerLimitParams) (out *billing.CustomerLimit, reset bool, err error) {
	if customer.IsZero() {
		return nil, false, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	key := strings.TrimSpace(params.Limit)
	if key == "" {
		return nil, false, apperr.Invalidf("limit is required").WithParam("limit")
	}
	sourceID := strings.TrimSpace(params.SourceID)
	if sourceID == "" || len(sourceID) > 255 {
		return nil, false, apperr.Invalidf("source_id must contain 1 to 255 bytes").WithParam("source_id")
	}
	if reason := strings.TrimSpace(params.Reason); reason == "" || utf8.RuneCountInString(reason) > 500 {
		return nil, false, apperr.Invalidf("reason is required (at most 500 characters)").WithParam("reason")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	var line billing.CustomerLimit
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		reset = false
		q := gen.New(tx)
		def, err := limits.Get(ctx, q, mid.UUID(), key)
		if err != nil {
			var refusal *apperr.Error
			if errors.As(err, &refusal) {
				return refusal.WithParam("limit")
			}
			return err
		}
		if err := db.EnsureCustomerRowQ(ctx, q, mid.UUID(), customer.UUID()); err != nil {
			return err
		}
		// Order resets and captures under the same customer lock.
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{ID: customer.UUID(), MerchantID: mid.UUID()}); err != nil {
			return err
		}
		now := s.now().UTC().Truncate(time.Microsecond)
		reader, err := s.limitReader(ctx, s.rt.DB.NewWithPgxTx(tx), q, mid.UUID(), customer.UUID(), now)
		if err != nil {
			return err
		}
		// A retry answers the current standing without restarting again.
		priorKey, err := q.GetLimitReset(ctx, gen.GetLimitResetParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(), SourceID: sourceID})
		switch {
		case err == nil && priorKey != def.Key:
			return apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused,
				"source_id was already used to reset another limit").WithParam("source_id")
		case err == nil:
			line, err = reader.One(ctx, def)
			return err
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		if !def.Reset.Kind.Calendar() {
			return apperr.Invalidf("limit %q must have a calendar week or month to reset", key).WithParam("limit")
		}
		calendar, err := limits.Locate(def.Reset, nil, limits.Anchors{}, now)
		if err != nil {
			return err
		}
		if err := q.RecordLimitReset(ctx, gen.RecordLimitResetParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(),
			LimitKey: def.Key, WindowStartsAt: now, WindowEndsAt: *calendar.EndsAt, SourceID: sourceID}); err != nil {
			return err
		}
		reset = true
		line, err = reader.One(ctx, def)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return &line, reset, nil
}
