package subscriptions

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
)

// LoadProviderTerms sets each subscription's ProviderTerms at now: the
// version of its provider schedule in force then, while it bills the
// subscription's price.
func LoadProviderTerms(ctx context.Context, d *db.DB, subs []*models.Subscription, now time.Time) error {
	ids := make([]uuid.UUID, 0, len(subs))
	for _, sub := range subs {
		if sub != nil {
			ids = append(ids, sub.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	rows, err := d.Gen(ctx).ListCurrentProviderTerms(ctx, gen.ListCurrentProviderTermsParams{MerchantID: mid.UUID(), SubscriptionIds: ids, At: now})
	if err != nil {
		return err
	}
	terms := make(map[uuid.UUID]*models.ProviderTerms, len(rows))
	for _, r := range rows {
		terms[r.SubscriptionID] = &models.ProviderTerms{Amount: r.Amount, Currency: r.Currency,
			IntervalMonths: models.DerefIntPtr(nonZero(r.CadenceMonths)), IntervalHours: models.DerefIntPtr(nonZero(r.CadenceHours))}
	}
	for _, sub := range subs {
		if sub != nil {
			sub.ProviderTerms = terms[sub.ID]
		}
	}
	return nil
}

func nonZero(v int32) *int32 {
	if v == 0 {
		return nil
	}
	return &v
}
