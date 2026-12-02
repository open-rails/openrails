//go:build integration

package critical_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/sqlschema"
)

// The MRR log has no route: the scenarios read what the metrics derive from
// it (mrrhistory.Derived), mrr_ln for lines, mrr_mv for movements, mrr_ep for
// cancel decisions, mrr_cs and mrr_rk for at-risk cases and moves, mrr_now
// for each subscription's state.

// mrrDerived runs query over merchant's derived MRR relations as of at, in
// w's schema: $1 is the merchant, args follow from $2.
func mrrDerived(t *testing.T, w *world, merchant uuid.UUID, at time.Time, query string, args ...any) pgx.Rows {
	t.Helper()
	all := append(append([]any{merchant}, args...), at)
	sql, err := sqlschema.Rewrite(mrrhistory.With(query, "$1::uuid", fmt.Sprintf("$%d::timestamptz", len(all))), w.schema)
	require.NoError(t, err)
	rows, err := w.pool.Query(t.Context(), sql, all...)
	require.NoError(t, err)
	return rows
}

// mrrCount counts merchant's rows of the derived relation where holds, every
// write so far read ($1 the merchant, args from $2).
func mrrCount(t *testing.T, w *world, merchant uuid.UUID, relation, where string, args ...any) int {
	t.Helper()
	rows := mrrDerived(t, w, merchant, settledBy(t, w), "SELECT count(*)::int FROM "+relation+" WHERE merchant_id = $1 AND "+where, args...)
	n, err := pgx.CollectExactlyOneRow(rows, pgx.RowTo[int])
	require.NoError(t, err)
	return n
}

// mrrLog is the subscription's MRR log, oldest first: each row's kind,
// action or cause, and what it states.
func mrrLog(t *testing.T, w *world, merchant, subscription uuid.UUID) []string {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), `SELECT l.kind || ' ' || COALESCE(l.action, l.cause, COALESCE(l.risk_reason, 'healthy'))
		|| COALESCE(' ' || l.mrr_before || '->' || l.mrr, '') || COALESCE(' ' || l.cancel_type, '') || COALESCE(' ' || l.reason, '')
		FROM `+booksTable(w, "mrr_log")+` l WHERE l.merchant_id = $1 AND l.subscription_id = $2 ORDER BY l.occurred_at, l.id`, merchant, subscription)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return out
}

// cancelDecision is one of a subscription's cancel decisions as its log
// states it: decided, reversed or amended, with its type, reason, actor and
// origin.
type cancelDecision struct {
	Action, CancelType, Reason, Actor, Origin string
	DecidedAt, EndsAt                         *time.Time
}

// cancelDecisions are the subscription's cancel rows, oldest first.
func cancelDecisions(t *testing.T, w *world, merchant, subscription uuid.UUID) []cancelDecision {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), `SELECT l.action, COALESCE(l.cancel_type, ''), COALESCE(l.reason, ''), COALESCE(l.actor, ''), COALESCE(l.origin, ''),
		l.decided_at, l.ends_at FROM `+booksTable(w, "mrr_log")+` l
		WHERE l.merchant_id = $1 AND l.subscription_id = $2 AND l.kind = 'cancel' ORDER BY l.occurred_at, l.id`, merchant, subscription)
	require.NoError(t, err)
	defer rows.Close()
	var out []cancelDecision
	for rows.Next() {
		var d cancelDecision
		require.NoError(t, rows.Scan(&d.Action, &d.CancelType, &d.Reason, &d.Actor, &d.Origin, &d.DecidedAt, &d.EndsAt))
		out = append(out, d)
	}
	require.NoError(t, rows.Err())
	return out
}

// cancelReason is the staff or system reason of the subscription's latest
// cancel decision; "" without one.
func cancelReason(t *testing.T, w *world, merchant, subscription uuid.UUID) string {
	t.Helper()
	decisions := cancelDecisions(t, w, merchant, subscription)
	for i := len(decisions) - 1; i >= 0; i-- {
		if decisions[i].Action != "reversed" {
			return decisions[i].Reason
		}
	}
	return ""
}

// derivedCount is mrrCount over alpha.
func (c *claimWorld) derivedCount(t *testing.T, relation, where string, args ...any) int {
	t.Helper()
	return mrrCount(t, c.a.world, c.a.alpha.MerchantID().UUID(), relation, where, args...)
}
