package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/catalog/providercatalog"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/normalize"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// ConvergeSubscription implements rails.SubscriptionConverger for Stripe.
func (r *Rail) ConvergeSubscription(ctx context.Context, rawEnv any, req rails.SubscriptionConvergeRequest) (uuid.UUID, error) {
	env, ok := rawEnv.(*webhooks.ConvergeEnv)
	if !ok || env == nil {
		return uuid.Nil, fmt.Errorf("stripe converge: environment is required")
	}
	railConfigs := env.RailConfigs
	if railConfigs == nil {
		railConfigs = r.railConfigs()
	}
	prober, err := NewStripeLivenessProber(ctx, railConfigs, r.stripeClients())
	if err != nil {
		return uuid.Nil, fmt.Errorf("converge: rail client not configured (stripe): %w", err)
	}
	svc := &StripeConvergeService{
		DB:                           env.DB,
		Clock:                        env.Clock,
		Prober:                       prober,
		PriceService:                 env.PriceService,
		ProductService:               env.ProductService,
		SubscriptionRepo:             env.SubscriptionRepo,
		SubscriptionLifecycleService: env.SubscriptionLifecycleService,
		PaymentService:               env.PaymentService,
		Log:                          env.Log,
	}
	return svc.Converge(ctx, req.SubscriptionReference)
}

// StripeConvergeService fetch-and-converges one Stripe subscription: it GETs
// the subscription (+ latest invoice) through the stripeapi choke point, then
//  1. creation leg: no local row yet, so create the membership from fetched
//     identity (subscription metadata / items / latest invoice), never from a
//     webhook payload;
//  2. mirror facts: fetch-sourced row facts outside the decider's vocabulary
//     (price remap, scheduled-cancel/resume marks);
//  3. lifecycle convergence: ReprojectAndSync over the fetched
//     snapshot (renewals, failures, provider-confirmed gone), with payment
//     backfill as the money record.
type StripeConvergeService struct {
	DB                           *db.DB
	Clock                        clockwork.Clock
	Prober                       *HTTPStripeLivenessProber
	PriceService                 *catalog.PriceService
	ProductService               *catalog.ProductService
	SubscriptionRepo             *subscriptions.SubscriptionRepo
	SubscriptionLifecycleService *subscriptions.SubscriptionLifecycleService
	PaymentService               *payments.PaymentService
	Log                          *slog.Logger
}

func (s *StripeConvergeService) now() time.Time { return timeutil.FirstClock(s.Clock).Now() }

