package routes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	auth "github.com/open-rails/authkit/auth"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/history"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/http/router"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/customersessions"
)

// The route gate builds every gate from the mount's Authenticator, which only
// says who a request is. It asks it once (Authenticate) and binds the
// Verified; then it pins the merchant the credential is bound to
// (boundMerchant) and, by the route's tier, checks who the subject is, asks
// the Verified's Can for the route's permission (its merchant: name in that
// merchant's scope, else its root: name in the Authenticator's root scope).
// Network routes marked Sensitive also ask for CheckRecentSignIn. The optional
// expected-merchant precondition can refuse a binding, never select one.
// It answers every refusal itself, as auth.Refuse says, and binds the verdict
// in its own context, where handlers re-check it.

// MountError refuses a route the mount cannot gate. Mounting stops; a route
// is never mounted open.
type MountError struct{ Route, Reason string }

func (e MountError) Error() string { return "openrails: " + e.Route + ": " + e.Reason }

// IsNilAuth reports a missing Authenticator, typed nil pointers included.
func IsNilAuth(a billingauth.Authenticator) bool { return isNil(a) }

func isNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Func, reflect.Interface, reflect.Slice, reflect.Chan:
		return rv.IsNil()
	}
	return false
}

func authName(a any) string { return fmt.Sprintf("%T", a) }

// step is the call an error came from; refuse classifies it by step.
type step int

const (
	stepAuthenticate step = iota
	stepCan
	stepRecentSignIn
)

// codeFor is the code a host's error from st answers.
func codeFor(st step, err error) billing.ErrorCode {
	switch st {
	case stepCan:
		switch {
		case errors.Is(err, auth.ErrExpired):
			return billing.CodeCredentialExpired
		case errors.Is(err, auth.ErrRevoked):
			return billing.CodeCredentialRevoked
		}
		return billing.CodeAuthorizationUnavailable
	case stepRecentSignIn:
		switch {
		case errors.Is(err, auth.ErrStepUpRequired):
			return billing.CodeStepUpRequired
		case errors.Is(err, auth.ErrExpired):
			return billing.CodeCredentialExpired
		case errors.Is(err, auth.ErrRevoked):
			return billing.CodeCredentialRevoked
		case errors.Is(err, auth.ErrForbidden):
			return billing.CodeStepUpUnavailable
		}
		return billing.CodeAuthenticationUnavailable
	}
	switch {
	case err == nil, errors.Is(err, auth.ErrUnavailable):
		return billing.CodeAuthenticationUnavailable
	case errors.Is(err, auth.ErrStepUpRequired):
		return billing.CodeStepUpRequired
	case errors.Is(err, auth.ErrExpired):
		return billing.CodeCredentialExpired
	case errors.Is(err, auth.ErrRevoked):
		return billing.CodeCredentialRevoked
	case errors.Is(err, auth.ErrUnauthenticated), errors.Is(err, auth.ErrSenderProofRequired):
		return billing.CodeAuthenticationRequired
	case errors.Is(err, auth.ErrForbidden):
		return billing.CodePermissionRequired
	}
	return billing.CodeAuthenticationUnavailable
}

// fault is a provider misbehaving (a panic, an answer outside its
// contract): logged at ERROR and answered as its step's outage.
type fault string

func (f fault) Error() string { return string(f) }

// isDPoPNonceChallenge reports whether an auth refusal carries an RFC 9449
// DPoP nonce refresh challenge (DPoP-Nonce header or use_dpop_nonce error).
func isDPoPNonceChallenge(h http.Header) bool {
	if h == nil {
		return false
	}
	if strings.TrimSpace(h.Get("DPoP-Nonce")) != "" {
		return true
	}
	for _, v := range h.Values("WWW-Authenticate") {
		if strings.Contains(v, "use_dpop_nonce") {
			return true
		}
	}
	return false
}

// refuse answers err from st in OpenRails' envelope, with the status and
// challenge every consumer gives (auth.Refuse): an OpenRails refusal keeps
// its code, a host's is classified. Logs never carry credentials or emails,
// nor the provider's text at any status but an outage.
func refuse(r *httprequest.Request, route Route, a any, st step, err error) {
	authRefusal := auth.Refuse(r.Request, err)
	var gate billingauth.GateError
	if !errors.As(err, &gate) || gate.Code == "" {
		switch {
		case errors.Is(err, auth.ErrSenderProofRequired) && isDPoPNonceChallenge(authRefusal.Header):
			gate = billingauth.Refusal(billing.CodeUseDPoPNonce)
		case errors.Is(err, auth.ErrSenderProofRequired):
			gate = billingauth.Refusal(billing.CodeAuthenticationRequired, "A valid DPoP sender proof is required.")
		default:
			gate = billingauth.Refusal(codeFor(st, err))
		}
		gate.Metadata = authRefusal.Metadata
	}
	if gate.Status == http.StatusUnauthorized {
		for name, values := range authRefusal.Header {
			r.SetHeader(name, strings.Join(values, ", "))
		}
	}
	entry := r.Log.With("route", route.Key(), "tier", string(route.Auth), "code", gate.Code, "request_id", r.RequestID(), "auth", authName(a))
	var f fault
	switch {
	case errors.As(err, &f):
		entry.ErrorContext(r.Request.Context(), "openrails: "+f.Error())
	case gate.Status >= http.StatusInternalServerError:
		entry.WarnContext(r.Request.Context(), "openrails: route gate could not decide", logx.Err(err))
	case gate.Code == billing.CodeUseDPoPNonce:
		entry.DebugContext(r.Request.Context(), "openrails: route gate issued dpop nonce challenge")
	default:
		entry.InfoContext(r.Request.Context(), "openrails: route gate refused")
	}
	r.AbortAPIError(billingauth.RefusalError(gate))
}

// refuseCode answers a refusal of OpenRails' own rules; a fault names the
// provider's misbehavior for the log.
func refuseCode(r *httprequest.Request, route Route, a any, code billing.ErrorCode, why string) {
	refuse(r, route, a, stepAuthenticate, refusal(code, why))
}

// authenticate asks a who req is. A panic, or neither a Verified nor an
// error, is the provider's fault and an outage.
func authenticate(a billingauth.Authenticator, req *http.Request) (v billingauth.Verified, err error) {
	defer func() {
		if p := recover(); p != nil {
			v, err = nil, errors.Join(auth.ErrUnavailable, fault(fmt.Sprintf("%s.Authenticate panicked: %v", authName(a), p)))
		}
	}()
	v, err = a.Authenticate(req)
	switch {
	case err != nil:
		return nil, err
	case isNil(v):
		return nil, errors.Join(auth.ErrUnavailable, fault(authName(a)+".Authenticate returned neither a Verified nor an error"))
	}
	return v, nil
}

