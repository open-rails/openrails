//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
)

func TestNMIPreStartHistory(t *testing.T) {
	t.Run("OR-J60-S51/day0-standalone-sale-attaches-to-delayed-nmi-schedule-and-pulls-start-back", func(t *testing.T) {
		c := newClaimWorld(t)
		_, price23 := newMonthlyNMIPrices(t, c)
		psp := nmiPSPID(t, c)
		customer := billing.CustomerID(uuid.New())
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		v := c.p.core.Vault(vault)

		// Two-step NMI checkout: standalone Day-0 sale (blank subscription_id),
		// followed by an NMI schedule starting 30 days later whose first
		// recurring renewal declines.
		day0 := c.now.Add(-35 * claimDay).Truncate(time.Second)
		day30 := c.now.Add(-5 * claimDay).Truncate(time.Second)
		day0Sale := c.p.core.AddSale(nmimock.Sale{
			Vault:  vault,
			Amount: "23.00",
			At:     day0,
		})
		sched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault:       vault,
			Plan:        "monthly-23",
			Amount:      "23.00",
			Months:      1,
			Created:     day30,
			NextBilling: day30,
			Order:       "delayed23-" + vault,
		})
		c.p.core.AddSale(nmimock.Sale{
			Vault:       vault,
			Amount:      "23.00",
			ScheduleID:  sched,
			At:          day30,
			Declined:    "200",
			DeclineText: "DO NOT HONOR",
		})

		res := c.post(t, billing.DeclaredBilling{
			Customers: []billing.DeclaredCustomer{{Customer: customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{
				SourceID:        "card-day0",
				Customer:        customer,
				Rail:            "nmi",
				RailCustomerRef: vault,
				RailMethodRef:   v.BillingID,
			}},
			Subscriptions: []billing.DeclaredSubscription{{
				SourceID:           "legacy-delayed-23",
				Customer:           customer,
				Price:              price23,
				Rail:               "nmi",
				RailSubscriptionID: sched,
				StartedAt:          &day30,
			}},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			return c.count(t, "subscriptions", "rail_subscription_id = $2 AND provider_read_at IS NOT NULL", sched) == 1
		}, 2*time.Minute, 100*time.Millisecond, "live schedule read settles")

		_, err := fleet.Insert(t.Context(), jobargs.PSPHistoryArgs{MerchantID: c.a.alpha.MerchantID().UUID(), PSPID: psp.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.psp_history")

		subID := subIDBySchedule(t, c, sched)

		// Day-0 standalone sale must be attached to the subscription, not unplaced.
		var txIDs []string
		rows, err := c.a.pool.Query(t.Context(),
			"SELECT transaction_id FROM "+pgx.Identifier{c.a.schema, "payments"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2 AND deleted_at IS NULL ORDER BY occurred_at",
			c.a.alpha.MerchantID().UUID(), subID.UUID())
		require.NoError(t, err)
		for rows.Next() {
			var tx string
			require.NoError(t, rows.Scan(&tx))
			txIDs = append(txIDs, tx)
		}
		rows.Close()
		require.NoError(t, rows.Err())
		require.Equal(t, []string{day0Sale.TransactionID}, txIDs, "Day-0 standalone sale attaches to the delayed NMI schedule")

		// started_at pulled back monotonically from day30 to day0.
		stored := c.stored(t, claimed{schedule: sched})
		require.NotNil(t, stored.Started)
		require.True(t, day0.Equal(*stored.Started), "started_at = %s, want %s", *stored.Started, day0)

		// No history_unplaced incident raised.
		unplaced := incidentsOf(t, c.a.alpha, incidents.ProviderUnapplied, reconcile.HistoryUnplaced, "")
		require.Empty(t, unplaced, "Day-0 sale must not raise history_unplaced")
	})

	t.Run("OR-J60-S52/backward-nmi-history-walk-ties-prestart-recurring-charges-and-unwinds-without-unplaced", func(t *testing.T) {
		c := newClaimWorld(t)
		_, price23 := newMonthlyNMIPrices(t, c)
		psp := nmiPSPID(t, c)
		customer := billing.CustomerID(uuid.New())
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "1881"})
		v := c.p.core.Vault(vault)

		// Canceled/deleted schedule whose local started_at was anchored inside
		// the hot window (-15d), with 3 earlier recurring cycles (-45d, -75d,
		// -105d), a Day-0 standalone sale (-135d), and an unrelated older
		// standalone sale (-165d) that must NOT chain onto the subscription.
		dayUnrelated := c.now.Add(-165 * claimDay).Truncate(time.Second)
		day0 := c.now.Add(-135 * claimDay).Truncate(time.Second)
		day30 := c.now.Add(-105 * claimDay).Truncate(time.Second)
		day60 := c.now.Add(-75 * claimDay).Truncate(time.Second)
		day90 := c.now.Add(-45 * claimDay).Truncate(time.Second)
		day120 := c.now.Add(-15 * claimDay).Truncate(time.Second)
		endedAt := c.now.Add(-10 * claimDay).Truncate(time.Second)

		unrelatedSale := c.p.core.AddSale(nmimock.Sale{Vault: vault, Amount: "23.00", At: dayUnrelated})
		day0Sale := c.p.core.AddSale(nmimock.Sale{Vault: vault, Amount: "23.00", At: day0})

		sched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault:       vault,
			Plan:        "monthly-23",
			Amount:      "23.00",
			Months:      1,
			Created:     day30,
			NextBilling: day120.Add(30 * claimDay),
			Order:       "walk23-" + vault,
		})
		s30 := c.p.core.AddScheduleSale(sched, day30)
		s60 := c.p.core.AddScheduleSale(sched, day60)
		s90 := c.p.core.AddScheduleSale(sched, day90)
		s120 := c.p.core.AddScheduleSale(sched, day120)
		c.p.core.DeleteSchedule(sched)

		res := c.post(t, billing.DeclaredBilling{
			Customers: []billing.DeclaredCustomer{{Customer: customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{
				SourceID:        "card-walk",
				Customer:        customer,
				Rail:            "nmi",
				RailCustomerRef: vault,
				RailMethodRef:   v.BillingID,
			}},
			Subscriptions: []billing.DeclaredSubscription{{
				SourceID:           "legacy-canceled-walk",
				Customer:           customer,
				Price:              price23,
				Rail:               "nmi",
				RailSubscriptionID: sched,
				StartedAt:          &day120,
				End:                &billing.DeclaredEnd{At: endedAt},
			}},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		fleet := quietFleet(t, c.a.world)
		_, err := fleet.Insert(t.Context(), jobargs.PSPHistoryArgs{MerchantID: c.a.alpha.MerchantID().UUID(), PSPID: psp.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.psp_history")

		subID := subIDBySchedule(t, c, sched)

		// All 4 recurring charges plus the Day-0 standalone sale must attach
		// cleanly; the unrelated -165d standalone sale must NOT chain onto sub.
		var attachedTxIDs []string
		rows, err := c.a.pool.Query(t.Context(),
			"SELECT transaction_id FROM "+pgx.Identifier{c.a.schema, "payments"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2 AND deleted_at IS NULL ORDER BY occurred_at",
			c.a.alpha.MerchantID().UUID(), subID.UUID())
		require.NoError(t, err)
		for rows.Next() {
			var tx string
			require.NoError(t, rows.Scan(&tx))
			attachedTxIDs = append(attachedTxIDs, tx)
		}
		rows.Close()
		require.NoError(t, rows.Err())
		require.Equal(t, []string{
			day0Sale.TransactionID,
			s30.TransactionID,
			s60.TransactionID,
			s90.TransactionID,
			s120.TransactionID,
		}, attachedTxIDs, "all pre-start recurring cycles and Day-0 sale unwind cleanly without chaining onto unrelated older sales")

		// started_at pulled back monotonically to Day 0, not to the unrelated -165d sale.
		stored := c.stored(t, claimed{schedule: sched})
		require.NotNil(t, stored.Started)
		require.True(t, day0.Equal(*stored.Started), "started_at = %s, want %s", *stored.Started, day0)

		// Only the unrelated -165d standalone sale lands in history_unplaced.
		unplaced := incidentsOf(t, c.a.alpha, incidents.ProviderUnapplied, reconcile.HistoryUnplaced, "")
		require.Len(t, unplaced, 1)
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), c.a.alpha, "ListIncidentItems", unplaced[0].ID, billing.IncidentItemListParams{})
		require.NoError(t, err)
		require.Len(t, items.Items, 1)
		require.Equal(t, "transaction:"+unrelatedSale.TransactionID, items.Items[0].Key)
	})
}
