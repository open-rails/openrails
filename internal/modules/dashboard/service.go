package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/metrics"
)

// Service persists per-merchant dashboards. Every read and write uses the
// context's merchant.
type Service struct{ db *db.DB }

// NewService binds dashboard storage to database.
func NewService(database *db.DB) *Service { return &Service{db: database} }

// Get returns the merchant's saved dashboard, or the health overview built
// for its profile when none exists. Nothing is written until the merchant
// saves.
func (s *Service) Get(ctx context.Context) (*Dashboard, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, queryScopeErr
	}

	q := s.db.ReadGen(ctx)
	row, err := q.GetDashboardConfig(ctx, queryMerchant.UUID())
	if errors.Is(err, pgx.ErrNoRows) {
		found, err := q.GetDashboardProfile(ctx, queryMerchant.UUID())
		if err != nil {
			return nil, fmt.Errorf("dashboard: profile probe: %w", err)
		}
		profile := Profile{Subscriptions: found.HasSubscriptions, CardPayments: found.HasCardPayments, Usage: found.HasUsage, Credits: found.HasCredits, Checkouts: found.HasCheckouts, Plans: found.HasPlans}
		basis := billing.AccountingAccrual
		settings, err := merchantconfig.NewStore(s.db).Settings(ctx)
		switch {
		case err == nil:
			basis = settings.Config.AccountingBasis
		case !errors.Is(err, merchantconfig.ErrNoSettings):
			return nil, fmt.Errorf("dashboard: settings: %w", err)
		}
		rows, err := q.ListDashboardProducts(ctx, queryMerchant.UUID())
		if err != nil {
			return nil, fmt.Errorf("dashboard: products: %w", err)
		}
		products := metrics.GroupDashboardProducts(rows)
		return &Dashboard{Widgets: DefaultWidgets(profile, basis, products...), IsDefault: true, Profile: &profile}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dashboard: load config: %w", err)
	}
	var widgets []Widget
	if err := json.Unmarshal(row.Layout, &widgets); err != nil {
		return nil, fmt.Errorf("dashboard: corrupt stored layout: %w", err)
	}
	return &Dashboard{Widgets: widgets, UpdatedAt: &row.UpdatedAt, UpdatedBy: row.UpdatedBy}, nil
}

// Put validates and replaces the merchant's dashboard. Every widget query must
// pass the metrics compiler; errors return widget-indexed and all-at-once.
// When allow is non-nil, it is called for every validated plan before saving.
func (s *Service) Put(ctx context.Context, widgets []Widget, updatedBy string, now time.Time, allow func(*metrics.Plan) error) (*Dashboard, error) {
	zone := time.UTC
	settings, err := merchantconfig.NewStore(s.db).Settings(ctx)
	switch {
	case err == nil:
		zone, err = time.LoadLocation(settings.Config.AccountingTimezone)
		if err != nil {
			return nil, fmt.Errorf("dashboard: accounting timezone: %w", err)
		}
	case !errors.Is(err, merchantconfig.ErrNoSettings):
		return nil, fmt.Errorf("dashboard: settings: %w", err)
	}
	plans, verr := ValidateWidgetsPlans(widgets, now, zone)
	if verr != nil {
		return nil, verr
	}
	if allow != nil {
		for _, plan := range plans {
			if err := allow(plan); err != nil {
				return nil, err
			}
		}
	}
	merchantID, err := merchant.Require(ctx)
	if err != nil {
		return nil, fmt.Errorf("dashboard: no merchant in context: %w", err)
	}
	layout, err := json.Marshal(widgets)
	if err != nil {
		return nil, fmt.Errorf("dashboard: marshal layout: %w", err)
	}
	var by *string
	if updatedBy != "" {
		by = &updatedBy
	}
	row, err := s.db.Gen(ctx).UpsertDashboardConfig(ctx, gen.UpsertDashboardConfigParams{
		MerchantID: merchantID.UUID(),
		Layout:     layout,
		UpdatedBy:  by,
	})
	if err != nil {
		return nil, fmt.Errorf("dashboard: save config: %w", err)
	}
	return &Dashboard{Widgets: widgets, UpdatedAt: &row.UpdatedAt, UpdatedBy: row.UpdatedBy}, nil
}