// Converge fetches provider truth for one Stripe subscription and converges
// the local row to it. Idempotent; any error is retryable (the job backs off
// and the row keeps its state, access intact). Returns the affected customer
// id (uuid.Nil when nothing local was touched) for the inline convergence pass.
func (s *StripeConvergeService) Converge(ctx context.Context, railSubID string) (uuid.UUID, error) {
	railSubID = strings.TrimSpace(railSubID)
	if railSubID == "" {
		return uuid.Nil, fmt.Errorf("stripe converge: rail subscription id is required")
	}
	if s.Prober == nil {
		return uuid.Nil, fmt.Errorf("stripe converge: prober not configured")
	}
	now := s.now()
	reader := s.Prober

	// Only Stripe's resource_missing is Found=false; any other refusal (a
	// misrouted 404, a 401, the API down) retries, ending nothing.
	rec, err := s.Prober.ProbeSubscription(ctx, railSubID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("stripe converge: fetch %s: %w", railSubID, err)
	}

	sub, err := s.SubscriptionRepo.GetByPSPSubscriptionID(ctx, string(models.RailStripe), railSubID)
	if err != nil {
		if !db.IsNotFound(err) {
			return uuid.Nil, fmt.Errorf("stripe converge: load local subscription: %w", err)
		}
		if rec.Found {
			s.mirrorConvergeRecord(ctx, nil, railSubID, rec, now)
		}
		if !rec.Found {
			s.Log.InfoContext(ctx, "stripe converge: subscription unknown locally and gone at Stripe; nothing to do", "rail_subscription_id", railSubID)
			return uuid.Nil, webhooks.ForgetUnplacedSubscription(ctx, s.DB, string(models.RailStripe), railSubID)
		}
		return s.createFromFetchedRecord(ctx, railSubID, rec, reader, now)
	}
	s.mirrorConvergeRecord(ctx, sub, railSubID, rec, now)

	if !rec.Found {
		if err := webhooks.ForgetUnplacedSubscription(ctx, s.DB, string(models.RailStripe), railSubID); err != nil {
			return sub.CustomerID, err
		}
	} else {
		itemsRes, err := s.resolveFetchedItems(ctx, rec)
		if err != nil {
			return sub.CustomerID, fmt.Errorf("stripe converge: %s: %w", railSubID, err)
		}
		if err := s.applyFetchedMirrorFacts(ctx, railSubID, rec, itemsRes, now); err != nil {
			return sub.CustomerID, err
		}
		// Reload: mirror facts may have moved items, price, or cancel marks.
		if reloaded, rerr := s.SubscriptionRepo.GetByPSPSubscriptionID(ctx, string(models.RailStripe), railSubID); rerr == nil {
			sub = reloaded
		}
		deferred, err := s.recordFetchedBills(ctx, sub, rec, reader, now)
		if err != nil {
			return sub.CustomerID, err
		}
		if err := s.reconcileOrphanStatus(ctx, sub, rec, itemsRes, deferred, now); err != nil {
			return sub.CustomerID, err
		}
		// A charge Stripe made after a final cancel is a person's to refund,
		// and a member's subscription is stopped there.
		var scheduleActive *bool
		switch strings.ToLower(strings.TrimSpace(rec.Status)) {
		case "active", "trialing", "past_due", "unpaid":
			active := true
			scheduleActive = &active
		case "canceled", "incomplete_expired":
			active := false
			scheduleActive = &active
		}
		if err := reconcile.RaiseRefundsAfterCancel(ctx, s.DB, sub, now, scheduleActive); err != nil {
			return sub.CustomerID, fmt.Errorf("stripe converge: charges after cancel: %w", err)
		}
	}

	snap := StripeSnapshotFromLiveness(railSubID, rec, now)
	res, err := reconcile.ConvergeSubscriptionFromSnapshot(ctx, s.Log, s.DB, s.SubscriptionLifecycleService, sub, snap, now, 0)
	if err != nil {
		return sub.CustomerID, fmt.Errorf("stripe converge: %w", err)
	}
	s.Log.InfoContext(ctx, "stripe converge: converged from fetched truth", "rail_subscription_id", railSubID, "status", res.Status, "conclusive", res.Conclusive, "applied", res.Applied, "backfilled", res.Backfilled)

	return sub.CustomerID, nil
}

