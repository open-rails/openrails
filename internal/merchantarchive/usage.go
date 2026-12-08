package merchantarchive

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/archivewire"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
)

// The archive's event store section is the merchant's usage in ClickHouse
// (eventStoreTables), after every table of PostgreSQL. Export writes it from
// the deployment's store; a deployment without one exports none (what posting
// needs is PostgreSQL's). Restore needs a store for archived usage: once
// beginRestore has verified under the merchant row lock that PostgreSQL holds
// no book and no completed restore receipt for the merchant, any leftover
// ClickHouse usage is treated as an orphan of a crashed restore, deleted before
// insertion, and discarded again when the restore fails.

const eventStorePrefix = "event_store."

type eventStoreTable struct {
	name    string
	columns int            // including leading merchant_id
	text    map[int]string // the text the screen reads; an event is application metadata
}

// eventStoreTables lists the ClickHouse archive tables in wire order, with
// the columns the store archives.
var eventStoreTables = func() []eventStoreTable {
	out := make([]eventStoreTable, 0, len(eventstore.ArchiveTables))
	for _, table := range eventstore.ArchiveTables {
		names, text := eventstore.ArchiveColumns(table)
		t := eventStoreTable{name: eventStorePrefix + table, columns: 1 + len(names), text: map[int]string{}}
		for i, name := range names {
			if text[i] {
				t.text[1+i] = name
			}
		}
		out = append(out, t)
	}
	return out
}()

// inspect screens one row of t as inspect screens a table's.
func (t eventStoreTable) inspect(values []*string) error {
	if len(values) != t.columns {
		return fmt.Errorf("invalid row width for %s: got %d, want %d", t.name, len(values), t.columns)
	}
	for i, column := range t.text {
		if v := values[i]; v != nil && !safeText(*v) {
			return fmt.Errorf("%s.%s: %w", t.name, column, errText)
		}
	}
	return nil
}

func eventStoreTableIndex(name string) int {
	for i, t := range eventStoreTables {
		if t.name == name {
			return i
		}
	}
	return -1
}

func exportUsage(ctx context.Context, database *db.DB, _ *gen.Queries, id billing.MerchantID, w *archivewire.Writer) error {
	store := database.EventStore()
	if store == nil {
		return nil
	}
	current, merchantID := "", id.String()
	return store.ExportUsage(ctx, func(table string, values []*string) error {
		name := eventStorePrefix + table
		idx := eventStoreTableIndex(name)
		if idx < 0 {
			return &Error{Code: "unsupported_state", Table: name, Count: 1, Err: fmt.Errorf("unknown event store archive table %q", name)}
		}
		if name != current {
			if err := w.Table(name); err != nil {
				return err
			}
			current = name
		}
		row := append([]*string{&merchantID}, values...)
		if err := eventStoreTables[idx].inspect(row); err != nil {
			return &Error{Code: "unsupported_state", Table: name, Count: 1, Err: err}
		}
		return w.Row(row)
	})
}

// usageRestore buffers an archive's usage and inserts it, table by table.
type usageRestore struct {
	store    *eventstore.Store
	table    string
	rows     [][]*string
	cleared  bool
	inserted bool
}

// restoreBatch is how many archived rows one insert takes.
const restoreBatch = 5000

// restoringUsage prepares a restore's usage into the deployment's store.
func restoringUsage(_ context.Context, database *db.DB) (*usageRestore, error) {
	return &usageRestore{store: database.EventStore()}, nil
}

// clearOrphan deletes leftover ClickHouse usage for a merchant whose
// PostgreSQL book is empty and has no completed restore receipt (verified by
// beginRestore under the merchant row lock). Such rows can only come from a
// prior restore whose process exited after writing to ClickHouse and before
// PostgreSQL committed.
func (u *usageRestore) clearOrphan(ctx context.Context) error {
	if u.store == nil || u.cleared {
		return nil
	}
	has, err := u.store.HasUsage(ctx)
	if err != nil {
		return err
	}
	if has {
		if err := u.store.DeleteMerchant(ctx); err != nil {
			return err
		}
	}
	u.cleared = true
	return nil
}

func (u *usageRestore) add(ctx context.Context, name string, values []*string) error {
	if u.store == nil {
		return &Error{Code: "unsupported_state", Table: name, Count: 1, Err: billing.ErrEventStoreRequired}
	}
	table := strings.TrimPrefix(name, eventStorePrefix)
	if len(u.rows) > 0 && (table != u.table || len(u.rows) >= restoreBatch) {
		if err := u.flush(ctx); err != nil {
			return err
		}
	}
	u.table = table
	// The reader checked the leading merchant_id; the store takes the rest.
	u.rows = append(u.rows, values[1:])
	return nil
}

func (u *usageRestore) flush(ctx context.Context) error {
	if err := u.clearOrphan(ctx); err != nil {
		return err
	}
	if len(u.rows) == 0 {
		return nil
	}
	u.inserted = true
	table := u.table
	err := u.store.ImportUsage(ctx, table, u.rows)
	u.rows = nil
	if err != nil && (strings.HasPrefix(err.Error(), "eventstore: archived ") || strings.HasPrefix(err.Error(), "eventstore: invalid archived ")) {
		return &Error{Code: "invalid_artifact", Table: eventStorePrefix + table, Err: err}
	}
	return err
}

// discard runs even after the request has been canceled. The merchant row
// lock serializes cleanup against another restore, and a completed receipt
// means the usage belongs to a committed restore, possibly this one after a
// lost commit reply.
func (u *usageRestore) discard(ctx context.Context, database *db.DB, id billing.MerchantID) error {
	if !u.inserted {
		return nil
	}
	ctx, cancel := db.DetachedWriteContext(ctx, 30*time.Second)
	defer cancel()
	tx, err := database.DataPool().Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := gen.New(tx)
	if _, err := q.LockBillingRestoreTarget(ctx, id.UUID()); err != nil {
		return err
	}
	completed, err := q.HasCompletedBillingRestore(ctx, id.UUID())
	if err != nil || completed {
		return err
	}
	return u.store.DeleteMerchant(ctx)
}
