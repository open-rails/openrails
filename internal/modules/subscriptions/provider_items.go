package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/servicelog"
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

type plannedItemRemoval struct {
	Existing  gen.BillingSubscriptionItem
	Reason    string
	EndAccess bool
	Promoted  bool
}

type plannedAddonUpdate struct {
	Existing     gen.BillingSubscriptionItem
	Incoming     ProviderSubscriptionItem
	RailItemID   *string
	RecordChange bool
}

type plannedAddonCreate struct {
	Incoming   ProviderSubscriptionItem
	RailItemID *string
}

type providerItemSyncPlan struct {
	Primary           ProviderSubscriptionItem
	PrimaryRailID     *string
	CanMirrorPrimary  bool
	AdoptPrimaryPrice bool
	Item0MatchesAddon bool
	PromotedAddon     bool
	IncomingProducts  map[uuid.UUID]bool
	Removals          []plannedItemRemoval
	AddonUpdates      []plannedAddonUpdate
	AddonCreates      []plannedAddonCreate
}

// planProviderItemSync computes the deterministic set-diff and collision-free
// mutation plan between local live subscription items and incoming provider
// items without touching the database.
func planProviderItemSync(
	sub *models.Subscription,
	primaryRow gen.BillingSubscriptionItem,
	existingAddons []gen.BillingSubscriptionItem,
	items []ProviderSubscriptionItem,
	allowPrimaryPriceMove bool,
) (providerItemSyncPlan, error) {
	primary := items[0]
	if primary.Price == nil || primary.Product == nil {
		return providerItemSyncPlan{}, errors.New("sync provider items: primary item requires resolved price and product")
	}
	primaryRailID := normalizeOptionalRef(primary.RailItemID)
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
	for _, inc := range incomingAddons {
		if inc.Price == nil || inc.Product == nil {
			return providerItemSyncPlan{}, errors.New("sync provider items: non-primary item requires resolved price and product")
		}
	}

	// Match incoming non-primary items against existing live add-ons in two passes
	// (exact rail_item_id first, then unbound product_id).
	matchedExisting, matchedIncoming := matchIncomingAddons(existingAddons, incomingAddons)

	// Track all products that will be live after this sync (to avoid revoking
	// access for an add-on promoted to primary or swapped onto another slot).
	incomingProducts := make(map[uuid.UUID]bool, len(incomingAddons)+1)
	if canMirrorPrimary {
		incomingProducts[primary.Product.ID] = true
	} else {
		incomingProducts[primaryRow.ProductID] = true
	}
	for _, inc := range incomingAddons {
		incomingProducts[inc.Product.ID] = true
	}

	// Identify surviving add-ons whose target product/tier_group/rail_item_id
	// would transiently collide with another surviving row (or with primary's
	// new target) during in-place UPDATE. Soft-removing them up front and
	// re-inserting in Step 4 avoids any 23505 violation cleanly.
	collidingExisting := findCollidingAddons(primaryRow, primary, primaryRailID, canMirrorPrimary, existingAddons, incomingAddons, matchedExisting)
	for exID := range collidingExisting {
		if idx, ok := matchedExisting[exID]; ok {
			delete(matchedIncoming, idx)
			delete(matchedExisting, exID)
		}
	}

	plan := providerItemSyncPlan{
		Primary:           primary,
		PrimaryRailID:     primaryRailID,
		CanMirrorPrimary:  canMirrorPrimary,
		AdoptPrimaryPrice: primary.Price.ID != sub.PriceID && allowPrimaryPriceMove,
		Item0MatchesAddon: item0MatchesExistingAddon,
		IncomingProducts:  incomingProducts,
	}

	for _, ex := range existingAddons {
		if _, stillPresent := matchedExisting[ex.ID]; stillPresent {
			continue
		}
		isPromoted := canMirrorPrimary && (ex.ProductID == primary.Product.ID ||
			(ex.RailItemID != nil && primaryRailID != nil && *ex.RailItemID == *primaryRailID))
		if isPromoted {
			plan.PromotedAddon = true
		}
		reason := "removed at stripe"
		if isPromoted {
			reason = "promoted to primary at stripe"
		} else if collidingExisting[ex.ID] {
			reason = "reassigned at stripe"
		}
		plan.Removals = append(plan.Removals, plannedItemRemoval{
			Existing:  ex,
			Reason:    reason,
			EndAccess: !incomingProducts[ex.ProductID],
			Promoted:  isPromoted,
		})
	}

	for idx, inc := range incomingAddons {
		railID := normalizeOptionalRef(inc.RailItemID)
		priceID := inc.Price.ID
		if ex, ok := matchedIncoming[idx]; ok {
			priceChanged := ex.PriceID == nil || *ex.PriceID != priceID
			productChanged := ex.ProductID != inc.Product.ID
			seatsChanged := !SameQuantity(models.DerefIntPtr(ex.Quantity), inc.Quantity)
			railChanged := models.DerefStr(ex.RailItemID) != models.DerefStr(railID)
			tierChanged := !sameOptionalStr(ex.TierGroup, inc.Product.TierGroup)
			accessChanged := !SameQuantity(models.DerefIntPtr(ex.AccessDurationHoursSnapshot), inc.Price.AccessDurationHours) ||
				ex.ProviderAccessDefaultSnapshot != inc.Price.ProviderAccessDefault
			if priceChanged || productChanged || seatsChanged || railChanged || tierChanged || accessChanged {
				plan.AddonUpdates = append(plan.AddonUpdates, plannedAddonUpdate{
					Existing:     ex,
					Incoming:     inc,
					RailItemID:   railID,
					RecordChange: priceChanged || productChanged || seatsChanged,
				})
			}
			continue
		}
		plan.AddonCreates = append(plan.AddonCreates, plannedAddonCreate{
			Incoming:   inc,
			RailItemID: railID,
		})
	}

	return plan, nil
}

