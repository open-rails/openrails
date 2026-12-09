package entitlements

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/servicelog"
)

// Access writes one merchant's access grants on a query handle. Each grant
// is one product_access row, written once at its natural key; ending access
// updates the row. Compose it inside the caller's transaction.
type Access struct {
	q        *gen.Queries
	merchant uuid.UUID
	now      func() time.Time
}

// NewAccess binds an Access writer; now nil is the real clock.
func NewAccess(q *gen.Queries, merchant uuid.UUID, now func() time.Time) *Access {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() } //openrails:clock default when no clock is supplied
	}
	return &Access{q: q, merchant: merchant, now: now}
}

// GrantInput is one grant of one product.
type GrantInput struct {
	Customer uuid.UUID
	Product  uuid.UUID
	Source   models.AccessSourceType
	SourceID string
	Payment  *uuid.UUID
	StartsAt time.Time // zero: a start no source states is when it is recorded
	EndsAt   *time.Time
	// RequestedEndsAt is the end a free grant's request named, kept as asked
	// when the window later moves; nil for any other window.
	RequestedEndsAt *time.Time
	Note            *string
	// Actor and GrantReason attribute a free grant.
	Actor       string
	GrantReason models.GrantReason
	// Quantity is a per-seat subscription's seats; nil otherwise.
	Quantity *int
	// Provisional is grace a book supplied, until a read settles it.
	Provisional bool
	// removed records the grant without access: a refunded period.
	removed bool
}

// seats is a grant's quantity column.
func seats(quantity *int) (*int32, error) {
	if quantity == nil {
		return nil, nil
	}
	if *quantity < 1 || *quantity > math.MaxInt32 {
		return nil, fmt.Errorf("access: quantity %d is out of range", *quantity)
	}
	q := int32(*quantity) // #nosec G115 -- range checked above
	return &q, nil
}

// Grant records one grant at its natural key. A replay returns the recorded
// row, whatever has ended it since, and created=false.
func (a *Access) Grant(ctx context.Context, in GrantInput) (row gen.BillingProductAccess, created bool, err error) {
	if in.Product == uuid.Nil {
		return row, false, errors.New("access: a grant needs its product")
	}
	if in.Provisional && in.Source != models.AccessSourceGrace {
		return row, false, errors.New("access: only grace is provisional")
	}
	starts := in.StartsAt
	if starts.IsZero() {
		starts = a.now()
	}
	quantity, err := seats(in.Quantity)
	if err != nil {
		return row, false, err
	}
	var actor, reason *string
	if in.Actor != "" {
		actor = &in.Actor
	}
	if in.GrantReason != "" {
		r := string(in.GrantReason)
		reason = &r
	}
	var removed *time.Time
	if in.removed {
		at := a.now()
		removed = &at
	}
	row, err = a.q.InsertProductAccess(ctx, gen.InsertProductAccessParams{
		MerchantID: a.merchant, CustomerID: in.Customer, ProductID: in.Product,
		SourceType: string(in.Source), SourceID: in.SourceID, PaymentID: in.Payment,
		StartsAt: starts, EndsAt: in.EndsAt, RequestedEndsAt: in.RequestedEndsAt, Quantity: quantity,
		Actor: actor, GrantReason: reason, Note: in.Note, DeletedAt: removed, Provisional: in.Provisional,
	})
	if err == nil {
		return row, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return row, false, err
	}
	switch {
	case in.Source == models.AccessSourceGrant:
		row, err = a.q.GetProductAccessByIdempotencyKey(ctx, gen.GetProductAccessByIdempotencyKeyParams{MerchantID: a.merchant, IdempotencyKey: in.SourceID})
	case in.Source == models.AccessSourcePurchase && in.Payment != nil:
		row, err = a.q.GetProductAccessByPurchase(ctx, gen.GetProductAccessByPurchaseParams{MerchantID: a.merchant, PaymentID: *in.Payment, ProductID: in.Product})
	default:
		var found []gen.BillingProductAccess
		found, err = a.q.ListProductAccessAt(ctx, gen.ListProductAccessAtParams{
			MerchantID: a.merchant, CustomerID: in.Customer, ProductID: in.Product,
			SourceType: string(in.Source), SourceID: in.SourceID, StartsAt: starts,
		})
		if err == nil && len(found) == 0 {
			err = pgx.ErrNoRows
		}
		if err == nil {
			row = found[0]
		}
	}
	if err != nil {
		return row, false, fmt.Errorf("access: read recorded grant: %w", err)
	}
	return row, false, nil
}

