package routes

import (
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/http/router"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
)

// A public route takes no credential, so the request itself names the
// merchant whose rows it reads, through a wallet's Solana Pay document or a
// merchant slug. That merchant replaces any pinned before the route, and opens
// nothing but the route's own answer.

// publicMerchant finds a public route's merchant, ahead of its connection.
func (e *Env) publicMerchant(route Route) []router.Middleware {
	switch route.Merchant {
	case MerchantInvoice, MerchantCheckoutSession:
		return []router.Middleware{e.merchantByPaymentDocument(route)}
	case MerchantSlug:
		return []router.Middleware{e.merchantBySlug(route)}
	}
	return nil
}

// directory reads the merchant directory, outside any merchant's connection.
func (e *Env) directory() *gen.Queries {
	var d *db.DB
	if e.Runtime != nil {
		d = e.Runtime.DB
	}
	return d.GenDirectory()
}

// merchantByPaymentDocument binds the wallet request to one live merchant.
func (e *Env) merchantByPaymentDocument(route Route) router.Middleware {
	return func(next router.Handler) router.Handler {
		return func(r *httprequest.Request) {
			raw := strings.TrimSpace(r.Param("id"))
			ctx := r.Request.Context()
			var owners []uuid.UUID
			var err error
			switch route.Merchant {
			case MerchantCheckoutSession:
				if id, parseErr := billing.ParseCheckoutSessionID(raw); parseErr == nil && !id.IsZero() {
					owners, err = e.directory().GetCheckoutSessionMerchant(ctx, id.UUID())
				}
			case MerchantInvoice:
				if id, parseErr := billing.ParseInvoiceID(raw); parseErr == nil && !id.IsZero() {
					owners, err = e.directory().GetInvoiceMerchant(ctx, id.UUID())
				}
			}
			switch {
			case err != nil:
				r.Log.ErrorContext(r.Request.Context(), "openrails: payment document merchant lookup failed", logx.Err(err), "route", route.Key())
				r.AbortCode(billing.CodeInternalError, "")
			case len(owners) != 1:
				r.AbortCode(billing.CodeResourceNotFound, "")
			default:
				pinPublic(r, billing.MerchantID(owners[0]))
				next(r)
			}
		}
	}
}

// merchantBySlug binds a public request naming {slug} to one active merchant.
// Bare "<slug>" resolves the live book; "<slug>:test" or "<slug>:live" selects
// that environment explicitly.
func (e *Env) merchantBySlug(route Route) router.Middleware {
	return func(next router.Handler) router.Handler {
		return func(r *httprequest.Request) {
			raw := strings.TrimSpace(r.Param("slug"))
			slug, env, _, parseErr := billing.ParseMerchantSelector(raw)
			if parseErr != nil || slug == "" {
				r.AbortAPIError(api.Coded(billing.CodeResourceNotFound, "merchant not found").WithParam("merchant"))
				return
			}
			dir := e.directory()
			if dir == nil {
				r.AbortCode(billing.CodeServiceUnavailable, "")
				return
			}
			row, err := dir.GetLiveMerchantBySlugAndEnvironment(r.Request.Context(), gen.GetLiveMerchantBySlugAndEnvironmentParams{
				Slug:        slug,
				Environment: string(env),
			})
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				r.AbortAPIError(api.Coded(billing.CodeResourceNotFound, "merchant not found").WithParam("merchant"))
			case err != nil:
				r.Log.ErrorContext(r.Request.Context(), "openrails: merchant slug lookup failed", logx.Err(err), "route", route.Key())
				r.AbortCode(billing.CodeInternalError, "")
			case row.Status != string(merchants.StatusActive):
				r.AbortAPIError(api.Coded(billing.CodeResourceNotFound, "merchant not found").WithParam("merchant"))
			default:
				pinPublic(r, billing.MerchantID(row.ID))
				next(r)
			}
		}
	}
}

// pinPublic binds the merchant a public request named as the one it reads.
func pinPublic(r *httprequest.Request, id billing.MerchantID) {
	r.Request = r.Request.WithContext(merchant.WithID(r.Request.Context(), id))
}
