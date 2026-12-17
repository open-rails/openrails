package routes

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchants"
)

// ResolveExistingCustomer shares ordinary customer authority resolution, but
// never calls admission: no customer creation, issuer reassignment or network
// enrollment can be a side effect of proving the existing customer.
func ResolveExistingCustomer(ctx context.Context, logger *slog.Logger, rt *app.Runtime, authority auth.Authenticator, verified auth.Verified) (billing.CustomerProof, error) {
	refused := func(err error) (billing.CustomerProof, error) { return billing.CustomerProof{}, err }
	if rt == nil || IsNilAuth(authority) {
		return refused(auth.ErrUnavailable)
	}
	if verified == nil {
		return refused(auth.ErrUnauthenticated)
	}
	if err := checkCustomerCredential(ctx, verified); err != nil {
		return refused(err)
	}
	id, err := identityOf(verified)
	if err != nil {
		return refused(err)
	}
	if !billingauth.Interactive(id) {
		return refused(billingauth.Refusal(billing.CodeInvokerScopedPrincipal))
	}
	customer, ok := parseCanonicalCustomerID(id.Subject)
	if !ok {
		return refused(billingauth.Refusal(billing.CodeAuthenticationRequired))
	}
	// OAuth customer proof is explicit even when the host declares this issuer.
	// Native sessions have no OAuth scope capability. Console/resource tokens
	// without customer self scope must not become merchant-side link proof.
	if !hasSelfScope(verified, false) {
		return refused(billingauth.Refusal(billing.CodePermissionRequired))
	}
	env := &Env{Runtime: rt, live: liveMerchantUncached(rt), Log: logger}
	target, err := env.boundMerchant(ctx, authority, verified, id)
	if err != nil {
		return refused(err)
	}
	owner, err := customerIssuer(ctx, authority, verified, id)
	if err != nil {
		return refused(err)
	}
	if !owner.self {
		return refused(billingauth.Refusal(billing.CodePermissionRequired))
	}
	issuer, err := db.ExistingCustomer(ctx, rt.DB.GenDirectory(), target.MerchantID.UUID(), customer.UUID(), owner.issuer)
	if err != nil {
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return refused(billingauth.Refusal(billing.CodeResourceNotFound))
		case errors.Is(err, db.ErrCustomerIssuerMismatch):
			return refused(billingauth.Refusal(billing.CodeCustomerIssuerMismatch))
		default:
			return refused(errors.Join(auth.ErrUnavailable, err))
		}
	}
	// Storage may wait. Recheck live source and merchant policy before handing
	// the binding to the consumer; no original request is authenticated again.
	current, err := env.boundMerchant(ctx, authority, verified, id)
	if err != nil {
		return refused(err)
	}
	if current.MerchantID != target.MerchantID {
		return refused(billingauth.Refusal(billing.CodeMerchantUnresolved))
	}
	if err := checkCustomerCredential(ctx, verified); err != nil {
		return refused(err)
	}
	return billing.CustomerProof{MerchantID: target.MerchantID, CustomerID: customer, Issuer: issuer}, nil
}

// liveMerchantUncached checks merchant liveness directly against the directory
// table without consulting the TTL cache so authoritative customer proof
// resolution immediately reflects merchant deletion or suspension.
func liveMerchantUncached(rt *app.Runtime) func(context.Context, billing.MerchantID) (bool, error) {
	return func(ctx context.Context, id billing.MerchantID) (bool, error) {
		if rt == nil || rt.DB == nil {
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

func checkCustomerCredential(ctx context.Context, verified auth.Verified) (err error) {
	checker, ok := verified.(auth.CredentialChecker)
	if !ok {
		return auth.ErrForbidden
	}
	defer func() {
		if recover() != nil {
			err = errors.Join(auth.ErrUnavailable, fault("credential checker panicked"))
		}
	}()
	return checker.CheckCredential(ctx)
}
