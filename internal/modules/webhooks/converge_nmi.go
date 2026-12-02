package webhooks

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"database/sql"

	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/catalog/providerobjects"
	"github.com/open-rails/openrails/internal/modules/money"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/pspimport"
	"github.com/open-rails/openrails/internal/reconcile"
)

// NMIConvergeService fetch-and-converges one NMI subscription: it probes
// provider truth (query.php sale actions by order reference + the v5 recurring
// GET), then
//  1. activation leg: a pending row (signup awaiting settlement) activates
//     only off a fetched settled charge; a fetched decline fails it. The
//     decider does not own pending.
//  2. decider convergence: reconcile.Decide/ApplyDecision over the probe
//     snapshot for active/past_due/unknown rows. NMI's E_NOT_FOUND or a
//     tombstone is provider-confirmed gone; any other refusal retries.
type NMIConvergeService struct {
	DB                           *db.DB
	Clock                        clockwork.Clock
	Rail                         string
	NMIClient                    *nmi.NMIClient
	PriceService                 *catalog.PriceService
	SubscriptionService          *subscriptions.SubscriptionService
	SubscriptionLifecycleService *subscriptions.SubscriptionLifecycleService
	PaymentService               *payments.PaymentService
	MoneyService                 *money.MoneyService
	// Objects records the plans the subscriptions converge reads name.
	Objects *providerobjects.Observer
	// Adopter lands a live subscription OpenRails does not hold.
	Adopter *pspimport.Importer
	Log     *slog.Logger
}

func (s *NMIConvergeService) now() time.Time {
	if s.Clock != nil {
		return s.Clock.Now()
	}
	return time.Now()
}

// Converge resolves the reference to a local subscription and converges it to
// fetched provider truth. Returns the affected customer id (uuid.Nil when
// nothing local was touched) so the caller can run the inline convergence pass.
func (s *NMIConvergeService) Converge(ctx context.Context, reference string) (uuid.UUID, error) {
	reference = strings.TrimSpace(reference)
	if reference == "" {
		return uuid.Nil, fmt.Errorf("nmi converge: subscription reference is required")
	}
	if s.NMIClient == nil {
		return uuid.Nil, fmt.Errorf("nmi converge: nmi client not configured")
	}
	rail := strings.TrimSpace(strings.ToLower(s.Rail))
	if rail == "" {
		return uuid.Nil, fmt.Errorf("nmi converge: rail is required")
	}
	now := s.now().UTC()

	sub, err := resolveNMISubscriptionByReference(ctx, rail, s.SubscriptionService, reference)
	if err != nil {
		if db.IsNotFound(err) {
			return s.convergeUnheld(ctx, rail, reference, now)
		}
		return uuid.Nil, fmt.Errorf("nmi converge: resolve %q: %w", reference, err)
	}
	return s.convergeHeld(ctx, rail, sub, now)
}

// convergeHeld converges a subscription OpenRails holds to fetched truth.
func (s *NMIConvergeService) convergeHeld(ctx context.Context, rail string, sub *models.Subscription, now time.Time) (uuid.UUID, error) {
	prober := &reconcile.NMISubscriptionProber{Client: s.NMIClient}
	snap, err := prober.ProbeSubscription(ctx, reconcile.ProbeSubject{
		LocalID:            sub.ID,
		RailSubscriptionID: sub.RailSubscriptionID,
		PeriodStart:        sub.CurrentPeriodStartsAt,
		PeriodEnd:          sub.CurrentPeriodEndsAt,
		ObservedAt:         now,
	})
	if err != nil {
		// Provider API down: the queued job IS the dirty mark — retry later.
		return sub.CustomerID, fmt.Errorf("nmi converge: probe %s: %w", sub.RailSubscriptionID, err)
	}
	for _, remote := range snap.Subscriptions {
		if err := observePrice(ctx, s.Objects, remote.PlanID, nil); err != nil {
			s.Log.WarnContext(ctx, "nmi converge: recording an unseen plan failed; the next read records it", logx.Err(err), "plan", remote.PlanID)
		}
	}

	periodEnd, fetched := sub.CurrentPeriodEndsAt, len(snap.Transactions)
	res, err := reconcile.ConvergeSubscriptionFromSnapshot(ctx, s.Log, s.DB, s.SubscriptionLifecycleService, sub, snap, now, 0)
	if err != nil {
		return sub.CustomerID, fmt.Errorf("nmi converge: %w", err)
	}
	s.Log.InfoContext(ctx, "nmi converge: decided from fetched truth", "rail", rail, "rail_subscription_id", sub.RailSubscriptionID, "transition", res.Decision.Kind.String(), "reason", res.Decision.Reason, "applied", res.Applied, "backfilled", res.Backfilled, "period_end", periodEnd, "fetched_transactions", fetched)

	// Held now: an orphan record left from before it landed is done.
	return sub.CustomerID, forget(ctx, s.DB, rail, sub.RailSubscriptionID)
}

