package entitlements

import (
	"strings"
	"testing"
)

func TestCombinedEntitlementQueriesWellFormed(t *testing.T) {
	q := loadCombinedQueries()

	cases := []struct {
		name           string
		sql            string
		requiredTokens []string
	}{
		{
			name: "checkWithGrants",
			sql:  q.checkWithGrants,
			requiredTokens: []string{
				"WITH derived AS (",
				"billing.catalog_grants",
				"$1::uuid[]",
				"$2::text[]",
				"$6::uuid",
				"$7::int",
				"GROUP BY customer_id, entitlement",
			},
		},
		{
			name: "listPageWithGrants",
			sql:  q.listPageWithGrants,
			requiredTokens: []string{
				"WITH derived AS (",
				"WITH owned AS MATERIALIZED",
				"billing.catalog_grants",
				"$1::uuid",
				"$2::text",
				"$3::uuid",
				"$4::text",
				"$5::text",
				"$6::int",
				"$7::uuid[]",
				`ORDER BY customer_id, entitlement COLLATE "C"`,
			},
		},
		{
			name: "checkBoundaryWithGrants",
			sql:  q.checkBoundaryWithGrants,
			requiredTokens: []string{
				"WITH derived AS (",
				"billing.catalog_grants",
				"$1::text[]",
				"$2::timestamptz",
				"$3::uuid",
				"$6::uuid",
				"LEFT JOIN granted g ON g.entitlement = d.entitlement",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if strings.Contains(tc.sql, "-- name:") {
				t.Fatalf("%s unexpectedly retained sqlc header comment", tc.name)
			}
			for _, tok := range tc.requiredTokens {
				if !strings.Contains(tc.sql, tok) {
					t.Errorf("%s missing expected token %q", tc.name, tok)
				}
			}
			// Verify balanced parentheses.
			depth := 0
			for _, r := range tc.sql {
				switch r {
				case '(':
					depth++
				case ')':
					depth--
					if depth < 0 {
						t.Fatalf("%s has unbalanced closing parenthesis", tc.name)
					}
				}
			}
			if depth != 0 {
				t.Fatalf("%s has %d unclosed parentheses", tc.name, depth)
			}
		})
	}
}
