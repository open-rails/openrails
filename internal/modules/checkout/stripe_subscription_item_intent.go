package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/ownership"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

const providerStripeItemActionRemove = "remove"

// StripeSubscriptionItemPayload freezes an outbound provider-billed Stripe
// subscription item mutation (add, update, or remove) inside billing.actions.
type StripeSubscriptionItemPayload struct {
	Action               string                     `json:"action"`
	SubscriptionID       uuid.UUID                  `json:"subscription_id"`
	CustomerID           uuid.UUID                  `json:"customer_id"`
	StripeSubscriptionID string                     `json:"stripe_subscription_id"`
	ItemID               uuid.UUID                  `json:"item_id"`
	RailItemID           string                     `json:"rail_item_id,omitempty"`
	PriceID              *uuid.UUID                 `json:"price_id,omitempty"`
	ProductID            *uuid.UUID                 `json:"product_id,omitempty"`
	ProductName          string                     `json:"product_name,omitempty"`
	StripePriceID        string                     `json:"stripe_price_id,omitempty"`
	FromPriceID          *uuid.UUID                 `json:"from_price_id,omitempty"`
	FromQuantity         *int                       `json:"from_quantity,omitempty"`
	Quantity             *int                       `json:"quantity,omitempty"`
	ProrationBehavior    string                     `json:"proration_behavior,omitempty"`
	RevokeAccess         bool                       `json:"revoke_access,omitempty"`
	Currency             string                     `json:"currency"`
	AmountDueNow         int64                      `json:"amount_due_now"`
	NextChargeAmount     int64                      `json:"next_charge_amount"`
	PeriodEnd            time.Time                  `json:"period_end"`
	RequestDigest        string                     `json:"request_digest"`
	Reason               string                     `json:"reason,omitempty"`
	Staff                *subscriptions.StaffChange `json:"staff,omitempty"`
}

func (p StripeSubscriptionItemPayload) validate() error {
	if p.SubscriptionID == uuid.Nil || p.CustomerID == uuid.Nil || strings.TrimSpace(p.StripeSubscriptionID) == "" || p.ItemID == uuid.Nil {
		return errors.New("incomplete stripe subscription item payload")
	}
	switch p.Action {
	case subscriptions.ItemMutationAdd:
		if p.PriceID == nil || *p.PriceID == uuid.Nil || p.ProductID == nil || *p.ProductID == uuid.Nil || strings.TrimSpace(p.StripePriceID) == "" {
			return errors.New("stripe subscription item add requires target price and product")
		}
	case subscriptions.ItemMutationUpdate:
		if strings.TrimSpace(p.RailItemID) == "" || p.PriceID == nil || *p.PriceID == uuid.Nil || p.ProductID == nil || *p.ProductID == uuid.Nil || strings.TrimSpace(p.StripePriceID) == "" {
			return errors.New("stripe subscription item update requires rail_item_id and target price")
		}
	case providerStripeItemActionRemove:
		if strings.TrimSpace(p.RailItemID) == "" {
			return errors.New("stripe subscription item remove requires rail_item_id")
		}
	default:
		return fmt.Errorf("unknown stripe subscription item action %q", p.Action)
	}
	return nil
}

// StripeSubscriptionItemHandler executes durable provider-billed Stripe
// subscription item mutations from billing.actions.
type StripeSubscriptionItemHandler struct {
	Collector *Collector
	Policy    intents.BackoffPolicy
}

func NewStripeSubscriptionItemHandler(c *Collector) *StripeSubscriptionItemHandler {
	return &StripeSubscriptionItemHandler{Collector: c, Policy: intents.DefaultBackoff}
}

var _ intents.Handler = (*StripeSubscriptionItemHandler)(nil)

func (*StripeSubscriptionItemHandler) Type() string { return intents.TypeStripeSubscriptionItem }
func (h *StripeSubscriptionItemHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

func (h *StripeSubscriptionItemHandler) CheckRelevance(ctx context.Context, in gen.BillingAction) (intents.Relevance, error) {
	if h.Collector == nil || h.Collector.deps == nil || h.Collector.deps.db == nil || h.Collector.deps.subscriptions == nil {
		return intents.StillRelevant(), nil
	}
	var p StripeSubscriptionItemPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return intents.SupersededBy("malformed stripe subscription item payload"), nil
	}
	sub, err := h.Collector.deps.subscriptions.GetByID(ctx, p.SubscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return intents.SupersededBy("subscription row no longer exists"), nil
		}
		return intents.Relevance{}, err
	}
	if !subscriptions.ProviderStripeMultiItemSupported(sub) {
		return intents.SupersededBy("subscription is no longer a provider-billed Stripe subscription"), nil
	}
	if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd || sub.CanceledAt != nil || sub.DeletionScheduledAt != nil {
		return intents.SupersededBy(fmt.Sprintf("subscription is no longer active (status=%s)", sub.Status)), nil
	}
	liveItems, err := h.Collector.deps.db.Gen(ctx).ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
	})
	if err != nil {
		return intents.Relevance{}, err
	}
	switch p.Action {
	case subscriptions.ItemMutationAdd:
		var targetTierGroup *string
		if p.ProductID != nil && h.Collector.deps.products != nil {
			if prod, perr := h.Collector.deps.products.GetByID(ctx, *p.ProductID); perr == nil && prod != nil && prod.TierGroup != nil && strings.TrimSpace(*prod.TierGroup) != "" {
				tg := strings.TrimSpace(*prod.TierGroup)
				targetTierGroup = &tg
			}
		}
		for _, it := range liveItems {
			if it.ID == p.ItemID || (p.ProductID != nil && it.ProductID == *p.ProductID) {
				return intents.SupersededBy("subscription already holds this item or product"), nil
			}
			if targetTierGroup != nil && it.TierGroup != nil && strings.TrimSpace(*it.TierGroup) == *targetTierGroup {
				return intents.SupersededBy("subscription already holds another product in this tier group"), nil
			}
		}
		if p.ProductID != nil {
			conflict, cerr := h.Collector.deps.db.Gen(ctx).HasCustomerLiveSubscriptionItemConflict(ctx, gen.HasCustomerLiveSubscriptionItemConflictParams{
				MerchantID: sub.MerchantID,
				CustomerID: sub.CustomerID,
				ProductID:  *p.ProductID,
				TierGroup:  targetTierGroup,
			})
			if cerr != nil {
				return intents.Relevance{}, cerr
			}
			if conflict {
				return intents.SupersededBy("customer already holds this product or another product in its tier group"), nil
			}
		}
		if len(liveItems) >= billing.MaxSubscriptionItems {
			return intents.SupersededBy("subscription already at maximum live items"), nil
		}
	case subscriptions.ItemMutationUpdate:
		var found *gen.BillingSubscriptionItem
		for i := range liveItems {
			if liveItems[i].ID == p.ItemID {
				found = &liveItems[i]
				break
			}
		}
		if found == nil {
			return intents.SupersededBy("subscription item no longer exists"), nil
		}
		if found.RailItemID != nil && *found.RailItemID != p.RailItemID {
			return intents.SupersededBy("subscription item rail_item_id changed"), nil
		}
		samePrice := p.PriceID != nil && found.PriceID != nil && *found.PriceID == *p.PriceID
		sameQty := subscriptions.SameQuantity(models.DerefIntPtr(found.Quantity), p.Quantity)
		if samePrice && sameQty {
			return intents.SupersededBy("subscription item already at target price and quantity"), nil
		}
	case providerStripeItemActionRemove:
		var found *gen.BillingSubscriptionItem
		for i := range liveItems {
			if liveItems[i].ID == p.ItemID {
				found = &liveItems[i]
				break
			}
		}
		if found == nil {
			return intents.SupersededBy("subscription item already removed"), nil
		}
		if found.IsPrimary {
			return intents.SupersededBy("primary subscription item cannot be removed"), nil
		}
		if found.RailItemID != nil && *found.RailItemID != p.RailItemID {
			return intents.SupersededBy("subscription item rail_item_id changed"), nil
		}
	}
	return intents.StillRelevant(), nil
}

