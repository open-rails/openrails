package entitlements

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/notificationinbox"
)

// renewalSourcePrefix starts the source id of a grace a renewal wave granted.
const renewalSourcePrefix = "renewal:"

// RenewalSourceID keys the grace the wave sent under key grants customer.
func RenewalSourceID(key string, customer uuid.UUID) string {
	return renewalSourcePrefix + key + ":" + customer.String()
}

// ImportedPurchasePrefix starts the source id of the free grant a purchase
// declared in a billing book lands as (billingimport).
const ImportedPurchasePrefix = "import:purchase:"

// grantOriginatesFrom reports whether free grant g has reason and either starts
// with prefix directly or was split off (moved:<eg_id>) from an earlier grant
// of the same customer and product that originates from prefix.
func grantOriginatesFrom(ctx context.Context, q *gen.Queries, g gen.BillingProductAccess, reason models.GrantReason, prefix string) (bool, error) {
	var visited map[uuid.UUID]bool
	for models.DerefStr(g.GrantReason) == string(reason) {
		if strings.HasPrefix(g.SourceID, prefix) {
			return true, nil
		}
		source, moved := strings.CutPrefix(g.SourceID, movedSourcePrefix)
		if !moved {
			return false, nil
		}
		parentToken, _, _ := strings.Cut(source, ":")
		id, err := billing.ParseEntitlementGrantID(parentToken)
		if err != nil {
			return false, nil // a host's own key
		}
		if visited == nil {
			visited = map[uuid.UUID]bool{g.ID: true}
		}
		if visited[id.UUID()] {
			return false, nil
		}
		earlier, err := q.GetProductAccessRecord(ctx, gen.GetProductAccessRecordParams{MerchantID: g.MerchantID, ID: id.UUID()})
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if earlier.CustomerID != g.CustomerID || earlier.ProductID != g.ProductID || earlier.ID == g.ID || !earlier.StartsAt.Before(g.StartsAt) {
			return false, nil
		}
		visited[earlier.ID] = true
		g = earlier
	}
	return false, nil
}

// importedPurchase reports whether the free grant g is a purchase a billing
// book declared, or what a paid pass moved of one (moved:<the grant it was
// split off>): the customer paid for it.
func importedPurchase(ctx context.Context, q *gen.Queries, g gen.BillingProductAccess) (bool, error) {
	return grantOriginatesFrom(ctx, q, g, models.GrantReasonImport, ImportedPurchasePrefix)
}

// isMovedRenewalGrace reports whether g is a moved remainder split off a
// renewal wave's grace grant.
func isMovedRenewalGrace(ctx context.Context, q *gen.Queries, g gen.BillingProductAccess) (bool, error) {
	return grantOriginatesFrom(ctx, q, g, models.GrantReasonMigration, renewalSourcePrefix)
}

// RenewalStanding is what a customer holds of a product, as a renewal wave
// asks about it.
type RenewalStanding struct {
	// Paid: they paid for it, or for another product of its tier group.
	Paid bool
	// Staff: an unexpired staff grant covers it or its tier group.
	Staff bool
	// Grants are the product's own unexpired free grants, in start order.
	Grants []gen.BillingProductAccess
	// GraceIDs are moved renewal grace grant IDs verified by chain walk during
	// LoadRenewalStanding.
	GraceIDs map[uuid.UUID]bool
}

// LoadRenewalStanding reads customer's standing on product at now. Under the
// customer lock it is current.
func LoadRenewalStanding(ctx context.Context, q *gen.Queries, customer uuid.UUID, product gen.BillingProduct, now time.Time) (RenewalStanding, error) {
	var st RenewalStanding
	var err error
	if st.Paid, err = q.CustomerHasLivePaidProductOwnership(ctx, gen.CustomerHasLivePaidProductOwnershipParams{
		MerchantID: product.MerchantID, CustomerID: customer, ProductID: product.ID, TierGroup: product.TierGroup, Now: now,
	}); err != nil {
		return st, err
	}
	rows, err := q.ListUnexpiredGrantsForRenewal(ctx, gen.ListUnexpiredGrantsForRenewalParams{
		MerchantID: product.MerchantID, CustomerID: customer, ProductID: product.ID, TierGroup: product.TierGroup, Now: now,
	})
	if err != nil {
		return st, err
	}
	for _, g := range rows {
		st.Staff = st.Staff || models.DerefStr(g.GrantReason) == string(models.GrantReasonStaff)
		if !st.Paid {
			if st.Paid, err = importedPurchase(ctx, q, g); err != nil {
				return st, err
			}
		}
		if g.ProductID == product.ID {
			st.Grants = append(st.Grants, g)
			if models.DerefStr(g.GrantReason) == string(models.GrantReasonMigration) && strings.HasPrefix(g.SourceID, movedSourcePrefix) {
				movedGrace, err := isMovedRenewalGrace(ctx, q, g)
				if err != nil {
					return st, err
				}
				if movedGrace {
					if st.GraceIDs == nil {
						st.GraceIDs = make(map[uuid.UUID]bool)
					}
					st.GraceIDs[g.ID] = true
				}
			}
		}
	}
	return st, nil
}

