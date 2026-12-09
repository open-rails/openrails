// Package productaccess grants products for free and reads the products
// customers hold. A product's keys follow it: a granted holder derives the
// product's current keys like a buyer.
package productaccess

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/open-rails/openrails/internal/destructive"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// ErrProductNotFound: a grant names no product of the merchant.
var ErrProductNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "product not found")

// ErrIdempotencyKeyReused: the key was first sent with other grants.
var ErrIdempotencyKeyReused = apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused, "the Idempotency-Key was first sent with other grants")

// ErrGrantedWindowRemoved: the key's granted window was removed.
var ErrGrantedWindowRemoved = apperr.New(http.StatusConflict, billing.CodeResourceConflict, "the window granted by this Idempotency-Key was removed; a new grant needs a new key")

// Service owns free product grants and product access reads.
type Service struct {
	destructiveAdmissions *destructive.Admissions
	db                    *db.DB
	clock                 clockwork.Clock
}

func NewService(database *db.DB, clocks ...clockwork.Clock) *Service {
	return &Service{db: database, clock: timeutil.FirstClock(clocks...)}
}

func (s *Service) now() time.Time { return timeutil.FirstClock(s.clock).Now() }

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
func (s *Service) GrantProduct(ctx context.Context, g Grant) (*gen.BillingProductAccess, bool, error) {
	if s == nil || s.db == nil {
		return nil, false, fmt.Errorf("product access service not initialized")
	}
	if s.db.Tx() == nil {
		var window *gen.BillingProductAccess
		var created bool
		err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			window, created, err = NewService(s.db.NewWithPgxTx(tx), s.clock).GrantProduct(ctx, g)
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
	p := entitlements.PushAccessParams{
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
	ents := entitlements.NewEntitlementService(s.db, s.clock)
	window, err := ents.PushAccess(ctx, p)
	if err != nil {
		return nil, false, err
	}
	if window == nil || window.SourceID != g.IdempotencyKey || window.CustomerID != g.CustomerID || window.ProductID != g.ProductID {
		return nil, false, ErrIdempotencyKeyReused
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
func (s *Service) RevokeProductAccess(ctx context.Context, accessID uuid.UUID, reason models.AccessRevokeReason) (bool, error) {
	return s.RevokeProductAccessAsOf(ctx, accessID, reason, nil)
}

// RevokeProductAccessAsOf is the operator finding's explicit effective-time
// revocation. Its admission time always comes from the command clock.
func (s *Service) RevokeProductAccessAsOf(ctx context.Context, accessID uuid.UUID, reason models.AccessRevokeReason, asOf *time.Time) (bool, error) {
	ents := entitlements.NewEntitlementService(s.db, s.clock)
	window, err := ents.GetAccessByID(ctx, accessID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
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
		local := entitlements.NewEntitlementService(txDB, s.clock)
		current, err := local.GetAccessByID(ctx, accessID)
		if err != nil {
			return false, err
		}
		if current.RevokedAt != nil || current.DeletedAt != nil || current.EndsAt != nil && !current.EndsAt.After(at) {
			return false, nil
		}
		if err := local.RevokeAccess(ctx, entitlements.RevokeAccessParams{AccessID: &current.ID, Reason: reason, AsOf: asOf}); err != nil {
			return true, err
		}
		if err := tellAccessEnded(ctx, txDB, local, command.MerchantID, accessID, s.now()); err != nil {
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
func (s *Service) refuseLiveSubscriptionWindow(ctx context.Context, window *gen.BillingProductAccess) error {
	if window.SourceType != string(models.AccessSourceSubscription) && window.SourceType != string(models.AccessSourceGrace) {
		return nil
	}
	id, err := uuid.Parse(window.SourceID)
	if err != nil {
		return nil
	}
	sub, err := subscriptions.NewSubscriptionRepo(s.db).GetByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if sub.CanceledAt == nil && lifecycle.Status(sub.Status).Live() {
		return subscriptionAccessRefusal(billing.SubscriptionID(sub.ID))
	}
	return nil
}

// tellAccessEnded records subscription_ended in the revoke's transaction when the
// revoked window was the customer's last live window of its product. A window
// removed before it started never granted access and tells nothing.
func tellAccessEnded(ctx context.Context, txDB *db.DB, ents *entitlements.EntitlementService, merchantID, accessID uuid.UUID, now time.Time) error {
	window, err := ents.GetAccessByID(ctx, accessID)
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
	live, err := txDB.Gen(ctx).HasLiveProductAccess(ctx, gen.HasLiveProductAccessParams{
		MerchantID: merchantID, CustomerID: window.CustomerID, ProductID: window.ProductID, AtTime: now,
	})
	if err != nil || live {
		return err
	}
	var subscriptionID billing.SubscriptionID
	if window.SourceType == string(models.AccessSourceSubscription) || window.SourceType == string(models.AccessSourceGrace) {
		if id, err := uuid.Parse(window.SourceID); err == nil {
			subscriptionID = billing.SubscriptionID(id)
		}
	}
	var revokeReason models.AccessRevokeReason
	if window.RevokeReason != nil {
		revokeReason = models.AccessRevokeReason(*window.RevokeReason)
	}
	return subscriptions.RecordAccessEnded(ctx, txDB, window.CustomerID, billing.ProductID(window.ProductID), subscriptionID, window.RevokedAt.UTC(), now, "admin_manual", subscriptions.EndReasonForAccessRevoke(revokeReason))
}

// HasPermanentAccess reports whether the customer holds the product
// indefinitely now.
func (s *Service) HasPermanentAccess(ctx context.Context, customer, product uuid.UUID) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	return s.db.Gen(ctx).HasPermanentProductAccess(ctx, gen.HasPermanentProductAccessParams{MerchantID: mid.UUID(), CustomerID: customer, ProductID: product, AtTime: s.now()})
}

// Filter selects windows: of these customers and products (nil: any), live
// now when LiveOnly.
type Filter struct {
	Customers []uuid.UUID
	Products  []uuid.UUID
	LiveOnly  bool
}

// ListPage returns one page of windows, newest first: those live now when
// f.LiveOnly, else every window that was not removed. more: another page
// follows.
func (s *Service) ListPage(ctx context.Context, f Filter, after *uuid.UUID, limit int) ([]gen.ListProductAccessPageRow, bool, error) {
	if limit < 1 || limit > 500 {
		return nil, false, errors.New("limit must be between 1 and 500")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	rows, err := s.db.Gen(ctx).ListProductAccessPage(ctx, gen.ListProductAccessPageParams{
		MerchantID: mid.UUID(), CustomerIds: f.Customers, ProductIds: f.Products, LiveOnly: f.LiveOnly, AtTime: s.now(), AfterID: after, FetchLimit: int32(limit + 1),
	})
	if err != nil {
		return nil, false, err
	}
	if len(rows) > limit {
		return rows[:limit], true, nil
	}
	return rows, false, nil
}

// ListByIDs reads named windows, newest first.
func (s *Service) ListByIDs(ctx context.Context, ids []uuid.UUID) ([]gen.ListProductAccessPageRow, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Gen(ctx).ListProductAccessViews(ctx, gen.ListProductAccessViewsParams{MerchantID: mid.UUID(), Ids: ids})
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
func (s *Service) GrantProducts(ctx context.Context, key string, batch []Grant) ([]gen.ListProductAccessPageRow, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("product access service not initialized")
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
		bound := NewService(s.db.NewWithPgxTx(tx), s.clock)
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

// SetDestructiveAdmissions wires the shared staff-command admission boundary.
func (s *Service) SetDestructiveAdmissions(a *destructive.Admissions) { s.destructiveAdmissions = a }
