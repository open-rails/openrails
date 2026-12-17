package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/captcha"
	"github.com/open-rails/openrails/internal/config"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	billingservice "github.com/open-rails/openrails/internal/service"
)

// publicConfigMaxAge is how long a browser may reuse GET /v1/config. The
// document changes when the deployment does; its ETag makes a revalidation
// a 304.
const publicConfigMaxAge = "public, max-age=300"

// GetPublicConfig serves GET /v1/config, without a credential: what the
// mount serves, the currency and rail registries and the captcha. It names no
// merchant, so every caller reads the same document and a cache may share it.
func GetPublicConfig(capabilities billing.Capabilities) func(*httprequest.Request) {
	return func(r *httprequest.Request) {
		doc := PublicConfigDocument(r.State, capabilities)
		encoded, err := json.Marshal(doc)
		if err != nil {
			r.ErrorCode(billing.CodeInternalError, "failed to encode the configuration")
			return
		}
		sum := sha256.Sum256(encoded)
		etag := `"` + hex.EncodeToString(sum[:]) + `"`
		r.SetHeader("Cache-Control", publicConfigMaxAge)
		r.SetHeader("ETag", etag)
		if r.Header("If-None-Match") == etag {
			r.Status(http.StatusNotModified)
			return
		}
		r.SuccessJSON(doc)
	}
}

// GetCustomerConfig serves GET /v1/me/config: the payment setup and the
// public name of the merchant the customer's credential is bound to.
//
// Every value is public by nature (an NMI Collect.js key, a Basis Theory
// public application key). That is enforced structurally by
// merchants.publicRailProfiles, a whitelist of settings keys: merchant
// SECRETS live in the secret store, which this path never opens, and a
// settings key that is not on the whitelist cannot reach the response at all.
func GetCustomerConfig(r *httprequest.Request) {
	mid, ok := merchant.FromContext(r.Request.Context())
	if !ok || r.State == nil || r.State.Merchants == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "merchant configuration is unavailable")
		return
	}
	doc, err := billingservice.CustomerConfigFor(r.Request.Context(), r.State, r.Log, mid, r.ClientCountry())
	if err != nil {
		if errors.Is(err, billingservice.ErrCustomerConfigUnavailable) {
			r.ErrorCode(billing.CodeServiceUnavailable, "merchant configuration is unavailable")
			return
		}
		r.ErrorCode(billing.CodeInternalError, "failed to load customer configuration")
		return
	}
	// A document listing a temporarily unavailable PSP is never stored: the
	// next request may find it available.
	cache := "private"
	if degraded(doc.Payment) {
		cache = "no-store"
	}
	r.SetHeader("Cache-Control", cache)
	r.SuccessJSON(doc)
}

// PublicConfigDocument is GET /v1/config on a mount reporting capabilities:
// the configuration every merchant of the deployment shares.
func PublicConfigDocument(rt *app.Runtime, capabilities billing.Capabilities) billing.PublicConfig {
	caps := billing.Capabilities{
		RouteGroups: maps.Clone(capabilities.RouteGroups),
		Features:    maps.Clone(capabilities.Features),
	}
	if rt != nil {
		if caps.Features == nil {
			caps.Features = map[string]bool{}
		}
		caps.Features["solana_rebilling"] = rt.SolanaRebillingArmed()
		if caps.RouteGroups["merchant_config"] {
			caps.Features["deployment_config_edits"] = rt.DeploymentConfigManageable()
		}
	}
	doc := billing.PublicConfig{Capabilities: caps, Currencies: catalog.Currencies(), Rails: merchants.RailDefinitions(), Usage: rt != nil && rt.EventStore != nil}
	if eff := rt.EffectiveConfig(); eff != nil {
		doc.PublicURL = sanitizePublicURL(eff.PublicURL)
		if config.CaptchaEnabled(eff.Captcha) {
			cfg := eff.Captcha
			doc.Captcha = &billing.CaptchaConfig{
				Provider: config.CaptchaProvider(cfg), SiteKey: strings.TrimSpace(cfg.SiteKey), ScriptURL: config.CaptchaScriptURL(cfg),
				Action: config.CaptchaAction, TokenHeader: captcha.TokenHeader,
			}
		}
	}
	return doc
}

func sanitizePublicURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return ""
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = strings.TrimRight(u.RawPath, "/")
	return u.String()
}

func degraded(cfg billing.PaymentConfig) bool {
	for _, psp := range cfg.PSPs {
		if psp.Status != "" {
			return true
		}
	}
	return false
}
