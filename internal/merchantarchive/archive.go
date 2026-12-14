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
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/subscriptionlog"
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

// copyFailure is a restore's COPY error. A row the reader refused or a
// malformed record cancels the COPY, which PostgreSQL reports only as 57014,
// so the reader's own error is read first; a failed read of the local spool
// is the deployment's. A value PostgreSQL cannot read (22xxx) is the
// archive's.
func copyFailure(reader *archivewire.Reader, table string, err error) error {
	if failed := reader.Err(); failed != nil {
		var archiveErr *Error
		var wireErr *archivewire.WireError
		switch {
		case errors.As(failed, &archiveErr):
			return failed
		case errors.As(failed, &wireErr):
			return &Error{Code: "invalid_artifact", Table: table, Err: failed}
		}
		return &Error{Code: "database", Err: failed}
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "22") {
		return &Error{Code: "invalid_artifact", Table: table, Err: err}
	}
	return err
}

// copyLineWriter receives raw bytes from pgconn.CopyTo, splits them into
// newline-delimited COPY rows, screens each and forwards it to the archive.
type copyLineWriter struct {
	w     *archivewire.Writer
	table *tablePlan
	buf   []byte
	count int64
}

func (c *copyLineWriter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			if len(c.buf)+len(p) > archivewire.MaxRecordBytes {
				return 0, &Error{Code: "unsupported_state", Table: c.table.Name, Count: 1, Err: errors.New("copy row exceeds record limit")}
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
		if err := c.inspect(line); err != nil {
			return 0, &Error{Code: "unsupported_state", Table: c.table.Name, Count: 1, Err: err}
		}
		if err := c.w.CopyLine(line); err != nil {
			return 0, &Error{Code: "unsupported_state", Table: c.table.Name, Count: 1, Err: err}
		}
		c.count++
		p = p[i+1:]
	}
	return total, nil
}

func (c *copyLineWriter) inspect(line string) error {
	values, err := decodeCopyRow(line, len(c.table.Columns))
	if err != nil {
		return err
	}
	return c.table.inspect(values)
}

