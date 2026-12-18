package engine

import (
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/http/middleware"
	"github.com/open-rails/openrails/internal/http/router"
	httproutes "github.com/open-rails/openrails/internal/http/routes"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/paymentpage"
)

// serveCheckout builds the payment page Config.CheckoutOrigin declares, from
// assets. An origin that is not its own, or assets without the page, are
// refused alone and reported; nil assets issue pay URLs without serving the
// page.
func (e *Engine) serveCheckout(cfg billing.Config, declarations []billing.MerchantDeclaration, assets fs.FS) {
	if strings.TrimSpace(cfg.CheckoutOrigin) == "" {
		return
	}
	forbidden := []string{cfg.PublicURL}
	for _, m := range declarations {
		forbidden = append(forbidden, m.Issuer)
	}
	rt := e.App.Runtime
	origin, err := paymentpage.Origin(cfg.CheckoutOrigin, forbidden...)
	if err != nil {
		rt.Refuse("checkout_origin", fmt.Errorf("%w; no payment page is served and invoices get no pay URL", err))
		return
	}
	if assets == nil {
		rt.SetCheckoutOrigin(origin)
		e.checkoutOrigin = origin
		return
	}
	limiter := middleware.RateLimitHTTPDynamic(e.Log, rt.EffectiveConfig, rt.AbuseState, rt.CaptchaStore, rt.TrustedProxies)
	if e.checkoutOrigin, e.checkout, err = newPaymentPage(rt, origin, assets, nil, limiter); err != nil {
		rt.Refuse("checkout_assets", fmt.Errorf("%w; no payment page is served and invoices get no pay URL", err))
	}
}

// newPaymentPage builds the capability-bound hosted invoice payment page
// surface. The caller validates the origin against its identity and API origins
// before publishing this handler or starting engine workers.
func newPaymentPage(rt *app.Runtime, origin string, assets fs.FS, issuers []string, limiter func(http.Handler) http.Handler) (string, http.Handler, error) {
	if u, err := url.Parse(origin); err != nil || u.Host == "" {
		return "", nil, fmt.Errorf("checkout origin %q", origin)
	}
	page, err := paymentpage.Page(assets)
	if err != nil {
		return "", nil, err
	}
	mux := &router.Table{Log: rt.Log}
	httproutes.RegisterPaymentPageRoutes(router.NewMux(mux, "", rt), rt, httproutes.Options{Capabilities: &billing.Capabilities{RouteGroups: map[string]bool{}, Features: map[string]bool{"network": rt.NetworkEnabled()}}})
	if rt.NetworkEnabled() {
		httproutes.RegisterNetworkRoutes(router.NewMux(mux, "/v1/network", rt), rt)
	}
	store := paymentpage.NewStore(rt.DB)
	mux.Handle("GET /pay/{invoice_id}", page)
	mux.Handle("GET /assets/{file...}", page)
	mux.Handle("GET "+paymentpage.ApplePayDomainAssociationPath, paymentpage.ApplePayDomainAssociation())
	handler := middleware.ChainHTTP(mux.Handler(),
		middleware.RecoverHTTP(rt.Log), middleware.RequestLogHTTP(rt.Log, rt.TrustedProxies),
		paymentpage.HeadersHTTPDynamic(dynamicPaymentPagePolicy(rt, store, issuers)),
		middleware.RequestLimitsHTTP(middleware.DefaultMaxBodyBytes), billingauth.ExplicitCredentials,
		paymentpage.ResolveHTTP(rt.Log, store, rt.Clock.Now), limiter,
	)
	rt.SetCheckoutOrigin(origin)
	return origin, handler, nil
}

func dynamicPaymentPagePolicy(rt *app.Runtime, store *paymentpage.Store, issuers []string) func(*http.Request) (paymentpage.Policy, []string) {
	type policyKey struct {
		captcha        string
		nmiEnvironment billing.Environment
	}
	var (
		mu    sync.RWMutex
		cache = map[policyKey]paymentpage.Policy{}
	)
	return func(r *http.Request) (paymentpage.Policy, []string) {
		var key policyKey
		if eff := rt.EffectiveConfig(); eff != nil && config.CaptchaEnabled(eff.Captcha) {
			key.captcha = config.CaptchaProvider(eff.Captcha)
		}
		var origins []string
		if rt.Merchants != nil {
			mid, embedded := store.PageMerchant(r)
			if !mid.IsZero() {
				ctx := merchant.WithID(r.Context(), mid)
				psps, err := rt.Merchants.ActivePSPScopesForRail(ctx, mid, string(models.RailNMI))
				if err != nil {
					rt.Log.WarnContext(ctx, "payment page: cannot read the merchant's NMI PSPs", logx.Err(err), "merchant_id", mid.String())
				}
				for _, psp := range psps {
					if psp.Environment == string(billing.EnvironmentSandbox) {
						key.nmiEnvironment = billing.EnvironmentSandbox
						break
					}
				}
				if embedded {
					if origins, err = rt.EmbedOrigins(ctx, mid); err != nil {
						rt.Log.WarnContext(ctx, "payment page: cannot read the merchant's embed origins", logx.Err(err), "merchant_id", mid.String())
					}
				}
			}
		}
		mu.RLock()
		policy, ok := cache[key]
		mu.RUnlock()
		if ok {
			return policy, origins
		}
		policy = paymentpage.ContentSecurityPolicy(rt.Custodians, key.nmiEnvironment, key.captcha, issuers...)
		mu.Lock()
		cache[key] = policy
		mu.Unlock()
		return policy, origins
	}
}

// CheckoutPage is the payment page's origin and handler: serve the handler
// only on that origin (openrailsgin.CheckoutOrigin does). "" and nil when
// Config declares none or refused it; the origin and a nil handler without
// Deps.CheckoutAssets.
func (e *Engine) CheckoutPage() (origin string, handler http.Handler) {
	return e.checkoutOrigin, e.checkout
}