func matchIncomingAddons(
	existingAddons []gen.BillingSubscriptionItem,
	incomingAddons []ProviderSubscriptionItem,
) (map[uuid.UUID]int, map[int]gen.BillingSubscriptionItem) {
	matchedExisting := make(map[uuid.UUID]int, len(existingAddons))
	matchedIncoming := make(map[int]gen.BillingSubscriptionItem, len(incomingAddons))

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
	for idx, inc := range incomingAddons {
		if _, ok := matchedIncoming[idx]; ok {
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
	return matchedExisting, matchedIncoming
}

func itemSlotsCollide(
	prodA uuid.UUID, tierA, railA *string,
	prodB uuid.UUID, tierB, railB *string,
) bool {
	return prodA == prodB ||
		(tierA != nil && tierB != nil && *tierA == *tierB) ||
		(railA != nil && railB != nil && *railA == *railB)
}

func findCollidingAddons(
	primaryRow gen.BillingSubscriptionItem,
	primary ProviderSubscriptionItem,
	primaryRailID *string,
	canMirrorPrimary bool,
	existingAddons []gen.BillingSubscriptionItem,
	incomingAddons []ProviderSubscriptionItem,
	matchedExisting map[uuid.UUID]int,
) map[uuid.UUID]bool {
	colliding := map[uuid.UUID]bool{}
	for _, ex := range existingAddons {
		idx, matched := matchedExisting[ex.ID]
		if !matched {
			continue
		}
		inc := incomingAddons[idx]
		if canMirrorPrimary && itemSlotsCollide(ex.ProductID, ex.TierGroup, ex.RailItemID, primary.Product.ID, primary.Product.TierGroup, primaryRailID) {
			colliding[ex.ID] = true
			continue
		}
		incRail := normalizeOptionalRef(inc.RailItemID)
		slotMoving := ex.ProductID != inc.Product.ID || !sameOptionalStr(ex.TierGroup, inc.Product.TierGroup) || models.DerefStr(ex.RailItemID) != models.DerefStr(incRail)
		if !slotMoving {
			continue
		}
		if itemSlotsCollide(primaryRow.ProductID, primaryRow.TierGroup, primaryRow.RailItemID, inc.Product.ID, inc.Product.TierGroup, incRail) {
			colliding[ex.ID] = true
			continue
		}
		for _, other := range existingAddons {
			if other.ID == ex.ID {
				continue
			}
			if _, otherMatched := matchedExisting[other.ID]; !otherMatched {
				continue
			}
			if itemSlotsCollide(other.ProductID, other.TierGroup, other.RailItemID, inc.Product.ID, inc.Product.TierGroup, incRail) {
				colliding[ex.ID] = true
				colliding[other.ID] = true
			}
		}
	}
	return colliding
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
	by := history.FromContext(ctx)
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

	if items[0].Price == nil || items[0].Product == nil {
		return errors.New("sync provider items: primary item requires resolved price and product")
	}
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
			TierGroup:                     items[0].Product.TierGroup,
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

	plan, err := planProviderItemSync(sub, *primaryRow, existingAddons, items, allowPrimaryPriceMove)
	if err != nil {
		return err
	}

	changed := false

	// 1. Soft-remove unmatched (dropped OR promoted-to-primary) and colliding
	// non-primary items BEFORE primary adoption/update so uniqueness slots are free.
	for _, rem := range plan.Removals {
		ex := rem.Existing
		if _, err := q.RemoveSubscriptionItem(ctx, gen.RemoveSubscriptionItemParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			ID:             ex.ID,
			Now:            now,
		}); err != nil {
			return fmt.Errorf("sync provider items: remove dropped item %s: %w", ex.ID, err)
		}
		if rem.EndAccess {
			if err := servicelog.EndSubscriptionProductLines(ctx, q, sub.MerchantID, sub.ID, ex.ProductID, now); err != nil {
				return fmt.Errorf("sync provider items: end dropped item service %s: %w", ex.ID, err)
			}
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
			Reason:             optional(rem.Reason),
		}); err != nil {
			return fmt.Errorf("sync provider items: record dropped item change %s: %w", ex.ID, err)
		}
		changed = true
	}

	// 2. Primary item sync: price moves stay gated by allowPrimaryPriceMove so
	// an unpaid portal upgrade never unlocks a higher tier early.
	primary := plan.Primary
	oldPrimaryProductID := primaryRow.ProductID
	oldPrimaryQty := models.DerefIntPtr(primaryRow.Quantity)
	if plan.AdoptPrimaryPrice {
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

	if plan.CanMirrorPrimary {
		oldRailID := models.DerefStr(primaryRow.RailItemID)
		newRailID := models.DerefStr(plan.PrimaryRailID)
		primaryProductChanged := oldPrimaryProductID != primary.Product.ID
		seatsChanged := !SameQuantity(oldPrimaryQty, primary.Quantity)
		if oldRailID != newRailID || seatsChanged || primaryProductChanged || !sameOptionalStr(primaryRow.TierGroup, primary.Product.TierGroup) ||
			primaryRow.PriceID == nil || *primaryRow.PriceID != primary.Price.ID {
			pid := primary.Price.ID
			if _, err := q.UpdateSubscriptionItem(ctx, gen.UpdateSubscriptionItemParams{
				MerchantID:                    sub.MerchantID,
				SubscriptionID:                sub.ID,
				ID:                            primaryRow.ID,
				ProductID:                     primary.Product.ID,
				PriceID:                       &pid,
				TierGroup:                     primary.Product.TierGroup,
				Quantity:                      models.IntPtrTo32(primary.Quantity),
				AccessDurationHoursSnapshot:   models.IntPtrTo32(primary.Price.AccessDurationHours),
				ProviderAccessDefaultSnapshot: primary.Price.ProviderAccessDefault,
				RailItemID:                    plan.PrimaryRailID,
				UpdatedAt:                     now,
			}); err != nil {
				return fmt.Errorf("sync provider items: update primary item: %w", mapSubscriptionItemConstraintError(err))
			}
			changed = true
			if sub.Status == models.StatusActive && sub.CurrentPeriodEndsAt != nil && primaryProductChanged && !plan.IncomingProducts[oldPrimaryProductID] && plan.PromotedAddon {
				if err := servicelog.EndSubscriptionProductLines(ctx, q, sub.MerchantID, sub.ID, oldPrimaryProductID, midCycleAccessStart(sub, now)); err != nil {
					return fmt.Errorf("sync provider items: end replaced primary service: %w", err)
				}
			}
		}
	} else if primaryRow.RailItemID == nil && plan.PrimaryRailID != nil && !plan.Item0MatchesAddon {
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
			RailItemID:                    plan.PrimaryRailID,
			UpdatedAt:                     now,
		}); err != nil {
			return fmt.Errorf("sync provider items: stamp primary rail item id: %w", err)
		}
	}

	// 3. Apply planned add-on updates.
	for _, upd := range plan.AddonUpdates {
		ex, inc := upd.Existing, upd.Incoming
		priceID := inc.Price.ID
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
			RailItemID:                    upd.RailItemID,
			UpdatedAt:                     now,
		})
		if err != nil {
			return fmt.Errorf("sync provider items: update item %s: %w", ex.ID, mapSubscriptionItemConstraintError(err))
		}
		if upd.RecordChange {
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
				FromQuantity:       ex.Quantity,
				ToQuantity:         models.IntPtrTo32(inc.Quantity),
				Reason:             optional("updated at stripe"),
			}); err != nil {
				return fmt.Errorf("sync provider items: record item_updated change %s: %w", saved.ID, err)
			}
		}
		changed = true
	}

	// 4. Insert planned new (or re-inserted post-collision) add-ons.
	if len(plan.AddonCreates) > 0 {
		currentLive, err := q.ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
		})
		if err != nil {
			return fmt.Errorf("sync provider items: reload live items: %w", err)
		}
		for _, cr := range plan.AddonCreates {
			inc := cr.Incoming
			priceID := inc.Price.ID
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
				RailItemID:                    cr.RailItemID,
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
	}

	// 5. Rebuild customer MRR projection so combined and per-product MRR reflect all items.
	if changed {
		if err := mrrhistory.RebuildCustomerMRR(ctx, q, sub.MerchantID, sub.CustomerID); err != nil {
			return fmt.Errorf("sync provider items: rebuild item MRR: %w", err)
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
	by := history.FromContext(ctx)
	actor := by.Actor
	reason := strings.TrimSpace(mut.Reason)
	if mut.Staff != nil {
		if mut.Staff.Invoker != "" {
			actor = mut.Staff.Invoker
		}
		if mut.Staff.Reason != "" {
			reason = mut.Staff.Reason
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
		decision := "item_added"
		if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
			MerchantID:         sub.MerchantID,
			SubscriptionID:     sub.ID,
			SubscriptionItemID: saved.ID,
			Kind:               "item_added",
			OccurredAt:         now,
			Decision:           &decision,
			Origin:             optional(by.Origin),
			Actor:              optional(actor),
			Executor:           optional(by.Executor),
			OperationID:        by.OperationID,
			ToPriceID:          &priceID,
			ToQuantity:         models.IntPtrTo32(mut.Quantity),
			Reason:             optional(reason),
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
		decision := "item_updated"
		if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
			MerchantID:         sub.MerchantID,
			SubscriptionID:     sub.ID,
			SubscriptionItemID: saved.ID,
			Kind:               "item_updated",
			OccurredAt:         now,
			Decision:           &decision,
			Origin:             optional(by.Origin),
			Actor:              optional(actor),
			Executor:           optional(by.Executor),
			OperationID:        by.OperationID,
			FromPriceID:        oldPriceID,
			ToPriceID:          &priceID,
			FromQuantity:       existing.Quantity,
			ToQuantity:         models.IntPtrTo32(mut.Quantity),
			Reason:             optional(reason),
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
		if mut.RevokeAccess {
			if err := servicelog.EndSubscriptionProductLines(ctx, q, sub.MerchantID, sub.ID, existing.ProductID, now); err != nil {
				return zero, fmt.Errorf("end provider removed item service %s: %w", existing.ID, err)
			}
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
			Actor:              optional(actor),
			Executor:           optional(by.Executor),
			OperationID:        by.OperationID,
			FromPriceID:        existing.PriceID,
			Reason:             optional(reason),
		}); err != nil {
			return zero, fmt.Errorf("record provider item_removed change %s: %w", existing.ID, err)
		}

	default:
		return zero, fmt.Errorf("unsupported provider item mutation action %q", mut.Action)
	}

	if err := mrrhistory.RebuildCustomerMRR(ctx, q, sub.MerchantID, sub.CustomerID); err != nil {
		return zero, fmt.Errorf("rebuild provider item mutation MRR %s: %w", saved.ID, err)
	}
	return saved, nil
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
