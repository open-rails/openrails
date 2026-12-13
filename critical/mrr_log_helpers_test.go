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

// MRR projections have no route: the scenarios read what metrics derive
// from billing.mrr_movements, billing.mrr_movement_lines, and
// billing.subscription_changes via mrrhistory.WithProjection.

// mrrDerived runs query over merchant's derived MRR relations as of at, in
// w's schema: $1 is the merchant, args follow from $2.
func mrrDerived(t *testing.T, w *world, merchant uuid.UUID, at time.Time, query string, args ...any) pgx.Rows {
	t.Helper()
	all := append(append([]any{merchant}, args...), at)
	sql, err := sqlschema.Rewrite(mrrhistory.WithProjection(query, "$1::uuid", fmt.Sprintf("$%d::timestamptz", len(all))), w.schema)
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

// mrrLog returns the subscription's projected MRR lines, oldest first: each
// row's cause, mrr_before->mrr_after, and whether it is scheduled.
func mrrLog(t *testing.T, w *world, merchant, subscription uuid.UUID) []string {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), `SELECT l.cause || ' ' || l.mrr_before || '->' || l.mrr_after
		|| CASE WHEN l.scheduled THEN ' scheduled' ELSE '' END
		FROM `+booksTable(w, "mrr_movement_lines")+` l WHERE l.merchant_id = $1 AND l.subscription_id = $2 ORDER BY l.occurred_at, l.seq, l.id`, merchant, subscription)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return out
}

// cancelDecision is one of a subscription's cancel decisions as its change
// history states it: decided, reversed or amended, with its type, reason,
// actor and origin.
type cancelDecision struct {
	Action, EndReason, Reason, Actor, Origin string
	DecidedAt, EndsAt                        *time.Time
}

// cancelDecisions are the subscription's cancel rows, oldest first.
func cancelDecisions(t *testing.T, w *world, merchant, subscription uuid.UUID) []cancelDecision {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), `SELECT c.cancel_action, COALESCE(c.end_reason, ''), COALESCE(c.reason, ''), COALESCE(c.actor, ''), COALESCE(c.origin, ''),
		c.to_canceled_at, c.to_ended_at FROM `+booksTable(w, "subscription_changes")+` c
		WHERE c.merchant_id = $1 AND c.subscription_id = $2 AND c.kind = 'status' AND c.cancel_action IS NOT NULL ORDER BY c.occurred_at, c.id`, merchant, subscription)
	require.NoError(t, err)
	defer rows.Close()
	var out []cancelDecision
	for rows.Next() {
		var d cancelDecision
		require.NoError(t, rows.Scan(&d.Action, &d.EndReason, &d.Reason, &d.Actor, &d.Origin, &d.DecidedAt, &d.EndsAt))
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
