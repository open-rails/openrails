package stripe

import (
	"context"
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

	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/catalog/providercatalog"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/normalize"
	"github.com/open-rails/openrails/internal/shared/timeutil"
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
	prober, err := subscriptions.NewStripeLivenessProber(ctx, railConfigs)
	if err != nil {
		return uuid.Nil, fmt.Errorf("converge: rail client not configured (stripe): %w", err)
	}
	prober.HTTPClient = r.stripeClients().ReadOnlyClient(0)
	svc := &StripeConvergeService{
		DB:                           env.DB,
		Clock:                        env.Clock,
		Prober:                       prober,
		PriceService:                 env.PriceService,
		ProductService:               env.ProductService,
		SubscriptionRepo:             env.SubscriptionRepo,
		SubscriptionLifecycleService: env.SubscriptionLifecycleService,
		PaymentService:               env.PaymentService,
		MoneyService:                 env.MoneyService,
		CollectionService:            env.CollectionService,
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
//  3. decider convergence: reconcile.Decide/ApplyDecision over the fetched
//     snapshot (renewals, failures, provider-confirmed gone), with payment
//     backfill as the money record.
type StripeConvergeService struct {
	DB                           *db.DB
	Clock                        clockwork.Clock
	Prober                       *subscriptions.HTTPStripeLivenessProber
	PriceService                 *catalog.PriceService
	ProductService               *catalog.ProductService
	SubscriptionRepo             *subscriptions.SubscriptionRepo
	SubscriptionLifecycleService *subscriptions.SubscriptionLifecycleService
	PaymentService               *payments.PaymentService
	MoneyService                 *checkout.MoneyService
	CollectionService            *checkout.CollectionService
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
		if !rec.Found {
			s.Log.InfoContext(ctx, "stripe converge: subscription unknown locally and gone at Stripe; nothing to do", "rail_subscription_id", railSubID)
			return uuid.Nil, webhooks.ForgetUnplacedSubscription(ctx, s.DB, string(models.RailStripe), railSubID)
		}
		return s.createFromFetchedRecord(ctx, railSubID, rec, reader, now)
	}

	if !rec.Found {
		if err := webhooks.ForgetUnplacedSubscription(ctx, s.DB, string(models.RailStripe), railSubID); err != nil {
			return sub.CustomerID, err
		}
	} else {
		deferred, err := s.recordFetchedBills(ctx, sub, rec, reader, now)
		if err != nil {
			return sub.CustomerID, err
		}
		if err := s.applyFetchedMirrorFacts(ctx, railSubID, rec, deferred, now); err != nil {
			return sub.CustomerID, err
		}
		// Reload: the mirror facts may have moved price/cancel marks.
		if reloaded, rerr := s.SubscriptionRepo.GetByPSPSubscriptionID(ctx, string(models.RailStripe), railSubID); rerr == nil {
			sub = reloaded
		}
		// A charge Stripe made after a final cancel is a person's to refund,
		// and a member's subscription is stopped there.
		if err := reconcile.RaiseRefundsAfterCancel(ctx, s.DB, sub, now); err != nil {
			return sub.CustomerID, fmt.Errorf("stripe converge: charges after cancel: %w", err)
		}
	}

	snap := reconcile.StripeSnapshotFromLiveness(railSubID, rec, now)
	res, err := reconcile.ConvergeSubscriptionFromSnapshot(ctx, s.Log, s.DB, s.SubscriptionLifecycleService, sub, snap, now, 0)
	if err != nil {
		return sub.CustomerID, fmt.Errorf("stripe converge: %w", err)
	}
	s.Log.InfoContext(ctx, "stripe converge: decided from fetched truth", "rail_subscription_id", railSubID, "transition", res.Decision.Kind.String(), "reason", res.Decision.Reason, "applied", res.Applied, "backfilled", res.Backfilled)

	return sub.CustomerID, nil
}

// createFromFetchedRecord is the signup/first-invoice leg: a Stripe checkout
// subscription has no local row until its first paid invoice. All facts come
// from the FETCHED record (metadata stamped by purchase, latest invoice). A
// live subscription it cannot land is kept as an orphan of its cause: price
// first (one mapping places many), then the customer, never guessed and never
// by email. One billing several prices is unattributed: no mapping places it.
// One canceled after its first invoice was paid lands too when it can, its
// bills recorded, then ends as Stripe says; one that cannot is forgotten, as
// an ended subscription raises nothing.
func (s *StripeConvergeService) createFromFetchedRecord(ctx context.Context, railSubID string, rec subscriptions.StripeLivenessRecord, reader *subscriptions.HTTPStripeLivenessProber, now time.Time) (uuid.UUID, error) {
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
	// A subscription is held on one price: one billing several lands on none.
	if rec.Items > 1 {
		if status == "canceled" {
			return uuid.Nil, webhooks.ForgetUnplacedSubscription(ctx, s.DB, string(models.RailStripe), railSubID)
		}
		u.Facts["prices"] = rec.Items
		return uuid.Nil, u.Unattributed(ctx, s.DB, "several_prices")
	}

	priceID, _, unmapped, err := s.resolveFetchedPrice(ctx, rec)
	if err != nil {
		return uuid.Nil, fmt.Errorf("stripe converge: %s: %w", railSubID, err)
	}
	ended := status == "canceled"
	if unmapped && ended {
		return uuid.Nil, webhooks.ForgetUnplacedSubscription(ctx, s.DB, string(models.RailStripe), railSubID)
	}
	if unmapped {
		// The subscription's item states its price: its record keeps it.
		if terms, err := providercatalog.StripePrice(rec.Price); err == nil {
			u.Facts["terms"] = terms.Stated()
		}
		return uuid.Nil, u.Keep(ctx, s.DB, blocks.PriceUnmapped(pspID, rec.PriceID))
	}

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

	invoice, err := reader.ReadBill(ctx, rec.LatestInvoiceID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("stripe converge: fetch initial invoice: %w", err)
	}
	if invoice.SubscriptionID != railSubID || invoice.CustomerID != rec.CustomerID || invoice.Status != "paid" {
		return uuid.Nil, fmt.Errorf("stripe converge: initial invoice identity or settlement mismatch")
	}
	// Subscription metadata holds the accepted purchase identity; invoice
	// metadata alone need not carry it.
	if invoice.Metadata == nil {
		invoice.Metadata = map[string]string{}
	}
	if order := rec.Metadata["order_id"]; order != "" {
		invoice.Metadata["order_id"] = order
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
		_, err = subscriptions.RecordStripeBill(ctx, d, sub, invoice, now)
		return err
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("stripe converge: create membership %s: %w", railSubID, err)
	}
	deferred, err := s.recordFetchedBills(ctx, sub, rec, reader, now)
	if err != nil {
		return sub.CustomerID, err
	}
	s.Log.InfoContext(ctx, "stripe converge: membership created from fetched record", "rail_subscription_id", railSubID, "subscription_id", sub.ID, "user_id", userID)
	if price := firstDeferred(deferred); price != "" {
		return sub.CustomerID, s.keepDeferred(ctx, sub, rec, price, deferred[price], now)
	}
	if ended {
		landed, err := s.SubscriptionRepo.GetByPSPSubscriptionID(ctx, string(models.RailStripe), railSubID)
		if err != nil {
			return sub.CustomerID, fmt.Errorf("stripe converge: reload %s: %w", railSubID, err)
		}
		snap := reconcile.StripeSnapshotFromLiveness(railSubID, rec, now)
		if _, err := reconcile.ConvergeSubscriptionFromSnapshot(ctx, s.Log, s.DB, s.SubscriptionLifecycleService, landed, snap, now, 0); err != nil {
			return sub.CustomerID, fmt.Errorf("stripe converge: %w", err)
		}
	}

	return sub.CustomerID, nil
}

// resolveFetchedPrice maps the fetched record to a local price: metadata
// internal_price_id (purchase-stamped) first, then the Stripe price id.
// unmapped is a Stripe price no price of ours binds; a lookup failure is an
// error.
func (s *StripeConvergeService) resolveFetchedPrice(ctx context.Context, rec subscriptions.StripeLivenessRecord) (uuid.UUID, *models.Price, bool, error) {
	if idStr := normalize.FirstNonEmpty(rec.Metadata["internal_price_id"], rec.Metadata["price_id"]); idStr != "" {
		if priceID, err := uuid.Parse(idStr); err == nil {
			price, err := s.PriceService.GetByID(ctx, priceID)
			if err != nil {
				return uuid.Nil, nil, false, fmt.Errorf("price lookup failed: %w", err)
			}
			return priceID, price, false, nil
		}
	}
	if rec.PriceID != "" {
		price, err := s.PriceService.GetByStripePriceID(ctx, rec.PriceID)
		if db.IsNotFound(err) {
			return uuid.Nil, nil, true, nil
		}
		if err != nil {
			return uuid.Nil, nil, false, fmt.Errorf("stripe price %s lookup: %w", rec.PriceID, err)
		}
		return price.ID, price, false, nil
	}
	return uuid.Nil, nil, false, fmt.Errorf("unable to resolve price from fetched subscription")
}

// recordFetchedBills walks the complete subscription history and fetches each
// specific invoice. Replayed or unordered webhooks cannot replace an earlier
// bill with latest_invoice. Each callback owns one local transaction. A bill
// with a line on a price no price of ours binds is deferred, and returned by
// that price: the subscription waits on it until it is mapped.
func (s *StripeConvergeService) recordFetchedBills(ctx context.Context, sub *models.Subscription, rec subscriptions.StripeLivenessRecord, reader *subscriptions.HTTPStripeLivenessProber, now time.Time) (map[string][]string, error) {
	deferred := map[string][]string{}
	err := reader.VisitSubscriptionBills(ctx, sub.RailSubscriptionID, func(invoice subscriptions.StripeBill) error {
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
			_, err = subscriptions.RecordStripeBill(ctx, d, current, invoice, now)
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
func (s *StripeConvergeService) keepDeferred(ctx context.Context, sub *models.Subscription, rec subscriptions.StripeLivenessRecord, price string, invoices []string, now time.Time) error {
	u := webhooks.UnplacedSubscription{PSP: sub.PspID, Rail: string(models.RailStripe), Ref: sub.RailSubscriptionID, Price: price, Customer: rec.CustomerID,
		Facts: map[string]any{"subscription_id": sub.ID, "held_price_id": sub.PriceID, "deferred_invoices": invoices}}
	return u.Keep(ctx, s.DB, blocks.PriceUnmapped(sub.PspID, price))
}

// applyFetchedMirrorFacts mirrors the Stripe facts outside the decider's
// vocabulary, under the row lock and through the lifecycle machine:
//   - a portal cancel at period end is the user's period-end cancel;
//   - a portal resume undoes only that user cancel, inside the paid period;
//   - a price move takes effect only with a paid invoice for the new price;
//     a move onto an unmapped price keeps the paid tier and waits as an
//     orphan of the price until it is mapped.
//
// Its orphan record clears only once no bill waits on an unmapped price.
func (s *StripeConvergeService) applyFetchedMirrorFacts(ctx context.Context, railSubID string, rec subscriptions.StripeLivenessRecord, deferred map[string][]string, now time.Time) error {
	var (
		waiting *models.Subscription
		waitOn  string
	)
	status := strings.ToLower(strings.TrimSpace(rec.Status))
	remoteAlive := status == "active" || status == "trialing"
	ended := status == "canceled" || status == "incomplete_expired"

	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := db.NewWithPgxTx(s.Log, tx)
		subRepo := subscriptions.NewSubscriptionRepo(txdb)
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
		case remoteAlive && rec.CancelAtPeriodEnd && sub.Status != models.StatusCanceled && !resuming:
			if err := s.mirrorPortalCancel(ctx, txdb, sub, now); err != nil {
				return err
			}
		case remoteAlive && !rec.CancelAtPeriodEnd && sub.Status == models.StatusCanceled && !canceling &&
			sub.CancelType != nil && *sub.CancelType == models.CancelTypeUser:
			if err := s.mirrorPortalResume(ctx, txdb, sub, now); err != nil {
				return err
			}
		}

		var price *models.Price
		unmapped := false
		if sub.Status != models.StatusCanceled && !ended && rec.PriceID != "" {
			if price, unmapped, err = s.paidPriceMove(ctx, sub, rec); err != nil {
				return err
			}
		}
		switch {
		case len(deferred) > 0:
			waiting, waitOn = sub, firstDeferred(deferred)
		case unmapped:
			waiting, waitOn = sub, rec.PriceID
		default:
			if err := webhooks.ForgetUnplacedInTx(ctx, gen.New(tx), sub.MerchantID, sub.PspID, blocks.OrphanSubject(blocks.OrphanSubscription, rails.SubscriptionKey(string(models.RailStripe), railSubID))); err != nil {
				return err
			}
		}
		if price == nil {
			return nil
		}
		if err := subscriptions.AdoptProviderPrice(ctx, txdb, sub, price, now, s.Clock); err != nil {
			return fmt.Errorf("stripe converge: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if waiting != nil {
		return s.keepDeferred(ctx, waiting, rec, waitOn, deferred[waitOn], now)
	}
	return nil
}

// mirrorPortalCancel applies a Stripe portal cancel as the user's period-end
// cancel. Stripe already holds the schedule, so no provider cancel is queued.
func (s *StripeConvergeService) mirrorPortalCancel(ctx context.Context, txdb *db.DB, sub *models.Subscription, now time.Time) error {
	end := now
	if sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.After(now) {
		end = *sub.CurrentPeriodEndsAt
	}
	return s.SubscriptionLifecycleService.ApplyLocalCancellation(ctx, txdb, sub, subscriptions.LocalCancellation{
		EndedAt:       end,
		CancelType:    models.CancelTypeUser,
		RevokeReason:  models.AccessRevokeAdmin,
		RevokeAsOf:    now,
		RevokeSources: []models.AccessSourceType{models.AccessSourceGrace},
	})
}

// mirrorPortalResume applies a Stripe portal resume. The machine refuses it
// once the paid period is over: only a payment reactivates from then on.
func (s *StripeConvergeService) mirrorPortalResume(ctx context.Context, txdb *db.DB, sub *models.Subscription, now time.Time) error {
	effects, err := subscriptions.Transition(sub, lifecycle.Resume{At: now}, now)
	if errors.Is(err, lifecycle.ErrIllegal) {
		s.Log.InfoContext(ctx, "stripe converge: Stripe resumed a subscription whose paid period is over; waiting for a payment", "subscription_id", sub.ID)
		return nil
	}
	if err != nil || len(effects) == 0 {
		return err
	}
	if err := subscriptions.NewSubscriptionRepo(txdb).UpdateAt(ctx, sub, now); err != nil {
		return fmt.Errorf("stripe converge: write resume: %w", err)
	}
	return nil
}

// paidPriceMove returns the new local price when the Stripe price moved and
// the latest paid invoice bills it. A portal upgrade whose invoice is still
// open grants nothing. unmapped is a move onto a price no price of ours binds.
func (s *StripeConvergeService) paidPriceMove(ctx context.Context, sub *models.Subscription, rec subscriptions.StripeLivenessRecord) (*models.Price, bool, error) {
	price, err := s.PriceService.GetByStripePriceID(ctx, rec.PriceID)
	if db.IsNotFound(err) {
		s.Log.WarnContext(ctx, "stripe converge: price moved at Stripe onto an unmapped price; keeping the paid tier", "stripe_price_id", rec.PriceID, "subscription_id", sub.ID)
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("stripe converge: price %s lookup: %w", rec.PriceID, err)
	}
	if price.ID == sub.PriceID {
		return nil, false, nil
	}
	if !rec.LatestInvoicePaid || !slices.Contains(rec.LatestInvoicePriceIDs, rec.PriceID) {
		s.Log.InfoContext(ctx, "stripe converge: price moved at Stripe without a paid invoice for it; keeping the paid tier", "stripe_price_id", rec.PriceID, "subscription_id", sub.ID, "invoice", rec.LatestInvoiceID)
		return nil, false, nil
	}
	return price, false, nil
}