// createFromFetchedRecord is the signup/first-invoice leg: a Stripe checkout
// subscription has no local row until its first paid invoice. All facts come
// from the FETCHED record (metadata stamped by purchase, items, latest invoice).
// A live subscription it cannot land is kept as an orphan of its cause: price
// first (one mapping places many), then the customer, never guessed and never
// by email. One canceled after its first invoice was paid lands too when it
// can, its bills recorded, then ends as Stripe says; one that cannot is
// forgotten, as an ended subscription raises nothing.
func (s *StripeConvergeService) createFromFetchedRecord(ctx context.Context, railSubID string, rec StripeLivenessRecord, reader *HTTPStripeLivenessProber, now time.Time) (uuid.UUID, error) {
	status := strings.ToLower(strings.TrimSpace(rec.Status))
	if !rec.LatestInvoicePaid || (status != "active" && status != "trialing" && status != "canceled") {
		// Nothing settled yet (incomplete signup, unpaid first invoice) — the
		// row stays uncreated; the next event/pull re-wakes us.
		s.Log.InfoContext(ctx, "stripe converge: fetched subscription has no settled paid invoice; not creating membership", "rail_subscription_id", railSubID, "status", rec.Status, "invoice_paid", rec.LatestInvoicePaid)
		if status == "canceled" || status == "incomplete_expired" {
			return uuid.Nil, webhooks.ForgetUnplacedSubscription(ctx, s.DB, string(models.RailStripe), railSubID)
		}
		return uuid.Nil, nil
	}
	pspID, err := db.RequirePSPID(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	u := webhooks.UnplacedSubscription{PSP: pspID, Rail: string(models.RailStripe), Ref: railSubID, Price: rec.PriceID, Customer: rec.CustomerID, Unheld: true,
		Facts: map[string]any{"status": rec.Status, "latest_invoice": rec.LatestInvoiceID}}
	ended := status == "canceled"

	itemsRes, err := s.resolveFetchedItems(ctx, rec)
	if err != nil {
		return uuid.Nil, fmt.Errorf("stripe converge: %s: %w", railSubID, err)
	}
	if itemsRes.QuarantineKey != "" {
		if ended {
			return uuid.Nil, webhooks.ForgetUnplacedSubscription(ctx, s.DB, string(models.RailStripe), railSubID)
		}
		maps.Copy(u.Facts, itemsRes.QuarantineFacts)
		return uuid.Nil, u.Unattributed(ctx, s.DB, itemsRes.QuarantineKey)
	}
	if itemsRes.UnmappedPriceID != "" {
		if ended {
			return uuid.Nil, webhooks.ForgetUnplacedSubscription(ctx, s.DB, string(models.RailStripe), railSubID)
		}
		u.Price = itemsRes.UnmappedPriceID
		if terms, err := providercatalog.StripePrice(itemsRes.UnmappedPrice); err == nil {
			u.Facts["terms"] = terms.Stated()
		}
		return uuid.Nil, u.Keep(ctx, s.DB, blocks.PriceUnmapped(pspID, itemsRes.UnmappedPriceID))
	}
	primary := itemsRes.Items[0]
	priceID := primary.Price.ID

	userID := normalize.FirstNonEmpty(rec.Metadata["user_id"], rec.Metadata["userId"], rec.Metadata["uid"])
	if userID == "" && s.DB != nil && rec.CustomerID != "" {
		uid, err := payments.GetUserIDByRailCustomerID(ctx, s.DB, string(models.RailStripe), rec.CustomerID)
		switch {
		case err == nil:
			userID = strings.TrimSpace(uid)
		case !db.IsNotFound(err):
			return uuid.Nil, fmt.Errorf("stripe converge: attribute %s: %w", railSubID, err)
		}
	}
	switch {
	case userID == "" && ended:
		return uuid.Nil, webhooks.ForgetUnplacedSubscription(ctx, s.DB, string(models.RailStripe), railSubID)
	case userID == "" && rec.CustomerID == "":
		return uuid.Nil, u.Unattributed(ctx, s.DB, "customer_missing")
	case userID == "":
		return uuid.Nil, u.Keep(ctx, s.DB, blocks.CustomerUnlinked(pspID, rec.CustomerID))
	}
	if s.DB != nil && rec.CustomerID != "" {
		_ = payments.UpsertRailCustomer(ctx, s.DB, userID, string(models.RailStripe), rec.CustomerID)
	}

	var invoice StripeBill
	if rec.LatestBill != nil && rec.LatestBill.ID == rec.LatestInvoiceID {
		invoice = *rec.LatestBill
	} else {
		invoice, err = reader.ReadBill(ctx, rec.LatestInvoiceID)
		if err != nil {
			return uuid.Nil, fmt.Errorf("stripe converge: fetch initial invoice: %w", err)
		}
	}
	if invoice.SubscriptionID != railSubID || invoice.CustomerID != rec.CustomerID || invoice.Status != "paid" {
		return uuid.Nil, fmt.Errorf("stripe converge: initial invoice identity or settlement mismatch")
	}
	// Subscription metadata holds the accepted purchase identity; invoice
	// metadata alone need not carry it.
	if order := rec.Metadata["order_id"]; order != "" {
		meta := make(map[string]string, len(invoice.Metadata)+1)
		for k, v := range invoice.Metadata {
			meta[k] = v
		}
		meta["order_id"] = order
		invoice.Metadata = meta
	}
	var sub *models.Subscription
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.DB.NewWithPgxTx(tx)
		// No transaction ID here: all cash, including multiple partial
		// settlements, is recorded from the verified invoice payments below.
		var err error
		// It began when Stripe says, which may be long before this period.
		sub, _, err = s.SubscriptionLifecycleService.CreateMembershipTx(ctx, d, &subscriptions.CreateMembershipParams{
			UserID: userID, PriceID: priceID, Rail: models.RailStripe, RailSubscriptionID: &railSubID,
			CurrentPeriodStartsAt: zeroTimePtr(rec.CurrentPeriodStart), CurrentPeriodEndsAt: zeroTimePtr(rec.CurrentPeriodEnd),
			StartedAt: zeroTimePtr(rec.StartedAt), StartUnknown: rec.StartedAt.IsZero(),
			AmountProvided: true, Currency: invoice.Currency,
		})
		if err != nil {
			return err
		}
		// The row as stored: its PSP and collection policy are the
		// database's defaults, not the in-memory shape's.
		if sub, err = subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, sub.ID); err != nil {
			return err
		}
		// Sync all Stripe items (primary + add-ons with rail_item_id and
		// quantities) BEFORE recording the initial bill so multi-line invoice
		// lines link to their subscription_item_id immediately.
		if err := subscriptions.SyncProviderItemsTx(ctx, d, s.SubscriptionLifecycleService, sub, toProviderItems(itemsRes.Items), true, now); err != nil {
			return err
		}
		_, err = RecordStripeBill(ctx, d, sub, invoice, now)
		return err
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("stripe converge: create membership %s: %w", railSubID, err)
	}
	deferred, err := s.recordFetchedBills(ctx, sub, rec, reader, now)
	if err != nil {
		return sub.CustomerID, err
	}
	s.Log.InfoContext(ctx, "stripe converge: membership created from fetched record", "rail_subscription_id", railSubID, "subscription_id", sub.ID, "user_id", userID, "items", len(itemsRes.Items))
	if price := firstDeferred(deferred); price != "" {
		return sub.CustomerID, s.keepDeferred(ctx, sub, rec, price, deferred[price], now)
	}
	if err := webhooks.ForgetUnplacedSubscription(ctx, s.DB, string(models.RailStripe), railSubID); err != nil {
		return sub.CustomerID, err
	}
	if ended {
		landed, err := s.SubscriptionRepo.GetByPSPSubscriptionID(ctx, string(models.RailStripe), railSubID)
		if err != nil {
			return sub.CustomerID, fmt.Errorf("stripe converge: reload %s: %w", railSubID, err)
		}
		snap := StripeSnapshotFromLiveness(railSubID, rec, now)
		if _, err := reconcile.ConvergeSubscriptionFromSnapshot(ctx, s.Log, s.DB, s.SubscriptionLifecycleService, landed, snap, now, 0); err != nil {
			return sub.CustomerID, fmt.Errorf("stripe converge: %w", err)
		}
	}

	return sub.CustomerID, nil
}

