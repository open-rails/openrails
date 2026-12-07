package merchantarchive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
)

// excludedTables lists OpenRails-owned tables that the merchant archive never
// moves (deployment/operations state, transient queues, or identity provisioned
// separately at the destination). Every other merchant-scoped table discovered
// in pg_catalog is archived automatically.
var excludedTables = map[string]string{
	"book_identity":            "the deployment's database and event store identity",
	"customer_sessions":        "ephemeral browser session tokens; customers re-authenticate at the destination",
	"dashboard_configs":        "presentation",
	"destructive_actions":      "deployment command admissions; never imported, re-exported or reset by merchant restore",
	"eventlog_events":          "retained deployment facts; readers resynchronize at the destination",
	"eventlog_streams":         "deployment cursor identity; never import source cursors",
	"idempotency_keys":         "short-lived request claims and replays, not moved: a replay at the destination reruns against the moved sessions, payment_collections, and actions; money is payment_collections, actions, and webhook_events",
	"import_records":           "import working state: what each source id landed as; the destination imports again",
	"imports":                  "import working state: the destination imports its book and pulls its PSPs again",
	"incident_items":           "an incident's records: what an approved action did moves as its refund, change and operations; a kept provider fact refuses the export until placed or dismissed",
	"incidents":                "the source's observations of its reads, holds and gates: the destination's raise what still holds; what an approved action did moves as its refund, change and operation; a deployment's incident is no merchant's",
	"maintenance_runs":         "the deployment's maintenance receipts: a restore writes its own, and prunes, approvals and purges stay where they ran",
	"merchants":                "destination identity is explicitly provisioned; its operator controls are never moved: export sets the source's writes readonly, restore the destination's",
	"mrr_cancel_episodes":      "derived: recomputed deterministically from mrr_log at the destination",
	"mrr_checkpoint_daily":     "derived: recomputed deterministically from mrr_log at the destination",
	"mrr_checkpoint_watermark": "deployment-local projector watermark and backfill cursor; recomputed from mrr_log at the destination",
	"mrr_cohort_monthly":       "derived: recomputed deterministically from mrr_log at the destination",
	"mrr_item_intervals":       "derived: recomputed deterministically from mrr_log at the destination",
	"mrr_movement_lines":       "derived: recomputed deterministically from mrr_log at the destination",
	"mrr_movements":            "derived: recomputed deterministically from mrr_log at the destination",
	"mrr_recompute_queue":      "transient deployment queue; destination projects its restored mrr_log cleanly",
	"mrr_retention_monthly":    "derived: recomputed deterministically from mrr_log at the destination",
	"mrr_risk_cases":           "derived: recomputed deterministically from mrr_log at the destination",
	"mrr_rollup_hourly":        "derived: recomputed deterministically from mrr_log at the destination",
	"notice_circuits":          "transient: a failing notice destination of the source; the destination's notices open their own",
	"notifier_contacts":        "the source's kept contacts: at the destination the customer signs in again and an import declares them",
	"payment_attempts":         "decline analytics, kept 25 months; money is payments, payment_collections, and actions",
	"psp_reads":                "transient: reads waiting on a PSP; the destination's imports and reads queue their own",
	"psp_sync_state":           "the source's reads and webhooks: a restore opens a stale episode until the destination reads",
	"replicas":                 "the processes running OpenRails on this database; the destination's register their own",
	"signal_counts":            "telemetry",
	"stored_card_checks":       "derived: re-planned from subscriptions",
	"usage_streams":            "gates' usage streams: a live one refuses the archive, and gates sync new ones at the destination",
	"webhook_deliveries":       "transient delivery attempts of deployment outbound webhook endpoints",
	"webhook_endpoints":        "deployment outbound webhook destinations whose signing secrets live in Vault and whose cursors track deployment-local eventlog_streams",
}

