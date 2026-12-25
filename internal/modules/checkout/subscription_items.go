package checkout

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/ownership"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// SubscriptionItemRequest is the shared context for engine subscription item
// mutations and previews across merchant staff and customer routes.
type SubscriptionItemRequest struct {
	SubscriptionID        uuid.UUID
	ItemID                uuid.UUID // update / remove / preview
	CustomerID            uuid.UUID // non-zero on customer /v1/me/... routes
	Staff                 bool
	Invoker               string
	Reason                string
	IdempotencyKey        string
	Payer                 *billingauth.Payer
	Action                string // add | update | remove (for preview)
	PriceID               *billing.PriceID
	Quantity              *int
	Effective             string // "" | "now" | "period_end"
	ProrationBehavior     string // "" | "create_prorations" | "none"
	CancelScheduledChange bool
	RevokeAccess          bool
}

type itemContext struct {
	sub                 *models.Subscription
	primaryPrice        *models.Price
	pendingPrimaryPrice *models.Price
	liveItems           []gen.BillingSubscriptionItem
	itemPrices          map[uuid.UUID]*models.Price
	charged             *uuid.UUID
	staff               *subscriptions.StaffChange
}

func (s *Collector) loadItemContext(ctx context.Context, subID, customerID uuid.UUID, staff bool, invoker, reason string) (*itemContext, error) {
	if s == nil || s.deps == nil || s.deps.db == nil || s.deps.subscriptions == nil || s.deps.prices == nil || s.deps.products == nil {
		return nil, errors.New("subscription item services unavailable")
	}
	sub, err := s.deps.subscriptions.GetByID(ctx, subID)
	if err != nil {
		if db.IsNotFound(err) {
			return nil, subscriptions.ErrSubscriptionNotFound
		}
		return nil, err
	}
	if customerID != uuid.Nil && sub.CustomerID != customerID {
		return nil, subscriptions.ErrSubscriptionNotFound
	}
	if !subscriptions.MultiItemSupported(sub) {
		return nil, subscriptions.ErrSubscriptionMultiItemUnsupported
	}
	if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd || sub.CanceledAt != nil || sub.DeletionScheduledAt != nil {
		return nil, subscriptions.ErrSubscriptionNotActive
	}
	if sub.CurrentPeriodStartsAt == nil || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.After(*sub.CurrentPeriodStartsAt) {
		return nil, ErrTierChangePeriodUnknown
	}
	if !sub.CurrentPeriodEndsAt.After(s.now()) {
		return nil, errTierChangeRenewalDue
	}
	if sub.PriceID == uuid.Nil {
		return nil, ErrTierChangeCycleUnknown
	}
	primaryPrice, err := s.deps.prices.GetByID(ctx, sub.PriceID)
	if err != nil {
		return nil, err
	}
	liveItems, err := s.deps.db.Gen(ctx).ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
	})
	if err != nil {
		return nil, err
	}
	priceIDs := make([]uuid.UUID, 0, len(liveItems)*2+1)
	if sub.Pending != nil && sub.Pending.PriceID != uuid.Nil {
		priceIDs = append(priceIDs, sub.Pending.PriceID)
	}
	for _, it := range liveItems {
		if it.PriceID != nil {
			priceIDs = append(priceIDs, *it.PriceID)
		}
		if it.PendingPriceID != nil {
			priceIDs = append(priceIDs, *it.PendingPriceID)
		}
	}
	itemPrices := map[uuid.UUID]*models.Price{primaryPrice.ID: primaryPrice}
	if len(priceIDs) > 0 {
		loaded, err := s.deps.prices.GetWithProductByIDs(ctx, priceIDs)
		if err != nil {
			return nil, err
		}
		for id, p := range loaded {
			itemPrices[id] = p
		}
	}
	var pendingPrimaryPrice *models.Price
	if sub.Pending != nil && sub.Pending.PriceID != uuid.Nil {
		pendingPrimaryPrice = itemPrices[sub.Pending.PriceID]
	}
	charged, err := subscriptions.PaymentMethodOf(ctx, s.deps.db.Gen(ctx), sub)
	if err != nil {
		return nil, err
	}
	var sc *subscriptions.StaffChange
	if staff {
		sc = &subscriptions.StaffChange{Invoker: strings.TrimSpace(invoker), Reason: strings.TrimSpace(reason)}
	}
	return &itemContext{
		sub:                 sub,
		primaryPrice:        primaryPrice,
		pendingPrimaryPrice: pendingPrimaryPrice,
		liveItems:           liveItems,
		itemPrices:          itemPrices,
		charged:             charged,
		staff:               sc,
	}, nil
}

func (s *Collector) validateItemPriceAndProduct(ctx context.Context, ic *itemContext, ref billing.PriceID, reqQty *int, excludeItemID *uuid.UUID) (*models.Price, *models.Product, *int, error) {
	if ref.IsZero() {
		return nil, nil, nil, apperr.Invalidf("price_id is required").WithParam("price_id")
	}
	price, err := catalog.ResolveReference(ctx, s.deps.prices, "", ref.String())
	if err != nil {
		if db.IsNotFound(err) {
			return nil, nil, nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "price not found").WithParam("price_id")
		}
		return nil, nil, nil, err
	}
	if price.Metered != nil {
		return nil, nil, nil, &TierChangeError{Code: billing.CodeSubscriptionChangeTargetInactive, Message: "only a fixed recurring price can be added as a subscription item"}
	}
	if price.CustomerAmount != nil || price.Amount <= 0 {
		return nil, nil, nil, apperr.Invalidf("subscription item price must have a fixed positive amount").WithParam("price_id")
	}
	if !hasValidRecurringCycle(price) {
		return nil, nil, nil, ErrTierChangeCycleUnknown
	}
	product, err := s.deps.products.GetByID(ctx, price.ProductID)
	if err != nil {
		if db.IsNotFound(err) {
			return nil, nil, nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "product not found").WithParam("price_id")
		}
		return nil, nil, nil, err
	}
	if price.Archived || price.ProviderRetired || price.ProviderOwned || !product.IsPurchasable() {
		return nil, nil, nil, &TierChangeError{Code: billing.CodeSubscriptionChangeTargetInactive, Message: "price or product is not available"}
	}
	if product.CreditGrant != nil {
		return nil, nil, nil, subscriptions.ErrSubscriptionItemCreditUnsupported
	}
	if err := RequireSameCurrency(PriceAmountOf(ic.primaryPrice), PriceAmountOf(price)); err != nil {
		return nil, nil, nil, err
	}
	if !subscriptions.SamePriceCadence(ic.primaryPrice, price) {
		return nil, nil, nil, subscriptions.ErrSubscriptionItemCadenceMismatch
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
		return nil, nil, nil, subscriptions.ErrSubscriptionItemCadenceMismatch
	}
	var qty *int
	if price.Quantity == nil {
		if reqQty != nil {
			return nil, nil, nil, errQuantityNotAllowed
		}
	} else {
		q := price.Quantity.Min
		if reqQty != nil {
			q = *reqQty
		}
		if !price.Quantity.Allows(q) {
			return nil, nil, nil, apperr.Invalidf("quantity must be between %d and %d for this price", price.Quantity.Min, price.Quantity.Max).WithParam("quantity")
		}
		qty = &q
	}

	// Check ownership and tier-group uniqueness across live subscription items
	// and other live holdings of this customer.
	sameProductAsExcluded := false
	if excludeItemID != nil {
		for _, it := range ic.liveItems {
			if it.ID == *excludeItemID && it.ProductID == product.ID {
				sameProductAsExcluded = true
				break
			}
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
			return nil, nil, nil, err
		}
		if conflict {
			return nil, nil, nil, apperr.New(http.StatusConflict, billing.CodeAlreadyOwned, "customer already holds this product or another product in its tier group")
		}
		line := ownership.Line{Product: product.ID, TierGroup: product.TierGroup, Key: ownership.Key(product.ID, product.TierGroup)}
		holders, err := ownership.Holders(ctx, q, ic.sub.MerchantID, ic.sub.CustomerID, []ownership.Line{line}, uuid.Nil, s.now())
		if err != nil {
			return nil, nil, nil, err
		}
		if len(holders) > 0 {
			return nil, nil, nil, apperr.New(http.StatusConflict, billing.CodeAlreadyOwned, "customer already holds this product or another product in its tier group")
		}
	}
	missing, err := invoices.MissingEntitlements(ctx, s.deps.db, s.deps.db.Gen(ctx), ic.sub.MerchantID, ic.sub.CustomerID, product, s.now())
	if err != nil {
		return nil, nil, nil, err
	}
	if len(missing) > 0 {
		return nil, nil, nil, apperr.New(http.StatusForbidden, billing.CodeEntitlementRequired, "the product sells only to customers who hold "+strings.Join(missing, ", "))
	}
	return price, product, qty, nil
}

