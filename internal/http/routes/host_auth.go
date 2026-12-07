package routes

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	auth "github.com/open-rails/authkit/auth"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/http/middleware"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/requestauth"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// HostAuth is the in-process transport's Authenticator: the embedding host's
// own principal, a context value the transport attaches and no network
// request can carry. It is an application bound to the merchant of its
// handle, holding every permission there and in its root scope, invoked by
// itself or by the person the host named. It admits no customer.
type HostAuth struct{}

var (
	_ billingauth.Authenticator = HostAuth{}
	_ auth.Root                 = HostAuth{}
)

// hostRoot is where the host holds its root: permissions.
var hostRoot = billingauth.Scope{Authority: billingauth.HostIssuer, ID: "root"}

// RootScope is the host's own root scope (authkit/auth Root).
func (HostAuth) RootScope(context.Context) (billingauth.Scope, error) { return hostRoot, nil }

// Authenticate admits the in-process host principal.
func (HostAuth) Authenticate(r *http.Request) (billingauth.Verified, error) {
	if r == nil {
		return nil, billingauth.ErrUnauthenticated
	}
	hp, ok := requestauth.HostPrincipalFromContext(r.Context())
	if !ok {
		return nil, billingauth.ErrUnauthenticated
	}
	return hostPrincipal(hp.MerchantID, hp.Invoker)
}

// hostPrincipal is the host acting on mid, for invoker when it names one.
func hostPrincipal(mid billing.MerchantID, who *billingauth.Invoker) (billingauth.Verified, error) {
	if mid.IsZero() {
		return nil, billingauth.Refusal(billing.CodeHostPrincipalInvalid)
	}
	// The host is the subject; a person it names is the invoker, so the call
	// counts as theirs. It never becomes a customer or OpenRails' own work.
	invoker := billingauth.Invoker{Issuer: billingauth.HostIssuer, ID: hostSubject}
	if who != nil {
		if !namedPerson(*who) {
			return nil, billingauth.Refusal(billing.CodeHostPrincipalInvalid)
		}
		invoker = *who
	}
	return hostVerified{MerchantBinding: billingauth.BindsMerchant(billingauth.Target{MerchantID: mid}), id: billingauth.Identity{
		Issuer: billingauth.HostIssuer, Subject: hostSubject, SubjectKind: billingauth.SubjectApplication,
		Invoker: invoker, Credential: billingauth.Credential{Kind: billingauth.CredentialAPIKey, ID: "in-process"},
	}}, nil
}

const hostSubject = "host"

// namedPerson is an issuer-qualified id outside OpenRails' own issuers.
func namedPerson(who billingauth.Invoker) bool {
	issuer, id := strings.TrimSpace(who.Issuer), strings.TrimSpace(who.ID)
	return issuer != "" && id != "" && issuer == who.Issuer && id == who.ID &&
		len(issuer) <= 2048 && len(id) <= 2048 && !strings.HasPrefix(issuer, "openrails:")
}

type hostVerified struct {
	billingauth.MerchantBinding
	id billingauth.Identity
}

func (v hostVerified) Identity() billingauth.Identity { return v.id }

// Can grants the host every permission at its own merchant and in its root
// scope.
func (v hostVerified) Can(_ context.Context, scope billingauth.Scope, permission string) (bool, error) {
	target, ok := billingauth.NamedMerchant(v)
	return ok && permission != "" && (scope == billingauth.HostScope(target.MerchantID) || scope == hostRoot), nil
}

// CheckRecentSignIn: an application has no sign-in of its own.
func (hostVerified) CheckRecentSignIn(context.Context) error { return auth.ErrForbidden }

// HostOptions mounts every staff and programmatic route for the in-process
// transport, whose host holds every permission at its own merchant.
func HostOptions() Options {
	return Options{
		Auth:   HostAuth{},
		Groups: config.RouteGroups{Admin: true, Catalog: true, MerchantConfig: true, Metrics: true, Programmatic: true},
	}
}

// HostGate is the in-process host's way into staff and programmatic
// operations: each route's gate after authentication, the same checks its
// HTTP mount makes, for the host's own principal.
type HostGate struct{ env *Env }

