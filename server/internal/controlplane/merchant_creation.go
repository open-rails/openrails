package controlplane

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/iam"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/pgsession"
)

// MerchantCreationConfig declares a hosted deployment's policy for merchant
// names claimed by users, at creation and on rename. Operator paths
// (Bootstrap, manifests, ownerless provisioning) are never subject to it.
type MerchantCreationConfig struct {
	// ReservedSlugs are reserved IN ADDITION to billing.ReservedMerchantSlugs.
	ReservedSlugs []string
	// ReservedEscalationRole names the root-group role whose holders may claim
	// reserved names. Empty = reserved names are never user-claimable.
	ReservedEscalationRole string
	// SlugPattern further restricts user-claimed names: an unanchored regexp
	// source, anchored at construction. Empty = the built-in name rule only.
	SlugPattern string
	// Admission is the host COST gate for a new merchant, consulted with the
	// normalized name and the creating user id. Return an error to refuse.
	// nil = allow.
	Admission func(ctx context.Context, instanceSlug, ownerUserID string) error
}

// ReservedMerchantSlugs is the deployment's reserved namespace:
// billing.ReservedMerchantSlugs plus MerchantCreationConfig.ReservedSlugs.
func (c *ControlPlane) ReservedMerchantSlugs() []string {
	out := billing.ReservedMerchantSlugs()
	if c != nil && c.merchantCreation != nil {
		for _, r := range c.merchantCreation.ReservedSlugs {
			out = append(out, billing.NormalizeMerchantSlug(r))
		}
	}
	return out
}

// authorizeNameClaim applies the reserved names and the creation pattern to a
// name claimed by a merchant principal; userID, when set, may hold the
// escalation role. No-op without a declared creation policy.
func (c *ControlPlane) authorizeNameClaim(ctx context.Context, name, userID string) error {
	userID = strings.TrimSpace(userID)
	if c == nil || c.merchantCreation == nil {
		return nil
	}
	name = billing.NormalizeMerchantSlug(name)
	if c.merchantCreationPattern != nil && !c.merchantCreationPattern.MatchString(name) {
		return fmt.Errorf("%w: slug %q does not match the deployment's creation pattern", billing.ErrMerchantSlugReserved, name)
	}
	if !slices.Contains(c.ReservedMerchantSlugs(), name) {
		return nil
	}
	if role := strings.TrimSpace(c.merchantCreation.ReservedEscalationRole); role != "" && userID != "" {
		held, err := c.holdsRootRole(ctx, userID, role)
		if err != nil || held {
			return err
		}
	}
	return fmt.Errorf("%w: %q", billing.ErrMerchantSlugReserved, name)
}

// holdsRootRole reports whether userID holds the root role named role, bare
// ("admin") or qualified ("root:admin").
func (c *ControlPlane) holdsRootRole(ctx context.Context, userID, role string) (bool, error) {
	roles, err := c.client.GroupRoles(ctx, iam.RootGroup(), []iam.Subject{iam.UserSubject(userID)})
	if err != nil {
		return false, err
	}
	held, ok := roles[iam.UserSubject(userID)]
	return ok && (strings.EqualFold(held.Name(), role) || strings.EqualFold(held.String(), role)), nil
}

// AdmitMerchantCreation applies the declared creation policy to a new
// merchant a user claims: the name claim rules and a verified email, then,
// under the user's creation lock, the admission gate, so an allowance it
// counts still holds when the merchant is created. The caller holds release
// until the merchant exists. A claim while another of the user's runs is
// refused at once (billing.ErrMerchantCreationRefused) rather than waiting.
// No-op without a declared policy or for an operator (empty ownerUserID).
func (c *ControlPlane) AdmitMerchantCreation(ctx context.Context, name, ownerUserID string) (release func(), err error) {
	release = func() {}
	ownerUserID = strings.TrimSpace(ownerUserID)
	if c == nil || ownerUserID == "" {
		return release, nil
	}
	if err := c.authorizeNameClaim(ctx, name, ownerUserID); err != nil || c.merchantCreation == nil {
		return release, err
	}
	u, err := c.client.User(ctx, iam.UserByID(ownerUserID))
	if err != nil {
		return nil, fmt.Errorf("resolve creating user: %w", err)
	}
	if !u.EmailVerified {
		return nil, fmt.Errorf("%w: %w", billing.ErrMerchantCreationRefused, billing.ErrMerchantCreationEmailUnverified)
	}
	unlock, err := c.lockMerchantCreator(ctx, ownerUserID)
	if err != nil {
		return nil, err
	}
	// Until the caller holds it, the lock's connection is released on any
	// way out, a panic in the host's Admission included.
	handed := false
	defer func() {
		if !handed {
			unlock()
		}
	}()
	if admit := c.merchantCreation.Admission; admit != nil {
		if err := admit(ctx, billing.NormalizeMerchantSlug(name), ownerUserID); err != nil {
			return nil, fmt.Errorf("%w: %w", billing.ErrMerchantCreationRefused, err)
		}
	}
	handed = true
	return unlock, nil
}

// lockMerchantCreator takes ownerUserID's creation lock: a transaction's, on
// a connection of its own, since the claim's reads and its creation need the
// pool and claims holding pooled slots while they wait would starve it.
func (c *ControlPlane) lockMerchantCreator(ctx context.Context, ownerUserID string) (func(), error) {
	conn, err := pgsession.Dial(ctx, c.pool.Raw().Config())
	if err != nil {
		return nil, fmt.Errorf("merchant creation: connect lock: %w", err)
	}
	var tx pgx.Tx
	var once sync.Once
	release := func() {
		once.Do(func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if tx != nil {
				_ = tx.Rollback(cleanup)
			}
			_ = conn.Close(cleanup)
		})
	}
	if tx, err = conn.Begin(ctx); err != nil {
		release()
		return nil, fmt.Errorf("merchant creation: begin lock: %w", err)
	}
	held, err := gen.New(tx).TryLockMerchantCreator(ctx, ownerUserID)
	if err != nil {
		release()
		return nil, fmt.Errorf("merchant creation: lock: %w", err)
	}
	if !held {
		release()
		return nil, fmt.Errorf("%w: another merchant claim of this user is in progress; try again", billing.ErrMerchantCreationRefused)
	}
	return release, nil
}