func (s *Collector) computeItemAdjustmentTax(ctx context.Context, sub *models.Subscription, price *models.Price, product *models.Product, qty *int, subtotal int64) (*tax.Calculation, error) {
	if subtotal <= 0 {
		return nil, nil
	}
	cfg, ok, err := merchantconfig.NewStore(s.deps.db).Get(ctx)
	if err != nil {
		return nil, err
	}
	if !ok || cfg.Tax.Mode == "" || cfg.Tax.Mode == billing.TaxModeNone {
		return nil, nil
	}
	q := s.deps.db.Gen(ctx)
	var (
		custAddr  *billing.TaxAddress
		custTaxID *billing.TaxID
		exempt    = billing.TaxExemptNone
	)
	if cust, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: sub.MerchantID, ID: sub.CustomerID}); err == nil {
		custAddr = tax.ParseStoredAddress(cust.TaxAddress)
		custTaxID = tax.TaxIDFromCustomer(cust.TaxIDType, cust.TaxIDValue)
		if e := billing.TaxExempt(cust.TaxExempt); e.Valid() {
			exempt = e
		}
	} else if !db.IsNotFound(err) {
		return nil, err
	}
	if custAddr == nil {
		if raw, err := q.GetSubscriptionLastInvoiceTaxAddress(ctx, gen.GetSubscriptionLastInvoiceTaxAddressParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
		}); err == nil && len(raw) > 0 {
			custAddr = tax.ParseStoredAddress(raw)
		} else if err != nil && !db.IsNotFound(err) {
			return nil, err
		}
	}
	custName, custEmail := tax.LoadCustomerContact(ctx, q, sub.MerchantID, sub.CustomerID)
	taxInput := tax.Input{
		MerchantID:    sub.MerchantID,
		CustomerID:    sub.CustomerID,
		Currency:      price.Currency,
		CustomerIP:    tax.CustomerIPFromContext(ctx),
		CustomerName:  custName,
		CustomerEmail: custEmail,
		Valuator:      tax.ValuatorFrom(s.deps.db.TaxValuator()),
		Address:       custAddr,
		CustomerTaxID: custTaxID,
		TaxExempt:     exempt,
		Lines: []tax.LineInput{{
			Position:      0,
			ProductID:     product.ID,
			ProductKey:    product.Key,
			PriceID:       price.PublicID,
			TaxCode:       models.DerefStr(product.TaxCode),
			Description:   product.DisplayName,
			Quantity:      subscriptions.SeatCount(qty),
			TaxableAmount: subtotal,
		}},
	}
	// External tax calculation runs strictly outside any Postgres transaction.
	if cfg.Tax.Mode == billing.TaxModeExternal {
		return tax.Calculate(ctx, nil, s.deps.db.Log, cfg.Tax, s.deps.db.TaxCalculator(), taxInput)
	}
	return tax.Calculate(ctx, q, s.deps.db.Log, cfg.Tax, nil, taxInput)
}

// projectedNextRenewalAmount computes the total pre-discount/pre-tax renewal
// amount across all live items with an optional override applied for one item.
func (ic *itemContext) projectedNextRenewalAmount(overrideItemID *uuid.UUID, overrideRemoved bool, overridePrice *models.Price, overrideQty *int, addedPrice *models.Price, addedQty *int) (int64, error) {
	var total int64
	for _, it := range ic.liveItems {
		if overrideItemID != nil && it.ID == *overrideItemID {
			if overrideRemoved {
				continue
			}
			p := overridePrice
			if p == nil && it.PriceID != nil {
				p = ic.itemPrices[*it.PriceID]
			}
			if p == nil {
				continue
			}
			amt, err := subscriptions.SeatAmount(p.Amount, overrideQty)
			if err != nil {
				return 0, err
			}
			total += amt
			continue
		}
		if it.PendingRemove {
			continue
		}
		var p *models.Price
		if it.PendingPriceID != nil {
			p = ic.itemPrices[*it.PendingPriceID]
		} else if it.PriceID != nil {
			p = ic.itemPrices[*it.PriceID]
		}
		if p == nil {
			continue
		}
		qty := models.DerefIntPtr(it.Quantity)
		if it.PendingQuantity != nil {
			q := int(*it.PendingQuantity)
			qty = &q
		}
		amt, err := subscriptions.SeatAmount(p.Amount, qty)
		if err != nil {
			return 0, err
		}
		total += amt
	}
	if addedPrice != nil {
		amt, err := subscriptions.SeatAmount(addedPrice.Amount, addedQty)
		if err != nil {
			return 0, err
		}
		total += amt
	}
	return total, nil
}

func (s *Collector) loadSingleItemView(ctx context.Context, subID, itemID uuid.UUID) (*billing.SubscriptionItem, error) {
	sub, err := s.deps.subscriptions.GetByID(ctx, subID)
	if err != nil {
		return nil, err
	}
	if err := subscriptions.LoadSubscriptionItems(ctx, s.deps.db, []*models.Subscription{sub}); err != nil {
		return nil, err
	}
	for i := range sub.Items {
		if sub.Items[i].ID == billing.SubscriptionItemID(itemID) {
			v := sub.Items[i]
			return &v, nil
		}
	}
	return nil, nil
}

func itemChangeKey(customerID uuid.UUID, key string) string {
	return tierChangeIdempotencyKey(customerID.String(), key)
}

func itemAccessDurationHours(sub *models.Subscription, price *models.Price) *int {
	if price.AccessDurationHours != nil || price.ProviderAccessDefault {
		return price.AccessDurationHours
	}
	if price.BillingIntervalMonths != nil && sub.CurrentPeriodStartsAt != nil && sub.CurrentPeriodEndsAt != nil {
		if h := int(sub.CurrentPeriodEndsAt.Sub(*sub.CurrentPeriodStartsAt) / time.Hour); h > 0 {
			return &h
		}
	}
	return price.AccessDurationHours
}

func paidItemRequestDigest(req SubscriptionItemRequest, action string) string {
	var priceStr string
	if req.PriceID != nil && !req.PriceID.IsZero() {
		priceStr = req.PriceID.String()
	}
	raw, _ := json.Marshal(struct {
		Action                string    `json:"action"`
		SubscriptionID        uuid.UUID `json:"subscription_id"`
		ItemID                uuid.UUID `json:"item_id,omitempty"`
		PriceID               string    `json:"price_id,omitempty"`
		Quantity              *int      `json:"quantity,omitempty"`
		Effective             string    `json:"effective,omitempty"`
		ProrationBehavior     string    `json:"proration_behavior,omitempty"`
		RevokeAccess          bool      `json:"revoke_access,omitempty"`
		CancelScheduledChange bool      `json:"cancel_scheduled_change,omitempty"`
		Staff                 bool      `json:"staff,omitempty"`
	}{
		Action:                action,
		SubscriptionID:        req.SubscriptionID,
		ItemID:                req.ItemID,
		PriceID:               priceStr,
		Quantity:              req.Quantity,
		Effective:             strings.TrimSpace(req.Effective),
		ProrationBehavior:     strings.TrimSpace(req.ProrationBehavior),
		RevokeAccess:          req.RevokeAccess,
		CancelScheduledChange: req.CancelScheduledChange,
		Staff:                 req.Staff,
	})
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%x", sum)
}

func (s *Collector) replayPaidItemMutation(ctx context.Context, req SubscriptionItemRequest, action string) (*billing.SubscriptionItemChange, bool, error) {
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
	key := InitialMembershipIdempotencyKey(itemChangeKey(sub.CustomerID, req.IdempotencyKey))
	in, err := intents.NewStore(s.deps.db).GetByIdempotencyKey(ctx, key)
	if db.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	p, err := subscriptions.DecodeInitialMembershipPayload(in)
	if err != nil {
		return nil, true, err
	}
	mismatch := apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused, "the Idempotency-Key was first sent with different parameters")
	if p.Terms.ItemChange == nil || p.Terms.SubscriptionID != req.SubscriptionID || p.Terms.ItemChange.Action != action || req.CancelScheduledChange {
		return nil, true, mismatch
	}
	if p.ItemRequestDigest != "" {
		if p.ItemRequestDigest != paidItemRequestDigest(req, action) {
			return nil, true, mismatch
		}
	} else {
		if action == subscriptions.ItemMutationUpdate && req.ItemID != uuid.Nil && p.Terms.ItemChange.ItemID != req.ItemID {
			return nil, true, mismatch
		}
		if req.PriceID != nil && !req.PriceID.IsZero() && p.RequestedPrice != "" && p.RequestedPrice != req.PriceID.String() {
			return nil, true, mismatch
		}
		if !subscriptions.SameQuantity(req.Quantity, p.Terms.Quantity) {
			return nil, true, mismatch
		}
	}
	if !req.Staff && s.deps.intents != nil && (in.Status == intents.StatusPending || in.Status == intents.StatusFailedRetryable) {
		psp := derefUUID(in.PspID)
		runCtx := db.WithPSPID(ctx, psp)
		if in, err = s.deps.intents.EnqueueAndExecute(runCtx, intents.EnqueueParams{
			MerchantID: in.MerchantID, Provider: in.Rail, PspID: psp,
			SubscriptionID: in.SubscriptionID, PriceID: in.PriceID, IntentType: in.IntentType,
			Payload: json.RawMessage(in.Payload), IdempotencyKey: in.IdempotencyKey,
			NextAttemptAt: s.now(), Origin: intents.Origin(in.Origin), OriginReason: "resume subscription item mutation",
		}); err != nil {
			return nil, true, err
		}
	}
	resp, err := s.renderPaidItemMutationResponse(ctx, in, req.Payer)
	return resp, true, err
}

