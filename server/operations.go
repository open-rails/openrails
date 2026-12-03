package server

import (
	"context"
	"net/http"

	"github.com/open-rails/openrails/billing"
)

// Operator operations with no HTTP route: the openrails CLI calls them, and a
// hosted product may build its own operator pages on them.

// ListWorkerHealth is each background job kind as River's tables hold it,
// with the verbatim error text, which can name any merchant's records. The
// metrics listener's /metrics carries the same as gauges.
func (s *Server) ListWorkerHealth(ctx context.Context) ([]billing.WorkerHealth, error) {
	return s.graph.Runtime.ListWorkerHealth(ctx)
}

// UnlockAdminLockout ends a person's lockout from administrative operations
// (the per-administrator operation limits) and resets their counters. actor is
// the issuer-qualified key ("<issuer>|<subject>") logged by the limiter.
// Without Redis a lockout lives in the process that imposed it.
func (s *Server) UnlockAdminLockout(ctx context.Context, actor string) error {
	return s.surface.UnlockAdminLockout(ctx, actor, "operator")
}

// MetricsHandler is the operator's Prometheus GET /metrics, which Run and
// Serve listen on at Config.MetricsPort. Never mount it on a public listener.
func (s *Server) MetricsHandler() http.Handler { return s.surface.MetricsHandler() }
