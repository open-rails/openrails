// Package entitlements owns product access windows and the keys customers
// derive from them. A customer holds a key while a live window of theirs
// covers a product that grants the key; nothing per customer stores keys.
package entitlements

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/servicelog"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// AccessEndedFunc records that revoking a product-access window closed the
// customer's last live window of its product.
type AccessEndedFunc func(ctx context.Context, txDB *db.DB, customer uuid.UUID, product billing.ProductID, subscription billing.SubscriptionID, closedAt, now time.Time, reason models.AccessRevokeReason) error

type EntitlementService struct {
	destructiveAdmissions *destructive.Admissions
	onAccessEnded         AccessEndedFunc
	db                    *db.DB
	clock                 clockwork.Clock
	Log                   *slog.Logger
}

func NewEntitlementService(db *db.DB, clocks ...clockwork.Clock) *EntitlementService {
	return &EntitlementService{db: db, clock: timeutil.FirstClock(clocks...), Log: db.Log}
}

func (s *EntitlementService) withTx(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("entitlement service not initialized")
	}
	return s.db.MerchantTx(ctx, fn)
}

func (s *EntitlementService) Clock() clockwork.Clock {
	return s.clock
}

func (s *EntitlementService) now() time.Time { return timeutil.FirstClock(s.clock).Now() }

func (s *EntitlementService) access(q *gen.Queries, merchantID uuid.UUID) *Access {
	return NewAccess(q, merchantID, func() time.Time { return s.now() })
}

// AccessIsActiveAt reports whether the window grants access at t.
func AccessIsActiveAt(a *gen.BillingProductAccess, t time.Time) bool {
	return a != nil && a.RevokedAt == nil && a.DeletedAt == nil && !a.StartsAt.After(t) && (a.EndsAt == nil || a.EndsAt.After(t))
}

// GetAccessByID reads one window.
func (s *EntitlementService) GetAccessByID(ctx context.Context, id uuid.UUID) (*gen.BillingProductAccess, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	row, err := s.db.Gen(ctx).GetProductAccessByID(ctx, gen.GetProductAccessByIDParams{MerchantID: mid.UUID(), ID: id})
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// ListLiveAccessBySubscriptions returns the derived live subscription and
// grace windows the subscriptions give at at, longest first per subscription.
func (s *EntitlementService) ListLiveAccessBySubscriptions(ctx context.Context, subscriptions []uuid.UUID, at time.Time) ([]gen.BillingProductAccess, error) {
	if len(subscriptions) == 0 {
		return nil, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	paidLimit := int32(max(len(subscriptions)*8, 256)) // #nosec G115 -- bounded
	rows, err := s.listDerivedAccessRows(ctx, mid.UUID(), nil, nil, subscriptions, at.UTC(), true, &paidLimit)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b gen.ListProductAccessPageRow) int {
		if a.SourceID != b.SourceID {
			if a.SourceID < b.SourceID {
				return -1
			}
			return 1
		}
		switch {
		case a.EndsAt == nil && b.EndsAt != nil:
			return -1
		case a.EndsAt != nil && b.EndsAt == nil:
			return 1
		case a.EndsAt != nil && b.EndsAt != nil:
			if a.EndsAt.After(*b.EndsAt) {
				return -1
			}
			if b.EndsAt.After(*a.EndsAt) {
				return 1
			}
		}
		return bytes.Compare(a.ID[:], b.ID[:])
	})
	out := make([]gen.BillingProductAccess, len(rows))
	for i, r := range rows {
		out[i] = gen.BillingProductAccess{
			ID:              r.ID,
			MerchantID:      r.MerchantID,
			CustomerID:      r.CustomerID,
			ProductID:       r.ProductID,
			SourceType:      r.SourceType,
			SourceID:        r.SourceID,
			PaymentID:       r.PaymentID,
			StartsAt:        r.StartsAt,
			EndsAt:          r.EndsAt,
			GrantedEndsAt:   r.GrantedEndsAt,
			RequestedEndsAt: r.RequestedEndsAt,
			RevokedAt:       r.RevokedAt,
			RevokeReason:    r.RevokeReason,
			DeletedAt:       r.DeletedAt,
			CreatedAt:       r.CreatedAt,
			UpdatedAt:       r.UpdatedAt,
			Quantity:        r.Quantity,
			Actor:           r.Actor,
			GrantReason:     r.GrantReason,
			Note:            r.Note,
		}
	}
	return out, nil
}

