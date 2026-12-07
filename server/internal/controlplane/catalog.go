// Package controlplane implements OpenRails' AuthKit control plane.
//
// OpenRails owns an AuthKit control plane rather than acting only as an external
// JWT verifier. In self-hosted / locked-down mode OpenRails mounts only the
// AuthKit route groups it intentionally exposes, runs with public user
// registration disabled, and creates merchant groups, roles and credentials
// through in-process AuthKit Client calls — never raw SQL or a private HTTP
// route.
//
// Merchant-local authority is evaluated in the caller's merchant permission
// group using OpenRails' `merchant:` permissions (billing.Permissions), which
// guard the admin API's routes; their `root:` twins, held in the root group,
// reach every merchant. Cross-merchant directory authority belongs to
// root/platform control, not merchant groups.
package controlplane

import (
	"strings"

	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/iam"

	"github.com/open-rails/openrails/billing"
)

// Roles is the standalone server's permission model: two flat personas beside
// root. A merchant IS a merchant group; a customer group is explicit hosted
// portal membership, keyed by the customer's user id. Every permission the
// server checks is registered here, because AuthKit refuses a check on an
// unregistered one. A person holds one of the preset roles
// (billing.TeamRoles) or the owner's; a restricted API key may hold a custom
// role made from the persona's permissions (CustomRoles) over the API.
var (
	Roles           = authkit.NewRoles()
	merchantPersona = Roles.Persona(billing.MerchantGroupPersona, authkit.APIKeys, authkit.RemoteApplications, authkit.CustomRoles, authkit.OAuthClients)
	customerPersona = Roles.Persona(billing.CustomerGroupPersona)

	MerchantType = merchantPersona.Persona
	CustomerType = customerPersona.Persona

	// Owners hold their whole namespace.
	MerchantOwner = merchantPersona.Owner
	CustomerOwner = customerPersona.Owner

	// merchantPresets are the preset roles, most access first.
	merchantPresets = func() []iam.Role {
		var out []iam.Role
		for _, preset := range billing.TeamRoles() {
			out = append(out, teamRole(preset))
		}
		return out
	}()

	// Bounded platform-operator roles for the cross-merchant directory and
	// deployment runtime configuration. The root owner holds root:* and covers all.
	RootMerchantDirectoryViewer = Roles.Root.Role("merchant-directory-viewer", declared(billing.RootMerchantsRead))
	RootMerchantDirectoryAdmin  = Roles.Root.Role("merchant-directory-admin",
		declared(billing.RootMerchantsRead), declared(billing.RootMerchantsCreate), declared(billing.RootMerchantsDelete), declared(billing.RootMerchantsRestore))
	RootDeploymentConfigViewer = Roles.Root.Role("deployment-config-viewer", declared(billing.RootDeploymentConfigRead))
	RootDeploymentConfigAdmin  = Roles.Root.Role("deployment-config-admin",
		declared(billing.RootDeploymentConfigRead), declared(billing.RootDeploymentConfigManage))
)

// catalogPerms registers every OpenRails permission, each on its persona:
// the routes' (billing.Permissions) and the platform operator's. members:*,
// credentials:*, directory:* and roles:* are AuthKit's built-ins and are not
// declared again.
var catalogPerms = func() map[billing.Permission]iam.Perm {
	out := map[billing.Permission]iam.Perm{}
	for _, perm := range append(billing.Permissions(),
		billing.RootMerchantsRead, billing.RootMerchantsCreate, billing.RootMerchantsDelete, billing.RootMerchantsRestore,
		billing.RootWorkerHealthRead) {
		persona := Roles.Root.PersonaDef
		if perm.Persona() == billing.MerchantGroupPersona {
			persona = merchantPersona
		}
		out[perm] = persona.Permission(perm.Resource(), perm.Action())
	}
	return out
}()

func declared(perm billing.Permission) iam.Perm { return catalogPerms[perm] }

// APIKeyPrefix is the fixed OpenRails API-key marker.
const APIKeyPrefix = "openrails"

// teamRole declares a preset: its OpenRails permissions and AuthKit's own
// team permissions (merchant:members:read, …).
func teamRole(preset billing.TeamRole) iam.Role {
	grants := make([]iam.Grant, 0, len(preset.Permissions)+len(preset.Team))
	for _, perm := range preset.Permissions {
		grants = append(grants, declared(perm))
	}
	for _, perm := range preset.Team {
		for _, builtIn := range merchantPersona.Declare(MerchantType.String() + ":" + perm) {
			grants = append(grants, builtIn)
		}
	}
	return merchantPersona.Role(preset.Name, grants...)
}

// MerchantRoles are the roles a teammate or merchant API key may hold: the
// owner, then the presets, most access first.
func MerchantRoles() []iam.Role {
	return append([]iam.Role{MerchantOwner}, merchantPresets...)
}

// MerchantRole resolves a bare merchant role name from the wire: a declared
// role ("analyst") or a merchant's custom role ("custom-storefront"), which
// AuthKit finds in the merchant's group where it is used.
func MerchantRole(name string) (iam.Role, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, role := range MerchantRoles() {
		if role.Name() == name {
			return role, true
		}
	}
	if !isCustomRole(name) {
		return iam.Role{}, false
	}
	var role iam.Role
	if err := role.UnmarshalText([]byte(MerchantType.String() + ":" + name)); err != nil {
		return iam.Role{}, false
	}
	return role, true
}

// isCustomRole reports whether a bare role name is a custom role's: a
// merchant's "storefront" is merchant:custom-storefront.
func isCustomRole(name string) bool {
	rest, ok := strings.CutPrefix(name, "custom-")
	return ok && rest != ""
}
