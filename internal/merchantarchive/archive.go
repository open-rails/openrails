package merchantarchive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/archivewire"
	"github.com/open-rails/openrails/internal/balancedeadline"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/intents/wake"
	"github.com/open-rails/openrails/internal/merchant"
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
	var wireErr *archivewire.WireError
	if errors.As(err, &wireErr) {
		return &Error{Code: "invalid_artifact", Err: err}
	}
	code := "database"
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == "55000":
			code = "not_empty"
		case pgErr.Code == "23514", pgErr.Code == "23503", pgErr.Code == "23505", pgErr.Code == "23502":
			code = "integrity"
		case pgErr.Code == "P0002":
			code = "merchant_mismatch"
		case strings.HasPrefix(pgErr.Code, "22"):
			code = "invalid_artifact"
		}
	}
	return &Error{Code: code, Err: err}
}

// copyLineWriter receives raw bytes from pgconn.CopyTo, splits them into
// newline-delimited COPY rows, and forwards each row to archivewire.Writer.
type copyLineWriter struct {
	w     *archivewire.Writer
	table string
	buf   []byte
	count int64
}

func (c *copyLineWriter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			if len(c.buf)+len(p) > archivewire.MaxRecordBytes {
				return 0, &Error{Code: "unsupported_state", Table: c.table, Count: 1, Err: errors.New("copy row exceeds record limit")}
			}
			c.buf = append(c.buf, p...)
			return total, nil
		}
		var line string
		if len(c.buf) > 0 {
			c.buf = append(c.buf, p[:i]...)
			line = string(c.buf)
			c.buf = c.buf[:0]
		} else {
			line = string(p[:i])
		}
		if err := c.w.CopyLine(line); err != nil {
			return 0, &Error{Code: "unsupported_state", Table: c.table, Count: 1, Err: err}
		}
		c.count++
		p = p[i+1:]
	}
	return total, nil
}

