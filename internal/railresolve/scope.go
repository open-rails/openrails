package railresolve

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/rails"
)

// ScopeResolver resolves rail-agnostic merchant PSP scopes at decision time.
// Nothing is cached, so rotated credentials take effect on the next call.
// MerchantsFn is late-bound.
type ScopeResolver struct {
	DB          *db.DB
	MerchantsFn func() *merchants.Service
}

func (r *ScopeResolver) merchants() *merchants.Service {
	if r == nil || r.MerchantsFn == nil {
		return nil
	}
	return r.MerchantsFn()
}

// ResolveScope picks the active account a write settles through: the stamped
// provenance account when present, else the active pull scope. Archived PSPs
// are historical-only and refused with ErrPSPArchived.
func (r *ScopeResolver) ResolveScope(ctx context.Context, mid billing.MerchantID, rail string, stamped *uuid.UUID) (merchants.PSPScope, bool, error) {
	svc := r.merchants()
	if svc == nil || r.DB == nil {
		return merchants.PSPScope{}, false, nil
	}
	if stamped != nil {
		scope, found, err := svc.PSPScopeByID(ctx, mid, *stamped)
		if err != nil {
			return merchants.PSPScope{}, false, fmt.Errorf("load stamped PSP: %w", err)
		}
		if !found {
			return merchants.PSPScope{}, false, errors.New("stamped provider account is unavailable for this merchant")
		}
		if !rails.SameRail(models.Rail(scope.Rail), models.Rail(rail)) {
			return merchants.PSPScope{}, false, fmt.Errorf("stamped PSP %s is on rail %s, not %s", scope.ID, scope.Rail, rail)
		}
		if scope.Archived {
			return merchants.PSPScope{}, false, fmt.Errorf("stamped PSP %s (%s): %w: %w", scope.ID, scope.Rail, ErrPSPArchived, ErrRailNotArmed)
		}
		return scope, true, nil
	}
	return svc.PullPSPScope(ctx, mid, rail)
}
