package merchantarchive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/archivewire"
	"github.com/open-rails/openrails/internal/catalogrev"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/intents/wake"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantarchive/contract"
	"github.com/open-rails/openrails/internal/modules/money/books"
	"github.com/open-rails/openrails/internal/paymentlog"
)

type Result struct {
	MerchantID string `json:"merchant_id"`
	Digest     string `json:"digest"`
	Rows       int64  `json:"rows"`
	Replayed   bool   `json:"replayed"`
}

type Error struct {
	Code  string
	Table string
	Count int64
	Err   error
}

func (e *Error) Error() string {
	if e.Table != "" {
		return fmt.Sprintf("merchant archive %s: %s (%d rows)", e.Code, e.Table, e.Count)
	}
	return "merchant archive " + e.Code
}
func (e *Error) Unwrap() error { return e.Err }

func classify(err error) error {
	if err == nil {
		return nil
	}
	var archiveErr *Error
	if errors.As(err, &archiveErr) {
		return err
	}
	code := "database"
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "55000":
			code = "not_empty"
		case "23514", "23503", "23505", "23502":
			code = "integrity"
		case "P0002":
			code = "merchant_mismatch"
		}
	}
	return &Error{Code: code, Err: err}
}

// Export writes a consistent snapshot. The caller must discard a partial
// artifact on error; only the verified footer establishes a complete artifact.
func Export(ctx context.Context, database *db.DB, id billing.MerchantID, out io.Writer) error {
	if database == nil || id.IsZero() {
		return &Error{Code: "merchant_mismatch"}
	}
	ctx = merchant.WithID(ctx, id)
	undo, err := fenceExport(ctx, database, id)
	if err != nil {
		return classify(err)
	}
	// One read-only snapshot: its isolation is set before any query.
	err = database.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := scope(ctx, tx, id); err != nil {
			return err
		}
		if err := checkSchema(ctx, tx); err != nil {
			return err
		}
		if err := preflight(ctx, tx, id); err != nil {
			return err
		}
		q := gen.New(tx)
		if err := q.CheckBillingRestoreLedger(ctx, id.UUID()); err != nil {
			return err
		}
		catalogRevision, err := q.GetCatalogRevision(ctx, id.UUID())
		if err != nil {
			return err
		}
		binding, err := q.GetMerchantTenantBinding(ctx, id.UUID())
		if err != nil {
			return err
		}
		tenantID := ""
		if binding.TenantID != nil {
			tenantID = binding.TenantID.String()
		}
		w, err := archivewire.NewWriterWithTenant(out, id.String(), tenantID, catalogRevision)
		if err != nil {
			return err
		}
		for _, p := range contract.Profiles {
			if err := w.Table(p.Name); err != nil {
				return err
			}
			query := exportQuery(p)
			rows, err := tx.Query(ctx, query, id.UUID())
			if err != nil {
				return err
			}
			var count int64
			for rows.Next() {
				values := make([]*string, len(p.Columns))
				dest := make([]any, len(values))
				for i := range values {
					dest[i] = &values[i]
				}
				if err := rows.Scan(dest...); err != nil {
					rows.Close()
					return err
				}
				if err := contract.ValidateValues(p, values); err != nil {
					rows.Close()
					return &Error{Code: "unsupported_state", Table: p.Name, Count: 1, Err: err}
				}
				if err := w.Row(values); err != nil {
					rows.Close()
					return &Error{Code: "unsupported_state", Table: p.Name, Count: 1, Err: err}
				}
				count++
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			var expected int64
			if err := tx.QueryRow(ctx, countQuery(p), id.UUID()).Scan(&expected); err != nil {
				return err
			}
			if count != expected {
				return &Error{Code: "integrity", Table: p.Name, Count: expected - count}
			}
		}
		if err := exportUsage(ctx, database, q, id, w); err != nil {
			return err
		}
		return w.Close()
	})
	if err != nil {
		undo()
	}
	return classify(err)
}