// identityOf is v's identity; a panic is the provider's fault.
func identityOf(v billingauth.Verified) (id billingauth.Identity, err error) {
	defer func() {
		if p := recover(); p != nil {
			id, err = billingauth.Identity{}, errors.Join(auth.ErrUnavailable, fault(fmt.Sprintf("%s.Identity panicked: %v", authName(v), p)))
		}
	}()
	return v.Identity(), nil
}

// can asks v's Can; without one v holds nothing, and a panic is the
// provider's fault.
func can(ctx context.Context, v billingauth.Verified, scope billingauth.Scope, perm string) (ok bool, err error) {
	pc, has := v.(auth.PermissionChecker)
	if !has || perm == "" {
		return false, nil
	}
	defer func() {
		if p := recover(); p != nil {
			ok, err = false, errors.Join(auth.ErrUnavailable, fault(fmt.Sprintf("%s.Can panicked: %v", authName(v), p)))
		}
	}()
	return pc.Can(ctx, scope, perm)
}

// recentSignIn asks v's CheckRecentSignIn; without one v cannot prove a
// recent sign-in, and a panic is the provider's fault.
func recentSignIn(ctx context.Context, v billingauth.Verified) (err error) {
	rs, has := v.(auth.RecentSignInChecker)
	if !has {
		return auth.ErrForbidden
	}
	defer func() {
		if p := recover(); p != nil {
			err = errors.Join(auth.ErrUnavailable, fault(fmt.Sprintf("%s.CheckRecentSignIn panicked: %v", authName(v), p)))
		}
	}()
	return rs.CheckRecentSignIn(ctx)
}

// bindVerified records the request's Verified for the gate's later steps
// and the handlers' own checks.
func bindVerified(r *httprequest.Request, v billingauth.Verified) {
	r.Request = r.Request.WithContext(billingauth.BindVerified(r.Request.Context(), v))
}

// bearerToken extracts the single Bearer credential from the Authorization
// header. Multiple headers or extra whitespace tokens return empty so callers
// fail closed.
func bearerToken(r *http.Request) string {
	if r == nil {
		return ""
	}
	vals := r.Header.Values("Authorization")
	if len(vals) != 1 {
		return ""
	}
	fields := strings.Fields(vals[0])
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return ""
	}
	return fields[1]
}

// hasCustomerSessionToken reports whether any Authorization header carries a
// csess_ bearer credential, even alongside another Authorization header.
func hasCustomerSessionToken(r *http.Request) bool {
	if r == nil {
		return false
	}
	for _, val := range r.Header.Values("Authorization") {
		fields := strings.Fields(val)
		if len(fields) >= 2 && strings.EqualFold(fields[0], "Bearer") && customersessions.IsToken(fields[1]) {
			return true
		}
	}
	return false
}

// verify asks a, once, who the request is, and binds the Verified. A csess_
// browser session token is never accepted on a non-customer tier.
func verify(route Route, a billingauth.Authenticator) router.Middleware {
	return func(next router.Handler) router.Handler {
		return func(r *httprequest.Request) {
			if route.Auth != AuthCustomer && hasCustomerSessionToken(r.Request) {
				refuseCode(r, route, a, billing.CodeAuthenticationRequired, "")
				return
			}
			v, err := authenticate(a, r.Request)
			if err != nil {
				refuse(r, route, a, stepAuthenticate, err)
				return
			}
			bindVerified(r, v)
			next(r)
		}
	}
}

// subject is the request's identity when it names a subject a gated tier
// can serve: a user or an application, with its invoker.
func subject(r *httprequest.Request, route Route, a any) (billingauth.Verified, billingauth.Identity, bool) {
	v, ok := billingauth.VerifiedFrom(r.Request.Context())
	if !ok {
		refuseCode(r, route, a, billing.CodeAuthenticationRequired, "a gated route ran without a Verified")
		return nil, billingauth.Identity{}, false
	}
	c, err := identify(v)
	if err != nil {
		refuse(r, route, a, stepAuthenticate, err)
		return nil, billingauth.Identity{}, false
	}
	return v, c, true
}

// identify is v's identity when it names a subject a gated tier can serve.
func identify(v billingauth.Verified) (billingauth.Identity, error) {
	c, err := identityOf(v)
	switch {
	case err != nil:
		return c, err
	case strings.TrimSpace(c.Subject) == "":
		return c, refusal(billing.CodeAuthenticationRequired, "the Verified's Identity names no subject")
	case strings.TrimSpace(c.Invoker.ID) == "" || strings.TrimSpace(c.Invoker.Issuer) == "":
		return c, refusal(billing.CodeAuthenticationRequired, "the Verified's Identity names no invoker; a subject acting itself is its own invoker")
	case c.SubjectKind != billingauth.SubjectUser && c.SubjectKind != billingauth.SubjectApplication:
		return c, refusal(billing.CodePermissionRequired, "the Verified's Identity names a subject that is neither a user nor an application")
	}
	return c, nil
}

// refusal is a refusal of OpenRails' own rules; why names the provider's
// misbehavior for the log.
func refusal(code billing.ErrorCode, why string) error {
	err := error(billingauth.Refusal(code))
	if why != "" {
		err = errors.Join(err, fault(why))
	}
	return err
}

// pin binds target as the merchant the request acts on, and names it on the
// response.
func pin(r *httprequest.Request, target billingauth.Target) {
	r.Request = r.Request.WithContext(merchant.WithID(r.Request.Context(), target.MerchantID))
	r.SetHeader(merchant.BoundHeader, target.MerchantID.String())
}

// boundMerchant is the one merchant v's credential is bound to, by the
// first of three bindings, and nothing of the request:
//
//   - the scope it is bound to (authkit/auth Bound), which is a merchant's in
//     the Authenticator's root authority, its id the merchant's; a scope that
//     is not never falls through to the next binding;
//   - the merchant that declares its issuer and tenant
//     (MerchantDeclaration.Issuer, Tenants);
//   - the row an OpenRails credential of its own names (a pay URL's
//     secret, the in-process host).
//
// A credential bound to no live merchant is merchant_unresolved.
func (e *Env) boundMerchant(ctx context.Context, a any, v billingauth.Verified, c billingauth.Identity) (billingauth.Target, error) {
	unresolved := billingauth.Refusal(billing.CodeMerchantUnresolved)
	var id billing.MerchantID
	if scope := boundScope(v); scope != (billingauth.Scope{}) {
		if _, ok := a.(auth.Root); !ok {
			return billingauth.Target{}, unresolved
		}
		root, err := rootScope(ctx, a)
		if err != nil {
			return billingauth.Target{}, err
		}
		parsed, err := billing.ParseMerchantID(scope.ID)
		if scope.Authority != root.Authority || err != nil || parsed.String() != scope.ID {
			return billingauth.Target{}, unresolved
		}
		id = parsed
	} else if declared, ok := e.Runtime.IssuerMerchant(c.Issuer, c.TenantID); ok {
		id = declared
	} else if named, ok := billingauth.NamedMerchant(v); ok {
		id = named.MerchantID
	}
	if id.IsZero() {
		return billingauth.Target{}, unresolved
	}
	switch live, err := e.live(ctx, id); {
	case err != nil:
		return billingauth.Target{}, errors.Join(auth.ErrUnavailable, err)
	case !live:
		return billingauth.Target{}, unresolved
	}
	return billingauth.Target{MerchantID: id}, nil
}

