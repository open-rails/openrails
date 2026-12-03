package merchantarchive

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/open-rails/openrails/internal/merchantarchive/contract"
)

// A restored subscription states its derived columns as text cast to their
// types: card_subscription is a boolean its rail and policy decide.
func TestDerivedColumnsCastToTheirTypes(t *testing.T) {
	p := contract.Profiles[slices.IndexFunc(contract.Profiles, func(p contract.Profile) bool { return p.Name == "subscriptions" })]
	values := make([]*string, len(p.Columns))
	for name, v := range map[string]string{"rail": "nmi", "collection_policy": "nmi_schedule", "status": "unverified"} {
		values[slices.IndexFunc(p.Columns, func(c contract.Column) bool { return c.Name == name })] = &v
	}
	derived, err := derive(p, values)
	if err != nil || len(derived) != 2 || derived[0] != "awaiting_provider" || derived[1] != "true" {
		t.Fatalf("derived = %v, %v", derived, err)
	}
	n := len(p.Columns)
	query := insertQuery(p, derivedColumns[p.Name]...)
	if !strings.Contains(query, `"unverified_reason","card_subscription")`) || !strings.HasSuffix(query, fmt.Sprintf("$%d::text::text,$%d::text::boolean", n+1, n+2)) {
		t.Fatalf("insert = %s", query)
	}
}
