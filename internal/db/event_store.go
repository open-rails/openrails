package db

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
)

// SetEventStore binds the event store (Deps.ClickHouse) every handle derived
// from d reads usage through; nil leaves usage off.
func (d *DB) SetEventStore(store *eventstore.Store) {
	if d == nil {
		return
	}
	if d.river == nil {
		d.river = &runtimeBinding{}
	}
	d.river.mu.Lock()
	defer d.river.mu.Unlock()
	d.river.events = store
}

// EventStore is the bound event store; nil without one.
func (d *DB) EventStore() *eventstore.Store {
	if d == nil || d.river == nil {
		return nil
	}
	d.river.mu.RLock()
	defer d.river.mu.RUnlock()
	return d.river.events
}

// EventStoreOf is the event store bound to the DB whose transaction q runs
// in; nil outside one, or without a store.
func EventStoreOf(q *gen.Queries) *eventstore.Store {
	if q == nil {
		return nil
	}
	tx, ok := q.DBTX().(schemaTx)
	if !ok || tx.river == nil {
		return nil
	}
	tx.river.mu.RLock()
	defer tx.river.mu.RUnlock()
	return tx.river.events
}

// ErrUsageTotalOverflow matches a posting refused because a usage total is
// past what OpenRails counts: its usage.total_overflow incident reports it,
// and only its account waits.
var ErrUsageTotalOverflow = errors.New("usage total past what OpenRails counts")

// UsageLedger posts the usage the event store took and what running charges
// accrued. The runtime binds the money service, so code holding only a
// transaction (wallet grants, a merchant purge, a usage delivery) reaches it.
type UsageLedger interface {
	// PostUsage posts, at now, what a customer's usage and running charges
	// in a currency cost and the balance has not taken: the usage that
	// occurred before cut (all of it with a zero cut) and the running
	// charges through through (none with a zero through), into the period's
	// usage invoice. issue posts everything and issues that invoice.
	PostUsage(ctx context.Context, q *gen.Queries, merchant, customer uuid.UUID, currency string, cut, through, now time.Time, issue bool) (bool, error)
	// PendingUsage is what a customer's usage in a currency costs that no
	// posting took.
	PendingUsage(ctx context.Context, q *gen.Queries, merchant, customer uuid.UUID, currency string) (int64, error)
	// IssueAllowanceCredit issues, at now, the grants a customer's credit
	// allowances in a unit owe it: the windows its usage was stamped in, and
	// with current the window now falls in. idle reports an account it found
	// with nothing queued: the transaction posts none of its usage.
	IssueAllowanceCredit(ctx context.Context, q *gen.Queries, merchant, customer uuid.UUID, unit string, now time.Time, current bool) (idle bool, err error)
}

// SetUsageLedger binds the usage ledger every handle derived from d reaches.
func (d *DB) SetUsageLedger(l UsageLedger) {
	if d == nil {
		return
	}
	if d.river == nil {
		d.river = &runtimeBinding{}
	}
	d.river.mu.Lock()
	defer d.river.mu.Unlock()
	d.river.usage = l
}

// UsageLedgerOf is the usage ledger bound to the DB whose transaction q runs
// in; nil outside one.
func UsageLedgerOf(q *gen.Queries) UsageLedger {
	if q == nil {
		return nil
	}
	tx, ok := q.DBTX().(schemaTx)
	if !ok || tx.river == nil {
		return nil
	}
	tx.river.mu.RLock()
	defer tx.river.mu.RUnlock()
	return tx.river.usage
}

// InTx is d bound to the transaction q runs in, so work queued through it
// commits with that transaction; d itself outside one.
func (d *DB) InTx(q *gen.Queries) *DB {
	if d == nil {
		return d
	}
	t := TxOf(q)
	if t == nil {
		return d
	}
	t.Log = d.Log
	return t
}

// TxOf is the handle of the transaction q runs in, with its bindings; nil
// outside one.
func TxOf(q *gen.Queries) *DB {
	if q == nil {
		return nil
	}
	tx, ok := q.DBTX().(schemaTx)
	if !ok {
		return nil
	}
	return &DB{pgtx: tx, rw: tx.rw, river: tx.river}
}