func (h *StripeSubscriptionItemHandler) Execute(ctx context.Context, in gen.BillingAction) intents.Outcome {
	if h.Collector == nil || h.Collector.deps == nil || h.Collector.deps.railsRegistry == nil {
		return intents.ParkedBeforeEffect("stripe subscription item services unavailable")
	}
	var p StripeSubscriptionItemPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return intents.Terminal("decode stripe subscription item payload: " + err.Error())
	}
	if err := p.validate(); err != nil {
		return intents.Terminal(err.Error())
	}
	if in.PspID == nil || *in.PspID == uuid.Nil {
		return intents.ParkedBeforeEffect("stripe subscription item action missing psp_id")
	}
	adapter, ok := rails.As[rails.StripeSubscriptionItemAdapter](h.Collector.deps.railsRegistry, models.RailStripe)
	if !ok {
		return intents.ParkedBeforeEffect("stripe subscription item adapter is not configured")
	}
	target := rails.PSPTarget{MerchantID: billing.MerchantID(in.MerchantID), ID: *in.PspID, Rail: models.RailStripe}
	ctx = db.WithPSPID(ctx, *in.PspID)

	var (
		state rails.StripeSubscriptionItemState
		err   error
	)
	switch p.Action {
	case subscriptions.ItemMutationAdd:
		state, err = adapter.CreateSubscriptionItem(ctx, target, rails.StripeCreateSubscriptionItemParams{
			SubscriptionID:    p.StripeSubscriptionID,
			StripePriceID:     p.StripePriceID,
			Quantity:          p.Quantity,
			ProrationBehavior: p.ProrationBehavior,
			IdempotencyKey:    in.IdempotencyKey + ":create",
		})
	case subscriptions.ItemMutationUpdate:
		state, err = adapter.UpdateSubscriptionItem(ctx, target, rails.StripeUpdateSubscriptionItemParams{
			ItemID:            p.RailItemID,
			StripePriceID:     p.StripePriceID,
			Quantity:          p.Quantity,
			ProrationBehavior: p.ProrationBehavior,
			IdempotencyKey:    in.IdempotencyKey + ":update",
		})
	case providerStripeItemActionRemove:
		state, err = adapter.DeleteSubscriptionItem(ctx, target, rails.StripeDeleteSubscriptionItemParams{
			ItemID:            p.RailItemID,
			ProrationBehavior: p.ProrationBehavior,
			IdempotencyKey:    in.IdempotencyKey + ":delete",
		})
	}
	if err != nil {
		return classifyStripeItemWriteError(in, err)
	}

	railItemID := strings.TrimSpace(state.ID)
	if railItemID == "" {
		railItemID = p.RailItemID
	}
	if err := h.convergeLocal(ctx, p, railItemID, state.Quantity); err != nil {
		return intents.AmbiguousWithEvidence("stripe mutation succeeded but local convergence failed: "+err.Error(), map[string]any{
			"action":               p.Action,
			"subscription_item_id": p.ItemID.String(),
			"rail_item_id":         railItemID,
		})
	}
	ev := map[string]any{
		"action":               p.Action,
		"subscription_item_id": p.ItemID.String(),
		"rail_item_id":         railItemID,
		"stripe_price_id":      p.StripePriceID,
		"message":              providerStripeItemSuccessMessage(p),
	}
	return intents.Succeeded(ev)
}

