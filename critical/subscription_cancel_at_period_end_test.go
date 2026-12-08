//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-rails/openrails/billing"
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
			return err == nil && cur.Status == billing.SubscriptionEnded && !cur.CancelAtPeriodEnd
		}, 20*time.Second, 20*time.Millisecond, "period-end sweeper finalizes subscription")

		finalized, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionEnded, finalized.Status)
		require.False(t, finalized.CancelAtPeriodEnd)
		require.NotNil(t, finalized.EndedAt)
		sameInstant(t, due, *finalized.EndedAt)
		require.Len(t, p.effects(t), 1, "cancel_at_period_end subscription must never renew")

		// Deferred subscription.ended emitted now; subscription.canceled is not duplicated.
		endedEvents := eventsAbout(t, a.alpha, billing.HostEventSubscriptionEnded, sub.ID.String())
		require.Len(t, endedEvents, 1)
		var endedPayload billing.SubscriptionHostEvent
		require.NoError(t, json.Unmarshal(endedEvents[0].Data, &endedPayload))
		require.Equal(t, billing.SubscriptionEnded, endedPayload.Status)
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
		require.Equal(t, billing.SubscriptionEnded, revoked.Status)
		require.False(t, revoked.CancelAtPeriodEnd)
		require.NotNil(t, revoked.EndedAt)
		require.Len(t, eventsAbout(t, a.alpha, billing.HostEventSubscriptionEnded, sub.ID.String()), 1)
	})

	t.Run("baseline-enforces-cancel-at-period-end-and-ended-at-constraints", func(t *testing.T) {
		a := newAuthorityWorld(t)

		merchantsTbl := pgx.Identifier{a.schema, "merchants"}.Sanitize()
		customersTbl := pgx.Identifier{a.schema, "customers"}.Sanitize()
		productsTbl := pgx.Identifier{a.schema, "products"}.Sanitize()
		pspsTbl := pgx.Identifier{a.schema, "psps"}.Sanitize()
		subsTbl := pgx.Identifier{a.schema, "subscriptions"}.Sanitize()

		merchantID := uuid.New()
		customer1 := uuid.New()
		customer2 := uuid.New()
		productID := uuid.New()
		nmiPSPID := uuid.New()
		_, err := a.pool.Exec(t.Context(), "INSERT INTO "+merchantsTbl+" (id, slug, status) VALUES ($1, $2, 'active')", merchantID, "cape-"+merchantID.String()[:8])
		require.NoError(t, err)
		for _, cid := range []uuid.UUID{customer1, customer2} {
			_, err = a.pool.Exec(t.Context(), "INSERT INTO "+customersTbl+" (merchant_id, id) VALUES ($1, $2)", merchantID, cid)
			require.NoError(t, err)
		}
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+productsTbl+" (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)", merchantID, productID)
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+pspsTbl+" (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'sandbox', 'acct_nmi')", merchantID, nmiPSPID)
		require.NoError(t, err)

		now := time.Now().UTC().Truncate(time.Second)
		liveUserID := uuid.New()
		alreadyEndedID := uuid.New()

		// 1. Live period-end cancel: status='active', cancel_at_period_end=true, ended_at=NULL.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+subsTbl+
			" (merchant_id, id, customer_id, product_id, psp_id, status, cancel_at_period_end, rail, collection_policy, card_subscription, cancel_type, started_at, current_period_starts_at, current_period_ends_at, canceled_at, ended_at, provider_read_at, created_at, updated_at)"+
			" VALUES ($1, $2, $3, $4, $5, 'active', true, 'nmi', 'engine', true, 'user', $6, $6, $7, $8, NULL, $8, $6, $8)",
			merchantID, liveUserID, customer1, productID, nmiPSPID, now.Add(-48*time.Hour), now.Add(48*time.Hour), now.Add(-time.Hour))
		require.NoError(t, err)

		// 2. Already-ended cancel: status='ended', sub_status='user_cancel', cancel_at_period_end=false, ended_at set.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+subsTbl+
			" (merchant_id, id, customer_id, product_id, psp_id, status, sub_status, cancel_at_period_end, rail, collection_policy, card_subscription, cancel_type, started_at, current_period_starts_at, current_period_ends_at, canceled_at, ended_at, provider_read_at, created_at, updated_at)"+
			" VALUES ($1, $2, $3, $4, $5, 'ended', 'user_cancel', false, 'nmi', 'engine', true, 'user', $6, $6, $7, $8, $7, $9, $6, $9)",
			merchantID, alreadyEndedID, customer2, productID, nmiPSPID, now.Add(-96*time.Hour), now.Add(-24*time.Hour), now.Add(-48*time.Hour), now.Add(-time.Hour))
		require.NoError(t, err)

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