// Export writes a consistent snapshot as of the business clock's now. The
// caller must discard a partial artifact on error; only the verified footer
// establishes a complete artifact.
func Export(ctx context.Context, database *db.DB, clock clockwork.Clock, id billing.MerchantID, out io.Writer) error {
	if database == nil || id.IsZero() {
		return &Error{Code: "merchant_mismatch"}
	}
	ctx = merchant.WithID(ctx, id)
	undo, err := fenceExport(ctx, database, clock, id)
	if err != nil {
		return classify(err)
	}
	// One read-only snapshot: its isolation is set before any query.
	err = database.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := scope(ctx, tx, id); err != nil {
			return err
		}
		plan, err := introspectSchema(ctx, tx)
		if err != nil {
			return err
		}
		now := clock.Now()
		if err := preflight(ctx, tx, id, now); err != nil {
			return err
		}
		q := gen.New(tx)
		if err := q.CheckBillingRestoreBalances(ctx, id.UUID()); err != nil {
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
		w, err := archivewire.NewWriterWithTenant(out, id.String(), tenantID, plan.SchemaDigest, catalogRevision)
		if err != nil {
			return err
		}
		for _, t := range plan.Tables {
			if err := w.TableWithColumns(t.Name, t.ColumnNames()); err != nil {
				return err
			}
			lw := &copyLineWriter{w: w, table: t.Name}
			sql := buildCopyToSQL(plan.SchemaName, t, id, now)
			tag, err := tx.Conn().PgConn().CopyTo(ctx, lw, sql)
			if err != nil {
				return err
			}
			if len(lw.buf) > 0 || tag.RowsAffected() != lw.count {
				return &Error{Code: "integrity", Table: t.Name, Count: tag.RowsAffected() - lw.count}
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
// in is read inside the transaction, under the merchant-row lock: pass a local
// spool, never a client's stream.
func Restore(ctx context.Context, database *db.DB, clock clockwork.Clock, id billing.MerchantID, in io.Reader) (Result, error) {
	var result Result
	if database == nil || id.IsZero() {
		return result, &Error{Code: "merchant_mismatch"}
	}
	if database.DataPool() == nil {
		return result, db.ErrCallerTransaction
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
	restoreNow := clock.Now()
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := scope(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SET CONSTRAINTS ALL DEFERRED"); err != nil { //openrails:session SET CONSTRAINTS is transaction-scoped in PostgreSQL
			return err
		}
		plan, err := introspectSchema(ctx, tx)
		if err != nil {
			return err
		}
		if header.SchemaDigest != plan.SchemaDigest {
			return &Error{Code: "invalid_artifact", Err: errors.New("archive schema digest mismatch")}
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
		reader := archivewire.NewReader(in)
		h, err := reader.ReadHeader()
		if err != nil {
			return err
		}
		if h.MerchantID != id.String() || h.TenantID != tenantID {
			return &Error{Code: "merchant_mismatch"}
		}
		if h.SchemaDigest != plan.SchemaDigest {
			return &Error{Code: "invalid_artifact", Err: errors.New("archive schema digest mismatch")}
		}
		restoredCatalogRevision := h.CatalogRevision
		if err := q.SetCatalogBatchMerchant(ctx, id.String()); err != nil {
			return err
		}
		if err := destructiveArchiveBarrier(ctx, tx, id); err != nil {
			return err
		}
		receipt, done, err := beginRestore(ctx, tx, q, id, plan.AllMerchantTables)
		if err != nil {
			return err
		}
		var previousDigest *string
		var previousRows *int64
		if done != nil {
			previousDigest, previousRows = done.Digest, &done.Rows
		}
		for _, t := range plan.Tables {
			name, cols, ok, err := reader.NextTable()
			if err != nil {
				return err
			}
			if !ok || name != t.Name || !slices.Equal(cols, t.ColumnNames()) {
				return &Error{Code: "invalid_artifact", Table: t.Name, Err: fmt.Errorf("archive table %q or columns do not match expected %q", name, t.Name)}
			}
			hasRows, err := reader.HasRows()
			if err != nil {
				return err
			}
			if !hasRows {
				continue
			}
			copyRd := reader.CopyReader()
			if previousDigest != nil {
				if _, err := io.Copy(io.Discard, copyRd); err != nil {
					return err
				}
				continue
			}
			copySQL := buildCopyFromSQL(plan.SchemaName, t)
			tag, err := tx.Conn().PgConn().CopyFrom(ctx, copyRd, copySQL)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != reader.TableRows() {
				return &Error{Code: "integrity", Table: t.Name, Count: reader.TableRows() - tag.RowsAffected()}
			}
		}
		lastStore := -1
		for {
			name, cols, ok, err := reader.NextTable()
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			if len(cols) > 0 {
				return &Error{Code: "invalid_artifact", Table: name, Err: fmt.Errorf("unexpected copy table %q after postgres tables", name)}
			}
			idx := eventStoreTableIndex(name)
			if idx < 0 || idx <= lastStore {
				return &Error{Code: "invalid_artifact", Table: name, Err: fmt.Errorf("invalid archive event store table order: %q", name)}
			}
			lastStore = idx
			spec := eventStoreTables[idx]
			for {
				vals, hasRow, err := reader.NextRow()
				if err != nil {
					return err
				}
				if !hasRow {
					break
				}
				if len(vals) != spec.columns {
					return &Error{Code: "invalid_artifact", Table: name, Err: fmt.Errorf("invalid row width for %s", name)}
				}
				if previousDigest != nil {
					continue
				}
				if err := usage.add(ctx, name, vals); err != nil {
					return err
				}
			}
		}
		info, err := reader.Info()
		if err != nil {
			return err
		}
		result = Result{MerchantID: info.MerchantID, Digest: info.Digest, Rows: info.Rows, Replayed: previousDigest != nil}
		if previousDigest != nil {
			if *previousDigest != info.Digest || previousRows == nil || *previousRows != info.Rows {
				return &Error{Code: "not_empty"}
			}
			return nil
		}
		if err := validateRestoredState(ctx, tx, id); err != nil {
			return err
		}
		// An unverified subscription awaits its provider until the destination reads it.
		if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions
			SET unverified_reason = CASE WHEN status = 'unverified' THEN 'awaiting_provider' ELSE NULL END
			WHERE merchant_id = $1 AND unverified_reason IS DISTINCT FROM CASE WHEN status = 'unverified' THEN 'awaiting_provider' ELSE NULL END`, id.UUID()); err != nil {
			return err
		}
		if err := usage.flush(ctx); err != nil {
			return err
		}
		if err := q.SetCatalogRevision(ctx, gen.SetCatalogRevisionParams{MerchantID: id.UUID(), Revision: restoredCatalogRevision}); err != nil {
			return err
		}
		if err := validateReferences(ctx, tx, id, restoreNow); err != nil {
			return err
		}
		if err := refuseFuturePayments(ctx, tx, id, restoreNow); err != nil {
			return err
		}
		if err := q.CheckBillingRestoreBalances(ctx, id.UUID()); err != nil {
			return err
		}
		accounts, err := q.ListBalanceDeadlineAccounts(ctx, id.UUID())
		if err != nil {
			return err
		}
		for _, account := range accounts {
			args := balancedeadline.Args{MerchantID: id.UUID(), CustomerID: account.CustomerID, Currency: account.Currency, At: restoreNow}
			if _, err := db.InsertRiverJobWith(ctx, q, args, nil); err != nil {
				return err
			}
		}
		// Usage accounts are due again at their exported due dates, their bill
		// dates if sooner.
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
		// The archive carries no payment rollups: they are rebuilt from the
		// payments it restored. Balances are proved at commit.
		if err := paymentlog.Rebuild(ctx, q, id.UUID(), restoreNow); err != nil {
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
	if _, err := tx.Exec(ctx, "SET LOCAL TIME ZONE 'UTC'; SET LOCAL DateStyle TO 'ISO, YMD'; SET LOCAL IntervalStyle TO 'iso_8601'; SET LOCAL extra_float_digits TO 3; SET LOCAL bytea_output TO 'hex'"); err != nil {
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
