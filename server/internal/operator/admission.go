package operator

// A hosted product's merchant creation cost gate, from OpenRails' own state:
// past a free allowance of owned merchants, a vaulted payment method on file
// (no charge). The control plane checks the verified email before it and
// any lock, and holds the creator's lock across it and the creation.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/server/internal/controlplane"
)

// MerchantCreationPolicy parameterizes MerchantCreationAdmission.
type MerchantCreationPolicy struct {
	// FreeAllowance is how many merchant groups a user may OWN before the
	// vault gate applies (1-2 is the intended range). Must be positive.
	FreeAllowance int
	// HasVaultedPaymentMethod answers whether the user has a usable vaulted
	// payment method on file (no charge involved). Hosts whose vault is the
	// platform merchant's own openrails book can use
	// SubjectHasVaultedPaymentMethod. nil = nothing unlocks creation beyond
	// the allowance (fail closed).
	HasVaultedPaymentMethod func(ctx context.Context, subjectUserID string) (bool, error)
}

// MerchantCreationAdmission builds MerchantCreationConfig.Admission.
// controlPlane is called per check (the predicate is built before the control
// plane). Every unanswerable question refuses. A name the user already owns is
// an idempotent repair and skips the allowance and vault checks; the allowance
// counts live merchants the user owns.
func MerchantCreationAdmission(logger *slog.Logger, controlPlane func() *controlplane.ControlPlane, policy MerchantCreationPolicy) (func(ctx context.Context, instanceSlug, ownerUserID string) error, error) {
	if controlPlane == nil {
		return nil, errors.New("merchant creation admission: control plane is required")
	}
	if policy.FreeAllowance <= 0 {
		return nil, fmt.Errorf("merchant creation admission: FreeAllowance must be positive, got %d", policy.FreeAllowance)
	}
	return func(ctx context.Context, instanceSlug, ownerUserID string) error {
		cp := controlPlane()
		if cp == nil || cp.Core() == nil {
			return errors.New("control plane unavailable")
		}
		ownerUserID = strings.TrimSpace(ownerUserID)
		ownedGroups, err := cp.OwnedMerchantGroups(ctx, ownerUserID)
		if err != nil {
			return fmt.Errorf("list user's merchant memberships: %w", err)
		}
		directory, err := merchants.NewDirectoryService(logger, cp.Pool())
		if err != nil {
			return err
		}
		claimed, err := directory.GetBySlug(ctx, instanceSlug)
		switch {
		case err == nil:
			if slices.Contains(ownedGroups, claimed.PermissionGroupID) {
				return nil
			}
		case !errors.Is(err, billing.ErrMerchantNotFound):
			return fmt.Errorf("resolve claimed merchant: %w", err)
		}
		owned, err := directory.ListByGroups(ctx, ownedGroups)
		if err != nil {
			return fmt.Errorf("list user's merchants: %w", err)
		}
		if countOwnedLogicalMerchants(owned) < policy.FreeAllowance {
			return nil
		}
		if policy.HasVaultedPaymentMethod == nil {
			return fmt.Errorf("%w (allowance %d reached)", billing.ErrMerchantCreationPaymentMethodRequired, policy.FreeAllowance)
		}
		ok, err := policy.HasVaultedPaymentMethod(ctx, ownerUserID)
		if err != nil {
			return fmt.Errorf("vaulted payment method check: %w", err)
		}
		if !ok {
			return fmt.Errorf("%w (allowance %d reached)", billing.ErrMerchantCreationPaymentMethodRequired, policy.FreeAllowance)
		}
		return nil
	}, nil
}

// SubjectHasVaultedPaymentMethod reports whether subjectUserID has an
// un-parked vaulted payment method on file with vaultMerchant (for a hosted
// product: its PLATFORM merchant — the book that treats hosted merchants'
// owners as customers). Runs under MerchantTx for vaultMerchant.
func SubjectHasVaultedPaymentMethod(ctx context.Context, cp *controlplane.ControlPlane, vaultMerchant billing.MerchantID, subjectUserID string) (bool, error) {
	subjectUserID = strings.TrimSpace(subjectUserID)
	if vaultMerchant.IsZero() || subjectUserID == "" {
		return false, errors.New("vault merchant and subject are required")
	}
	subjectID, err := uuid.Parse(subjectUserID)
	if err != nil {
		return false, fmt.Errorf("subject must be a UUID: %w", err)
	}
	var vaulted bool
	err = cp.Pool().MerchantTx(ctx, vaultMerchant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		vaulted, err = gen.New(tx).CustomerHasVaultedPaymentMethod(ctx, gen.CustomerHasVaultedPaymentMethodParams{MerchantID: vaultMerchant.UUID(), CustomerID: subjectID})
		return err
	})
	return vaulted, err
}

// countOwnedLogicalMerchants counts distinct logical merchants owned by a user,
// avoiding double-counting a paired test book beside its owned live twin.
func countOwnedLogicalMerchants(owned []merchants.DirectoryRef) int {
	liveIDs := make(map[billing.MerchantID]struct{}, len(owned))
	count := 0
	for _, m := range owned {
		if m.Environment != billing.MerchantEnvironmentTest {
			liveIDs[m.ID] = struct{}{}
			count++
		}
	}
	for _, m := range owned {
		if m.Environment != billing.MerchantEnvironmentTest {
			continue
		}
		if m.PairedMerchantID != nil {
			if _, hasLive := liveIDs[*m.PairedMerchantID]; hasLive {
				continue
			}
		}
		count++
	}
	return count
}
