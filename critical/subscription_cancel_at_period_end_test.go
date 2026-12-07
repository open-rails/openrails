//go:build integration

package critical_test

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-rails/openrails/billing"
	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/sqlschema"
	"github.com/stretchr/testify/require"
)

func TestSubscriptionCancelAtPeriodEnd(t *testing.T) {
	t.Run("period-end-cancel-stays-active-defers-ended-skips-renewal-and-finalizes-at-period-end", func(t *testing.T) {
		mail := &alertMailbox{}
		a, p, sub := purchasedMembershipWith(t, 7*24, func(w *world) { w.deps.Email = mail; alphaProfile(w) })
		due := *sub.CurrentPeriodEndsAt
		require.Len(t, p.effects(t), 1)

		// Customer schedules a period-end cancellation.
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))

		scheduled, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, scheduled.Status)
		require.True(t, scheduled.CancelAtPeriodEnd)
		require.True(t, scheduled.CancelScheduled)
		require.NotNil(t, scheduled.CanceledAt)
		require.Nil(t, scheduled.EndedAt)
		sameInstant(t, due, *scheduled.CurrentPeriodEndsAt)

		// Filter subscriptions by cancel_at_period_end.
		cancelingPage, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CancelAtPeriodEnd: ptr(true)})
		require.NoError(t, err)
		require.Len(t, cancelingPage.Items, 1)
		require.Equal(t, sub.ID, cancelingPage.Items[0].ID)

		activeRenewingPage, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{
			Status:            billing.SubscriptionActive,
			CancelAtPeriodEnd: ptr(false),
		})
		require.NoError(t, err)
		require.Empty(t, activeRenewingPage.Items)

		// Host events: subscription.canceled emitted now (with active + cancel_at_period_end),
		// subscription.ended deferred until period end.
		canceledEvents := eventsAbout(t, a.alpha, billing.HostEventSubscriptionCanceled, sub.ID.String())
		require.Len(t, canceledEvents, 1)
		var canceledPayload billing.SubscriptionHostEvent
		require.NoError(t, json.Unmarshal(canceledEvents[0].Data, &canceledPayload))
		require.Equal(t, billing.SubscriptionActive, canceledPayload.Status)
		require.True(t, canceledPayload.CancelAtPeriodEnd)
		require.Empty(t, eventsAbout(t, a.alpha, billing.HostEventSubscriptionEnded, sub.ID.String()))

		// Customer notices: subscription_canceled is scheduled, subscription_ended is deferred.
		require.Len(t, scheduledNotices(t, a.alpha, "subscription_canceled", sub.CustomerID), 1)
		require.Empty(t, scheduledNotices(t, a.alpha, "subscription_ended", sub.CustomerID))

		// Advance past period end and run the billing pass: renewal MUST NOT run,
		// and the period-end finalization sweeper transitions the subscription to canceled.
		a.clock.advanceTo(due.Add(time.Hour))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)

		eventually(t, func() bool {
			cur, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && cur.Status == billing.SubscriptionCanceled && !cur.CancelAtPeriodEnd
		}, 20*time.Second, 20*time.Millisecond, "period-end sweeper finalizes subscription")

		finalized, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionCanceled, finalized.Status)
		require.False(t, finalized.CancelAtPeriodEnd)
		require.NotNil(t, finalized.EndedAt)
		sameInstant(t, due, *finalized.EndedAt)
		require.Len(t, p.effects(t), 1, "cancel_at_period_end subscription must never renew")

		// Deferred subscription.ended emitted now; subscription.canceled is not duplicated.
		endedEvents := eventsAbout(t, a.alpha, billing.HostEventSubscriptionEnded, sub.ID.String())
		require.Len(t, endedEvents, 1)
		var endedPayload billing.SubscriptionHostEvent
		require.NoError(t, json.Unmarshal(endedEvents[0].Data, &endedPayload))
		require.Equal(t, billing.SubscriptionCanceled, endedPayload.Status)
		require.False(t, endedPayload.CancelAtPeriodEnd)
		require.Len(t, eventsAbout(t, a.alpha, billing.HostEventSubscriptionCanceled, sub.ID.String()), 1)

		// Deferred subscription_ended customer notice emitted at period end (exactly once).
		require.Len(t, scheduledNotices(t, a.alpha, "subscription_ended", sub.CustomerID), 1, "deferred subscription_ended notice scheduled")

		cancelingAfter, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CancelAtPeriodEnd: ptr(true)})
		require.NoError(t, err)
		require.Empty(t, cancelingAfter.Items)
	})

	t.Run("resume-before-period-end-clears-cancel-at-period-end-and-renews-normally", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		require.Len(t, p.effects(t), 1)

		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))

		scheduled, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, scheduled.Status)
		require.True(t, scheduled.CancelAtPeriodEnd)

		status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/resume", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))

		resumed, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, resumed.Status)
		require.False(t, resumed.CancelAtPeriodEnd)
		require.Nil(t, resumed.CanceledAt)
		require.Nil(t, resumed.EndedAt)
		require.Len(t, eventsAbout(t, a.alpha, billing.HostEventSubscriptionResumed, sub.ID.String()), 1)
		require.Empty(t, eventsAbout(t, a.alpha, billing.HostEventSubscriptionEnded, sub.ID.String()))

		// Advance to renewal due and verify the resumed subscription renews normally.
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)

		eventually(t, func() bool {
			cur, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && cur.Status == billing.SubscriptionActive && cur.CurrentPeriodEndsAt != nil && cur.CurrentPeriodEndsAt.After(due)
		}, 20*time.Second, 20*time.Millisecond, "resumed subscription renews at period end")
		require.Len(t, p.effects(t), 2)
	})

	t.Run("immediate-revoke-on-period-end-canceled-subscription-ends-immediately", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)

		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		scheduled, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, scheduled.Status)
		require.True(t, scheduled.CancelAtPeriodEnd)

		status, raw = a.request(t, http.MethodPost, "/v1/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret, map[string]any{
			"reason":        "Immediate revocation requested",
			"revoke_access": true,
		})
		require.Equal(t, http.StatusOK, status, string(raw))

		revoked, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionCanceled, revoked.Status)
		require.False(t, revoked.CancelAtPeriodEnd)
		require.NotNil(t, revoked.EndedAt)
		require.Len(t, eventsAbout(t, a.alpha, billing.HostEventSubscriptionEnded, sub.ID.String()), 1)
	})

	t.Run("migration-0011-backfills-live-period-end-cancels-and-enforces-constraints", func(t *testing.T) {
		a := newAuthorityWorld(t)
		schema := "mig0011_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		_, err := a.pool.Exec(t.Context(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize())
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = a.pool.Exec(t.Context(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		})

		// Apply migrations 0001..0010 into the fresh schema.
		entries, err := fs.ReadDir(postgresmigrations.FS, ".")
		require.NoError(t, err)
		var pre0011 []string
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".up.sql") && e.Name() < "0011_" {
				pre0011 = append(pre0011, e.Name())
			}
		}
		slices.Sort(pre0011)
		require.NotEmpty(t, pre0011)
		for _, name := range pre0011 {
			raw, err := fs.ReadFile(postgresmigrations.FS, name)
			require.NoError(t, err)
			rewritten, err := sqlschema.Rewrite(string(raw), schema)
			require.NoError(t, err)
			_, err = a.pool.Exec(t.Context(), rewritten)
			require.NoError(t, err, "apply %s", name)
		}

		merchantsTbl := pgx.Identifier{schema, "merchants"}.Sanitize()
		customersTbl := pgx.Identifier{schema, "customers"}.Sanitize()
		productsTbl := pgx.Identifier{schema, "products"}.Sanitize()
		pspsTbl := pgx.Identifier{schema, "psps"}.Sanitize()
		subsTbl := pgx.Identifier{schema, "subscriptions"}.Sanitize()

		merchantID := uuid.New()
		customer1 := uuid.New()
		customer2 := uuid.New()
		customer3 := uuid.New()
		customer4 := uuid.New()
		customer5 := uuid.New()
		customer6 := uuid.New()
		customer7 := uuid.New()
		productID := uuid.New()
		nmiPSPID := uuid.New()
		stripePSPID := uuid.New()
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+merchantsTbl+" (id, slug, status) VALUES ($1, 'm1', 'active')", merchantID)
		require.NoError(t, err)
		for _, cid := range []uuid.UUID{customer1, customer2, customer3, customer4, customer5, customer6, customer7} {
			_, err = a.pool.Exec(t.Context(), "INSERT INTO "+customersTbl+" (merchant_id, id) VALUES ($1, $2)", merchantID, cid)
			require.NoError(t, err)
		}
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+productsTbl+" (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)", merchantID, productID)
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+pspsTbl+" (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'sandbox', 'acct_nmi'), ($1, $3, 'stripe-1', 'stripe', 'test', 'acct_stripe')", merchantID, nmiPSPID, stripePSPID)
		require.NoError(t, err)

		now := time.Now().UTC().Truncate(time.Second)
		liveUserID := uuid.New()
		alreadyEndedID := uuid.New()
		chargebackID := uuid.New()
		importedUndatedID := uuid.New()
		providerEndedID := uuid.New()
		shortenedEndID := uuid.New()
		legacyReadUndatedID := uuid.New()

		// 1. Pre-0011 live period-end cancel: status='canceled', ended_at in future, cancel_type='user'.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+subsTbl+
			" (merchant_id, id, customer_id, product_id, psp_id, status, rail, collection_policy, card_subscription, cancel_type, started_at, current_period_starts_at, current_period_ends_at, canceled_at, ended_at, provider_read_at, created_at, updated_at)"+
			" VALUES ($1, $2, $3, $4, $5, 'canceled', 'nmi', 'engine', true, 'user', $6, $6, $7, $8, $7, $8, $6, $8)",
			merchantID, liveUserID, customer1, productID, nmiPSPID, now.Add(-48*time.Hour), now.Add(48*time.Hour), now.Add(-time.Hour))
		require.NoError(t, err)

		// 2. Pre-0011 already-ended cancel: ended_at in the past.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+subsTbl+
			" (merchant_id, id, customer_id, product_id, psp_id, status, rail, collection_policy, card_subscription, cancel_type, started_at, current_period_starts_at, current_period_ends_at, canceled_at, ended_at, provider_read_at, created_at, updated_at)"+
			" VALUES ($1, $2, $3, $4, $5, 'canceled', 'nmi', 'engine', true, 'user', $6, $6, $7, $8, $7, $9, $6, $9)",
			merchantID, alreadyEndedID, customer2, productID, nmiPSPID, now.Add(-96*time.Hour), now.Add(-24*time.Hour), now.Add(-48*time.Hour), now.Add(-time.Hour))
		require.NoError(t, err)

		// 3. Pre-0011 chargeback with future period end: must stay canceled, never backfilled to active.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+subsTbl+
			" (merchant_id, id, customer_id, product_id, psp_id, status, rail, collection_policy, card_subscription, cancel_type, started_at, current_period_starts_at, current_period_ends_at, canceled_at, ended_at, provider_read_at, created_at, updated_at)"+
			" VALUES ($1, $2, $3, $4, $5, 'canceled', 'nmi', 'engine', true, 'chargeback', $6, $6, $7, $8, $7, $8, $6, $8)",
			merchantID, chargebackID, customer3, productID, nmiPSPID, now.Add(-48*time.Hour), now.Add(48*time.Hour), now.Add(-time.Hour))
		require.NoError(t, err)

		// 4. Imported undated canceled row (provider_read_at IS NULL, ended_at IS NULL): must stay valid.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+subsTbl+
			" (merchant_id, id, customer_id, product_id, psp_id, status, rail, collection_policy, card_subscription, cancel_type, created_at, updated_at)"+
			" VALUES ($1, $2, $3, $4, $5, 'canceled', 'stripe', 'provider', false, 'unknown', $6, $6)",
			merchantID, importedUndatedID, customer4, productID, stripePSPID, now.Add(-48*time.Hour))
		require.NoError(t, err)

		// 5. Provider-ended row with future ended_at (e.g. delinquent Stripe cancel): must NOT resurrect to active.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+subsTbl+
			" (merchant_id, id, customer_id, product_id, psp_id, status, rail, collection_policy, card_subscription, cancel_type, started_at, current_period_starts_at, current_period_ends_at, canceled_at, ended_at, provider_ended_at, provider_read_at, created_at, updated_at)"+
			" VALUES ($1, $2, $3, $4, $5, 'canceled', 'stripe', 'provider', false, 'user', $6, $6, $7, $8, $7, $8, $8, $6, $8)",
			merchantID, providerEndedID, customer5, productID, stripePSPID, now.Add(-48*time.Hour), now.Add(48*time.Hour), now.Add(-time.Hour))
		require.NoError(t, err)

		// 6. Shortened ended_at (< current_period_ends_at): must NOT extend to period end by moving to active.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+subsTbl+
			" (merchant_id, id, customer_id, product_id, psp_id, status, rail, collection_policy, card_subscription, cancel_type, started_at, current_period_starts_at, current_period_ends_at, canceled_at, ended_at, provider_read_at, created_at, updated_at)"+
			" VALUES ($1, $2, $3, $4, $5, 'canceled', 'nmi', 'engine', true, 'merchant', $6, $6, $7, $8, $9, $8, $6, $8)",
			merchantID, shortenedEndID, customer6, productID, nmiPSPID, now.Add(-48*time.Hour), now.Add(48*time.Hour), now.Add(-time.Hour), now.Add(12*time.Hour))
		require.NoError(t, err)

		// 7. Legacy provider-read canceled row missing ended_at (canceled_at > current_period_ends_at): defensively backfills ended_at >= canceled_at.
		legacyCanceledAt := now.Add(-time.Hour)
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+subsTbl+
			" (merchant_id, id, customer_id, product_id, psp_id, status, rail, collection_policy, card_subscription, cancel_type, started_at, current_period_starts_at, current_period_ends_at, canceled_at, ended_at, provider_read_at, created_at, updated_at)"+
			" VALUES ($1, $2, $3, $4, $5, 'canceled', 'stripe', 'provider', false, 'provider', $6, $6, $7, $8, NULL, $8, $6, $8)",
			merchantID, legacyReadUndatedID, customer7, productID, stripePSPID, now.Add(-96*time.Hour), now.Add(-24*time.Hour), legacyCanceledAt)
		require.NoError(t, err)

		// Apply migration 0011.
		mig0011, err := fs.ReadFile(postgresmigrations.FS, "0011_subscription_cancel_at_period_end.up.sql")
		require.NoError(t, err)
		rewritten0011, err := sqlschema.Rewrite(string(mig0011), schema)
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(), rewritten0011)
		require.NoError(t, err)

		type rowState struct {
			status            string
			cancelAtPeriodEnd bool
			canceledAt        *time.Time
			endedAt           *time.Time
		}
		readRow := func(id uuid.UUID) rowState {
			t.Helper()
			var r rowState
			require.NoError(t, a.pool.QueryRow(t.Context(),
				"SELECT status, cancel_at_period_end, canceled_at, ended_at FROM "+subsTbl+" WHERE merchant_id=$1 AND id=$2",
				merchantID, id).Scan(&r.status, &r.cancelAtPeriodEnd, &r.canceledAt, &r.endedAt))
			return r
		}

		gotLive := readRow(liveUserID)
		require.Equal(t, "active", gotLive.status)
		require.True(t, gotLive.cancelAtPeriodEnd)
		require.NotNil(t, gotLive.canceledAt)
		require.Nil(t, gotLive.endedAt)

		gotEnded := readRow(alreadyEndedID)
		require.Equal(t, "canceled", gotEnded.status)
		require.False(t, gotEnded.cancelAtPeriodEnd)
		require.NotNil(t, gotEnded.endedAt)

		gotChargeback := readRow(chargebackID)
		require.Equal(t, "canceled", gotChargeback.status)
		require.False(t, gotChargeback.cancelAtPeriodEnd)

		gotImported := readRow(importedUndatedID)
		require.Equal(t, "canceled", gotImported.status)
		require.False(t, gotImported.cancelAtPeriodEnd)
		require.Nil(t, gotImported.endedAt)

		gotProviderEnded := readRow(providerEndedID)
		require.Equal(t, "canceled", gotProviderEnded.status)
		require.False(t, gotProviderEnded.cancelAtPeriodEnd)
		require.NotNil(t, gotProviderEnded.endedAt)

		gotShortened := readRow(shortenedEndID)
		require.Equal(t, "canceled", gotShortened.status)
		require.False(t, gotShortened.cancelAtPeriodEnd)
		require.NotNil(t, gotShortened.endedAt)
		sameInstant(t, now.Add(12*time.Hour), *gotShortened.endedAt)

		gotLegacyRead := readRow(legacyReadUndatedID)
		require.Equal(t, "canceled", gotLegacyRead.status)
		require.False(t, gotLegacyRead.cancelAtPeriodEnd)
		require.NotNil(t, gotLegacyRead.endedAt)
		sameInstant(t, legacyCanceledAt, *gotLegacyRead.endedAt)

		// Verify DB CHECK constraints enforce cancel_at_period_end and ended_at invariants.
		for _, tc := range []struct {
			name string
			sql  string
			args []any
		}{
			{
				"cancel-at-period-end-on-canceled",
				"UPDATE " + subsTbl + " SET cancel_at_period_end = true WHERE merchant_id = $1 AND id = $2",
				[]any{merchantID, alreadyEndedID},
			},
			{
				"cancel-at-period-end-with-ended-at",
				"UPDATE " + subsTbl + " SET ended_at = now() WHERE merchant_id = $1 AND id = $2",
				[]any{merchantID, liveUserID},
			},
			{
				"cancel-at-period-end-without-canceled-at",
				"UPDATE " + subsTbl + " SET canceled_at = NULL WHERE merchant_id = $1 AND id = $2",
				[]any{merchantID, liveUserID},
			},
			{
				"cancel-at-period-end-without-cancel-type",
				"UPDATE " + subsTbl + " SET cancel_type = NULL WHERE merchant_id = $1 AND id = $2",
				[]any{merchantID, liveUserID},
			},
			{
				"canceled-without-ended-at-when-provider-read",
				"UPDATE " + subsTbl + " SET ended_at = NULL WHERE merchant_id = $1 AND id = $2",
				[]any{merchantID, alreadyEndedID},
			},
		} {
			_, err := a.pool.Exec(t.Context(), tc.sql, tc.args...)
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr, tc.name)
			require.Equal(t, "23514", pgErr.Code, tc.name)
		}
	})
}