func (h *StripeSubscriptionItemHandler) Verify(ctx context.Context, in gen.BillingAction) intents.Outcome {
	if h.Collector == nil || h.Collector.deps == nil || h.Collector.deps.railsRegistry == nil || in.PspID == nil {
		return intents.Ambiguous("stripe subscription item verification services unavailable")
	}
	var p StripeSubscriptionItemPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return intents.Terminal("decode stripe subscription item payload: " + err.Error())
	}
	if err := p.validate(); err != nil {
		return intents.Terminal(err.Error())
	}
	changer, ok := rails.As[rails.StripeSubscriptionChangeAdapter](h.Collector.deps.railsRegistry, models.RailStripe)
	if !ok {
		return intents.Ambiguous("stripe subscription change adapter is not configured")
	}
	target := rails.PSPTarget{MerchantID: billing.MerchantID(in.MerchantID), ID: *in.PspID, Rail: models.RailStripe}
	ctx = db.WithPSPID(ctx, *in.PspID)

	subState, err := changer.GetSubscriptionState(ctx, target, p.StripeSubscriptionID)
	if errors.Is(err, rails.ErrNotFound) {
		return intents.Terminal("stripe subscription no longer exists")
	}
	if err != nil {
		return intents.Ambiguous("read stripe subscription state: " + err.Error())
	}

	switch p.Action {
	case subscriptions.ItemMutationAdd:
		for _, it := range subState.Items {
			if it.PriceID == p.StripePriceID && sameOptionalItemQty(it.Quantity, p.Quantity) {
				if err := h.convergeLocal(ctx, p, it.ID, it.Quantity); err != nil {
					return intents.Ambiguous("verified added item on stripe but local convergence failed: " + err.Error())
				}
				return intents.Succeeded(map[string]any{
					"action":               p.Action,
					"subscription_item_id": p.ItemID.String(),
					"rail_item_id":         it.ID,
					"stripe_price_id":      p.StripePriceID,
					"via_verifier":         true,
					"message":              providerStripeItemSuccessMessage(p),
				})
			}
		}
		return intents.Retryable("added item not present on Stripe; verified not applied")

	case subscriptions.ItemMutationUpdate:
		for _, it := range subState.Items {
			if it.ID == p.RailItemID {
				if it.PriceID == p.StripePriceID && sameOptionalItemQty(it.Quantity, p.Quantity) {
					if err := h.convergeLocal(ctx, p, it.ID, it.Quantity); err != nil {
						return intents.Ambiguous("verified updated item on stripe but local convergence failed: " + err.Error())
					}
					return intents.Succeeded(map[string]any{
						"action":               p.Action,
						"subscription_item_id": p.ItemID.String(),
						"rail_item_id":         it.ID,
						"stripe_price_id":      p.StripePriceID,
						"via_verifier":         true,
						"message":              providerStripeItemSuccessMessage(p),
					})
				}
				return intents.Retryable("stripe subscription item still on prior price/quantity; verified not applied")
			}
		}
		return intents.Terminal("stripe subscription item no longer exists")

	case providerStripeItemActionRemove:
		for _, it := range subState.Items {
			if it.ID == p.RailItemID {
				return intents.Retryable("stripe subscription item still present; deletion verified not applied")
			}
		}
		if err := h.convergeLocal(ctx, p, p.RailItemID, nil); err != nil {
			return intents.Ambiguous("verified removed item on stripe but local convergence failed: " + err.Error())
		}
		return intents.Succeeded(map[string]any{
			"action":               p.Action,
			"subscription_item_id": p.ItemID.String(),
			"rail_item_id":         p.RailItemID,
			"via_verifier":         true,
			"message":              providerStripeItemSuccessMessage(p),
		})
	}
	return intents.Terminal("unsupported stripe subscription item action")
}

func (h *StripeSubscriptionItemHandler) convergeLocal(ctx context.Context, p StripeSubscriptionItemPayload, railItemID string, confirmedQty *int) error {
	var (
		price   *models.Price
		product *models.Product
		err     error
	)
	if p.PriceID != nil && *p.PriceID != uuid.Nil {
		price, err = h.Collector.deps.prices.GetByID(ctx, *p.PriceID)
		if err != nil {
			return err
		}
	}
	if p.ProductID != nil && *p.ProductID != uuid.Nil {
		product, err = h.Collector.deps.products.GetByID(ctx, *p.ProductID)
		if err != nil {
			return err
		}
	}
	qty := subscriptions.CloneQuantity(p.Quantity)
	if qty == nil && confirmedQty != nil && *confirmedQty > 1 {
		q := *confirmedQty
		qty = &q
	}
	now := h.Collector.now().UTC().Truncate(time.Microsecond)
	return h.Collector.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.Collector.deps.db.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, p.SubscriptionID)
		if err != nil {
			return err
		}
		_, err = h.Collector.deps.lifecycle.ApplyProviderStripeItemMutationTx(ctx, d, sub, subscriptions.ProviderStripeItemMutation{
			Action:       p.Action,
			ItemID:       p.ItemID,
			RailItemID:   railItemID,
			Price:        price,
			Product:      product,
			Quantity:     qty,
			RevokeAccess: p.RevokeAccess,
			Reason:       p.Reason,
			Staff:        p.Staff,
		}, now)
		return err
	})
}

func classifyStripeItemWriteError(in gen.BillingAction, err error) intents.Outcome {
	switch {
	case errors.Is(err, rails.ErrProviderReadOnly):
		return intents.ParkedBeforeEffect("stripe provider writes blocked (readonly write posture)")
	case errors.Is(err, providerposture.ErrDisarmed):
		return intents.UnprovenBeforeEffect(in, "stripe subscription item mutation held by posture gate: "+err.Error())
	}
	if apiErr, definitive := stripeRefusalIsDefinitive(err); definitive {
		ev := map[string]any{
			"refusal":        apiErr.Message,
			"refusal_code":   apiErr.Code,
			"refusal_status": apiErr.StatusCode,
		}
		if apiErr.StatusCode == http.StatusPaymentRequired {
			ev["declined"] = true
		}
		return intents.TerminalWithEvidence("stripe refused subscription item mutation: "+apiErr.Message, ev)
	}
	var apiErr *rails.CardRefusal
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusTooManyRequests {
		return intents.Retryable("stripe rate limited: " + apiErr.Message)
	}
	return intents.Ambiguous("stripe subscription item mutation outcome unknown: " + err.Error())
}

func sameOptionalItemQty(remote, want *int) bool {
	return subscriptions.SeatCount(remote) == subscriptions.SeatCount(want)
}

func providerStripeItemSuccessMessage(p StripeSubscriptionItemPayload) string {
	switch p.Action {
	case subscriptions.ItemMutationAdd:
		if p.ProductName != "" {
			return "Added " + p.ProductName
		}
		return "Added subscription item"
	case subscriptions.ItemMutationUpdate:
		if p.ProductName != "" {
			return "Updated " + p.ProductName
		}
		return "Updated subscription item"
	case providerStripeItemActionRemove:
		return "Item removed immediately."
	default:
		return "Subscription item updated"
	}
}

// stripePriceIDForPSP resolves a price's Stripe price_… ID mapped specifically
// to pspID.
func stripePriceIDForPSP(price *models.Price, pspID uuid.UUID) (string, bool) {
	if price == nil || pspID == uuid.Nil {
		return "", false
	}
	links := price.PSPLinksForRail(models.RailStripe)
	wantPSP := pspID.String()
	for _, cfg := range links {
		if strings.TrimSpace(cfg[models.RailKeyPSPID]) == wantPSP {
			if id := strings.TrimSpace(cfg[models.RailKeyStripePriceID]); id != "" {
				return id, true
			}
		}
	}
	if len(links) == 1 {
		for _, cfg := range links {
			if strings.TrimSpace(cfg[models.RailKeyPSPID]) == "" {
				if id := strings.TrimSpace(cfg[models.RailKeyStripePriceID]); id != "" {
					return id, true
				}
			}
		}
	}
	return "", false
}

