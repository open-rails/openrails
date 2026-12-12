package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// ProviderSubscriptionItem is one verified recurring item read from a provider
// (Stripe) to mirror onto billing.subscription_items.
type ProviderSubscriptionItem struct {
	RailItemID string
	Price      *models.Price
	Product    *models.Product
	Quantity   *int
}

// ProviderStripeItemMutation describes a confirmed outbound Stripe subscription
// item mutation to converge locally inside a locked transaction.
type ProviderStripeItemMutation struct {
	Action       string // ItemMutationAdd | ItemMutationUpdate | "remove"
	ItemID       uuid.UUID
	RailItemID   string
	Price        *models.Price
	Product      *models.Product
	Quantity     *int
	RevokeAccess bool
	Reason       string
	Staff        *StaffChange
}

// SyncProviderItemsTx converges all live recurring items of a provider-owned
// Stripe subscription inside the caller's locked subscription transaction.
// items[0] must be the deterministically selected primary item.
func SyncProviderItemsTx(
	ctx context.Context,
	txDB *db.DB,
	lc *SubscriptionLifecycleService,
	sub *models.Subscription,
	items []ProviderSubscriptionItem,
	allowPrimaryPriceMove bool,
	now time.Time,
) error {
	if err := requireTx(txDB); err != nil {
		return err
	}
	if lc == nil || sub == nil {
		return errors.New("provider item sync requires lifecycle service and locked subscription")
	}
	if len(items) == 0 {
		return nil
	}
	if len(items) > billing.MaxSubscriptionItems {
		return ErrSubscriptionItemLimitExceeded
	}
	now = now.UTC()
	q := txDB.Gen(ctx)
	ent := lc.newLifecycleEntitlementService(txDB)
	by := history.FromContext(ctx)
	who := mrrhistory.Who{Origin: by.Origin, Actor: by.Actor, Reason: "provider_sync"}
	decision := "provider_sync"

	liveItems, err := q.ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
	})
	if err != nil {
		return fmt.Errorf("sync provider items: list live items: %w", err)
	}

	var primaryRow *gen.BillingSubscriptionItem
	var existingAddons []gen.BillingSubscriptionItem
	for i := range liveItems {
		if liveItems[i].IsPrimary {
			cp := liveItems[i]
			primaryRow = &cp
		} else {
			existingAddons = append(existingAddons, liveItems[i])
		}
	}

	primary := items[0]
	if primary.Price == nil || primary.Product == nil {
		return errors.New("sync provider items: primary item requires resolved price and product")
	}
	primaryRailID := normalizeOptionalRef(primary.RailItemID)

	if primaryRow == nil {
		var subPriceID *uuid.UUID
		if sub.PriceID != uuid.Nil {
			pid := sub.PriceID
			subPriceID = &pid
		}
		ensured, err := q.UpsertPrimarySubscriptionItem(ctx, gen.UpsertPrimarySubscriptionItemParams{
			MerchantID:                    sub.MerchantID,
			SubscriptionID:                sub.ID,
			CustomerID:                    sub.CustomerID,
			ProductID:                     sub.ProductID,
			PriceID:                       subPriceID,
			TierGroup:                     primary.Product.TierGroup,
			Quantity:                      nil,
			AccessDurationHoursSnapshot:   models.IntPtrTo32(sub.AccessDurationHoursSnapshot),
			ProviderAccessDefaultSnapshot: sub.ProviderAccessDefaultSnapshot,
			CreatedAt:                     sub.CreatedAt,
			UpdatedAt:                     now,
		})
		if err != nil {
			return fmt.Errorf("sync provider items: ensure primary item: %w", err)
		}
		primaryRow = &ensured
	}

	changed := false
	canMirrorPrimary := primary.Price.ID == sub.PriceID || allowPrimaryPriceMove

	// Detect whether items[0] is actually an existing live add-on (for example,
	// Stripe deleted the former primary item si_1 leaving add-on si_2 as items[0]).
	item0MatchesExistingAddon := false
	for _, ex := range existingAddons {
		if (ex.RailItemID != nil && primaryRailID != nil && *ex.RailItemID == *primaryRailID) ||
			(ex.RailItemID == nil && ex.ProductID == primary.Product.ID) {
			item0MatchesExistingAddon = true
			break
		}
	}

	// When a primary price move is NOT allowed and items[0] belongs to an
	// existing add-on, keep the local primary item untouched AND match ALL
	// incoming Stripe items against existingAddons so si_2 is NEVER dropped
	// or revoked.
	incomingAddons := items[1:]
	if !canMirrorPrimary && item0MatchesExistingAddon {
		incomingAddons = items
	}

	// 1. Match incoming non-primary items against existing live add-ons BEFORE
	// any database mutations so we can free rail_item_id/product_id/tier_group
	// uniqueness slots cleanly.
	matchedExisting := map[uuid.UUID]int{} // existing item ID -> index in incomingAddons
	matchedIncoming := map[int]gen.BillingSubscriptionItem{}

	// First pass: exact rail_item_id match.
	for idx, inc := range incomingAddons {
		if inc.RailItemID == "" {
			continue
		}
		for _, ex := range existingAddons {
			if _, taken := matchedExisting[ex.ID]; taken {
				continue
			}
			if ex.RailItemID != nil && *ex.RailItemID == inc.RailItemID {
				matchedExisting[ex.ID] = idx
				matchedIncoming[idx] = ex
				break
			}
		}
	}
	// Second pass: product match for existing items with no rail_item_id yet.
	for idx, inc := range incomingAddons {
		if _, ok := matchedIncoming[idx]; ok || inc.Product == nil {
			continue
		}
		for _, ex := range existingAddons {
			if _, taken := matchedExisting[ex.ID]; taken {
				continue
			}
			if ex.RailItemID == nil && ex.ProductID == inc.Product.ID {
				matchedExisting[ex.ID] = idx
				matchedIncoming[idx] = ex
				break
			}
		}
	}

	// Track all products that will be live after this sync (to avoid revoking
	// access for an add-on promoted to primary or swapped onto another slot).
	incomingProducts := map[uuid.UUID]bool{}
	if canMirrorPrimary {
		incomingProducts[primary.Product.ID] = true
	} else {
		incomingProducts[primaryRow.ProductID] = true
	}
	for _, inc := range incomingAddons {
		if inc.Product != nil {
			incomingProducts[inc.Product.ID] = true
		}
	}

	// Identify surviving add-ons whose target product/tier_group/rail_item_id
	// would transiently collide with another surviving row (or with primary's
	// new target) during in-place UPDATE. Soft-removing them up front and
	// re-inserting in Step 4 avoids any 23505 violation cleanly.
	collidingExisting := map[uuid.UUID]bool{}
	for _, ex := range existingAddons {
		idx, matched := matchedExisting[ex.ID]
		if !matched {
			continue
		}
		inc := incomingAddons[idx]
		if inc.Product == nil {
			continue
		}
		// Check collision with primary's target product/tier_group/rail_item_id.
		if canMirrorPrimary {
			if ex.ProductID == primary.Product.ID ||
				(ex.TierGroup != nil && primary.Product.TierGroup != nil && *ex.TierGroup == *primary.Product.TierGroup) ||
				(ex.RailItemID != nil && primaryRailID != nil && *ex.RailItemID == *primaryRailID) {
				collidingExisting[ex.ID] = true
				continue
			}
		}
		// Check if updating ex changes product/tier_group/rail_item_id into a slot
		// currently held by primaryRow or another matched existing add-on.
		incRail := normalizeOptionalRef(inc.RailItemID)
		if ex.ProductID != inc.Product.ID || !sameOptionalStr(ex.TierGroup, inc.Product.TierGroup) || models.DerefStr(ex.RailItemID) != models.DerefStr(incRail) {
			if primaryRow.ProductID == inc.Product.ID ||
				(primaryRow.TierGroup != nil && inc.Product.TierGroup != nil && *primaryRow.TierGroup == *inc.Product.TierGroup) ||
				(primaryRow.RailItemID != nil && incRail != nil && *primaryRow.RailItemID == *incRail) {
				collidingExisting[ex.ID] = true
				continue
			}
			for _, other := range existingAddons {
				if other.ID == ex.ID {
					continue
				}
				if _, otherMatched := matchedExisting[other.ID]; !otherMatched {
					continue
				}
				if other.ProductID == inc.Product.ID ||
					(other.TierGroup != nil && inc.Product.TierGroup != nil && *other.TierGroup == *inc.Product.TierGroup) ||
					(other.RailItemID != nil && incRail != nil && *other.RailItemID == *incRail) {
					collidingExisting[ex.ID] = true
					collidingExisting[other.ID] = true
				}
			}
		}
	}
	for exID := range collidingExisting {
		if idx, ok := matchedExisting[exID]; ok {
			delete(matchedIncoming, idx)
			delete(matchedExisting, exID)
		}
	}

	// 2. Soft-remove unmatched (dropped OR promoted-to-primary) and colliding
	// non-primary items BEFORE primary adoption/update so rail_item_id,
	// product_id, and tier_group uniqueness slots are free.
	promotedAddon := false
	for _, ex := range existingAddons {
		if _, stillPresent := matchedExisting[ex.ID]; stillPresent {
			continue
		}
		if _, err := q.RemoveSubscriptionItem(ctx, gen.RemoveSubscriptionItemParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			ID:             ex.ID,
			Now:            now,
		}); err != nil {
			return fmt.Errorf("sync provider items: remove dropped item %s: %w", ex.ID, err)
		}
		isPromoted := canMirrorPrimary && (ex.ProductID == primary.Product.ID ||
			(ex.RailItemID != nil && primaryRailID != nil && *ex.RailItemID == *primaryRailID))
		if isPromoted {
			promotedAddon = true
		}
		if !incomingProducts[ex.ProductID] {
			if err := revokeItemAccessAsOf(ctx, ent, sub, ex.ProductID, now, models.AccessRevokeAdmin, true); err != nil {
				return fmt.Errorf("sync provider items: revoke dropped item access %s: %w", ex.ID, err)
			}
		}
		reason := "removed at stripe"
		if isPromoted {
			reason = "promoted to primary at stripe"
		} else if collidingExisting[ex.ID] {
			reason = "reassigned at stripe"
		}
		if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
			MerchantID:         sub.MerchantID,
			SubscriptionID:     sub.ID,
			SubscriptionItemID: ex.ID,
			Kind:               "item_removed",
			OccurredAt:         now,
			Decision:           &decision,
			Origin:             optional(by.Origin),
			Actor:              optional(by.Actor),
			Executor:           optional(by.Executor),
			OperationID:        by.OperationID,
			FromPriceID:        ex.PriceID,
			Reason:             optional(reason),
		}); err != nil {
			return fmt.Errorf("sync provider items: record dropped item change %s: %w", ex.ID, err)
		}
		changed = true
	}

	// 3. Primary item sync: price moves stay gated by allowPrimaryPriceMove so
	// an unpaid portal upgrade never unlocks a higher tier early.
	oldPrimaryProductID := primaryRow.ProductID
	oldPrimaryQty := models.DerefIntPtr(primaryRow.Quantity)
	if primary.Price.ID != sub.PriceID && allowPrimaryPriceMove {
		if err := AdoptProviderPrice(ctx, txDB, sub, primary.Price, now, lc.Clock()); err != nil {
			return fmt.Errorf("sync provider items: adopt primary price: %w", err)
		}
		reloaded, err := q.GetPrimarySubscriptionItem(ctx, gen.GetPrimarySubscriptionItemParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
		})
		if err != nil {
			return fmt.Errorf("sync provider items: reload primary item: %w", err)
		}
		primaryRow = &reloaded
		changed = true
	}

	if canMirrorPrimary {
		oldRailID := models.DerefStr(primaryRow.RailItemID)
		newRailID := models.DerefStr(primaryRailID)
		primaryProductChanged := oldPrimaryProductID != primary.Product.ID
		seatsChanged := !SameQuantity(oldPrimaryQty, primary.Quantity)
		if oldRailID != newRailID || seatsChanged || primaryProductChanged || !sameOptionalStr(primaryRow.TierGroup, primary.Product.TierGroup) ||
			primaryRow.PriceID == nil || *primaryRow.PriceID != primary.Price.ID {
			pid := primary.Price.ID
			updated, err := q.UpdateSubscriptionItem(ctx, gen.UpdateSubscriptionItemParams{
				MerchantID:                    sub.MerchantID,
				SubscriptionID:                sub.ID,
				ID:                            primaryRow.ID,
				ProductID:                     primary.Product.ID,
				PriceID:                       &pid,
				TierGroup:                     primary.Product.TierGroup,
				Quantity:                      models.IntPtrTo32(primary.Quantity),
				AccessDurationHoursSnapshot:   models.IntPtrTo32(primary.Price.AccessDurationHours),
				ProviderAccessDefaultSnapshot: primary.Price.ProviderAccessDefault,
				RailItemID:                    primaryRailID,
				UpdatedAt:                     now,
			})
			if err != nil {
				return fmt.Errorf("sync provider items: update primary item: %w", mapSubscriptionItemConstraintError(err))
			}
			primaryRow = &updated
			changed = true
			if sub.Status == models.StatusActive && sub.CurrentPeriodEndsAt != nil {
				start := midCycleAccessStart(sub, now)
				if primaryProductChanged && !incomingProducts[oldPrimaryProductID] && promotedAddon {
					if err := revokeItemAccessAsOf(ctx, ent, sub, oldPrimaryProductID, start, models.AccessRevokeAdmin, true); err != nil {
						return fmt.Errorf("sync provider items: revoke replaced primary access: %w", err)
					}
				}
				if !primaryProductChanged && seatsChanged {
					if err := revokeItemAccessAsOf(ctx, ent, sub, primaryRow.ProductID, start, models.AccessRevokeSuperseded, true); err != nil {
						return fmt.Errorf("sync provider items: resize primary access: %w", err)
					}
					if _, err := ent.PushAccess(ctx, itemAccessForPeriod(sub, *primaryRow, start, sub.CurrentPeriodEndsAt)); err != nil {
						return fmt.Errorf("sync provider items: grant resized primary access: %w", err)
					}
				}
			}
		}
	} else if primaryRow.RailItemID == nil && primaryRailID != nil && !item0MatchesExistingAddon {
		// Unpaid primary price move: keep the paid local price/product intact,
		// only stamp the Stripe item ID if it was previously absent and does
		// not belong to an existing add-on.
		if _, err := q.UpdateSubscriptionItem(ctx, gen.UpdateSubscriptionItemParams{
			MerchantID:                    sub.MerchantID,
			SubscriptionID:                sub.ID,
			ID:                            primaryRow.ID,
			ProductID:                     primaryRow.ProductID,
			PriceID:                       primaryRow.PriceID,
			TierGroup:                     primaryRow.TierGroup,
			Quantity:                      primaryRow.Quantity,
			AccessDurationHoursSnapshot:   primaryRow.AccessDurationHoursSnapshot,
			ProviderAccessDefaultSnapshot: primaryRow.ProviderAccessDefaultSnapshot,
			RailItemID:                    primaryRailID,
			UpdatedAt:                     now,
		}); err != nil {
			return fmt.Errorf("sync provider items: stamp primary rail item id: %w", err)
		}
	}

	// Reload remaining live items for stable position allocation.
	currentLive, err := q.ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
	})
	if err != nil {
		return fmt.Errorf("sync provider items: reload live items: %w", err)
	}

	// 4. Upsert incoming non-primary items.
	for idx, inc := range incomingAddons {
		if inc.Price == nil || inc.Product == nil {
			return errors.New("sync provider items: non-primary item requires resolved price and product")
		}
		railID := normalizeOptionalRef(inc.RailItemID)
		priceID := inc.Price.ID
		if ex, ok := matchedIncoming[idx]; ok {
			oldQty := models.DerefIntPtr(ex.Quantity)
			priceChanged := ex.PriceID == nil || *ex.PriceID != priceID
			productChanged := ex.ProductID != inc.Product.ID
			seatsChanged := !SameQuantity(oldQty, inc.Quantity)
			railChanged := models.DerefStr(ex.RailItemID) != models.DerefStr(railID)
			tierChanged := !sameOptionalStr(ex.TierGroup, inc.Product.TierGroup)
			accessChanged := !SameQuantity(models.DerefIntPtr(ex.AccessDurationHoursSnapshot), inc.Price.AccessDurationHours) ||
				ex.ProviderAccessDefaultSnapshot != inc.Price.ProviderAccessDefault
			if !priceChanged && !productChanged && !seatsChanged && !railChanged && !tierChanged && !accessChanged {
				continue
			}
			saved, err := q.UpdateSubscriptionItem(ctx, gen.UpdateSubscriptionItemParams{
				MerchantID:                    sub.MerchantID,
				SubscriptionID:                sub.ID,
				ID:                            ex.ID,
				ProductID:                     inc.Product.ID,
				PriceID:                       &priceID,
				TierGroup:                     inc.Product.TierGroup,
				Quantity:                      models.IntPtrTo32(inc.Quantity),
				AccessDurationHoursSnapshot:   models.IntPtrTo32(inc.Price.AccessDurationHours),
				ProviderAccessDefaultSnapshot: inc.Price.ProviderAccessDefault,
				RailItemID:                    railID,
				UpdatedAt:                     now,
			})
			if err != nil {
				return fmt.Errorf("sync provider items: update item %s: %w", ex.ID, mapSubscriptionItemConstraintError(err))
			}
			if (productChanged || seatsChanged) && sub.Status == models.StatusActive && sub.CurrentPeriodEndsAt != nil {
				start := midCycleAccessStart(sub, now)
				if !incomingProducts[ex.ProductID] || !productChanged {
					if err := revokeItemAccessAsOf(ctx, ent, sub, ex.ProductID, start, models.AccessRevokeSuperseded, true); err != nil {
						return fmt.Errorf("sync provider items: revoke old item access %s: %w", ex.ID, err)
					}
				}
				if productChanged {
					if err := revokeItemAccessAsOf(ctx, ent, sub, saved.ProductID, start, models.AccessRevokeSuperseded, true); err != nil {
						return fmt.Errorf("sync provider items: clear target item access %s: %w", ex.ID, err)
					}
				}
				if _, err := ent.PushAccess(ctx, itemAccessForPeriod(sub, saved, start, sub.CurrentPeriodEndsAt)); err != nil {
					return fmt.Errorf("sync provider items: grant updated item access %s: %w", saved.ID, err)
				}
			}
			if priceChanged || productChanged || seatsChanged {
				if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
					MerchantID:         sub.MerchantID,
					SubscriptionID:     sub.ID,
					SubscriptionItemID: saved.ID,
					Kind:               "item_updated",
					OccurredAt:         now,
					Decision:           &decision,
					Origin:             optional(by.Origin),
					Actor:              optional(by.Actor),
					Executor:           optional(by.Executor),
					OperationID:        by.OperationID,
					FromPriceID:        ex.PriceID,
					ToPriceID:          &priceID,
					ToQuantity:         models.IntPtrTo32(inc.Quantity),
					Reason:             optional("updated at stripe"),
				}); err != nil {
					return fmt.Errorf("sync provider items: record item_updated change %s: %w", saved.ID, err)
				}
			}
			changed = true
			continue
		}

		// New add-on item from Stripe (or re-inserted after slot collision).
		if len(currentLive) >= billing.MaxSubscriptionItems {
			return ErrSubscriptionItemLimitExceeded
		}
		pos, err := nextItemPosition(currentLive)
		if err != nil {
			return err
		}
		saved, err := q.CreateSubscriptionItem(ctx, gen.CreateSubscriptionItemParams{
			MerchantID:                    sub.MerchantID,
			ID:                            uuidutil.NewV7(),
			SubscriptionID:                sub.ID,
			CustomerID:                    sub.CustomerID,
			Position:                      int32(pos), // #nosec G115 -- bounded 1..99
			IsPrimary:                     false,
			ProductID:                     inc.Product.ID,
			PriceID:                       &priceID,
			TierGroup:                     inc.Product.TierGroup,
			Quantity:                      models.IntPtrTo32(inc.Quantity),
			AccessDurationHoursSnapshot:   models.IntPtrTo32(inc.Price.AccessDurationHours),
			ProviderAccessDefaultSnapshot: inc.Price.ProviderAccessDefault,
			RailItemID:                    railID,
			CreatedAt:                     now,
			UpdatedAt:                     now,
		})
		if err != nil {
			return fmt.Errorf("sync provider items: create item: %w", mapSubscriptionItemConstraintError(err))
		}
		currentLive = append(currentLive, saved)
		if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
			MerchantID:         sub.MerchantID,
			SubscriptionID:     sub.ID,
			SubscriptionItemID: saved.ID,
			Kind:               "item_added",
			OccurredAt:         now,
			Decision:           &decision,
			Origin:             optional(by.Origin),
			Actor:              optional(by.Actor),
			Executor:           optional(by.Executor),
			OperationID:        by.OperationID,
			ToPriceID:          &priceID,
			ToQuantity:         models.IntPtrTo32(inc.Quantity),
			Reason:             optional("added at stripe"),
		}); err != nil {
			return fmt.Errorf("sync provider items: record item_added change %s: %w", saved.ID, err)
		}
		changed = true
	}

	// 5. Ensure product_access is granted for ALL live items matching the
	// subscription's current paid period bounds and each item's quantity,
	// without creating duplicate overlapping windows.
	if sub.Status == models.StatusActive && sub.CurrentPeriodEndsAt != nil {
		finalLive, err := q.ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
		})
		if err != nil {
			return fmt.Errorf("sync provider items: list final live items: %w", err)
		}
		initialCreation := sub.CreatedAt.UTC().Equal(now)
		for _, item := range finalLive {
			covered, qtyMatches, err := hasCoveringLiveItemAccess(ctx, q, sub, item, now)
			if err != nil {
				return fmt.Errorf("sync provider items: check access for item %s: %w", item.ID, err)
			}
			if covered && qtyMatches {
				continue
			}
			start := midCycleAccessStart(sub, now)
			if initialCreation {
				start = providerAccessStart(sub, now)
			}
			if covered && !qtyMatches {
				if err := revokeItemAccessAsOf(ctx, ent, sub, item.ProductID, start, models.AccessRevokeSuperseded, true); err != nil {
					return fmt.Errorf("sync provider items: resize item access %s: %w", item.ID, err)
				}
			}
			if _, err := ent.PushAccess(ctx, itemAccessForPeriod(sub, item, start, sub.CurrentPeriodEndsAt)); err != nil {
				return fmt.Errorf("sync provider items: grant access for item %s: %w", item.ID, err)
			}
		}
		if err := ent.RecomputeCustomerAccess(ctx, sub.CustomerID); err != nil {
			return fmt.Errorf("sync provider items: recompute access: %w", err)
		}
	}

	// 6. Record item-level MRR so combined and per-product MRR reflect all items.
	if changed {
		subRow, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{
			MerchantID: sub.MerchantID,
			ID:         sub.ID,
		})
		if err != nil {
			return fmt.Errorf("sync provider items: reload subscription for MRR: %w", err)
		}
		if err := mrrhistory.RecordItems(ctx, q, &subRow, now, who); err != nil {
			return fmt.Errorf("sync provider items: record item MRR: %w", err)
		}
	}

	return nil
}

