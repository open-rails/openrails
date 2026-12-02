package routes

import (
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/http/router"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
)

// A public route takes no credential, so the request itself names the
// merchant whose rows it reads, through a wallet's Solana Pay document.
// That merchant replaces any pinned before the route, and opens nothing but
// the route's own answer.

// publicMerchant finds a public route's merchant, ahead of its connection.
func (e *Env) publicMerchant(route Route) []router.Middleware {
	if route.Merchant == MerchantInvoice || route.Merchant == MerchantCheckoutSession {
		return []router.Middleware{e.merchantByPaymentDocument(route)}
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

// pinPublic binds the merchant a public request named as the one it reads.
func pinPublic(r *httprequest.Request, id billing.MerchantID) {
	r.Request = r.Request.WithContext(merchant.WithID(r.Request.Context(), id))
}