func (s *Collector) renderPaidItemMutationResponse(ctx context.Context, in gen.BillingAction, payer *billingauth.Payer) (*billing.SubscriptionItemChange, error) {
	p, err := subscriptions.DecodeInitialMembershipPayload(in)
	if err != nil {
		return nil, err
	}
	if p.Terms.ItemChange == nil {
		return nil, fmt.Errorf("action %s is not a subscription item mutation", in.ID)
	}
	mut := p.Terms.ItemChange
	itemID := billing.SubscriptionItemID(mut.ItemID)
	end := p.Terms.PeriodEnd.UTC()
	money := moneyutil.Wire{}
	resp := &billing.SubscriptionItemChange{
		Effective:      "now",
		SubscriptionID: billing.SubscriptionID(p.Terms.SubscriptionID),
		ItemID:         &itemID,
		Rail:           billing.Rail(in.Rail),
		Currency:       catalogwire.Currency(p.Terms.Currency),
		AmountDueNow:   money.Amount(p.Terms.Amount, p.Terms.Currency),
		NextChargeDate: &end,
	}
	if mut.TaxAmount > 0 {
		resp.TaxAmount = money.Amount(mut.TaxAmount, p.Terms.Currency)
	}
	if sub, subErr := s.deps.subscriptions.GetByID(ctx, p.Terms.SubscriptionID); subErr == nil {
		if live, lerr := s.deps.db.Gen(ctx).ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
			MerchantID: sub.MerchantID, SubscriptionID: sub.ID,
		}); lerr == nil {
			var nextSum int64
			var foundTarget bool
			applyPendingDelta := in.Status != intents.StatusSucceeded
			for _, it := range live {
				if applyPendingDelta && it.ID == mut.ItemID {
					foundTarget = true
					nextSum += p.Terms.RecurringAmount
					continue
				}
				if it.PendingRemove || it.PriceID == nil {
					continue
				}
				pid := *it.PriceID
				if it.PendingPriceID != nil {
					pid = *it.PendingPriceID
				}
				if pr, perr := s.deps.prices.GetByID(ctx, pid); perr == nil {
					q := models.DerefIntPtr(it.Quantity)
					if it.PendingQuantity != nil {
						v := int(*it.PendingQuantity)
						q = &v
					}
					if amt, aerr := subscriptions.SeatAmount(pr.Amount, q); aerr == nil {
						nextSum += amt
					}
				}
			}
			if applyPendingDelta && mut.Action == subscriptions.ItemMutationAdd && !foundTarget {
				nextSum += p.Terms.RecurringAmount
			}
			resp.NextChargeAmount = money.Amount(nextSum, p.Terms.Currency)
		}
	}
	if resp.NextChargeAmount == "" {
		resp.NextChargeAmount = money.Amount(p.Terms.RecurringAmount, p.Terms.Currency)
	}
	if money.Err != nil {
		return nil, money.Err
	}

	switch in.Status {
	case intents.StatusSucceeded:
		if err := intents.ValidateInitialMembershipTerminal(in); err != nil {
			return nil, err
		}
		resp.Status = "succeeded"
		if tx := intents.EvidenceString(in, "transaction_id"); tx != "" {
			resp.TransactionID = &tx
		}
		resp.Message = intents.EvidenceString(in, "message")
		if view, verr := s.loadSingleItemView(ctx, p.Terms.SubscriptionID, mut.ItemID); verr == nil {
			resp.Item = view
		}
		return resp, nil
	case intents.StatusFailedTerminal, intents.StatusExpired, intents.StatusSuperseded, intents.StatusDiscarded:
		var evidence struct {
			Declined bool `json:"declined"`
		}
		_ = json.Unmarshal(in.ResultEvidence, &evidence)
		if evidence.Declined {
			return nil, &TierChangeDeclinedError{Reason: operationReason(in), Message: operationFailure(in).Message}
		}
		return nil, tierChangeRefused(in, "", 0, "")
	default:
		if authenticationRequired(in) {
			resp.Status = "requires_action"
			resp.Message = "The card issuer requires authentication: complete next_action, then confirm the change"
			if payer != nil {
				if resp.NextAction, err = s.authenticateAction(ctx, in, *payer, s.deps.railsRegistry); err != nil {
					return nil, err
				}
			}
			return resp, nil
		}
		resp.Status = "processing"
		resp.Message = "The change is being confirmed with the provider; retry with the same Idempotency-Key to read the result"
		return resp, nil
	}
}

func (s *Collector) enqueuePaidItemMutation(ctx context.Context, req SubscriptionItemRequest, sub *models.Subscription, terms subscriptions.InitialMembershipTerms, requestedPrice string) (*billing.SubscriptionItemChange, error) {
	if req.Staff {
		return nil, errStaffImmediateCharge
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if s.deps.intents == nil || s.deps.lifecycle == nil || s.deps.config == nil || s.deps.subscriptions == nil {
		return nil, errors.New("engine subscription item services unavailable")
	}
	if posture := (controls.View{DB: s.deps.db}).Posture(ctx, mid.UUID()); posture.ReadOnly() {
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeProviderWritesDisabled, "provider writes are disabled: "+posture.Reason)
	}
	ctx = db.WithPSPID(ctx, sub.PspID)
	key := itemChangeKey(sub.CustomerID, req.IdempotencyKey)
	mut := terms.ItemChange
	fingerprint := sha256.Sum256([]byte(strings.Join([]string{
		terms.CustomerID.String(), sub.ID.String(), mut.Action, mut.ItemID.String(),
		terms.PriceID.String(), strconv.Itoa(subscriptions.SeatCount(terms.Quantity)), key,
	}, "\x00")))
	reason := "customer add subscription item"
	if mut.Action == subscriptions.ItemMutationUpdate {
		reason = "customer update subscription item"
	}
	database := s.deps.db
	var operation gen.BillingAction
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := database.NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: terms.CustomerID}); err != nil {
			return err
		}
		method, err := d.Gen(ctx).GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: mid.UUID(), ID: terms.PaymentMethodID})
		if err != nil {
			return err
		}
		if method.CustomerID != terms.CustomerID || method.Rail != string(sub.Rail) || !payments.Chargeable(method) {
			return payments.ErrInstrumentChanged
		}
		if err := payments.MayCharge(ctx, d.Gen(ctx), method, terms.PSPID); errors.Is(err, payments.ErrPSPCannotCharge) {
			return fmt.Errorf("%w: %w", payments.ErrInstrumentChanged, err)
		} else if err != nil {
			return err
		}
		var deploymentURL string
		if cfg := s.deps.effectiveConfig(); cfg != nil {
			deploymentURL = cfg.HyperSwitch.APIBaseURL
		}
		binding, err := payments.FreezeCustodianBinding(ctx, s.deps.custodians, d.Gen(ctx), payments.CustodyOf(d), method, terms.PSPID, deploymentURL)
		if err != nil {
			return err
		}
		if err := payments.ValidateEngineInstrumentWith(s.deps.custodians, method.Rail, payments.FreezeInstrument(method, terms.PSPID), binding); err != nil {
			return err
		}
		if _, err := d.Gen(ctx).GetPSPForCutoverWrite(ctx, gen.GetPSPForCutoverWriteParams{MerchantID: mid.UUID(), ID: terms.PSPID}); err != nil {
			return err
		}
		psp, live, err := merchants.Of(d).PSPScopeByID(ctx, mid, terms.PSPID)
		if err != nil {
			return err
		}
		if !live || psp.Archived || psp.Rail != method.Rail {
			return &TierChangeError{Code: billing.CodeSubscriptionChangeRefused, Message: "the subscription's payment provider account is no longer available"}
		}
		instrument, err := enrollmentInstrument(ctx, d.Gen(ctx), method, terms.PSPID)
		if err != nil {
			return err
		}
		payload := subscriptions.InitialMembershipPayload{
			Terms:                  terms,
			Instrument:             instrument,
			RequestFingerprint:     fmt.Sprintf("%x", fingerprint),
			PurchaseIdempotencyKey: key,
			CustodianBinding:       binding,
			PSP:                    psp.Key,
			RequestedPrice:         requestedPrice,
			ItemRequestDigest:      paidItemRequestDigest(req, mut.Action),
		}
		expires := engineChangeExpiry(terms)
		operation, err = intents.NewStore(d).Enqueue(ctx, intents.EnqueueParams{
			MerchantID: mid.UUID(), Provider: method.Rail, PspID: terms.PSPID,
			IntentType: TypeInitialMembership, SubscriptionID: &sub.ID, PriceID: &terms.PriceID,
			Payload: payload, IdempotencyKey: InitialMembershipIdempotencyKey(key),
			NextAttemptAt: terms.AcceptedAt, Origin: intents.OriginUser, Actor: terms.CustomerID.String(),
			OriginReason: reason, ExpiresAt: &expires, Inline: true,
		})
		return err
	})
	var conflict *pgconn.PgError
	if errors.As(err, &conflict) && conflict.Code == "23505" && conflict.ConstraintName == tierChangeSubjectConstraint {
		return nil, s.tierChangeInFlight(ctx, sub.ID)
	}
	if err != nil {
		return nil, s.engineUpgradeRefusal(ctx, err, sub)
	}
	subject := tierChangeSubject{UserID: terms.CustomerID.String(), SubscriptionID: sub.ID, RequestedPrice: requestedPrice, PriceID: terms.PriceID, Quantity: subscriptions.CloneQuantity(terms.Quantity)}
	current, err := s.deps.intents.EnqueueOwnedAndExecute(ctx, initialMembershipReplayParams(operation), func(in gen.BillingAction) error { return tierChangeOwnedBy(in, subject) })
	if err != nil {
		return nil, err
	}
	return s.renderPaidItemMutationResponse(ctx, current, req.Payer)
}

