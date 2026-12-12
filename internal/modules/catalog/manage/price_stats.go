package manage

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

type priceSubscriberStats struct {
	active  int64
	pastDue int64
	mrr     int64
}

// hydratePriceSubscribers attaches per-price active and past-due subscriber
// counts and monthly-normalized MRR (archived prices included) in one batch
// query.
func (s *Service) hydratePriceSubscribers(ctx context.Context, raws []*models.Price, views []billing.Price, reg currency.Registry) error {
	if len(raws) == 0 || len(views) == 0 {
		return nil
	}
	if len(raws) != len(views) {
		return fmt.Errorf("price subscriber hydration length mismatch: %d models vs %d views", len(raws), len(views))
	}
	dbConn := s.catalogDatabase()
	if dbConn == nil {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	ids := make([]uuid.UUID, 0, len(raws))
	seen := make(map[uuid.UUID]struct{}, len(raws))
	for _, p := range raws {
		if p == nil {
			continue
		}
		if _, dup := seen[p.ID]; dup {
			continue
		}
		seen[p.ID] = struct{}{}
		ids = append(ids, p.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := dbConn.Gen(ctx).SummarizePriceSubscribers(ctx, gen.SummarizePriceSubscribersParams{
		MerchantID: mid.UUID(),
		PriceIds:   ids,
	})
	if err != nil {
		return fmt.Errorf("summarize price subscribers: %w", err)
	}
	byID := make(map[uuid.UUID]priceSubscriberStats, len(rows))
	for _, row := range rows {
		if row.PriceID == nil {
			continue
		}
		byID[*row.PriceID] = priceSubscriberStats{
			active:  models.DerefInt64(row.ActiveSubscribers),
			pastDue: models.DerefInt64(row.PastDueSubscribers),
			mrr:     models.DerefInt64(row.Mrr),
		}
	}
	for i, p := range raws {
		if p == nil {
			continue
		}
		sub, err := buildPriceSubscribers(p, byID[p.ID], reg)
		if err != nil {
			return err
		}
		views[i].Subscribers = sub
	}
	return nil
}

// priceHasRecurringMRR reports whether p is a recurring fixed price in a
// revenue currency (not a merchant unit) that contributes to MRR.
func priceHasRecurringMRR(p *models.Price) bool {
	if p == nil || p.Metered != nil || p.Currency == "" || currency.IsUnitCode(p.Currency) {
		return false
	}
	if m := p.ProviderBillingMonths(); m != nil && *m > 0 {
		return true
	}
	if h := p.ProviderBillingInterval(); h != nil && *h > 0 {
		return true
	}
	return false
}

func buildPriceSubscribers(p *models.Price, stats priceSubscriberStats, reg currency.Registry) (*billing.PriceSubscribers, error) {
	out := &billing.PriceSubscribers{
		Active:  stats.active,
		PastDue: stats.pastDue,
	}
	if priceHasRecurringMRR(p) {
		mrr, err := moneyutil.FormatWire(reg, stats.mrr, p.Currency)
		if err != nil {
			return nil, fmt.Errorf("price %s mrr: %w", p.PublicID, err)
		}
		out.MRR = &mrr
	}
	return out, nil
}
