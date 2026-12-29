package entitlements

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/servicelog"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// ErrProductNotFound: a grant names no product of the merchant.
var ErrProductNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "product not found")

// ErrIdempotencyKeyReused: the key was first sent with other grants.
var ErrIdempotencyKeyReused = apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused, "the Idempotency-Key was first sent with other grants")

// ErrGrantedWindowRemoved: the key's granted window was removed.
var ErrGrantedWindowRemoved = apperr.New(http.StatusConflict, billing.CodeResourceConflict, "the window granted by this Idempotency-Key was removed; a new grant needs a new key")

// SetDestructiveAdmissions wires the shared staff-command admission boundary.
func (s *EntitlementService) SetDestructiveAdmissions(a *destructive.Admissions) {
	s.destructiveAdmissions = a
}

// SetOnAccessEnded wires the notification hook invoked when revoking a window
// closes a customer's last live window of a product.
func (s *EntitlementService) SetOnAccessEnded(fn AccessEndedFunc) {
	s.onAccessEnded = fn
}

// Grant is one free product grant. Exactly one of EndsAt and Hours, or
// neither for an indefinite grant. Hours extends after the customer's latest
// live window of the product.
type Grant struct {
	CustomerID     uuid.UUID
	ProductID      uuid.UUID
	StartsAt       *time.Time
	EndsAt         *time.Time
	Hours          *int
	Reason         models.GrantReason
	Note           *string
	IdempotencyKey string
	Actor          string
}

// GrantProduct records one free grant once per idempotency key, with its
// customer's convergence. A replay with the same terms returns the recorded
// window and created=false; a removed window is a conflict.
func (s *EntitlementService) GrantProduct(ctx context.Context, g Grant) (*gen.BillingProductAccess, bool, error) {
	if s == nil || s.db == nil {
		return nil, false, fmt.Errorf("entitlement service not initialized")
	}
	if s.db.Tx() == nil {
		var window *gen.BillingProductAccess
		var created bool
		err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			window, created, err = NewEntitlementService(s.db.NewWithPgxTx(tx), s.clock).GrantProduct(ctx, g)
			return err
		})
		if err != nil {
			return nil, false, err
		}
		if created {
			if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.Committed, Kind: "grant_access", Operation: window.ID}); err != nil {
				return nil, false, err
			}
		}
		return window, created, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	recorded, err := s.db.Gen(ctx).GetProductAccessByIdempotencyKey(ctx, gen.GetProductAccessByIdempotencyKeyParams{MerchantID: mid.UUID(), IdempotencyKey: g.IdempotencyKey})
	if err == nil {
		if recorded.CustomerID != g.CustomerID || recorded.ProductID != g.ProductID || !sameGrantTerms(recorded, g) {
			return nil, false, ErrIdempotencyKeyReused
		}
		if recorded.DeletedAt != nil {
			return nil, false, ErrGrantedWindowRemoved
		}
		return &recorded, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, err
	}
	if _, err := s.db.Gen(ctx).GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: mid.UUID(), ID: g.ProductID}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, ErrProductNotFound
		}
		return nil, false, err
	}
	if err := db.EnsureCustomerRowQ(ctx, s.db.Gen(ctx), mid.UUID(), g.CustomerID); err != nil {
		return nil, false, err
	}
	p := PushAccessParams{
		UserID: g.CustomerID.String(), CustomerID: g.CustomerID, ProductID: g.ProductID, NotBefore: g.StartsAt,
		SourceType: models.AccessSourceGrant, SourceID: g.IdempotencyKey,
		Actor: g.Actor, GrantReason: g.Reason, Note: g.Note,
	}
	switch {
	case g.Hours != nil:
		d := time.Duration(*g.Hours) * time.Hour
		p.Duration = &d
	case g.EndsAt != nil:
		p.EndsAt = g.EndsAt
	default:
		p.Indefinite = true
	}
	window, err := s.PushAccess(ctx, p)
	if err != nil {
		return nil, false, err
	}
	if window == nil || window.SourceID != g.IdempotencyKey || window.CustomerID != g.CustomerID || window.ProductID != g.ProductID {
		return nil, false, ErrIdempotencyKeyReused
	}
	if err := ResolveOutlastedRenewals(ctx, s.db.Gen(ctx), mid.UUID(), []uuid.UUID{g.CustomerID}, s.now()); err != nil {
		return nil, false, err
	}
	if err := incidents.Applied(ctx, s.db.Gen(ctx), mid.UUID()); err != nil {
		return nil, false, fmt.Errorf("record grant approval: %w", err)
	}
	return window, true, jobargs.QueueCustomerConverge(ctx, s.db, mid, g.CustomerID)
}