// AccessExistsBySource reports whether a source already gave the product. A
// purchase gives it once: a revoked or retracted window is final.
func (s *EntitlementService) AccessExistsBySource(ctx context.Context, sourceType models.AccessSourceType, sourceID string, product uuid.UUID) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	return s.db.Gen(ctx).ProductAccessExistsBySource(ctx, gen.ProductAccessExistsBySourceParams{
		MerchantID: mid.UUID(), SourceType: string(sourceType), SourceID: sourceID, ProductID: product,
	})
}

// PushAccessParams describes one access window of one product from one source.
type PushAccessParams struct {
	UserID     string
	CustomerID uuid.UUID
	ProductID  uuid.UUID

	// NotBefore delays the window. Duration windows start at the latest of
	// NotBefore, now and the customer's live product window ends, excluding
	// free grants for paid sources, whose overlapped free time moves after
	// them. Fixed-end and indefinite windows start at NotBefore when supplied.
	NotBefore *time.Time
	// StartUnknown is a subscription window whose start no source recorded:
	// it starts when it is recorded, never at NotBefore.
	StartUnknown bool

	// Exactly one of Indefinite, Duration and EndsAt.
	Indefinite bool
	Duration   *time.Duration
	EndsAt     *time.Time

	SourceType models.AccessSourceType
	// SourceID is the source's id: a payment or subscription id, or a free
	// grant's idempotency key.
	SourceID  string
	PaymentID *uuid.UUID

	// A free grant's attribution.
	Actor       string
	GrantReason models.GrantReason
	Note        *string

	// Quantity is the seats the window gives: a per-seat subscription's;
	// nil otherwise.
	Quantity *int
}

// sameSeats compares a window's seats with requested ones.
func sameSeats(window *int32, seats *int) bool {
	if window == nil || seats == nil {
		return window == nil && seats == nil
	}
	return int(*window) == *seats
}

