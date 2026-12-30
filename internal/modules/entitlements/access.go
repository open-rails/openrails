package entitlements

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/servicelog"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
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
	if in.Source == models.AccessSourceSubscription || in.Source == models.AccessSourceGrace {
		return row, false, fmt.Errorf("access: %s windows are derived on read and must not be materialized in product_access", in.Source)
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
		Actor: actor, GrantReason: reason, Note: in.Note, DeletedAt: removed,
	})
	if err == nil {
		return row, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return row, false, err
	}
	switch {
	case in.Source == models.AccessSourceGrant && in.GrantReason != models.GrantReasonMigration:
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

// Bound keeps a live window (and any remainders MoveGrantsAfter split off it)
// only before at: a started window ends there, one not started is removed. It
// reports whether any window changed.
func (a *Access) Bound(ctx context.Context, id uuid.UUID, at time.Time) (bool, error) {
	var allChanged []uuid.UUID
	queue := []uuid.UUID{id}
	visited := map[uuid.UUID]bool{id: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		changed, err := a.q.BoundProductAccessByID(ctx, gen.BoundProductAccessByIDParams{MerchantID: a.merchant, ID: cur, AsOf: at})
		if err != nil {
			return false, err
		}
		allChanged = append(allChanged, changed...)
		children, err := a.q.ListMovedGrantDescendants(ctx, gen.ListMovedGrantDescendantsParams{
			MerchantID: a.merchant,
			SourceID:   movedSourcePrefix + billing.EntitlementGrantID(cur).String(),
		})
		if err != nil {
			return false, err
		}
		for _, child := range children {
			if !visited[child] {
				visited[child] = true
				queue = append(queue, child)
			}
		}
	}
	return len(allChanged) > 0, servicelog.EndAccess(ctx, a.q, a.merchant, allChanged)
}

// movedSourcePrefix starts the source id of the remainder a paid pass splits
// off a started grant, before that grant's id.
const movedSourcePrefix = "moved:"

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
	return a.moveGrantsAfter(ctx, customer, product, from, to, grants)
}

// MoveCompsAfter is MoveGrantsAfter for duration-based staff comps alone: a
// fixed-date or imported grant keeps its time.
func (a *Access) MoveCompsAfter(ctx context.Context, customer, product uuid.UUID, from, to time.Time) error {
	grants, err := a.q.ListDurationCompWindowsEndingAfter(ctx, gen.ListDurationCompWindowsEndingAfterParams{MerchantID: a.merchant, CustomerID: customer, ProductID: product, At: from})
	if err != nil {
		return err
	}
	return a.moveGrantsAfter(ctx, customer, product, from, to, grants)
}

