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

// CreateMerchant claims name for a new live merchant bound to a new AuthKit
// group, owned by ownerUserID when set. The group, prepare's AuthKit writes
// (done with authkit.InTx(tx)) and the merchant row commit together: a name
// that cannot be claimed (ErrMerchantNameTaken) leaves nothing behind.
func (c *ControlPlane) CreateMerchant(ctx context.Context, name, ownerUserID string, prepare func(context.Context, pgx.Tx, iam.GroupRef) error) (*merchants.Merchant, error) {
	return c.createMerchant(ctx, name, billing.MerchantEnvironmentLive, ownerUserID, prepare, false)
}

// CreateMerchantIn claims (name, environment) for a new merchant bound to a
// new AuthKit group, owned by ownerUserID when set.
func (c *ControlPlane) CreateMerchantIn(ctx context.Context, name string, environment billing.MerchantEnvironment, ownerUserID string, prepare func(context.Context, pgx.Tx, iam.GroupRef) error) (*merchants.Merchant, error) {
	return c.createMerchant(ctx, name, environment, ownerUserID, prepare, false)
}

// CreateManifestMerchant is CreateMerchant for the standalone merchant
// manifest: ownerless, and recorded as the manifest's in the same transaction,
// so no crash leaves a manifest merchant the manifest would not bind.
func (c *ControlPlane) CreateManifestMerchant(ctx context.Context, name string, prepare func(context.Context, pgx.Tx, iam.GroupRef) error) (*merchants.Merchant, error) {
	return c.createMerchant(ctx, name, billing.MerchantEnvironmentLive, "", prepare, true)
}

// CreateManifestMerchantIn is CreateManifestMerchant for an explicit book
// environment (live or test).
func (c *ControlPlane) CreateManifestMerchantIn(ctx context.Context, name string, environment billing.MerchantEnvironment, prepare func(context.Context, pgx.Tx, iam.GroupRef) error) (*merchants.Merchant, error) {
	return c.createMerchant(ctx, name, environment, "", prepare, true)
}

func (c *ControlPlane) createMerchant(ctx context.Context, name string, environment billing.MerchantEnvironment, ownerUserID string, prepare func(context.Context, pgx.Tx, iam.GroupRef) error, manifest bool) (*merchants.Merchant, error) {
	if c.Core() == nil {
		return nil, ErrNoControlPlane
	}
	env, err := billing.NormalizeMerchantEnvironment(environment)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", billing.ErrInvalid, err)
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
	m, err := directory.Provision(ctx, merchants.ProvisionRequest{ID: mid, Slug: name, Environment: env, PermissionGroupID: mid.String(), ManifestBound: manifest}, func(ctx context.Context, tx pgx.Tx) error {
		group, err := c.createMerchantGroup(ctx, tx, mid, ownerUserID)
		if err != nil || prepare == nil {
			return err
		}
		return prepare(ctx, tx, group)
	})
	if err != nil {
		return nil, err
	}
	otherEnv := billing.MerchantEnvironmentTest
	if env == billing.MerchantEnvironmentTest {
		otherEnv = billing.MerchantEnvironmentLive
	}
	if twin, twinErr := directory.GetBySlugAndEnvironment(ctx, m.Slug, otherEnv); twinErr == nil && twin != nil && twin.ID != m.ID {
		if pairErr := directory.Pair(ctx, m.ID, twin.ID); pairErr == nil {
			if refreshed, getErr := directory.Get(ctx, m.ID); getErr == nil {
				return refreshed, nil
			}
		}
	}
	return m, nil
}

// ProvisionMerchant returns the live merchant a name resolves to, or creates
// one bound to a new AuthKit group owned by ownerUserID. created reports
// whether this call claimed the name.
func (c *ControlPlane) ProvisionMerchant(ctx context.Context, name, ownerUserID string) (*merchants.Merchant, bool, error) {
	return c.ProvisionMerchantIn(ctx, name, billing.MerchantEnvironmentLive, ownerUserID)
}

// ProvisionMerchantIn returns the active merchant (name, environment) resolves
// to, or creates one bound to a new AuthKit group owned by ownerUserID,
// automatically pairing it with its opposite-environment twin if one exists.
func (c *ControlPlane) ProvisionMerchantIn(ctx context.Context, name string, environment billing.MerchantEnvironment, ownerUserID string) (*merchants.Merchant, bool, error) {
	env, err := billing.NormalizeMerchantEnvironment(environment)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", billing.ErrInvalid, err)
	}
	directory, err := c.directory()
	if err != nil {
		return nil, false, err
	}
	m, err := directory.GetBySlugAndEnvironment(ctx, name, env)
	if !errors.Is(err, billing.ErrMerchantNotFound) {
		return m, false, err
	}
	m, err = c.CreateMerchantIn(ctx, name, env, ownerUserID, nil)
	if errors.Is(err, billing.ErrMerchantNameTaken) {
		// A concurrent claim won the name; report it as existing.
		m, err = directory.GetBySlugAndEnvironment(ctx, name, env)
		return m, false, err
	}
	return m, err == nil, err
}