func providerPriceCadence(p *models.Price) string {
	if p == nil {
		return ""
	}
	return mrrhistory.Cadence(models.IntPtrTo32(p.ProviderBillingMonths()), models.IntPtrTo32(p.ProviderBillingInterval()))
}

func hasValidProviderRecurringCycle(p *models.Price) bool {
	return providerPriceCadence(p) != ""
}

func (s *Collector) validateProviderStripeItemPriceAndProduct(
	ctx context.Context,
	ic *itemContext,
	ref billing.PriceID,
	reqQty *int,
	excludeItemID *uuid.UUID,
) (*models.Price, *models.Product, string, *int, error) {
	if ref.IsZero() {
		return nil, nil, "", nil, apperr.Invalidf("price_id is required").WithParam("price_id")
	}
	price, err := catalog.ResolveReference(ctx, s.deps.prices, "", ref.String())
	if err != nil {
		if db.IsNotFound(err) {
			return nil, nil, "", nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "price not found").WithParam("price_id")
		}
		return nil, nil, "", nil, err
	}
	if price.Metered != nil {
		return nil, nil, "", nil, &TierChangeError{Code: billing.CodeSubscriptionChangeTargetInactive, Message: "only a fixed recurring price can be added as a subscription item"}
	}
	if price.CustomerAmount != nil || price.Amount <= 0 {
		return nil, nil, "", nil, apperr.Invalidf("subscription item price must have a fixed positive amount").WithParam("price_id")
	}
	if !hasValidProviderRecurringCycle(price) {
		return nil, nil, "", nil, ErrTierChangeCycleUnknown
	}
	product, err := s.deps.products.GetByID(ctx, price.ProductID)
	if err != nil {
		if db.IsNotFound(err) {
			return nil, nil, "", nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "product not found").WithParam("price_id")
		}
		return nil, nil, "", nil, err
	}
	if product.CreditGrant != nil {
		return nil, nil, "", nil, subscriptions.ErrSubscriptionItemCreditUnsupported
	}
	if price.Archived || price.ProviderRetired || !product.IsPurchasable() {
		return nil, nil, "", nil, &TierChangeError{Code: billing.CodeSubscriptionChangeTargetInactive, Message: "price or product is not available"}
	}
	stripePriceID, ok := stripePriceIDForPSP(price, ic.sub.PspID)
	if !ok {
		return nil, nil, "", nil, &TierChangeError{
			Code:    billing.CodeSubscriptionChangeRequiresLinkedPlan,
			Param:   "price_id",
			Message: "target price is not mapped to a Stripe price on this subscription's PSP account",
		}
	}
	if err := RequireSameCurrency(PriceAmountOf(ic.primaryPrice), PriceAmountOf(price)); err != nil {
		return nil, nil, "", nil, err
	}
	primaryCadence := providerPriceCadence(ic.primaryPrice)
	targetCadence := providerPriceCadence(price)
	if primaryCadence == "" || targetCadence == "" || primaryCadence != targetCadence {
		return nil, nil, "", nil, subscriptions.ErrSubscriptionItemCadenceMismatch
	}
	isPrimaryItem := false
	if excludeItemID != nil {
		for _, it := range ic.liveItems {
			if it.ID == *excludeItemID && it.IsPrimary {
				isPrimaryItem = true
				break
			}
		}
	}
	if !isPrimaryItem && ic.pendingPrimaryPrice != nil && !subscriptions.SamePriceCadence(ic.pendingPrimaryPrice, price) {
		return nil, nil, "", nil, subscriptions.ErrSubscriptionItemCadenceMismatch
	}
	var qty *int
	if price.Quantity != nil {
		q := price.Quantity.Min
		if reqQty != nil {
			q = *reqQty
		}
		if !price.Quantity.Allows(q) {
			return nil, nil, "", nil, apperr.Invalidf("quantity must be between %d and %d for this price", price.Quantity.Min, price.Quantity.Max).WithParam("quantity")
		}
		qty = &q
	} else if reqQty != nil {
		if *reqQty < 1 || *reqQty > catalogwire.MaxQuantity {
			return nil, nil, "", nil, apperr.Invalidf("quantity must be between 1 and %d", catalogwire.MaxQuantity).WithParam("quantity")
		}
		q := *reqQty
		qty = &q
	}

	// Enforce per-subscription and cross-subscription product and tier_group uniqueness.
	sameProductAsExcluded := false
	for _, it := range ic.liveItems {
		if excludeItemID != nil && it.ID == *excludeItemID {
			if it.ProductID == product.ID {
				sameProductAsExcluded = true
			}
			continue
		}
		if it.ProductID == product.ID {
			return nil, nil, "", nil, apperr.New(http.StatusConflict, billing.CodeAlreadyOwned, "subscription already holds this product")
		}
		if product.TierGroup != nil && strings.TrimSpace(*product.TierGroup) != "" && it.TierGroup != nil && *it.TierGroup == *product.TierGroup {
			return nil, nil, "", nil, apperr.New(http.StatusConflict, billing.CodeAlreadyOwned, "subscription already holds another product in this tier group")
		}
	}
	if !sameProductAsExcluded {
		q := s.deps.db.Gen(ctx)
		conflict, err := q.HasCustomerLiveSubscriptionItemConflict(ctx, gen.HasCustomerLiveSubscriptionItemConflictParams{
			MerchantID:    ic.sub.MerchantID,
			CustomerID:    ic.sub.CustomerID,
			ExcludeItemID: excludeItemID,
			ProductID:     product.ID,
			TierGroup:     product.TierGroup,
		})
		if err != nil {
			return nil, nil, "", nil, err
		}
		if conflict {
			return nil, nil, "", nil, apperr.New(http.StatusConflict, billing.CodeAlreadyOwned, "customer already holds this product or another product in its tier group")
		}
		line := ownership.Line{Product: product.ID, TierGroup: product.TierGroup, Key: ownership.Key(product.ID, product.TierGroup)}
		holders, err := ownership.Holders(ctx, q, ic.sub.MerchantID, ic.sub.CustomerID, []ownership.Line{line}, uuid.Nil, s.now())
		if err != nil {
			return nil, nil, "", nil, err
		}
		if len(holders) > 0 {
			return nil, nil, "", nil, apperr.New(http.StatusConflict, billing.CodeAlreadyOwned, "customer already holds this product or another product in its tier group")
		}
	}
	missing, err := invoices.MissingEntitlements(ctx, s.deps.db, s.deps.db.Gen(ctx), ic.sub.MerchantID, ic.sub.CustomerID, product, s.now())
	if err != nil {
		return nil, nil, "", nil, err
	}
	if len(missing) > 0 {
		return nil, nil, "", nil, apperr.New(http.StatusForbidden, billing.CodeEntitlementRequired, "the product sells only to customers who hold "+strings.Join(missing, ", "))
	}
	return price, product, stripePriceID, qty, nil
}