func (a *Access) moveGrantsAfter(ctx context.Context, customer, product uuid.UUID, from, to time.Time, grants []gen.BillingProductAccess) error {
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
			baseSource := movedSourcePrefix + billing.EntitlementGrantID(g.ID).String()
			movedSource := baseSource
			exists, err := a.q.ProductAccessGrantSourceExists(ctx, gen.ProductAccessGrantSourceExistsParams{
				MerchantID: a.merchant, SourceID: movedSource,
			})
			if err != nil {
				return err
			}
			if exists {
				movedSource = baseSource + ":" + strconv.FormatInt(from.UTC().UnixMicro(), 10)
			}
			moved, created, err := a.Grant(ctx, GrantInput{Customer: customer, Product: product, Source: models.AccessSourceGrant, SourceID: movedSource,
				StartsAt: cursor, EndsAt: &end, Note: g.Note, Actor: actor, GrantReason: reason})
			if err != nil {
				return err
			}
			if !created {
				return fmt.Errorf("access: moved remainder %s already recorded", movedSource)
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

// PullGrantsBack shifts a contiguous chain of finite free grants back into
// [vacatedFrom, vacatedTo) after a paid window is revoked or retracted, then
// re-clears any remaining later live paid windows so grants split cleanly
// around still-live passes with no gaps or overlaps. The caller holds the
// access timeline lock.
func (a *Access) PullGrantsBack(ctx context.Context, customer, product uuid.UUID, vacatedFrom, vacatedTo time.Time) error {
	vacatedFrom, vacatedTo = vacatedFrom.UTC(), vacatedTo.UTC()
	if !vacatedTo.After(vacatedFrom) {
		return nil
	}
	now := a.now().UTC()
	purchases, err := a.q.ListLiveFinitePurchasesForTimeline(ctx, gen.ListLiveFinitePurchasesForTimelineParams{
		MerchantID: a.merchant, CustomerID: customer, ProductID: product,
	})
	if err != nil {
		return err
	}
	nonPurchases, err := a.q.ListLivePaidNonPurchaseWindowsForTimeline(ctx, gen.ListLivePaidNonPurchaseWindowsForTimelineParams{
		MerchantID: a.merchant, CustomerID: customer, ProductID: product, Now: now,
	})
	if err != nil {
		return err
	}
	paid := make([]paidSpan, 0, len(purchases)+len(nonPurchases))
	for _, p := range purchases {
		if p.EndsAt != nil && p.EndsAt.After(p.StartsAt) {
			paid = append(paid, paidSpan{start: p.StartsAt.UTC(), end: p.EndsAt.UTC()})
		}
	}
	for _, np := range nonPurchases {
		if np.EndsAt.After(np.StartsAt) {
			paid = append(paid, paidSpan{start: np.StartsAt.UTC(), end: np.EndsAt.UTC()})
		}
	}
	slices.SortFunc(paid, func(x, y paidSpan) int {
		if x.start.Before(y.start) {
			return -1
		}
		if x.start.After(y.start) {
			return 1
		}
		if x.end.Before(y.end) {
			return -1
		}
		if x.end.After(y.end) {
			return 1
		}
		return 0
	})

	grants, err := a.q.ListGrantWindowsEndingAfter(ctx, gen.ListGrantWindowsEndingAfterParams{
		MerchantID: a.merchant, CustomerID: customer, ProductID: product, At: vacatedFrom,
	})
	if err != nil {
		return err
	}
	grantSpans := make([]paidSpan, 0, len(grants))
	for _, g := range grants {
		if g.EndsAt != nil && g.EndsAt.After(g.StartsAt) {
			grantSpans = append(grantSpans, paidSpan{start: g.StartsAt.UTC(), end: g.EndsAt.UTC()})
		}
	}

	target, chainStart := pullBackRange(vacatedFrom, vacatedTo, paid, grantSpans)
	if !target.Before(chainStart) {
		return nil
	}

	expected := chainStart
	shift := chainStart.Sub(target)
	var changed []uuid.UUID
	for _, g := range grants {
		gStart := g.StartsAt.UTC()
		if gStart.Before(chainStart) {
			continue
		}
		if gStart.After(expected) {
			break
		}
		ids, err := a.q.MoveGrantWindow(ctx, gen.MoveGrantWindowParams{
			MerchantID: a.merchant, ID: g.ID, StartsAt: gStart.Add(-shift), Now: now,
		})
		if err != nil {
			return err
		}
		changed = append(changed, ids...)
		if g.EndsAt != nil && g.EndsAt.UTC().After(expected) {
			expected = g.EndsAt.UTC()
		}
	}
	if len(changed) == 0 {
		return nil
	}
	if err := servicelog.EndAccess(ctx, a.q, a.merchant, changed); err != nil {
		return err
	}
	for _, sp := range paid {
		if sp.start.Before(target) {
			continue
		}
		if err := a.MoveGrantsAfter(ctx, customer, product, sp.start, sp.end); err != nil {
			return err
		}
	}
	return nil
}

// pullBackRange computes the destination target and contiguous chain start for
// pulling moved grants back into [vacatedFrom, vacatedTo).
func pullBackRange(vacatedFrom, vacatedTo time.Time, paid, grants []paidSpan) (target, chainStart time.Time) {
	target = vacatedFrom
	for {
		advanced := false
		for _, sp := range paid {
			if !sp.start.After(target) && sp.end.After(target) {
				target = sp.end
				advanced = true
			}
		}
		for _, g := range grants {
			if !g.start.After(target) && g.end.After(target) {
				target = g.end
				advanced = true
			}
		}
		if !advanced {
			break
		}
	}
	chainStart = vacatedTo
	for {
		advanced := false
		for _, sp := range paid {
			if !sp.start.After(chainStart) && sp.end.After(chainStart) {
				chainStart = sp.end
				advanced = true
			}
		}
		if !advanced {
			break
		}
	}
	return target, chainStart
}

type vacatedSpan struct {
	customer uuid.UUID
	product  uuid.UUID
	from     time.Time
	to       time.Time
}

// vacatedSpansOf derives merged chronological [max(starts_at, now), ends_at)
// intervals per (customer, product) for payment windows that were retracted or
// revoked.
func vacatedSpansOf(rows []gen.BillingProductAccess, changed []uuid.UUID, now time.Time) []vacatedSpan {
	if len(rows) == 0 || len(changed) == 0 {
		return nil
	}
	changedSet := make(map[uuid.UUID]struct{}, len(changed))
	for _, id := range changed {
		changedSet[id] = struct{}{}
	}
	now = now.UTC()
	var spans []vacatedSpan
	for _, r := range rows {
		if r.EndsAt == nil {
			continue
		}
		if _, ok := changedSet[r.ID]; !ok {
			continue
		}
		from := r.StartsAt.UTC()
		if now.After(from) {
			from = now
		}
		to := r.EndsAt.UTC()
		if !to.After(from) {
			continue
		}
		if n := len(spans); n > 0 && spans[n-1].customer == r.CustomerID && spans[n-1].product == r.ProductID && !from.After(spans[n-1].to) {
			if to.After(spans[n-1].to) {
				spans[n-1].to = to
			}
			continue
		}
		spans = append(spans, vacatedSpan{customer: r.CustomerID, product: r.ProductID, from: from, to: to})
	}
	return spans
}

func lockVacatedTimelines(ctx context.Context, tx pgx.Tx, rows []gen.BillingProductAccess) error {
	if len(rows) == 0 {
		return nil
	}
	type timelineKey struct {
		customer uuid.UUID
		product  uuid.UUID
	}
	keys := make([]timelineKey, 0, len(rows))
	for _, r := range rows {
		keys = append(keys, timelineKey{customer: r.CustomerID, product: r.ProductID})
	}
	slices.SortFunc(keys, func(a, b timelineKey) int {
		if c := bytes.Compare(a.customer[:], b.customer[:]); c != 0 {
			return c
		}
		return bytes.Compare(a.product[:], b.product[:])
	})
	for _, k := range slices.Compact(keys) {
		if err := LockAccessTimeline(ctx, tx, k.customer.String(), k.product); err != nil {
			return err
		}
	}
	return nil
}

func pullBackVacatedGrants(ctx context.Context, access *Access, rows []gen.BillingProductAccess, changed []uuid.UUID, now time.Time) error {
	for _, sp := range vacatedSpansOf(rows, changed, now) {
		if err := access.PullGrantsBack(ctx, sp.customer, sp.product, sp.from, sp.to); err != nil {
			return err
		}
	}
	return nil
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
		// Fail closed: a recurring subscription window must never default to
		// indefinite (ends_at = nil) access.
		if end == nil || start != nil && !end.After(*start) {
			return nil, nil, false
		}
		return start, end, true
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

// AccessPeriodSpec carries the accepted access-window rules for a subscription
// or subscription item, shared between live grant writers and recomputation.
type AccessPeriodSpec struct {
	ProviderAccessDefault bool
	AccessDurationHours   *int
	CalendarAnchored      bool
	IsPrimary             bool
	CollectionPolicy      models.CollectionPolicy
	BillingIntervalMonths *int
	BillingIntervalHours  *int
}

// AccessEnd computes the accepted access window end for spec over
// [start, periodEnd). Provider-default and calendar-anchored (without explicit
// hourly duration) specs end at periodEnd; an explicit hourly duration runs
// from start (or periodEnd when start is unknown); otherwise access is
// indefinite (nil).
func AccessEnd(spec AccessPeriodSpec, start, periodEnd *time.Time) *time.Time {
	if spec.ProviderAccessDefault {
		return utcTimePtr(periodEnd)
	}
	if spec.AccessDurationHours == nil {
		if spec.CalendarAnchored {
			return utcTimePtr(periodEnd)
		}
		return nil
	}
	if start == nil {
		return utcTimePtr(periodEnd)
	}
	end := start.UTC().Add(time.Duration(*spec.AccessDurationHours) * time.Hour)
	return &end
}

// MatchesBillingPeriod reports whether spec's access window matches the
// subscription's billing period ending at end. Renewal grace applies only to
// continuous membership access matching its billing period.
func MatchesBillingPeriod(spec AccessPeriodSpec, start, currentPeriodEnd *time.Time, end time.Time) bool {
	if spec.ProviderAccessDefault {
		return currentPeriodEnd != nil && currentPeriodEnd.Equal(end)
	}
	if spec.AccessDurationHours == nil {
		if !spec.IsPrimary && spec.CalendarAnchored {
			return currentPeriodEnd != nil && currentPeriodEnd.Equal(end)
		}
		return false
	}
	if spec.IsPrimary && spec.CollectionPolicy != models.CollectionPolicyEngine && spec.BillingIntervalHours != nil {
		return *spec.AccessDurationHours == *spec.BillingIntervalHours
	}
	return start != nil && end.UTC().Sub(start.UTC()) == time.Duration(*spec.AccessDurationHours)*time.Hour
}

// PeriodSpan returns a subscription or item's period length: an explicit hourly
// access duration when set, else the recorded [start, end) span, else the
// billing cycle (calendar months counted back from end, or billing hours); zero
// when none is known.
func PeriodSpan(spec AccessPeriodSpec, start, end *time.Time) time.Duration {
	if !spec.ProviderAccessDefault && spec.AccessDurationHours != nil {
		return time.Duration(*spec.AccessDurationHours) * time.Hour
	}
	if start != nil && end != nil {
		return end.UTC().Sub(start.UTC())
	}
	if end != nil && spec.BillingIntervalMonths != nil && *spec.BillingIntervalMonths > 0 {
		e := end.UTC()
		return e.Sub(calendarutil.AddMonths(e, -*spec.BillingIntervalMonths))
	}
	if spec.BillingIntervalHours != nil && *spec.BillingIntervalHours > 0 {
		return time.Duration(*spec.BillingIntervalHours) * time.Hour
	}
	return 0
}
