package controlplane

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/iam"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchants"
)

// createMerchantGroup creates merchant mid's AuthKit group, keyed by mid and
// owned by ownerUserID when set, inside tx. It is idempotent: the group of a
// merchant that already has one is returned unchanged.
func (c *ControlPlane) createMerchantGroup(ctx context.Context, tx pgx.Tx, mid billing.MerchantID, ownerUserID string) (iam.GroupRef, error) {
	g := iam.NewGroup{ID: mid.String(), Persona: MerchantType}
	if owner := strings.TrimSpace(ownerUserID); owner != "" {
		s := iam.UserSubject(owner)
		g.Owner = &s
	}
	group, err := c.client.CreateGroup(ctx, g, authkit.InTx(tx))
	if err != nil {
		return iam.GroupRef{}, fmt.Errorf("controlplane: create merchant group for %s: %w", mid, err)
	}
	return iam.GroupByID(group.ID), nil
}

// CreateMerchant claims name for a new merchant bound to a new AuthKit group,
// owned by ownerUserID when set. The group, prepare's AuthKit writes (done
// with authkit.InTx(tx)) and the merchant row commit together: a name that
// cannot be claimed (ErrMerchantNameTaken) leaves nothing behind.
func (c *ControlPlane) CreateMerchant(ctx context.Context, name, ownerUserID string, prepare func(context.Context, pgx.Tx, iam.GroupRef) error) (*merchants.Merchant, error) {
	return c.createMerchant(ctx, name, ownerUserID, prepare, false)
}

// CreateManifestMerchant is CreateMerchant for the standalone merchant
// manifest: ownerless, and recorded as the manifest's in the same transaction,
// so no crash leaves a manifest merchant the manifest would not bind.
func (c *ControlPlane) CreateManifestMerchant(ctx context.Context, name string, prepare func(context.Context, pgx.Tx, iam.GroupRef) error) (*merchants.Merchant, error) {
	return c.createMerchant(ctx, name, "", prepare, true)
}

func (c *ControlPlane) createMerchant(ctx context.Context, name, ownerUserID string, prepare func(context.Context, pgx.Tx, iam.GroupRef) error, manifest bool) (*merchants.Merchant, error) {
	if c.Core() == nil {
		return nil, ErrNoControlPlane
	}
	directory, err := c.directory()
	if err != nil {
		return nil, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return nil, err
	}
	mid := billing.MerchantID(id)
	return directory.Provision(ctx, merchants.ProvisionRequest{ID: mid, Slug: name, PermissionGroupID: mid.String(), ManifestBound: manifest}, func(ctx context.Context, tx pgx.Tx) error {
		group, err := c.createMerchantGroup(ctx, tx, mid, ownerUserID)
		if err != nil || prepare == nil {
			return err
		}
		return prepare(ctx, tx, group)
	})
}

// ProvisionMerchant returns the live merchant a name resolves to, or creates
// one bound to a new AuthKit group owned by ownerUserID. created reports
// whether this call claimed the name.
func (c *ControlPlane) ProvisionMerchant(ctx context.Context, name, ownerUserID string) (*merchants.Merchant, bool, error) {
	directory, err := c.directory()
	if err != nil {
		return nil, false, err
	}
	m, err := directory.GetBySlug(ctx, name)
	if !errors.Is(err, billing.ErrMerchantNotFound) {
		return m, false, err
	}
	m, err = c.CreateMerchant(ctx, name, ownerUserID, nil)
	if errors.Is(err, billing.ErrMerchantNameTaken) {
		// A concurrent claim won the name; report it as existing.
		m, err = directory.GetBySlug(ctx, name)
		return m, false, err
	}
	return m, err == nil, err
}