// PushAccess records a source's window of a product. Duration purchases
// stack after the customer's live paid windows and move the free grant time
// they overlap after them (Access.MoveGrantsAfter); free duration grants
// stack after every live window. Fixed-end and indefinite windows keep their
// own interval. Replay consults only the same source, so refunding another
// source cannot erase this one's access.
func (s *EntitlementService) PushAccess(ctx context.Context, p PushAccessParams) (*gen.BillingProductAccess, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("entitlement service not initialized")
	}
	if p.UserID == "" || p.ProductID == uuid.Nil {
		return nil, fmt.Errorf("userID and product are required")
	}
	if p.SourceID == "" {
		return nil, fmt.Errorf("sourceID is required")
	}
	set := 0
	for _, v := range []bool{p.Indefinite, p.Duration != nil, p.EndsAt != nil} {
		if v {
			set++
		}
	}
	if set != 1 {
		return nil, fmt.Errorf("exactly one of Indefinite, Duration, or EndsAt must be set")
	}
	if p.Duration != nil && *p.Duration <= 0 {
		return nil, fmt.Errorf("duration must be > 0")
	}
	if p.EndsAt != nil && p.EndsAt.IsZero() {
		return nil, fmt.Errorf("endAt must be non-zero")
	}
	if p.SourceType == models.AccessSourceSubscription || p.SourceType == models.AccessSourceGrace {
		return nil, fmt.Errorf("%s access is derived on read and cannot be materialized in product_access", p.SourceType)
	}
	if p.Quantity != nil {
		return nil, fmt.Errorf("only a per-seat subscription's access has seats")
	}
	now := s.now()
	merchantID, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var created *gen.BillingProductAccess
	err = s.withTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		requested, err := db.ResolveCustomerID(p.UserID)
		if err != nil {
			return err
		}
		if p.CustomerID != uuid.Nil && p.CustomerID != requested {
			return errors.New("access customer contradicts user identity")
		}
		if p.CustomerID == uuid.Nil {
			if p.CustomerID, err = db.EnsureCustomerID(ctx, tx, uuid.Nil, p.UserID); err != nil {
				return err
			}
		}
		if err := LockAccessTimeline(ctx, tx, p.UserID, p.ProductID); err != nil {
			return err
		}
		q := gen.New(tx)
		access := s.access(q, merchantID.UUID())
		if p.PaymentID != nil {
			revoked, err := q.RefundRevokedAccessWindow(ctx, gen.RefundRevokedAccessWindowParams{
				MerchantID: merchantID.UUID(), CustomerID: p.CustomerID, PaymentID: p.PaymentID,
			})
			if err != nil {
				return err
			}
			if revoked {
				return nil
			}
		}
		previous, err := q.GetLatestProductAccessBySource(ctx, gen.GetLatestProductAccessBySourceParams{
			MerchantID: merchantID.UUID(), CustomerID: p.CustomerID, ProductID: p.ProductID,
			SourceType: string(p.SourceType), SourceID: p.SourceID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && !sameSeats(previous.Quantity, p.Quantity) {
			err = pgx.ErrNoRows
		}
		if err == nil && (previous.EndsAt == nil || p.Duration != nil ||
			(p.EndsAt != nil && !p.EndsAt.After(*previous.EndsAt))) {
			created = &previous
			return nil
		}
		if p.SourceType == models.AccessSourcePurchase && p.Duration != nil {
			window, err := pushDurationPurchaseTx(ctx, q, access, merchantID.UUID(), p, now)
			if err != nil {
				return err
			}
			created = window
			return nil
		}
		var tailEnd *time.Time
		if p.Duration != nil {
			if tailEnd, err = GetAccessTimelineTailEnd(ctx, tx, p.CustomerID, p.ProductID, p.SourceType != models.AccessSourceGrant); err != nil {
				return err
			}
		}
		start := now
		if p.NotBefore != nil {
			nb := p.NotBefore.UTC()
			if p.EndsAt != nil || p.Indefinite || nb.After(start) {
				start = nb
			}
		}
		if tailEnd != nil && tailEnd.After(start) {
			start = *tailEnd
		}
		var endAt *time.Time
		switch {
		case p.Duration != nil:
			e := start.Add(*p.Duration)
			endAt = &e
		case p.EndsAt != nil:
			e := p.EndsAt.UTC()
			if !e.After(start) {
				return fmt.Errorf("endAt must be after access start")
			}
			endAt = &e
		}
		in := GrantInput{
			Customer: p.CustomerID, Product: p.ProductID,
			Source: p.SourceType, SourceID: p.SourceID, Payment: p.PaymentID,
			StartsAt: start, EndsAt: endAt, Note: p.Note, Actor: p.Actor, GrantReason: p.GrantReason,
			Quantity: p.Quantity,
		}
		if p.SourceType == models.AccessSourceGrant && p.EndsAt != nil {
			in.RequestedEndsAt = endAt
		}
		window, granted, err := access.Grant(ctx, in)
		if err != nil || window.DeletedAt != nil {
			return err
		}
		// A paid pass never uses up free time: the grants it overlaps move after it.
		if granted && p.Duration != nil && p.SourceType != models.AccessSourceGrant {
			if err := access.MoveGrantsAfter(ctx, p.CustomerID, p.ProductID, start, *endAt); err != nil {
				return err
			}
		}
		created = &window
		return nil
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// EndActiveByPayment ends a payment's access: started windows are revoked at
// now, windows not yet started are removed, and moved free grants pull back
// into the vacated intervals.
func (s *EntitlementService) EndActiveByPayment(ctx context.Context, paymentID uuid.UUID, reason models.AccessRevokeReason) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("entitlement service not initialized")
	}
	now := s.now().UTC()
	return s.db.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		if payment, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid.UUID(), ID: paymentID}); err == nil {
			if err := lockOwner(ctx, q, mid.UUID(), payment.CustomerID); err != nil {
				return err
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		vacated, err := q.ListLiveFiniteProductAccessByPayment(ctx, gen.ListLiveFiniteProductAccessByPaymentParams{
			MerchantID: mid.UUID(), PaymentID: paymentID, At: now,
		})
		if err != nil {
			return err
		}
		if err := lockVacatedTimelines(ctx, tx, vacated); err != nil {
			return err
		}
		removed, err := q.RetractFutureProductAccessByPayment(ctx, gen.RetractFutureProductAccessByPaymentParams{
			MerchantID: mid.UUID(), PaymentID: paymentID, Now: now, EndsAt: now,
		})
		if err != nil {
			return err
		}
		revoked, err := q.RevokeActiveProductAccessByPayment(ctx, gen.RevokeActiveProductAccessByPaymentParams{
			MerchantID: mid.UUID(), PaymentID: paymentID, EndsAt: now, Now: now, RevokeReason: string(reason),
		})
		if err != nil {
			return err
		}
		changed := append(removed, revoked...)
		if err := servicelog.EndAccess(ctx, q, mid.UUID(), changed); err != nil {
			return err
		}
		return pullBackVacatedGrants(ctx, NewAccess(q, mid.UUID(), func() time.Time { return now }), vacated, changed, now)
	})
}

type RevokeAccessParams struct {
	// Exactly one of AccessID or (UserID and ProductID).
	AccessID  *uuid.UUID
	UserID    string
	ProductID uuid.UUID

	// Optional source filters.
	SourceType *models.AccessSourceType
	SourceID   *string

	Reason models.AccessRevokeReason

	// AsOf is when the revocation takes effect; nil is now.
	AsOf *time.Time
}

