package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/http/handlers"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/http/router"
	"github.com/open-rails/openrails/internal/requestauth"
)

// unlock is the root operator authority that resets any trip or hold.
var unlock = Pair{Root: billing.RootAdminRateLimitsUnlock}

// incidentClear resets a breaker trip or clears an erasure hold for whoever
// holds authority over its scope beside the route's merchant:config:manage:
// that alone for its merchant trip, the customer manager's
// (merchant:customer:manage) too for its erasure hold, so whoever erases
// cannot release erasures alone, and root operator authority
// (root:admin-rate-limits:unlock) for any, a deployment trip only so. Application identities and delegation cannot: only a self-acting human,
// or the person the in-process host names.
func incidentClear(e *Env) router.Handler {
	return func(r *httprequest.Request) {
		needs := []Pair{unlock}
		switch holdScope(r) {
		case destructive.ScopeMerchant:
			needs = append(needs, needMerchantConfig)
		case destructive.ScopeErasure:
			needs = append(needs, needAdminUpdate)
		}
		clearHold(e, r, needs)
	}
}

// erasureClear clears the merchant's erasure hold for a person holding the
// customer manager's authority beside the configuration manager's the route's
// gate checked; any other hold is not this route's.
func erasureClear(e *Env) router.Handler {
	return func(r *httprequest.Request) {
		if !erasureHold(r) {
			r.ErrorCode(billing.CodeResourceNotFound, "no erasure hold has this id")
			return
		}
		clearHold(e, r, []Pair{needAdminUpdate})
	}
}

// clearHold clears the hold the path names for a self-acting person holding
// one of needs. A permission the host never declared is held by no one.
func clearHold(e *Env, r *httprequest.Request, needs []Pair) {
	staff, ok := r.Staff()
	v, verified := billingauth.VerifiedFrom(r.Request.Context())
	if !ok || !verified || !billingauth.Interactive(staff.Identity) && !hostNamedPerson(r, staff.Identity) {
		r.ErrorCode(billing.CodePermissionRequired, "incident clearance requires a self-acting human operator")
		return
	}
	root, err := rootScope(r.Request.Context(), e.Auth)
	if err != nil {
		r.ErrorCode(billing.CodeAuthorizationUnavailable, "")
		return
	}
	for _, need := range needs {
		switch allowed, err := holds(r.Request.Context(), v, root, staff.Merchant, asked(e.Auth, need)); {
		case err != nil:
			r.ErrorCode(billing.CodeAuthorizationUnavailable, "")
			return
		case allowed:
			handlers.ClearDestructiveHold(r)
			return
		}
	}
	r.ErrorCode(billing.CodePermissionRequired, "")
}

// hostNamedPerson is the in-process host acting for a person it named
// (Client.ActingFor), whom it authenticated itself.
func hostNamedPerson(r *httprequest.Request, who billingauth.Identity) bool {
	host, inProcess := requestauth.HostPrincipalFromContext(r.Request.Context())
	return inProcess && host.Invoker != nil && who.Issuer == billingauth.HostIssuer && who.Invoker == *host.Invoker
}

// holdScope is the scope of the trip or hold the path names at the admitted
// merchant, empty when there is none.
func holdScope(r *httprequest.Request) destructive.Scope {
	staff, ok := r.Staff()
	id, err := billing.ParseDestructiveHoldID(r.Param("id"))
	if !ok || err != nil || r.State == nil || r.State.DestructiveAdmissions == nil {
		return ""
	}
	hold, err := r.State.DestructiveAdmissions.GetHold(r.Request.Context(), staff.Merchant.UUID(), id.UUID())
	if err != nil {
		return ""
	}
	return hold.Scope
}

// erasureHold reports whether the hold the path names is the admitted
// merchant's erasure hold.
func erasureHold(r *httprequest.Request) bool { return holdScope(r) == destructive.ScopeErasure }