// boundScope is the scope v's credential is bound to; zero for one bound to
// none.
func boundScope(v billingauth.Verified) billingauth.Scope {
	if b, ok := v.(auth.Bound); ok {
		return b.BoundScope()
	}
	return billingauth.Scope{}
}

// liveMerchant reads the directory for an active merchant, outside any
// merchant's connection, serving warm reads from merchants.Service's cache when
// wired.
func liveMerchant(rt *app.Runtime) func(context.Context, billing.MerchantID) (bool, error) {
	return func(ctx context.Context, id billing.MerchantID) (bool, error) {
		if rt == nil {
			return false, errors.New("no database lists merchants")
		}
		if rt.Merchants != nil {
			return rt.Merchants.IsMerchantLive(ctx, id)
		}
		if rt.DB == nil {
			return false, errors.New("no database lists merchants")
		}
		row, err := rt.DB.GenDirectory().GetMerchantDirectoryByID(ctx, id.UUID())
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return false, nil
		case err != nil:
			return false, err
		}
		return row.Status == string(merchants.StatusActive), nil
	}
}

func parseCanonicalCustomerID(subject string) (billing.CustomerID, bool) {
	id, err := billing.ParseCustomerID(subject)
	if err != nil || id.IsZero() || id.String() != subject {
		return billing.CustomerID{}, false
	}
	return id, true
}

func hasSelfScope(v billingauth.Verified, allowAsserted bool) bool {
	scoped, ok := v.(interface{ Scopes() []string })
	if !ok {
		return true
	}
	if allowAsserted && asserted(v) {
		return true
	}
	return slices.Contains(scoped.Scopes(), billing.ScopeSelf)
}

func (e *Env) requireLiveMerchant(r *httprequest.Request, route Route, a any, mid billing.MerchantID) bool {
	switch live, err := e.live(r.Request.Context(), mid); {
	case err != nil:
		refuse(r, route, a, stepCan, errors.Join(auth.ErrUnavailable, err))
		return false
	case !live:
		refuseCode(r, route, a, billing.CodeMerchantUnresolved, "")
		return false
	}
	return true
}

func checkRecentSignIn(r *httprequest.Request, route Route, a any, v billingauth.Verified) bool {
	if !route.Sensitive {
		return true
	}
	if err := recentSignIn(r.Request.Context(), v); err != nil {
		refuse(r, route, a, stepRecentSignIn, err)
		return false
	}
	return true
}

func isReadOnlyMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

// bound is the request's subject and the merchant its credential is bound
// to, pinned: every gated tier's first step, before any rule of its own.
func (e *Env) bound(r *httprequest.Request, route Route, a any) (billingauth.Verified, billingauth.Identity, billingauth.Target, bool) {
	v, c, ok := subject(r, route, a)
	if !ok {
		return nil, billingauth.Identity{}, billingauth.Target{}, false
	}
	target, err := e.boundMerchant(r.Request.Context(), a, v, c)
	if err != nil {
		refuse(r, route, a, stepCan, err)
		return nil, billingauth.Identity{}, billingauth.Target{}, false
	}
	pin(r, target)
	if !expectedMerchant(r, target.MerchantID) {
		return nil, billingauth.Identity{}, billingauth.Target{}, false
	}
	return v, c, target, true
}

// rootScope is where a's root: permissions are held (authkit/auth Root). A
// panic, or a scope that is not whole, is the provider's fault.
func rootScope(ctx context.Context, a any) (scope billingauth.Scope, err error) {
	root, ok := a.(auth.Root)
	if !ok {
		return billingauth.Scope{}, errors.Join(auth.ErrUnavailable, fault(authName(a)+" has no RootScope"))
	}
	defer func() {
		if p := recover(); p != nil {
			scope, err = billingauth.Scope{}, errors.Join(auth.ErrUnavailable, fault(fmt.Sprintf("%s.RootScope panicked: %v", authName(a), p)))
		}
	}()
	scope, err = root.RootScope(ctx)
	switch {
	case err != nil:
		return billingauth.Scope{}, err
	case scope.Authority == "" || scope.ID == "":
		return billingauth.Scope{}, errors.Join(auth.ErrUnavailable, fault(authName(a)+".RootScope named no scope"))
	}
	return scope, nil
}

// merchantScope is where mid's own staff and credentials hold their
// merchant: permissions: the scope of root's authority whose id is the
// merchant's.
func merchantScope(root billingauth.Scope, mid billing.MerchantID) billingauth.Scope {
	return billingauth.Scope{Authority: root.Authority, ID: mid.String()}
}

// asked is pair without the names a does not know (auth.PermissionCatalog),
// which are never asked: a host declares only the persona it grants in.
// Without a catalog both are asked.
func asked(a any, pair Pair) Pair {
	catalog, ok := a.(auth.PermissionCatalog)
	if !ok {
		return pair
	}
	if pair.Merchant != "" && !catalog.KnownPermission(string(pair.Merchant)) {
		pair.Merchant = ""
	}
	if pair.Root != "" && !catalog.KnownPermission(string(pair.Root)) {
		pair.Root = ""
	}
	return pair
}

// needs is the pair route's gate asks of a. Mounting fails when a has no
// root scope to ask in, or knows neither name.
func needs(route Route, a billingauth.Authenticator) Pair {
	if _, ok := a.(auth.Root); !ok {
		panic(MountError{Route: route.Key(), Reason: "Routes.Auth (" + authName(a) + ") is not a authkit/auth Root: staff and programmatic routes ask its RootScope"})
	}
	pair := route.Needs()
	if pair == (Pair{}) {
		return pair
	}
	known := asked(a, pair)
	if known == (Pair{}) {
		panic(MountError{Route: route.Key(), Reason: fmt.Sprintf("Routes.Auth knows none of its permissions %q", pair.Names())})
	}
	return known
}