func (s *Collector) resolveProviderStripeRailItemID(ctx context.Context, sub *models.Subscription, item gen.BillingSubscriptionItem) (string, error) {
	if item.RailItemID != nil && strings.TrimSpace(*item.RailItemID) != "" {
		return strings.TrimSpace(*item.RailItemID), nil
	}
	changer, ok := rails.As[rails.StripeSubscriptionChangeAdapter](s.deps.railsRegistry, models.RailStripe)
	if !ok {
		return "", &TierChangeError{Code: billing.CodeSubscriptionChangeProviderConflict, Message: "subscription item is missing its Stripe rail_item_id; reconcile before mutating"}
	}
	mid, _ := merchant.Require(ctx)
	target := rails.PSPTarget{MerchantID: mid, ID: sub.PspID, Rail: models.RailStripe}
	state, err := changer.GetSubscriptionState(ctx, target, sub.RailSubscriptionID)
	if err != nil {
		return "", &TierChangeError{Code: billing.CodeSubscriptionChangeProviderConflict, Message: "subscription item is missing its Stripe rail_item_id and Stripe state could not be read"}
	}
	if item.PriceID != nil {
		if p, perr := s.deps.prices.GetByID(ctx, *item.PriceID); perr == nil {
			if wantStripePrice, ok := stripePriceIDForPSP(p, sub.PspID); ok {
				for _, si := range state.Items {
					if si.PriceID == wantStripePrice && si.ID != "" {
						return si.ID, nil
					}
				}
			}
		}
	}
	if item.IsPrimary && state.ItemID != "" {
		return state.ItemID, nil
	}
	return "", &TierChangeError{Code: billing.CodeSubscriptionChangeProviderConflict, Message: "subscription item is missing its Stripe rail_item_id; reconcile before mutating"}
}

func providerStripeItemActionKey(sub *models.Subscription, req SubscriptionItemRequest) string {
	scope := "customer:" + sub.CustomerID.String()
	if req.Staff {
		scope = "merchant"
	}
	return intents.StripeSubscriptionItemIdempotencyKey(sub.ID, scope+":"+strings.TrimSpace(req.IdempotencyKey))
}

func (s *Collector) replayProviderStripeItemMutation(ctx context.Context, req SubscriptionItemRequest, action string) (*billing.SubscriptionItemChange, bool, error) {
	if strings.TrimSpace(req.IdempotencyKey) == "" || s == nil || s.deps == nil || s.deps.db == nil {
		return nil, false, nil
	}
	sub, err := s.deps.subscriptions.GetByID(ctx, req.SubscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return nil, false, subscriptions.ErrSubscriptionNotFound
		}
		return nil, false, err
	}
	if req.CustomerID != uuid.Nil && sub.CustomerID != req.CustomerID {
		return nil, false, subscriptions.ErrSubscriptionNotFound
	}
	if !subscriptions.ProviderStripeMultiItemSupported(sub) {
		return nil, false, nil
	}
	key := providerStripeItemActionKey(sub, req)
	in, err := intents.NewStore(s.deps.db).GetByIdempotencyKey(ctx, key)
	if db.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var p StripeSubscriptionItemPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return nil, true, err
	}
	mismatch := apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused, "the Idempotency-Key was first sent with different parameters")
	if p.Action != action || p.SubscriptionID != req.SubscriptionID || p.RequestDigest != paidItemRequestDigest(req, action) {
		return nil, true, mismatch
	}
	resp, err := s.renderProviderStripeItemResponse(ctx, in, p)
	return resp, true, err
}

