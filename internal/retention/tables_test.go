package retention_test

import (
	"bufio"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/retention"
)

// TestTablesMatchSchema holds retention.Tables to the schema: the snapshot
// the migrations install lists exactly its tables, and each table's latest
// comment states its rule.
func TestTablesMatchSchema(t *testing.T) {
	snapshot, err := os.Open("../../api/schema.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	var schema []string
	lines := bufio.NewScanner(snapshot)
	for lines.Scan() {
		if name, ok := strings.CutPrefix(lines.Text(), "table billing."); ok {
			name, rest, _ := strings.Cut(name, " ")
			if strings.Contains(rest, "PARTITION BY") {
				t.Errorf("table %s is partitioned: nothing creates or drops partitions", name)
			}
			schema = append(schema, name)
		}
	}
	if err := lines.Err(); err != nil {
		t.Fatal(err)
	}
	if len(schema) == 0 {
		t.Fatal("api/schema.txt lists no table")
	}
	for _, name := range schema {
		if _, ok := retention.Tables[name]; !ok {
			t.Errorf("table %s has no retention class in retention.Tables", name)
		}
	}
	for name := range retention.Tables {
		if !slices.Contains(schema, name) {
			t.Errorf("retention.Tables classifies %s, which the schema does not have", name)
		}
	}

	comments := tableComments(t)
	for name, table := range retention.Tables {
		comment, ok := comments[name]
		switch {
		case !ok:
			t.Errorf("table %s has no comment", name)
		case table.Class == retention.State && strings.Contains(comment, "Retention:"):
			t.Errorf("state table %s states a retention rule", name)
		case table.Class != retention.State && !strings.Contains(comment, "Retention: "+table.Rule):
			t.Errorf("table %s's comment does not state its rule %q", name, table.Rule)
		}
	}
}

// TestOutboxIntentTypesAreOneList holds the cleanup to OutboxIntentTypes:
// the queries that find and delete finished outbox intents name exactly it,
// and the partial index they read covers it.
func TestOutboxIntentTypesAreOneList(t *testing.T) {
	want := slices.Sorted(slices.Values(retention.OutboxIntentTypes))
	queries, err := os.ReadFile("../db/queries/retention.sql")
	if err != nil {
		t.Fatal(err)
	}
	lists := outboxList.FindAllStringSubmatch(string(queries), -1)
	if len(lists) != 2 {
		t.Fatalf("retention.sql: want the merchant discovery's and the delete's outbox lists, found %d", len(lists))
	}
	for _, list := range lists {
		if got := quotedList(list[1]); !slices.Equal(got, want) {
			t.Errorf("retention.sql lists %v, retention.OutboxIntentTypes %v", got, want)
		}
	}

	files, err := fs.Glob(postgresmigrations.FS, "*.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(files)
	var covered []string
	for _, file := range files {
		sql, err := fs.ReadFile(postgresmigrations.FS, file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range outboxIndex.FindAllStringSubmatch(string(sql), -1) {
			covered = quotedList(m[1])
		}
	}
	if covered == nil {
		t.Fatal("no migration creates actions_updated_at_idx")
	}
	for _, typ := range want {
		if !slices.Contains(covered, typ) {
			t.Errorf("actions_updated_at_idx does not cover %q: its cleanup cannot use the index", typ)
		}
	}
}

// TestDeleteAllowanceLogMatchesPrimaryKey ensures DeleteAllowanceLogBefore
// targets billing.allowance_log's exact primary key columns in both its outer
// IN tuple and inner subquery so bounded deletion never crosses sibling rows.
func TestDeleteAllowanceLogMatchesPrimaryKey(t *testing.T) {
	schemaBytes, err := os.ReadFile("../../api/schema.txt")
	if err != nil {
		t.Fatal(err)
	}
	pkMatch := allowanceLogPK.FindStringSubmatch(string(schemaBytes))
	if len(pkMatch) != 2 {
		t.Fatal("api/schema.txt: allowance_log_pkey not found")
	}
	var wantCols []string
	for _, col := range strings.Split(pkMatch[1], ",") {
		wantCols = append(wantCols, strings.TrimSpace(col))
	}

	queries, err := os.ReadFile("../db/queries/retention.sql")
	if err != nil {
		t.Fatal(err)
	}
	qMatch := deleteAllowanceLogQuery.FindStringSubmatch(string(queries))
	if len(qMatch) != 3 {
		t.Fatal("retention.sql: DeleteAllowanceLogBefore tuple/subquery not found")
	}
	stripAlias := func(tuple string) []string {
		var cols []string
		for _, part := range strings.Split(tuple, ",") {
			part = strings.TrimSpace(part)
			if _, col, ok := strings.Cut(part, "."); ok {
				part = col
			}
			cols = append(cols, part)
		}
		return cols
	}
	if got := stripAlias(qMatch[1]); !slices.Equal(got, wantCols) {
		t.Errorf("DeleteAllowanceLogBefore WHERE tuple = %v, want allowance_log PK %v", got, wantCols)
	}
	if got := stripAlias(qMatch[2]); !slices.Equal(got, wantCols) {
		t.Errorf("DeleteAllowanceLogBefore SELECT tuple = %v, want allowance_log PK %v", got, wantCols)
	}
}

var (
	outboxList              = regexp.MustCompile(`pi\.intent_type IN \(([^)]*)\)`)
	outboxIndex             = regexp.MustCompile(`(?s)CREATE INDEX actions_updated_at_idx\b[^;]*?intent_type IN \(([^)]*)\)`)
	allowanceLogPK          = regexp.MustCompile(`constraint allowance_log_pkey PRIMARY KEY \(([^)]+)\)`)
	deleteAllowanceLogQuery = regexp.MustCompile(`(?s)-- name: DeleteAllowanceLogBefore :execrows\s+DELETE FROM billing\.allowance_log l\s+WHERE \(([^)]+)\) IN \(\s+SELECT ([^\n]+)`)
)

// quotedList is a SQL list of string literals, sorted.
func quotedList(list string) []string {
	var out []string
	for _, item := range strings.Split(list, ",") {
		out = append(out, strings.Trim(strings.TrimSpace(item), "'"))
	}
	return slices.Sorted(slices.Values(out))
}

var tableComment = regexp.MustCompile(`(?s)COMMENT ON TABLE billing\.([a-z0-9_]+) IS '((?:[^']|'')*)'`)

// tableComments is each table's comment as the last migration to set it left
// it.
func tableComments(t *testing.T) map[string]string {
	t.Helper()
	files, err := fs.Glob(postgresmigrations.FS, "*.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(files)
	out := map[string]string{}
	for _, file := range files {
		sql, err := fs.ReadFile(postgresmigrations.FS, file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range tableComment.FindAllStringSubmatch(string(sql), -1) {
			out[m[1]] = strings.ReplaceAll(m[2], "''", "'")
		}
	}
	return out
}
