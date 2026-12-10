package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

const publicPricingMaxAge = "public, max-age=60"

// GetPublicPricing serves GET /v1/merchants/{slug}/pricing without a
// credential: only active non-archived products and buyer-safe fixed prices
// for the active merchant named by slug.
func GetPublicPricing(r *httprequest.Request) {
	svc, ok := catalogManager(r)
	if !ok {
		return
	}
	doc, err := svc.GetPublicPricing(r.Request.Context(), strings.TrimSpace(r.Param("slug")))
	if err != nil {
		writeRefusal(r, err, "public pricing read failed")
		return
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		r.ErrorCode(billing.CodeInternalError, "failed to encode public pricing")
		return
	}
	sum := sha256.Sum256(encoded)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	r.SetHeader("Cache-Control", publicPricingMaxAge)
	r.SetHeader("ETag", etag)
	if etagMatches(r.Request.Header.Values("If-None-Match"), etag) {
		r.Status(http.StatusNotModified)
		return
	}
	r.SetHeader("Content-Type", "application/json")
	r.Status(http.StatusOK)
	_, _ = r.Writer().Write(encoded)
}

// etagMatches evaluates RFC 9110 §13.1.2 If-None-Match weak comparison against
// etag across all header lines and comma-delimited entity-tags.
func etagMatches(values []string, etag string) bool {
	want := strings.TrimPrefix(strings.TrimSpace(etag), "W/")
	for _, header := range values {
		for part := range strings.SplitSeq(header, ",") {
			candidate := strings.TrimSpace(part)
			if candidate == "" {
				continue
			}
			if candidate == "*" {
				return true
			}
			if strings.TrimPrefix(candidate, "W/") == want {
				return true
			}
		}
	}
	return false
}
