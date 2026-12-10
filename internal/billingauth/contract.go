// Package billingauth is OpenRails' auth contract: the host's Auth
// (authkit/auth), the identities the route gate binds, its refusals, and the
// cookie admission every mount shares. It imports no auth provider.
package billingauth

import (
	"context"

	auth "github.com/open-rails/authkit/auth"

	"github.com/open-rails/openrails/billing"
)

// Authenticator is the host's auth (authkit/auth): it says who a request is.
// OpenRails builds every gate from the Verified it returns, asking its Can
// for a permission in a Scope. Sensitive host-mapped customer operations also
// ask CheckRecentSignIn; admin operations do not. It answers every refusal itself.
type Authenticator = auth.Authenticator

// Verified is one request's verified credential (authkit/auth).
type Verified = auth.Verified

// Scope is where a permission is held (authkit/auth): a group of an issuer.
type Scope = auth.Scope

// Identity is who the Authenticator says a request is (authkit/auth):
// Subject, the native account whose authority and money are used; Invoker,
// who actually acts (the subject itself, or a party acting on its behalf);
// Credential, how it was proven. Balances and authority are the subject's, limits key on the
// invoker, and audit records all three.
type Identity = auth.Identity

// SubjectKind is a user or an application.
type SubjectKind = auth.SubjectKind

const (
	SubjectUser        = auth.SubjectUser
	SubjectApplication = auth.SubjectApplication
)

// Invoker is the party acting for an Identity's Subject.
type Invoker = auth.Invoker

// SelfActing reports a subject acting itself: its invoker is itself.
func SelfActing(who Identity) bool { return who.SelfInvoked() }

// Credential is the credential a Subject presented.
type Credential = auth.Credential

// CredentialKind is how a Subject proved itself.
type CredentialKind = auth.CredentialKind

const (
	CredentialSession             = auth.CredentialSession
	CredentialDeviceKey           = auth.CredentialDeviceKey
	CredentialAPIKey              = auth.CredentialAPIKey
	CredentialPersonalAccessToken = auth.CredentialPersonalAccessToken
	CredentialSignedToken         = auth.CredentialSignedToken
	CredentialAccessToken         = auth.CredentialAccessToken
	// CredentialPayURL is a pay URL's secret: its invoice's customer at the
	// checkout origin.
	CredentialPayURL CredentialKind = "pay_url"
	// CredentialCustomerSession is a short-lived opaque customer session secret
	// (csess_) scoped strictly to CustomerMount (/v1/me/*).
	CredentialCustomerSession CredentialKind = "customer_session"
)

// Interactive reports a user acting itself in person: by a session, a device
// key, an access token its issuer minted for it, a customer session secret, or
// its invoice's pay URL. Any other credential is not: an API key, a personal
// access token, a signed token, or a kind this does not know. Only an
// interactive subject starts a payment for itself or takes a Person action.
func Interactive(who Identity) bool {
	if who.SubjectKind != SubjectUser || !SelfActing(who) {
		return false
	}
	switch who.Credential.Kind {
	case CredentialSession, CredentialDeviceKey, CredentialAccessToken, CredentialPayURL, CredentialCustomerSession:
		return true
	}
	return false
}

// InvokerKey is the invoker as limits key it: the subject's own id when it
// acts itself, else the invoker's id, qualified as issuer|id when another
// issuer vouches for it.
func InvokerKey(who Identity) string {
	if SelfActing(who) {
		return who.Subject
	}
	if who.Invoker.Issuer == who.Issuer {
		return who.Invoker.ID
	}
	return who.Invoker.Issuer + "|" + who.Invoker.ID
}

// CredentialName is the credential as audit records it: kind:id.
func CredentialName(who Identity) string {
	switch {
	case who.Credential.Kind == "":
		return ""
	case who.Credential.ID == "":
		return string(who.Credential.Kind)
	}
	return string(who.Credential.Kind) + ":" + who.Credential.ID
}

// HostIssuer is the issuer of the in-process host's identity: the embedding
// host's own Go client.
const HostIssuer = "openrails:host"

// HostScope is where the in-process host holds every permission: the
// merchant of its handle.
func HostScope(mid billing.MerchantID) Scope {
	return Scope{Authority: HostIssuer, ID: mid.String()}
}