// holds reports whether v holds pair at mid: its merchant: name in mid's
// scope, else its root: name in root.
func holds(ctx context.Context, v billingauth.Verified, root billingauth.Scope, mid billing.MerchantID, pair Pair) (bool, error) {
	if ok, err := can(ctx, v, merchantScope(root, mid), string(pair.Merchant)); ok || err != nil {
		return ok && err == nil, err
	}
	return can(ctx, v, root, string(pair.Root))
}

// authorize is a staff, programmatic or access route's own rule for the
// caller c at target, once its merchant is bound: an application for a
// programmatic route, the Verified's Can for pair (none for the access
// read), a person for a Person route.
func authorize(ctx context.Context, route Route, a any, v billingauth.Verified, c billingauth.Identity, target billingauth.Target, pair Pair) (step, error) {
	if route.Auth == AuthApplication && c.SubjectKind != billingauth.SubjectApplication {
		return stepAuthenticate, billingauth.Refusal(billing.CodeApplicationRequired)
	}
	if pair != (Pair{}) {
		root, err := rootScope(ctx, a)
		if err != nil {
			return stepCan, err
		}
		switch allowed, err := holds(ctx, v, root, target.MerchantID, pair); {
		case err != nil:
			return stepCan, err
		case !allowed:
			return stepAuthenticate, billingauth.Refusal(billing.CodePermissionRequired)
		}
	}
	if route.Person && !inPerson(c) {
		return stepAuthenticate, billingauth.Refusal(billing.CodePersonRequired)
	}
	return stepAuthenticate, nil
}

// customerGates gates a customer route: a person acting for itself as the
// customer, at the merchant its credential is bound to. On CustomerMount,
// short-lived opaque customer session tokens (csess_) are authenticated
// directly against billing.customer_sessions and scoped strictly to /v1/me/*.
func (e *Env) customerGates(route Route) []router.Middleware {
	a := e.Customers
	if IsNilAuth(a) {
		panic(MountError{Route: route.Key(), Reason: "a customer route needs Routes.Auth"})
	}
	if e.resolveCustomer != nil {
		return []router.Middleware{refuseCustomerSessionToken(route, a), verify(route, a), e.mappedCustomerCheck(route, a)}
	}
	if e.payURL {
		return []router.Middleware{verify(route, a), e.customerCheck(route, a)}
	}
	return []router.Middleware{e.customerOrSessionGate(route, a)}
}

func refuseCustomerSessionToken(route Route, a billingauth.Authenticator) router.Middleware {
	return func(next router.Handler) router.Handler {
		return func(r *httprequest.Request) {
			if hasCustomerSessionToken(r.Request) {
				refuseCode(r, route, a, billing.CodeAuthenticationRequired, "")
				return
			}
			next(r)
		}
	}
}

func (e *Env) customerOrSessionGate(route Route, a billingauth.Authenticator) router.Middleware {
	std := verify(route, a)
	check := e.customerCheck(route, a)
	return func(next router.Handler) router.Handler {
		standard := std(check(next))
		return func(r *httprequest.Request) {
			if hasCustomerSessionToken(r.Request) {
				tok := bearerToken(r.Request)
				if !e.authenticateCustomerSession(r, route, a, tok) {
					return
				}
				next(r)
				return
			}
			standard(r)
		}
	}
}

type customerSessionVerified struct {
	billingauth.MerchantBinding
	id billingauth.Identity
}

func (v customerSessionVerified) Identity() billingauth.Identity { return v.id }

