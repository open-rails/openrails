package service

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// catalogApplyTx holds the transaction-scoped state active during a catalog
// mutation or document application. Stored by value on Service so scoping to a
// nested transaction copies it cleanly.
type catalogApplyTx struct {
	tx            *db.DB
	localOnly     bool
	writeLocked   bool
	committedWork *[]func(context.Context, *Service)
	preparedLinks map[[2]string]map[string]map[string]string
	// preparedProviders are an application's provider prices, read from their
	// providers.
	preparedProviders map[[2]string]*providerPrice
	// keyChanges collects the key changes of existing products made inside a
	// catalog application, for its receipt.
	keyChanges *[]billing.EntitlementChange
	// before is the catalog as the mutation found it, under its lock.
	before catalogState
	// applying marks a document application, the writer of a merchant whose
	// catalog comes from a file.
	applying bool
	// source is where the merchant's catalog comes from, read under the
	// catalog lock.
	source billing.CatalogSource
	// applicationID is the application's id, for its history.
	applicationID string
	// renames are the key renames the mutation made, which history records as
	// renames, not as a removal and an addition.
	renames []catalogKeyRename
}

// Service is the exported, in-process billing API.
//
// It is intended for embedded hosts that want to call billing logic directly, without going
// through the HTTP handlers. The standalone HTTP server should treat its routes as thin
// adapters over this API.
type Service struct {
	rt      *app.Runtime
	catalog catalogApplyTx
	Log     *slog.Logger
}

func New(logger *slog.Logger, rt *app.Runtime) (*Service, error) {
	if rt == nil {
		return nil, fmt.Errorf("billing service: runtime is nil")
	}
	if rt.MoneyService == nil {
		return nil, fmt.Errorf("billing service: money service unavailable")
	}
	if rt.EntitlementService == nil {
		return nil, fmt.Errorf("billing service: entitlement service unavailable")
	}
	return &Service{rt: rt, Log: logger}, nil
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