// sameGrantTerms reports whether g asks for the grant recorded under its key,
// as that request was first made: a paid pass may since have moved its window.
func sameGrantTerms(recorded gen.BillingProductAccess, g Grant) bool {
	if models.DerefStr(recorded.GrantReason) != string(g.Reason) || (recorded.Note == nil) != (g.Note == nil) {
		return false
	}
	if recorded.Note != nil && *recorded.Note != *g.Note {
		return false
	}
	requested, granted := recorded.RequestedEndsAt, recorded.GrantedEndsAt
	switch {
	case g.EndsAt != nil:
		return requested != nil && requested.Equal(g.EndsAt.Truncate(time.Microsecond))
	case requested != nil:
		return false
	case g.Hours != nil:
		// A move keeps the window's length.
		return granted != nil && granted.Sub(recorded.StartsAt) == time.Duration(*g.Hours)*time.Hour
	default:
		return granted == nil
	}
}

// RevokeProductAccess revokes a window as a destructive command, which
// records who revoked it; a revoked window stays as it is. Not found reports
// found=false.
func (s *EntitlementService) RevokeProductAccess(ctx context.Context, accessID uuid.UUID, reason models.AccessRevokeReason) (bool, error) {
	return s.RevokeProductAccessAsOf(ctx, accessID, reason, nil)
}

// RevokeProductAccessAsOf is the operator finding's explicit effective-time
// revocation. Its admission time always comes from the command clock.
func (s *EntitlementService) RevokeProductAccessAsOf(ctx context.Context, accessID uuid.UUID, reason models.AccessRevokeReason, asOf *time.Time) (bool, error) {
	window, err := s.GetAccessByID(ctx, accessID)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.revokeDerivedAccessByID(ctx, accessID, reason, asOf)
	}
	if err != nil {
		return false, err
	}
	if window.RevokedAt != nil || window.DeletedAt != nil {
		return true, nil
	}
	at := s.now()
	if asOf != nil {
		at = *asOf
	}
	if window.EndsAt != nil && !window.EndsAt.After(at) {
		return true, nil
	}
	if err := s.refuseLiveSubscriptionWindow(ctx, window); err != nil {
		return true, err
	}
	command, err := destructive.CommandFromContext(ctx, destructive.RevokeAccess, accessID.String(), "access-revoke:"+accessID.String(), struct {
		Reason models.AccessRevokeReason
		AsOf   *time.Time
	}{reason, asOf})
	if err != nil {
		return true, err
	}
	err = destructive.RunLocal(ctx, s.db, s.destructiveAdmissions, command, func(ctx context.Context, _ pgx.Tx, txDB *db.DB) (bool, error) {
		if _, err := txDB.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: command.MerchantID, ID: window.CustomerID}); err != nil {
			return false, err
		}
		local := NewEntitlementService(txDB, s.clock)
		local.onAccessEnded = s.onAccessEnded
		current, err := local.GetAccessByID(ctx, accessID)
		if err != nil {
			return false, err
		}
		if current.RevokedAt != nil || current.DeletedAt != nil || current.EndsAt != nil && !current.EndsAt.After(at) {
			return false, nil
		}
		if err := local.RevokeAccess(ctx, RevokeAccessParams{AccessID: &current.ID, Reason: reason, AsOf: asOf}); err != nil {
			return true, err
		}
		if err := local.tellAccessEnded(ctx, txDB, command.MerchantID, accessID, s.now()); err != nil {
			return true, err
		}
		if err := incidents.Applied(ctx, txDB.Gen(ctx), command.MerchantID); err != nil {
			return true, fmt.Errorf("record revoke approval: %w", err)
		}
		return true, jobargs.QueueCustomerConverge(ctx, txDB, billing.MerchantID(command.MerchantID), window.CustomerID)
	})
	if err != nil {
		return true, err
	}
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.Committed, Kind: string(destructive.RevokeAccess), Operation: accessID}); err != nil {
		return true, err
	}
	return true, nil
}

