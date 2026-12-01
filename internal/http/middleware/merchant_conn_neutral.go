package middleware

import (
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/http/router"
)

// MerchantDBConnMW pins a merchant-scoped DB connection for the request (the
// `openrails.merchant_id` GUC), runs the chain, then releases it, resetting
// the GUC. See db.WithMerchantConn for what the pin scopes. Every route that
// reaches it resolved its merchant first: its gate, or the request itself on
// a public route.
func MerchantDBConnMW(database *db.DB) router.Middleware {
	return func(next router.Handler) router.Handler {
		return func(r *request.Request) {
			if database == nil {
				next(r)
				return
			}
			ctx, release, err := database.WithMerchantConn(r.Request.Context())
			if err != nil {
				r.APIError(api.Coded(billing.CodeInternalError, "").WithCause(fmt.Errorf("merchant db connection setup failed: %w", err)))
				return
			}
			defer release()
			r.Request = r.Request.WithContext(ctx)
			next(r)
		}
	}
}