type resolvedStripeItem struct {
	StripeItemID  string
	StripePriceID string
	Price         *models.Price
	Product       *models.Product
	Quantity      *int
}

type fetchedItemsResolution struct {
	Items           []resolvedStripeItem
	UnmappedPriceID string
	UnmappedPrice   json.RawMessage
	QuarantineKey   string
	QuarantineFacts map[string]any
}

// resolveFetchedItems resolves every Stripe subscription item onto a local
// catalog price + product, enforcing MaxSubscriptionItems and detecting
// duplicate product_id / tier_group across items before any DB write.
func (s *StripeConvergeService) resolveFetchedItems(ctx context.Context, rec StripeLivenessRecord) (fetchedItemsResolution, error) {
	rawItems := rec.Items
	if len(rawItems) == 0 && (rec.PriceID != "" || normalize.FirstNonEmpty(rec.Metadata["internal_price_id"], rec.Metadata["price_id"]) != "") {
		rawItems = []StripeLivenessItem{{PriceID: rec.PriceID, Price: rec.Price}}
	}
	if len(rawItems) == 0 {
		return fetchedItemsResolution{}, fmt.Errorf("unable to resolve price from fetched subscription")
	}
	if len(rawItems) > billing.MaxSubscriptionItems {
		return fetchedItemsResolution{
			QuarantineKey:   "too_many_items",
			QuarantineFacts: map[string]any{"items": len(rawItems), "max_items": billing.MaxSubscriptionItems},
		}, nil
	}

	resolved := make([]resolvedStripeItem, 0, len(rawItems))
	seenProducts := make(map[uuid.UUID]struct{}, len(rawItems))
	seenTierGroups := make(map[string]struct{}, len(rawItems))

	for i, item := range rawItems {
		price, unmapped, err := s.resolveItemPrice(ctx, rec, item, len(rawItems) == 1 && i == 0)
		if err != nil {
			return fetchedItemsResolution{}, err
		}
		if unmapped {
			return fetchedItemsResolution{
				UnmappedPriceID: item.PriceID,
				UnmappedPrice:   item.Price,
			}, nil
		}
		product, err := s.ProductService.GetByID(ctx, price.ProductID)
		if err != nil {
			return fetchedItemsResolution{}, fmt.Errorf("product %s lookup: %w", price.ProductID, err)
		}
		if _, dup := seenProducts[product.ID]; dup {
			return fetchedItemsResolution{
				QuarantineKey: "duplicate_item_product",
				QuarantineFacts: map[string]any{
					"product_id":      product.ID.String(),
					"stripe_price_id": item.PriceID,
					"items":           len(rawItems),
				},
			}, nil
		}
		seenProducts[product.ID] = struct{}{}
		if product.TierGroup != nil {
			if tg := strings.TrimSpace(*product.TierGroup); tg != "" {
				if _, dup := seenTierGroups[tg]; dup {
					return fetchedItemsResolution{
						QuarantineKey: "duplicate_item_tier_group",
						QuarantineFacts: map[string]any{
							"tier_group":      tg,
							"product_id":      product.ID.String(),
							"stripe_price_id": item.PriceID,
							"items":           len(rawItems),
						},
					}, nil
				}
				seenTierGroups[tg] = struct{}{}
			}
		}
		var qty *int
		if item.Quantity != nil {
			if *item.Quantity > catalogwire.MaxQuantity {
				return fetchedItemsResolution{
					QuarantineKey: "item_quantity_out_of_range",
					QuarantineFacts: map[string]any{
						"stripe_item_id":  item.ID,
						"stripe_price_id": item.PriceID,
						"quantity":        *item.Quantity,
						"max_quantity":    catalogwire.MaxQuantity,
					},
				}, nil
			}
			if *item.Quantity > 1 || price.Quantity != nil {
				q := *item.Quantity
				qty = &q
			}
		}
		resolved = append(resolved, resolvedStripeItem{
			StripeItemID:  item.ID,
			StripePriceID: item.PriceID,
			Price:         price,
			Product:       product,
			Quantity:      qty,
		})
	}
	return fetchedItemsResolution{Items: resolved}, nil
}

