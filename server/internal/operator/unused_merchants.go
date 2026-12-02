package operator

// Unused merchant cleanup host seam. Core supplies the activity facts and the
// safe deletion; a hosted product owns the policy (notices, cadence) and its
// state. These are privileged host operations: callers authorize and audit
// their use.

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/iam"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/server/internal/controlplane"
)

// ListUnusedMerchants pages live, group-bound merchants created before
// req.CreatedBefore that never used OpenRails, excluding the deployment's
// reserved names.
func ListUnusedMerchants(ctx context.Context, cp *controlplane.ControlPlane, req billing.UnusedMerchantListParams) (billing.UnusedMerchantPage, error) {
	dir, err := merchantDirectory(cp)
	if err != nil {
		return billing.UnusedMerchantPage{}, err
	}
	return dir.ListUnused(ctx, req, cp.ReservedMerchantSlugs())
}

// DeleteUnusedMerchant deletes a live, unreserved merchant that never used
// OpenRails and is still bound to groupID, then exactly that AuthKit group.
// Refusals are reported in the result, not as errors.
func DeleteUnusedMerchant(ctx context.Context, cp *controlplane.ControlPlane, merchantID billing.MerchantID, groupID string) (billing.UnusedMerchantDeletion, error) {
	dir, err := merchantDirectory(cp)
	if err != nil {
		return billing.UnusedMerchantDeletion{}, err
	}
	return dir.DeleteUnused(ctx, merchantID, groupID, cp.ReservedMerchantSlugs(), groupDeleter(cp))
}

// CompletePendingGroupDeletions deletes the AuthKit groups of up to limit
// deleted merchants whose group is still present.
func CompletePendingGroupDeletions(ctx context.Context, cp *controlplane.ControlPlane, limit int) (int, error) {
	dir, err := merchantDirectory(cp)
	if err != nil {
		return 0, err
	}
	return dir.CompletePendingGroupDeletions(ctx, limit, groupDeleter(cp))
}

func merchantDirectory(cp *controlplane.ControlPlane) (*merchants.Service, error) {
	return merchants.NewDirectoryService(cp.Log, cp.Pool())
}

// groupDeleter deletes a deleted merchant's group in the transaction that
// records it; one already gone is deleted.
func groupDeleter(cp *controlplane.ControlPlane) merchants.GroupDeleter {
	core := cp.Core()
	return func(ctx context.Context, tx pgx.Tx, groupID string) error {
		if core == nil {
			return controlplane.ErrNoControlPlane
		}
		if err := core.DeleteGroup(ctx, iam.GroupByID(groupID), authkit.InTx(tx)); err != nil && !errors.Is(err, iam.ErrGroupNotFound) {
			return err
		}
		return nil
	}
}
