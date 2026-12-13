package nmi

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"database/sql"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/identity"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/pspimport"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// ConvergeSubscription implements rails.SubscriptionConverger for NMI.
func (r *Rail) ConvergeSubscription(ctx context.Context, rawEnv any, req rails.SubscriptionConvergeRequest) (uuid.UUID, error) {
	env, ok := rawEnv.(*webhooks.ConvergeEnv)
	if !ok || env == nil {
		return uuid.Nil, fmt.Errorf("nmi converge: environment is required")
	}
	client, found, err := r.armer().ResolveNMIClient(ctx, req.MerchantID, &req.PSPID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("converge: rail client not configured (nmi rail %q): %w", req.Rail, err)
	}
	if !found || client == nil {
		return uuid.Nil, fmt.Errorf("converge: rail client not configured (nmi rail %q)", req.Rail)
	}
	contacts := env.Contacts
	if contacts == nil {
		contacts = r.contacts()
	}
	svc := &NMIConvergeService{
		DB:                           env.DB,
		Clock:                        env.Clock,
		Rail:                         req.Rail,
		NMIClient:                    client,
		PriceService:                 env.PriceService,
		SubscriptionRepo:             env.SubscriptionRepo,
		SubscriptionLifecycleService: env.SubscriptionLifecycleService,
		PaymentService:               env.PaymentService,
		Contacts:                     contacts,
		Log:                          env.Log,
	}
	if adopter, ok := env.Adopter.(*pspimport.Importer); ok && adopter != nil {
		svc.Adopter = adopter
	}
	return svc.Converge(convergeContext(ctx, req.EventType), req.SubscriptionReference)
}

// convergeContext marks background converges (roster gaps, import handoffs,
// orphan replays with no webhook event type) as bulk so they share NMI's bulk
// pacer pool instead of preempting Phase 1/2a psp_reads and psp_history.
func convergeContext(ctx context.Context, eventType string) context.Context {
	if strings.TrimSpace(eventType) == "" {
		return nmiint.Bulk(ctx)
	}
	return ctx
}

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
	NMIClient                    *nmiint.NMIClient
	PriceService                 *catalog.PriceService
	SubscriptionRepo             *subscriptions.SubscriptionRepo
	SubscriptionLifecycleService *subscriptions.SubscriptionLifecycleService
	PaymentService               *payments.PaymentService
	// Adopter lands a live subscription OpenRails does not hold.
	Adopter *pspimport.Importer
	// Contacts resolves customer email attribution across the host's live
	// directory (e.g. AuthKit) and kept customer contacts.
	Contacts identity.Directory
	Log      *slog.Logger
}