func validateProrationBehavior(behavior string, staff bool) (string, error) {
	b := strings.TrimSpace(behavior)
	switch b {
	case "", "create_prorations":
		return "create_prorations", nil
	case "none":
		if !staff {
			return "", apperr.Invalidf("customers cannot disable proration").WithParam("proration_behavior")
		}
		return "none", nil
	default:
		return "", apperr.Invalidf("proration_behavior must be create_prorations or none").WithParam("proration_behavior")
	}
}

// AddSubscriptionItem adds a recurring add-on item to an active engine
// subscription. Customer requests prorate and charge now; staff requests
// require proration_behavior="none" (or $0 due now) to avoid off-session charges.
func (s *Collector) AddSubscriptionItem(ctx context.Context, req SubscriptionItemRequest) (*billing.SubscriptionItemChange, error) {
	if replayed, found, err := s.replayProviderStripeItemMutation(ctx, req, subscriptions.ItemMutationAdd); found || err != nil {
		return replayed, err
	}
	if replayed, found, err := s.replayPaidItemMutation(ctx, req, subscriptions.ItemMutationAdd); found || err != nil {
		return replayed, err
	}
	proration, err := validateProrationBehavior(req.ProrationBehavior, req.Staff)
	if err != nil {
		return nil, err
	}
	if req.PriceID == nil || req.PriceID.IsZero() {
		return nil, apperr.Invalidf("price_id is required").WithParam("price_id")
	}
	ic, err := s.loadItemContext(ctx, req.SubscriptionID, req.CustomerID, req.Staff, req.Invoker, req.Reason)
	if err != nil {
		return nil, err
	}
	if err := s.refuseTierChangeInFlight(ctx, ic.sub); err != nil {
		return nil, err
	}
	if subscriptions.ProviderStripeMultiItemSupported(ic.sub) {
		return s.addProviderStripeItem(ctx, ic, req, proration)
	}
	if len(ic.liveItems) >= billing.MaxSubscriptionItems {
		return nil, subscriptions.ErrSubscriptionItemLimitExceeded
	}
	price, product, qty, err := s.validateItemPriceAndProduct(ctx, ic, *req.PriceID, req.Quantity, nil)
	if err != nil {
		return nil, err
	}
	now := s.now().UTC().Truncate(time.Microsecond)
	recurring, err := subscriptions.SeatAmount(price.Amount, qty)
	if err != nil {
		return nil, err
	}
	var subtotal int64
	var taxCalc *tax.Calculation
	if proration != "none" {
		subtotal, err = QuoteSeatIncrease(PriceAmount{Micros: recurring, Currency: price.Currency}, *ic.sub.CurrentPeriodStartsAt, *ic.sub.CurrentPeriodEndsAt, now)
		if err != nil {
			return nil, err
		}
		if subtotal > 0 {
			taxCalc, err = s.computeItemAdjustmentTax(ctx, ic.sub, price, product, qty, subtotal)
			if err != nil {
				return nil, err
			}
		}
	}
	var taxAmount, taxInclusive int64
	if taxCalc != nil {
		taxAmount = taxCalc.TaxAmount
		taxInclusive = taxCalc.TaxInclusiveAmount
	}
	amountDueNow := subtotal + taxAmount
	if req.Staff && amountDueNow > 0 {
		return nil, errStaffImmediateCharge
	}
	newItemID := uuidutil.NewV7()
	mut := &subscriptions.SubscriptionItemMutation{
		Action:             subscriptions.ItemMutationAdd,
		ItemID:             newItemID,
		TierGroup:          product.TierGroup,
		Subtotal:           subtotal,
		TaxAmount:          taxAmount,
		TaxInclusiveAmount: taxInclusive,
		Reason:             strings.TrimSpace(req.Reason),
	}
	if taxCalc != nil {
		mut.TaxProvider = taxCalc.Provider
		mut.TaxProviderKey = taxCalc.ProviderKey
		mut.TaxBehavior = taxCalc.Behavior
		mut.TaxValuation = taxCalc.Valuation
		mut.TaxCalculationID = taxCalc.CalculationID
		mut.TaxAddress = taxCalc.Address
		mut.TaxExempt = taxCalc.TaxExempt
		mut.CustomerTaxID = taxCalc.CustomerTaxID
		mut.TaxLines = taxCalc.Lines
	}
	var pmID uuid.UUID
	if amountDueNow > 0 {
		if ic.charged == nil {
			return nil, ErrPaymentMethodStale
		}
		pmID = *ic.charged
	}
	terms := subscriptions.InitialMembershipTerms{
		CollectionPolicy:        models.CollectionPolicyEngine,
		SubscriptionID:          ic.sub.ID,
		CustomerID:              ic.sub.CustomerID,
		PSPID:                   ic.sub.PspID,
		ProductID:               product.ID,
		PriceID:                 price.ID,
		PaymentMethodID:         pmID,
		ProductName:             product.DisplayName,
		Quantity:                subscriptions.CloneQuantity(qty),
		Amount:                  amountDueNow,
		RecurringAmount:         recurring,
		Currency:                price.Currency,
		AccessDurationHours:     itemAccessDurationHours(ic.sub, price),
		ProviderAccessDefault:   price.ProviderAccessDefault,
		RecurringIntervalHours:  price.BillingIntervalHours,
		RecurringIntervalMonths: price.BillingIntervalMonths,
		AcceptedAt:              now,
		PeriodStart:             now,
		PeriodEnd:               ic.sub.CurrentPeriodEndsAt.UTC().Truncate(time.Microsecond),
		ItemChange:              mut,
	}
	if amountDueNow > 0 {
		terms.PaymentID = uuidutil.NewV7()
		if err := terms.Validate(); err != nil {
			return nil, err
		}
		return s.enqueuePaidItemMutation(ctx, req, ic.sub, terms, req.PriceID.String())
	}
	if err := terms.Validate(); err != nil {
		return nil, err
	}
	key := itemChangeKey(ic.sub.CustomerID, req.IdempotencyKey)
	if err := s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.deps.db.NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: ic.sub.MerchantID, ID: ic.sub.CustomerID}); err != nil {
			return err
		}
		if _, err := subscriptions.LockItemMutationSubscription(ctx, d, terms, ic.sub.Rail, true); err != nil {
			return err
		}
		if err := subscriptions.RecheckItemTaxProfile(ctx, d.Gen(ctx), ic.sub.MerchantID, ic.sub.ID, ic.sub.CustomerID, mut); err != nil {
			return err
		}
		conflict, err := d.Gen(ctx).HasCustomerLiveSubscriptionItemConflict(ctx, gen.HasCustomerLiveSubscriptionItemConflictParams{
			MerchantID: ic.sub.MerchantID,
			CustomerID: ic.sub.CustomerID,
			ProductID:  product.ID,
			TierGroup:  product.TierGroup,
		})
		if err != nil {
			return err
		}
		if conflict {
			return apperr.New(http.StatusConflict, billing.CodeAlreadyOwned, "customer already holds this product or another product in its tier group")
		}
		_, err = s.deps.lifecycle.ApplyItemMutationTx(ctx, d, terms, ic.sub.Rail, "", "", key, ic.staff)
		return err
	}); err != nil {
		return nil, s.engineUpgradeRefusal(ctx, err, ic.sub)
	}
	nextTotal, err := ic.projectedNextRenewalAmount(nil, false, nil, nil, price, qty)
	if err != nil {
		return nil, err
	}
	view, err := s.loadSingleItemView(ctx, ic.sub.ID, newItemID)
	if err != nil {
		return nil, err
	}
	end := terms.PeriodEnd
	itemIDWire := billing.SubscriptionItemID(newItemID)
	money := moneyutil.Wire{}
	resp := &billing.SubscriptionItemChange{
		Status:           "succeeded",
		Effective:        "now",
		SubscriptionID:   billing.SubscriptionID(ic.sub.ID),
		ItemID:           &itemIDWire,
		Item:             view,
		Rail:             billing.Rail(ic.sub.Rail),
		Currency:         catalogwire.Currency(price.Currency),
		AmountDueNow:     "0",
		NextChargeAmount: money.Amount(nextTotal, price.Currency),
		NextChargeDate:   &end,
		Message:          "Added " + product.DisplayName,
	}
	return resp, money.Err
}