// RevokeAccess ends access now: started windows are revoked, future ones
// removed. It never rewrites ends_at.
func (s *EntitlementService) RevokeAccess(ctx context.Context, p RevokeAccessParams) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("entitlement service not initialized")
	}
	if p.AccessID == nil && (p.UserID == "" || p.ProductID == uuid.Nil) {
		return fmt.Errorf("accessID or (userID, product) is required")
	}
	if p.AccessID != nil && (p.UserID != "" || p.ProductID != uuid.Nil) {
		return fmt.Errorf("provide either accessID or (userID, product), not both")
	}
	now := s.now()
	if p.AsOf != nil {
		now = p.AsOf.UTC()
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return revokeAccessTx(ctx, tx, mid, p, now)
	})
}

// revokeAccessTx is RevokeAccess inside the caller's transaction.
func revokeAccessTx(ctx context.Context, tx pgx.Tx, mid billing.MerchantID, p RevokeAccessParams, now time.Time) error {
	q := gen.New(tx)
	if p.AccessID != nil {
		row, err := q.GetProductAccessByID(ctx, gen.GetProductAccessByIDParams{MerchantID: mid.UUID(), ID: *p.AccessID})
		if err != nil {
			return err
		}
		if err := LockAccessTimeline(ctx, tx, row.CustomerID.String(), row.ProductID); err != nil {
			return err
		}
		if row.RevokedAt != nil || row.DeletedAt != nil {
			return nil
		}
		if p.SourceType != nil && row.SourceType != string(*p.SourceType) || p.SourceID != nil && row.SourceID != *p.SourceID {
			return nil
		}
		var changed []uuid.UUID
		switch {
		case row.StartsAt.After(now):
			changed, err = q.SoftDeleteProductAccessByID(ctx, gen.SoftDeleteProductAccessByIDParams{MerchantID: mid.UUID(), ID: row.ID, Now: now})
		case row.EndsAt == nil || row.EndsAt.After(now):
			changed, err = q.RevokeProductAccessByID(ctx, gen.RevokeProductAccessByIDParams{MerchantID: mid.UUID(), ID: row.ID, Now: now, RevokeReason: string(p.Reason)})
		}
		if err != nil {
			return err
		}
		if len(changed) > 0 && row.SourceType == string(models.AccessSourceBookHistory) {
			if subID, perr := uuid.Parse(row.SourceID); perr == nil {
				if err := subscriptionlog.SyncBookAccess(ctx, q, mid.UUID(), []uuid.UUID{subID}); err != nil {
					return err
				}
			}
		}
		return servicelog.EndAccess(ctx, q, mid.UUID(), changed)
	}
	if err := LockAccessTimeline(ctx, tx, p.UserID, p.ProductID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	customer, err := db.ResolveCustomerID(p.UserID)
	if err != nil {
		return err
	}
	var st *string
	if p.SourceType != nil {
		v := string(*p.SourceType)
		st = &v
	}
	revoked, err := q.RevokeActiveProductTimeline(ctx, gen.RevokeActiveProductTimelineParams{
		MerchantID: mid.UUID(), CustomerID: customer, ProductID: p.ProductID, Now: now,
		RevokeReason: string(p.Reason), SourceType: st, SourceID: p.SourceID,
	})
	if err != nil {
		return err
	}
	removed, err := q.SoftDeleteFutureProductTimeline(ctx, gen.SoftDeleteFutureProductTimelineParams{
		MerchantID: mid.UUID(), CustomerID: customer, ProductID: p.ProductID, Now: now,
		SourceType: st, SourceID: p.SourceID,
	})
	if err != nil {
		return err
	}
	return servicelog.EndAccess(ctx, q, mid.UUID(), append(revoked, removed...))
}

// lockOwner takes the customer's mutex before a writer touches several of
// their windows: every access writer locks the customer first, so writers of
// one customer never deadlock on its access version.
func lockOwner(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID) error {
	_, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: customer})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

