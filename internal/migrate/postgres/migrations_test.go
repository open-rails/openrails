package postgresmigrations_test

import (
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"

	delivery "github.com/open-rails/user-intelligence/delivery/postgres"
	notifyriver "github.com/open-rails/user-intelligence/notify/river"

	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
)

// The baseline writes out the delivery receipt table the store reads and
// writes: each column, constraint and index of delivery.SchemaV1 as the
// store declares it, OpenRails' own keys and checks beside them.
func TestBaselineHoldsDeliveryReceipts(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0001_schema.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	baseline := string(raw)
	store, err := delivery.SchemaV1("billing")
	if err != nil {
		t.Fatal(err)
	}
	store = strings.ReplaceAll(store, `"billing".`, "billing.")
	table := "CREATE TABLE billing." + delivery.Table + " ("
	held := tableBody(t, baseline, table)
	for _, line := range tableBody(t, store, table) {
		if !slices.Contains(held, line) {
			t.Errorf("the baseline's %s lacks the store's %q", delivery.Table, line)
		}
	}
	for _, statement := range strings.Split(store, ";") {
		at := strings.Index(statement, "CREATE INDEX")
		if at < 0 {
			continue
		}
		if statement = strings.TrimSpace(statement[at:]); !strings.Contains(baseline, statement+";") {
			t.Errorf("the baseline lacks the store's %q", statement)
		}
	}
	// The status check names every status the store writes, and no other.
	var check string
	for _, line := range held {
		if strings.HasPrefix(line, "status text") {
			check = line
		}
	}
	listed := regexp.MustCompile(`'([a-z_]+)'`).FindAllStringSubmatch(check, -1)
	var names []string
	for _, m := range listed {
		names = append(names, m[1])
	}
	var want []string
	for _, s := range delivery.Statuses() {
		want = append(want, string(s))
	}
	if len(want) != 9 || fmt.Sprint(names) != fmt.Sprint(want) {
		t.Errorf("the status check allows %v; the store writes %v", names, want)
	}
}

// The baseline holds the inbox queue's version table exactly as
// river.SchemaV1 declares it: the queue writes it in the billing transaction.
func TestBaselineHoldsNotificationVersions(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0001_schema.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	queue, err := notifyriver.SchemaV1("billing")
	if err != nil {
		t.Fatal(err)
	}
	queue = strings.ReplaceAll(queue, `"billing".`, "billing.")
	table := "CREATE TABLE billing.notification_versions ("
	held, want := tableBody(t, string(raw), table), tableBody(t, queue, table)
	if fmt.Sprint(held) != fmt.Sprint(want) {
		t.Errorf("the baseline's notification_versions is\n%q\nthe queue declares\n%q", held, want)
	}
	if strings.Count(queue, "CREATE ") != 1 {
		t.Errorf("the queue's schema declares more than its table: copy it into the baseline")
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