// UpdateSubscriptionItem updates a live subscription item's price, seats, or
// scheduled change.
func (s *Collector) UpdateSubscriptionItem(ctx context.Context, req SubscriptionItemRequest) (*billing.SubscriptionItemChange, error) {
	if replayed, found, err := s.replayProviderStripeItemMutation(ctx, req, subscriptions.ItemMutationUpdate); found || err != nil {
		return replayed, err
	}
	if replayed, found, err := s.replayPaidItemMutation(ctx, req, subscriptions.ItemMutationUpdate); found || err != nil {
		return replayed, err
	}
	if req.ItemID == uuid.Nil {
		return nil, subscriptions.ErrSubscriptionItemNotFound
	}
	proration, err := validateProrationBehavior(req.ProrationBehavior, req.Staff)
	if err != nil {
		return nil, err
	}
	if req.Effective != "" && req.Effective != "now" && req.Effective != "period_end" {
		return nil, apperr.Invalidf("effective must be now or period_end").WithParam("effective")
	}
	ic, err := s.loadItemContext(ctx, req.SubscriptionID, req.CustomerID, req.Staff, req.Invoker, req.Reason)
	if err != nil {
		return nil, err
	}
	targetItem := findLiveItem(ic.liveItems, req.ItemID)
	if targetItem == nil {
		return nil, subscriptions.ErrSubscriptionItemNotFound
	}
	if targetItem.IsPrimary && req.PriceID != nil && !req.PriceID.IsZero() && strings.TrimSpace(req.IdempotencyKey) != "" {
		chReq := &SubscriptionChangeRequest{
			SubscriptionID: ic.sub.ID,
			PriceID:        req.PriceID.String(),
			Quantity:       req.Quantity,
			IdempotencyKey: req.IdempotencyKey,
			Staff:          req.Staff,
			Invoker:        req.Invoker,
			Reason:         req.Reason,
			Payer:          req.Payer,
		}
		if chResp, found, err := s.ReplayTierChange(ctx, chReq, &CustomerIdentity{ID: ic.sub.CustomerID.String()}); found || err != nil {
			if err != nil {
				return nil, err
			}
			itemIDWire := billing.SubscriptionItemID(targetItem.ID)
			view, _ := s.loadSingleItemView(ctx, ic.sub.ID, targetItem.ID)
			nextAmt := chResp.NextChargeAmount
			if resolvedPrice, rerr := catalog.ResolveReference(ctx, s.deps.prices, "", req.PriceID.String()); rerr == nil {
				if nextTotal, perr := ic.projectedNextRenewalAmount(&targetItem.ID, false, resolvedPrice, req.Quantity, nil, nil); perr == nil {
					money := moneyutil.Wire{}
					if formatted := money.Amount(nextTotal, resolvedPrice.Currency); money.Err == nil {
						nextAmt = formatted
					}
				}
			}
			return &billing.SubscriptionItemChange{
				Status:           chResp.Status,
				Effective:        chResp.Effective,
				SubscriptionID:   billing.SubscriptionID(ic.sub.ID),
				ItemID:           &itemIDWire,
				Item:             view,
				Rail:             chResp.Rail,
				NextAction:       chResp.NextAction,
				TransactionID:    chResp.TransactionID,
				Currency:         chResp.Currency,
				AmountDueNow:     chResp.AmountDueNow,
				NextChargeAmount: nextAmt,
				NextChargeDate:   chResp.NextChargeDate,
				Message:          chResp.Message,
			}, nil
		}
	}
	if err := s.refuseTierChangeInFlight(ctx, ic.sub); err != nil {
		return nil, err
	}

	now := s.now().UTC().Truncate(time.Microsecond)
	if req.CancelScheduledChange {
		return s.cancelItemPendingChange(ctx, ic, *targetItem, req, now)
	}
	if req.PriceID == nil && req.Quantity == nil {
		return nil, apperr.Invalidf("an update names price_id, quantity, or cancel_scheduled_change")
	}
	if targetItem.PriceID == nil {
		return nil, ErrTierChangeCycleUnknown
	}
	currentPrice := ic.itemPrices[*targetItem.PriceID]
	if currentPrice == nil {
		currentPrice, err = s.deps.prices.GetByID(ctx, *targetItem.PriceID)
		if err != nil {
			return nil, err
		}
	}
	currentQty := models.DerefIntPtr(targetItem.Quantity)

	// Primary item price change delegates to ChangeSubscription / PreviewSubscriptionChange
	// invariants with strict effective/proration checking and multi-item NextChargeAmount.
	if targetItem.IsPrimary && req.PriceID != nil && !req.PriceID.IsZero() {
		handled, chReq, chPrev, resolvedPrice, resolvedQty, err := s.preparePrimaryItemPriceChange(ctx, ic, *targetItem, currentPrice, req, proration)
		if err != nil {
			return nil, err
		}
		if handled {
			chResp, err := s.ChangeSubscription(ctx, chReq, &CustomerIdentity{ID: ic.sub.CustomerID.String()})
			if err != nil {
				return nil, err
			}
			nextTotal, err := ic.projectedNextRenewalAmount(&targetItem.ID, false, resolvedPrice, resolvedQty, nil, nil)
			if err != nil {
				return nil, err
			}
			money := moneyutil.Wire{}
			nextAmt := money.Amount(nextTotal, resolvedPrice.Currency)
			if money.Err != nil {
				return nil, money.Err
			}
			_ = chPrev
			itemIDWire := billing.SubscriptionItemID(targetItem.ID)
			view, _ := s.loadSingleItemView(ctx, ic.sub.ID, targetItem.ID)
			return &billing.SubscriptionItemChange{
				Status:           chResp.Status,
				Effective:        chResp.Effective,
				SubscriptionID:   billing.SubscriptionID(ic.sub.ID),
				ItemID:           &itemIDWire,
				Item:             view,
				Rail:             chResp.Rail,
				NextAction:       chResp.NextAction,
				TransactionID:    chResp.TransactionID,
				Currency:         chResp.Currency,
				AmountDueNow:     chResp.AmountDueNow,
				NextChargeAmount: nextAmt,
				NextChargeDate:   chResp.NextChargeDate,
				Message:          chResp.Message,
			}, nil
		}
	}

	if subscriptions.ProviderStripeMultiItemSupported(ic.sub) {
		return s.updateProviderStripeItem(ctx, ic, *targetItem, currentPrice, req, proration)
	}

	plan, err := s.planSubscriptionItemUpdate(ctx, ic, *targetItem, currentPrice, currentQty, req, proration, now, true)
	if err != nil {
		return nil, err
	}
	if plan.sameAsCurrent {
		if targetItem.PendingEffectiveAt != nil || targetItem.PendingRemove {
			return s.cancelItemPendingChange(ctx, ic, *targetItem, req, now)
		}
		return nil, errNothingToChange
	}

	targetPriceRef, targetPrice, targetProduct, newQty := plan.targetPriceRef, plan.targetPrice, plan.targetProduct, plan.newQty
	newRecurring := plan.newRecurring
	effective := plan.effective

	if effective == "period_end" {
		if targetItem.IsPrimary {
			if err := subscriptions.NewSubscriptionRepo(s.deps.db).ReplaceScheduledChange(ctx, ic.sub.ID, subscriptions.RenewalChange{
				ExpectedPriceID:  ic.sub.PriceID,
				ExpectedQuantity: subscriptions.CloneQuantity(ic.sub.Quantity),
				ExpectedPending:  ic.sub.Pending,
				PriceID:          targetPrice.ID,
				Quantity:         subscriptions.CloneQuantity(newQty),
				Staff:            ic.staff,
			}, now); err != nil {
				return nil, scheduleRefusal(err)
			}
		} else {
			var pendingPriceID *uuid.UUID
			if targetPrice.ID != currentPrice.ID {
				pid := targetPrice.ID
				pendingPriceID = &pid
			}
			var pendingQty *int
			if !subscriptions.SameQuantity(newQty, currentQty) {
				pendingQty = subscriptions.CloneQuantity(newQty)
			}
			if pendingPriceID == nil && pendingQty == nil {
				return nil, errNothingToChange
			}
			if err := s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				d := s.deps.db.NewWithPgxTx(tx)
				if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: ic.sub.MerchantID, ID: ic.sub.CustomerID}); err != nil {
					return err
				}
				sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, ic.sub.ID)
				if err != nil {
					return err
				}
				if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd {
					return subscriptions.ErrSubscriptionNotActive
				}
				live, err := d.Gen(ctx).GetSubscriptionItem(ctx, gen.GetSubscriptionItemParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, ID: targetItem.ID})
				if db.IsNotFound(err) || (err == nil && live.RemovedAt != nil) {
					return subscriptions.ErrSubscriptionItemNotFound
				}
				if err != nil {
					return err
				}
				_, err = subscriptions.ScheduleItemChangeTx(ctx, d, sub, live, pendingPriceID, pendingQty, ic.staff, strings.TrimSpace(req.Reason), now)
				return err
			}); err != nil {
				return nil, scheduleRefusal(err)
			}
		}
		nextTotal, err := ic.projectedNextRenewalAmount(&targetItem.ID, false, targetPrice, newQty, nil, nil)
		if err != nil {
			return nil, err
		}
		view, err := s.loadSingleItemView(ctx, ic.sub.ID, targetItem.ID)
		if err != nil {
			return nil, err
		}
		end := ic.sub.CurrentPeriodEndsAt.UTC()
		itemIDWire := billing.SubscriptionItemID(targetItem.ID)
		money := moneyutil.Wire{}
		return &billing.SubscriptionItemChange{
			Status:           "succeeded",
			Effective:        "period_end",
			SubscriptionID:   billing.SubscriptionID(ic.sub.ID),
			ItemID:           &itemIDWire,
			Item:             view,
			Rail:             billing.Rail(ic.sub.Rail),
			Currency:         catalogwire.Currency(targetPrice.Currency),
			AmountDueNow:     "0",
			NextChargeAmount: money.Amount(nextTotal, targetPrice.Currency),
			NextChargeDate:   &end,
			Message:          fmt.Sprintf("Scheduled update for %s on %s.", targetProduct.DisplayName, end.Format("January 2, 2006")),
		}, money.Err
	}

	// Immediate increase / upgrade (effective == "now").
	subtotal, taxAmount, taxInclusive, taxCalc := plan.subtotal, plan.taxAmount, plan.taxInclusive, plan.taxCalc
	amountDueNow := plan.amountDueNow
	if req.Staff && amountDueNow > 0 {
		return nil, errStaffImmediateCharge
	}
	fromPriceID := currentPrice.ID
	fromProductID := targetItem.ProductID
	mut := &subscriptions.SubscriptionItemMutation{
		Action:             subscriptions.ItemMutationUpdate,
		ItemID:             targetItem.ID,
		IsPrimary:          targetItem.IsPrimary,
		FromPriceID:        &fromPriceID,
		FromProductID:      &fromProductID,
		FromQuantity:       subscriptions.CloneQuantity(currentQty),
		TierGroup:          targetProduct.TierGroup,
		Subtotal:           subtotal,
		TaxAmount:          taxAmount,
		TaxInclusiveAmount: taxInclusive,
		Reason:             strings.TrimSpace(req.Reason),
	}
	if taxCalc != nil {
		mut.TaxProvider = taxCalc.Provider
		mut.TaxProviderKey = taxCalc.ProviderKey
		mut.TaxBehavior = taxCalc.Behavior
		mut.TaxValuation = taxCalc.Valuation
		mut.TaxCalculationID = taxCalc.CalculationID
		mut.TaxAddress = taxCalc.Address
		mut.TaxExempt = taxCalc.TaxExempt
		mut.CustomerTaxID = taxCalc.CustomerTaxID
		mut.TaxLines = taxCalc.Lines
	}
	var pmID uuid.UUID
	if amountDueNow > 0 {
		if ic.charged == nil {
			return nil, ErrPaymentMethodStale
		}
		pmID = *ic.charged
	}
	terms := subscriptions.InitialMembershipTerms{
		CollectionPolicy:        models.CollectionPolicyEngine,
		SubscriptionID:          ic.sub.ID,
		CustomerID:              ic.sub.CustomerID,
		PSPID:                   ic.sub.PspID,
		ProductID:               targetProduct.ID,
		PriceID:                 targetPrice.ID,
		PaymentMethodID:         pmID,
		ProductName:             targetProduct.DisplayName,
		Quantity:                subscriptions.CloneQuantity(newQty),
		Amount:                  amountDueNow,
		RecurringAmount:         newRecurring,
		Currency:                targetPrice.Currency,
		AccessDurationHours:     itemAccessDurationHours(ic.sub, targetPrice),
		ProviderAccessDefault:   targetPrice.ProviderAccessDefault,
		RecurringIntervalHours:  targetPrice.BillingIntervalHours,
		RecurringIntervalMonths: targetPrice.BillingIntervalMonths,
		AcceptedAt:              now,
		PeriodStart:             now,
		PeriodEnd:               ic.sub.CurrentPeriodEndsAt.UTC().Truncate(time.Microsecond),
		ItemChange:              mut,
	}
	if amountDueNow > 0 {
		terms.PaymentID = uuidutil.NewV7()
		if err := terms.Validate(); err != nil {
			return nil, err
		}
		return s.enqueuePaidItemMutation(ctx, req, ic.sub, terms, targetPriceRef.String())
	}
	if err := terms.Validate(); err != nil {
		return nil, err
	}
	key := itemChangeKey(ic.sub.CustomerID, req.IdempotencyKey)
	if err := s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.deps.db.NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: ic.sub.MerchantID, ID: ic.sub.CustomerID}); err != nil {
			return err
		}
		if _, err := subscriptions.LockItemMutationSubscription(ctx, d, terms, ic.sub.Rail, true); err != nil {
			return err
		}
		if err := subscriptions.RecheckItemTaxProfile(ctx, d.Gen(ctx), ic.sub.MerchantID, ic.sub.ID, ic.sub.CustomerID, mut); err != nil {
			return err
		}
		_, err := s.deps.lifecycle.ApplyItemMutationTx(ctx, d, terms, ic.sub.Rail, "", "", key, ic.staff)
		return err
	}); err != nil {
		return nil, s.engineUpgradeRefusal(ctx, err, ic.sub)
	}
	nextTotal, err := ic.projectedNextRenewalAmount(&targetItem.ID, false, targetPrice, newQty, nil, nil)
	if err != nil {
		return nil, err
	}
	view, err := s.loadSingleItemView(ctx, ic.sub.ID, targetItem.ID)
	if err != nil {
		return nil, err
	}
	end := terms.PeriodEnd
	itemIDWire := billing.SubscriptionItemID(targetItem.ID)
	money := moneyutil.Wire{}
	return &billing.SubscriptionItemChange{
		Status:           "succeeded",
		Effective:        "now",
		SubscriptionID:   billing.SubscriptionID(ic.sub.ID),
		ItemID:           &itemIDWire,
		Item:             view,
		Rail:             billing.Rail(ic.sub.Rail),
		Currency:         catalogwire.Currency(targetPrice.Currency),
		AmountDueNow:     "0",
		NextChargeAmount: money.Amount(nextTotal, targetPrice.Currency),
		NextChargeDate:   &end,
		Message:          "Updated " + targetProduct.DisplayName,
	}, money.Err
}

