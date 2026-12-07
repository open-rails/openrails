// Package sdktransport defines the thin in-process transport boundary between
// package openrails and the embedded engine, without importing engine,
// service, database, or auth packages.
package sdktransport

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"strings"

	"github.com/open-rails/openrails/billing"
)

// Shared route identifiers referenced by the SDK, read cache, and engine
// dispatcher.
const (
	RouteProducts      = "GET /v1/products"
	RoutePrices        = "GET /v1/prices"
	RouteCheck         = "POST /v1/entitlements/check"
	RouteConfiguration = "GET /v1/configuration"
	RouteStartCharge   = "POST /v1/usage-sessions"
	RouteStopCharge    = "POST /v1/usage-sessions/{reference}/stop"
)

// ErrOutsideTx refuses any operation other than UsageSessions().Start and Stop
// on a WithTx handle.
var ErrOutsideTx = errors.New("openrails: a WithTx handle runs only Charges().Start and Stop")

// Request describes one SDK operation invocation independent of HTTP vs
// in-process transport.
type Request struct {
	Route          string
	Args           []string
	IdempotencyKey string
	In             any
}

// Transport executes SDK operations against an in-process engine without
// leaking engine, service, or database types to the thin client.
type Transport interface {
	Do(ctx context.Context, req Request, outPtr any) error
	CheckOpen() error
	InTx() bool
	HasInvoker() bool
}

// JoinsTx reports whether route is permitted on a WithTx handle.
func JoinsTx(route string) bool {
	return route == RouteStartCharge || route == RouteStopCharge
}

// InvalidErr builds the canonical client-side "bad request" error so errors.Is
// matches billing.ErrInvalid identically across transports.
func InvalidErr(msg string) error {
	return &billing.StatusError{
		Status: http.StatusBadRequest,
		ErrorDetails: billing.ErrorDetails{
			Type:    billing.ErrorTypeInvalidRequest,
			Code:    billing.CodeInvalidParam,
			Message: msg,
		},
	}
}

// FillPath sets each {wildcard} of route to the next of args, escaped as one
// segment. A segment no path can carry, empty (a zero id) or a dot segment
// that path cleaning would remove, is refused before any I/O.
func FillPath(route string, args []string) (string, error) {
	segments := strings.Split(route, "/")
	next := 0
	for i, segment := range segments {
		name, ok := strings.CutPrefix(segment, "{")
		if !ok {
			continue
		}
		name = strings.TrimSuffix(name, "}")
		if next >= len(args) {
			return "", InvalidErr(name + " is required")
		}
		value := args[next]
		next++
		if value == "" || value == "." || value == ".." {
			return "", InvalidErr(name + " is required")
		}
		segments[i] = url.PathEscape(value)
	}
	return strings.Join(segments, "/"), nil
}

// Items is what a batch spends of its route's operation limit: its Items slice
// length, capped at billing.MaxBatchItems, or 1 for non-batch requests.
func Items(in any) int64 {
	v := reflect.Indirect(reflect.ValueOf(in))
	if v.Kind() == reflect.Struct {
		if f := v.FieldByName("Items"); f.IsValid() && f.Kind() == reflect.Slice {
			return int64(min(f.Len(), billing.MaxBatchItems))
		}
	}
	return 1
}