// Restore validates and inserts billing rows in one PostgreSQL transaction.
// It discards imported ClickHouse usage if that transaction fails.
// A matching committed receipt is a no-op even if the target has since advanced.
func Restore(ctx context.Context, database *db.DB, clock clockwork.Clock, id billing.MerchantID, in io.Reader) (Result, error) {
	var result Result
	if database == nil || id.IsZero() {
		return result, &Error{Code: "merchant_mismatch"}
	}
	if database.DataPool() == nil {
		return result, db.ErrCallerTransaction
	}
	if clock == nil {
		return result, errors.New("merchantarchive: a restore needs the deployment's clock")
	}
	header, verified, err := archivewire.ReadHeader(in)
	if err != nil {
		return result, &Error{Code: "invalid_artifact", Err: err}
	}
	if header.MerchantID != id.String() {
		return result, &Error{Code: "merchant_mismatch"}
	}
	in = verified
	ctx = merchant.WithID(ctx, id)
	usage, err := restoringUsage(ctx, database)
	if err != nil {
		return result, err
	}
	restoreNow := time.Now()
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := scope(ctx, tx, id); err != nil {
			return err
		}
		if err := checkSchema(ctx, tx); err != nil {
			return err
		}
		q := gen.New(tx)
		binding, err := q.GetMerchantTenantBinding(ctx, id.UUID())
		if err != nil {
			return err
		}
		tenantID := ""
		if binding.TenantID != nil {
			tenantID = binding.TenantID.String()
		}
		if header.TenantID != tenantID {
			return &Error{Code: "merchant_mismatch"}
		}
		var previousDigest *string
		var previousRows *int64
		var receipt uuid.UUID
		var restoredCatalogRevision int64
		productKeys := map[string]string{}
		info, err := contract.Read(in, func(h archivewire.Header) error {
			if h.MerchantID != id.String() {
				return &Error{Code: "merchant_mismatch"}
			}
			restoredCatalogRevision = h.CatalogRevision
			if err := q.SetCatalogBatchMerchant(ctx, id.String()); err != nil {
				return err
			}
			undoSince := clock.Now().UTC().Add(-archiveUndoWindow)
			if err := destructiveArchiveBarrier(ctx, tx, id, &undoSince); err != nil {
				return err
			}
			var done *gen.GetCompletedBillingRestoreRow
			if receipt, done, err = beginRestore(ctx, tx, q, id); err != nil {
				return err
			}
			if done != nil {
				previousDigest, previousRows = done.Digest, &done.Rows
			}
			return nil
		}, func(p contract.Profile, values []*string) error {
			if previousDigest != nil {
				return nil
			}
			if usage.takes(p) {
				return usage.add(ctx, p, values)
			}
			names, derived, err := derive(p, values, productKeys)
			if err != nil {
				return err
			}
			args := make([]any, len(values), len(values)+len(derived))
			for i, v := range values {
				if v != nil {
					args[i] = *v
				}
			}
			_, err = tx.Exec(ctx, insertQuery(p, names...), append(args, derived...)...)
			return err
		})
		if err != nil {
			var ae *Error
			var pe *pgconn.PgError
			if errors.As(err, &ae) || errors.As(err, &pe) {
				return err
			}
			return &Error{Code: "invalid_artifact", Err: err}
		}
		result = Result{MerchantID: info.MerchantID, Digest: info.Digest, Rows: info.Rows, Replayed: previousDigest != nil}
		if previousDigest != nil {
			if *previousDigest != info.Digest || previousRows == nil || *previousRows != info.Rows {
				return &Error{Code: "not_empty"}
			}
			return nil
		}
		if err := usage.flush(ctx); err != nil {
			return err
		}
		// Price keys are derived: as writing the restored prices and links leaves them.
		if err := q.RebuildPriceKeys(ctx, id.UUID()); err != nil {
			return err
		}
		if err := q.SetCatalogRevision(ctx, gen.SetCatalogRevisionParams{MerchantID: id.UUID(), Revision: restoredCatalogRevision}); err != nil {
			return err
		}
		invalidReceipts, err := q.CatalogApplicationsAfterRevisionExist(ctx, gen.CatalogApplicationsAfterRevisionExistParams{MerchantID: id.UUID(), Revision: restoredCatalogRevision})
		if err != nil {
			return err
		}
		if invalidReceipts {
			return &Error{Code: "integrity", Table: "catalog_applications"}
		}
		if err := validateReferences(ctx, tx, id); err != nil {
			return err
		}
		// A running charge restored is watched again, due at once.
		if err := q.RebuildBalanceWatches(ctx, gen.RebuildBalanceWatchesParams{MerchantID: id.UUID(), Now: restoreNow}); err != nil {
			return err
		}
		// Every customer with an open usage invoice, in grace or delinquent, is
		// evaluated again at once.
		if err := q.RebuildDelinquencyDue(ctx, gen.RebuildDelinquencyDueParams{MerchantID: id.UUID(), Now: restoreNow}); err != nil {
			return err
		}
		if err := q.MarkDelinquencyDue(ctx, gen.MarkDelinquencyDueParams{MerchantID: id.UUID(), Now: restoreNow}); err != nil {
			return err
		}
		// Usage accounts are due again at their bill dates.
		if err := q.RebuildUsageDue(ctx, gen.RebuildUsageDueParams{MerchantID: id.UUID(), Now: restoreNow}); err != nil {
			return err
		}
		// Its PSPs are stale from the restore until the destination reads them.
		if err := q.OpenRestoredPSPEpisodes(ctx, gen.OpenRestoredPSPEpisodesParams{MerchantID: id.UUID(), RestoredAt: restoreNow}); err != nil {
			return err
		}
		// The source's wakes stay in its River schema.
		if err := queueWakes(ctx, database, tx, q, id); err != nil {
			return err
		}
		if err := landReadonly(ctx, q, id, restoreNow); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.notification_channel_state(merchant_id,restore_required)
VALUES($1,true) ON CONFLICT(merchant_id) DO UPDATE SET restore_required=true`, id.UUID()); err != nil {
			return err
		}
		// The archive carries no rollups or totals: they are rebuilt from
		// the transfers and payments it restored, and proved at commit.
		if err := books.RebuildRollups(ctx, q, id.UUID()); err != nil {
			return err
		}
		if err := paymentlog.Rebuild(ctx, q, id.UUID()); err != nil {
			return err
		}
		if err := finishRestore(ctx, q, id, receipt, info.Digest, info.Rows); err != nil {
			return err
		}
		return restartInvoiceNumbers(ctx, tx, q, id)
	})
	if err != nil {
		if cleanupErr := usage.discard(ctx, database, id); cleanupErr != nil {
			return Result{}, &Error{Code: "database", Err: errors.Join(err, fmt.Errorf("discard failed restore usage: %w", cleanupErr))}
		}
		return Result{}, classify(err)
	}
	return result, nil
}

const wakeBatch = 500

// queueWakes queues each restored live operation's wake for its due time, in
// the restore's transaction.
func queueWakes(ctx context.Context, database *db.DB, tx pgx.Tx, q *gen.Queries, id billing.MerchantID) error {
	after := uuid.Nil
	for {
		ops, err := q.ListLiveProviderOperations(ctx, gen.ListLiveProviderOperationsParams{
			MerchantID: id.UUID(), AfterID: after, RequestOnlyTypes: intents.ManualPaymentMethodDeleteTypes(), RowLimit: wakeBatch,
		})
		if err != nil {
			return err
		}
		for _, op := range ops {
			if err := wake.Queue(ctx, database, tx, op); err != nil {
				return err
			}
		}
		if len(ops) < wakeBatch {
			return nil
		}
		after = ops[len(ops)-1].ID
	}
}

func scope(ctx context.Context, tx pgx.Tx, id billing.MerchantID) error {
	q := gen.New(tx)
	if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: db.MerchantGUC, Value: id.String(), IsLocal: true}); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "SET LOCAL TIME ZONE 'UTC'; SET LOCAL DateStyle TO 'ISO, YMD'; SET LOCAL IntervalStyle TO 'iso_8601'; SET LOCAL extra_float_digits TO 3"); err != nil {
		return err
	}
	active, err := q.LiveMerchantExists(ctx, id.UUID())
	if err != nil {
		return err
	}
	if !active {
		return &Error{Code: "merchant_mismatch"}
	}
	return nil
}

// insertQuery inserts one archived row, then the derived text columns named.
func insertQuery(p contract.Profile, derived ...string) string {
	cols, params := make([]string, 0, len(p.Columns)+len(derived)), make([]string, 0, len(p.Columns)+len(derived))
	for i, c := range p.Columns {
		cols = append(cols, pgx.Identifier{c.Name}.Sanitize())
		params = append(params, fmt.Sprintf("$%d::text::%s", i+1, c.Type))
	}
	for i, name := range derived {
		cols = append(cols, pgx.Identifier{name}.Sanitize())
		params = append(params, fmt.Sprintf("$%d::text", len(p.Columns)+i+1))
	}
	return "INSERT INTO billing." + p.Name + " (" + strings.Join(cols, ",") + ") SELECT " + strings.Join(params, ",")
}

// derive is the omitted columns a restored row needs, as their writers set
// them; productKeys collects the restored products' keys, read before prices.
func derive(p contract.Profile, values []*string, productKeys map[string]string) ([]string, []any, error) {
	switch p.Name {
	case "products":
		productKeys[deref(p.Value(values, "id"))] = deref(p.Value(values, "key"))
	case "prices":
		productKey, ok := productKeys[deref(p.Value(values, "product_id"))]
		revision, err := strconv.ParseInt(deref(p.Value(values, "revision")), 10, 64)
		if !ok || err != nil {
			return nil, nil, &Error{Code: "integrity", Table: p.Name, Count: 1, Err: errors.New("restored price has no restored product or revision")}
		}
		return []string{"public_id"}, []any{catalogrev.PriceID(productKey, deref(p.Value(values, "key")), revision)}, nil
	case "subscriptions":
		// An unverified row awaits its provider until the destination reads it.
		var reason any
		if deref(p.Value(values, "status")) == string(models.StatusUnverified) {
			reason = string(billing.UnverifiedAwaitingProvider)
		}
		return []string{"unverified_reason"}, []any{reason}, nil
	}
	return nil, nil, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func countQuery(p contract.Profile) string {
	return "SELECT count(*) FROM billing." + p.Name + " t WHERE " + exportWhere(p.Name)
}

func exportQuery(p contract.Profile) string {
	cols := make([]string, len(p.Columns))
	for i, c := range p.Columns {
		expr := "t." + pgx.Identifier{c.Name}.Sanitize()
		switch p.Name + "." + c.Name {
		case "mandates.storing_attempt_id":
			// Payment attempts are analytics the archive leaves behind; the
			// mandate keeps its references.
			expr = "NULL::uuid"
		}
		cols[i] = "(" + expr + ")::text"
	}
	from := "billing." + p.Name + " t"
	order := ""
	for _, c := range p.Columns {
		if c.Name == "id" {
			order = "t.id"
			break
		}
	}
	if order == "" {
		parts := make([]string, len(p.Columns))
		for i, c := range p.Columns {
			parts[i] = "t." + pgx.Identifier{c.Name}.Sanitize() + "::text COLLATE \"C\" NULLS FIRST"
		}
		order = strings.Join(parts, ",")
	}
	prefix := ""
	parent, childParent := "", ""
	if p.Name == "payments" {
		parent, childParent = "refunded_payment_id", "c.refunded_payment_id"
	}
	if p.Name == "grants" {
		parent, childParent = "supersedes_id", "c.supersedes_id"
	}
	if parent != "" {
		prefix = "WITH RECURSIVE lineage AS (SELECT id,0 depth FROM billing." + p.Name + " WHERE merchant_id=$1 AND " + parent + " IS NULL UNION ALL SELECT c.id,l.depth+1 FROM billing." + p.Name + " c JOIN lineage l ON " + childParent + "=l.id WHERE c.merchant_id=$1) "
		from += " JOIN lineage l ON l.id=t.id"
		order = "l.depth,t.id"
	}
	return prefix + "SELECT " + strings.Join(cols, ",") + " FROM " + from + " WHERE " + exportWhere(p.Name) + " ORDER BY " + order
}

func exportWhere(table string) string {
	where := "t.merchant_id=$1"
	if table == "maintenance_runs" {
		where += " AND t.kind IN ('prune','approval','merchant_purge')"
	}
	// Windows still open, and the end-less ones of lifetime and rate
	// limits, carry their usage and staff adjustments to the destination.
	if table == "limit_windows" {
		where += " AND (t.window_ends_at IS NULL OR t.window_ends_at > now())"
	}
	// An interrupted bulk verification is the source's read in progress; the
	// destination verifies again.
	if table == "psp_refresh_watermarks" {
		where += " AND t.event_domain <> 'bulk_verify'"
	}
	return where
}