func (s *Collector) cancelItemPendingChange(ctx context.Context, ic *itemContext, item gen.BillingSubscriptionItem, req SubscriptionItemRequest, now time.Time) (*billing.SubscriptionItemChange, error) {
	if item.IsPrimary {
		if ic.sub.Pending == nil {
			return nil, apperr.Conflictf("item has no scheduled change")
		}
		if err := subscriptions.NewSubscriptionRepo(s.deps.db).ReplaceScheduledChange(ctx, ic.sub.ID, subscriptions.RenewalChange{
			ExpectedPriceID:  ic.sub.PriceID,
			ExpectedQuantity: subscriptions.CloneQuantity(ic.sub.Quantity),
			ExpectedPending:  ic.sub.Pending,
			PriceID:          ic.sub.PriceID,
			Quantity:         subscriptions.CloneQuantity(ic.sub.Quantity),
			Staff:            ic.staff,
		}, now); err != nil {
			return nil, scheduleRefusal(err)
		}
	} else {
		if err := s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			d := s.deps.db.NewWithPgxTx(tx)
			if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: ic.sub.MerchantID, ID: ic.sub.CustomerID}); err != nil {
				return err
			}
			sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, ic.sub.ID)
			if err != nil {
				return err
			}
			live, err := d.Gen(ctx).GetSubscriptionItem(ctx, gen.GetSubscriptionItemParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, ID: item.ID})
			if db.IsNotFound(err) || (err == nil && live.RemovedAt != nil) {
				return subscriptions.ErrSubscriptionItemNotFound
			}
			if err != nil {
				return err
			}
			_, err = subscriptions.CancelItemPendingChangeTx(ctx, d, sub, live, ic.staff, strings.TrimSpace(req.Reason), now)
			return err
		}); err != nil {
			if errors.Is(err, subscriptions.ErrScheduledChangeNotFound) {
				return nil, apperr.Conflictf("item has no scheduled change")
			}
			return nil, scheduleRefusal(err)
		}
	}
	var currentPrice *models.Price
	if item.PriceID != nil {
		currentPrice = ic.itemPrices[*item.PriceID]
	}
	nextTotal, err := ic.projectedNextRenewalAmount(&item.ID, false, currentPrice, models.DerefIntPtr(item.Quantity), nil, nil)
	if err != nil {
		return nil, err
	}
	view, err := s.loadSingleItemView(ctx, ic.sub.ID, item.ID)
	if err != nil {
		return nil, err
	}
	end := ic.sub.CurrentPeriodEndsAt.UTC()
	itemIDWire := billing.SubscriptionItemID(item.ID)
	money := moneyutil.Wire{}
	return &billing.SubscriptionItemChange{
		Status:           "succeeded",
		Effective:        "now",
		SubscriptionID:   billing.SubscriptionID(ic.sub.ID),
		ItemID:           &itemIDWire,
		Item:             view,
		Rail:             billing.Rail(ic.sub.Rail),
		Currency:         catalogwire.Currency(ic.primaryPrice.Currency),
		AmountDueNow:     "0",
		NextChargeAmount: money.Amount(nextTotal, ic.primaryPrice.Currency),
		NextChargeDate:   &end,
		Message:          "Scheduled item change canceled.",
	}, money.Err
}

