//go:build integration

package critical_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/migrate"
)

// An upgrade turns the provider deletes an import queued blind into reads.
func TestEndClaimsUpgrade(t *testing.T) {
	t.Run("OR-J15-S86/an-upgrade-supersedes-the-deletes-an-import-queued-and-claims-their-ends", func(t *testing.T) {
		ctx := t.Context()
		pool, schema, logger := schemaBefore(t, "0020_")
		table := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }
		exec := func(sql string, args ...any) {
			t.Helper()
			_, err := pool.Exec(ctx, sql, args...)
			require.NoError(t, err, sql)
		}
		const blind = "billing-import terminal cancel, remote may be alive"
		now := time.Now().UTC().Truncate(time.Second)
		day := 24 * time.Hour
		asOf := now.Add(-24 * day)
		m, product, price, psp := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		exec("INSERT INTO "+table("merchants")+" (id, slug, status) VALUES ($1, 'upgrade-end-claims', 'active')", m)
		exec("INSERT INTO "+table("products")+" (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'member', 'Member', 0, false)", product, m)
		exec("INSERT INTO "+table("prices")+" (id, merchant_id, product_id, key, amount, currency, archived, billing_interval_hours) VALUES ($1, $2, $3, 'member', 10000000, 'USD', false, 168)",
			price, m, product)
		exec("INSERT INTO "+table("psps")+" (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'mobius', 'nmi', 'test', 'mobius-gateway')", psp, m)
		exec("INSERT INTO "+table("psp_freshness")+" (merchant_id, psp_id, imported_through, imported_from) VALUES ($1, $2, $3, 'as_of')", m, psp, asOf)
		// A canceled row as the legacy import landed it: its declared kind, its
		// product held for a stop.
		subscribe := func(cancelType, declared string, held bool) uuid.UUID {
			t.Helper()
			customer, sub := uuid.New(), uuid.New()
			exec("INSERT INTO "+table("customers")+" (id, merchant_id, created_at, last_seen_at) VALUES ($1, $2, $3, $3)", customer, m, now.Add(-400*day))
			var marker *time.Time
			if held {
				marker = &asOf
			}
			ended := now.Add(-300 * day)
			exec("INSERT INTO "+table("subscriptions")+` (id, merchant_id, customer_id, product_id, price_id, status, rail, collection_policy, rail_subscription_id, psp_id,
				started_at, current_period_starts_at, current_period_ends_at, canceled_at, ended_at, cancel_type, cancel_feedback, deletion_scheduled_at, created_at, updated_at, facts_authority)
				VALUES ($1, $2, $3, $4, $5, 'canceled', 'nmi', 'nmi_schedule', $6, $7, $8, $9, $10, $10, $10, $11, $12, $13, $8, $10, 'host')`,
				sub, m, customer, product, price, "schedule-"+sub.String()[:8], psp, now.Add(-400*day), ended.Add(-7*day), ended, cancelType, "imported: declared "+declared, marker)
			return sub
		}
		intent := func(sub uuid.UUID, status, origin, reason string, action *uuid.UUID) uuid.UUID {
			t.Helper()
			id := uuid.New()
			exec("INSERT INTO "+table("provider_intents")+` (id, merchant_id, rail, intent_type, subscription_id, payload, idempotency_key, status, next_attempt_at, origin, origin_reason, psp_id, destructive_action_id, created_at)
				VALUES ($1, $2, 'nmi', 'nmi_delete_subscription', $3, '{}', $4, $5, $6, $7, $8, $9, $10, $6)`,
				id, m, sub, "delete:"+id.String(), status, asOf, origin, reason, psp, action)
			return id
		}
		action := uuid.New()
		digest := strings.Repeat("a", 64)
		exec("INSERT INTO "+table("destructive_actions")+` (merchant_id, id, kind, target, action_key, request_digest, origin, actor_issuer, actor_id, actor_key, units, admitted_at, state, started_at)
			VALUES ($1, $2, 'cancel_subscription', 'target', 'billing-import:key', $3, 'host', 'openrails:host', 'host', $3, 1, $4, 'started', $4)`, m, action, digest, asOf)

		voided := subscribe("provider", "provider_terminated", true)
		voidedDelete := intent(voided, "pending", "admin", blind, &action)
		canceled := subscribe("user", "user_canceled", true)
		canceledDelete := intent(canceled, "failed_retryable", "admin", blind, nil)
		running := subscribe("provider", "provider_terminated", true)
		runningDelete := intent(running, "in_flight", "admin", blind, nil)
		asked := subscribe("user", "user_canceled", true)
		askedDelete := intent(asked, "pending", "user", "user cancellation; the provider schedule must stop billing", nil)
		history := subscribe("provider", "provider_terminated", false)

		require.NoError(t, migrate.Apply(ctx, pool, migrate.Options{Schema: schema, Logger: logger}), "an upgrade over queued import deletes")

		status := func(id uuid.UUID) (string, string) {
			t.Helper()
			var s string
			var reason *string
			require.NoError(t, pool.QueryRow(ctx, "SELECT status, last_failure_reason FROM "+table("provider_intents")+" WHERE id = $1", id).Scan(&s, &reason))
			return s, deref(reason)
		}
		for _, id := range []uuid.UUID{voidedDelete, canceledDelete} {
			s, reason := status(id)
			require.Equal(t, "superseded", s, "an import's queued delete is never sent")
			require.Contains(t, reason, "an import queues no provider write", "and says why")
		}
		s, _ := status(runningDelete)
		require.Equal(t, "in_flight", s, "one in flight is left to its executor")
		s, _ = status(askedDelete)
		require.Equal(t, "pending", s, "a customer's own cancel still stops the schedule")

		claims := map[uuid.UUID]string{}
		rows, err := pool.Query(ctx, "SELECT subscription_id, kind, claimed_at, due_at FROM "+table("subscription_end_claims")+" WHERE merchant_id = $1", m)
		require.NoError(t, err)
		for rows.Next() {
			var sub uuid.UUID
			var kind string
			var claimed, due time.Time
			require.NoError(t, rows.Scan(&sub, &kind, &claimed, &due))
			require.True(t, claimed.Equal(asOf), "claimed as of the book: %s", claimed)
			require.False(t, due.After(time.Now()), "due to be read at once")
			claims[sub] = kind
		}
		require.NoError(t, rows.Err())
		require.Equal(t, map[uuid.UUID]string{voided: "unknown", canceled: "user_canceled"}, claims, "each superseded delete's end is a claim a read settles; a host's terminated end is of unknown reason")

		cancelType := func(id uuid.UUID) string {
			t.Helper()
			var c string
			require.NoError(t, pool.QueryRow(ctx, "SELECT cancel_type FROM "+table("subscriptions")+" WHERE id = $1", id).Scan(&c))
			return c
		}
		for _, id := range []uuid.UUID{voided, running, history} {
			require.Equal(t, "unknown", cancelType(id), "a host book's terminated end records no reason: unknown, not the provider's word")
		}
		require.Equal(t, "user", cancelType(canceled))
		var state string
		require.NoError(t, pool.QueryRow(ctx, "SELECT state FROM "+table("destructive_actions")+" WHERE id = $1", action).Scan(&state))
		require.Equal(t, "succeeded", state, "the action waited only for the superseded delete")
	})
}
