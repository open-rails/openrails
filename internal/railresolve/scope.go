package railresolve

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/rails"
)

// ScopeResolver resolves rail-agnostic merchant PSP scopes and scoped secrets
// at decision time. Nothing is cached, so rotated credentials take effect on
// the next call. MerchantsFn is late-bound.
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

// Secret loads one scoped secret honouring the PSP row's rotation floor.
// found=false with nil err = genuinely absent.
func (r *ScopeResolver) Secret(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope, key string) (string, bool, error) {
	svc := r.merchants()
	if svc == nil || svc.Secrets() == nil {
		return "", false, nil
	}
	ref, err := scope.SecretRef(key)
	if err != nil {
		return "", false, err
	}
	sec, err := merchants.ReadSecretRef(ctx, svc.Secrets(), mid, ref)
	if errors.Is(err, merchants.ErrSecretNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	value := strings.TrimSpace(sec.Value)
	if value == "" {
		return "", false, nil
	}
	return value, true, nil
}

// RequireSecret is Secret plus the fail-closed contract: a declared account
// with a missing secret is held (*psphold.Held), an unreadable one errors,
// never a boot fallback.
func (r *ScopeResolver) RequireSecret(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope, key string) (string, error) {
	value, found, err := r.Secret(ctx, mid, scope, key)
	name, _ := merchants.PSPSecretName(scope.Rail, scope.Environment, scope.AccountID, key)
	if err != nil {
		return "", fmt.Errorf("merchant %s rail %s: secret %s backend failed: %w", mid.String(), scope.Rail, name, err)
	}
	if !found && !scope.Declared {
		return "", fmt.Errorf("merchant %s: %w", mid.String(), scope.ErrUndeclared())
	}
	if !found {
		// A declared account never falls back to boot rails.
		return "", psphold.Missing(mid.UUID(), scope.ID, scope.Key, scope.Rail, name)
	}
	return value, nil
}