// subscriptionAccessRefusal refuses to revoke a window of a subscription that
// still bills: its next renewal would grant the access again while the
// customer kept paying. Canceling the subscription with its access revoked
// ends both at once, at the provider too.
func subscriptionAccessRefusal(sub billing.SubscriptionID) error {
	return apperr.New(http.StatusConflict, billing.CodeResourceConflict, fmt.Sprintf(
		"This access belongs to subscription %s, which still bills; cancel it with its access revoked instead (a provider-billed one needs destructive provider actions armed).", sub))
}

// refuseLiveSubscriptionWindow refuses a subscription period's or its renewal
// grace's window while the subscription is live and not canceled.
func (s *EntitlementService) refuseLiveSubscriptionWindow(ctx context.Context, window *gen.BillingProductAccess) error {
	if window.SourceType != string(models.AccessSourceSubscription) && window.SourceType != string(models.AccessSourceGrace) {
		return nil
	}
	id, err := uuid.Parse(window.SourceID)
	if err != nil {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	sub, err := s.db.Gen(ctx).GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if sub.CanceledAt == nil && models.SubscriptionStatus(sub.Status).Live() {
		return subscriptionAccessRefusal(billing.SubscriptionID(sub.ID))
	}
	return nil
}

// revokeDerivedAccessByID handles RevokeProductAccessAsOf for a derived
// subscription or grace window: refuses if the subscription still bills
// (409 resource_conflict naming the subscription ID), and otherwise revokes
// the canceled subscription's remaining access at `at`.
func (s *EntitlementService) revokeDerivedAccessByID(ctx context.Context, accessID uuid.UUID, reason models.AccessRevokeReason, asOf *time.Time) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	now := s.now().UTC()
	at := now
	if asOf != nil {
		at = asOf.UTC()
	}
	paidLimit := int32(5000)
	derived, err := s.listDerivedAccessRows(ctx, mid.UUID(), nil, nil, nil, at, false, &paidLimit)
	if err != nil {
		return false, err
	}
	for _, row := range derived {
		if row.ID != accessID {
			continue
		}
		if row.RevokedAt != nil || (row.EndsAt != nil && !row.EndsAt.After(at)) {
			return true, nil
		}
		subID, err := uuid.Parse(row.SourceID)
		if err != nil {
			return true, nil
		}
		sub, err := s.db.Gen(ctx).GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subID})
		if errors.Is(err, pgx.ErrNoRows) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if sub.CanceledAt == nil && models.SubscriptionStatus(sub.Status).Live() {
			return true, subscriptionAccessRefusal(billing.SubscriptionID(sub.ID))
		}
		command, err := destructive.CommandFromContext(ctx, destructive.RevokeAccess, accessID.String(), "access-revoke:"+accessID.String(), struct {
			Reason models.AccessRevokeReason
			AsOf   *time.Time
		}{reason, asOf})
		if err != nil {
			return true, err
		}
		err = destructive.RunLocal(ctx, s.db, s.destructiveAdmissions, command, func(ctx context.Context, _ pgx.Tx, txDB *db.DB) (bool, error) {
			q := txDB.Gen(ctx)
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: command.MerchantID, ID: row.CustomerID}); err != nil {
				return false, err
			}
			if err := servicelog.EndSubscriptionProductLines(ctx, q, command.MerchantID, subID, row.ProductID, at); err != nil {
				return true, err
			}
			lockedSub, err := q.GetSubscriptionByIDForUpdate(ctx, gen.GetSubscriptionByIDForUpdateParams{
				MerchantID: command.MerchantID,
				ID:         subID,
			})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return true, err
			}
			if err == nil && (lockedSub.CanceledAt != nil || lockedSub.Status == string(models.StatusEnded)) {
				er := string(models.EndReasonMerchant)
				if reason == models.AccessRevokeChargeback {
					er = string(models.EndReasonChargeback)
				} else if lockedSub.EndReason != nil && *lockedSub.EndReason != "" {
					er = *lockedSub.EndReason
				}
				imm := true
				by := subscriptionlog.By(ctx, "revoke_access")
				if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
					MerchantID:     command.MerchantID,
					SubscriptionID: subID,
					FactType:       subscriptionlog.FactCancelRequested,
					EffectiveAt:    at.UTC(),
					ObservedAt:     now.UTC(),
					DedupeKey:      "revoke_access:" + accessID.String() + ":" + at.UTC().Format(time.RFC3339Nano),
					Source:         subscriptionlog.NormalizeFactSource(by.Origin, "staff"),
					Actor:          by.Actor,
					Executor:       by.Executor,
					OperationID:    by.OperationID,
					EndReason:      &er,
					Immediate:      &imm,
					Reason:         string(reason),
					Payload: map[string]any{
						"reason":    er,
						"immediate": true,
						"ended_at":  at.UTC(),
					},
				}); err != nil {
					return true, err
				}
				reprojectAt := now
				if at.After(reprojectAt) {
					reprojectAt = at
				}
				if _, err := subscriptionlog.ReprojectInTx(ctx, txDB, command.MerchantID, []uuid.UUID{subID}, reprojectAt, subscriptionlog.WithSkipActions(), subscriptionlog.WithAttribution(by)); err != nil {
					return true, err
				}
			}
			if s.onAccessEnded != nil && !at.After(now) {
				policy, perr := LoadDunningAccessPolicy(ctx, txDB)
				if perr != nil {
					return true, perr
				}
				live, lerr := q.HasLiveProductAccess(ctx, gen.HasLiveProductAccessParams{
					MerchantID:           command.MerchantID,
					CustomerID:           row.CustomerID,
					ProductID:            row.ProductID,
					AtTime:               now,
					SuspendDuringDunning: policy.SuspendDuringDunning,
					SuspendWhenHeld:      policy.SuspendWhenHeld,
				})
				if lerr != nil {
					return true, lerr
				}
				if !live {
					if err := s.onAccessEnded(ctx, txDB, row.CustomerID, billing.ProductID(row.ProductID), billing.SubscriptionID(subID), at, now, reason); err != nil {
						return true, err
					}
				}
			}
			if err := incidents.Applied(ctx, q, command.MerchantID); err != nil {
				return true, fmt.Errorf("record revoke approval: %w", err)
			}
			return true, jobargs.QueueCustomerConverge(ctx, txDB, billing.MerchantID(command.MerchantID), row.CustomerID)
		})
		if err != nil {
			return true, err
		}
		if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.Committed, Kind: string(destructive.RevokeAccess), Operation: accessID}); err != nil {
			return true, err
		}
		return true, nil
	}
	return false, nil
}

