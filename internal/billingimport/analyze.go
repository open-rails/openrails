package billingimport

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/logx"
)

// A fresh merchant's tables fill faster than autovacuum analyzes them, and a
// planner that believes them empty scans a PSP's rows where its unique index
// finds one. So each process analyzes the tables books fill once the rows it
// landed since its last analyze reach the larger of analyzeMinRows and the
// rows it landed before it: at a thousand rows, two thousand, four thousand...
const analyzeMinRows = 1000

// analyzeBookTables are the tables a book fills in bulk. An autovacuum
// holding one yields to it.
const analyzeBookTables = `ANALYZE billing.customers, billing.customer_contacts, billing.psp_customers,
 billing.payment_methods, billing.payment_method_versions, billing.subscriptions, billing.subscription_changes,
 billing.subscription_cancellations, billing.subscription_mrr, billing.psp_reads, billing.product_access, billing.import_records`

// analyzeTimeout bounds the analyze a book's response waits for.
const analyzeTimeout = time.Minute

// landedRows counts one database's landed rows between analyzes.
type landedRows struct {
	mu            sync.Mutex
	since, before int
}

type landedKey struct {
	pool   *pgxpool.Pool
	schema string
}

var landedByDatabase sync.Map // landedKey -> *landedRows

// due counts n more rows and reports whether they bring an analyze due.
func (r *landedRows) due(n int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.since += n
	if r.since < max(analyzeMinRows, r.before) {
		return false
	}
	r.before += r.since
	r.since = 0
	return true
}

// refreshStatistics counts a committed book's rows and analyzes the tables
// books fill when they are due. A failure is logged: the book has landed.
func refreshStatistics(ctx context.Context, logger *slog.Logger, database *db.DB, rows int) {
	pool := database.DataPool()
	if pool == nil || rows < 1 {
		return
	}
	counter, _ := landedByDatabase.LoadOrStore(landedKey{pool.Raw(), pool.Schema()}, &landedRows{})
	if !counter.(*landedRows).due(rows) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), analyzeTimeout)
	defer cancel()
	// Maintenance, not a merchant's statement: on the pool, outside any
	// transaction.
	if _, err := database.GenDirectory().DBTX().Exec(ctx, analyzeBookTables); err != nil {
		logx.Or(logger).WarnContext(ctx, "billing import: analyze the tables books fill", "error", err)
	}
}