func (s *NMIConvergeService) now() time.Time { return timeutil.FirstClock(s.Clock).Now() }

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
	now := s.now()

	sub, err := resolveNMISubscriptionByReference(ctx, rail, s.SubscriptionRepo, reference)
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
	prober := &SubscriptionProber{Client: s.NMIClient}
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
	if s.DB != nil && reconcile.IsMirrorableSubscription(sub) && sub.PspID != uuid.Nil {
		q := s.DB.Gen(ctx)
		switch {
		case len(snap.Subscriptions) > 0:
			for _, rs := range snap.Subscriptions {
				if mErr := reconcile.MirrorProviderSchedule(ctx, q, sub.MerchantID, sub.PspID, reconcile.ProviderNMI, rs, now, reconcile.ObservationSourceWebhook, nil); mErr != nil {
					s.Log.WarnContext(ctx, "nmi converge: mirroring provider schedule failed", "rail_subscription_id", sub.RailSubscriptionID, logx.Err(mErr))
				}
			}
		case snap.Coverage.SubscriptionsExhaustive:
			if mErr := reconcile.MarkProviderScheduleCanceled(ctx, q, sub.MerchantID, sub.PspID, models.RailNMI, sub.RailSubscriptionID, "deleted", nil, nil, now, reconcile.ObservationSourceWebhook); mErr != nil {
				s.Log.WarnContext(ctx, "nmi converge: mirroring deleted schedule failed", "rail_subscription_id", sub.RailSubscriptionID, logx.Err(mErr))
			}
		case !snap.Capabilities.Subscriptions:
			if mErr := reconcile.MarkProviderScheduleAbsent(ctx, q, sub.MerchantID, sub.PspID, models.RailNMI, sub.RailSubscriptionID, now, reconcile.ObservationSourceWebhook); mErr != nil {
				s.Log.WarnContext(ctx, "nmi converge: mirroring absent schedule failed", "rail_subscription_id", sub.RailSubscriptionID, logx.Err(mErr))
			}
		}
	}
	periodEnd, fetched := sub.CurrentPeriodEndsAt, len(snap.Transactions)
	res, err := reconcile.ConvergeSubscriptionFromSnapshot(ctx, s.Log, s.DB, s.SubscriptionLifecycleService, sub, snap, now, 0)
	if err != nil {
		return sub.CustomerID, fmt.Errorf("nmi converge: %w", err)
	}
	s.Log.InfoContext(ctx, "nmi converge: decided from fetched truth", "rail", rail, "rail_subscription_id", sub.RailSubscriptionID, "transition", res.Decision.Kind.String(), "reason", res.Decision.Reason, "applied", res.Applied, "backfilled", res.Backfilled, "period_end", periodEnd, "fetched_transactions", fetched)

	// Held now: an orphan record left from before it landed is done.
	return sub.CustomerID, webhooks.ForgetUnplacedSubscription(ctx, s.DB, rail, sub.RailSubscriptionID)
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
		if s.DB != nil && strings.TrimSpace(remote.ID) != "" {
			if pspID := db.PSPIDFromContext(ctx); pspID != uuid.Nil {
				if mid, ok := merchant.FromContext(ctx); ok {
					if mErr := reconcile.MirrorProviderSchedule(ctx, s.DB.Gen(ctx), mid.UUID(), pspID, reconcile.ProviderNMI, *nmiTerms(remote, false, now), now, reconcile.ObservationSourceWebhook, nil); mErr != nil {
						s.Log.WarnContext(ctx, "nmi converge: mirroring unheld deleted schedule failed", "rail_subscription_id", remote.ID, logx.Err(mErr))
					}
				}
			}
		}
		// One-time sale, order id, or a subscription NMI deleted: the purchase
		// path and the import own those.
		s.Log.InfoContext(ctx, "nmi converge: reference resolves to no local or live provider subscription; nothing to converge", "rail", rail, "subscription_reference", reference)
		return uuid.Nil, webhooks.ForgetUnplacedSubscription(ctx, s.DB, rail, reference)
	}
	if s.DB != nil {
		if pspID := db.PSPIDFromContext(ctx); pspID != uuid.Nil {
			if mid, ok := merchant.FromContext(ctx); ok {
				if rs, rErr := RemoteSubscription(remote, now); rErr == nil {
					if mErr := reconcile.MirrorProviderSchedule(ctx, s.DB.Gen(ctx), mid.UUID(), pspID, reconcile.ProviderNMI, rs, now, reconcile.ObservationSourceWebhook, nil); mErr != nil {
						s.Log.WarnContext(ctx, "nmi converge: mirroring unheld live schedule failed", "rail_subscription_id", rs.RailSubscriptionID, logx.Err(mErr))
					}
				}
			}
		}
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
	vault := strings.TrimSpace(remote.CustomerVaultID)
	u := webhooks.UnplacedSubscription{PSP: pspID, Rail: rail, Ref: reference, Customer: vault, Unheld: true,
		Facts: map[string]any{"amount": remote.Amount, "next_billing_date": remote.NextBillingDate}}
	// The schedule's copy of its plan states the plan's terms: its record
	// keeps them, and no plan is read.
	if remote.Plan != nil {
		if terms := NMIPlan(*remote.Plan); terms.Ref != "" {
			u.Price, u.Facts["terms"] = terms.Ref, terms
		}
	}
	plan := u.Price
	if plan == "" {
		return uuid.Nil, u.Unattributed(ctx, s.DB, "plan_missing")
	}
	price, err := s.PriceService.GetByNMIPlan(ctx, rail, plan)
	if db.IsNotFound(err) {
		return uuid.Nil, u.Keep(ctx, s.DB, blocks.PriceUnmapped(pspID, plan))
	} else if err != nil {
		return uuid.Nil, fmt.Errorf("nmi converge: plan %s lookup: %w", plan, err)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	var owner uuid.UUID
	q := s.DB.Gen(ctx)
	if vault != "" {
		vaultOwners, err := q.ListVaultOwners(ctx, gen.ListVaultOwnersParams{MerchantID: mid.UUID(), PspID: pspID, Vault: vault})
		if err != nil {
			return uuid.Nil, err
		}
		switch len(vaultOwners) {
		case 1:
			owner = vaultOwners[0]
		case 0:
			// Vault is unlinked in OpenRails: fall through to NMI's recurring
			// report email attribution before parking in customer.unlinked.
		default:
			u.Facts["vault_owners"] = len(vaultOwners)
			return uuid.Nil, u.Keep(ctx, s.DB, blocks.CustomerUnlinked(pspID, vault))
		}
	}
	if owner == uuid.Nil {
		// NMI v5 subscriptions frequently omit customer_vault_id, or carry a
		// vault not yet linked to a local customer; fall back to the Query API
		// recurring report (report_type=recurring) for email attribution
		// without storing raw PII in orphan facts.
		records, err := s.NMIClient.ReadSchedules(ctx, []string{reference})
		if err != nil {
			return uuid.Nil, fmt.Errorf("nmi converge: read recurring schedule %s for owner lookup: %w", reference, err)
		}
		rec := records[reference]
		if rec.OrderID != "" {
			u.Facts["order_id"] = rec.OrderID
		}
		email := strings.TrimSpace(rec.Email)
		var owners []uuid.UUID
		if email != "" {
			owners, err = resolveCustomerByEmail(ctx, q, s.Contacts, mid, email)
			if err != nil {
				return uuid.Nil, err
			}
		}
		if len(owners) == 1 {
			owner = owners[0]
		} else {
			if email != "" {
				u.Facts["email_present"] = true
				u.Facts["email_matches"] = len(owners)
			}
			if vault != "" {
				u.Facts["vault_owners"] = 0
				return uuid.Nil, u.Keep(ctx, s.DB, blocks.CustomerUnlinked(pspID, vault))
			}
			reason := "customer_missing"
			switch {
			case email != "" && len(owners) == 0:
				reason = "awaiting_host_customer"
				u.Facts["detail"] = "Waiting for the host application to create a customer record for this email; OpenRails will link it automatically on the next roster sync."
			case email != "" && len(owners) > 1:
				reason = "ambiguous_email"
				u.Facts["detail"] = "Multiple customers match this subscription's email, so OpenRails cannot link it automatically."
			}
			return uuid.Nil, u.Unattributed(ctx, s.DB, reason)
		}
	}
	if held, err := webhooks.HeldByImport(ctx, s.DB, pspID, rail, reference); err != nil {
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
	if err := s.Adopter.AdoptNMISubscription(ctx, pspID, remote, owner, price); err != nil {
		return uuid.Nil, fmt.Errorf("nmi converge: adopt %s: %w", reference, err)
	}
	s.Log.InfoContext(ctx, "nmi converge: adopted a live subscription; converging it as held", "rail", rail, "subscription_reference", reference, "customer_id", owner)
	sub, err := resolveNMISubscriptionByReference(ctx, rail, s.SubscriptionRepo, reference)
	if err != nil {
		return uuid.Nil, fmt.Errorf("nmi converge: load adopted %s: %w", reference, err)
	}
	return s.convergeHeld(ctx, rail, sub, now)
}

// resolveCustomerByEmail matches an NMI schedule email (exact
// case-insensitive) across kept billing.customer_contacts and the wired
// identity.Directory (e.g. AuthKit), returning deduplicated customer UUIDs.
// Callers adopt only when len == 1; 0 or >1 never guesses.
func resolveCustomerByEmail(ctx context.Context, q *gen.Queries, dir identity.Directory, mid billing.MerchantID, email string) ([]uuid.UUID, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil, nil
	}
	seen := map[uuid.UUID]struct{}{}
	var owners []uuid.UUID
	add := func(id uuid.UUID) {
		if id == uuid.Nil {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		owners = append(owners, id)
	}
	if q != nil {
		kept, err := q.ListCustomersByEmail(ctx, gen.ListCustomersByEmailParams{
			MerchantID: mid.UUID(),
			Email:      email,
		})
		if err != nil {
			return nil, err
		}
		for _, id := range kept {
			add(id)
		}
	}
	if dir != nil {
		contacts, err := dir.Search(ctx, mid, email, 10)
		if err != nil {
			return nil, err
		}
		for _, c := range contacts {
			if strings.EqualFold(strings.TrimSpace(c.Email), email) {
				add(c.CustomerID)
			}
		}
	}
	return owners, nil
}

// resolveNMISubscriptionByReference resolves an NMI event reference to the
// local subscription by rail subscription id. Unresolved is a db.IsNotFound error.
func resolveNMISubscriptionByReference(ctx context.Context, rail string, subRepo *subscriptions.SubscriptionRepo, reference string) (*models.Subscription, error) {
	if subRepo == nil {
		return nil, fmt.Errorf("subscription service is required")
	}
	ref := strings.TrimSpace(reference)
	if ref == "" {
		return nil, sql.ErrNoRows
	}

	subscription, err := subRepo.GetByPSPSubscriptionID(ctx, rail, ref)
	if err != nil && !db.IsNotFound(err) {
		return nil, fmt.Errorf("load subscription by rail subscription ID: %w", err)
	}
	return subscription, err
}