func (s *StripeConvergeService) resolveItemPrice(ctx context.Context, rec StripeLivenessRecord, item StripeLivenessItem, allowMetadataFallback bool) (*models.Price, bool, error) {
	if allowMetadataFallback {
		if idStr := normalize.FirstNonEmpty(rec.Metadata["internal_price_id"], rec.Metadata["price_id"]); idStr != "" {
			if priceID, err := uuid.Parse(idStr); err == nil {
				price, err := s.PriceService.GetByID(ctx, priceID)
				if err != nil {
					return nil, false, fmt.Errorf("price lookup failed: %w", err)
				}
				return price, false, nil
			}
		}
	}
	if item.PriceID != "" {
		price, err := s.PriceService.GetByStripePriceID(ctx, item.PriceID)
		if db.IsNotFound(err) {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("stripe price %s lookup: %w", item.PriceID, err)
		}
		return price, false, nil
	}
	return nil, false, fmt.Errorf("unable to resolve price from fetched subscription item %s", item.ID)
}

// orderResolvedItemsForSubscription picks the primary item deterministically:
// existing live primary row matching rail_item_id, else existing live primary
// row matching price_id, else sub.PriceID, else items[0]. Remaining items keep
// their Stripe order.
func orderResolvedItemsForSubscription(items []resolvedStripeItem, sub *models.Subscription, liveItems []gen.BillingSubscriptionItem) []resolvedStripeItem {
	if len(items) <= 1 {
		return items
	}
	primaryIdx := -1
	var existingPrimary *gen.BillingSubscriptionItem
	for i := range liveItems {
		if liveItems[i].IsPrimary {
			existingPrimary = &liveItems[i]
			break
		}
	}
	if existingPrimary != nil && existingPrimary.RailItemID != nil {
		for i, it := range items {
			if it.StripeItemID != "" && it.StripeItemID == *existingPrimary.RailItemID {
				primaryIdx = i
				break
			}
		}
	}
	if primaryIdx < 0 && existingPrimary != nil && existingPrimary.PriceID != nil {
		for i, it := range items {
			if it.Price.ID == *existingPrimary.PriceID {
				primaryIdx = i
				break
			}
		}
	}
	if primaryIdx < 0 && sub != nil && sub.PriceID != uuid.Nil {
		for i, it := range items {
			if it.Price.ID == sub.PriceID {
				primaryIdx = i
				break
			}
		}
	}
	if primaryIdx <= 0 {
		return items
	}
	ordered := make([]resolvedStripeItem, 0, len(items))
	ordered = append(ordered, items[primaryIdx])
	for i, it := range items {
		if i != primaryIdx {
			ordered = append(ordered, it)
		}
	}
	return ordered
}

func toProviderItems(items []resolvedStripeItem) []subscriptions.ProviderSubscriptionItem {
	out := make([]subscriptions.ProviderSubscriptionItem, 0, len(items))
	for _, it := range items {
		out = append(out, subscriptions.ProviderSubscriptionItem{
			RailItemID: it.StripeItemID,
			Price:      it.Price,
			Product:    it.Product,
			Quantity:   it.Quantity,
		})
	}
	return out
}