// NewHostGate gates the host's operations on rt.
func NewHostGate(rt *app.Runtime) *HostGate {
	opts := HostOptions()
	opts.AdminLimiter = middleware.NewAdminOperationLimiter(rt.Log, rt.AbuseState)
	return &HostGate{env: newEnv(rt.Log, rt, opts)}
}

// Admit admits the host to the route key names, acting on mid for invoker
// when set and spending items of the route's operation limit: the route
// mounted, the merchant live (read through tx when the call joins one, so it
// takes no second connection), the route's rules, the limit and the event
// store. ctx comes back as the route's handler finds it: host principal,
// merchant, Verified, staff binding and a request id. The caller pins the
// merchant connection unless the route is NoConn or tx is set. A refusal is
// an *api.APIError.
func (g *HostGate) Admit(ctx context.Context, key string, mid billing.MerchantID, invoker *billingauth.Invoker, items int64, tx pgx.Tx) (context.Context, Route, error) {
	route, ok := index[key]
	if !ok || route.Auth == AuthRoot || !route.Staff() && route.Auth != AuthApplication && route.Auth != AuthSignedIn {
		return ctx, route, api.Coded(billing.CodeInternalError, "openrails: "+key+" is not a route the host calls")
	}
	if !g.env.mounts(route) {
		return ctx, route, api.Coded(billing.CodeRouteNotFound, "")
	}
	a, env := g.env.Auth, g.env
	if tx != nil {
		through := *g.env
		through.live = func(ctx context.Context, id billing.MerchantID) (bool, error) {
			row, err := g.env.Runtime.DB.NewWithPgxTx(tx).Gen(ctx).GetMerchantDirectoryByID(ctx, id.UUID())
			if errors.Is(err, pgx.ErrNoRows) {
				return false, nil
			}
			return err == nil && row.Status == string(merchants.StatusActive), err
		}
		env = &through
	}
	v, err := hostPrincipal(mid, invoker)
	if err != nil {
		return ctx, route, gateError(stepAuthenticate, err)
	}
	ctx = requestauth.WithHostPrincipal(ctx, &requestauth.HostPrincipal{MerchantID: mid, Invoker: invoker})
	c, err := identify(v)
	if err != nil {
		return ctx, route, gateError(stepAuthenticate, err)
	}
	target, err := env.boundMerchant(ctx, a, v, c)
	if err != nil {
		return ctx, route, gateError(stepCan, err)
	}
	if st, err := authorize(ctx, route, a, v, c, target, needs(route, a)); err != nil {
		return ctx, route, gateError(st, err)
	}
	staff := billingauth.Staff{Identity: c, Route: route.Key(), Merchant: target.MerchantID}
	requestID := uuidutil.NewV7().String()
	ctx = billingauth.BindVerified(merchant.WithID(ctx, target.MerchantID), v)
	ctx = history.WithRequestID(billingauth.BindStaff(ctx, staff), requestID)
	if route.Limit != "" {
		var limited *middleware.AdminRateLimitError
		switch err := g.env.AdminLimiter.AdmitStaff(ctx, staff, route.Limit, max(items, 1), requestID); {
		case errors.As(err, &limited):
			return ctx, route, limited.APIError()
		case err != nil:
			return ctx, route, api.Coded(billing.CodeAuthenticationRequired, "").WithCause(err)
		}
	}
	if route.EventStore {
		if err := g.env.Runtime.RequireEventStore(route.Key()); err != nil {
			code := billing.CodeEventStoreRequired
			if errors.Is(err, eventstore.ErrUnavailable) {
				code = billing.CodeServiceUnavailable
			}
			return ctx, route, api.Coded(code, err.Error())
		}
	}
	return ctx, route, nil
}

// gateError is a refusal from st as the route gate answers it.
func gateError(st step, err error) *api.APIError {
	var gate billingauth.GateError
	if !errors.As(err, &gate) || gate.Code == "" {
		gate = billingauth.Refusal(codeFor(st, err))
	}
	return billingauth.RefusalError(gate).WithCause(err)
}