// RemoveSubscriptionItem removes a non-primary subscription item at period_end
// (default) or immediately (staff only, with optional revoke_access).
func (s *Collector) RemoveSubscriptionItem(ctx context.Context, req SubscriptionItemRequest) (*billing.SubscriptionItemChange, error) {
	if replayed, found, err := s.replayProviderStripeItemMutation(ctx, req, providerStripeItemActionRemove); found || err != nil {
		return replayed, err
	}
	if req.ItemID == uuid.Nil {
		return nil, subscriptions.ErrSubscriptionItemNotFound
	}
	rawEffective := strings.TrimSpace(req.Effective)
	if rawEffective != "" && rawEffective != "period_end" && rawEffective != "now" {
		return nil, apperr.Invalidf("effective must be period_end or now").WithParam("effective")
	}

	ic, err := s.loadItemContext(ctx, req.SubscriptionID, req.CustomerID, req.Staff, req.Invoker, req.Reason)
	if err != nil {
		return nil, err
	}
	targetItem := findLiveItem(ic.liveItems, req.ItemID)
	if targetItem == nil {
		return nil, subscriptions.ErrSubscriptionItemNotFound
	}
	if targetItem.IsPrimary {
		return nil, subscriptions.ErrSubscriptionItemCannotRemovePrimary
	}
	if err := s.refuseTierChangeInFlight(ctx, ic.sub); err != nil {
		return nil, err
	}
	if subscriptions.ProviderStripeMultiItemSupported(ic.sub) {
		return s.removeProviderStripeItem(ctx, ic, *targetItem, req)
	}

	effective := rawEffective
	if effective == "" {
		effective = "period_end"
	}
	if !req.Staff && (effective == "now" || req.RevokeAccess) {
		return nil, apperr.New(http.StatusForbidden, billing.CodeResourceAccessDenied, "only merchant staff can remove an item immediately or revoke access")
	}
	if req.RevokeAccess && effective != "now" {
		return nil, apperr.Invalidf("revoke_access requires effective=now").WithParam("revoke_access")
	}

	now := s.now().UTC().Truncate(time.Microsecond)
	if err := s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.deps.db.NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: ic.sub.MerchantID, ID: ic.sub.CustomerID}); err != nil {
			return err
		}
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, ic.sub.ID)
		if err != nil {
			return err
		}
		if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd {
			return subscriptions.ErrSubscriptionNotActive
		}
		live, err := d.Gen(ctx).GetSubscriptionItem(ctx, gen.GetSubscriptionItemParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, ID: targetItem.ID})
		if db.IsNotFound(err) || (err == nil && live.RemovedAt != nil) {
			return subscriptions.ErrSubscriptionItemNotFound
		}
		if err != nil {
			return err
		}
		if live.IsPrimary {
			return subscriptions.ErrSubscriptionItemCannotRemovePrimary
		}
		if effective == "now" {
			_, err = s.deps.lifecycle.RemoveItemNowTx(ctx, d, sub, live, req.RevokeAccess, ic.staff, strings.TrimSpace(req.Reason), now)
			return err
		}
		_, err = subscriptions.ScheduleItemRemoveTx(ctx, d, sub, live, ic.staff, strings.TrimSpace(req.Reason), now)
		return err
	}); err != nil {
		return nil, scheduleRefusal(err)
	}

	nextTotal, err := ic.projectedNextRenewalAmount(&targetItem.ID, true, nil, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	var view *billing.SubscriptionItem
	if effective == "period_end" {
		view, err = s.loadSingleItemView(ctx, ic.sub.ID, targetItem.ID)
		if err != nil {
			return nil, err
		}
	}
	end := ic.sub.CurrentPeriodEndsAt.UTC()
	itemIDWire := billing.SubscriptionItemID(targetItem.ID)
	money := moneyutil.Wire{}
	msg := fmt.Sprintf("Item scheduled for removal on %s.", end.Format("January 2, 2006"))
	if effective == "now" {
		msg = "Item removed immediately."
	}
	return &billing.SubscriptionItemChange{
		Status:           "succeeded",
		Effective:        effective,
		SubscriptionID:   billing.SubscriptionID(ic.sub.ID),
		ItemID:           &itemIDWire,
		Item:             view,
		Rail:             billing.Rail(ic.sub.Rail),
		Currency:         catalogwire.Currency(ic.primaryPrice.Currency),
		AmountDueNow:     "0",
		NextChargeAmount: money.Amount(nextTotal, ic.primaryPrice.Currency),
		NextChargeDate:   &end,
		Message:          msg,
	}, money.Err
}

// PreviewSubscriptionItemChange dry-runs an add, update, or remove operation
// without writing to the database.
func (s *Collector) PreviewSubscriptionItemChange(ctx context.Context, req SubscriptionItemRequest) (*billing.SubscriptionItemChangePreview, error) {
	action := strings.TrimSpace(req.Action)
	if action != "add" && action != "update" && action != "remove" {
		return nil, apperr.Invalidf("action must be add, update, or remove").WithParam("action")
	}
	ic, err := s.loadItemContext(ctx, req.SubscriptionID, req.CustomerID, req.Staff, req.Invoker, req.Reason)
	if err != nil {
		return nil, err
	}
	if subscriptions.ProviderStripeMultiItemSupported(ic.sub) {
		return s.previewProviderStripeItem(ctx, ic, req)
	}
	now := s.now().UTC().Truncate(time.Microsecond)
	end := ic.sub.CurrentPeriodEndsAt.UTC()
	money := moneyutil.Wire{}

	switch action {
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
		price, product, qty, err := s.validateItemPriceAndProduct(ctx, ic, *req.PriceID, req.Quantity, nil)
		if err != nil {
			return nil, err
		}
		recurring, err := subscriptions.SeatAmount(price.Amount, qty)
		if err != nil {
			return nil, err
		}
		var subtotal, taxAmount int64
		if proration != "none" {
			subtotal, err = QuoteSeatIncrease(PriceAmount{Micros: recurring, Currency: price.Currency}, *ic.sub.CurrentPeriodStartsAt, *ic.sub.CurrentPeriodEndsAt, now)
			if err != nil {
				return nil, err
			}
			if subtotal > 0 {
				calc, err := s.computeItemAdjustmentTax(ctx, ic.sub, price, product, qty, subtotal)
				if err != nil {
					return nil, err
				}
				if calc != nil {
					taxAmount = calc.TaxAmount
				}
			}
		}
		nextTotal, err := ic.projectedNextRenewalAmount(nil, false, nil, nil, price, qty)
		if err != nil {
			return nil, err
		}
		pid := price.PublicID
		out := &billing.SubscriptionItemChangePreview{
			Effective:        "now",
			PriceID:          &pid,
			Quantity:         subscriptions.CloneQuantity(qty),
			Rail:             billing.Rail(ic.sub.Rail),
			Currency:         catalogwire.Currency(price.Currency),
			AmountDueNow:     money.Amount(subtotal+taxAmount, price.Currency),
			NextChargeAmount: money.Amount(nextTotal, price.Currency),
			NextChargeDate:   &end,
		}
		if taxAmount > 0 {
			out.TaxAmount = money.Amount(taxAmount, price.Currency)
		}
		return out, money.Err

	case "update":
		if req.ItemID == uuid.Nil {
			return nil, apperr.Invalidf("item_id is required").WithParam("item_id")
		}
		proration, err := validateProrationBehavior(req.ProrationBehavior, req.Staff)
		if err != nil {
			return nil, err
		}
		if req.Effective != "" && req.Effective != "now" && req.Effective != "period_end" {
			return nil, apperr.Invalidf("effective must be now or period_end").WithParam("effective")
		}
		targetItem := findLiveItem(ic.liveItems, req.ItemID)
		if targetItem == nil {
			return nil, subscriptions.ErrSubscriptionItemNotFound
		}
		if targetItem.PriceID == nil {
			return nil, ErrTierChangeCycleUnknown
		}
		currentPrice := ic.itemPrices[*targetItem.PriceID]
		currentQty := models.DerefIntPtr(targetItem.Quantity)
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
				pid := chPrev.PriceID
				out := &billing.SubscriptionItemChangePreview{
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
				}
				return out, money.Err
			}
		}
		plan, err := s.planSubscriptionItemUpdate(ctx, ic, *targetItem, currentPrice, currentQty, req, proration, now, false)
		if err != nil {
			return nil, err
		}
		nextTotal, err := ic.projectedNextRenewalAmount(&targetItem.ID, false, plan.targetPrice, plan.newQty, nil, nil)
		if err != nil {
			return nil, err
		}
		itemIDWire := billing.SubscriptionItemID(targetItem.ID)
		pid := plan.targetPrice.PublicID
		out := &billing.SubscriptionItemChangePreview{
			Effective:        plan.effective,
			ItemID:           &itemIDWire,
			PriceID:          &pid,
			Quantity:         subscriptions.CloneQuantity(plan.newQty),
			Rail:             billing.Rail(ic.sub.Rail),
			Currency:         catalogwire.Currency(plan.targetPrice.Currency),
			AmountDueNow:     money.Amount(plan.amountDueNow, plan.targetPrice.Currency),
			NextChargeAmount: money.Amount(nextTotal, plan.targetPrice.Currency),
			NextChargeDate:   &end,
		}
		if plan.taxAmount > 0 {
			out.TaxAmount = money.Amount(plan.taxAmount, plan.targetPrice.Currency)
		}
		return out, money.Err

	case "remove":
		if req.ItemID == uuid.Nil {
			return nil, apperr.Invalidf("item_id is required").WithParam("item_id")
		}
		effective := strings.TrimSpace(req.Effective)
		if effective == "" {
			effective = "period_end"
		}
		if effective != "period_end" && effective != "now" {
			return nil, apperr.Invalidf("effective must be period_end or now").WithParam("effective")
		}
		if !req.Staff && effective == "now" {
			return nil, apperr.New(http.StatusForbidden, billing.CodeResourceAccessDenied, "only merchant staff can remove an item immediately")
		}
		targetItem := findLiveItem(ic.liveItems, req.ItemID)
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
			Effective:        effective,
			ItemID:           &itemIDWire,
			Rail:             billing.Rail(ic.sub.Rail),
			Currency:         catalogwire.Currency(ic.primaryPrice.Currency),
			AmountDueNow:     "0",
			NextChargeAmount: money.Amount(nextTotal, ic.primaryPrice.Currency),
			NextChargeDate:   &end,
		}, money.Err
	default:
		return nil, apperr.Invalidf("action must be add, update, or remove").WithParam("action")
	}
}