// tellAccessEnded records subscription_ended in the revoke's transaction when the
// revoked window was the customer's last live window of its product. A window
// removed before it started never granted access and tells nothing.
func (s *EntitlementService) tellAccessEnded(ctx context.Context, txDB *db.DB, merchantID, accessID uuid.UUID, now time.Time) error {
	if s.onAccessEnded == nil {
		return nil
	}
	window, err := s.GetAccessByID(ctx, accessID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// The window was live when revoked, so it closed at revoked_at.
	if window.RevokedAt == nil || window.RevokedAt.After(now) {
		return nil
	}
	policy, err := LoadDunningAccessPolicy(ctx, s.db)
	if err != nil {
		return err
	}
	live, err := txDB.Gen(ctx).HasLiveProductAccess(ctx, gen.HasLiveProductAccessParams{
		MerchantID:           merchantID,
		CustomerID:           window.CustomerID,
		ProductID:            window.ProductID,
		AtTime:               now,
		SuspendDuringDunning: policy.SuspendDuringDunning,
		SuspendWhenHeld:      policy.SuspendWhenHeld,
	})
	if err != nil || live {
		return err
	}
	var subscriptionID billing.SubscriptionID
	var revokeReason models.AccessRevokeReason
	if window.RevokeReason != nil {
		revokeReason = models.AccessRevokeReason(*window.RevokeReason)
	}
	return s.onAccessEnded(ctx, txDB, window.CustomerID, billing.ProductID(window.ProductID), subscriptionID, window.RevokedAt.UTC(), now, revokeReason)
}

// HasPermanentAccess reports whether the customer holds the product
// indefinitely now.
func (s *EntitlementService) HasPermanentAccess(ctx context.Context, customer, product uuid.UUID) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	return s.db.Gen(ctx).HasPermanentProductAccess(ctx, gen.HasPermanentProductAccessParams{MerchantID: mid.UUID(), CustomerID: customer, ProductID: product, AtTime: s.now()})
}

