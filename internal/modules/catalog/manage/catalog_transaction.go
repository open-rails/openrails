package manage

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// catalogMutation serializes catalog changes per merchant. Nested writes share
// one local transaction and cannot commit early. Catalog history shares the transaction.
func catalogMutation[T any](ctx context.Context, s *Service, fn func(context.Context, *Service) (T, error)) (out T, err error) {
	return catalogLocked(ctx, s, true, fn)
}

// catalogReadLocked reads under the catalog lock without writing.
func catalogReadLocked[T any](ctx context.Context, s *Service, fn func(context.Context, *Service) (T, error)) (out T, err error) {
	return catalogLocked(ctx, s, false, fn)
}

func catalogLocked[T any](ctx context.Context, s *Service, writes bool, fn func(context.Context, *Service) (T, error)) (out T, err error) {
	if s == nil || s.rt.DB == nil {
		return out, fmt.Errorf("catalog service not initialized")
	}
	if s.catalog.writeLocked {
		return fn(ctx, s)
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return out, err
	}
	var committedWork []func(context.Context, *Service)
	var changed bool
	err = s.catalogDatabase().MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		admission, _ := ctx.Value(catalogAdmissionKey{}).(*catalogAdmission)
		if writes && admission != nil && admission.action != nil {
			locked, err := q.LockDestructiveAction(ctx, gen.LockDestructiveActionParams{MerchantID: mid.UUID(), ID: admission.action.ID})
			if err != nil {
				return err
			}
			if locked.State == string(destructive.StateNoEffect) {
				return destructive.ErrActionFinal
			}
			if locked.State == string(destructive.StateSucceeded) {
				admission.finished = true
			}
		}
		lock, err := q.LockCatalogRevision(ctx, mid.UUID())
		if err != nil {
			return err
		}
		// A settings edit removing a unit takes it too: neither sees the other
		// half done.
		if err := q.LockCatalogKey(ctx, ledger.UnitsLock(mid.UUID())); err != nil {
			return err
		}
		scoped := *s
		scoped.catalog.tx = s.catalogDatabase().NewWithPgxTx(tx)
		scoped.catalog.writeLocked = true
		scoped.catalog.committedWork = &committedWork
		scoped.catalog.source = billing.CatalogSource(lock.CatalogSource)
		if writes {
			if err := scoped.refuseOtherWriter(); err != nil {
				return err
			}
		} else {
			var callErr error
			out, callErr = fn(ctx, &scoped)
			return callErr
		}
		overlaps, err := readCatalogOverlaps(ctx, q, mid.UUID(), true)
		if err != nil {
			return err
		}
		if scoped.catalog.before, err = scoped.catalogState(ctx, q, mid.UUID()); err != nil {
			return err
		}
		if admission != nil && !sameCatalogTargets(admission, scoped.catalog.before) {
			return errCatalogSnapshotMoved
		}
		var callErr error
		if out, callErr = fn(ctx, &scoped); callErr != nil {
			return callErr
		}
		after, err := scoped.catalogState(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		affected := substantiveCatalogTargets(scoped.catalog.before, after)
		if admission != nil && admission.finished && len(affected) > 0 {
			return destructive.ErrActionFinal
		}
		for _, object := range affected {
			if admission == nil {
				return fmt.Errorf("catalog target %s has no destructive admission", object)
			}
			if !admission.targets[object] {
				// The catalog moved after planning; plan and admit again.
				return errCatalogSnapshotMoved
			}
		}
		diff := diffCatalogState(scoped.catalog.before, after)
		var revisions map[catalogObject]int64
		if !scoped.catalog.applying {
			if revisions, err = stepUnmovedRevisions(ctx, q, mid.UUID(), scoped.catalog.before, after, diff); err != nil {
				return err
			}
		}
		if err := scoped.recordCatalogHistory(ctx, q, mid.UUID(), after, revisions); err != nil {
			return err
		}
		if err := overlaps.refuseNew(ctx, q, mid.UUID()); err != nil {
			return err
		}
		if admission != nil && admission.action != nil {
			outcome := destructive.OutcomeSucceeded
			if len(affected) == 0 {
				outcome = destructive.OutcomeNoEffect
			}
			if err := s.rt.DestructiveAdmissions.FinishTx(ctx, tx, mid.UUID(), admission.action.ID, outcome, ""); err != nil {
				return err
			}
		}
		changed = len(diff.changed) > 0 || len(diff.gone) > 0
		return nil
	})
	if err == nil {
		if writes && changed {
			s.InvalidatePublicPricing(mid)
			if s.rt.MerchantChanged != nil {
				s.rt.MerchantChanged(mid)
			}
		}
		if admission, _ := ctx.Value(catalogAdmissionKey{}).(*catalogAdmission); admission != nil {
			admission.finished = true
		}
		for _, work := range committedWork {
			work(ctx, s)
		}
	}
	return out, err
}

// catalogOverlaps are what a catalog change must not add to: recurring
// products granting one entitlement outside a shared tier group, which a
// customer could pay for twice, and, read only over a whole change, metered
// prices on one meter a customer could hold two of at once. A document's
// objects write one by one, so a tier group renamed or ranks swapped pass
// through states that overlap: only the state it leaves counts.
type catalogOverlaps struct {
	benefits []gen.ListRecurringBenefitOverlapsRow
	metered  []gen.ListMeteredPriceOverlapsRow
	whole    bool
}

func readCatalogOverlaps(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, whole bool) (catalogOverlaps, error) {
	out := catalogOverlaps{whole: whole}
	var err error
	if out.benefits, err = q.ListRecurringBenefitOverlaps(ctx, merchantID); err != nil || !whole {
		return out, err
	}
	out.metered, err = q.ListMeteredPriceOverlaps(ctx, merchantID)
	return out, err
}

// refuseNew refuses an overlap the change created. An overlap the catalog
// already held does not block unrelated edits.
func (before catalogOverlaps) refuseNew(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) error {
	after, err := readCatalogOverlaps(ctx, q, merchantID, before.whole)
	if err != nil {
		return err
	}
	if o, ok := added(before.benefits, after.benefits); ok {
		return apperr.New(http.StatusConflict, billing.CodeCatalogBenefitOverlap, fmt.Sprintf("products %q and %q both grant %q on a recurring price; put them in one tier group so a customer cannot pay for it twice", o.FirstProduct, o.SecondProduct, o.Entitlement))
	}
	if o, ok := added(before.metered, after.metered); ok {
		return apperr.New(http.StatusConflict, billing.CodeMeteredPriceOverlap, fmt.Sprintf("products %q and %q both price meter %q and a customer could hold both; put the plans that price a meter in one tier group at different tier ranks, with at most one product outside a tier group pricing it", o.FirstProduct, o.SecondProduct, o.MeterKey))
	}
	return nil
}

// added is the first of after not in before.
func added[T comparable](before, after []T) (T, bool) {
	for _, o := range after {
		if !slices.Contains(before, o) {
			return o, true
		}
	}
	var none T
	return none, false
}
