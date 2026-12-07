package middleware

import (
	"net/http"
	"path"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/archivewire"
)

// IsMerchantBillingArchive recognizes the fixed archive route beneath an
// optional host mount prefix. The route still requires its permission;
// matching here grants no authority and exempts no other route from body caps.
func IsMerchantBillingArchive(r *http.Request) bool {
	return r != nil && r.URL != nil && r.URL.Path == path.Clean(r.URL.Path) && r.URL.RawPath == "" && strings.HasSuffix(r.URL.Path, "/v1/billing-archive")
}

func isMerchantArchiveImport(r *http.Request) bool {
	return IsMerchantBillingArchive(r) && r.Method == http.MethodPost
}

func requestBodyLimit(r *http.Request, ordinary int64) int64 {
	if isMerchantArchiveImport(r) && ordinary == DefaultMaxBodyBytes {
		return archivewire.MaxBytes
	}
	if isUsagePost(r, "/v1/usage/sync") && ordinary == DefaultMaxBodyBytes {
		return billing.MaxSyncBodyBytes
	}
	if (isUsagePost(r, "/v1/usage/events") || isUsagePost(r, "/v1/usage/raw") || isUsagePost(r, "/v1/usage/backfills")) && ordinary == DefaultMaxBodyBytes {
		return billing.MaxUsageEventBytes
	}
	return ordinary
}

// isUsagePost is a POST to a usage intake route: a stream's sync, which
// carries up to billing.MaxUsageEventBytes of events with its holds and
// views, or a batch of events.
func isUsagePost(r *http.Request, route string) bool {
	return r != nil && r.URL != nil && r.Method == http.MethodPost && r.URL.Path == path.Clean(r.URL.Path) && r.URL.RawPath == "" &&
		strings.HasSuffix(r.URL.Path, route)
}
