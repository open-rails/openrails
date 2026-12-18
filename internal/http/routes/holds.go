package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db/gen"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/incidents"
)

// unlock is the root operator authority that resolves any trip or hold.
var unlock = Pair{Root: billing.RootAdminRateLimitsUnlock}

// holdCan answers whether the request may resolve the breaker trip or
// erasure hold row, answering the refusal when not: a self-acting person (or
// the person the in-process host names) holding authority over its scope
// beside the route's merchant:config:manage: that alone for the merchant's
// trip, the customer manager's (merchant:customer:manage) too for its
// erasure hold, so whoever erases cannot release erasures alone, and root
// operator authority (root:admin-rate-limits:unlock) for any, a deployment
// trip only so. Application identities and delegation cannot.
func (e *Env) holdCan(r *httprequest.Request, row gen.BillingIncident) bool {
	needs := []Pair{unlock}
	switch {
	case row.MerchantID == nil:
	case row.Type == incidents.HoldErasures:
		needs = append(needs, needAdminUpdate)
	default:
		needs = append(needs, needMerchantConfig)
	}
	staff, ok := r.Staff()
	who := staff.Identity
	if root, admitted := billingauth.RootFromContext(r.Request.Context()); admitted {
		who, ok = root.Identity, true
	}
	v, verified := billingauth.VerifiedFrom(r.Request.Context())
	if !ok || !verified || !billingauth.Interactive(who) && !hostNamedPerson(r, who) {
		r.ErrorCode(billing.CodePersonRequired, "a hold is resolved only by a self-acting person")
		return false
	}
	root, err := rootScope(r.Request.Context(), e.Auth)
	if err != nil {
		r.ErrorCode(billing.CodeAuthorizationUnavailable, "")
		return false
	}
	for _, need := range needs {
		switch allowed, err := holds(r.Request.Context(), v, root, staff.Merchant, asked(e.Auth, need)); {
		case err != nil:
			r.ErrorCode(billing.CodeAuthorizationUnavailable, "")
			return false
		case allowed:
			return true
		}
	}
	r.ErrorCode(billing.CodePermissionRequired, "")
	return false
}

// hostNamedPerson is the in-process host acting for a person it named
// (Client.ActingFor), whom it authenticated itself.
func hostNamedPerson(r *httprequest.Request, who billingauth.Identity) bool {
	host, inProcess := billingauth.HostPrincipalFromContext(r.Request.Context())
	return inProcess && host.Invoker != nil && who.Issuer == billingauth.HostIssuer && who.Invoker == *host.Invoker
}
