package models

import (
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// SubscriptionItem is one recurring line item on a subscription.
type SubscriptionItem struct {
	MerchantID                    uuid.UUID
	ID                            uuid.UUID
	SubscriptionID                uuid.UUID
	CustomerID                    uuid.UUID
	Position                      int
	IsPrimary                     bool
	ProductID                     uuid.UUID
	PriceID                       *uuid.UUID
	TierGroup                     *string
	Quantity                      *int
	AccessDurationHoursSnapshot   *int
	ProviderAccessDefaultSnapshot bool
	RailItemID                    *string
	PendingPriceID                *uuid.UUID
	PendingQuantity               *int
	PendingRemove                 bool
	PendingEffectiveAt            *time.Time
	PendingAt                     *time.Time
	CreatedAt                     time.Time
	UpdatedAt                     time.Time
	RemovedAt                     *time.Time

	Price            *Price
	Product          *Product
	ScheduledPrice   *Price
	ScheduledProduct *Product
}

// SubscriptionItemFromGen maps a generated DB row to a domain SubscriptionItem.
func SubscriptionItemFromGen(row gen.BillingSubscriptionItem) SubscriptionItem {
	return SubscriptionItem{
		MerchantID:                    row.MerchantID,
		ID:                            row.ID,
		SubscriptionID:                row.SubscriptionID,
		CustomerID:                    row.CustomerID,
		Position:                      int(row.Position),
		IsPrimary:                     row.IsPrimary,
		ProductID:                     row.ProductID,
		PriceID:                       row.PriceID,
		TierGroup:                     row.TierGroup,
		Quantity:                      intPtrFromInt32(row.Quantity),
		AccessDurationHoursSnapshot:   intPtrFromInt32(row.AccessDurationHoursSnapshot),
		ProviderAccessDefaultSnapshot: row.ProviderAccessDefaultSnapshot,
		RailItemID:                    row.RailItemID,
		PendingPriceID:                row.PendingPriceID,
		PendingQuantity:               intPtrFromInt32(row.PendingQuantity),
		PendingRemove:                 row.PendingRemove,
		PendingEffectiveAt:            row.PendingEffectiveAt,
		PendingAt:                     row.PendingAt,
		CreatedAt:                     row.CreatedAt,
		UpdatedAt:                     row.UpdatedAt,
		RemovedAt:                     row.RemovedAt,
	}
}

func intPtrFromInt32(v *int32) *int {
	if v == nil {
		return nil
	}
	n := int(*v)
	return &n
}