// GrantProduct records a free product grant once per idempotency key: a
// replay returns the recorded window with created=false. end nil is
// indefinite.
func (a *Access) GrantProduct(ctx context.Context, customer, product uuid.UUID, idempotencyKey string, start time.Time, end *time.Time, actor string, reason models.GrantReason, note *string) (gen.BillingProductAccess, bool, error) {
	return a.Grant(ctx, GrantInput{
		Customer: customer, Product: product, Source: models.AccessSourceGrant, SourceID: idempotencyKey,
		StartsAt: start.UTC(), EndsAt: end, RequestedEndsAt: end, Note: note, Actor: actor, GrantReason: reason,
	})
}

// Retract ends a live window at at: started, it is revoked for reason; not
// started, removed.
func (a *Access) Retract(ctx context.Context, id uuid.UUID, at time.Time, reason string) error {
	changed, err := a.q.RetractProductAccessByID(ctx, gen.RetractProductAccessByIDParams{MerchantID: a.merchant, ID: id, At: at, RevokeReason: reason})
	if err != nil {
		return err
	}
	return servicelog.EndAccess(ctx, a.q, a.merchant, changed)
}

// Bound keeps a live window (and any remainder MoveGrantsAfter split off it)
// only before at: a started window ends there, one not started is removed. It
// reports whether any window changed.
func (a *Access) Bound(ctx context.Context, id uuid.UUID, at time.Time) (bool, error) {
	var allChanged []uuid.UUID
	for cur := id; ; {
		changed, err := a.q.BoundProductAccessByID(ctx, gen.BoundProductAccessByIDParams{MerchantID: a.merchant, ID: cur, AsOf: at})
		if err != nil {
			return false, err
		}
		allChanged = append(allChanged, changed...)
		next, err := a.q.GetProductAccessByIdempotencyKey(ctx, gen.GetProductAccessByIdempotencyKeyParams{
			MerchantID:     a.merchant,
			IdempotencyKey: "moved:" + billing.EntitlementGrantID(cur).String(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			break
		}
		if err != nil {
			return false, err
		}
		if next.ID == cur {
			break
		}
		cur = next.ID
	}
	return len(allChanged) > 0, servicelog.EndAccess(ctx, a.q, a.merchant, allChanged)
}

// MoveGrantsAfter moves the free time a paid window [from, to) of a
// customer's product would overlap to after it, in order and contiguous, so
// the customer gets both in full. A grant not started by from moves whole; a
// started one ends at from and its remainder is a new grant, moved:<its eg_ id>.
// The caller holds the access timeline lock.
func (a *Access) MoveGrantsAfter(ctx context.Context, customer, product uuid.UUID, from, to time.Time) error {
	grants, err := a.q.ListGrantWindowsEndingAfter(ctx, gen.ListGrantWindowsEndingAfterParams{MerchantID: a.merchant, CustomerID: customer, ProductID: product, At: from})
	if err != nil {
		return err
	}
	now := a.now()
	cursor := to
	var changed []uuid.UUID
	for _, g := range grants {
		start := g.StartsAt
		if start.Before(from) {
			start = from
		}
		if !start.Before(cursor) {
			break // it and every later grant start after the moved time
		}
		remaining := g.EndsAt.Sub(start)
		if g.StartsAt.Before(from) {
			ended, err := a.q.EndGrantWindowAt(ctx, gen.EndGrantWindowAtParams{MerchantID: a.merchant, ID: g.ID, At: from, Now: now})
			if err != nil {
				return err
			}
			if len(ended) == 0 {
				continue
			}
			end := cursor.Add(remaining)
			var actor string
			if g.Actor != nil {
				actor = *g.Actor
			}
			var reason models.GrantReason
			if g.GrantReason != nil {
				reason = models.GrantReason(*g.GrantReason)
			}
			moved, _, err := a.Grant(ctx, GrantInput{Customer: customer, Product: product, Source: models.AccessSourceGrant, SourceID: "moved:" + billing.EntitlementGrantID(g.ID).String(),
				StartsAt: cursor, EndsAt: &end, Note: g.Note, Actor: actor, GrantReason: reason})
			if err != nil {
				return err
			}
			changed = append(append(changed, ended...), moved.ID)
		} else {
			ids, err := a.q.MoveGrantWindow(ctx, gen.MoveGrantWindowParams{MerchantID: a.merchant, ID: g.ID, StartsAt: cursor, Now: now})
			if err != nil {
				return err
			}
			changed = append(changed, ids...)
		}
		cursor = cursor.Add(remaining)
	}
	return servicelog.EndAccess(ctx, a.q, a.merchant, changed)
}

// LockCustomer takes the per-customer spend lock (the customers row FOR NO
// KEY UPDATE money's lockBalance takes), so access repairs serialize with the
// customer's money movements. Only effective inside a tx.
func (a *Access) LockCustomer(ctx context.Context, customer uuid.UUID) error {
	if _, err := a.q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{ID: customer, MerchantID: a.merchant}); err != nil {
		return fmt.Errorf("access: lock customer %s: %w", customer, err)
	}
	return nil
}

// The DERIVE detections below are single set queries: customer nil reads the
// whole merchant, non-nil one customer. Each returns at most limit rows, in
// the order a draining pass repairs them.

// UngrantedGrantablePayments returns completed, positive, one-off payments
// that produced no access (`derive.grant.missing`). Surface-only.
func (a *Access) UngrantedGrantablePayments(ctx context.Context, customer *uuid.UUID, limit int32) ([]gen.ListUngrantedGrantablePaymentsRow, error) {
	return a.q.ListUngrantedGrantablePayments(ctx, gen.ListUngrantedGrantablePaymentsParams{MerchantID: a.merchant, CustomerID: customer, RowLimit: limit})
}

// RefundedSourceAccess returns live windows whose payment was refunded
// (`derive.grant.excess`). Surface-only: a goodwill refund may keep access.
func (a *Access) RefundedSourceAccess(ctx context.Context, customer *uuid.UUID, limit int32) ([]gen.ListLiveAccessWithRefundedPaymentRow, error) {
	return a.q.ListLiveAccessWithRefundedPayment(ctx, gen.ListLiveAccessWithRefundedPaymentParams{MerchantID: a.merchant, CustomerID: customer, RowLimit: limit})
}

// UngrantedSubscriptions returns subscriptions in an access-granting state
// with no subscription access yet (`derive.subscription.missing`). Unknown
// fails open; chargeback cancels get no runway. scanSince bounds the scan to
// windows ending on/after it.
func (a *Access) UngrantedSubscriptions(ctx context.Context, customer *uuid.UUID, scanSince time.Time, limit int32) ([]gen.ListUngrantedSubscriptionsRow, error) {
	return a.q.ListUngrantedSubscriptions(ctx, gen.ListUngrantedSubscriptionsParams{MerchantID: a.merchant, CustomerID: customer, ScanSince: scanSince, HeldAt: a.now(), RowLimit: limit})
}

// DeriveSubscriptionGrant grants a subscription that has no access its
// product for [period start, + accepted access duration), or to the paid
// period end for a provider default; the detection already gated its state.
// A subscription with no paid period derives nothing, whatever dates its
// start: it holds what its landing or its read gave. Re-runnable: once it has
// access the detection excludes it.
func (a *Access) DeriveSubscriptionGrant(ctx context.Context, sub gen.ListUngrantedSubscriptionsRow) error {
	if sub.CurrentPeriodEndsAt == nil {
		return nil
	}
	start, end, ok := SubscriptionWindow(sub.StartedAt, sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt, sub.AccessDurationHoursSnapshot, sub.ProviderAccessDefaultSnapshot)
	if !ok {
		return nil
	}
	// A canceled subscription holds nothing past its end, whatever its access
	// duration: a cancel that revoked access ended it then.
	if sub.Status == string(models.StatusEnded) && sub.EndedAt != nil && (end == nil || sub.EndedAt.Before(*end)) {
		at := sub.EndedAt.UTC()
		if start != nil && !at.After(*start) {
			return nil
		}
		end = &at
	}
	w := customerWindow{Customer: sub.CustomerID, Product: sub.ProductID, Source: models.AccessSourceSubscription, SourceID: sub.ID.String(), End: end}
	switch now := a.now(); {
	case start != nil:
		w.Start = *start
	case end == nil || end.After(now):
		// No source recorded when the period began: held from its record.
	default:
		// A period that ended before its record was held only where a paid
		// bill of it says so, from that bill's start; else it grants nothing.
		billed, err := a.q.GetSubscriptionPeriodBill(ctx, gen.GetSubscriptionPeriodBillParams{MerchantID: a.merchant, SubscriptionID: sub.ID, PeriodEndsAt: *end})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("access: derive period bill %s: %w", sub.ID, err)
		}
		w.Start = billed.UTC()
	}
	_, err := a.deriveAccessWindow(ctx, w)
	return err
}

