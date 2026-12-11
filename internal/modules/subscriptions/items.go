package subscriptions

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
)

// LoadSubscriptionItems batch-loads live recurring items for subs along with
// their prices and products in bounded queries (no N+1 per subscription).
func LoadSubscriptionItems(ctx context.Context, d *db.DB, subs []*models.Subscription) error {
	if len(subs) == 0 || d == nil {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	subIDs := make([]uuid.UUID, 0, len(subs))
	seenSub := make(map[uuid.UUID]struct{}, len(subs))
	for _, sub := range subs {
		if sub == nil {
			continue
		}
		if _, ok := seenSub[sub.ID]; !ok {
			seenSub[sub.ID] = struct{}{}
			subIDs = append(subIDs, sub.ID)
		}
	}
	if len(subIDs) == 0 {
		return nil
	}
	q := d.ReadGen(ctx)
	rows, err := q.ListLiveSubscriptionItemsBySubscriptions(ctx, gen.ListLiveSubscriptionItemsBySubscriptionsParams{
		MerchantID:      mid.UUID(),
		SubscriptionIds: subIDs,
	})
	if err != nil {
		return fmt.Errorf("load subscription items: %w", err)
	}
	if len(rows) == 0 {
		for _, sub := range subs {
			if sub != nil {
				sub.Items = nil
			}
		}
		return nil
	}

	priceIDs := make([]uuid.UUID, 0, len(rows))
	seenPrice := map[uuid.UUID]struct{}{}
	productIDs := make([]uuid.UUID, 0, len(rows))
	seenProduct := map[uuid.UUID]struct{}{}
	addPrice := func(id *uuid.UUID) {
		if id == nil {
			return
		}
		if _, ok := seenPrice[*id]; !ok {
			seenPrice[*id] = struct{}{}
			priceIDs = append(priceIDs, *id)
		}
	}
	addProduct := func(id uuid.UUID) {
		if id == uuid.Nil {
			return
		}
		if _, ok := seenProduct[id]; !ok {
			seenProduct[id] = struct{}{}
			productIDs = append(productIDs, id)
		}
	}
	for i := range rows {
		addPrice(rows[i].PriceID)
		addPrice(rows[i].PendingPriceID)
		addProduct(rows[i].ProductID)
	}

	prices := map[uuid.UUID]*models.Price{}
	if len(priceIDs) > 0 {
		priceRows, err := q.ListPricesByIDs(ctx, gen.ListPricesByIDsParams{
			MerchantID: mid.UUID(),
			Ids:        priceIDs,
		})
		if err != nil {
			return fmt.Errorf("load subscription item prices: %w", err)
		}
		for _, pr := range priceRows {
			p, err := models.PriceFromGen(pr)
			if err != nil {
				return err
			}
			prices[p.ID] = p
			addProduct(p.ProductID)
		}
	}

	products := map[uuid.UUID]*models.Product{}
	if len(productIDs) > 0 {
		prodRows, err := q.ListProductsByIDs(ctx, gen.ListProductsByIDsParams{
			MerchantID: mid.UUID(),
			Ids:        productIDs,
		})
		if err != nil {
			return fmt.Errorf("load subscription item products: %w", err)
		}
		for _, pr := range prodRows {
			prod, err := models.ProductFromGen(pr)
			if err != nil {
				return err
			}
			products[prod.ID] = prod
		}
	}

	bySub := make(map[uuid.UUID][]billing.SubscriptionItem, len(subIDs))
	for _, row := range rows {
		var price, scheduledPrice *models.Price
		var scheduledProduct *models.Product
		if row.PriceID != nil {
			price = prices[*row.PriceID]
		}
		if row.PendingPriceID != nil {
			if p := prices[*row.PendingPriceID]; p != nil {
				scheduledPrice = p
				scheduledProduct = products[p.ProductID]
			}
		}
		iv, err := subscriptionItemView(row, price, products[row.ProductID], scheduledPrice, scheduledProduct)
		if err != nil {
			return err
		}
		bySub[row.SubscriptionID] = append(bySub[row.SubscriptionID], iv)
	}
	for _, sub := range subs {
		if sub != nil {
			sub.Items = bySub[sub.ID]
		}
	}
	return nil
}