// CoveredUntil is when the product's free grants, unbroken from now, end: nil
// when they never do; false when none is live.
func (st RenewalStanding) CoveredUntil(now time.Time) (*time.Time, bool) {
	end, live := now, false
	for _, g := range st.Grants {
		if g.StartsAt.After(end) {
			break
		}
		if g.EndsAt == nil {
			return nil, true
		}
		if g.EndsAt.After(end) {
			end, live = *g.EndsAt, true
		}
	}
	return &end, live
}

// isRenewalGrace reports whether g is a grace a wave granted directly, or a
// moved remainder whose chain LoadRenewalStanding traced back to one.
func (st RenewalStanding) isRenewalGrace(g gen.BillingProductAccess) bool {
	if models.DerefStr(g.GrantReason) != string(models.GrantReasonMigration) {
		return false
	}
	return strings.HasPrefix(g.SourceID, renewalSourcePrefix) || st.GraceIDs[g.ID]
}

// RenewalPlan is what a wave does to one customer's access to a product.
type RenewalPlan struct {
	Outcome billing.AccessRenewalOutcome
	// Deadline is when access ends: the wave's, or a later one an earlier
	// wave promised. Zero for a customer skipped.
	Deadline time.Time
	// Grant is the recorded grace that already ends at Deadline.
	Grant *uuid.UUID
	// Cut are the free grants that would outlast Deadline, which end now for
	// the grace.
	Cut []gen.BillingProductAccess
	// requested is the deadline the wave named; replaced are earlier waves'
	// shorter graces.
	requested time.Time
	replaced  []gen.BillingProductAccess
}

// PlanRenewal is what a wave ending access at deadline does to a customer of
// standing st: nothing to one who paid, whom staff granted access or who
// holds none, and never less than an earlier wave promised. recorded is the
// grace this wave's key already granted them, nil for none: it is not run
// twice.
func PlanRenewal(st RenewalStanding, recorded *gen.BillingProductAccess, deadline, now time.Time) (RenewalPlan, error) {
	if recorded != nil {
		if recorded.RequestedEndsAt == nil || !recorded.RequestedEndsAt.Equal(deadline) {
			return RenewalPlan{}, ErrIdempotencyKeyReused
		}
		if recorded.RevokedAt != nil {
			return RenewalPlan{}, ErrGrantedWindowRemoved
		}
		if recorded.DeletedAt != nil {
			superseded := false
			for _, g := range st.Grants {
				if st.isRenewalGrace(g) && g.EndsAt != nil && g.EndsAt.After(deadline) {
					superseded = true
					break
				}
			}
			if !superseded {
				return RenewalPlan{}, ErrGrantedWindowRemoved
			}
		} else if recorded.EndsAt != nil && !recorded.EndsAt.After(now) {
			covered := false
			for _, g := range st.Grants {
				if st.isRenewalGrace(g) && g.EndsAt != nil && !g.EndsAt.Before(deadline) {
					covered = true
					break
				}
			}
			if !covered {
				return RenewalPlan{}, ErrGrantedWindowRemoved
			}
		}
	}
	_, live := st.CoveredUntil(now)
	switch {
	case st.Paid:
		return RenewalPlan{Outcome: billing.AccessRenewalOutcomeSkippedPaid}, nil
	case st.Staff:
		return RenewalPlan{Outcome: billing.AccessRenewalOutcomeSkippedStaff}, nil
	case !live:
		return RenewalPlan{Outcome: billing.AccessRenewalOutcomeSkippedNoAccess}, nil
	}
	p := RenewalPlan{Outcome: billing.AccessRenewalOutcomeScheduled, Deadline: deadline, requested: deadline}
	for _, g := range st.Grants {
		if st.isRenewalGrace(g) && g.EndsAt != nil && g.EndsAt.After(p.Deadline) {
			p.Outcome, p.Deadline = billing.AccessRenewalOutcomeGraceKept, *g.EndsAt
		}
	}
	for _, g := range st.Grants {
		switch {
		case !st.isRenewalGrace(g):
			if recorded == nil && (g.EndsAt == nil || g.EndsAt.After(p.Deadline)) {
				p.Cut = append(p.Cut, g)
			}
		case g.EndsAt == nil:
		case g.EndsAt.Equal(p.Deadline) && !g.StartsAt.After(now):
			id := g.ID
			p.Grant = &id
		default:
			p.replaced = append(p.replaced, g)
		}
	}
	switch {
	case p.Outcome == billing.AccessRenewalOutcomeGraceKept && len(p.Cut) > 0:
		// Free time past the promise ends with it.
		p.Outcome = billing.AccessRenewalOutcomeScheduled
	case p.Outcome == billing.AccessRenewalOutcomeGraceKept:
		p.replaced = nil
	case recorded != nil:
		if p.Grant == nil {
			p.Grant = &recorded.ID
		}
		p.replaced = nil
	}
	return p, nil
}