// GrantSubscriptionWindow grants a subscription one window of its product,
// skipping a window already granted. A nil start is one no source recorded:
// the window starts when it is recorded, and is its source's window of the
// same end. It reports whether it recorded one.
func (a *Access) GrantSubscriptionWindow(ctx context.Context, customer, subscription, product uuid.UUID, source models.AccessSourceType, start, end *time.Time, quantity *int) (bool, error) {
	w := customerWindow{Customer: customer, Product: product, Source: source, SourceID: subscription.String(), End: end, Quantity: quantity}
	if start != nil {
		w.Start = start.UTC()
	}
	return a.deriveAccessWindow(ctx, w)
}

// customerWindow is one source's access window: the product for
// [Start, End) (End nil = indefinite), keyed to (Source, SourceID).
type customerWindow struct {
	Customer uuid.UUID
	Product  uuid.UUID
	Source   models.AccessSourceType
	SourceID string
	Payment  *uuid.UUID
	// Start zero is one no source recorded: the window starts when it is
	// recorded, and any of its source's windows of the same end replays it.
	Start    time.Time
	End      *time.Time
	Quantity *int
}

// deriveAccessWindow records the source's grant, keyed by its exact granted
// interval. A period whose payment's refund revoked its access is recorded
// removed, so detection sees it granted.
func (a *Access) deriveAccessWindow(ctx context.Context, w customerWindow) (bool, error) {
	var start *time.Time
	if !w.Start.IsZero() {
		start = &w.Start
	}
	exists, err := a.q.ProductAccessWindowExists(ctx, gen.ProductAccessWindowExistsParams{
		MerchantID: a.merchant, CustomerID: w.Customer, ProductID: w.Product, SourceType: string(w.Source), SourceID: w.SourceID,
		StartsAt: start, EndsAt: w.End, Quantity: models.IntPtrTo32(w.Quantity),
	})
	if err != nil {
		return false, fmt.Errorf("access: derive replay check: %w", err)
	}
	if exists {
		return false, nil
	}
	in := GrantInput{
		Customer: w.Customer, Product: w.Product, Source: w.Source, SourceID: w.SourceID, Payment: w.Payment,
		StartsAt: w.Start, EndsAt: w.End, Quantity: w.Quantity,
	}
	if in.StartsAt.IsZero() {
		in.StartsAt = a.now()
	}
	in.removed, err = a.q.RefundRevokedAccessWindow(ctx, gen.RefundRevokedAccessWindowParams{
		MerchantID: a.merchant, CustomerID: w.Customer, SourceID: w.SourceID, PaymentID: w.Payment,
		ProductID: w.Product, SourceType: string(w.Source), StartsAt: &in.StartsAt, EndsAt: w.End,
	})
	if err != nil {
		return false, err
	}
	_, created, err := a.Grant(ctx, in)
	if err != nil {
		return false, fmt.Errorf("access: derive grant %s: %w", w.SourceID, err)
	}
	return created, nil
}