func (e *Env) now() time.Time {
	if e.clock != nil {
		return e.clock().UTC()
	}
	if e.Runtime != nil && e.Runtime.Clock != nil {
		return e.Runtime.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

func (e *Env) lookupSession(ctx context.Context, hash []byte) (gen.GetCustomerSessionBySecretHashRow, error) {
	if e.lookupCustomerSession != nil {
		return e.lookupCustomerSession(ctx, hash)
	}
	if e.Runtime == nil || e.Runtime.DB == nil {
		return gen.GetCustomerSessionBySecretHashRow{}, errors.Join(auth.ErrUnavailable, errors.New("no database authenticates customer sessions"))
	}
	return e.Runtime.DB.GenDirectory().GetCustomerSessionBySecretHash(ctx, hash)
}

func (e *Env) authenticateCustomerSession(r *httprequest.Request, route Route, a billingauth.Authenticator, tok string) bool {
	hash, ok := customersessions.Hash(tok)
	if !ok {
		refuseCode(r, route, a, billing.CodeAuthenticationRequired, "")
		return false
	}
	ctx := r.Request.Context()
	row, err := e.lookupSession(ctx, hash[:])
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		refuseCode(r, route, a, billing.CodeAuthenticationRequired, "")
		return false
	case err != nil:
		refuse(r, route, a, stepAuthenticate, errors.Join(auth.ErrUnavailable, err))
		return false
	}

	// Check credential revocation and expiry before merchant liveness or
	// expected-merchant preconditions so revoked/expired tokens cannot probe
	// merchant state.
	if row.RevokedAt != nil {
		refuse(r, route, a, stepAuthenticate, billingauth.Refusal(billing.CodeCredentialRevoked))
		return false
	}
	if !e.now().Before(row.ExpiresAt) {
		refuse(r, route, a, stepAuthenticate, billingauth.Refusal(billing.CodeCredentialExpired))
		return false
	}

	mid := billing.MerchantID(row.MerchantID)
	if boundMid, hasBound := merchant.FromContext(ctx); hasBound && boundMid != mid {
		r.AbortCode(billing.CodeMerchantMismatch, "The credential is bound to a different merchant; the operation was not executed.")
		return false
	}
	if !e.requireLiveMerchant(r, route, a, mid) {
		return false
	}
	target := billingauth.Target{MerchantID: mid}
	if !expectedMerchant(r, mid) {
		return false
	}

	if !customersessions.AllowsRoute(row.Scopes, route.Method, route.Path) {
		refuseCode(r, route, a, billing.CodePermissionRequired, "")
		return false
	}
	// A customer session cannot prove a recent interactive sign-in for
	// sensitive routes.
	if route.Sensitive {
		refuse(r, route, a, stepRecentSignIn, auth.ErrForbidden)
		return false
	}

	cid := billing.CustomerID(row.CustomerID)
	sid := billing.CustomerSessionID(row.ID)
	ident := billingauth.Identity{
		Issuer:      customersessions.Issuer,
		Subject:     cid.String(),
		SubjectKind: billingauth.SubjectUser,
		Invoker:     billingauth.Invoker{Issuer: customersessions.Issuer, ID: cid.String()},
		Credential:  billingauth.Credential{Kind: billingauth.CredentialCustomerSession, ID: sid.String()},
	}
	bindVerified(r, customerSessionVerified{
		MerchantBinding: billingauth.BindsMerchant(target),
		id:              ident,
	})
	bindCustomer(r, ident, cid, target)
	return true
}

func (e *Env) customerCheck(route Route, a billingauth.Authenticator) router.Middleware {
	return func(next router.Handler) router.Handler {
		return func(r *httprequest.Request) {
			v, c, target, ok := e.bound(r, route, a)
			if !ok {
				return
			}
			// The customer is the subject: a user acting itself, the same
			// whatever credential they signed in with. An invoker acting on
			// its behalf, or an application subject, is refused.
			if !billingauth.SelfActing(c) || c.SubjectKind != billingauth.SubjectUser {
				refuseCode(r, route, a, billing.CodeInvokerScopedPrincipal, "")
				return
			}
			if e.payURL {
				// A pay URL acts as its payable's customer. Pre-login merchant
				// checkout sessions have no customer yet (c.Subject == "") and
				// may still be read or updated with shipping details via their
				// PayURL capability until a customer is bound before payment.
				var id billing.CustomerID
				if c.Subject != "" {
					parsed, ok := parseCanonicalCustomerID(c.Subject)
					if !ok {
						refuseCode(r, route, a, billing.CodeAuthenticationRequired, "the Verified's Identity names a customer that is not a canonical UUID")
						return
					}
					id = parsed
				} else if route.PayURL != PayURLCheckoutSession {
					refuseCode(r, route, a, billing.CodeAuthenticationRequired, "a customer must be bound before accessing this resource")
					return
				}
				bindCustomer(r, c, id, target)
				next(r)
				return
			}
			id, ok := parseCanonicalCustomerID(c.Subject)
			if !ok {
				refuseCode(r, route, a, billing.CodeAuthenticationRequired, "the Verified's Identity names a customer that is not a canonical UUID")
				return
			}
			// A declared sensitivity holds on every customer mount.
			if !checkRecentSignIn(r, route, a, v) {
				return
			}
			who, err := customerIssuer(r.Request.Context(), a, v, c)
			switch {
			case err != nil:
				refuse(r, route, a, stepCan, err)
				return
			case !who.self:
				refuseCode(r, route, a, billing.CodePermissionRequired, "")
				return
			}
			if e.customerAdmissionPolicy != nil {
				if err := e.customerAdmissionPolicy(r.Request.Context(), v, billing.CustomerBinding{MerchantID: target.MerchantID, CustomerID: id}); err != nil {
					refuse(r, route, a, stepAuthenticate, err)
					return
				}
			}
			if !e.admitOrMemo(r, route, a, target.MerchantID, id, who.issuer, !asserted(v)) {
				return
			}
			e.recordContact(r.Request.Context(), target.MerchantID, id, who.issuer, c)
			bindCustomer(r, c, id, target)
			next(r)
		}
	}
}

func (e *Env) admitOrMemo(r *httprequest.Request, route Route, a billingauth.Authenticator, mid billing.MerchantID, id billing.CustomerID, issuer string, signedIn bool) bool {
	key := admitKey{merchantID: mid, customerID: id, issuer: issuer, signedIn: signedIn}
	if isReadOnlyMethod(route.Method) && e.admitMemo.Has(key) {
		return true
	}
	switch err := e.admit(r.Request.Context(), mid, id, issuer, signedIn); {
	case errors.Is(err, db.ErrCustomerIssuerMismatch):
		refuseCode(r, route, a, billing.CodeCustomerIssuerMismatch, "")
		return false
	case err != nil:
		refuse(r, route, a, stepCan, err)
		return false
	}
	e.admitMemo.Add(key)
	return true
}

// recordContact keeps what the admitted customer's credential claims as its
// contact when OpenRails keeps the merchant's directory (identity.Kept) and
// its built-in notifier tells the customer. Behind a live directory
// (identity.Layered) the copy holds only what the merchant declared: a claim
// there could name an account to a merchant it never signed in at. A
// customer whose notices a publishing destination takes is reached there,
// so nothing is kept. A failure never refuses the request.
func (e *Env) recordContact(ctx context.Context, mid billing.MerchantID, id billing.CustomerID, issuer string, c billingauth.Identity) {
	kept, ok := e.Runtime.Contacts.(identity.Kept)
	if !ok {
		return
	}
	publishes, err := e.Runtime.NoticeChannels.PublishesEndpoint(ctx, mid, issuer)
	if err != nil || publishes {
		if err != nil && e.Log != nil {
			e.Log.WarnContext(ctx, "routes: reading the customer's notice destination failed; its contact claims are not kept", logx.Err(err))
		}
		return
	}
	// The contract carries no name, phone_number or updated_at: the claims
	// are undated.
	claims := identity.Claims{Email: c.Email, EmailVerified: c.EmailVerified, Username: c.Username}
	if err := kept.Record(ctx, mid, id.UUID(), claims); err != nil && e.Log != nil {
		e.Log.WarnContext(ctx, "routes: recording a customer's contact claims failed", logx.Err(err))
	}
}

// customerOf is whose subject a customer is.
type customerOf struct {
	// issuer is the issuer whose subject it is (OIDC Core §5.7): "" for the
	// merchant's own customer.
	issuer string
	// self: the credential was issued to act as the customer.
	self bool
}

// customerIssuer says whose subject a customer is. The merchant's own
// customers (issuer ""): a person whose credential is bound to no scope (the
// user of the issuer the merchant declares), an account of the
// Authenticator's own authority bound to the merchant, and the customer the
// merchant's own backend names in an assertion (auth.Asserted). Any other
// bound credential's user is its issuer's, pinned to it. Any non-asserted
// token that carries OAuth scopes (e.g. a console or staff token) acts as the
// customer only with ScopeSelf, whether bound to a scope or unbound; a
// credential that says nothing of its scopes is a native session or the host's
// own mint.
func customerIssuer(ctx context.Context, a any, v billingauth.Verified, c billingauth.Identity) (customerOf, error) {
	if !hasSelfScope(v, true) {
		return customerOf{}, nil
	}
	scoped, has := v.(interface{ Scopes() []string })
	self := has && slices.Contains(scoped.Scopes(), billing.ScopeSelf)
	_, isRoot := a.(auth.Root)
	bound := boundScope(v) != (billingauth.Scope{})
	if !bound && !isRoot {
		return customerOf{self: true}, nil
	}
	root, err := rootScope(ctx, a)
	if err != nil {
		return customerOf{}, err
	}
	if c.Issuer == root.Authority || !bound {
		return customerOf{self: true}, nil
	}
	if asserted(v) {
		return customerOf{self: true}, nil
	}
	return customerOf{issuer: c.Issuer, self: self}, nil
}

// asserted: a merchant's backend named the customer (RFC 7523), which is
// not the customer signing in itself.
func asserted(v billingauth.Verified) bool {
	a, ok := v.(auth.Asserted)
	return ok && a.Asserted()
}

// bindCustomer binds the admitted customer and its scope: the only place a
// customer scope is made.
func bindCustomer(r *httprequest.Request, c billingauth.Identity, id billing.CustomerID, target billingauth.Target) {
	pin(r, target)
	ctx := history.WithRequestID(billingauth.BindIdentity(r.Request.Context(), c), httprequest.EnsureRequestID(r.Request))
	r.Request = r.Request.WithContext(httprequest.BindCustomerScope(ctx, target.MerchantID, id, billingauth.InvokerKey(c), billingauth.Interactive(c), r.ClientIP()))
}

// staffGates gates a merchant-tier route: a person or an application holding
// the route's permission at the merchant its credential is bound to, or in
// the root scope. Staff write routes also ask for CheckRecentSignIn when the
// mount enables RequireRecentSignInForStaffWrites.
func (e *Env) staffGates(route Route) []router.Middleware {
	a := e.Auth
	if IsNilAuth(a) {
		panic(MountError{Route: route.Key(), Reason: "an admin route needs Routes.Auth"})
	}
	pair := needs(route, a)
	if pair == (Pair{}) {
		panic(MountError{Route: route.Key(), Reason: "an admin route declares no permission"})
	}
	return []router.Middleware{verify(route, a), e.callerCheck(route, a, pair)}
}

// rootGates gates a deployment-level root-tier route: authenticates the
// caller, refuses any merchant-bound credential with 403 permission_required,
// checks the root: permission in the Authenticator's root scope, and enforces
// interactive Person when declared. Works with zero merchants.
func (e *Env) rootGates(route Route) []router.Middleware {
	a := e.Auth
	if IsNilAuth(a) {
		panic(MountError{Route: route.Key(), Reason: "a root route needs Routes.Auth"})
	}
	pair := needs(route, a)
	if pair.Root == "" || pair.Merchant != "" {
		panic(MountError{Route: route.Key(), Reason: "a root route declares a root: permission alone"})
	}
	return []router.Middleware{verify(route, a), e.rootCheck(route, a, pair.Root)}
}

// rootCheck admits a verified caller holding perm in the Authenticator's root
// scope. Any merchant-bound credential or caller without root authority is
// refused with 403 permission_required.
func (e *Env) rootCheck(route Route, a billingauth.Authenticator, perm billing.Permission) router.Middleware {
	return func(next router.Handler) router.Handler {
		return func(r *httprequest.Request) {
			v, c, ok := subject(r, route, a)
			if !ok {
				return
			}
			_, hasHostPrincipal := billingauth.HostPrincipalFromContext(r.Request.Context())
			isInProcessHost := hasHostPrincipal && c.Issuer == billingauth.HostIssuer && c.Subject == hostSubject
			if !isInProcessHost {
				root, err := rootScope(r.Request.Context(), a)
				if err != nil {
					refuse(r, route, a, stepCan, err)
					return
				}
				if route.UnboundRoot {
					// Refuse credentials bound to a non-root (merchant) scope.
					if scope := boundScope(v); scope != (billingauth.Scope{}) && scope != root {
						refuseCode(r, route, a, billing.CodePermissionRequired, "")
						return
					}
				}
				switch allowed, err := can(r.Request.Context(), v, root, string(perm)); {
				case err != nil:
					refuse(r, route, a, stepCan, err)
					return
				case !allowed:
					refuse(r, route, a, stepAuthenticate, billingauth.Refusal(billing.CodePermissionRequired))
					return
				}
			}
			if route.Person && !(billingauth.Interactive(c) || isInProcessHost) {
				refuse(r, route, a, stepAuthenticate, billingauth.Refusal(billing.CodePersonRequired))
				return
			}
			if !isInProcessHost && e.RequireRecentSignInForStaffWrites && route.StaffWrite() {
				if err := recentSignIn(r.Request.Context(), v); err != nil {
					refuse(r, route, a, stepRecentSignIn, err)
					return
				}
			}
			bindRoot(r, c, route)
			next(r)
		}
	}
}

// bindRoot binds the admitted root operator or application: the only place a
// root identity is bound.
func bindRoot(r *httprequest.Request, c billingauth.Identity, route Route) {
	ctx := billingauth.BindRoot(r.Request.Context(), billingauth.Root{Identity: c, Route: route.Key()})
	r.Request = r.Request.WithContext(history.WithRequestID(ctx, httprequest.EnsureRequestID(r.Request)))
}

// bindStaff binds the admitted staff member or application at target: the
// only place a staff identity is bound.
func bindStaff(r *httprequest.Request, c billingauth.Identity, route Route, target billingauth.Target) {
	ctx := billingauth.BindStaff(r.Request.Context(), billingauth.Staff{Identity: c, Route: route.Key(), Merchant: target.MerchantID})
	r.Request = r.Request.WithContext(history.WithRequestID(ctx, httprequest.EnsureRequestID(r.Request)))
}

// callerCheck admits a staff, programmatic or access route's verified
// caller: its merchant bound (pinned and named on the response, then held to
// the expected merchant), then authorize.
func (e *Env) callerCheck(route Route, a billingauth.Authenticator, pair Pair) router.Middleware {
	return func(next router.Handler) router.Handler {
		return func(r *httprequest.Request) {
			v, c, target, ok := e.bound(r, route, a)
			if !ok {
				return
			}
			if st, err := authorize(r.Request.Context(), route, a, v, c, target, pair); err != nil {
				refuse(r, route, a, st, err)
				return
			}
			if e.RequireRecentSignInForStaffWrites && route.StaffWrite() {
				if err := recentSignIn(r.Request.Context(), v); err != nil {
					refuse(r, route, a, stepRecentSignIn, err)
					return
				}
			}
			bindStaff(r, c, route, target)
			next(r)
		}
	}
}

// inPerson admits a user acting in person, or the in-process host: the host
// is the root of trust for its own merchant.
func inPerson(c billingauth.Identity) bool {
	return billingauth.Interactive(c) || isHostIdentity(c)
}

func isHostIdentity(c billingauth.Identity) bool {
	return c.Issuer == billingauth.HostIssuer && c.Subject == hostSubject
}

type staffPermissionCheck struct {
	pair         Pair
	rootOnly     bool
	requireHuman bool
	hostBypass   bool
	refusalMsg   string
}

func (e *Env) checkStaffPermission(r *httprequest.Request, cfg staffPermissionCheck) error {
	ctx := r.Request.Context()
	staff, admitted := billingauth.StaffFromContext(ctx)
	if !admitted {
		return billingauth.Refusal(billing.CodeAuthenticationRequired)
	}
	if cfg.hostBypass && isHostIdentity(staff.Identity) {
		return nil
	}
	v, verified := billingauth.VerifiedFrom(ctx)
	if !verified {
		return billingauth.Refusal(billing.CodeAuthenticationRequired)
	}
	root, err := rootScope(ctx, e.Auth)
	if err != nil {
		return err
	}
	var allowed bool
	if cfg.rootOnly {
		name := asked(e.Auth, Pair{Root: cfg.pair.Root}).Root
		allowed, err = can(ctx, v, root, string(name))
	} else {
		allowed, err = holds(ctx, v, root, staff.Merchant, asked(e.Auth, cfg.pair))
	}
	switch {
	case err != nil:
		return err
	case !allowed:
		return billingauth.Refusal(billing.CodePermissionRequired, cfg.refusalMsg)
	case cfg.requireHuman && !inPerson(staff.Identity):
		return billingauth.Refusal(billing.CodePersonRequired)
	}
	return nil
}

// staffCan answers whether the request's admitted staff member or
// application would also pass another staff route's guard, at the merchant
// this route admitted it for: its permission, its person rule and its
// operation limit, of which it spends items. A handler asks
// before it runs that
// route's effect itself (handlers.StaffCan). A name the Authenticator does
// not know is held by no one.
func (e *Env) staffCan(r *httprequest.Request, routeKey string, items int64) error {
	other, ok := routeByKey(routeKey)
	if !ok || !other.Staff() {
		return errors.Join(auth.ErrUnavailable, fault(routeKey+" is not a staff route"))
	}
	if err := e.checkStaffPermission(r, staffPermissionCheck{
		pair:         other.Needs(),
		requireHuman: other.Person,
		refusalMsg:   "this also needs " + string(other.Needs().Merchant) + " or " + string(other.Needs().Root),
	}); err != nil {
		return err
	}
	if other.Limit != "" {
		return e.AdminLimiter.AdmitWeighted(r, other.Limit, items)
	}
	return nil
}

// permCan answers whether the request's admitted staff member holds a
// permission pair at the merchant this route admitted it for, acting in
// person (handlers.PermCan): what an incident action needs besides its
// route. A name the Authenticator does not know is held by no one.
func (e *Env) permCan(r *httprequest.Request, merchantName, rootName billing.Permission) error {
	return e.checkStaffPermission(r, staffPermissionCheck{
		pair:         Pair{merchantName, rootName},
		requireHuman: true,
		refusalMsg:   "this also needs " + string(merchantName) + " or " + string(rootName),
	})
}

// rootPermCan answers whether the request's admitted caller holds perm in the
// Authenticator's root scope. The in-process host always does. subject names
// what requires perm in the refusal message.
func (e *Env) rootPermCan(r *httprequest.Request, perm billing.Permission, subject string) error {
	return e.checkStaffPermission(r, staffPermissionCheck{
		pair:       Pair{Root: perm},
		rootOnly:   true,
		hostBypass: true,
		refusalMsg: subject + " need " + string(perm),
	})
}

// rootCan answers whether the request's admitted caller holds its route's
// root: permission in the Authenticator's root scope (handlers.RootCan): the
// deployment's incidents are a root's alone. The in-process host does.
func (e *Env) rootCan(r *httprequest.Request) error {
	staff, admitted := billingauth.StaffFromContext(r.Request.Context())
	if !admitted {
		return billingauth.Refusal(billing.CodeAuthenticationRequired)
	}
	if isHostIdentity(staff.Identity) {
		return nil
	}
	route, ok := routeByKey(staff.Route)
	if !ok {
		return billingauth.Refusal(billing.CodeAuthenticationRequired)
	}
	return e.rootPermCan(r, route.Needs().Root, "the deployment's incidents")
}

// rootMetricsCan answers whether the request's admitted caller holds
// root:metrics:read in the Authenticator's root scope (handlers.RootCan):
// operator metrics are a root's alone. The in-process host does.
func (e *Env) rootMetricsCan(r *httprequest.Request) error {
	return e.rootPermCan(r, billing.RootMetricsRead, "operator metrics")
}

// routeByKey reads the catalog at request time: the catalog's declarations
// refer to staffCan, so it cannot read the index statically.
var routeByKey func(key string) (Route, bool)

func init() {
	routeByKey = func(key string) (Route, bool) {
		r, ok := index[key]
		return r, ok
	}
}

// recheck is each gated handler's own check, wrapped directly around it: a
// customer route runs only with the customer scope the gate bound, a staff,
// programmatic or access route only with the caller it
// admitted for this route, at the merchant the request is pinned to. Whatever runs
// between the gate and the handler, a missing verdict is a 401.
func recheck(route Route, h router.Handler) router.Handler {
	switch route.Auth {
	case AuthCustomer:
		return func(r *httprequest.Request) {
			scope, ok := httprequest.CustomerScopeFrom(r.Request.Context())
			_, admitted := billingauth.IdentityFromContext(r.Request.Context())
			mid, pinned := merchant.FromContext(r.Request.Context())
			if !ok || !admitted || !pinned || mid != scope.Merchant() {
				refuseCode(r, route, nil, billing.CodeAuthenticationRequired, "a customer handler ran without the route gate's customer")
				return
			}
			h(r)
		}
	case AuthRoot:
		return func(r *httprequest.Request) {
			rootCaller, ok := billingauth.RootFromContext(r.Request.Context())
			if !ok || rootCaller.Route != route.Key() {
				refuseCode(r, route, nil, billing.CodeAuthenticationRequired, "a root handler ran without the route gate's caller")
				return
			}
			h(r)
		}
	case AuthMerchant, AuthApplication, AuthSignedIn:
		return func(r *httprequest.Request) {
			staff, ok := billingauth.StaffFromContext(r.Request.Context())
			mid, pinned := merchant.FromContext(r.Request.Context())
			if !ok || staff.Route != route.Key() || !pinned || mid != staff.Merchant {
				refuseCode(r, route, nil, billing.CodeAuthenticationRequired, "a staff or programmatic handler ran without the route gate's caller")
				return
			}
			h(r)
		}
	case AuthNetwork:
		return func(r *httprequest.Request) {
			id, ok := billingauth.IdentityFromContext(r.Request.Context())
			if !ok || !billingauth.Interactive(id) {
				refuseCode(r, route, nil, billing.CodeAuthenticationRequired, "a network handler ran without the route gate's verified user")
				return
			}
			h(r)
		}
	}
	return h
}

// networkGates authenticates a self-acting user via Deps.Network.Auth for
// opt-in /v1/network/* routes without binding any merchant connection.
func (e *Env) networkGates(route Route) []router.Middleware {
	a := e.NetworkAuth
	if IsNilAuth(a) && e.Runtime != nil {
		a = e.Runtime.NetworkAuth
	}
	if IsNilAuth(a) {
		panic(MountError{Route: route.Key(), Reason: "a network route needs Deps.Network.Auth"})
	}
	return []router.Middleware{verify(route, a), e.networkCheck(route, a)}
}

func (e *Env) networkCheck(route Route, a billingauth.Authenticator) router.Middleware {
	return func(next router.Handler) router.Handler {
		return func(r *httprequest.Request) {
			if e.Runtime == nil || !e.Runtime.NetworkEnabled() {
				refuseCode(r, route, a, billing.CodeRouteNotFound, "network profiles are not enabled")
				return
			}
			v, id, ok := subject(r, route, a)
			if !ok {
				return
			}
			if !billingauth.Interactive(id) {
				refuseCode(r, route, a, billing.CodeInvokerScopedPrincipal, "")
				return
			}
			if !checkRecentSignIn(r, route, a, v) {
				return
			}
			r.Request = r.Request.WithContext(billingauth.BindIdentity(r.Request.Context(), id))
			next(r)
		}
	}
}

// Guarded is route's handler as the mount registers it, with its re-check.
func (e *Env) Guarded(route Route) router.Handler {
	h := route.Handler
	if route.Bind != nil {
		h = route.Bind(e)
	}
	if h == nil {
		return nil
	}
	return recheck(route, h)
}

// appGates gates a programmatic route: an application holding the route's
// permission at the merchant its credential is bound to. A person is refused
// whatever it holds. A route without a permission is never mounted.
func (e *Env) appGates(route Route) []router.Middleware {
	a := e.Auth
	if IsNilAuth(a) {
		panic(MountError{Route: route.Key(), Reason: "a programmatic route needs Routes.Auth"})
	}
	pair := needs(route, a)
	if pair == (Pair{}) {
		panic(MountError{Route: route.Key(), Reason: "a programmatic route declares no permission"})
	}
	return []router.Middleware{verify(route, a), e.callerCheck(route, a, pair)}
}

// signedInGates gates the access read: any person or application, at the
// merchant its credential is bound to.
func (e *Env) signedInGates(route Route) []router.Middleware {
	a := e.Auth
	if IsNilAuth(a) {
		panic(MountError{Route: route.Key(), Reason: "a staff route needs Routes.Auth"})
	}
	needs(route, a)
	return []router.Middleware{verify(route, a), e.callerCheck(route, a, Pair{})}
}

// adminAccess answers what the caller may use of each mounted staff group,
// asking the Verified's Can for each group's permission, at the merchant or
// in the root scope: what a console shows its user. A group counts only
// where it is mounted and the caller holds it.
func adminAccess(e *Env) router.Handler {
	return func(r *httprequest.Request) {
		ctx := r.Request.Context()
		route, _ := routeByKey("GET /v1/access")
		staff, _ := billingauth.StaffFromContext(ctx)
		v, ok := billingauth.VerifiedFrom(ctx)
		if !ok {
			refuseCode(r, route, e.Auth, billing.CodeAuthenticationRequired, "the access read ran without a Verified")
			return
		}
		root, err := rootScope(ctx, e.Auth)
		if err != nil {
			refuse(r, route, e.Auth, stepCan, err)
			return
		}
		var failed error
		memo := make(map[Pair]bool, 16)
		has := func(on bool, pair Pair) bool {
			if !on || failed != nil {
				return false
			}
			if cached, ok := memo[pair]; ok {
				return cached
			}
			ok, err := holds(ctx, v, root, staff.Merchant, asked(e.Auth, pair))
			if err != nil {
				failed = err
				return false
			}
			memo[pair] = ok
			return ok
		}
		level := func(read, update bool) billing.AccessLevel {
			switch {
			case read && update:
				return billing.AccessUpdate
			case read:
				return billing.AccessRead
			}
			return billing.AccessNone
		}
		g := e.Groups
		support := has(g.Admin, needAdminRead)
		// The deployment's incidents are the root: twins' alone.
		deployment := has(g.MerchantConfig, Pair{Root: needMerchantConfigRead.Root})
		access := billing.AdminAccess{
			Admin:                  level(support, support && has(g.Admin, needAdminUpdate)),
			Catalog:                level(has(g.Catalog, Pair{billing.MerchantCatalogRead, billing.RootCatalogRead}), has(g.Catalog, needCatalog)),
			MerchantConfig:         level(has(g.MerchantConfig, needMerchantConfigRead), has(g.MerchantConfig, needMerchantConfig)),
			PendingActions:         level(has(g.MerchantConfig, needPendingActionsRead), has(g.MerchantConfig, needPendingActions)),
			Metrics:                has(g.Metrics, needMetrics),
			DeploymentIncidents:    level(deployment, deployment && has(g.MerchantConfig, Pair{Root: needMerchantConfig.Root})),
			ScopeID:                merchantScope(root, staff.Merchant).ID,
			ApplicationPermissions: []billing.Permission{},
		}
		person := billingauth.Interactive(staff.Identity) || hostNamedPerson(r, staff.Identity)
		config := has(g.MerchantConfig, needMerchantConfig)
		unlocks := has(g.MerchantConfig, unlock)
		access.HoldResets = billing.HoldResets{
			MerchantBreaker:   person && config,
			MerchantErasures:  person && config && (unlocks || has(g.MerchantConfig, needAdminUpdate)),
			DeploymentBreaker: person && has(g.MerchantConfig, Pair{Root: needMerchantConfig.Root}) && unlocks,
		}
		if staff.Identity.SubjectKind == billingauth.SubjectApplication {
			for _, pair := range e.applicationPermissions {
				if has(true, pair) {
					access.ApplicationPermissions = append(access.ApplicationPermissions, pair.Merchant)
				}
			}
			slices.Sort(access.ApplicationPermissions)
		}
		if failed != nil {
			refuse(r, route, e.Auth, stepCan, failed)
			return
		}
		if !staff.Merchant.IsZero() {
			source, err := e.Runtime.DB.Gen(merchant.WithID(ctx, staff.Merchant)).GetCatalogSource(ctx, staff.Merchant.UUID())
			if err != nil {
				r.InternalError("read the catalog source", err)
				return
			}
			access.CatalogSource = billing.CatalogSource(source)
		}
		r.SuccessJSON(access)
	}
}
