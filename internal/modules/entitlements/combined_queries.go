package entitlements

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/internal/db/gen"
)

// combinedEntitlementQueries wraps the sqlc-generated derived entitlement
// queries with billing.catalog_grants in a single CTE statement so PostgreSQL
// evaluates both sources against one MVCC snapshot in 1 round-trip without
// BEGIN REPEATABLE READ / COMMIT.
type combinedEntitlementQueries struct {
	checkWithGrants         string
	listPageWithGrants      string
	checkBoundaryWithGrants string
}

var (
	combinedQueriesOnce sync.Once
	combinedQueries     combinedEntitlementQueries
)

var errSQLCaptured = errors.New("entitlements: sql captured")

type captureSQLDBTX struct {
	sql string
}

func (c *captureSQLDBTX) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errSQLCaptured
}

func (c *captureSQLDBTX) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	c.sql = sql
	return nil, errSQLCaptured
}

func (c *captureSQLDBTX) QueryRow(context.Context, string, ...any) pgx.Row {
	return nil
}

func stripSQLHeader(raw string) string {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	start := 0
	for start < len(lines) {
		trimmed := strings.TrimSpace(lines[start])
		if trimmed == "" || strings.HasPrefix(trimmed, "--") {
			start++
			continue
		}
		break
	}
	body := strings.TrimSpace(strings.Join(lines[start:], "\n"))
	return strings.TrimRight(body, "; \t\r\n")
}

func loadCombinedQueries() combinedEntitlementQueries {
	combinedQueriesOnce.Do(func() {
		ctx := context.Background()

		var capCheck captureSQLDBTX
		_, _ = gen.New(&capCheck).CheckDerivedEntitlements(ctx, gen.CheckDerivedEntitlementsParams{})
		checkBody := stripSQLHeader(capCheck.sql)

		var capList captureSQLDBTX
		_, _ = gen.New(&capList).ListDerivedEntitlementsPage(ctx, gen.ListDerivedEntitlementsPageParams{})
		listBody := stripSQLHeader(capList.sql)

		var capBoundary captureSQLDBTX
		_, _ = gen.New(&capBoundary).CheckDerivedEntitlementsWithBoundary(ctx, gen.CheckDerivedEntitlementsWithBoundaryParams{})
		boundaryBody := stripSQLHeader(capBoundary.sql)

		// Parameter mapping matches gen.CheckDerivedEntitlements:
		// $1=CustomerIds, $2=Entitlements, $3=AtTime, $4=SuspendWhenHeld,
		// $5=SuspendDuringDunning, $6=MerchantID, $7=RowLimit.
		combinedQueries.checkWithGrants = `-- name: CheckDerivedEntitlements :many
WITH derived AS (
` + checkBody + `
),
granted AS (
	SELECT DISTINCT c.customer_id::uuid AS customer_id, k.key::text AS entitlement, 0::int AS quantity
	FROM billing.catalog_grants g
	CROSS JOIN LATERAL unnest(g.entitlements) AS k(key)
	CROSS JOIN unnest($1::uuid[]) AS c(customer_id)
	WHERE g.merchant_id = $6::uuid
	  AND g.superseded_at IS NULL
	  AND k.key = ANY($2::text[])
)
SELECT customer_id, entitlement, MAX(quantity)::int AS quantity
FROM (
	SELECT customer_id, entitlement, quantity FROM derived
	UNION ALL
	SELECT customer_id, entitlement, quantity FROM granted
) combined
GROUP BY customer_id, entitlement`

		// Parameter mapping matches gen.ListDerivedEntitlementsPage:
		// $1=MerchantID, $2=LowKey, $3=AfterCustomer, $4=AfterKey, $5=BeforeKey,
		// $6=RowLimit, $7=CustomerIds, $8=AtTime, $9=SuspendWhenHeld,
		// $10=SuspendDuringDunning.
		combinedQueries.listPageWithGrants = `-- name: ListDerivedEntitlementsPage :many
WITH derived AS (
` + listBody + `
),
granted AS (
	SELECT c.customer_id::uuid AS customer_id, k.entitlement::text AS entitlement, 0::int AS quantity
	FROM unnest($7::uuid[]) AS c(customer_id)
	CROSS JOIN LATERAL (
		SELECT DISTINCT gkey.key COLLATE "C" AS entitlement
		FROM billing.catalog_grants g
		CROSS JOIN LATERAL unnest(g.entitlements) AS gkey(key)
		WHERE g.merchant_id = $1::uuid
		  AND g.superseded_at IS NULL
		  AND gkey.key COLLATE "C" >= $2::text
		  AND gkey.key COLLATE "C" > CASE WHEN c.customer_id = $3::uuid THEN $4::text ELSE '' END
		  AND ($5::text = '' OR gkey.key COLLATE "C" < $5::text)
		ORDER BY 1
		LIMIT $6::int
	) k
	WHERE c.customer_id >= $3::uuid
)
SELECT customer_id, entitlement, MAX(quantity)::int AS quantity
FROM (
	SELECT customer_id, entitlement, quantity FROM derived
	UNION ALL
	SELECT customer_id, entitlement, quantity FROM granted
) combined
GROUP BY customer_id, entitlement
ORDER BY customer_id, entitlement COLLATE "C"
LIMIT $6::int`

		// Parameter mapping matches gen.CheckDerivedEntitlementsWithBoundary:
		// $1=Entitlements, $2=AtTime, $3=CustomerID, $4=SuspendWhenHeld,
		// $5=SuspendDuringDunning, $6=MerchantID.
		combinedQueries.checkBoundaryWithGrants = `-- name: CheckDerivedEntitlementsWithBoundary :many
WITH derived AS (
` + boundaryBody + `
),
granted AS (
	SELECT DISTINCT k.key::text AS entitlement
	FROM billing.catalog_grants g
	CROSS JOIN LATERAL unnest(g.entitlements) AS k(key)
	WHERE g.merchant_id = $6::uuid
	  AND g.superseded_at IS NULL
	  AND k.key = ANY($1::text[])
)
SELECT d.entitlement,
       (d.allowed OR g.entitlement IS NOT NULL)::boolean AS allowed,
       d.quantity,
       d.valid_until
FROM derived d
LEFT JOIN granted g ON g.entitlement = d.entitlement`
	})
	return combinedQueries
}