// omittedColumns lists deployment-local or transient columns omitted from
// archived tables. Every omitted column must be nullable or have a DEFAULT;
// generated and ALWAYS-identity columns are skipped automatically via pg_catalog.
var omittedColumns = map[string][]string{
	// Sign-ins belong to the source deployment: at the destination the
	// customer signs in again.
	"customers": {
		"signed_in_at",
	},
	// How many transactions a daily read answered is the source's own read;
	// the destination's first daily read counts its own.
	"psp_refresh_watermarks": {
		"rows_read",
	},
	// Credential evidence belongs to the source deployment's configuration;
	// the destination validates and fingerprints its own.
	"psps": {
		"credentials_validated_at",
		"webhook_endpoint_id",
		"webhook_digest",
		"credential_fingerprint",
		"credential_duplicate_at",
	},
	// Optimistic concurrency counter starts fresh at the destination.
	"subscriptions": {
		"row_version",
	},
	// Breaker attempts, operator approvals/cancels, claims and incident blocks
	// belong to the source deployment.
	"actions": {
		"claim_token",
		"destructive_action_id",
		"sent_attempt",
		"approved_at",
		"approved_by",
		"approval_reason",
		"canceled_at",
		"canceled_by",
		"cancel_reason",
		"admitted_at",
		"blocked_by",
	},
	// What a read of the provider last saw of a bound plan or price: the
	// destination's reads see it again.
	"price_psp_bindings": {
		"provider_retired_at",
		"provider_seen_at",
	},
	// The destination checks and tells its own alerts.
	"receivables": {
		"due_alerted_at",
	},
	"wallets": {
		"low_alerted_at",
		"depleted_alerted_at",
	},
	// Payment attempts are excluded analytics; mandates drop the FK reference.
	"mandates": {
		"storing_attempt_id",
	},
}

// derivedColumn is a column the archive does not carry: a restore sets it
// from the row's archived values, as its writers set it.
type derivedColumn struct {
	Name  string
	value func(row) *string
}

var derivedColumns = map[string][]derivedColumn{
	"subscriptions": {
		// An unverified subscription awaits its provider until the
		// destination reads it.
		{"unverified_reason", func(r row) *string {
			if r.text("status") != string(models.StatusUnverified) {
				return nil
			}
			return new(string(billing.UnverifiedAwaitingProvider))
		}},
		// A saved card OpenRails chooses pays it: its rail and policy say so.
		{"card_subscription", func(r row) *string {
			return new(strconv.FormatBool(models.CardSubscription(models.Rail(r.text("rail")), models.CollectionPolicy(r.text("collection_policy")))))
		}},
	},
}

// OmittedColumns returns the sorted column names omitted from the archive for
// table, or nil when no columns are omitted.
func OmittedColumns(table string) []string {
	cols := omittedColumns[table]
	if len(cols) == 0 {
		return nil
	}
	out := slices.Clone(cols)
	slices.Sort(out)
	return out
}

type columnPlan struct {
	Name    string
	Type    string
	NotNull bool
}

type tablePlan struct {
	Name      string
	Columns   []columnPlan
	Derived   []derivedColumn
	PKColumns []string
}

func (t *tablePlan) ColumnNames() []string {
	names := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		names[i] = c.Name
	}
	return names
}

// column is the index of the named archived column, or -1.
func (t *tablePlan) column(name string) int {
	return slices.IndexFunc(t.Columns, func(c columnPlan) bool { return c.Name == name })
}

type schemaPlan struct {
	SchemaName        string
	AllMerchantTables []string
	Tables            []tablePlan
	SchemaDigest      string
}