func (s *Collector) enqueueProviderStripeItemMutation(ctx context.Context, req SubscriptionItemRequest, sub *models.Subscription, p StripeSubscriptionItemPayload) (*billing.SubscriptionItemChange, error) {
	if s.deps.intents == nil {
		return nil, errors.New("durable action service unavailable")
	}
	if err := p.validate(); err != nil {
		return nil, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	origin := intents.OriginUser
	actor := sub.CustomerID.String()
	reason := "customer stripe subscription item " + p.Action
	if req.Staff {
		origin = intents.OriginAdmin
		actor = strings.TrimSpace(req.Invoker)
		reason = "staff stripe subscription item " + p.Action
	}
	if strings.TrimSpace(req.Reason) != "" {
		reason = strings.TrimSpace(req.Reason)
	}
	key := providerStripeItemActionKey(sub, req)
	var amt *int64
	if p.AmountDueNow > 0 {
		v := p.AmountDueNow
		amt = &v
	}
	runCtx := db.WithPSPID(ctx, sub.PspID)
	in, err := s.deps.intents.EnqueueOwnedAndExecute(runCtx, intents.EnqueueParams{
		MerchantID:     mid.UUID(),
		Provider:       string(models.RailStripe),
		PspID:          sub.PspID,
		IntentType:     intents.TypeStripeSubscriptionItem,
		SubscriptionID: &sub.ID,
		CustomerID:     &sub.CustomerID,
		PriceID:        p.PriceID,
		Amount:         amt,
		Currency:       p.Currency,
		Payload:        p,
		IdempotencyKey: key,
		NextAttemptAt:  s.now(),
		Origin:         origin,
		Actor:          actor,
		OriginReason:   reason,
	}, func(row gen.BillingAction) error {
		var existing StripeSubscriptionItemPayload
		if err := json.Unmarshal(row.Payload, &existing); err != nil {
			return err
		}
		if existing.Action != p.Action || existing.SubscriptionID != p.SubscriptionID || existing.RequestDigest != p.RequestDigest {
			return apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused, "the Idempotency-Key was first sent with different parameters")
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, intents.ErrSubscriptionOperationInFlight) {
			return nil, &TierChangeInFlightError{}
		}
		return nil, err
	}
	return s.renderProviderStripeItemResponse(ctx, in, p)
}

func (s *Collector) renderProviderStripeItemResponse(ctx context.Context, in gen.BillingAction, p StripeSubscriptionItemPayload) (*billing.SubscriptionItemChange, error) {
	itemID := billing.SubscriptionItemID(p.ItemID)
	end := p.PeriodEnd.UTC()
	money := moneyutil.Wire{}
	resp := &billing.SubscriptionItemChange{
		Effective:        "now",
		SubscriptionID:   billing.SubscriptionID(p.SubscriptionID),
		ItemID:           &itemID,
		Rail:             billing.RailStripe,
		Currency:         catalogwire.Currency(p.Currency),
		AmountDueNow:     money.Amount(p.AmountDueNow, p.Currency),
		NextChargeAmount: money.Amount(p.NextChargeAmount, p.Currency),
		NextChargeDate:   &end,
	}
	if money.Err != nil {
		return nil, money.Err
	}

	switch in.Status {
	case intents.StatusSucceeded:
		resp.Status = "succeeded"
		resp.Message = intents.EvidenceString(in, "message")
		if resp.Message == "" {
			resp.Message = providerStripeItemSuccessMessage(p)
		}
		if p.Action != providerStripeItemActionRemove {
			if view, err := s.loadSingleItemView(ctx, p.SubscriptionID, p.ItemID); err == nil {
				resp.Item = view
			}
		}
		return resp, nil

	case intents.StatusFailedTerminal, intents.StatusExpired, intents.StatusSuperseded, intents.StatusDiscarded:
		var ev struct {
			Declined      bool   `json:"declined"`
			Refusal       string `json:"refusal"`
			RefusalCode   string `json:"refusal_code"`
			RefusalStatus int    `json:"refusal_status"`
		}
		_ = json.Unmarshal(in.ResultEvidence, &ev)
		if ev.Declined {
			return nil, &TierChangeDeclinedError{Rail: string(models.RailStripe), FailureCode: ev.RefusalCode, Reason: operationReason(in), Message: operationFailure(in).Message}
		}
		return nil, tierChangeRefused(in, string(models.RailStripe), ev.RefusalStatus, ev.RefusalCode)

	default:
		resp.Status = "processing"
		resp.Message = "The Stripe subscription item change is staged or in progress; retry with the same Idempotency-Key to read the result"
		return resp, nil
	}
}

func (s *Collector) addProviderStripeItem(ctx context.Context, ic *itemContext, req SubscriptionItemRequest, proration string) (*billing.SubscriptionItemChange, error) {
	if len(ic.liveItems) >= billing.MaxSubscriptionItems {
		return nil, subscriptions.ErrSubscriptionItemLimitExceeded
	}
	price, product, stripePriceID, qty, err := s.validateProviderStripeItemPriceAndProduct(ctx, ic, *req.PriceID, req.Quantity, nil)
	if err != nil {
		return nil, err
	}
	now := s.now().UTC().Truncate(time.Microsecond)
	recurring, err := subscriptions.SeatAmount(price.Amount, qty)
	if err != nil {
		return nil, err
	}
	var amountDueNow int64
	if proration != "none" {
		amountDueNow, err = QuoteSeatIncrease(PriceAmount{Micros: recurring, Currency: price.Currency}, *ic.sub.CurrentPeriodStartsAt, *ic.sub.CurrentPeriodEndsAt, now)
		if err != nil {
			return nil, err
		}
	}
	if req.Staff && amountDueNow > 0 {
		return nil, errStaffProviderCharge
	}
	nextTotal, err := ic.projectedNextRenewalAmount(nil, false, nil, nil, price, qty)
	if err != nil {
		return nil, err
	}
	pid := price.ID
	prodID := product.ID
	payload := StripeSubscriptionItemPayload{
		Action:               subscriptions.ItemMutationAdd,
		SubscriptionID:       ic.sub.ID,
		CustomerID:           ic.sub.CustomerID,
		StripeSubscriptionID: ic.sub.RailSubscriptionID,
		ItemID:               uuidutil.NewV7(),
		PriceID:              &pid,
		ProductID:            &prodID,
		ProductName:          product.DisplayName,
		StripePriceID:        stripePriceID,
		Quantity:             subscriptions.CloneQuantity(qty),
		ProrationBehavior:    proration,
		Currency:             price.Currency,
		AmountDueNow:         amountDueNow,
		NextChargeAmount:     nextTotal,
		PeriodEnd:            ic.sub.CurrentPeriodEndsAt.UTC().Truncate(time.Microsecond),
		RequestDigest:        paidItemRequestDigest(req, subscriptions.ItemMutationAdd),
		Reason:               strings.TrimSpace(req.Reason),
		Staff:                ic.staff,
	}
	return s.enqueueProviderStripeItemMutation(ctx, req, ic.sub, payload)
}

func (s *Collector) updateProviderStripeItem(ctx context.Context, ic *itemContext, targetItem gen.BillingSubscriptionItem, currentPrice *models.Price, req SubscriptionItemRequest, proration string) (*billing.SubscriptionItemChange, error) {
	if req.CancelScheduledChange {
		return nil, apperr.Conflictf("item has no scheduled change")
	}
	if req.Effective == "period_end" {
		return nil, apperr.Invalidf("provider-billed Stripe item updates apply immediately; omit effective or use effective=now").WithParam("effective")
	}
	currentQty := models.DerefIntPtr(targetItem.Quantity)
	targetPriceRef := currentPrice.PublicID
	if req.PriceID != nil && !req.PriceID.IsZero() {
		targetPriceRef = *req.PriceID
	}
	effectiveQty := req.Quantity
	if effectiveQty == nil && currentQty != nil {
		effectiveQty = subscriptions.CloneQuantity(currentQty)
	}
	excludeID := targetItem.ID
	targetPrice, targetProduct, stripePriceID, newQty, err := s.validateProviderStripeItemPriceAndProduct(ctx, ic, targetPriceRef, effectiveQty, &excludeID)
	if err != nil {
		return nil, err
	}
	if !targetItem.IsPrimary && targetProduct.ID != targetItem.ProductID {
		return nil, apperr.Conflictf("changing a non-primary item to a different product is not supported; remove the item and add the new product instead").WithParam("price_id")
	}
	if targetPrice.ID == currentPrice.ID && subscriptions.SameQuantity(newQty, currentQty) {
		return nil, errNothingToChange
	}
	railItemID, err := s.resolveProviderStripeRailItemID(ctx, ic.sub, targetItem)
	if err != nil {
		return nil, err
	}
	oldRecurring, err := subscriptions.SeatAmount(currentPrice.Amount, currentQty)
	if err != nil {
		return nil, err
	}
	newRecurring, err := subscriptions.SeatAmount(targetPrice.Amount, newQty)
	if err != nil {
		return nil, err
	}
	now := s.now().UTC().Truncate(time.Microsecond)
	var amountDueNow int64
	if proration != "none" && newRecurring > oldRecurring {
		amountDueNow, err = QuoteSeatIncrease(PriceAmount{Micros: newRecurring - oldRecurring, Currency: targetPrice.Currency}, *ic.sub.CurrentPeriodStartsAt, *ic.sub.CurrentPeriodEndsAt, now)
		if err != nil {
			return nil, err
		}
	}
	if req.Staff && amountDueNow > 0 {
		return nil, errStaffProviderCharge
	}
	nextTotal, err := ic.projectedNextRenewalAmount(&targetItem.ID, false, targetPrice, newQty, nil, nil)
	if err != nil {
		return nil, err
	}
	fromPID := currentPrice.ID
	toPID := targetPrice.ID
	toProdID := targetProduct.ID
	payload := StripeSubscriptionItemPayload{
		Action:               subscriptions.ItemMutationUpdate,
		SubscriptionID:       ic.sub.ID,
		CustomerID:           ic.sub.CustomerID,
		StripeSubscriptionID: ic.sub.RailSubscriptionID,
		ItemID:               targetItem.ID,
		RailItemID:           railItemID,
		PriceID:              &toPID,
		ProductID:            &toProdID,
		ProductName:          targetProduct.DisplayName,
		StripePriceID:        stripePriceID,
		FromPriceID:          &fromPID,
		FromQuantity:         subscriptions.CloneQuantity(currentQty),
		Quantity:             subscriptions.CloneQuantity(newQty),
		ProrationBehavior:    proration,
		Currency:             targetPrice.Currency,
		AmountDueNow:         amountDueNow,
		NextChargeAmount:     nextTotal,
		PeriodEnd:            ic.sub.CurrentPeriodEndsAt.UTC().Truncate(time.Microsecond),
		RequestDigest:        paidItemRequestDigest(req, subscriptions.ItemMutationUpdate),
		Reason:               strings.TrimSpace(req.Reason),
		Staff:                ic.staff,
	}
	return s.enqueueProviderStripeItemMutation(ctx, req, ic.sub, payload)
}

func (s *Collector) removeProviderStripeItem(ctx context.Context, ic *itemContext, targetItem gen.BillingSubscriptionItem, req SubscriptionItemRequest) (*billing.SubscriptionItemChange, error) {
	if targetItem.IsPrimary {
		return nil, subscriptions.ErrSubscriptionItemCannotRemovePrimary
	}
	if !req.Staff && req.RevokeAccess {
		return nil, apperr.New(http.StatusForbidden, billing.CodeResourceAccessDenied, "only merchant staff can revoke access when removing an item")
	}
	if req.Effective == "period_end" {
		return nil, apperr.Invalidf("provider-billed Stripe item removals apply immediately; omit effective or use effective=now").WithParam("effective")
	}
	railItemID, err := s.resolveProviderStripeRailItemID(ctx, ic.sub, targetItem)
	if err != nil {
		return nil, err
	}
	nextTotal, err := ic.projectedNextRenewalAmount(&targetItem.ID, true, nil, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	payload := StripeSubscriptionItemPayload{
		Action:               providerStripeItemActionRemove,
		SubscriptionID:       ic.sub.ID,
		CustomerID:           ic.sub.CustomerID,
		StripeSubscriptionID: ic.sub.RailSubscriptionID,
		ItemID:               targetItem.ID,
		RailItemID:           railItemID,
		FromPriceID:          targetItem.PriceID,
		FromQuantity:         models.DerefIntPtr(targetItem.Quantity),
		ProrationBehavior:    "none",
		RevokeAccess:         req.RevokeAccess,
		Currency:             ic.primaryPrice.Currency,
		AmountDueNow:         0,
		NextChargeAmount:     nextTotal,
		PeriodEnd:            ic.sub.CurrentPeriodEndsAt.UTC().Truncate(time.Microsecond),
		RequestDigest:        paidItemRequestDigest(req, providerStripeItemActionRemove),
		Reason:               strings.TrimSpace(req.Reason),
		Staff:                ic.staff,
	}
	return s.enqueueProviderStripeItemMutation(ctx, req, ic.sub, payload)
}

func (s *Collector) previewProviderStripeItem(ctx context.Context, ic *itemContext, req SubscriptionItemRequest) (*billing.SubscriptionItemChangePreview, error) {
	now := s.now().UTC().Truncate(time.Microsecond)
	end := ic.sub.CurrentPeriodEndsAt.UTC()
	money := moneyutil.Wire{}
	switch strings.TrimSpace(req.Action) {
	case "add":
		proration, err := validateProrationBehavior(req.ProrationBehavior, req.Staff)
		if err != nil {
			return nil, err
		}
		if req.PriceID == nil || req.PriceID.IsZero() {
			return nil, apperr.Invalidf("price_id is required").WithParam("price_id")
		}
		if len(ic.liveItems) >= billing.MaxSubscriptionItems {
			return nil, subscriptions.ErrSubscriptionItemLimitExceeded
		}
		price, _, _, qty, err := s.validateProviderStripeItemPriceAndProduct(ctx, ic, *req.PriceID, req.Quantity, nil)
		if err != nil {
			return nil, err
		}
		recurring, err := subscriptions.SeatAmount(price.Amount, qty)
		if err != nil {
			return nil, err
		}
		var dueNow int64
		if proration != "none" {
			dueNow, err = QuoteSeatIncrease(PriceAmount{Micros: recurring, Currency: price.Currency}, *ic.sub.CurrentPeriodStartsAt, *ic.sub.CurrentPeriodEndsAt, now)
			if err != nil {
				return nil, err
			}
		}
		nextTotal, err := ic.projectedNextRenewalAmount(nil, false, nil, nil, price, qty)
		if err != nil {
			return nil, err
		}
		pid := price.PublicID
		return &billing.SubscriptionItemChangePreview{
			Effective:        "now",
			PriceID:          &pid,
			Quantity:         subscriptions.CloneQuantity(qty),
			Rail:             billing.RailStripe,
			Currency:         catalogwire.Currency(price.Currency),
			AmountDueNow:     money.Amount(dueNow, price.Currency),
			NextChargeAmount: money.Amount(nextTotal, price.Currency),
			NextChargeDate:   &end,
		}, money.Err

	case "update":
		if req.ItemID == uuid.Nil {
			return nil, apperr.Invalidf("item_id is required").WithParam("item_id")
		}
		proration, err := validateProrationBehavior(req.ProrationBehavior, req.Staff)
		if err != nil {
			return nil, err
		}
		var targetItem *gen.BillingSubscriptionItem
		for i := range ic.liveItems {
			if ic.liveItems[i].ID == req.ItemID {
				targetItem = &ic.liveItems[i]
				break
			}
		}
		if targetItem == nil {
			return nil, subscriptions.ErrSubscriptionItemNotFound
		}
		if targetItem.PriceID == nil {
			return nil, ErrTierChangeCycleUnknown
		}
		currentPrice := ic.itemPrices[*targetItem.PriceID]
		if targetItem.IsPrimary && req.PriceID != nil && !req.PriceID.IsZero() {
			handled, _, chPrev, resolvedPrice, resolvedQty, err := s.preparePrimaryItemPriceChange(ctx, ic, *targetItem, currentPrice, req, proration)
			if err != nil {
				return nil, err
			}
			if handled {
				nextTotal, err := ic.projectedNextRenewalAmount(&targetItem.ID, false, resolvedPrice, resolvedQty, nil, nil)
				if err != nil {
					return nil, err
				}
				itemIDWire := billing.SubscriptionItemID(targetItem.ID)
				pid := resolvedPrice.PublicID
				return &billing.SubscriptionItemChangePreview{
					Effective:        chPrev.Effective,
					ItemID:           &itemIDWire,
					PriceID:          &pid,
					Quantity:         subscriptions.CloneQuantity(chPrev.Quantity),
					Rail:             chPrev.Rail,
					Currency:         chPrev.Currency,
					AmountDueNow:     chPrev.AmountDueNow,
					NextChargeAmount: money.Amount(nextTotal, resolvedPrice.Currency),
					NextChargeDate:   chPrev.NextChargeDate,
					Message:          chPrev.Message,
				}, money.Err
			}
		}
		if req.Effective == "period_end" {
			return nil, apperr.Invalidf("provider-billed Stripe item updates apply immediately; omit effective or use effective=now").WithParam("effective")
		}
		currentQty := models.DerefIntPtr(targetItem.Quantity)
		targetPriceRef := currentPrice.PublicID
		if req.PriceID != nil && !req.PriceID.IsZero() {
			targetPriceRef = *req.PriceID
		}
		effectiveQty := req.Quantity
		if effectiveQty == nil && currentQty != nil {
			effectiveQty = subscriptions.CloneQuantity(currentQty)
		}
		excludeID := targetItem.ID
		targetPrice, targetProduct, _, newQty, err := s.validateProviderStripeItemPriceAndProduct(ctx, ic, targetPriceRef, effectiveQty, &excludeID)
		if err != nil {
			return nil, err
		}
		if !targetItem.IsPrimary && targetProduct.ID != targetItem.ProductID {
			return nil, apperr.Conflictf("changing a non-primary item to a different product is not supported; remove the item and add the new product instead").WithParam("price_id")
		}
		oldRecurring, err := subscriptions.SeatAmount(currentPrice.Amount, currentQty)
		if err != nil {
			return nil, err
		}
		newRecurring, err := subscriptions.SeatAmount(targetPrice.Amount, newQty)
		if err != nil {
			return nil, err
		}
		var dueNow int64
		if proration != "none" && newRecurring > oldRecurring {
			dueNow, err = QuoteSeatIncrease(PriceAmount{Micros: newRecurring - oldRecurring, Currency: targetPrice.Currency}, *ic.sub.CurrentPeriodStartsAt, *ic.sub.CurrentPeriodEndsAt, now)
			if err != nil {
				return nil, err
			}
		}
		nextTotal, err := ic.projectedNextRenewalAmount(&targetItem.ID, false, targetPrice, newQty, nil, nil)
		if err != nil {
			return nil, err
		}
		itemIDWire := billing.SubscriptionItemID(targetItem.ID)
		pid := targetPrice.PublicID
		return &billing.SubscriptionItemChangePreview{
			Effective:        "now",
			ItemID:           &itemIDWire,
			PriceID:          &pid,
			Quantity:         subscriptions.CloneQuantity(newQty),
			Rail:             billing.RailStripe,
			Currency:         catalogwire.Currency(targetPrice.Currency),
			AmountDueNow:     money.Amount(dueNow, targetPrice.Currency),
			NextChargeAmount: money.Amount(nextTotal, targetPrice.Currency),
			NextChargeDate:   &end,
		}, money.Err

	case "remove":
		if req.ItemID == uuid.Nil {
			return nil, apperr.Invalidf("item_id is required").WithParam("item_id")
		}
		if req.Effective == "period_end" {
			return nil, apperr.Invalidf("provider-billed Stripe item removals apply immediately; omit effective or use effective=now").WithParam("effective")
		}
		var targetItem *gen.BillingSubscriptionItem
		for i := range ic.liveItems {
			if ic.liveItems[i].ID == req.ItemID {
				targetItem = &ic.liveItems[i]
				break
			}
		}
		if targetItem == nil {
			return nil, subscriptions.ErrSubscriptionItemNotFound
		}
		if targetItem.IsPrimary {
			return nil, subscriptions.ErrSubscriptionItemCannotRemovePrimary
		}
		nextTotal, err := ic.projectedNextRenewalAmount(&targetItem.ID, true, nil, nil, nil, nil)
		if err != nil {
			return nil, err
		}
		itemIDWire := billing.SubscriptionItemID(targetItem.ID)
		return &billing.SubscriptionItemChangePreview{
			Effective:        "now",
			ItemID:           &itemIDWire,
			Rail:             billing.RailStripe,
			Currency:         catalogwire.Currency(ic.primaryPrice.Currency),
			AmountDueNow:     "0",
			NextChargeAmount: money.Amount(nextTotal, ic.primaryPrice.Currency),
			NextChargeDate:   &end,
		}, money.Err

	default:
		return nil, apperr.Invalidf("action must be add, update, or remove").WithParam("action")
	}
}