// convergeUnheld converges a reference that resolves to nothing local: a
// one-time sale or order id (the v5 GET answers E_NOT_FOUND or a tombstone)
// is dropped; a live subscription OpenRails does not hold is adopted when its
// plan is mapped and its vault has exactly one owner, beside any subscription
// of its product the owner holds, and kept as an orphan of its plan or vault
// otherwise. One naming no plan or no vault raises a finding instead. Price
// is checked before customer, and nothing is guessed.
func (s *NMIConvergeService) convergeUnheld(ctx context.Context, rail, reference string, now time.Time) (uuid.UUID, error) {
	remote, found, err := s.NMIClient.GetSubscription(ctx, reference)
	if err != nil {
		return uuid.Nil, fmt.Errorf("nmi converge: read unheld %s: %w", reference, err)
	}
	if !found {
		// One-time sale, order id, or a subscription NMI deleted: the purchase
		// path and the import own those.
		s.Log.InfoContext(ctx, "nmi converge: reference resolves to no local or live provider subscription; nothing to converge", "rail", rail, "subscription_reference", reference)
		return uuid.Nil, forget(ctx, s.DB, rail, reference)
	}
	if book := remote.BookID(); book != "" {
		// An OpenRails book made it: this one (its purchase stamps it) or
		// another sharing the gateway. Neither is adopted.
		s.Log.InfoContext(ctx, "nmi converge: unheld subscription carries a book id; an OpenRails purchase made it, nothing to adopt", "rail", rail, "subscription_reference", reference, "book", book)
		return uuid.Nil, nil
	}
	pspID, err := db.RequirePSPID(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	var plan string
	var stated *providerobjects.Object
	if remote.Plan != nil {
		if obj := providerobjects.NMIPlan(*remote.Plan); obj.Ref != "" {
			plan, stated = obj.Ref, &obj
		}
	}
	vault := strings.TrimSpace(remote.CustomerVaultID)
	u := unplaced{psp: pspID, rail: rail, ref: reference, price: plan, customer: vault, unheld: true,
		facts: map[string]any{"amount": remote.Amount, "next_billing_date": remote.NextBillingDate}}
	if plan == "" {
		return uuid.Nil, u.unattributed(ctx, s.DB, "plan_missing")
	}
	if err := observePrice(ctx, s.Objects, plan, stated); err != nil {
		return uuid.Nil, fmt.Errorf("nmi converge: observe plan %s: %w", plan, err)
	}
	price, err := s.PriceService.GetByNMIPlan(ctx, rail, plan)
	if db.IsNotFound(err) {
		return uuid.Nil, u.keep(ctx, s.DB, blocks.PriceUnmapped(pspID, plan))
	} else if err != nil {
		return uuid.Nil, fmt.Errorf("nmi converge: plan %s lookup: %w", plan, err)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	if vault == "" {
		return uuid.Nil, u.unattributed(ctx, s.DB, "customer_missing")
	}
	owners, err := s.DB.Gen(ctx).ListVaultOwners(ctx, gen.ListVaultOwnersParams{MerchantID: mid.UUID(), PspID: pspID, Vault: vault})
	if err != nil {
		return uuid.Nil, err
	}
	if len(owners) != 1 {
		u.facts["vault_owners"] = len(owners)
		return uuid.Nil, u.keep(ctx, s.DB, blocks.CustomerUnlinked(pspID, vault))
	}
	if held, err := heldByImport(ctx, s.DB, pspID, rail, reference); err != nil {
		return uuid.Nil, err
	} else if held {
		s.Log.InfoContext(ctx, "nmi converge: unheld subscription is its PSP import's while its review holds it", "rail", rail, "subscription_reference", reference)
		return uuid.Nil, nil
	}
	if s.Adopter == nil {
		return uuid.Nil, fmt.Errorf("nmi converge: adoption is not wired")
	}
	// It lands on the price converge resolved its plan to: one meaning of
	// mapped for orphans and adoption. It lands beside any subscription of the
	// product the customer holds: NMI bills it either way.
	if err := s.Adopter.AdoptNMISubscription(ctx, pspID, remote, owners[0], price); err != nil {
		return uuid.Nil, fmt.Errorf("nmi converge: adopt %s: %w", reference, err)
	}
	s.Log.InfoContext(ctx, "nmi converge: adopted a live subscription; converging it as held", "rail", rail, "subscription_reference", reference, "customer_id", owners[0])
	sub, err := resolveNMISubscriptionByReference(ctx, rail, s.SubscriptionService, reference)
	if err != nil {
		return uuid.Nil, fmt.Errorf("nmi converge: load adopted %s: %w", reference, err)
	}
	return s.convergeHeld(ctx, rail, sub, now)
}

// resolveNMISubscriptionByReference resolves an NMI event reference to the
// local subscription: rail subscription id first, then the order-id metadata
// stamped at signup. Unresolved is a db.IsNotFound error.
func resolveNMISubscriptionByReference(ctx context.Context, rail string, subSvc *subscriptions.SubscriptionService, reference string) (*models.Subscription, error) {
	if subSvc == nil {
		return nil, fmt.Errorf("subscription service is required")
	}
	ref := strings.TrimSpace(reference)
	if ref == "" {
		return nil, sql.ErrNoRows
	}

	subscription, err := subSvc.GetByPSPSubscriptionID(ctx, rail, ref)
	if err == nil {
		return subscription, nil
	} else if !db.IsNotFound(err) {
		return nil, fmt.Errorf("load subscription by rail subscription ID: %w", err)
	}

	subscription, err = subSvc.GetByGatewayOrder(ctx, rail, ref)
	if err != nil && !db.IsNotFound(err) {
		return nil, fmt.Errorf("load subscription by NMI order metadata: %w", err)
	}
	return subscription, err
}
