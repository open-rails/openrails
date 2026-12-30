package controlplane

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchants"
)

type renameStore interface {
	Get(ctx context.Context, id billing.MerchantID) (*merchants.Merchant, error)
	HoldsMerchantOwner(ctx context.Context, group, userID string) (bool, error)
	AuthorizeNameClaim(ctx context.Context, name, userID string) error
	Rename(ctx context.Context, id billing.MerchantID, name string) (*merchants.Merchant, error)
	RenameChecked(ctx context.Context, id billing.MerchantID, name string, expectedPaired *billing.MerchantID) (*merchants.Merchant, error)
}

type controlPlaneRenameStore struct {
	c         *ControlPlane
	directory *merchants.Service
}

func (s controlPlaneRenameStore) Get(ctx context.Context, id billing.MerchantID) (*merchants.Merchant, error) {
	return s.directory.Get(ctx, id)
}

func (s controlPlaneRenameStore) HoldsMerchantOwner(ctx context.Context, group, userID string) (bool, error) {
	return s.c.holdsMerchantOwner(ctx, group, userID)
}

func (s controlPlaneRenameStore) AuthorizeNameClaim(ctx context.Context, name, userID string) error {
	return s.c.authorizeNameClaim(ctx, name, userID)
}

func (s controlPlaneRenameStore) Rename(ctx context.Context, id billing.MerchantID, name string) (*merchants.Merchant, error) {
	return s.directory.Rename(ctx, id, name, s.c.naming)
}

func (s controlPlaneRenameStore) RenameChecked(ctx context.Context, id billing.MerchantID, name string, expectedPaired *billing.MerchantID) (*merchants.Merchant, error) {
	return s.directory.RenameChecked(ctx, id, name, s.c.naming, expectedPaired)
}

// RenameMerchant renames an active merchant (and its active paired twin book,
// if any); its former name resolves nothing. A user's rename (operator=false)
// needs actorUserID to own the merchant — and, for a paired test book, its
// paired live merchant too — (billing.ErrDenied otherwise) and answers to the
// reserved names and the creation pattern; actorUserID may hold the
// reserved-name escalation role.
func (c *ControlPlane) RenameMerchant(ctx context.Context, mid billing.MerchantID, name, actorUserID string, operator bool) (*merchants.Merchant, error) {
	directory, err := c.directory()
	if err != nil {
		return nil, err
	}
	return renameMerchantIn(ctx, controlPlaneRenameStore{c: c, directory: directory}, mid, name, actorUserID, operator)
}

func renameMerchantIn(ctx context.Context, store renameStore, mid billing.MerchantID, name, actorUserID string, operator bool) (*merchants.Merchant, error) {
	if operator {
		return store.Rename(ctx, mid, name)
	}
	m, err := store.Get(ctx, mid)
	if err != nil {
		return nil, err
	}
	owner, err := store.HoldsMerchantOwner(ctx, m.PermissionGroupID, actorUserID)
	if err != nil {
		return nil, err
	}
	if !owner {
		return nil, fmt.Errorf("%w: only an owner of merchant %s renames it", billing.ErrDenied, mid)
	}
	if m.Environment == billing.MerchantEnvironmentTest && m.PairedMerchantID != nil {
		live, err := store.Get(ctx, *m.PairedMerchantID)
		if errors.Is(err, billing.ErrMerchantNotFound) {
			return nil, fmt.Errorf("%w: only an owner of the paired live merchant renames %s", billing.ErrDenied, mid)
		}
		if err != nil {
			return nil, err
		}
		liveOwner, err := store.HoldsMerchantOwner(ctx, live.PermissionGroupID, actorUserID)
		if err != nil {
			return nil, err
		}
		if !liveOwner {
			return nil, fmt.Errorf("%w: only an owner of merchant %s renames it", billing.ErrDenied, live.ID)
		}
	}
	if err := store.AuthorizeNameClaim(ctx, name, actorUserID); err != nil {
		return nil, err
	}
	if m.Environment == billing.MerchantEnvironmentTest {
		return store.RenameChecked(ctx, mid, name, m.PairedMerchantID)
	}
	return store.Rename(ctx, mid, name)
}

// holdsMerchantOwner reports whether userID holds the owner role in the
// merchant group; a merchant without a group has no user owner.
func (c *ControlPlane) holdsMerchantOwner(ctx context.Context, group, userID string) (bool, error) {
	userID = strings.TrimSpace(userID)
	if group == "" || userID == "" {
		return false, nil
	}
	roles, err := c.client.Groups().Roles(ctx, iam.GroupByID(group), []iam.Subject{iam.UserSubject(userID)})
	if err != nil {
		return false, err
	}
	role, ok := roles[iam.UserSubject(userID)]
	return ok && role == MerchantOwner, nil
}

// MerchantHasMembers reports whether any user or remote application holds a
// role in the merchant group. AuthKit keeps an owner among them in a live
// group, so a group a user claimed always has one.
func (c *ControlPlane) MerchantHasMembers(ctx context.Context, group string) (bool, error) {
	if group == "" {
		return false, nil
	}
	page, err := c.client.Groups().Members(ctx, iam.GroupByID(group), iam.MemberQuery{Page: iam.PageRequest{Limit: 1}})
	if err != nil {
		return false, err
	}
	return len(page.Items) > 0, nil
}

// ListUserMerchants returns the live merchants userID holds a role in,
// ordered by name, with the user's role there and what it grants: a declared
// role's from AuthKit's catalog, a custom role's from its merchant's group.
func (c *ControlPlane) ListUserMerchants(ctx context.Context, userID string) ([]billing.UserMerchant, error) {
	if c == nil || c.Core() == nil {
		return nil, ErrNoControlPlane
	}
	memberships, err := c.memberships(ctx, iam.UserSubject(strings.TrimSpace(userID)))
	if err != nil {
		return nil, err
	}
	roles := map[string]iam.Role{}
	var groups []string
	for _, m := range memberships {
		if m.Group.Persona == MerchantType {
			groups = append(groups, m.Group.ID)
			roles[m.Group.ID] = m.Role
		}
	}
	directory, err := c.directory()
	if err != nil {
		return nil, err
	}
	refs, err := directory.ListByGroups(ctx, groups)
	if err != nil {
		return nil, err
	}
	out := make([]billing.UserMerchant, 0, len(refs))
	for _, ref := range refs {
		role := roles[ref.GroupID]
		perms, err := c.roleGrants(ctx, ref.GroupID, role)
		switch {
		case errors.Is(err, iam.ErrRoleNotFound):
			continue // deleted since the listing: no longer held
		case err != nil:
			return nil, err
		}
		names := make([]string, len(perms))
		for i, p := range perms {
			names[i] = p.String()
		}
		out = append(out, billing.UserMerchant{
			ID:               ref.ID,
			Slug:             ref.Slug,
			Environment:      ref.Environment,
			PairedMerchantID: ref.PairedMerchantID,
			DisplayName:      ref.DisplayName,
			Role:             role.Name(),
			Permissions:      names,
		})
	}
	return out, nil
}

// roleGrants is what role grants in group: a custom role is its group's.
func (c *ControlPlane) roleGrants(ctx context.Context, group string, role iam.Role) ([]iam.Perm, error) {
	if !isCustomRole(role.Name()) {
		return c.client.RolePermissions(role)
	}
	r, err := c.client.Groups().GetRole(ctx, iam.GroupByID(group), role)
	return r.Grants, err
}