// ProductAccessFilter selects windows: of these customers and products (nil:
// any), live now when LiveOnly.
type ProductAccessFilter struct {
	Customers []uuid.UUID
	Products  []uuid.UUID
	LiveOnly  bool
}

// ProductAccessPosition is the last window's ordering key at the walk's read time.
type ProductAccessPosition struct {
	At   time.Time `json:"at"`
	Rank int32     `json:"rank"`
	ID   uuid.UUID `json:"id"`
}

func (p ProductAccessPosition) After(row gen.ListProductAccessPageRow) ProductAccessPosition {
	return ProductAccessPosition{At: p.At, Rank: accessWindowRank(row, p.At), ID: row.ID}
}

// ListProductAccessPage returns one page of windows (persisted independent
// grants/purchases/book_history merged with derived subscription and grace
// windows), active first, then scheduled, then expired or revoked (newest first
// within each group): those live now when f.LiveOnly, else every window that
// was not removed. more: another page follows.
func (s *EntitlementService) ListProductAccessPage(ctx context.Context, f ProductAccessFilter, after *ProductAccessPosition, limit int) ([]gen.ListProductAccessPageRow, bool, error) {
	if limit < 1 || limit > 500 {
		return nil, false, errors.New("limit must be between 1 and 500")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	at := s.now().UTC().Truncate(time.Microsecond)
	args := gen.ListProductAccessPageParams{
		MerchantID: mid.UUID(), CustomerIds: f.Customers, ProductIds: f.Products,
		LiveOnly: f.LiveOnly, AtTime: at, FetchLimit: int32(limit + 1), // #nosec G115 -- bounded
	}
	if after != nil {
		at = after.At
		args.AtTime = at
		if after.ID != uuid.Nil {
			args.AfterID, args.AfterRank = &after.ID, after.Rank
		}
	}
	persisted, err := s.db.ReadGen(ctx).ListProductAccessPage(ctx, args)
	if err != nil {
		return nil, false, err
	}
	// Paid and projected windows must be deduplicated before applying the
	// cursor. Their source queries do not return windows in page order.
	derived, err := s.listDerivedAccessRows(ctx, mid.UUID(), f.Customers, f.Products, nil, at, f.LiveOnly, nil)
	if err != nil {
		return nil, false, err
	}
	if args.AfterID != nil {
		derived = slices.DeleteFunc(derived, func(row gen.ListProductAccessPageRow) bool {
			return compareAccessKeys(accessWindowRank(row, at), row.ID, after.Rank, after.ID) <= 0
		})
	}
	combined := append(derived, persisted...)
	sortProductAccessPageRows(combined, at)
	if len(combined) > limit {
		return combined[:limit], true, nil
	}
	return combined, false, nil
}

// ListProductAccessByIDs reads named windows, newest first.
func (s *EntitlementService) ListProductAccessByIDs(ctx context.Context, ids []uuid.UUID) ([]gen.ListProductAccessPageRow, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.ReadGen(ctx).ListProductAccessViews(ctx, gen.ListProductAccessViewsParams{MerchantID: mid.UUID(), Ids: ids})
	if err != nil {
		return nil, err
	}
	out := make([]gen.ListProductAccessPageRow, len(rows))
	for i, row := range rows {
		out[i] = gen.ListProductAccessPageRow(row)
	}
	slices.SortFunc(out, func(a, b gen.ListProductAccessPageRow) int { return bytes.Compare(b.ID[:], a.ID[:]) })
	return out, nil
}

// GrantProducts records free grants all or none under key, in one transaction
// that holds the key's lock, and returns each window with its product and grant
// attribution, in order. A replay needs the same item count and terms.
func (s *EntitlementService) GrantProducts(ctx context.Context, key string, batch []Grant) ([]gen.ListProductAccessPageRow, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("entitlement service not initialized")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var out []gen.ListProductAccessPageRow
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := gen.New(tx).LockAccessGrantKey(ctx, gen.LockAccessGrantKeyParams{MerchantID: mid.UUID(), IdempotencyKey: key}); err != nil {
			return err
		}
		if err := lockGrantCustomers(ctx, gen.New(tx), mid.UUID(), batch); err != nil {
			return err
		}
		bound := NewEntitlementService(s.db.NewWithPgxTx(tx), s.clock)
		ids := make([]uuid.UUID, len(batch))
		createdCount := 0
		for i, g := range batch {
			g.IdempotencyKey = fmt.Sprintf("%s:%d", key, i)
			window, created, err := bound.GrantProduct(ctx, g)
			if err != nil {
				return err
			}
			if created {
				createdCount++
			}
			ids[i] = window.ID
		}
		if createdCount > 0 && createdCount < len(batch) {
			return ErrIdempotencyKeyReused
		}
		if createdCount == 0 {
			_, err := gen.New(tx).GetProductAccessByIdempotencyKey(ctx, gen.GetProductAccessByIdempotencyKeyParams{MerchantID: mid.UUID(), IdempotencyKey: fmt.Sprintf("%s:%d", key, len(batch))})
			if err == nil {
				return ErrIdempotencyKeyReused
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		views, err := gen.New(tx).ListProductAccessViews(ctx, gen.ListProductAccessViewsParams{MerchantID: mid.UUID(), Ids: ids})
		if err != nil {
			return err
		}
		byID := make(map[uuid.UUID]gen.ListProductAccessPageRow, len(views))
		for _, v := range views {
			byID[v.ID] = gen.ListProductAccessPageRow(v)
		}
		out = make([]gen.ListProductAccessPageRow, len(ids))
		for i, id := range ids {
			view, ok := byID[id]
			if !ok {
				return fmt.Errorf("granted window %s vanished", id)
			}
			out[i] = view
		}
		return nil
	})
	return out, err
}

// lockGrantCustomers locks the batch's existing customers in id order, as a
// renewal wave does, so two batches never wait on each other.
func lockGrantCustomers(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, batch []Grant) error {
	customers := make([]uuid.UUID, len(batch))
	for i, g := range batch {
		customers[i] = g.CustomerID
	}
	slices.SortFunc(customers, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	for _, id := range slices.Compact(customers) {
		if err := lockOwner(ctx, q, merchantID, id); err != nil {
			return err
		}
	}
	return nil
}