// recordFetchedBills walks the complete subscription history and fetches each
// specific invoice. Replayed or unordered webhooks cannot replace an earlier
// bill with latest_invoice. Each callback owns one local transaction. A bill
// with a line on a price no price of ours binds is deferred, and returned by
// that price: the subscription waits on it until it is mapped.
func (s *StripeConvergeService) recordFetchedBills(ctx context.Context, sub *models.Subscription, rec StripeLivenessRecord, reader *HTTPStripeLivenessProber, now time.Time) (map[string][]string, error) {
	deferred := map[string][]string{}
	err := reader.VisitSubscriptionBills(ctx, sub.RailSubscriptionID, func(invoice StripeBill) error {
		if invoice.CustomerID != rec.CustomerID {
			return fmt.Errorf("Stripe invoice %s belongs to a different customer", invoice.ID)
		}
		for _, line := range invoice.Lines {
			if line.PriceID == "" || line.Amount < 0 {
				continue
			}
			if _, err := s.PriceService.GetByStripePriceID(ctx, line.PriceID); db.IsNotFound(err) {
				deferred[line.PriceID] = append(deferred[line.PriceID], invoice.ID)
				return nil
			} else if err != nil {
				return err
			}
		}
		if invoice.Reason == "subscription_create" && rec.Metadata["order_id"] != "" {
			if invoice.Metadata == nil {
				invoice.Metadata = map[string]string{}
			}
			invoice.Metadata["order_id"] = rec.Metadata["order_id"]
		}
		return s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			d := s.DB.NewWithPgxTx(tx)
			current, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, sub.ID)
			if err != nil {
				return err
			}
			_, err = RecordStripeBill(ctx, d, current, invoice, now)
			return err
		})
	})
	return deferred, err
}

// firstDeferred is the price a subscription with deferred bills waits on.
func firstDeferred(deferred map[string][]string) string {
	if len(deferred) == 0 {
		return ""
	}
	return slices.Sorted(maps.Keys(deferred))[0]
}

// keepDeferred keeps a held subscription as an orphan of the unmapped price
// its deferred bills name.
func (s *StripeConvergeService) keepDeferred(ctx context.Context, sub *models.Subscription, rec StripeLivenessRecord, price string, invoices []string, now time.Time) error {
	u := webhooks.UnplacedSubscription{PSP: sub.PspID, Rail: string(models.RailStripe), Ref: sub.RailSubscriptionID, Price: price, Customer: rec.CustomerID,
		Facts: map[string]any{"subscription_id": sub.ID, "held_price_id": sub.PriceID, "deferred_invoices": invoices}}
	return u.Keep(ctx, s.DB, blocks.PriceUnmapped(sub.PspID, price))
}