// restoreLine is the COPY line a restore sends for one archived row of t: the
// row, screened, then its derived columns. A refusal is the archive's.
func (t *tablePlan) restoreLine(data string) (string, error) {
	values, err := decodeCopyRow(data, len(t.Columns))
	if err == nil {
		err = t.inspect(values)
	}
	if err != nil {
		return "", &Error{Code: "invalid_artifact", Table: t.Name, Count: 1, Err: err}
	}
	if len(t.Derived) == 0 {
		return data, nil
	}
	r := row{table: t, values: values}
	var b strings.Builder
	b.WriteString(data)
	for _, d := range t.Derived {
		b.WriteByte('\t')
		b.WriteString(encodeCopyField(d.value(r)))
	}
	return b.String(), nil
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
		env, err := scope(ctx, tx, id)
		if err != nil {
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
		w, err := archivewire.NewWriter(out, id.String(), string(env), plan.SchemaDigest, catalogRevision)
		if err != nil {
			return err
		}
		for i := range plan.Tables {
			t := &plan.Tables[i]
			if err := w.TableWithColumns(t.Name, t.ColumnNames()); err != nil {
				return err
			}
			lw := &copyLineWriter{w: w, table: t}
			if _, err := tx.Conn().PgConn().CopyTo(ctx, lw, buildCopyToSQL(plan.SchemaName, *t, id, now)); err != nil {
				return err
			}
			var expected int64
			if err := tx.QueryRow(ctx, buildCountSQL(plan.SchemaName, *t, id, now)).Scan(&expected); err != nil {
				return err
			}
			if len(lw.buf) > 0 || lw.count != expected {
				return &Error{Code: "integrity", Table: t.Name, Count: expected - lw.count}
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
	ctx = merchant.WithID(ctx, id)
	usage, err := restoringUsage(ctx, database)
	if err != nil {
		return result, err
	}
	restoreNow := clock.Now()
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		env, err := scope(ctx, tx, id)
		if err != nil {
			return err
		}
		if header.Environment != string(env) {
			return &Error{Code: "merchant_mismatch", Err: fmt.Errorf("archive environment %q does not match destination %q", header.Environment, env)}
		}
		plan, err := introspectSchema(ctx, tx)
		if err != nil {
			return err
		}
		q := gen.New(tx)
		reader := archivewire.NewReader(verified)
		if _, err := reader.ReadHeader(); err != nil {
			return err
		}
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
		// A landed restore replays whatever the schema has become since.
		if done != nil {
			info, err := reader.Skip()
			if err != nil {
				return err
			}
			if done.Digest == nil || *done.Digest != info.Digest || done.Rows != info.Rows {
				return &Error{Code: "not_empty"}
			}
			result = Result{MerchantID: info.MerchantID, Digest: info.Digest, Rows: info.Rows, Replayed: true}
			return nil
		}
		if header.SchemaDigest != plan.SchemaDigest {
			return &Error{Code: "invalid_artifact", Err: errors.New("archive schema digest mismatch")}
		}
		if _, err := tx.Exec(ctx, "SET CONSTRAINTS ALL DEFERRED"); err != nil { //openrails:session SET CONSTRAINTS is transaction-scoped in PostgreSQL
			return err
		}
		if err := restoreTables(ctx, tx, plan, reader); err != nil {
			return err
		}
		if err := restoreEventStore(ctx, reader, usage); err != nil {
			return err
		}
		info, err := reader.Info()
		if err != nil {
			return err
		}
		result = Result{MerchantID: info.MerchantID, Digest: info.Digest, Rows: info.Rows}
		if err := validateRestoredState(ctx, tx, id, env); err != nil {
			return err
		}
		if err := refuseNumbersPastCounter(ctx, tx, id); err != nil {
			return err
		}
		if err := refuseCreditNoteNumbersPastSequence(ctx, tx, id); err != nil {
			return err
		}
		if err := validateRetainedOperations(ctx, tx, id, "invalid_artifact"); err != nil {
			return err
		}
		if err := validateHistoryPlans(ctx, tx, id); err != nil {
			return err
		}
		if err := usage.flush(ctx); err != nil {
			return err
		}
		if err := q.SetCatalogRevision(ctx, gen.SetCatalogRevisionParams{MerchantID: id.UUID(), Revision: header.CatalogRevision}); err != nil {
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
			args := jobargs.BalanceDeadlineArgs{MerchantID: id.UUID(), CustomerID: account.CustomerID, Currency: account.Currency, At: restoreNow}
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
		// Reproject subscription shadow rows deterministically from restored primary truth
		// before rebuilding MRR; skip live action reconciliation and verification reads
		// since restore lands readonly with excluded transient/analytics tables.
		reprojectSummary, err := subscriptionlog.ReprojectMerchantInTx(
			ctx,
			database.NewWithPgxTx(tx),
			id.UUID(),
			restoreNow,
			subscriptionlog.WithSkipActions(),
			subscriptionlog.WithSkipVerification(),
			subscriptionlog.WithPreserveRestoredState(),
		)
		if err != nil {
			return err
		}
		if reprojectSummary.InvariantErrors > 0 {
			return fmt.Errorf("reproject restored subscriptions: %d invariant error(s)", reprojectSummary.InvariantErrors)
		}
		// Rebuild the excluded MRR projection tables deterministically from restored primary truth.
		if _, err := mrrhistory.RebuildMerchantMRRInTx(ctx, q, id.UUID()); err != nil {
			return err
		}
		// The source's wakes stay in its River schema.
		if err := queueWakes(ctx, database, tx, q, id); err != nil {
			return err
		}
		if err := landReadonly(ctx, q, id, restoreNow); err != nil {
			return err
		}
		return finishRestore(ctx, q, id, receipt, info.Digest, info.Rows)
	})
	if err != nil {
		if cleanupErr := usage.discard(ctx, database, id); cleanupErr != nil {
			return Result{}, &Error{Code: "database", Err: errors.Join(err, fmt.Errorf("discard failed restore usage: %w", cleanupErr))}
		}
		return Result{}, classify(err)
	}
	return result, nil
}

// restoreTables copies each archived table in the plan's order, every row
// screened on its way (restoreLine).
func restoreTables(ctx context.Context, tx pgx.Tx, plan schemaPlan, reader *archivewire.Reader) error {
	for i := range plan.Tables {
		t := &plan.Tables[i]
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
		tag, err := tx.Conn().PgConn().CopyFrom(ctx, reader.CopyReader(t.restoreLine), buildCopyFromSQL(plan.SchemaName, *t))
		if err != nil {
			return copyFailure(reader, t.Name, err)
		}
		if tag.RowsAffected() != reader.TableRows() {
			return &Error{Code: "integrity", Table: t.Name, Count: reader.TableRows() - tag.RowsAffected()}
		}
	}
	return nil
}

// restoreEventStore reads the archive's event store section into usage: its
// tables in order, each row screened.
func restoreEventStore(ctx context.Context, reader *archivewire.Reader, usage *usageRestore) error {
	last := -1
	for {
		name, cols, ok, err := reader.NextTable()
		if err != nil || !ok {
			return err
		}
		if len(cols) > 0 {
			return &Error{Code: "invalid_artifact", Table: name, Err: fmt.Errorf("unexpected copy table %q after postgres tables", name)}
		}
		i := eventStoreTableIndex(name)
		if i < 0 || i <= last {
			return &Error{Code: "invalid_artifact", Table: name, Err: fmt.Errorf("invalid archive event store table order: %q", name)}
		}
		last = i
		for {
			values, ok, err := reader.NextRow()
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			if err := eventStoreTables[i].inspect(values); err != nil {
				return &Error{Code: "invalid_artifact", Table: name, Count: 1, Err: err}
			}
			if err := usage.add(ctx, name, values); err != nil {
				return err
			}
		}
	}
}

const wakeBatch = 500

// queueWakes queues each restored live operation's wake for its due time, in
// the restore's transaction.
func queueWakes(ctx context.Context, database *db.DB, tx pgx.Tx, q *gen.Queries, id billing.MerchantID) error {
	after := uuid.Nil
	for {
		ops, err := q.ListLiveProviderOperations(ctx, gen.ListLiveProviderOperationsParams{
			MerchantID: id.UUID(), AfterID: after, RowLimit: wakeBatch,
		})
		if err != nil {
			return err
		}
		for _, op := range ops {
			if err := jobargs.QueueProviderOperation(ctx, database, tx, op); err != nil {
				return err
			}
		}
		if len(ops) < wakeBatch {
			return nil
		}
		after = ops[len(ops)-1].ID
	}
}

func scope(ctx context.Context, tx pgx.Tx, id billing.MerchantID) (billing.MerchantEnvironment, error) {
	q := gen.New(tx)
	if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: db.MerchantGUC, Value: id.String(), IsLocal: true}); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, "SET LOCAL TIME ZONE 'UTC'; SET LOCAL DateStyle TO 'ISO, YMD'; SET LOCAL IntervalStyle TO 'iso_8601'; SET LOCAL extra_float_digits TO 3; SET LOCAL bytea_output TO 'hex'"); err != nil {
		return "", err
	}
	row, err := q.GetLiveMerchant(ctx, id.UUID())
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.Status != "active") {
		return "", &Error{Code: "merchant_mismatch"}
	}
	if err != nil {
		return "", err
	}
	env, err := billing.NormalizeMerchantEnvironment(billing.MerchantEnvironment(row.Environment))
	if err != nil {
		return "", err
	}
	return env, nil
}