// Errors the internal Authenticators classify with errors.Is.
var (
	ErrUnauthenticated = auth.ErrUnauthenticated
	ErrForbidden       = auth.ErrForbidden
)

// Staff is a merchant route's admitted identity, with the route it was
// admitted for and the merchant it acts on. Limits and audit key on
// (Issuer, Subject).
type Staff struct {
	Identity
	// Route is the key of the route the gate admitted it for.
	Route    string
	Merchant billing.MerchantID
}

// Root is a root-tier route's admitted identity, with the route it was
// admitted for. Cross-merchant; carries no merchant binding.
type Root struct {
	Identity
	// Route is the key of the route the gate admitted it for.
	Route string
}

type identityKey struct{}
type staffKey struct{}
type rootKey struct{}
type verifiedKey struct{}

// BindVerified records the request's Verified: the route gate's later steps
// and the handlers that offer other routes' actions ask its Can, and nothing
// verifies the request again or keeps it past the request. Only the route
// gate calls it.
func BindVerified(ctx context.Context, v Verified) context.Context {
	return context.WithValue(ctx, verifiedKey{}, v)
}

// VerifiedFrom is the request's Verified the route gate bound.
func VerifiedFrom(ctx context.Context) (Verified, bool) {
	if ctx == nil {
		return nil, false
	}
	v, ok := ctx.Value(verifiedKey{}).(Verified)
	return v, ok && v != nil
}

// MerchantBinding is embedded by OpenRails' own Verified types, whose
// credential is bound to the merchant of one row: a pay URL's secret or
// the in-process host. Its method is unexported, so no
// host's Verified can claim a merchant, and such a type reports no bound
// scope (authkit/auth Bound).
type MerchantBinding struct{ target Target }

// BindsMerchant is a MerchantBinding naming target.
func BindsMerchant(target Target) MerchantBinding { return MerchantBinding{target: target} }

func (b MerchantBinding) boundMerchant() Target { return b.target }

type merchantBound interface{ boundMerchant() Target }

// NamedMerchant is the merchant v's credential is bound to, when it is one of
// OpenRails' own.
func NamedMerchant(v Verified) (Target, bool) {
	b, ok := v.(merchantBound)
	if !ok {
		return Target{}, false
	}
	t := b.boundMerchant()
	return t, !t.MerchantID.IsZero()
}

// BindIdentity records a customer route's admitted identity in OpenRails' own
// context. Only the route gate calls it (TestBindersHaveOneSite).
func BindIdentity(ctx context.Context, c Identity) context.Context {
	return context.WithValue(ctx, identityKey{}, c)
}

// BindStaff records a merchant route's admitted identity. Only the route gate
// calls it.
func BindStaff(ctx context.Context, s Staff) context.Context {
	return context.WithValue(ctx, staffKey{}, s)
}

// BindRoot records a root-tier route's admitted identity. Only the route gate
// calls it.
func BindRoot(ctx context.Context, r Root) context.Context {
	return context.WithValue(ctx, rootKey{}, r)
}

// IdentityFromContext is a customer route's admitted identity.
func IdentityFromContext(ctx context.Context) (Identity, bool) {
	if ctx == nil {
		return Identity{}, false
	}
	c, ok := ctx.Value(identityKey{}).(Identity)
	return c, ok && c.Subject != ""
}

// StaffFromContext is a merchant route's admitted identity.
func StaffFromContext(ctx context.Context) (Staff, bool) {
	if ctx == nil {
		return Staff{}, false
	}
	s, ok := ctx.Value(staffKey{}).(Staff)
	return s, ok && s.Subject != "" && !s.Merchant.IsZero()
}

// ActorIdentity is who acted: the admitted staff member's subject, person or
// machine, or "unknown" when no staff identity is bound.
func ActorIdentity(ctx context.Context) string {
	if staff, ok := StaffFromContext(ctx); ok {
		return staff.Subject
	}
	return "unknown"
}

// RootFromContext is a root-tier route's admitted identity.
func RootFromContext(ctx context.Context) (Root, bool) {
	if ctx == nil {
		return Root{}, false
	}
	r, ok := ctx.Value(rootKey{}).(Root)
	return r, ok && r.Subject != "" && r.Route != ""
}