// ApplyProviderStripeItemMutationTx converges a single confirmed outbound
// Stripe subscription item add/update/remove locally in the caller's locked
// transaction. Idempotent across verifier/retry replays.
func (s *SubscriptionLifecycleService) ApplyProviderStripeItemMutationTx(
	ctx context.Context,
	txDB *db.DB,
	sub *models.Subscription,
	mut ProviderStripeItemMutation,
	now time.Time,
) (gen.BillingSubscriptionItem, error) {
	var zero gen.BillingSubscriptionItem
	if err := requireTx(txDB); err != nil {
		return zero, err
	}
	if sub == nil || !ProviderStripeMultiItemSupported(sub) {
		return zero, ErrSubscriptionMultiItemUnsupported
	}
	now = now.UTC()
	q := txDB.Gen(ctx)
	ent := s.newLifecycleEntitlementService(txDB)
	by := history.FromContext(ctx)
	who := mrrhistory.Who{Origin: by.Origin, Actor: by.Actor, Reason: strings.TrimSpace(mut.Reason)}
	if mut.Staff != nil {
		if mut.Staff.Invoker != "" {
			who.Actor = mut.Staff.Invoker
		}
		if mut.Staff.Reason != "" {
			who.Reason = mut.Staff.Reason
		}
	}
	railID := normalizeOptionalRef(mut.RailItemID)

	var saved gen.BillingSubscriptionItem

	switch mut.Action {
	case ItemMutationAdd:
		if mut.Price == nil || mut.Product == nil || railID == nil {
			return zero, errors.New("provider stripe add requires price, product, and rail_item_id")
		}
		// Idempotent replay: item already created by an earlier execution or webhook converge.
		liveItems, err := q.ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
		})
		if err != nil {
			return zero, err
		}
		for _, it := range liveItems {
			if it.ID == mut.ItemID || (it.RailItemID != nil && *it.RailItemID == *railID) {
				return it, nil
			}
		}
		if len(liveItems) >= billing.MaxSubscriptionItems {
			return zero, ErrSubscriptionItemLimitExceeded
		}
		pos, err := nextItemPosition(liveItems)
		if err != nil {
			return zero, err
		}
		priceID := mut.Price.ID
		itemID := mut.ItemID
		if itemID == uuid.Nil {
			itemID = uuidutil.NewV7()
		}
		saved, err = q.CreateSubscriptionItem(ctx, gen.CreateSubscriptionItemParams{
			MerchantID:                    sub.MerchantID,
			ID:                            itemID,
			SubscriptionID:                sub.ID,
			CustomerID:                    sub.CustomerID,
			Position:                      int32(pos), // #nosec G115 -- bounded 1..99
			IsPrimary:                     false,
			ProductID:                     mut.Product.ID,
			PriceID:                       &priceID,
			TierGroup:                     mut.Product.TierGroup,
			Quantity:                      models.IntPtrTo32(mut.Quantity),
			AccessDurationHoursSnapshot:   models.IntPtrTo32(mut.Price.AccessDurationHours),
			ProviderAccessDefaultSnapshot: mut.Price.ProviderAccessDefault,
			RailItemID:                    railID,
			CreatedAt:                     now,
			UpdatedAt:                     now,
		})
		if err != nil {
			return zero, mapSubscriptionItemConstraintError(err)
		}
		if sub.Status == models.StatusActive && sub.CurrentPeriodEndsAt != nil {
			start := now
			if sub.CurrentPeriodStartsAt != nil && start.Before(*sub.CurrentPeriodStartsAt) {
				start = *sub.CurrentPeriodStartsAt
			}
			if _, err := ent.PushAccess(ctx, paidPeriodItemAccess(sub, saved, start, *sub.CurrentPeriodEndsAt)); err != nil {
				return zero, fmt.Errorf("grant provider added item access %s: %w", saved.ID, err)
			}
		}
		decision := "item_added"
		if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
			MerchantID:         sub.MerchantID,
			SubscriptionID:     sub.ID,
			SubscriptionItemID: saved.ID,
			Kind:               "item_added",
			OccurredAt:         now,
			Decision:           &decision,
			Origin:             optional(by.Origin),
			Actor:              optional(who.Actor),
			Executor:           optional(by.Executor),
			OperationID:        by.OperationID,
			ToPriceID:          &priceID,
			ToQuantity:         models.IntPtrTo32(mut.Quantity),
			Reason:             optional(who.Reason),
		}); err != nil {
			return zero, fmt.Errorf("record provider item_added change %s: %w", saved.ID, err)
		}

	case ItemMutationUpdate:
		if mut.Price == nil || mut.Product == nil {
			return zero, errors.New("provider stripe update requires price and product")
		}
		existing, err := q.GetSubscriptionItem(ctx, gen.GetSubscriptionItemParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			ID:             mut.ItemID,
		})
		if db.IsNotFound(err) || (err == nil && existing.RemovedAt != nil) {
			return zero, ErrSubscriptionItemNotFound
		}
		if err != nil {
			return zero, err
		}
		priceID := mut.Price.ID
		oldPriceID := existing.PriceID
		oldProductID := existing.ProductID
		oldQty := models.DerefIntPtr(existing.Quantity)
		if existing.PriceID != nil && *existing.PriceID == priceID && SameQuantity(oldQty, mut.Quantity) && (railID == nil || (existing.RailItemID != nil && *existing.RailItemID == *railID)) {
			return existing, nil
		}
		if existing.IsPrimary && sub.PriceID != priceID {
			if err := AdoptProviderPrice(ctx, txDB, sub, mut.Price, now, s.Clock()); err != nil {
				return zero, err
			}
		}
		keepRailID := existing.RailItemID
		if railID != nil {
			keepRailID = railID
		}
		saved, err = q.UpdateSubscriptionItem(ctx, gen.UpdateSubscriptionItemParams{
			MerchantID:                    sub.MerchantID,
			SubscriptionID:                sub.ID,
			ID:                            existing.ID,
			ProductID:                     mut.Product.ID,
			PriceID:                       &priceID,
			TierGroup:                     mut.Product.TierGroup,
			Quantity:                      models.IntPtrTo32(mut.Quantity),
			AccessDurationHoursSnapshot:   models.IntPtrTo32(mut.Price.AccessDurationHours),
			ProviderAccessDefaultSnapshot: mut.Price.ProviderAccessDefault,
			RailItemID:                    keepRailID,
			UpdatedAt:                     now,
		})
		if err != nil {
			return zero, mapSubscriptionItemConstraintError(err)
		}
		if sub.Status == models.StatusActive && sub.CurrentPeriodEndsAt != nil {
			start := now
			if sub.CurrentPeriodStartsAt != nil && start.Before(*sub.CurrentPeriodStartsAt) {
				start = *sub.CurrentPeriodStartsAt
			}
			if err := revokeItemAccessAsOf(ctx, ent, sub, oldProductID, start, models.AccessRevokeSuperseded, true); err != nil {
				return zero, err
			}
			if saved.ProductID != oldProductID {
				if err := revokeItemAccessAsOf(ctx, ent, sub, saved.ProductID, start, models.AccessRevokeSuperseded, true); err != nil {
					return zero, err
				}
			}
			if _, err := ent.PushAccess(ctx, paidPeriodItemAccess(sub, saved, start, *sub.CurrentPeriodEndsAt)); err != nil {
				return zero, fmt.Errorf("resize provider updated item access %s: %w", saved.ID, err)
			}
		}
		decision := "item_updated"
		if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
			MerchantID:         sub.MerchantID,
			SubscriptionID:     sub.ID,
			SubscriptionItemID: saved.ID,
			Kind:               "item_updated",
			OccurredAt:         now,
			Decision:           &decision,
			Origin:             optional(by.Origin),
			Actor:              optional(who.Actor),
			Executor:           optional(by.Executor),
			OperationID:        by.OperationID,
			FromPriceID:        oldPriceID,
			ToPriceID:          &priceID,
			ToQuantity:         models.IntPtrTo32(mut.Quantity),
			Reason:             optional(who.Reason),
		}); err != nil {
			return zero, fmt.Errorf("record provider item_updated change %s: %w", saved.ID, err)
		}

	case "remove":
		existing, err := q.GetSubscriptionItem(ctx, gen.GetSubscriptionItemParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			ID:             mut.ItemID,
		})
		if db.IsNotFound(err) {
			return zero, ErrSubscriptionItemNotFound
		}
		if err != nil {
			return zero, err
		}
		if existing.IsPrimary {
			return zero, ErrSubscriptionItemCannotRemovePrimary
		}
		if existing.RemovedAt != nil {
			return existing, nil
		}
		saved, err = q.RemoveSubscriptionItem(ctx, gen.RemoveSubscriptionItemParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			ID:             existing.ID,
			Now:            now,
		})
		if err != nil {
			return zero, err
		}
		if err := revokeItemAccessAsOf(ctx, ent, sub, existing.ProductID, now, models.AccessRevokeAdmin, mut.RevokeAccess); err != nil {
			return zero, fmt.Errorf("revoke provider removed item access %s: %w", existing.ID, err)
		}
		decision := "item_removed"
		if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
			MerchantID:         sub.MerchantID,
			SubscriptionID:     sub.ID,
			SubscriptionItemID: existing.ID,
			Kind:               "item_removed",
			OccurredAt:         now,
			Decision:           &decision,
			Origin:             optional(by.Origin),
			Actor:              optional(who.Actor),
			Executor:           optional(by.Executor),
			OperationID:        by.OperationID,
			FromPriceID:        existing.PriceID,
			Reason:             optional(who.Reason),
		}); err != nil {
			return zero, fmt.Errorf("record provider item_removed change %s: %w", existing.ID, err)
		}

	default:
		return zero, fmt.Errorf("unsupported provider item mutation action %q", mut.Action)
	}

	subRow, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{
		MerchantID: sub.MerchantID,
		ID:         sub.ID,
	})
	if err != nil {
		return zero, err
	}
	if err := mrrhistory.RecordItems(ctx, q, &subRow, now, who); err != nil {
		return zero, fmt.Errorf("record provider item mutation MRR %s: %w", saved.ID, err)
	}
	return saved, nil
}

