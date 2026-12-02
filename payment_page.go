package openrails

import (
	"net/http"
)

// CheckoutPage is the payment page Config.CheckoutOrigin and
// Deps.CheckoutAssets declare: its origin, canonical, and its handler. Serve
// the handler only on the origin: openrailsgin.CheckoutOrigin does. Without
// Deps.CheckoutAssets the handler is nil and invoices still get pay URLs, for
// another host serving the checkout origin against the same billing
// database. "" and nil when none is declared, or the origin was refused (it
// must be its own, apart from PublicURL and every declared
// Issuer; Ready reports why).
//
// A merchant or customer prepares a pay URL through its invoice or checkout
// creation endpoint. The URL secret opens its named document on this origin.
// Merchant checkout.embed_origins settings control framing.
func (e *Engine) CheckoutPage() (origin string, handler http.Handler) {
	return e.engine.CheckoutPage()
}
