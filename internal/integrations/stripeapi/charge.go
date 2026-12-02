package stripeapi

import (
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
)

// chargeRequest names the durable admission needed by a charge-capable POST.
// An unknown operation key for such a request is a local refusal.
func chargeRequest(req *http.Request) (string, bool) {
	if req.Method != http.MethodPost {
		return "", false
	}
	key := req.Header.Get(IdempotencyKeyHeader)
	path := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
	if len(path) < 2 || path[0] != "v1" {
		return "", false
	}
	if len(path) == 2 {
		switch path[1] {
		case "payment_intents":
			return chargeIntentKey(strings.TrimPrefix(key, "engine:")), true
		case "charges", "subscriptions", "payment_links":
			return "", true
		case "invoices":
			form, ok := chargeForm(req)
			return chargeIntentKey(strings.TrimSuffix(key, ":invoice")), !ok || form.Get("auto_advance") != "false"
		}
	}
	if len(path) == 3 {
		switch path[1] {
		case "subscriptions":
			form, ok := chargeForm(req)
			charges := !ok || form.Get("proration_behavior") == "always_invoice" || form.Get("billing_cycle_anchor") == "now" || form.Get("payment_behavior") == "error_if_incomplete"
			return chargeIntentKey(strings.TrimSuffix(key, ":update")), charges
		case "checkout":
			if path[2] == "sessions" {
				form, _ := chargeForm(req)
				id, err := billing.ParseCollectionAttemptID(form.Get("metadata[order_attempt_id]"))
				if err != nil {
					return "", true
				}
				return "charge_authority:stripe_checkout:" + id.UUID().String(), true
			}
		}
	}
	if len(path) == 4 {
		switch {
		case path[1] == "invoices" && path[3] == "pay":
			return chargeIntentKey(strings.TrimSuffix(key, ":pay")), true
		case path[1] == "invoices" && path[3] == "finalize":
			form, ok := chargeForm(req)
			return chargeIntentKey(strings.TrimSuffix(key, ":finalize")), !ok || form.Get("auto_advance") != "false"
		case path[1] == "payment_intents" && (path[3] == "confirm" || path[3] == "capture"):
			return "", true
		}
	}
	return "", false
}

func chargeIntentKey(raw string) string {
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return ""
	}
	return "provider_intent:" + id.String()
}

func chargeForm(req *http.Request) (url.Values, bool) {
	if req.GetBody == nil {
		return nil, req.Body == nil || req.Body == http.NoBody
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, false
	}
	defer body.Close()
	const maxForm = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(body, maxForm+1))
	if err != nil || len(raw) > maxForm {
		return nil, false
	}
	form, err := url.ParseQuery(string(raw))
	return form, err == nil
}
