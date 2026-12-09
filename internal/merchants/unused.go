package merchants

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

// Unused merchant cleanup lets a hosted product delete merchants that signed
// up and never used OpenRails. Core owns only safety: identity binding,
// reserved names, the activity facts and the permission group deletion that
// follows any merchant deletion. When and why to delete (notices, cadence) is
// host policy.

const maxUnusedMerchantPage = 500

// GroupDeleter deletes a deleted merchant's permission group in tx, returning
// nil when the group is already gone so a retry converges.
type GroupDeleter func(ctx context.Context, tx pgx.Tx, groupID string) error

// ListUnused returns one page of live, group-bound, unreserved merchants
// created before req.CreatedBefore that never used OpenRails.
func (s *Service) ListUnused(ctx context.Context, req billing.UnusedMerchantListParams, reservedSlugs []string) (billing.UnusedMerchantPage, error) {
	var page billing.UnusedMerchantPage
	if s == nil || s.pool == nil {
		return page, errors.New("merchants: unused merchants require a DB pool")
	}
	if req.CreatedBefore.IsZero() {
		return page, errors.New("merchants: unused merchants require a creation cutoff")
	}
	if req.Limit <= 0 || req.Limit > maxUnusedMerchantPage {
		return page, fmt.Errorf("merchants: unused merchant limit %d outside 1..%d", req.Limit, maxUnusedMerchantPage)
	}
	after := billing.UnusedMerchantCursor{}
	if req.After != nil {
		after = *req.After
	}
	rows, err := gen.New(s.pool).ListUnusedMerchants(ctx, gen.ListUnusedMerchantsParams{
		CreatedBefore:  &req.CreatedBefore,
		ReservedSlugs:  normalizeReserved(reservedSlugs),
		AfterCreatedAt: after.CreatedAt,
		AfterID:        after.MerchantID.UUID(),
		PageLimit:      int64(req.Limit),
	})
	if err != nil {
		return page, fmt.Errorf("merchants: list unused merchants: %w", err)
	}
	for _, row := range rows {
		page.Merchants = append(page.Merchants, billing.UnusedMerchant{
			MerchantID: billing.MerchantID(row.ID), Slug: row.Slug, GroupID: row.GroupID, CreatedAt: row.CreatedAt,
		})
	}
	if len(rows) == req.Limit {
		last := page.Merchants[len(page.Merchants)-1]
		page.Next = &billing.UnusedMerchantCursor{CreatedAt: last.CreatedAt, MerchantID: last.MerchantID}
	}
	return page, nil
}

// DeleteUnused deletes a never-used merchant bound to groupID, then its
// permission group. The merchant row lock holds back activity inserts (every
// one references it), so the activity check and the deletion commit together.
// A group deletion that fails returns Deleted with
// billing.ErrMerchantGroupDeletionPending; CompletePendingGroupDeletions
// retries it.
func (s *Service) DeleteUnused(ctx context.Context, mid billing.MerchantID, groupID string, reservedSlugs []string, deleteGroup GroupDeleter) (billing.UnusedMerchantDeletion, error) {
	var res billing.UnusedMerchantDeletion
	if s == nil || s.pool == nil {
		return res, errors.New("merchants: deleting an unused merchant requires a DB pool")
	}
	groupID = strings.TrimSpace(groupID)
	if mid.IsZero() || groupID == "" {
		return res, errors.New("merchants: deleting an unused merchant requires a merchant and its expected group")
	}
	if deleteGroup == nil {
		return res, errors.New("merchants: deleting an unused merchant requires a group deleter")
	}
	reserved := normalizeReserved(reservedSlugs)
	var (
		twinID      billing.MerchantID
		twinDeleted bool
		twinGroupID string
	)
	err := s.pool.MerchantTx(ctx, mid, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		state, err := q.LockMerchantDeletionState(ctx, mid.UUID())
		if errors.Is(err, pgx.ErrNoRows) {
			res.Refusal = billing.UnusedMerchantRefusedNotLive
			return nil
		}
		if err != nil {
			return err
		}
		switch {
		case !state.Live:
			res.Refusal = billing.UnusedMerchantRefusedNotLive
			return nil
		case state.PermissionGroupID == nil || *state.PermissionGroupID != groupID:
			res.Refusal = billing.UnusedMerchantRefusedGroupMismatch
			return nil
		case containsSlug(reserved, state.Slug):
			res.Refusal = billing.UnusedMerchantRefusedReserved
			return nil
		}
		id := mid.UUID()
		envRow, err := q.GetMerchantEnvironment(ctx, id)
		if err != nil {
			return err
		}
		var (
			pairedID    *billing.MerchantID
			twinState   gen.LockMerchantDeletionStateRow
			twinPresent bool
		)
		if envRow.Environment == string(billing.MerchantEnvironmentLive) {
			if pairedID = pairedMerchantID(envRow.PairedMerchantID); pairedID != nil {
				// Lock the paired test row before checking activity so no concurrent
				// test-book write can slip in between the check and the atomic soft-delete.
				twinState, err = q.LockMerchantDeletionState(ctx, pairedID.UUID())
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				twinPresent = err == nil
			}
		}
		unused, err := q.ListUnusedMerchants(ctx, gen.ListUnusedMerchantsParams{ReservedSlugs: reserved, MerchantID: &id, PageLimit: 1})
		if err != nil {
			return err
		}
		if len(unused) == 0 {
			res.Refusal = billing.UnusedMerchantRefusedUsed
			return nil
		}
		if _, err := q.SoftDeletePlatformMerchant(ctx, id); err != nil {
			return err
		}
		if pairedID != nil && twinPresent && twinState.Live {
			if _, err := q.SoftDeletePlatformMerchant(ctx, pairedID.UUID()); err != nil {
				return err
			}
			twinID = *pairedID
			twinDeleted = true
			if twinState.PermissionGroupID != nil {
				twinGroupID = strings.TrimSpace(*twinState.PermissionGroupID)
			}
		}
		res.Deleted = true
		return nil
	})
	if err != nil {
		return billing.UnusedMerchantDeletion{}, fmt.Errorf("merchants: delete unused %s: %w", mid, err)
	}
	if !res.Deleted {
		return res, nil
	}
	s.changed(mid)
	if err := s.retired(ctx, mid); err != nil {
		return res, err
	}
	if twinDeleted {
		s.changed(twinID)
		if err := s.retired(ctx, twinID); err != nil {
			return res, err
		}
	}
	errLive := s.deletePermissionGroup(ctx, mid, groupID, deleteGroup)
	var errTwin error
	if twinDeleted && twinGroupID != "" {
		errTwin = s.deletePermissionGroup(ctx, twinID, twinGroupID, deleteGroup)
	}
	return res, errors.Join(errLive, errTwin)
}

