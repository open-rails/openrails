package service

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// Service is the exported, in-process billing API.
//
// It is intended for embedded hosts that want to call billing logic directly, without going
// through the HTTP handlers. The standalone HTTP server should treat its routes as thin
// adapters over this API.
type Service struct {
	rt  *app.Runtime
	Log *slog.Logger
}

func New(logger *slog.Logger, rt *app.Runtime) (*Service, error) {
	if rt == nil {
		return nil, fmt.Errorf("billing service: runtime is nil")
	}
	if rt.Collector == nil {
		return nil, fmt.Errorf("billing service: collector unavailable")
	}
	if rt.EntitlementService == nil {
		return nil, fmt.Errorf("billing service: entitlement service unavailable")
	}
	return &Service{rt: rt, Log: logger}, nil
}

// For returns the singleton *Service cached on rt, constructing it once on
// first call without per-request heap allocation.
func For(logger *slog.Logger, rt *app.Runtime) (*Service, error) {
	if rt == nil {
		return nil, fmt.Errorf("billing service: runtime is nil")
	}
	v, err := rt.CachedBillingService(func() (any, error) {
		l := logger
		if l == nil {
			l = rt.Log
		}
		return New(l, rt)
	})
	if err != nil {
		return nil, err
	}
	return v.(*Service), nil
}

func (s *Service) now() time.Time { return timeutil.FirstClock(s.rt.Clock).Now() }

var ErrInsufficientCredits = ledger.ErrInsufficientCredits

// ErrIdempotencyKeyReused is the money-write refusal a caller can act on: the
// key already committed, and THIS retry carries different charging terms.
// It is re-exported here because the rule lives in internal/ — a host
// could see the failure but not name it, so it could not tell a caller bug
// apart from an engine fault. Wrapped errors carry the detail
// (ledger.IdempotencyConflict: which field, committed vs retried).
var ErrIdempotencyKeyReused = ledger.ErrIdempotencyKeyReused

// ErrUsageOutsideIngestWindow refuses usage whose occurred_at is older than
// the ingest window or ahead of the clock.
var ErrUsageOutsideIngestWindow = ledger.ErrUsageOutsideIngestWindow
