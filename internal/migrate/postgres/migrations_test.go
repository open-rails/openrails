package postgresmigrations_test

import (
	"io/fs"
	"strings"
	"testing"

	delivery "github.com/open-rails/user-intelligence/delivery/postgres"

	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
)

// The baseline writes out the delivery receipt table the store reads and
// writes: each column, constraint and index of delivery.SchemaSQL as the
// store declares it, OpenRails' own keys and checks beside them.
func TestBaselineHoldsDeliveryReceipts(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0001_schema.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	baseline := string(raw)
	store := strings.ReplaceAll(delivery.SchemaSQL("billing"), `"billing".`, "billing.")
	table := "CREATE TABLE billing." + delivery.Table + " ("
	held := tableBody(t, baseline, table)
	for _, line := range tableBody(t, store, table) {
		if !containsLine(held, line) {
			t.Errorf("the baseline's %s lacks the store's %q", delivery.Table, line)
		}
	}
	for _, statement := range strings.Split(store, ";") {
		statement = strings.TrimSpace(statement)
		if strings.HasPrefix(statement, "CREATE INDEX") && !strings.Contains(baseline, statement+";") {
			t.Errorf("the baseline lacks the store's %q", statement)
		}
	}
}

// tableBody is the column and constraint lines of the CREATE TABLE that
// starts with header, without their trailing commas.
func tableBody(t *testing.T, sql, header string) []string {
	t.Helper()
	start := strings.Index(sql, header)
	if start < 0 {
		t.Fatalf("no %q", header)
	}
	body := sql[start+len(header):]
	end := strings.Index(body, "\n);")
	if end < 0 {
		t.Fatalf("%q does not end", header)
	}
	var lines []string
	for _, line := range strings.Split(body[:end], "\n") {
		if line = strings.TrimSuffix(strings.TrimSpace(line), ","); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func containsLine(lines []string, want string) bool {
	for _, line := range lines {
		if line == want {
			return true
		}
	}
	return false
}
