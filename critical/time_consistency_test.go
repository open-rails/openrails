//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/intents"
)

// TestTimeConsistency: one clock, read in UTC at the microsecond PostgreSQL
// stores, against which every business rule is judged.
func TestTimeConsistency(t *testing.T) {
	t.Run("OR-J64-S01/the-business-clock-and-stored-instants-read-in-utc-at-the-microsecond", func(t *testing.T) {
		// A test clock in another zone, carrying nanoseconds, as the real
		// clock does.
		at := time.Now().Truncate(time.Second).Add(123456789 * time.Nanosecond).In(time.FixedZone("UTC-7", -7*60*60))
		w := newWorld(t, func(w *world) {
			w.clock = clockwork.NewFakeClockAt(at)
			w.deps.Clock = w.clock
		})
		now := embedded.Graph(w.engine).Runtime.Clock.Now()
		require.Equal(t, at.UTC().Truncate(time.Microsecond), now, "the engine reads its clock in UTC at the microsecond")
		customer := billing.CustomerID(uuid.New())
		granted, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 1000,
			Source: "critical", SourceID: "precise", ExpiresAt: ptr(at.Add(time.Hour))}})
		require.NoError(t, err)
		read, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", granted[0].ID)
		require.NoError(t, err)
		require.Equal(t, now, read.StartsAt, "a grant starts at the clock's instant and reads back as it")
		require.Equal(t, now.Add(time.Hour), *read.ExpiresAt, "an instant it was given reads back in UTC at the microsecond stored")
	})

	t.Run("OR-J64-S02/a-stripe-cancel-is-keyed-as-a-reload-of-its-canceled-row-keys-it", func(t *testing.T) {
		a, _, sub := stripeMembership(t)
		// The clock carries nanoseconds the row cannot store.
		a.clock.Advance(time.Duration(1789 - a.clock.Now().Nanosecond()%1000))
		armDestructive(t, a, true)
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		canceled, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.NotNil(t, canceled.CanceledAt)
		var key string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT idempotency_key FROM "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'stripe_cancel_subscription'", a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&key))
		// A destructive action names itself after the key.
		key, _, _ = strings.Cut(key, ":action:")
		require.Equal(t, intents.StripeCancelIdempotencyKey(sub.ID.UUID(), canceled.CanceledAt), key,
			"the cancel queued from the request is the one a chargeback re-keys from the stored row")
	})

	t.Run("OR-J64-S03/a-payment-on-a-business-clock-ahead-of-the-databases-is-recorded", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		a.clock.Advance(time.Hour)
		paidExternally(t, a, customerOf(a.alice), messageSale(t, a), "ahead")
		var occurred time.Time
		var ahead bool
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT occurred_at, occurred_at > now() + interval '5 minutes' FROM "+pgx.Identifier{a.schema, "payments"}.Sanitize()+
			" WHERE merchant_id = $1 AND transaction_id = 'bank-ahead'", a.alpha.MerchantID().UUID()).Scan(&occurred, &ahead))
		require.True(t, occurred.Equal(a.clock.Now().Truncate(time.Microsecond)), "dated by the business clock: %s", occurred)
		require.True(t, ahead, "an hour after the database's own clock")
	})

	t.Run("OR-J64-S04/an-embedded-hosts-pool-in-another-time-zone-is-refused", func(t *testing.T) {
		pc, err := pgxpool.ParseConfig(os.Getenv("OPENRAILS_CRITICAL_DSN"))
		require.NoError(t, err)
		pc.MaxConns = 2
		pc.ConnConfig.RuntimeParams["timezone"] = "America/New_York"
		pool, err := pgxpool.NewWithConfig(t.Context(), pc)
		require.NoError(t, err)
		schema := criticalSchema()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+", "+pgx.Identifier{schema + "_river"}.Sanitize()+" CASCADE")
			require.NoError(t, err)
			pool.Close()
		})
		cfg := openrails.Config{Database: billing.DatabaseConfig{Schema: schema},
			Merchants: []billing.MerchantDeclaration{{MerchantDocument: billing.MerchantDocument{Slug: "alpha", DisplayName: "Alpha"}}}}
		engine, err := openrails.New(t.Context(), cfg, openrails.Deps{Postgres: pool, Clock: clockwork.NewFakeClockAt(time.Now()), FXTransport: fixedFX(t)})
		if engine != nil {
			t.Cleanup(func() { _ = engine.Close(context.Background()) })
		}
		require.ErrorContains(t, err, "timezone=UTC", "days and weeks in SQL read in the session's zone")
	})

	t.Run("OR-J64-S05/a-job-scheduled-on-the-test-clock-runs-when-the-test-clock-passes-it", func(t *testing.T) {
		w := newWorld(t)
		fleet := quietFleet(t, w)
		due := w.clock.Now().Add(24 * time.Hour)
		job, err := fleet.Insert(t.Context(), registeredJob{KindName: "openrails.merchant_health"}, &river.InsertOpts{Queue: queueBilling, ScheduledAt: due})
		require.NoError(t, err)
		w.clock.Advance(24*time.Hour + time.Minute)
		require.Eventually(t, func() bool {
			row, err := fleet.JobGet(t.Context(), job.Job.ID)
			return err == nil && row.AttemptedAt != nil
		}, 30*time.Second, 100*time.Millisecond, "River wakes it on the test clock, a day before the wall clock would")
	})
}
