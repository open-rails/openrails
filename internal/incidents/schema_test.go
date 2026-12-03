package incidents

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
)

// Every registered type passes incidents.type's CHECK, read from the
// migrations, so raising it cannot fail on insert.
func TestTypesMatchTheSchema(t *testing.T) {
	pattern := schemaTypePattern(t)
	for _, typ := range Types() {
		if !pattern.MatchString(typ.Name) {
			t.Errorf("type %q fails incidents.type's CHECK %s", typ.Name, pattern)
		}
	}
}

// schemaTypePattern is the CHECK on incidents.type as the last migration
// creating the table states it.
func schemaTypePattern(t *testing.T) *regexp.Regexp {
	t.Helper()
	files, err := fs.Glob(postgresmigrations.FS, "*.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	check := regexp.MustCompile(`\n\s+type text NOT NULL CHECK \(type ~ '([^']+)'\)`)
	var found string
	for _, name := range files {
		sql, err := fs.ReadFile(postgresmigrations.FS, name)
		if err != nil {
			t.Fatal(err)
		}
		_, table, ok := strings.Cut(string(sql), "CREATE TABLE billing.incidents (")
		if !ok {
			continue
		}
		table, _, _ = strings.Cut(table, "\n);")
		m := check.FindStringSubmatch(table)
		if m == nil {
			t.Fatalf("%s: billing.incidents states no CHECK on type", name)
		}
		found = m[1]
	}
	if found == "" {
		t.Fatal("no migration creates billing.incidents")
	}
	return regexp.MustCompile(found)
}