// SubscriptionWindow uses the accepted access duration independently of
// billing; a provider default ends at the verified paid period end. A period
// whose start no source recorded has no start (nil): it never falls back to
// the subscription's, and an explicit duration, which needs one, runs to the
// period's end.
func SubscriptionWindow(startedAt, periodStart, periodEnd *time.Time, hours *int32, providerDefault bool) (*time.Time, *time.Time, bool) {
	var start *time.Time
	switch {
	case periodStart != nil && !periodStart.IsZero():
		at := periodStart.UTC()
		start = &at
	case periodEnd == nil && startedAt != nil && !startedAt.IsZero():
		at := startedAt.UTC()
		start = &at
	}
	var end *time.Time
	if periodEnd != nil {
		at := periodEnd.UTC()
		end = &at
	}
	if providerDefault {
		// Never indefinite: no verified service end, no window.
		if end == nil || start != nil && !end.After(*start) {
			return nil, nil, false
		}
		return start, end, true
	}
	if hours == nil {
		if start == nil && end == nil {
			return nil, nil, false
		}
		return start, nil, true
	}
	if *hours <= 0 {
		return nil, nil, false
	}
	if start == nil {
		return nil, end, end != nil
	}
	at := start.Add(time.Duration(*hours) * time.Hour)
	return start, &at, true
}