// PlanRenewalFor is PlanRenewal of customer's recorded standing; sourceID is
// the wave's grace key, "" for a preview without one.
func PlanRenewalFor(ctx context.Context, q *gen.Queries, customer uuid.UUID, product gen.BillingProduct, deadline time.Time, sourceID string, now time.Time) (RenewalPlan, error) {
	st, err := LoadRenewalStanding(ctx, q, customer, product, now)
	if err != nil {
		return RenewalPlan{}, err
	}
	var recorded *gen.BillingProductAccess
	if sourceID != "" {
		row, err := q.GetRenewalGrant(ctx, gen.GetRenewalGrantParams{MerchantID: product.MerchantID, CustomerID: customer, ProductID: product.ID, SourceID: sourceID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return RenewalPlan{}, err
		}
		if err == nil {
			recorded = &row
		}
	}
	return PlanRenewal(st, recorded, deadline, now)
}

// ApplyRenewal carries out p, a scheduled plan: the grants it cuts and the
// graces it replaces end now, their recorded terms kept, and one grace covers
// [now, p.Deadline). Ended and replaced by a grant of its own, a comp is
// neither moved after what the customer buys next nor in its way. The caller
// holds LockAccessTimeline of the customer and product. It returns the grace
// and whether anything changed.
func ApplyRenewal(ctx context.Context, q *gen.Queries, customer uuid.UUID, product gen.BillingProduct, p RenewalPlan, sourceID, actor string, note *string, now time.Time) (uuid.UUID, bool, error) {
	access := NewAccess(q, product.MerchantID, func() time.Time { return now })
	changed := false
	for _, g := range append(append([]gen.BillingProductAccess(nil), p.Cut...), p.replaced...) {
		ended, err := access.Bound(ctx, g.ID, now)
		if err != nil {
			return uuid.Nil, false, err
		}
		changed = changed || ended
	}
	if p.Grant != nil {
		return *p.Grant, changed, nil
	}
	row, created, err := access.Grant(ctx, GrantInput{
		Customer: customer, Product: product.ID, Source: models.AccessSourceGrant, SourceID: sourceID,
		StartsAt: now, EndsAt: &p.Deadline, RequestedEndsAt: &p.requested,
		Actor: actor, GrantReason: models.GrantReasonMigration, Note: note,
	})
	return row.ID, changed || created, err
}

// ResolveOutlastedRenewals withdraws the access-renewal notices of customers
// whose access now runs past the deadline they show, or who paid since.
func ResolveOutlastedRenewals(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, now time.Time) error {
	if len(customers) == 0 {
		return nil
	}
	ids := make([]string, len(customers))
	for i, id := range customers {
		ids[i] = id.String()
	}
	open, err := q.ListOpenAccessRenewalNotices(ctx, gen.ListOpenAccessRenewalNoticesParams{MerchantID: merchantID, CustomerIds: ids})
	if err != nil {
		return err
	}
	for _, n := range open {
		productID, err := billing.ParseProductID(n.ProductID)
		if err != nil {
			return err
		}
		product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: merchantID, ID: productID.UUID()})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		st, err := LoadRenewalStanding(ctx, q, n.CustomerID, product, now)
		if err != nil {
			return err
		}
		end, live := st.CoveredUntil(now)
		if !st.Paid && (!live || end != nil && !end.After(n.EndsAt)) {
			continue
		}
		if err := notificationinbox.ResolveAccessRenewal(ctx, q, n.CustomerID, now, product.ID); err != nil {
			return err
		}
	}
	return nil
}
