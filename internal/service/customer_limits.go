package service

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	identity "github.com/open-rails/openrails/internal/billingidentity"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/retention"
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

// ResetCustomerLimit renews the customer's allowance for the remainder of
// its current calendar period.
func (s *Service) ResetCustomerLimit(ctx context.Context, customer identity.CustomerID, params billing.ResetCustomerLimitParams) (*billing.CustomerLimit, error) {
	if customer.IsZero() {
		return nil, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	key := strings.TrimSpace(params.Limit)
	if key == "" {
		return nil, apperr.Invalidf("limit is required").WithParam("limit")
	}
	sourceID := strings.TrimSpace(params.SourceID)
	if sourceID == "" || len(sourceID) > 255 {
		return nil, apperr.Invalidf("source_id must contain 1 to 255 bytes").WithParam("source_id")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var out billing.CustomerLimit
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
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
		// A retry returns the current standing without opening a new boundary.
		priorKey, err := q.GetLimitReset(ctx, gen.GetLimitResetParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(),
			SourceID: sourceID, Since: now.Add(-retention.LimitResets)})
		switch {
		case err == nil && priorKey != def.Key:
			return apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused,
				"source_id was already used to reset another limit").WithParam("source_id")
		case err == nil:
			out, err = reader.One(ctx, def)
			return err
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		if !def.Reset.Kind.Calendar() {
			return apperr.Invalidf("limit %q must have a calendar week or month to reset", key).WithParam("limit")
		}
		if err := q.RecordLimitReset(ctx, gen.RecordLimitResetParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(),
			SourceID: sourceID, LimitKey: def.Key, ResetAt: now}); err != nil {
			return err
		}
		out, err = reader.One(ctx, def)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