// introspectSchema discovers the active billing schema's merchant tables,
// archived columns, topological restore order, primary keys, and canonical
// schema digest from pg_catalog inside the active transaction.
func introspectSchema(ctx context.Context, tx pgx.Tx) (schemaPlan, error) {
	// 1. Resolve the active (possibly relocated) schema OID and name.
	var schemaOID uint32
	var schemaName string
	if err := tx.QueryRow(ctx, `SELECT n.oid, n.nspname
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.oid = 'billing.merchants'::regclass`).Scan(&schemaOID, &schemaName); err != nil {
		return schemaPlan{}, err
	}

	// 2. Discover all merchant-scoped tables via recursive FK reachability to
	// merchants in this schema that carry merchant_id uuid.
	rows, err := tx.Query(ctx, `WITH RECURSIVE reachable(oid) AS (
			SELECT oid FROM pg_class WHERE oid = 'billing.merchants'::regclass
			UNION
			SELECT fk.conrelid
			FROM pg_constraint fk
			JOIN reachable r ON fk.confrelid = r.oid
			JOIN pg_class c ON c.oid = fk.conrelid
			WHERE fk.contype = 'f'
			  AND c.relnamespace = $1
			  AND c.relkind IN ('r', 'p')
			  AND NOT c.relispartition
		)
		SELECT c.oid, c.relname
		FROM reachable r
		JOIN pg_class c ON c.oid = r.oid
		JOIN pg_attribute a ON a.attrelid = c.oid
			AND a.attname = 'merchant_id'
			AND NOT a.attisdropped
			AND a.atttypid = 'uuid'::regtype
		WHERE c.relnamespace = $1
		  AND c.relkind IN ('r', 'p')
		  AND NOT c.relispartition
		ORDER BY c.relname`, schemaOID)
	if err != nil {
		return schemaPlan{}, err
	}
	var allMerchantTables []string
	var archivedNames []string
	var archivedOIDs []uint32
	for rows.Next() {
		var oid uint32
		var name string
		if err := rows.Scan(&oid, &name); err != nil {
			rows.Close()
			return schemaPlan{}, err
		}
		allMerchantTables = append(allMerchantTables, name)
		if _, excluded := excludedTables[name]; !excluded {
			archivedNames = append(archivedNames, name)
			archivedOIDs = append(archivedOIDs, oid)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return schemaPlan{}, err
	}
	rows.Close()
	slices.Sort(allMerchantTables)
	slices.Sort(archivedNames)

	// 3. Read non-dropped columns of archived tables.
	colRows, err := tx.Query(ctx, `SELECT c.relname, a.attname, format_type(a.atttypid, a.atttypmod),
			a.attnotnull, a.atthasdef, a.attgenerated::text, a.attidentity::text
		FROM pg_attribute a
		JOIN pg_class c ON c.oid = a.attrelid
		WHERE c.oid = ANY($1::oid[])
		  AND a.attnum > 0
		  AND NOT a.attisdropped`, archivedOIDs)
	if err != nil {
		return schemaPlan{}, err
	}
	colsByTable := make(map[string][]columnPlan, len(archivedNames))
	derivedFound := map[string]bool{}
	for colRows.Next() {
		var table, name, typ, generated, identity string
		var notNull, hasDef bool
		if err := colRows.Scan(&table, &name, &typ, &notNull, &hasDef, &generated, &identity); err != nil {
			colRows.Close()
			return schemaPlan{}, err
		}
		if generated != "" || identity == "a" {
			continue
		}
		if slices.Contains(omittedColumns[table], name) {
			if notNull && !hasDef && identity == "" {
				colRows.Close()
				return schemaPlan{}, &Error{Code: "unsupported_state", Table: table, Err: fmt.Errorf("omitted column %s is NOT NULL without DEFAULT", name)}
			}
			continue
		}
		if slices.ContainsFunc(derivedColumns[table], func(d derivedColumn) bool { return d.Name == name }) {
			derivedFound[table+"."+name] = true
			continue
		}
		if valueTypes[typ] == nil {
			colRows.Close()
			return schemaPlan{}, &Error{Code: "unsupported_state", Table: table, Err: fmt.Errorf("archived column %s is %s, a type the archive cannot read", name, typ)}
		}
		colsByTable[table] = append(colsByTable[table], columnPlan{Name: name, Type: typ, NotNull: notNull})
	}
	if err := colRows.Err(); err != nil {
		colRows.Close()
		return schemaPlan{}, err
	}
	colRows.Close()
	for table, cols := range colsByTable {
		sortColumns(cols)
		if len(cols) == 0 || cols[0].Name != "merchant_id" {
			return schemaPlan{}, &Error{Code: "unsupported_state", Table: table, Err: fmt.Errorf("archived table lacks leading merchant_id")}
		}
		colsByTable[table] = cols
	}
	for table, derived := range derivedColumns {
		for _, d := range derived {
			if !derivedFound[table+"."+d.Name] {
				return schemaPlan{}, &Error{Code: "unsupported_state", Table: table, Err: fmt.Errorf("derived column %s is not an archived table's column", d.Name)}
			}
		}
	}

	// 4. Read non-deferrable FKs between archived tables for topological order.
	fkRows, err := tx.Query(ctx, `SELECT child.relname, parent.relname
		FROM pg_constraint fk
		JOIN pg_class child ON child.oid = fk.conrelid
		JOIN pg_class parent ON parent.oid = fk.confrelid
		WHERE fk.contype = 'f'
		  AND NOT fk.condeferrable
		  AND fk.conrelid = ANY($1::oid[])
		  AND fk.confrelid = ANY($1::oid[])
		  AND fk.conrelid <> fk.confrelid`, archivedOIDs)
	if err != nil {
		return schemaPlan{}, err
	}
	var edges []fkEdge
	for fkRows.Next() {
		var e fkEdge
		if err := fkRows.Scan(&e.child, &e.parent); err != nil {
			fkRows.Close()
			return schemaPlan{}, err
		}
		edges = append(edges, e)
	}
	if err := fkRows.Err(); err != nil {
		fkRows.Close()
		return schemaPlan{}, err
	}
	fkRows.Close()

	ordered, err := topoSort(archivedNames, edges)
	if err != nil {
		return schemaPlan{}, err
	}

	// 5. Read PK columns in key order for deterministic ORDER BY.
	pkRows, err := tx.Query(ctx, `SELECT c.relname, a.attname
		FROM pg_constraint con
		JOIN pg_class c ON c.oid = con.conrelid
		CROSS JOIN LATERAL unnest(con.conkey) WITH ORDINALITY AS k(attnum, ord)
		JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.attnum
		WHERE con.contype = 'p'
		  AND con.conrelid = ANY($1::oid[])
		ORDER BY c.relname, k.ord`, archivedOIDs)
	if err != nil {
		return schemaPlan{}, err
	}
	pksByTable := make(map[string][]string, len(archivedNames))
	for pkRows.Next() {
		var table, col string
		if err := pkRows.Scan(&table, &col); err != nil {
			pkRows.Close()
			return schemaPlan{}, err
		}
		pksByTable[table] = append(pksByTable[table], col)
	}
	if err := pkRows.Err(); err != nil {
		pkRows.Close()
		return schemaPlan{}, err
	}
	pkRows.Close()

	tables := make([]tablePlan, len(ordered))
	for i, name := range ordered {
		tables[i] = tablePlan{
			Name:      name,
			Columns:   colsByTable[name],
			Derived:   derivedColumns[name],
			PKColumns: pksByTable[name],
		}
	}
	return schemaPlan{
		SchemaName:        schemaName,
		AllMerchantTables: allMerchantTables,
		Tables:            tables,
		SchemaDigest:      computeSchemaDigest(tables),
	}, nil
}

type fkEdge struct {
	child  string
	parent string
}

// sortColumns orders merchant_id first, then all remaining columns lexically.
func sortColumns(cols []columnPlan) {
	slices.SortFunc(cols, func(a, b columnPlan) int {
		aMid, bMid := a.Name == "merchant_id", b.Name == "merchant_id"
		if aMid != bMid {
			if aMid {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
}

// topoSort orders tables so every non-deferrable parent precedes its children,
// breaking ties lexically for determinism. Returns an error on any cycle.
func topoSort(names []string, edges []fkEdge) ([]string, error) {
	children := make(map[string]map[string]struct{}, len(names))
	inDegree := make(map[string]int, len(names))
	for _, n := range names {
		inDegree[n] = 0
	}
	for _, e := range edges {
		if e.child == e.parent {
			continue
		}
		if _, ok := inDegree[e.child]; !ok {
			continue
		}
		if _, ok := inDegree[e.parent]; !ok {
			continue
		}
		if children[e.parent] == nil {
			children[e.parent] = make(map[string]struct{})
		}
		if _, dup := children[e.parent][e.child]; !dup {
			children[e.parent][e.child] = struct{}{}
			inDegree[e.child]++
		}
	}
	var ready []string
	for _, n := range names {
		if inDegree[n] == 0 {
			ready = append(ready, n)
		}
	}
	slices.Sort(ready)

	ordered := make([]string, 0, len(names))
	for len(ready) > 0 {
		u := ready[0]
		ready = ready[1:]
		ordered = append(ordered, u)
		for v := range children[u] {
			inDegree[v]--
			if inDegree[v] == 0 {
				ready = append(ready, v)
			}
		}
		slices.Sort(ready)
	}
	if len(ordered) != len(names) {
		var remaining []string
		for _, n := range names {
			if inDegree[n] > 0 {
				remaining = append(remaining, n)
			}
		}
		slices.Sort(remaining)
		return nil, &Error{Code: "unsupported_state", Err: fmt.Errorf("non-deferrable foreign-key cycle among archived tables: %s", strings.Join(remaining, ", "))}
	}
	return ordered, nil
}

// computeSchemaDigest fingerprints the logical archive schema independently of
// the physical PostgreSQL schema name and column attnum order.
func computeSchemaDigest(tables []tablePlan) string {
	h := sha256.New()
	for _, t := range tables {
		_, _ = fmt.Fprintf(h, "table:%s\n", t.Name)
		for _, c := range t.Columns {
			_, _ = fmt.Fprintf(h, "col:%s:%s:%t\n", c.Name, c.Type, c.NotNull)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// exportWhere selects the merchant's rows of table, in SQL literals: COPY
// takes no bind parameters.
func exportWhere(table string, id billing.MerchantID, _ time.Time) string {
	midLit := "'" + id.UUID().String() + "'::uuid"
	switch table {
	// A draft is the customer's cart, not billing history: priced live, it
	// holds no money and the customer fills it again at the destination.
	case "checkout_sessions":
		return "t.merchant_id = " + midLit + " AND t.status <> 'draft'"
	default:
		return "t.merchant_id = " + midLit
	}
}

// buildCountSQL counts the rows exportWhere selects, with none of the export's
// joins: a row its COPY missed fails the export.
func buildCountSQL(schemaName string, t tablePlan, id billing.MerchantID, now time.Time) string {
	return "SELECT count(*) FROM " + pgx.Identifier{schemaName, t.Name}.Sanitize() + " t WHERE " + exportWhere(t.Name, id, now)
}

// buildCopyToSQL constructs the schema-qualified COPY (...) TO STDOUT query
// for one archived table.
func buildCopyToSQL(schemaName string, t tablePlan, id billing.MerchantID, now time.Time) string {
	qual := pgx.Identifier{schemaName, t.Name}.Sanitize()
	cols := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		cols[i] = "t." + pgx.Identifier{c.Name}.Sanitize()
	}
	where := exportWhere(t.Name, id, now)
	if t.Name == "payments" {
		midLit := "'" + id.UUID().String() + "'::uuid"
		return "COPY (WITH RECURSIVE lineage AS (" +
			"SELECT id, 0 AS depth FROM " + qual + " WHERE merchant_id = " + midLit + " AND refunded_payment_id IS NULL " +
			"UNION ALL " +
			"SELECT c.id, l.depth + 1 FROM " + qual + " c JOIN lineage l ON c.refunded_payment_id = l.id WHERE c.merchant_id = " + midLit +
			") SELECT " + strings.Join(cols, ", ") + " FROM " + qual + " t JOIN lineage l ON l.id = t.id WHERE " + where + " ORDER BY l.depth, t.id) TO STDOUT"
	}
	var orderParts []string
	if len(t.PKColumns) > 0 {
		orderParts = make([]string, len(t.PKColumns))
		for i, pk := range t.PKColumns {
			orderParts[i] = "t." + pgx.Identifier{pk}.Sanitize()
		}
	} else {
		orderParts = make([]string, len(t.Columns))
		for i, c := range t.Columns {
			orderParts[i] = "t." + pgx.Identifier{c.Name}.Sanitize() + `::text COLLATE "C" NULLS FIRST`
		}
	}
	return "COPY (SELECT " + strings.Join(cols, ", ") + " FROM " + qual + " t WHERE " + where + " ORDER BY " + strings.Join(orderParts, ", ") + ") TO STDOUT"
}

// buildCopyFromSQL constructs the schema-qualified COPY ... FROM STDIN command
// for one archived table: its archived columns, then its derived ones.
func buildCopyFromSQL(schemaName string, t tablePlan) string {
	qual := pgx.Identifier{schemaName, t.Name}.Sanitize()
	cols := make([]string, 0, len(t.Columns)+len(t.Derived))
	for _, c := range t.Columns {
		cols = append(cols, pgx.Identifier{c.Name}.Sanitize())
	}
	for _, d := range t.Derived {
		cols = append(cols, pgx.Identifier{d.Name}.Sanitize())
	}
	return "COPY " + qual + " (" + strings.Join(cols, ", ") + ") FROM STDIN"
}

// SnapshotTable describes one table parsed from api/schema.txt for static
// archive schema verification.
type SnapshotTable struct {
	Name        string
	Columns     []SnapshotColumn
	ForeignKeys []SnapshotForeignKey
}

// SnapshotColumn describes one column parsed from api/schema.txt.
type SnapshotColumn struct {
	Name      string
	Type      string
	NotNull   bool
	HasDef    bool
	Generated bool
	Identity  bool
}

// SnapshotForeignKey describes one foreign key constraint parsed from api/schema.txt.
type SnapshotForeignKey struct {
	Columns    []string
	RefTable   string
	Deferrable bool
}

// CheckSchemaSnapshot verifies that the static schema snapshot satisfies all
// merchant archive invariants: every table is either excluded or FK-reachable
// to merchants with merchant_id uuid, every omitted column exists and has a
// default or is nullable, every derived column and every column the content
// screen names is an archived column, no archived column holds a foreign key
// to an excluded table, and non-deferrable FKs among archived tables are
// acyclic.
func CheckSchemaSnapshot(tables []SnapshotTable) error {
	byName := make(map[string]SnapshotTable, len(tables))
	for _, t := range tables {
		byName[t.Name] = t
	}
	if _, ok := byName["merchants"]; !ok {
		return fmt.Errorf("schema snapshot lacks billing.merchants")
	}
	for name := range excludedTables {
		if _, ok := byName[name]; !ok {
			return fmt.Errorf("excludedTables names billing.%s, which is not in the schema snapshot", name)
		}
	}
	// Compute recursive FK reachability to merchants.
	reachable := map[string]bool{"merchants": true}
	for changed := true; changed; {
		changed = false
		for _, t := range tables {
			if reachable[t.Name] {
				continue
			}
			for _, fk := range t.ForeignKeys {
				if reachable[fk.RefTable] {
					reachable[t.Name] = true
					changed = true
					break
				}
			}
		}
	}

	hasMerchantID := func(t SnapshotTable) bool {
		for _, c := range t.Columns {
			if c.Name == "merchant_id" && c.Type == "uuid" {
				return true
			}
		}
		return false
	}

	archived := make(map[string]SnapshotTable)
	for _, t := range tables {
		if _, excluded := excludedTables[t.Name]; excluded {
			continue
		}
		if !reachable[t.Name] || !hasMerchantID(t) {
			return fmt.Errorf("billing.%s is not excluded and is not FK-reachable to merchants with merchant_id uuid: decide whether the archive carries or excludes it in internal/merchantarchive/schema.go", t.Name)
		}
		archived[t.Name] = t
	}

	for name := range freshTables {
		t, ok := byName[name]
		if !ok || !hasMerchantID(t) {
			return fmt.Errorf("freshTables names billing.%s, which is not a merchant-scoped table in the schema snapshot", name)
		}
	}

	// archivedColumn is the named column of an archived table, carried or
	// derived: neither omitted nor generated.
	archivedColumn := func(table, name string) (SnapshotColumn, error) {
		t, ok := archived[table]
		if !ok {
			return SnapshotColumn{}, fmt.Errorf("billing.%s is not an archived table", table)
		}
		i := slices.IndexFunc(t.Columns, func(c SnapshotColumn) bool { return c.Name == name })
		if i < 0 {
			return SnapshotColumn{}, fmt.Errorf("billing.%s.%s does not exist in the schema snapshot", table, name)
		}
		c := t.Columns[i]
		if c.Generated || c.Identity {
			return c, fmt.Errorf("billing.%s.%s is generated", table, name)
		}
		if slices.Contains(omittedColumns[table], name) {
			return c, fmt.Errorf("billing.%s.%s is omitted", table, name)
		}
		return c, nil
	}

	// Validate omittedColumns.
	for table, omitted := range omittedColumns {
		t, ok := archived[table]
		if !ok {
			return fmt.Errorf("omittedColumns names billing.%s, which is not an archived table", table)
		}
		colByName := make(map[string]SnapshotColumn, len(t.Columns))
		for _, c := range t.Columns {
			colByName[c.Name] = c
		}
		for _, colName := range omitted {
			if colName == "merchant_id" {
				return fmt.Errorf("omittedColumns cannot omit billing.%s.merchant_id", table)
			}
			c, exists := colByName[colName]
			if !exists {
				return fmt.Errorf("omittedColumns names billing.%s.%s, which does not exist in the schema snapshot", table, colName)
			}
			if c.Generated || c.Identity {
				return fmt.Errorf("omittedColumns names billing.%s.%s, which is already skipped as generated/identity", table, colName)
			}
			if c.NotNull && !c.HasDef {
				return fmt.Errorf("omittedColumns names billing.%s.%s, which is NOT NULL without DEFAULT", table, colName)
			}
		}
	}

	for table, derived := range derivedColumns {
		for _, d := range derived {
			if _, err := archivedColumn(table, d.Name); err != nil {
				return fmt.Errorf("derivedColumns: %w", err)
			}
		}
	}
	for _, name := range screenedColumns() {
		table, column, _ := strings.Cut(name, ".")
		c, err := archivedColumn(table, column)
		if err != nil {
			return fmt.Errorf("the content screen names %s: %w", name, err)
		}
		if kindOf(c.Type) == notText {
			return fmt.Errorf("the content screen names %s, which is not text", name)
		}
	}
	for _, name := range readColumns {
		table, column, _ := strings.Cut(name, ".")
		if _, err := archivedColumn(table, column); err != nil {
			return fmt.Errorf("the content screen reads %s: %w", name, err)
		}
	}
	for _, t := range archived {
		for _, c := range t.Columns {
			if valueTypes[c.Type] == nil && !c.Generated && !c.Identity && !slices.Contains(omittedColumns[t.Name], c.Name) {
				return fmt.Errorf("billing.%s.%s is %s, a type the archive cannot read before PostgreSQL does: give valueTypes a reader", t.Name, c.Name, c.Type)
			}
		}
	}

	// Check FKs from archived tables: no non-omitted FK to an excluded table
	// (other than merchants), and non-deferrable FKs among archived tables
	// form a DAG.
	var edges []fkEdge
	for _, t := range archived {
		omitted := omittedColumns[t.Name]
		for _, fk := range t.ForeignKeys {
			if _, isExcluded := excludedTables[fk.RefTable]; isExcluded && fk.RefTable != "merchants" {
				allOmitted := true
				for _, col := range fk.Columns {
					if col != "merchant_id" && !slices.Contains(omitted, col) {
						allOmitted = false
						break
					}
				}
				if !allOmitted {
					return fmt.Errorf("archived table billing.%s has foreign key (%s) to excluded table billing.%s without omitting those columns", t.Name, strings.Join(fk.Columns, ", "), fk.RefTable)
				}
			}
			if !fk.Deferrable && fk.RefTable != t.Name {
				if _, ok := archived[fk.RefTable]; ok {
					edges = append(edges, fkEdge{child: t.Name, parent: fk.RefTable})
				}
			}
		}
	}
	if _, err := topoSort(slices.Sorted(maps.Keys(archived)), edges); err != nil {
		return err
	}
	return nil
}
