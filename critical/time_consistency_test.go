//go:build integration

package critical_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
)

// TestTimeConsistency: one clock, read in UTC at the microsecond PostgreSQL
// stores, against which every business rule is judged.
func TestTimeConsistency(t *testing.T) {
	t.Run("OR-J64-S01/the-business-clock-and-stored-instants-read-in-utc-at-the-microsecond", func(t *testing.T) {
		// A test clock in another zone, carrying nanoseconds, as the real
		// clock does.
		at := time.Now().Truncate(time.Second).Add(time.Second + 123456789*time.Nanosecond).In(time.FixedZone("UTC-7", -7*60*60))
		w := newWorld(t, func(w *world) {
			w.clock = newBusinessClock(t, at)
			w.deps.Clock = w.clock
		})
		now := internalengine.Graph(w.engine).Runtime.Clock.Now()
		require.Equal(t, at.UTC().Truncate(time.Microsecond), now, "the engine reads its clock in UTC at the microsecond") //openrails:testequal the zone is what it reads
		customer := billing.CustomerID(uuid.New())
		granted, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000),
			Source: "critical", SourceID: "precise", ExpiresAt: ptr(at.Add(time.Hour))}})
		require.NoError(t, err)
		read, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", granted[0].ID)
		require.NoError(t, err)
		require.Equal(t, now, read.EffectiveAt, "a grant starts at the clock's instant and reads back as it")                        //openrails:testequal the zone is what it reads
		require.Equal(t, now.Add(time.Hour), *read.ExpiresAt, "an instant it was given reads back in UTC at the microsecond stored") //openrails:testequal the zone is what it reads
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
			" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel' AND rail = 'stripe'", a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&key))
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

	t.Run("OR-J64-S04/a-hosts-pool-in-another-time-zone-starts-and-a-day-stays-24-hours", func(t *testing.T) {
		// New York's clocks fall back at fallBack: 15 days there from a due
		// before it are 361 hours, 15 UTC days 360.
		ny, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		var fallBack time.Time
		logs := &capturedLogs{}
		a, _, sub := purchasedMembershipWith(t, 24, func(w *world) {
			fallBack = w.clock.nextZoneShift(ny, -time.Hour)
			if fallBack.Sub(w.clock.Now()) < 8*24*time.Hour {
				w.clock.advanceTo(fallBack)
				fallBack = w.clock.nextZoneShift(ny, -time.Hour)
			}
			w.clock.advanceTo(fallBack.Add(-8 * 24 * time.Hour))
			pc, err := pgxpool.ParseConfig(os.Getenv("OPENRAILS_CRITICAL_DSN"))
			require.NoError(t, err)
			pc.MaxConns = 16
			pc.ConnConfig.RuntimeParams["timezone"] = "America/New_York"
			w.deps.Postgres, err = pgxpool.NewWithConfig(t.Context(), pc)
			require.NoError(t, err)
			w.deps.Logger = slog.New(slog.NewJSONHandler(logs, nil))
		})
		require.Contains(t, logs.text(), `"time_zone":"America/New_York"`, "New warns about the zone, and billing runs")
		due := *sub.CurrentPeriodEndsAt
		require.True(t, due.Before(fallBack) && due.Add(360*time.Hour).After(fallBack), "due %s, 15 days before the change", due)
		a.clock.advanceTo(due.Add(360*time.Hour + 30*time.Minute))
		renewals, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), a.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, renewals.Items, 1)
		sameInstant(t, due.Add(360*time.Hour), renewals.Items[0].ClosesAt, "15 days past due are 360 hours in any session zone")
		require.Equal(t, "lost", renewals.Items[0].Outcome)
	})

	t.Run("OR-J64-S05/a-job-scheduled-on-the-test-clock-runs-when-the-test-clock-passes-it", func(t *testing.T) {
		w := newWorld(t)
		fleet := quietFleet(t, w)
		due := w.clock.Now().Add(24 * time.Hour)
		job, err := fleet.Insert(t.Context(), registeredJob{KindName: "openrails.merchant_health"}, &river.InsertOpts{Queue: queueBilling, ScheduledAt: due})
		require.NoError(t, err)
		w.clock.Advance(24*time.Hour + time.Minute)
		eventually(t, func() bool {
			row, err := fleet.JobGet(t.Context(), job.Job.ID)
			return err == nil && row.AttemptedAt != nil
		}, 30*time.Second, 100*time.Millisecond, "River wakes it on the test clock, a day before the wall clock would")
	})

	t.Run("OR-J64-S06/a-restored-payment-dated-ahead-of-the-business-clock-is-refused", func(t *testing.T) {
		source, _ := newPaymentWorld(t)
		// The destination starts at the source's clock; the source then runs a day ahead.
		target, client := archiveTarget(t, source.world)
		source.clock.Advance(24 * time.Hour)
		paidExternally(t, source, customerOf(source.alice), messageSale(t, source), "ahead")
		archive := archiveBytes(t, source.alpha)
		require.True(t, source.clock.Now().After(target.clock.Now().Add(payments.FutureSkew)), "the payment is past the destination's skew")
		_, err := importArchive(t.Context(), client, bytes.NewReader(archive))
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, billing.CodeBillingArchiveIntegrity, refused.Code, "a payment dated in the destination's future is refused, as its write is")
	})

	t.Run("OR-J64-S07/a-ccbill-voids-reversal-is-dated-by-the-business-clock", func(t *testing.T) {
		a := ccbillWebhookWorld(t, func(w *world) { w.posture = "limited" })
		price := ccbillMemberPrice(t, a.alpha)
		now := a.clock.Now().UTC().Truncate(time.Second)
		const ref, sale = "556677889900112266", "0812233445566778844"
		importLegacyCCBill(t, a, now)(legacyCCBillMember(customerOf(a.alice), price, ref, sale, now.Add(5*24*time.Hour)))
		a.clock.Advance(time.Hour)
		status, body := ccbillNotice(t, a, "Void", map[string]any{"subscriptionId": ref, "transactionId": sale, "amount": "10.00", "currencyCode": "840", "reason": "voided"})
		require.Equal(t, http.StatusOK, status, body)
		var occurred time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT occurred_at FROM "+pgx.Identifier{a.schema, "payments"}.Sanitize()+
			" WHERE merchant_id = $1 AND reversal_kind IS NOT NULL", a.alpha.MerchantID().UUID()).Scan(&occurred))
		require.True(t, occurred.Equal(a.clock.Now().Truncate(time.Microsecond)), "the void's reversal is dated %s, not by the business clock", occurred)
	})
}