// preparePrimaryItemPriceChange validates a primary item price change against
// ChangeSubscription / PreviewSubscriptionChange invariants so Preview and
// Update share exact effective/proration rules and never silently trigger an
// immediate charge when the caller requested effective="period_end".
func (s *Collector) preparePrimaryItemPriceChange(
	ctx context.Context,
	ic *itemContext,
	targetItem gen.BillingSubscriptionItem,
	currentPrice *models.Price,
	req SubscriptionItemRequest,
	proration string,
) (bool, *SubscriptionChangeRequest, *TierChangePreviewResponse, *models.Price, *int, error) {
	resolvedPrice, err := catalog.ResolveReference(ctx, s.deps.prices, "", req.PriceID.String())
	if err != nil {
		if db.IsNotFound(err) {
			return false, nil, nil, nil, nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "price not found").WithParam("price_id")
		}
		return false, nil, nil, nil, nil, err
	}
	if resolvedPrice.ID == currentPrice.ID {
		return false, nil, nil, nil, nil, nil
	}
	if proration == "none" {
		return false, nil, nil, nil, nil, apperr.Invalidf("proration_behavior=none is not supported when changing the primary item price").WithParam("proration_behavior")
	}
	changeReq := &SubscriptionChangeRequest{
		SubscriptionID: ic.sub.ID,
		PriceID:        req.PriceID.String(),
		Quantity:       req.Quantity,
		IdempotencyKey: req.IdempotencyKey,
		Staff:          req.Staff,
		Invoker:        req.Invoker,
		Reason:         req.Reason,
		Payer:          req.Payer,
	}
	if changeReq.Staff && changeReq.Reason == "" {
		changeReq.Reason = "primary item updated"
	}
	chPrev, err := s.PreviewSubscriptionChange(ctx, changeReq, &CustomerIdentity{ID: ic.sub.CustomerID.String()})
	if err != nil {
		return false, nil, nil, nil, nil, err
	}
	if req.Effective != "" && req.Effective != chPrev.Effective {
		if chPrev.Effective == "now" {
			return false, nil, nil, nil, nil, apperr.Invalidf("primary item upgrades take effect immediately; use effective=now or omit effective").WithParam("effective")
		}
		return false, nil, nil, nil, nil, apperr.Invalidf("decreases and downgrades take effect at period_end").WithParam("effective")
	}
	return true, changeReq, chPrev, resolvedPrice, subscriptions.CloneQuantity(chPrev.Quantity), nil
}

// resolveItemUpdateTarget resolves the target price before defaulting seats so
// seated -> non-seated transitions with quantity omitted succeed cleanly, and
// explicitly refuses cross-product changes on non-primary items.
func (s *Collector) resolveItemUpdateTarget(
	ctx context.Context,
	ic *itemContext,
	targetItem gen.BillingSubscriptionItem,
	currentPrice *models.Price,
	currentQty *int,
	reqPriceID *billing.PriceID,
	reqQty *int,
) (billing.PriceID, *models.Price, *models.Product, *int, error) {
	targetPriceRef := currentPrice.PublicID
	resolvedTarget := currentPrice
	if reqPriceID != nil && !reqPriceID.IsZero() {
		targetPriceRef = *reqPriceID
		var err error
		resolvedTarget, err = catalog.ResolveReference(ctx, s.deps.prices, "", targetPriceRef.String())
		if err != nil {
			if db.IsNotFound(err) {
				return "", nil, nil, nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "price not found").WithParam("price_id")
			}
			return "", nil, nil, nil, err
		}
		if !targetItem.IsPrimary && resolvedTarget.ProductID != targetItem.ProductID {
			return "", nil, nil, nil, apperr.Conflictf("changing a non-primary item to a different product is not supported; remove the item and add the new product instead").WithParam("price_id")
		}
	}
	effectiveQty := reqQty
	if effectiveQty == nil && resolvedTarget.Quantity != nil && currentQty != nil {
		effectiveQty = subscriptions.CloneQuantity(currentQty)
	}
	excludeID := targetItem.ID
	targetPrice, targetProduct, newQty, err := s.validateItemPriceAndProduct(ctx, ic, targetPriceRef, effectiveQty, &excludeID)
	if err != nil {
		return "", nil, nil, nil, err
	}
	return targetPriceRef, targetPrice, targetProduct, newQty, nil
}

func findLiveItem(items []gen.BillingSubscriptionItem, id uuid.UUID) *gen.BillingSubscriptionItem {
	for i := range items {
		if items[i].ID == id {
			return &items[i]
		}
	}
	return nil
}

type subscriptionItemUpdatePlan struct {
	targetPriceRef billing.PriceID
	targetPrice    *models.Price
	targetProduct  *models.Product
	newQty         *int
	sameAsCurrent  bool
	oldRecurring   int64
	newRecurring   int64
	isIncrease     bool
	effective      string
	subtotal       int64
	taxAmount      int64
	taxInclusive   int64
	taxCalc        *tax.Calculation
	amountDueNow   int64
}

func resolveItemEffective(requested string, staff bool, proration string, isIncrease bool) (string, error) {
	effective := requested
	if effective == "" {
		if staff {
			if proration == "none" && isIncrease {
				effective = "now"
			} else {
				effective = "period_end"
			}
		} else if isIncrease {
			effective = "now"
		} else {
			effective = "period_end"
		}
	}
	if effective == "now" && !isIncrease {
		return "", apperr.Invalidf("decreases and downgrades take effect at period_end").WithParam("effective")
	}
	return effective, nil
}

// planSubscriptionItemUpdate unifies target resolution, effective-date rules,
// proration, and tax calculation across PreviewSubscriptionItemChange and
// UpdateSubscriptionItem.
func (s *Collector) planSubscriptionItemUpdate(
	ctx context.Context,
	ic *itemContext,
	targetItem gen.BillingSubscriptionItem,
	currentPrice *models.Price,
	currentQty *int,
	req SubscriptionItemRequest,
	proration string,
	now time.Time,
	shortCircuitSame bool,
) (*subscriptionItemUpdatePlan, error) {
	targetPriceRef, targetPrice, targetProduct, newQty, err := s.resolveItemUpdateTarget(ctx, ic, targetItem, currentPrice, currentQty, req.PriceID, req.Quantity)
	if err != nil {
		return nil, err
	}
	plan := &subscriptionItemUpdatePlan{
		targetPriceRef: targetPriceRef,
		targetPrice:    targetPrice,
		targetProduct:  targetProduct,
		newQty:         newQty,
		sameAsCurrent:  targetPrice.ID == currentPrice.ID && subscriptions.SameQuantity(newQty, currentQty),
	}
	if shortCircuitSame && plan.sameAsCurrent {
		return plan, nil
	}
	plan.oldRecurring, err = subscriptions.SeatAmount(currentPrice.Amount, currentQty)
	if err != nil {
		return nil, err
	}
	plan.newRecurring, err = subscriptions.SeatAmount(targetPrice.Amount, newQty)
	if err != nil {
		return nil, err
	}
	plan.isIncrease = plan.newRecurring > plan.oldRecurring
	plan.effective, err = resolveItemEffective(req.Effective, req.Staff, proration, plan.isIncrease)
	if err != nil {
		return nil, err
	}
	if plan.effective == "now" && proration != "none" && plan.isIncrease {
		plan.subtotal, err = QuoteSeatIncrease(PriceAmount{Micros: plan.newRecurring - plan.oldRecurring, Currency: targetPrice.Currency}, *ic.sub.CurrentPeriodStartsAt, *ic.sub.CurrentPeriodEndsAt, now)
		if err != nil {
			return nil, err
		}
		if plan.subtotal > 0 {
			taxQty := newQty
			if targetPrice.ID == currentPrice.ID && currentQty != nil && newQty != nil && *newQty > *currentQty {
				delta := *newQty - *currentQty
				taxQty = &delta
			}
			plan.taxCalc, err = s.computeItemAdjustmentTax(ctx, ic.sub, targetPrice, targetProduct, taxQty, plan.subtotal)
			if err != nil {
				return nil, err
			}
			if plan.taxCalc != nil {
				plan.taxAmount = plan.taxCalc.TaxAmount
				plan.taxInclusive = plan.taxCalc.TaxInclusiveAmount
			}
		}
	}
	plan.amountDueNow = plan.subtotal + plan.taxAmount
	return plan, nil
}