// pushDurationPurchaseTx places a duration purchase deterministically by its
// purchase timestamp (NotBefore, else payment occurred_at, else now; tie-broken
// by source_id), re-stacking any later-occurred live finite purchases in place
// so arrival order never changes final access windows.
func pushDurationPurchaseTx(ctx context.Context, q *gen.Queries, access *Access, merchantID uuid.UUID, p PushAccessParams, now time.Time) (*gen.BillingProductAccess, error) {
	anchor := now.UTC()
	if p.NotBefore != nil {
		anchor = p.NotBefore.UTC()
	} else if p.PaymentID != nil {
		pay, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: merchantID, ID: *p.PaymentID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil && !pay.OccurredAt.IsZero() {
			anchor = pay.OccurredAt.UTC()
		}
	}

	existingPurchases, err := q.ListLiveFinitePurchasesForTimeline(ctx, gen.ListLiveFinitePurchasesForTimelineParams{
		MerchantID: merchantID, CustomerID: p.CustomerID, ProductID: p.ProductID,
	})
	if err != nil {
		return nil, err
	}
	nonPurchaseRows, err := q.ListLivePaidNonPurchaseWindowsForTimeline(ctx, gen.ListLivePaidNonPurchaseWindowsForTimelineParams{
		MerchantID: merchantID, CustomerID: p.CustomerID, ProductID: p.ProductID, Now: now.UTC(),
	})
	if err != nil {
		return nil, err
	}
	paidSpans := make([]paidSpan, 0, len(nonPurchaseRows))
	for _, r := range nonPurchaseRows {
		if r.EndsAt.After(r.StartsAt) {
			paidSpans = append(paidSpans, paidSpan{start: r.StartsAt.UTC(), end: r.EndsAt.UTC()})
		}
	}

	type trackedExisting struct {
		row     gen.ListLiveFinitePurchasesForTimelineRow
		itemIdx int
	}
	stackItems := make([]purchaseStackItem, 0, len(existingPurchases)+1)
	tracked := make([]trackedExisting, 0, len(existingPurchases))
	for _, ex := range existingPurchases {
		if ex.EndsAt == nil {
			continue
		}
		exEnd := ex.EndsAt.UTC()
		exGranted := exEnd
		if ex.GrantedEndsAt != nil {
			exGranted = ex.GrantedEndsAt.UTC()
		}
		if !exEnd.Equal(exGranted) || !exGranted.After(ex.StartsAt) {
			continue
		}
		exAnchor := ex.StartsAt.UTC()
		if ex.PaymentOccurredAt != nil && !ex.PaymentOccurredAt.IsZero() {
			exAnchor = ex.PaymentOccurredAt.UTC()
		}
		idx := len(stackItems)
		stackItems = append(stackItems, purchaseStackItem{
			idx:      idx,
			anchor:   exAnchor,
			sourceID: ex.SourceID,
			duration: exGranted.Sub(ex.StartsAt.UTC()),
		})
		tracked = append(tracked, trackedExisting{row: ex, itemIdx: idx})
	}
	newIdx := len(stackItems)
	stackItems = append(stackItems, purchaseStackItem{
		idx:      newIdx,
		anchor:   anchor,
		sourceID: p.SourceID,
		duration: *p.Duration,
	})

	slots := stackDurationPurchases(stackItems, paidSpans)
	newSlot := slots[newIdx]
	newEnd := newSlot.end

	in := GrantInput{
		Customer: p.CustomerID, Product: p.ProductID,
		Source: p.SourceType, SourceID: p.SourceID, Payment: p.PaymentID,
		StartsAt: newSlot.start, EndsAt: &newEnd, Note: p.Note, Actor: p.Actor, GrantReason: p.GrantReason,
		Quantity: p.Quantity,
	}
	window, granted, err := access.Grant(ctx, in)
	if err != nil || window.DeletedAt != nil {
		return nil, err
	}
	if granted {
		movedSlots := []stackedSlot{newSlot}
		for _, tr := range tracked {
			slot := slots[tr.itemIdx]
			if tr.row.StartsAt.UTC().Equal(slot.start) &&
				sameTimePtr(tr.row.EndsAt, &slot.end) &&
				sameTimePtr(tr.row.GrantedEndsAt, &slot.end) {
				continue
			}
			end := slot.end
			if err := q.UpdateProjectedProductAccess(ctx, gen.UpdateProjectedProductAccessParams{
				MerchantID:    merchantID,
				ID:            tr.row.ID,
				PaymentID:     tr.row.PaymentID,
				StartsAt:      slot.start,
				EndsAt:        &end,
				GrantedEndsAt: &end,
				Now:           now.UTC(),
			}); err != nil {
				return nil, err
			}
			movedSlots = append(movedSlots, slot)
		}
		slices.SortFunc(movedSlots, func(a, b stackedSlot) int {
			if a.start.Before(b.start) {
				return -1
			}
			if a.start.After(b.start) {
				return 1
			}
			return 0
		})
		// A paid pass never uses up free time: grants overlapped by any newly
		// placed or restacked purchase move cleanly after it.
		for _, slot := range movedSlots {
			if err := access.MoveGrantsAfter(ctx, p.CustomerID, p.ProductID, slot.start, slot.end); err != nil {
				return nil, err
			}
		}
	}
	return &window, nil
}