func checkDerivedEntitlementsWithGrants(ctx context.Context, dbtx gen.DBTX, arg gen.CheckDerivedEntitlementsParams) ([]gen.CheckDerivedEntitlementsRow, error) {
	rows, err := dbtx.Query(ctx, loadCombinedQueries().checkWithGrants,
		arg.CustomerIds,
		arg.Entitlements,
		arg.AtTime,
		arg.SuspendWhenHeld,
		arg.SuspendDuringDunning,
		arg.MerchantID,
		arg.RowLimit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []gen.CheckDerivedEntitlementsRow
	for rows.Next() {
		var i gen.CheckDerivedEntitlementsRow
		if err := rows.Scan(&i.CustomerID, &i.Entitlement, &i.Quantity); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func listDerivedEntitlementsPageWithGrants(ctx context.Context, dbtx gen.DBTX, arg gen.ListDerivedEntitlementsPageParams) ([]gen.ListDerivedEntitlementsPageRow, error) {
	rows, err := dbtx.Query(ctx, loadCombinedQueries().listPageWithGrants,
		arg.MerchantID,
		arg.LowKey,
		arg.AfterCustomer,
		arg.AfterKey,
		arg.BeforeKey,
		arg.RowLimit,
		arg.CustomerIds,
		arg.AtTime,
		arg.SuspendWhenHeld,
		arg.SuspendDuringDunning,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []gen.ListDerivedEntitlementsPageRow
	for rows.Next() {
		var i gen.ListDerivedEntitlementsPageRow
		if err := rows.Scan(&i.CustomerID, &i.Entitlement, &i.Quantity); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func checkDerivedEntitlementsWithBoundaryAndGrants(ctx context.Context, dbtx gen.DBTX, arg gen.CheckDerivedEntitlementsWithBoundaryParams) ([]gen.CheckDerivedEntitlementsWithBoundaryRow, error) {
	rows, err := dbtx.Query(ctx, loadCombinedQueries().checkBoundaryWithGrants,
		arg.Entitlements,
		arg.AtTime,
		arg.CustomerID,
		arg.SuspendWhenHeld,
		arg.SuspendDuringDunning,
		arg.MerchantID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []gen.CheckDerivedEntitlementsWithBoundaryRow
	for rows.Next() {
		var i gen.CheckDerivedEntitlementsWithBoundaryRow
		if err := rows.Scan(&i.Entitlement, &i.Allowed, &i.Quantity, &i.ValidUntil); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}