// applyFetchedMirrorFacts mirrors the Stripe facts outside the decider's
// vocabulary, under the row lock and through the lifecycle machine:
//   - a portal cancel at period end is the user's period-end cancel;
//   - a portal resume undoes only that user cancel, inside the paid period;
//   - all live Stripe items (primary + add-ons with rail_item_id and seats)
//     converge onto billing.subscription_items, with primary price moves still
//     gated on a paid invoice for the new price; an unmapped price or invalid
//     duplicate product/tier_group keeps the paid state intact and holds an
//     orphan until resolved.
func (s *StripeConvergeService) applyFetchedMirrorFacts(ctx context.Context, railSubID string, rec StripeLivenessRecord, itemsRes fetchedItemsResolution, now time.Time) error {
	status := strings.ToLower(strings.TrimSpace(rec.Status))
	remoteAlive := status == "active" || status == "trialing"
	ended := status == "canceled" || status == "incomplete_expired"

	return s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := db.NewWithPgxTx(s.Log, tx)
		subRepo := subscriptions.NewSubscriptionRepo(txdb)
		peek, err := subRepo.GetByPSPSubscriptionID(ctx, string(models.RailStripe), railSubID)
		if err != nil {
			if db.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("stripe converge: load subscription for mirror facts: %w", err)
		}
		if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
			MerchantID: peek.MerchantID,
			ID:         peek.CustomerID,
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("stripe converge: lock customer for mirror facts: %w", err)
		}
		sub, err := subRepo.GetByPSPSubscriptionIDForUpdate(ctx, string(models.RailStripe), railSubID)
		if err != nil {
			if db.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("stripe converge: load subscription for mirror facts: %w", err)
		}

		// A cancel or resume not yet at Stripe leaves Stripe's
		// cancel_at_period_end as it was: that is what it changes, not a
		// portal change.
		pending := func(intentType string) (bool, error) {
			open, err := gen.New(tx).HasOpenStripeOperation(ctx, gen.HasOpenStripeOperationParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, IntentType: intentType})
			if err != nil {
				return false, fmt.Errorf("stripe converge: read pending %s: %w", intentType, err)
			}
			return open, nil
		}
		resuming, err := pending(intents.TypeStripeResumeSubscription)
		if err != nil {
			return err
		}
		canceling, err := pending(intents.TypeProviderCancel)
		if err != nil {
			return err
		}
		switch {
		case remoteAlive && rec.CancelAtPeriodEnd && sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd && !resuming:
			if err := s.mirrorPortalCancel(ctx, txdb, sub, now); err != nil {
				return err
			}
		case remoteAlive && !rec.CancelAtPeriodEnd && (sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd) && !canceling &&
			sub.EndReason != nil && *sub.EndReason == models.EndReasonUser:
			if err := s.mirrorPortalResume(ctx, txdb, sub, now); err != nil {
				return err
			}
		}

		if sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd || ended {
			return nil
		}
		if itemsRes.UnmappedPriceID != "" {
			s.Log.WarnContext(ctx, "stripe converge: Stripe subscription contains an unmapped price; keeping current items", "stripe_price_id", itemsRes.UnmappedPriceID, "subscription_id", sub.ID)
			return nil
		}
		if itemsRes.QuarantineKey != "" {
			s.Log.WarnContext(ctx, "stripe converge: Stripe subscription items quarantined; keeping current items", "quarantine", itemsRes.QuarantineKey, "subscription_id", sub.ID)
			return nil
		}
		if len(itemsRes.Items) == 0 {
			return nil
		}

		liveItems, err := gen.New(tx).ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
		})
		if err != nil {
			return fmt.Errorf("stripe converge: load live items: %w", err)
		}
		ordered := orderResolvedItemsForSubscription(itemsRes.Items, sub, liveItems)
		primary := ordered[0]
		allowPrimaryMove := primary.Price.ID == sub.PriceID || (rec.LatestInvoicePaid && slices.Contains(rec.LatestInvoicePriceIDs, primary.StripePriceID))
		if !allowPrimaryMove {
			s.Log.InfoContext(ctx, "stripe converge: price moved at Stripe without a paid invoice for it; keeping the paid tier", "stripe_price_id", primary.StripePriceID, "subscription_id", sub.ID, "invoice", rec.LatestInvoiceID)
		}
		if err := subscriptions.SyncProviderItemsTx(ctx, txdb, s.SubscriptionLifecycleService, sub, toProviderItems(ordered), allowPrimaryMove, now); err != nil {
			return fmt.Errorf("stripe converge: %w", err)
		}
		return nil
	})
}

func (s *StripeConvergeService) reconcileOrphanStatus(ctx context.Context, sub *models.Subscription, rec StripeLivenessRecord, itemsRes fetchedItemsResolution, deferred map[string][]string, now time.Time) error {
	status := strings.ToLower(strings.TrimSpace(rec.Status))
	ended := status == "canceled" || status == "incomplete_expired"
	switch {
	case !ended && itemsRes.QuarantineKey != "":
		facts := map[string]any{"subscription_id": sub.ID, "held_price_id": sub.PriceID, "status": rec.Status}
		maps.Copy(facts, itemsRes.QuarantineFacts)
		u := webhooks.UnplacedSubscription{PSP: sub.PspID, Rail: string(models.RailStripe), Ref: sub.RailSubscriptionID, Price: rec.PriceID, Customer: rec.CustomerID, Facts: facts}
		return u.Unattributed(ctx, s.DB, itemsRes.QuarantineKey)
	case len(deferred) > 0:
		price := firstDeferred(deferred)
		return s.keepDeferred(ctx, sub, rec, price, deferred[price], now)
	case !ended && itemsRes.UnmappedPriceID != "":
		return s.keepDeferred(ctx, sub, rec, itemsRes.UnmappedPriceID, nil, now)
	default:
		return s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return webhooks.ForgetUnplacedInTx(ctx, gen.New(tx), sub.MerchantID, sub.PspID, blocks.OrphanSubject(blocks.OrphanSubscription, rails.SubscriptionKey(string(models.RailStripe), sub.RailSubscriptionID)))
		})
	}
}

