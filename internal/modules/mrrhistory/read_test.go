package mrrhistory

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestReferencedTablesWordBoundaries(t *testing.T) {
	require.Equal(t, []string{"mrr_now_items"}, ReferencedTables("SELECT * FROM mrr_now_items ni"))
	require.Equal(t, []string{"mrr_now"}, ReferencedTables("SELECT * FROM mrr_now n"))
	require.Equal(t, []string{"mrr_now", "mrr_now_items"}, ReferencedTables("SELECT * FROM mrr_now n JOIN mrr_now_items ni ON true"))
	require.Equal(t, []string{"mrr_ep_items"}, ReferencedTables("SELECT * FROM mrr_ep_items sc"))
	require.Equal(t, []string{"mrr_ep"}, ReferencedTables("SELECT * FROM mrr_ep sc"))
	require.Equal(t, []string{"mrr_ln", "mrr_mv"}, ReferencedTables("SELECT * FROM mrr_mv m JOIN mrr_ln l ON l.movement_id = m.id"))
	require.Empty(t, ReferencedTables("SELECT * FROM billing.payments p WHERE p.status = 'succeeded'"))
	require.Empty(t, ReferencedTables("SELECT custom_mrr_mv_col, mrr_mv_extra FROM billing.payments"))
}

func TestWithTempFolding(t *testing.T) {
	bare := WithTemp("SELECT * FROM mrr_mv", "mrr_mv")
	require.Equal(t, "WITH mrr_mv AS NOT MATERIALIZED (SELECT * FROM pg_temp.mrr_mv)\nSELECT * FROM mrr_mv", bare)

	withExisting := WithTemp("WITH g AS (SELECT 1) SELECT * FROM g, mrr_ln", "mrr_ln", "mrr_mv")
	require.Equal(t,
		"WITH mrr_ln AS NOT MATERIALIZED (SELECT * FROM pg_temp.mrr_ln),\nmrr_mv AS NOT MATERIALIZED (SELECT * FROM pg_temp.mrr_mv),\ng AS (SELECT 1) SELECT * FROM g, mrr_ln",
		withExisting,
	)

	prefixed := WithTempPrefix("SELECT * FROM mrr_mv", "or_mrr_deadbeef_", "mrr_mv")
	require.Equal(t, "WITH mrr_mv AS NOT MATERIALIZED (SELECT * FROM pg_temp.or_mrr_deadbeef_mrr_mv)\nSELECT * FROM mrr_mv", prefixed)

	require.Equal(t, "SELECT 1", WithTemp("SELECT 1"))
}

func TestTempTablesUniquePrefixAndErrorClassification(t *testing.T) {
	a := NewTempTables(nil, uuid.New(), time.Now())
	b := NewTempTables(nil, uuid.New(), time.Now())
	require.NotEqual(t, a.prefix, b.prefix)
	require.LessOrEqual(t, len(a.tbl("mrr_now_items")), 63)

	for _, code := range []string{"25006", "42501", "53100"} {
		pgErr := &pgconn.PgError{Code: code, Message: "refused"}
		err := classifyTempErr("mrr temp", pgErr)
		require.ErrorIs(t, err, ErrTempTableUnavailable, "code %s", code)
		var unwrapped *pgconn.PgError
		require.ErrorAs(t, err, &unwrapped)
		require.Equal(t, code, unwrapped.Code)
	}
	other := classifyTempErr("mrr temp", &pgconn.PgError{Code: "40001", Message: "serialization"})
	require.NotErrorIs(t, other, ErrTempTableUnavailable)
	require.NotErrorIs(t, classifyTempErr("mrr temp", errors.New("boom")), ErrTempTableUnavailable)
}

func TestDerivedUsesSinglePassCancelEpisodes(t *testing.T) {
	sql := Derived("$2::timestamptz")
	require.Contains(t, sql, "mrr_ep AS (")
	require.Contains(t, sql, "mrr_ep_items AS (")
	require.Contains(t, sql, "any_value(c.cancel_type)")
	require.NotContains(t, sql, "array_agg(c.cancel_type")
}

func TestNowSQLScopesToLevelSubscriptions(t *testing.T) {
	nowSQL := NowSQL("mrr_rows", "true", "$2::timestamptz")
	require.Contains(t, nowSQL, "WITH now_subs AS MATERIALIZED (")
	require.Contains(t, nowSQL, "r.kind = 'level'")
	require.Contains(t, nowSQL, "JOIN now_subs ON now_subs.subscription_id = r.subscription_id")
	require.Contains(t, nowSQL, "GROUP BY y.subscription_id, y.merchant_id, y.customer_id")

	itemsSQL := NowItemsSQL("mrr_rows", "true", "$2::timestamptz")
	require.Contains(t, itemsSQL, "WITH now_subs AS MATERIALIZED (")
	require.Contains(t, itemsSQL, "JOIN now_subs ON now_subs.subscription_id = r.subscription_id")
	require.Contains(t, itemsSQL, "OVER (PARTITION BY y.subscription_id)")
	require.Contains(t, itemsSQL, "WHERE y.kind = 'level'")
}

func TestRiskNowSQLSuppressesAutoUpdatedExpiredCards(t *testing.T) {
	riskSQL := RiskNowSQL("mrr_now", "$1", "$2", "$3")
	require.Contains(t, riskSQL, "AS card_expires_at")
	require.Contains(t, riskSQL, "FROM billing.payments pay")
	require.Contains(t, riskSQL, "AND pay.subscription_id = s.id")
	require.Contains(t, riskSQL, "AND pay.payment_method_id = pm.id")
	require.Contains(t, riskSQL, "AND pay.reversal_kind IS NULL")
	require.Contains(t, riskSQL, "FROM billing.payment_attempts pa")
	require.Contains(t, riskSQL, "AND pa.subscription_id = s.id")
	require.Contains(t, riskSQL, "AND pa.payment_method_id = pm.id")
	require.Contains(t, riskSQL, "AND pa.outcome = 'approved'")
	require.Contains(t, riskSQL, "AND pa.kind <> 'verify'")
	require.Contains(t, riskSQL, "AND pa.attempted_at >= exp.card_expires_at")
	require.Contains(t, riskSQL, "LEFT JOIN billing.provider_schedules ps")
	require.Contains(t, riskSQL, "ps.last_billed_at >= exp.card_expires_at")
	require.Contains(t, riskSQL, "exp.card_expires_at <= GREATEST(COALESCE(s.current_period_ends_at, ps.next_billing_at), now())")
	require.Contains(t, riskSQL, "exp.card_expires_at + cad.cadence")
}
