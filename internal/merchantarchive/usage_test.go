package merchantarchive

import (
	"reflect"
	"testing"

	"github.com/open-rails/openrails/internal/eventstore"
)

// The event store's tables are screened as the store archives them: each row
// is as wide as its export, and its text columns are screened.
func TestEventStoreRowsAreTheStoresWidth(t *testing.T) {
	text := map[string][]string{}
	for i, table := range eventstore.ArchiveTables {
		names, _ := eventstore.ArchiveColumns(table)
		screened := eventStoreTables[i]
		if screened.name != eventStorePrefix+table || screened.columns != 1+len(names) {
			t.Fatalf("%s screens %d columns, the store archives %d after merchant_id", screened.name, screened.columns, len(names))
		}
		for c := 1; c < screened.columns; c++ {
			if column, ok := screened.text[c]; ok {
				text[table] = append(text[table], column)
			}
		}
	}
	want := map[string][]string{
		eventstore.ArchivePeriods: {"currency", "meter", "cell"},
		eventstore.ArchiveHistory: {"currency", "event_type", "meter", "cell"},
		eventstore.ArchiveLimits:  {"limit_key"},
	}
	if len(eventStoreTables) != len(eventstore.ArchiveTables) || !reflect.DeepEqual(text, want) {
		t.Fatalf("screened text %v, want %v", text, want)
	}
	names, _ := eventstore.ArchiveColumns(eventstore.ArchiveHistory)
	row := make([]*string, 1+len(names))
	if err := eventStoreTables[eventStoreTableIndex(eventStorePrefix+eventstore.ArchiveHistory)].inspect(row); err != nil {
		t.Fatalf("a usage history row as exported: %v", err)
	}
}