// mirrorPortalCancel applies a Stripe portal cancel as the user's period-end
// cancel. Stripe already holds the schedule, so no provider cancel is queued.
func (s *StripeConvergeService) mirrorPortalCancel(ctx context.Context, txdb *db.DB, sub *models.Subscription, now time.Time) error {
	ctx = history.WithAttribution(ctx, history.Attribution{Origin: "provider"})
	end := now
	if sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.After(now) {
		end = *sub.CurrentPeriodEndsAt
	}
	return s.SubscriptionLifecycleService.ApplyLocalCancellation(ctx, txdb, sub, subscriptions.LocalCancellation{
		EndedAt:       end,
		EndReason:     models.EndReasonUser,
		RevokeReason:  models.AccessRevokeAdmin,
		RevokeAsOf:    now,
		RevokeSources: []models.AccessSourceType{models.AccessSourceGrace},
	})
}

func (s *StripeConvergeService) mirrorConvergeRecord(ctx context.Context, sub *models.Subscription, railSubID string, rec StripeLivenessRecord, now time.Time) {
	if s.DB == nil {
		return
	}
	if sub != nil && sub.CollectionPolicy == models.CollectionPolicyEngine {
		return
	}
	var merchantID, pspID uuid.UUID
	if sub != nil {
		merchantID, pspID = sub.MerchantID, sub.PspID
	}
	if merchantID == uuid.Nil {
		if mid, ok := merchant.FromContext(ctx); ok {
			merchantID = mid.UUID()
		}
	}
	if pspID == uuid.Nil {
		pspID = db.PSPIDFromContext(ctx)
	}
	if merchantID == uuid.Nil || pspID == uuid.Nil {
		return
	}
	if !rec.Found {
		if sub == nil {
			return
		}
		if err := reconcile.MarkProviderScheduleAbsent(ctx, s.DB.Gen(ctx), merchantID, pspID, models.RailStripe, railSubID, now, reconcile.ObservationSourceWebhook); err != nil {
			s.Log.WarnContext(ctx, "stripe converge: mirroring absent schedule failed", "rail_subscription_id", railSubID, logx.Err(err))
		}
		return
	}
	snap := StripeSnapshotFromLiveness(railSubID, rec, now)
	for _, rs := range snap.Subscriptions {
		if err := reconcile.MirrorProviderSchedule(ctx, s.DB.Gen(ctx), merchantID, pspID, reconcile.ProviderStripe, rs, now, reconcile.ObservationSourceWebhook, nil); err != nil {
			s.Log.WarnContext(ctx, "stripe converge: mirroring provider schedule failed", "rail_subscription_id", railSubID, logx.Err(err))
		}
	}
}

// mirrorPortalResume applies a Stripe portal resume. Resuming is refused once
// the paid period is over: only a payment reactivates from then on.
func (s *StripeConvergeService) mirrorPortalResume(ctx context.Context, txdb *db.DB, sub *models.Subscription, now time.Time) error {
	nowUTC := now.UTC()
	canResume := sub.EndReason != nil &&
		sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.After(nowUTC) &&
		((sub.Status == models.StatusActive && sub.CancelAtPeriodEnd) ||
			(sub.Status == models.StatusEnded && (sub.EndedAt == nil || !sub.EndedAt.Before(*sub.CurrentPeriodEndsAt))))
	if !canResume {
		s.Log.InfoContext(ctx, "stripe converge: Stripe resumed a subscription whose paid period is over; waiting for a payment", "subscription_id", sub.ID)
		return nil
	}
	anchor := nowUTC.Format(time.RFC3339Nano)
	if sub.CanceledAt != nil && !sub.CanceledAt.IsZero() {
		anchor = sub.CanceledAt.UTC().Format(time.RFC3339Nano)
	}
	if err := subscriptionlog.AppendFact(ctx, txdb.Gen(ctx), subscriptionlog.FactParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
		FactType:       subscriptionlog.FactResumeRequested,
		EffectiveAt:    nowUTC,
		ObservedAt:     nowUTC,
		DedupeKey:      "stripe_portal_resume:" + anchor,
		Source:         "provider",
	}); err != nil {
		return fmt.Errorf("stripe converge: append resume fact: %w", err)
	}
	by := subscriptionlog.By(ctx, "resume")
	by.Origin = "provider"
	if _, err := subscriptions.ReprojectEngine(ctx, txdb, sub, nowUTC, by); err != nil {
		return fmt.Errorf("stripe converge: write resume: %w", err)
	}
	return nil
}