func providerAccessStart(sub *models.Subscription, now time.Time) time.Time {
	if sub.CurrentPeriodStartsAt != nil && !sub.CurrentPeriodStartsAt.IsZero() {
		return sub.CurrentPeriodStartsAt.UTC()
	}
	return now.UTC()
}

func midCycleAccessStart(sub *models.Subscription, now time.Time) time.Time {
	at := now.UTC()
	if sub.CurrentPeriodStartsAt != nil && !sub.CurrentPeriodStartsAt.IsZero() && at.Before(sub.CurrentPeriodStartsAt.UTC()) {
		at = sub.CurrentPeriodStartsAt.UTC()
	}
	if sub.CurrentPeriodEndsAt != nil && !at.Before(sub.CurrentPeriodEndsAt.UTC()) {
		if sub.CurrentPeriodStartsAt != nil && !sub.CurrentPeriodStartsAt.IsZero() && sub.CurrentPeriodStartsAt.UTC().Before(sub.CurrentPeriodEndsAt.UTC()) {
			return sub.CurrentPeriodStartsAt.UTC()
		}
	}
	return at
}

func hasCoveringLiveItemAccess(ctx context.Context, q *gen.Queries, sub *models.Subscription, item gen.BillingSubscriptionItem, now time.Time) (bool, bool, error) {
	if sub.CurrentPeriodEndsAt == nil {
		return false, false, nil
	}
	row, err := q.GetLatestProductAccessBySource(ctx, gen.GetLatestProductAccessBySourceParams{
		MerchantID: sub.MerchantID,
		CustomerID: sub.CustomerID,
		ProductID:  item.ProductID,
		SourceType: string(models.AccessSourceSubscription),
		SourceID:   sub.ID.String(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if row.RevokedAt != nil || row.DeletedAt != nil {
		return false, false, nil
	}
	checkAt := midCycleAccessStart(sub, now)
	end := sub.CurrentPeriodEndsAt.UTC()
	if row.StartsAt.After(checkAt) {
		return false, false, nil
	}
	if row.EndsAt != nil && row.EndsAt.Before(end) {
		return false, false, nil
	}
	qtyMatches := SeatCount(models.DerefIntPtr(row.Quantity)) == SeatCount(models.DerefIntPtr(item.Quantity))
	return true, qtyMatches, nil
}

func normalizeOptionalRef(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

func sameOptionalStr(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
