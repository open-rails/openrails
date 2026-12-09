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

// RenameMerchant renames an active merchant; its former name resolves
// nothing. A user's rename (operator=false) needs actorUserID to own the
// merchant (billing.ErrDenied otherwise) and answers to the reserved names and
// the creation pattern; actorUserID may hold the
// reserved-name escalation role.
func (c *ControlPlane) RenameMerchant(ctx context.Context, mid billing.MerchantID, name, actorUserID string, operator bool) (*merchants.Merchant, error) {
	directory, err := c.directory()
	if err != nil {
		return nil, err
	}
	if !operator {
		m, err := directory.Get(ctx, mid)
		if err != nil {
			return nil, err
		}
		owner, err := c.holdsMerchantOwner(ctx, m.PermissionGroupID, actorUserID)
		if err != nil {
			return nil, err
		}
		if !owner {
			return nil, fmt.Errorf("%w: only an owner of merchant %s renames it", billing.ErrDenied, mid)
		}
		if err := c.authorizeNameClaim(ctx, name, actorUserID); err != nil {
			return nil, err
		}
	}
	return directory.Rename(ctx, mid, name, c.naming)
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

// SetMerchantDisplayName sets an active merchant's display name; an empty name
// is a no-op.
func (c *ControlPlane) SetMerchantDisplayName(ctx context.Context, id billing.MerchantID, displayName string) error {
	directory, err := c.directory()
	if err != nil {
		return err
	}
	return directory.SetDisplayName(ctx, id, displayName)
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