// CompletePendingGroupDeletions deletes the permission groups of up to limit
// deleted merchants whose group is still present, longest deleted first, and
// reports how many it deleted. A merchant restored meanwhile keeps its group.
func (s *Service) CompletePendingGroupDeletions(ctx context.Context, limit int, deleteGroup GroupDeleter) (int, error) {
	if s == nil || s.pool == nil {
		return 0, errors.New("merchants: group deletion requires a DB pool")
	}
	if deleteGroup == nil {
		return 0, errors.New("merchants: group deletion requires a group deleter")
	}
	if limit <= 0 || limit > maxUnusedMerchantPage {
		return 0, fmt.Errorf("merchants: group deletion limit %d outside 1..%d", limit, maxUnusedMerchantPage)
	}
	items, err := gen.New(s.pool).ListPendingGroupDeletions(ctx, int64(limit))
	if err != nil {
		return 0, err
	}
	var errs []error
	completed := 0
	for _, item := range items {
		if err := s.deletePermissionGroup(ctx, billing.MerchantID(item.ID), item.GroupID, deleteGroup); err != nil {
			errs = append(errs, err)
			continue
		}
		completed++
	}
	return completed, errors.Join(errs...)
}

// deletePermissionGroup deletes a deleted merchant's group and records it in
// one transaction, under the merchant's row lock: a restore waits for it and
// then finds the group gone, or runs first and keeps it.
func (s *Service) deletePermissionGroup(ctx context.Context, mid billing.MerchantID, groupID string, deleteGroup GroupDeleter) error {
	err := s.pool.MerchantTx(ctx, mid, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.LockPendingGroupDeletion(ctx, gen.LockPendingGroupDeletionParams{ID: mid.UUID(), GroupID: groupID}); errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		if err := deleteGroup(ctx, tx, groupID); err != nil {
			return err
		}
		return q.MarkPermissionGroupDeleted(ctx, gen.MarkPermissionGroupDeletedParams{ID: mid.UUID(), GroupID: groupID})
	})
	if err != nil {
		return fmt.Errorf("%w: merchant %s group %s: %w", billing.ErrMerchantGroupDeletionPending, mid, groupID, err)
	}
	return nil
}

func normalizeReserved(slugs []string) []string {
	reserved := billing.ReservedMerchantSlugs()
	out := make([]string, 0, len(reserved)+len(slugs))
	for _, slug := range append(reserved, slugs...) {
		if slug = billing.NormalizeMerchantSlug(slug); slug != "" && !containsSlug(out, slug) {
			out = append(out, slug)
		}
	}
	return out
}

func containsSlug(slugs []string, slug string) bool {
	for _, candidate := range slugs {
		if candidate == slug {
			return true
		}
	}
	return false
}
