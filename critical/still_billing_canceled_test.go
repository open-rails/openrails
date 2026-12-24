//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

const stillBillingSubjectPrefix = "still_billing_canceled:"

func newMonthlyNMIPrices(t *testing.T, c *claimWorld) (price19, price23 billing.PriceID) {
	t.Helper()
	c.p.core.AddPlan(nmimock.Plan{ID: "monthly-19", Name: "Monthly $19", Amount: "19.00", Months: 1})
	c.p.core.AddPlan(nmimock.Plan{ID: "monthly-23", Name: "Monthly $23", Amount: "23.00", Months: 1})
	weekly, err := invoke[*billing.Price](t.Context(), c.a.alpha, "GetPrice", c.price)
	require.NoError(t, err)
	p19, err := invoke[*billing.Price](t.Context(), c.a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{
		ProductID: weekly.ProductID, Key: "nmi-monthly-19", PSP: "nmi", PlanID: "monthly-19", Currency: "USD",
	})
	require.NoError(t, err)
	p23, err := invoke[*billing.Price](t.Context(), c.a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{
		ProductID: weekly.ProductID, Key: "nmi-monthly-23", PSP: "nmi", PlanID: "monthly-23", Currency: "USD",
	})
	require.NoError(t, err)
	return p19.ID, p23.ID
}

func nmiPSPID(t *testing.T, c *claimWorld) billing.PSPID {
	t.Helper()
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), c.a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.Len(t, psps.Items, 1)
	return psps.Items[0].ID
}

func subIDBySchedule(t *testing.T, c *claimWorld, schedule string) billing.SubscriptionID {
	t.Helper()
	var id billing.SubscriptionID
	require.NoError(t, c.a.pool.QueryRow(t.Context(),
		"SELECT id FROM "+pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+
			" WHERE merchant_id = $1 AND rail_subscription_id = $2",
		c.a.alpha.MerchantID().UUID(), schedule).Scan(&id))
	return id
}

func customerEntitled(t *testing.T, c *claimWorld, customer billing.CustomerID) bool {
	t.Helper()
	check, err := c.a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
		CustomerID: customer, Entitlements: []string{"nmi:member"},
	})
	require.NoError(t, err)
	return check.Entitlements["nmi:member"]
}

func TestStillBillingCanceledSchedules(t *testing.T) {
	t.Run("OR-J15-S310/older-lower-priced-canceled-unknown-schedule-wins-revives-and-refunds-only-latest-charge", func(t *testing.T) {
		c := newClaimWorld(t)
		price19, price23 := newMonthlyNMIPrices(t, c)
		psp := nmiPSPID(t, c)
		customer := billing.CustomerID(uuid.New())
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})

		// Old $19/mo grandfathered schedule: imported as canceled/unknown with
		// ended_at 90 days ago, yet still actively billing at NMI.
		oldStart := c.now.Add(-120 * claimDay)
		oldEnded := c.now.Add(-90 * claimDay)
		oldSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: vault, Plan: "monthly-19", Amount: "19.00", Months: 1,
			Created: oldStart, NextBilling: c.now.Add(15 * claimDay), Order: "old19-" + vault,
		})
		oldSales := []nmimock.Sale{
			c.p.core.AddScheduleSale(oldSched, c.now.Add(-75*claimDay)),
			c.p.core.AddScheduleSale(oldSched, c.now.Add(-45*claimDay)),
			c.p.core.AddScheduleSale(oldSched, c.now.Add(-15*claimDay)),
		}

		// Newer $23/mo active schedule with 3 monthly historical charges.
		newStart := c.now.Add(-80 * claimDay)
		newSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: vault, Plan: "monthly-23", Amount: "23.00", Months: 1,
			Created: newStart, NextBilling: c.now.Add(10 * claimDay), Order: "new23-" + vault,
		})
		newSales := []nmimock.Sale{
			c.p.core.AddScheduleSale(newSched, c.now.Add(-80*claimDay)),
			c.p.core.AddScheduleSale(newSched, c.now.Add(-50*claimDay)),
			c.p.core.AddScheduleSale(newSched, c.now.Add(-20*claimDay)),
		}

		res := c.post(t, billing.DeclaredBilling{
			Customers: []billing.DeclaredCustomer{{Customer: customer}},
			Subscriptions: []billing.DeclaredSubscription{
				{
					SourceID: "legacy-old-19", Customer: customer, Price: price19,
					Rail: "nmi", RailSubscriptionID: oldSched, StartedAt: &oldStart,
					End: &billing.DeclaredEnd{At: oldEnded},
				},
				{
					SourceID: "legacy-new-23", Customer: customer, Price: price23,
					Rail: "nmi", RailSubscriptionID: newSched, StartedAt: &newStart,
				},
			},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		// Wait for the live $23/mo read, then ensure history pull + converge complete.
		eventually(t, func() bool {
			return c.count(t, "subscriptions", "rail_subscription_id = $2 AND provider_read_at IS NOT NULL", newSched) == 1
		}, 2*time.Minute, 100*time.Millisecond, "live $23/mo schedule read settles")
		_, err := fleet.Insert(t.Context(), jobargs.PSPHistoryArgs{MerchantID: c.a.alpha.MerchantID().UUID(), PSPID: psp.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.psp_reads", "openrails.psp_history", "openrails.customer_converge")

		oldSub := subIDBySchedule(t, c, oldSched)
		newSub := subIDBySchedule(t, c, newSched)

		// Detection must NEVER auto-cancel or auto-refund.
		require.True(t, c.p.core.ScheduleLive(oldSched), "old $19/mo schedule remains live")
		require.True(t, c.p.core.ScheduleLive(newSched), "new $23/mo schedule is not auto-canceled")
		require.Equal(t, []int64{0, 0, 0}, refundedCents(c.p.core, newSales), "no automatic refunds before operator approval")
		require.Equal(t, []int64{0, 0, 0}, refundedCents(c.p.core, oldSales), "no automatic refunds on old schedule")

		// A dedicated critical billing.duplicate incident names the $23/mo
		// schedule as the duplicate and keeps the older/cheaper $19/mo schedule.
		found := incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix, "")
		require.Len(t, found, 1, "one dedicated critical duplicate incident for the $23/mo schedule")
		require.Equal(t, string(incidents.Critical), found[0].Severity)
		require.Equal(t, stillBillingSubjectPrefix+newSub.UUID().String(), found[0].Subject)
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), c.a.alpha, "ListIncidentItems", found[0].ID, billing.IncidentItemListParams{IncludeCleared: true})
		require.NoError(t, err)
		require.Len(t, items.Items, 1)
		local := items.Items[0].Body["local"].(map[string]any)
		require.Equal(t, customer.String(), local["customer_id"])
		require.Equal(t, newSub.String(), local["subscription_id"])
		require.Equal(t, oldSub.String(), local["kept_subscription_id"])
		require.Equal(t, true, local["kept_needs_revival"])
		require.Equal(t, "latest", local["refund_scope"])
		require.Equal(t, float64(1), local["refundable_count"])
		require.Equal(t, "cancel_and_refund", local["recommended_action"])
		actions := local["actions"].(map[string]any)
		recParams := actions["cancel_and_refund"].(map[string]any)
		require.Equal(t, newSub.String(), recParams["subscription_id"])
		require.Equal(t, oldSub.String(), recParams["kept_subscription_id"])
		require.Equal(t, "latest", recParams["refund_scope"])
		require.NotEmpty(t, recParams["refund_payment_id"])
		require.Contains(t, actions, "cancel_provider_schedule")
		blast := local["blast_radius"].(map[string]any)
		require.EqualValues(t, 69_000_000, blast["total_billed"], "blast_radius keeps full 3-month billed history")
		require.EqualValues(t, 23_000_000, blast["recommended_refund_amount"], "only the single most recent charge within 31d is recommended for refund")
		require.Contains(t, local, "local_subscription")

		// Operator approves one-click cancel_and_refund.
		armDestructive(t, c.a, true)
		actRes, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, c.a), "ActOnIncident",
			found[0].ID, incidents.ActionCancelAndRefund,
			billing.IncidentActionParams{Items: []string{items.Items[0].Key}, Reason: "keep grandfathered $19 schedule"})
		require.NoError(t, err)
		require.Len(t, actRes.Done, 1)
		require.Equal(t, "canceled", actRes.Done[0].Execution["cancel"])
		require.Equal(t, true, actRes.Done[0].Execution["kept_revived"])
		refundExec := actRes.Done[0].Execution["refunds"].([]any)
		require.Len(t, refundExec, 1, "only the single most recent duplicate charge is refunded")

		// Drain provider operations and verify NMI state + revival + auto-resolve.
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			return !c.p.core.ScheduleLive(newSched) && slicesEqual(refundedCents(c.p.core, newSales), []int64{0, 0, 2300})
		}, time.Minute, 200*time.Millisecond, "NMI deletes $23 duplicate and refunds ONLY the 1 most recent $23 charge")
		settleOperations(t, fleet)
		settle(t, fleet, "openrails.psp_reads", "openrails.customer_converge")

		// Earlier 2 historical $23 charges and all $19 charges remain unrefunded.
		require.Equal(t, []int64{0, 0, 2300}, refundedCents(c.p.core, newSales), "only the 1 most recent $23 charge is refunded")
		require.Equal(t, []int64{0, 0, 0}, refundedCents(c.p.core, oldSales), "no $19 charges are refunded")
		require.True(t, c.p.core.ScheduleLive(oldSched), "grandfathered $19/mo schedule stays live at NMI")
		require.False(t, c.p.core.ScheduleLive(newSched), "duplicate $23/mo schedule is deleted at NMI")

		// Old $19/mo schedule is revived to active with access intact; new $23/mo is canceled/merchant.
		oldRow := c.stored(t, claimed{schedule: oldSched})
		require.Equal(t, string(billing.SubscriptionActive), oldRow.Status)
		require.Empty(t, oldRow.EndReason)
		require.Nil(t, oldRow.Ended)
		require.True(t, customerEntitled(t, c, customer), "customer keeps active membership access through revived $19 schedule")

		newRow := c.stored(t, claimed{schedule: newSched})
		require.Equal(t, string(billing.SubscriptionEnded), newRow.Status)
		require.Equal(t, "merchant", newRow.EndReason)

		// Incident auto-resolved and stays resolved on re-converge.
		eventually(t, func() bool {
			return len(incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix, "")) == 0
		}, time.Minute, 200*time.Millisecond, "incident auto-resolves once cancel + refund succeed")
		_, err = fleet.Insert(t.Context(), jobargs.CustomerConvergeArgs{MerchantID: c.a.alpha.MerchantID().UUID(), CustomerID: customer.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.customer_converge")
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix, ""))
	})

	t.Run("OR-J15-S311/equal-priced-schedules-keep-older-and-first-click-cancels-newer-canceled-unknown-duplicate", func(t *testing.T) {
		c := newClaimWorld(t)
		_, price23 := newMonthlyNMIPrices(t, c)
		psp := nmiPSPID(t, c)
		customer := billing.CustomerID(uuid.New())
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "1881"})

		// Older $23/mo active schedule (should win tie-break by oldest started_at).
		olderStart := c.now.Add(-100 * claimDay)
		olderSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: vault, Plan: "monthly-23", Amount: "23.00", Months: 1,
			Created: olderStart, NextBilling: c.now.Add(20 * claimDay), Order: "older23-" + vault,
		})
		olderSales := []nmimock.Sale{
			c.p.core.AddScheduleSale(olderSched, c.now.Add(-70*claimDay)),
			c.p.core.AddScheduleSale(olderSched, c.now.Add(-40*claimDay)),
			c.p.core.AddScheduleSale(olderSched, c.now.Add(-10*claimDay)),
		}

		// Newer $23/mo schedule locally marked canceled/unknown (ended 65d ago),
		// still actively billing at NMI with 2 charges after ended_at.
		newerStart := c.now.Add(-75 * claimDay)
		newerEnded := c.now.Add(-65 * claimDay)
		newerSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: vault, Plan: "monthly-23", Amount: "23.00", Months: 1,
			Created: newerStart, NextBilling: c.now.Add(18 * claimDay), Order: "newer23-" + vault,
		})
		newerSales := []nmimock.Sale{
			c.p.core.AddScheduleSale(newerSched, c.now.Add(-42*claimDay)),
			c.p.core.AddScheduleSale(newerSched, c.now.Add(-12*claimDay)),
		}

		res := c.post(t, billing.DeclaredBilling{
			Customers: []billing.DeclaredCustomer{{Customer: customer}},
			Subscriptions: []billing.DeclaredSubscription{
				{
					SourceID: "legacy-older-23", Customer: customer, Price: price23,
					Rail: "nmi", RailSubscriptionID: olderSched, StartedAt: &olderStart,
				},
				{
					SourceID: "legacy-newer-23", Customer: customer, Price: price23,
					Rail: "nmi", RailSubscriptionID: newerSched, StartedAt: &newerStart,
					End: &billing.DeclaredEnd{At: newerEnded},
				},
			},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			return c.count(t, "subscriptions", "rail_subscription_id = $2 AND provider_read_at IS NOT NULL", olderSched) == 1
		}, 2*time.Minute, 100*time.Millisecond, "older live $23/mo read settles")
		_, err := fleet.Insert(t.Context(), jobargs.PSPHistoryArgs{MerchantID: c.a.alpha.MerchantID().UUID(), PSPID: psp.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.psp_reads", "openrails.psp_history", "openrails.customer_converge")

		olderSub := subIDBySchedule(t, c, olderSched)
		newerSub := subIDBySchedule(t, c, newerSched)

		found := incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix, "")
		require.Len(t, found, 1)
		require.Equal(t, string(incidents.Critical), found[0].Severity)
		require.Equal(t, stillBillingSubjectPrefix+newerSub.UUID().String(), found[0].Subject)
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), c.a.alpha, "ListIncidentItems", found[0].ID, billing.IncidentItemListParams{IncludeCleared: true})
		require.NoError(t, err)
		require.Len(t, items.Items, 1)
		local := items.Items[0].Body["local"].(map[string]any)
		require.Equal(t, newerSub.String(), local["subscription_id"], "newer equal-priced schedule is the duplicate")
		require.Equal(t, olderSub.String(), local["kept_subscription_id"], "older equal-priced schedule wins")

		// First click of cancel_and_refund must queue provider_cancel even though
		// newerSub is already locally status='canceled'.
		armDestructive(t, c.a, true)
		actRes, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, c.a), "ActOnIncident",
			found[0].ID, incidents.ActionCancelAndRefund,
			billing.IncidentActionParams{Items: []string{items.Items[0].Key}, Reason: "stop newer duplicate schedule"})
		require.NoError(t, err)
		require.Len(t, actRes.Done, 1)
		require.Equal(t, "noop_already_canceled", actRes.Done[0].Execution["cancel"])
		require.Equal(t, "queued", actRes.Done[0].Execution["provider_cancel"], "first click stops the live NMI schedule")
		require.Len(t, actRes.Done[0].Execution["refunds"].([]any), 1, "only the 1 most recent duplicate charge is refunded")

		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			return !c.p.core.ScheduleLive(newerSched) && slicesEqual(refundedCents(c.p.core, newerSales), []int64{0, 2300})
		}, time.Minute, 200*time.Millisecond, "NMI deletes newer canceled/unknown duplicate and refunds ONLY its latest charge")
		settleOperations(t, fleet)
		settle(t, fleet, "openrails.customer_converge")

		require.Equal(t, []int64{0, 2300}, refundedCents(c.p.core, newerSales), "earlier charge is untouched")
		require.Equal(t, []int64{0, 0, 0}, refundedCents(c.p.core, olderSales), "kept schedule charges are untouched")
		require.True(t, c.p.core.ScheduleLive(olderSched))
		require.True(t, customerEntitled(t, c, customer))

		eventually(t, func() bool {
			return len(incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix, "")) == 0
		}, time.Minute, 200*time.Millisecond, "incident auto-resolves")
		// Re-converge must NOT re-open the incident once provider_cancel succeeded.
		_, err = fleet.Insert(t.Context(), jobargs.CustomerConvergeArgs{MerchantID: c.a.alpha.MerchantID().UUID(), CustomerID: customer.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.customer_converge")
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix, ""))
	})

	t.Run("OR-J15-S312/solo-still-billing-canceled-unknown-revives-when-live-and-flags-missing-access-when-unrevivable", func(t *testing.T) {
		c := newClaimWorld(t)
		price19, _ := newMonthlyNMIPrices(t, c)
		psp := nmiPSPID(t, c)

		// Customer A: solo canceled/unknown schedule that IS still live at NMI ->
		// history pull + converge queues psp_reads -> read revives subscription
		// to active and restores product_access automatically.
		custA := billing.CustomerID(uuid.New())
		vaultA := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		startA := c.now.Add(-90 * claimDay)
		endedA := c.now.Add(-60 * claimDay)
		schedA := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: vaultA, Plan: "monthly-19", Amount: "19.00", Months: 1,
			Created: startA, NextBilling: c.now.Add(20 * claimDay), Order: "soloA-" + vaultA,
		})
		c.p.core.AddScheduleSale(schedA, c.now.Add(-10*claimDay))

		// Customer B: solo canceled/unknown schedule charged 10 days ago, then
		// deleted at NMI (cannot auto-revive) with zero active product_access ->
		// queues verification read once, does not loop, and surfaces critical
		// access.missing incident with grant_access action.
		custB := billing.CustomerID(uuid.New())
		vaultB := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "1881"})
		startB := c.now.Add(-90 * claimDay)
		endedB := c.now.Add(-60 * claimDay)
		schedB := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: vaultB, Plan: "monthly-19", Amount: "19.00", Months: 1,
			Created: startB, NextBilling: c.now.Add(20 * claimDay), Order: "soloB-" + vaultB,
		})
		c.p.core.AddScheduleSale(schedB, c.now.Add(-10*claimDay))
		c.p.core.DeleteSchedule(schedB)

		res := c.post(t, billing.DeclaredBilling{
			Customers: []billing.DeclaredCustomer{{Customer: custA}, {Customer: custB}},
			PaymentMethods: []billing.DeclaredPaymentMethod{
				{SourceID: "pm-solo-a", Customer: custA, Rail: "nmi", RailCustomerRef: vaultA},
				{SourceID: "pm-solo-b", Customer: custB, Rail: "nmi", RailCustomerRef: vaultB},
			},
			Subscriptions: []billing.DeclaredSubscription{
				{
					SourceID: "legacy-solo-a", Customer: custA, Price: price19,
					Rail: "nmi", RailSubscriptionID: schedA, StartedAt: &startA,
					End: &billing.DeclaredEnd{At: endedA},
				},
				{
					SourceID: "legacy-solo-b", Customer: custB, Price: price19,
					Rail: "nmi", RailSubscriptionID: schedB, StartedAt: &startB,
					End: &billing.DeclaredEnd{At: endedB},
				},
			},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		// Neither customer starts with active access or a queued import read.
		require.False(t, customerEntitled(t, c, custA))
		require.False(t, customerEntitled(t, c, custB))

		fleet := quietFleet(t, c.a.world)
		_, err := fleet.Insert(t.Context(), jobargs.PSPHistoryArgs{MerchantID: c.a.alpha.MerchantID().UUID(), PSPID: psp.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.psp_history", "openrails.customer_converge", "openrails.psp_reads")
		// Let any follow-up converge triggered by psp_reads finish.
		settle(t, fleet, "openrails.psp_reads", "openrails.customer_converge")

		// Customer A: verified against NMI (provider_schedules mirrors active,
		// NOT silently auto-revived), surfaces critical drift.still_billing_canceled
		// with symmetric adopt_or_revive / cancel_provider_schedule / cancel_and_refund;
		// operator approves adopt_or_revive to revive locally and restore access.
		subA := subIDBySchedule(t, c, schedA)
		subB := subIDBySchedule(t, c, schedB)
		rowA := c.stored(t, claimed{schedule: schedA})
		require.Equal(t, string(billing.SubscriptionEnded), rowA.Status, "live solo canceled/unknown schedule is not silently auto-revived")
		require.NotNil(t, rowA.Read)

		soloDrift := incidentsOf(t, c.a.alpha, incidents.DriftStillBillingCanceled, stillBillingSubjectPrefix+subA.UUID().String(), "")
		require.Len(t, soloDrift, 1, "live solo still-billing schedule surfaces critical drift.still_billing_canceled")
		require.Equal(t, string(incidents.Critical), soloDrift[0].Severity)
		soloItems, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), c.a.alpha, "ListIncidentItems", soloDrift[0].ID, billing.IncidentItemListParams{IncludeCleared: true})
		require.NoError(t, err)
		require.Len(t, soloItems.Items, 1)
		require.Equal(t, []string{
			string(incidents.ActionAdoptOrRevive),
			string(incidents.ActionCancelProviderSchedule),
			string(incidents.ActionCancelAndRefund),
		}, soloItems.Items[0].Actions)

		_, err = invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, c.a), "ActOnIncident",
			soloDrift[0].ID, incidents.ActionAdoptOrRevive,
			billing.IncidentActionParams{Items: []string{soloItems.Items[0].Key}, Reason: "revive solo paying member"})
		require.NoError(t, err)
		rowA = c.stored(t, claimed{schedule: schedA})
		require.Equal(t, string(billing.SubscriptionActive), rowA.Status, "adopt_or_revive revives solo schedule to active")
		require.Empty(t, rowA.EndReason)
		require.Nil(t, rowA.Ended)
		require.True(t, customerEntitled(t, c, custA), "revived solo customer receives active product access")
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.DriftStillBillingCanceled, stillBillingSubjectPrefix+subA.UUID().String(), ""))

		// Customer B: verified once (provider_read_at stamped, no psp_reads loop),
		// stays canceled, and surfaces critical access.missing with grant_access.
		rowB := c.stored(t, claimed{schedule: schedB})
		require.Equal(t, string(billing.SubscriptionEnded), rowB.Status)
		require.NotNil(t, rowB.Read)
		require.Zero(t, c.count(t, "psp_reads", "subscription_id = $2", subB.UUID()), "does not re-queue psp_reads infinitely")

		missing := incidentsOf(t, c.a.alpha, incidents.AccessMissing, stillBillingSubjectPrefix+subB.UUID().String(), "")
		require.Len(t, missing, 1, "paying solo customer missing access raises critical access.missing incident")
		require.Equal(t, string(incidents.Critical), missing[0].Severity)
		missingItems, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), c.a.alpha, "ListIncidentItems", missing[0].ID, billing.IncidentItemListParams{IncludeCleared: true})
		require.NoError(t, err)
		require.Len(t, missingItems.Items, 1)
		localB := missingItems.Items[0].Body["local"].(map[string]any)
		require.Equal(t, custB.String(), localB["customer_id"])
		require.Equal(t, subB.String(), localB["subscription_id"])
		require.Equal(t, "grant_access", localB["recommended_action"])
		require.Contains(t, localB["actions"].(map[string]any), "grant_access")

		// Operator grants access via incident action -> access granted and incident resolves.
		_, err = invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, c.a), "ActOnIncident",
			missing[0].ID, incidents.ActionGrantAccess,
			billing.IncidentActionParams{Items: []string{missingItems.Items[0].Key}, Reason: "customer paid 10 days ago"})
		require.NoError(t, err)
		require.True(t, customerEntitled(t, c, custB))
		settle(t, fleet, "openrails.customer_converge")
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.AccessMissing, stillBillingSubjectPrefix+subB.UUID().String(), ""))
	})

	t.Run("OR-J15-S313/readonly-hold-recheck-surfaces-still-billing-duplicates-and-self-heals-stale-incidents", func(t *testing.T) {
		c := newClaimWorld(t)
		price19, price23 := newMonthlyNMIPrices(t, c)
		psp := nmiPSPID(t, c)
		mid := c.a.alpha.MerchantID()
		pspUUID := psp.UUID()

		// 1. Duplicate-billing customer under writes = readonly: active $23/mo
		// plus still-billing $19/mo canceled/unknown schedule.
		dupCust := billing.CustomerID(uuid.New())
		dupVault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		oldStart := c.now.Add(-120 * claimDay)
		oldEnded := c.now.Add(-90 * claimDay)
		oldSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: dupVault, Plan: "monthly-19", Amount: "19.00", Months: 1,
			Created: oldStart, NextBilling: c.now.Add(15 * claimDay), Order: "ro-old19-" + dupVault,
		})
		c.p.core.AddScheduleSale(oldSched, c.now.Add(-15*claimDay))

		newStart := c.now.Add(-80 * claimDay)
		newSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: dupVault, Plan: "monthly-23", Amount: "23.00", Months: 1,
			Created: newStart, NextBilling: c.now.Add(10 * claimDay), Order: "ro-new23-" + dupVault,
		})
		c.p.core.AddScheduleSale(newSched, c.now.Add(-20*claimDay))

		// 2. Solo still-billing canceled/unknown schedule that is live at NMI:
		// under writes = readonly, provider reads must NOT revive it locally
		// and hold_recheck must surface access.missing without mutating it.
		soloCust := billing.CustomerID(uuid.New())
		soloVault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "1881"})
		soloStart := c.now.Add(-90 * claimDay)
		soloEnded := c.now.Add(-60 * claimDay)
		soloSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: soloVault, Plan: "monthly-19", Amount: "19.00", Months: 1,
			Created: soloStart, NextBilling: c.now.Add(20 * claimDay), Order: "ro-solo19-" + soloVault,
		})
		c.p.core.AddScheduleSale(soloSched, c.now.Add(-10*claimDay))

		// 3. Three imported unaccepted live NMI schedules to test
		// pull.bill.unresolved self-heal: paused, deleted-under-readonly
		// (held RemoteGone cancel), and genuinely live unpaused without terms.
		pausedCust := billing.CustomerID(uuid.New())
		pausedVault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "3001"})
		pausedSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: pausedVault, Plan: "monthly-23", Amount: "23.00", Months: 1,
			Created: oldStart, NextBilling: c.now.Add(12 * claimDay), Paused: true, Order: "ro-paused-" + pausedVault,
		})

		goneCust := billing.CustomerID(uuid.New())
		goneVault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "3002"})
		goneSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: goneVault, Plan: "monthly-23", Amount: "23.00", Months: 1,
			Created: oldStart, NextBilling: c.now.Add(12 * claimDay), Order: "ro-gone-" + goneVault,
		})
		c.p.core.DeleteSchedule(goneSched)

		liveUnprovenCust := billing.CustomerID(uuid.New())
		liveUnprovenVault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "3003"})
		liveUnprovenSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: liveUnprovenVault, Plan: "monthly-23", Amount: "23.00", Months: 1,
			Created: oldStart, NextBilling: c.now.Add(12 * claimDay), Order: "ro-unproven-" + liveUnprovenVault,
		})

		res := c.post(t, billing.DeclaredBilling{
			Customers: []billing.DeclaredCustomer{
				{Customer: dupCust},
				{Customer: soloCust},
				{Customer: pausedCust},
				{Customer: goneCust},
				{Customer: liveUnprovenCust},
			},
			PaymentMethods: []billing.DeclaredPaymentMethod{
				{SourceID: "pm-ro-solo", Customer: soloCust, Rail: "nmi", RailCustomerRef: soloVault},
			},
			Subscriptions: []billing.DeclaredSubscription{
				{
					SourceID: "ro-old-19", Customer: dupCust, Price: price19,
					Rail: "nmi", RailSubscriptionID: oldSched, StartedAt: &oldStart,
					End: &billing.DeclaredEnd{At: oldEnded},
				},
				{
					SourceID: "ro-new-23", Customer: dupCust, Price: price23,
					Rail: "nmi", RailSubscriptionID: newSched, StartedAt: &newStart,
				},
				{
					SourceID: "ro-solo-19", Customer: soloCust, Price: price19,
					Rail: "nmi", RailSubscriptionID: soloSched, StartedAt: &soloStart,
					End: &billing.DeclaredEnd{At: soloEnded},
				},
				{
					SourceID: "ro-paused-23", Customer: pausedCust, Price: price23,
					Rail: "nmi", RailSubscriptionID: pausedSched, StartedAt: &oldStart,
				},
				{
					SourceID: "ro-gone-23", Customer: goneCust, Price: price23,
					Rail: "nmi", RailSubscriptionID: goneSched, StartedAt: &oldStart,
				},
				{
					SourceID: "ro-unproven-23", Customer: liveUnprovenCust, Price: price23,
					Rail: "nmi", RailSubscriptionID: liveUnprovenSched, StartedAt: &oldStart,
				},
			},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		// Put the merchant in writes = readonly BEFORE provider reads & history.
		setWritePosture(t, c.a.world, "readonly", mid)
		require.NoError(t, c.p.persist(t.Context()))

		verifier := worldVerifier(c.a.world)
		drainReads(t, verifier, mid, pspUUID)
		readHistory(t, verifier, mid, pspUUID)

		oldSub := subIDBySchedule(t, c, oldSched)
		newSub := subIDBySchedule(t, c, newSched)
		soloSub := subIDBySchedule(t, c, soloSched)
		pausedSub := subIDBySchedule(t, c, pausedSched)
		goneSub := subIDBySchedule(t, c, goneSched)
		liveUnprovenSub := subIDBySchedule(t, c, liveUnprovenSched)

		// Clear terms_source on liveUnprovenSub to simulate an unaccepted live
		// unpaused schedule whose receipt still genuinely cannot prove a version.
		_, err := c.a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+
				" SET terms_source = NULL, terms_price_id = NULL, terms_amount = NULL, terms_currency = NULL, terms_cadence_hours = NULL, terms_cadence_months = NULL, terms_anchor_at = NULL, terms_due_at = NULL WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), liveUnprovenSub.UUID())
		require.NoError(t, err)

		// Explicitly read soloSub against NMI while writes = readonly:
		// maybeReviveSoloCanceledOnRead must NOT revive it locally.
		_, err = invoke[*billing.ProviderReadRequest](t.Context(), c.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{
			PSP:           psp,
			Subscriptions: []billing.SubscriptionID{soloSub},
		})
		require.NoError(t, err)
		drainReads(t, verifier, mid, pspUUID)
		soloRow := c.stored(t, claimed{schedule: soloSched})
		require.Equal(t, string(billing.SubscriptionEnded), soloRow.Status, "readonly provider read must never revive solo canceled/unknown schedule")
		require.Equal(t, "unknown", soloRow.EndReason)
		require.False(t, customerEntitled(t, c, soloCust), "readonly provider read must not grant access locally")

		// CustomerConverge returns early under readonly, so zero still-billing
		// incidents exist yet before hold_recheck runs. The externally paused
		// schedule reconciles to ended and stages its provider_cancel cleanup
		// action (held pending under writes = readonly, never touching NMI).
		fleet := quietFleet(t, c.a.world)
		settle(t, fleet, "openrails.customer_converge")
		require.Equal(t, string(billing.SubscriptionEnded), c.stored(t, claimed{schedule: pausedSched}).Status)
		require.Equal(t, 1, c.count(t, "actions", "subscription_id = $2 AND intent_type = 'provider_cancel' AND status = 'pending'", pausedSub.UUID()))
		require.True(t, c.p.core.ScheduleLive(pausedSched), "writes = readonly must never delete the paused schedule on NMI")
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix, ""))
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.DriftStillBillingCanceled, stillBillingSubjectPrefix, ""))

		// Seed pre-upgrade stale pull.charge.after_cancel incidents (dirty
		// canceled_at < started_at, >180d ancient charge, and sparse genuine
		// <180d charge) plus pre-upgrade pull.bill.unresolved rows on paused,
		// held-RemoteGone, and live-unpaused subscriptions.
		p23Obj, err := invoke[*billing.Price](t.Context(), c.a.alpha, "GetPrice", price23)
		require.NoError(t, err)
		productID := p23Obj.ProductID.UUID()
		var priceID uuid.UUID
		require.NoError(t, c.a.pool.QueryRow(t.Context(),
			"SELECT id FROM "+pgx.Identifier{c.a.schema, "prices"}.Sanitize()+" WHERE merchant_id = $1 AND key = $2",
			mid.UUID(), p23Obj.Key).Scan(&priceID))
		now := c.a.clock.Now().UTC().Truncate(time.Second)

		// (a) Dirty canceled_at < started_at where charge preceded ended_at.
		// (b) Ancient >180d charge after cancel.
		// (c) Genuine <180d charge after cancel, seeded with sparse legacy evidence.
		dirtyCust := uuid.New()
		dirtyStart := now.Add(-60 * claimDay)
		dirtyCanceled := now.Add(-400 * claimDay)
		dirtyEnded := now.Add(-10 * claimDay)
		dirtyChargeAt := now.Add(-20 * claimDay)

		ancientCust := uuid.New()
		ancientStart := now.Add(-260 * claimDay)
		ancientCancel := now.Add(-220 * claimDay)
		ancientChargeAt := now.Add(-200 * claimDay)

		genuineCust := uuid.New()
		genuineStart := now.Add(-60 * claimDay)
		genuineCancel := now.Add(-15 * claimDay)
		genuineChargeAt := now.Add(-5 * claimDay)

		afterCancelRes := c.post(t, billing.DeclaredBilling{
			Customers: []billing.DeclaredCustomer{
				{Customer: billing.CustomerID(dirtyCust)},
				{Customer: billing.CustomerID(ancientCust)},
				{Customer: billing.CustomerID(genuineCust)},
			},
			Subscriptions: []billing.DeclaredSubscription{
				{
					SourceID: "pre-dirty", Customer: billing.CustomerID(dirtyCust), Price: price23,
					Rail: "nmi", RailSubscriptionID: "nmi-dirty-1", StartedAt: &dirtyStart,
					End: &billing.DeclaredEnd{At: dirtyEnded, EndReason: billing.EndReasonUser},
				},
				{
					SourceID: "pre-ancient", Customer: billing.CustomerID(ancientCust), Price: price23,
					Rail: "nmi", RailSubscriptionID: "nmi-ancient-1", StartedAt: &ancientStart,
					End: &billing.DeclaredEnd{At: ancientCancel, CanceledAt: &ancientCancel, EndReason: billing.EndReasonUser},
				},
				{
					SourceID: "pre-genuine", Customer: billing.CustomerID(genuineCust), Price: price23,
					Rail: "nmi", RailSubscriptionID: "nmi-genuine-1", StartedAt: &genuineStart,
					End: &billing.DeclaredEnd{At: genuineCancel, CanceledAt: &genuineCancel, EndReason: billing.EndReasonUser},
				},
			},
		})
		require.Empty(t, afterCancelRes.Blocked, "%v", afterCancelRes.Reasons)
		dirtySub := subIDBySchedule(t, c, "nmi-dirty-1").UUID()
		ancientSub := subIDBySchedule(t, c, "nmi-ancient-1").UUID()
		genuineSub := subIDBySchedule(t, c, "nmi-genuine-1").UUID()
		_, err = c.a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+" SET canceled_at = $3, ended_at = $4 WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), dirtySub, dirtyCanceled, dirtyEnded)
		require.NoError(t, err)
		dirtyBill := recordBill(t, c.a.world, observed.Bill{
			PSPID: pspUUID, CustomerID: dirtyCust, SubscriptionID: &dirtySub, Owner: observed.OwnerNMISchedule, Kind: "renewal",
			SourceKind: observed.SourceHistory, SourceKey: "txn-dirty-pre-end", ProviderReference: "nmi-dirty-1", Currency: "USD", Total: 23_000_000,
			PeriodStart: dirtyChargeAt, PeriodEnd: dirtyChargeAt.Add(30 * claimDay), DueAt: dirtyChargeAt,
			Lines: []observed.Line{{PriceID: &priceID, ProductID: &productID, Description: "Plan", Quantity: ptr(1), UnitAmount: 23_000_000, Amount: 23_000_000, BillingIntervalHours: ptr(720)}},
			Payment: &gen.BillingPayment{CustomerID: dirtyCust, SubscriptionID: &dirtySub, Rail: new(string(models.RailNMI)), TransactionID: "txn-dirty-pre-end",
				Amount: 23_000_000, Currency: "USD", OccurredAt: dirtyChargeAt},
			Settled: true, SettlementSource: "cash",
		}, now)

		ancientBill := recordBill(t, c.a.world, observed.Bill{
			PSPID: pspUUID, CustomerID: ancientCust, SubscriptionID: &ancientSub, Owner: observed.OwnerNMISchedule, Kind: "renewal",
			SourceKind: observed.SourceHistory, SourceKey: "txn-ancient-200d", ProviderReference: "nmi-ancient-1", Currency: "USD", Total: 23_000_000,
			PeriodStart: ancientChargeAt, PeriodEnd: ancientChargeAt.Add(30 * claimDay), DueAt: ancientChargeAt,
			Lines: []observed.Line{{PriceID: &priceID, ProductID: &productID, Description: "Plan", Quantity: ptr(1), UnitAmount: 23_000_000, Amount: 23_000_000, BillingIntervalHours: ptr(720)}},
			Payment: &gen.BillingPayment{CustomerID: ancientCust, SubscriptionID: &ancientSub, Rail: new(string(models.RailNMI)), TransactionID: "txn-ancient-200d",
				Amount: 23_000_000, Currency: "USD", OccurredAt: ancientChargeAt},
			Settled: true, SettlementSource: "cash",
		}, now)

		genuineBill := recordBill(t, c.a.world, observed.Bill{
			PSPID: pspUUID, CustomerID: genuineCust, SubscriptionID: &genuineSub, Owner: observed.OwnerNMISchedule, Kind: "renewal",
			SourceKind: observed.SourceHistory, SourceKey: "txn-genuine-5d", ProviderReference: "nmi-genuine-1", Currency: "USD", Total: 23_000_000,
			PeriodStart: genuineChargeAt, PeriodEnd: genuineChargeAt.Add(30 * claimDay), DueAt: genuineChargeAt,
			Lines: []observed.Line{{PriceID: &priceID, ProductID: &productID, Description: "Plan", Quantity: ptr(1), UnitAmount: 23_000_000, Amount: 23_000_000, BillingIntervalHours: ptr(720)}},
			Payment: &gen.BillingPayment{CustomerID: genuineCust, SubscriptionID: &genuineSub, Rail: new(string(models.RailNMI)), TransactionID: "txn-genuine-5d",
				Amount: 23_000_000, Currency: "USD", OccurredAt: genuineChargeAt},
			Settled: true, SettlementSource: "cash",
		}, now)

		rt := internalengine.Graph(c.a.engine).Runtime
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
			q := rt.DB.Gen(ctx)
			raiseSparseAfterCancel := func(subID, payID uuid.UUID) error {
				rawEv := map[string]any{
					"subscription_id": billing.SubscriptionID(subID).String(),
					"payment_id":      billing.PaymentID(payID).String(),
				}
				recommend.RefundChargeOffer(billing.PaymentID(payID), 0, billing.RefundChargedAfterCancel).Apply(rawEv)
				ev, err := json.Marshal(rawEv)
				if err != nil {
					return err
				}
				_, err = incidents.Raise(ctx, q, incidents.Incident{
					Merchant: mid.UUID(), PSP: &pspUUID, Type: incidents.PullChargeAfterCancel,
					Subject: "payment:" + payID.String(), Action: "Provider charged canceled subscription.", Evidence: ev,
				})
				return err
			}
			seedApprovedAttempt := func(custID, subID uuid.UUID, bill observed.Result, txID string, at time.Time) error {
				_, err := q.InsertPaymentAttempt(ctx, gen.InsertPaymentAttemptParams{
					ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: custID, PspID: pspUUID,
					Rail: string(models.RailNMI), Kind: "rebill", Owner: "nmi_schedule", CardEntry: "saved",
					Source: "provider_schedule", ObservedVia: "pull", Outcome: "approved",
					TransactionID: &txID, Amount: 23_000_000, Currency: ptr("USD"), AttemptedAt: at,
					SubscriptionID: &subID, PaymentID: &bill.Payment.ID, RenewalDueAt: &at, InvoiceID: &bill.Invoice.ID,
				})
				return err
			}
			if err := seedApprovedAttempt(dirtyCust, dirtySub, dirtyBill, "txn-dirty-pre-end", dirtyChargeAt); err != nil {
				return err
			}
			if err := seedApprovedAttempt(ancientCust, ancientSub, ancientBill, "txn-ancient-200d", ancientChargeAt); err != nil {
				return err
			}
			if err := seedApprovedAttempt(genuineCust, genuineSub, genuineBill, "txn-genuine-5d", genuineChargeAt); err != nil {
				return err
			}
			if err := raiseSparseAfterCancel(dirtySub, dirtyBill.Payment.ID); err != nil {
				return err
			}
			if err := raiseSparseAfterCancel(ancientSub, ancientBill.Payment.ID); err != nil {
				return err
			}
			if err := raiseSparseAfterCancel(genuineSub, genuineBill.Payment.ID); err != nil {
				return err
			}
			raiseUnresolved := func(txnID string, subID billing.SubscriptionID) error {
				ev, err := json.Marshal(map[string]any{
					"transaction_id":  txnID,
					"subscription_id": subID.String(),
					"error":           observed.ReasonScheduleVersionUnproven,
				})
				if err != nil {
					return err
				}
				_, err = incidents.Raise(ctx, q, incidents.Incident{
					Merchant: mid.UUID(), PSP: &pspUUID, Type: incidents.PullBillUnresolved,
					Subject: "receipt:" + txnID, Action: "Resolve the accepted provider bill or cycle evidence, then replay this observation.", Evidence: ev,
				})
				return err
			}
			if err := raiseUnresolved("pre-unresolved-paused", pausedSub); err != nil {
				return err
			}
			if err := raiseUnresolved("pre-unresolved-gone", goneSub); err != nil {
				return err
			}
			return raiseUnresolved("pre-unresolved-live", liveUnprovenSub)
		}))

		require.Len(t, incidentsOf(t, c.a.alpha, incidents.PullChargeAfterCancel, "", ""), 3)
		require.Len(t, incidentsOf(t, c.a.alpha, incidents.PullBillUnresolved, "", ""), 3)

		// Run openrails.hold_recheck under writes = readonly.
		runRegistered(t, fleet, "openrails.hold_recheck", 1)

		// Verify Part 1: still-billing duplicate and solo access.missing surfaced
		// immediately under readonly with ZERO local subscription mutations.
		dups := incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix, "")
		require.Len(t, dups, 1, "hold_recheck surfaces still-billing duplicate under writes = readonly")
		require.Equal(t, string(incidents.Critical), dups[0].Severity)
		require.Equal(t, stillBillingSubjectPrefix+newSub.UUID().String(), dups[0].Subject)
		dupItems, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), c.a.alpha, "ListIncidentItems", dups[0].ID, billing.IncidentItemListParams{IncludeCleared: true})
		require.NoError(t, err)
		require.Len(t, dupItems.Items, 1)
		dupLocal := dupItems.Items[0].Body["local"].(map[string]any)
		require.Equal(t, newSub.String(), dupLocal["subscription_id"])
		require.Equal(t, oldSub.String(), dupLocal["kept_subscription_id"])

		missing := incidentsOf(t, c.a.alpha, incidents.DriftStillBillingCanceled, stillBillingSubjectPrefix+soloSub.UUID().String(), "")
		require.Len(t, missing, 1, "hold_recheck surfaces solo drift.still_billing_canceled under writes = readonly")
		require.Equal(t, string(incidents.Critical), missing[0].Severity)
		missingItems, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), c.a.alpha, "ListIncidentItems", missing[0].ID, billing.IncidentItemListParams{IncludeCleared: true})
		require.NoError(t, err)
		require.Len(t, missingItems.Items, 1)
		soloLocal := missingItems.Items[0].Body["local"].(map[string]any)
		require.Equal(t, false, soloLocal["verification_queued"], "readonly observation must not queue psp_reads writes")

		// Zero local subscription mutations under writes = readonly.
		require.Equal(t, string(billing.SubscriptionEnded), c.stored(t, claimed{schedule: oldSched}).Status)
		require.Equal(t, string(billing.SubscriptionActive), c.stored(t, claimed{schedule: newSched}).Status)
		require.Equal(t, string(billing.SubscriptionEnded), c.stored(t, claimed{schedule: soloSched}).Status)
		require.False(t, customerEntitled(t, c, soloCust))
		require.Zero(t, c.count(t, "psp_reads", "subscription_id = $2", soloSub.UUID()))

		// Verify Part 2: false-alarm pull.charge.after_cancel incidents resolved,
		// genuine <180d incident stays open and enriched in place.
		afterCancel := incidentsOf(t, c.a.alpha, incidents.PullChargeAfterCancel, "", "")
		require.Len(t, afterCancel, 1, "dirty and >180d pull.charge.after_cancel false alarms resolve cleanly")
		require.Equal(t, "payment:"+genuineBill.Payment.ID.String(), afterCancel[0].Subject)
		ev := afterCancel[0].Evidence
		require.Equal(t, billing.CustomerID(genuineCust).String(), ev["customer_id"])
		require.Equal(t, "23000000", ev["amount"])
		require.Equal(t, "USD", ev["currency"])
		require.Equal(t, genuineChargeAt.Format(time.RFC3339), ev["charged_at"])
		require.Equal(t, genuineCancel.Format(time.RFC3339), ev["canceled_at"])
		require.Equal(t, "user", ev["end_reason"])
		require.Equal(t, "txn-genuine-5d", ev["transaction_id"])
		offers, ok := recommend.FromEvidence(ev)
		require.True(t, ok)
		require.Equal(t, recommend.ActionRefundCharge, offers.RecommendedAction)
		refundParams, ok := offers.Params(recommend.ActionRefundCharge)
		require.True(t, ok)
		require.Equal(t, billing.PaymentID(genuineBill.Payment.ID).String(), refundParams["refund_payment_id"])
		require.NotNil(t, afterCancel[0].Action)
		require.Contains(t, *afterCancel[0].Action, "23.00 USD")
		require.Contains(t, *afterCancel[0].Action, "Refund this charge")

		// Verify Part 3: stale pull.bill.unresolved on paused and held-RemoteGone
		// subscriptions resolved, while genuinely unproven live unpaused stays open.
		unresolved := incidentsOf(t, c.a.alpha, incidents.PullBillUnresolved, "", "")
		require.Len(t, unresolved, 1, "paused and held-RemoteGone pull.bill.unresolved resolve while live unproven stays open")
		require.Equal(t, "receipt:pre-unresolved-live", unresolved[0].Subject)

		// Second hold_recheck pass is a complete idempotent no-op.
		runRegistered(t, fleet, "openrails.hold_recheck", 1)
		require.Len(t, incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix, ""), 1)
		require.Len(t, incidentsOf(t, c.a.alpha, incidents.DriftStillBillingCanceled, stillBillingSubjectPrefix+soloSub.UUID().String(), ""), 1)
		require.Len(t, incidentsOf(t, c.a.alpha, incidents.PullChargeAfterCancel, "", ""), 1)
		require.Len(t, incidentsOf(t, c.a.alpha, incidents.PullBillUnresolved, "", ""), 1)
	})

	t.Run("OR-J15-S325/adopt-or-revive-and-cancel-and-refund-on-solo-still-billing-canceled-schedules", func(t *testing.T) {
		c := newClaimWorld(t)
		price19, _ := newMonthlyNMIPrices(t, c)
		psp := nmiPSPID(t, c)
		armDestructive(t, c.a, true)

		// Customer 1: solo locally ended schedule still billing at NMI with 2
		// post-cancel charges -> operator approves adopt_or_revive (Match PSP).
		custRevive := billing.CustomerID(uuid.New())
		vaultRevive := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		start1 := c.now.Add(-90 * claimDay)
		ended1 := c.now.Add(-60 * claimDay)
		schedRevive := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: vaultRevive, Plan: "monthly-19", Amount: "19.00", Months: 1,
			Created: start1, NextBilling: c.now.Add(20 * claimDay), Order: "solo-revive-" + vaultRevive,
		})
		reviveSales := []nmimock.Sale{
			c.p.core.AddScheduleSale(schedRevive, c.now.Add(-10*claimDay).AddDate(0, -1, 0)),
			c.p.core.AddScheduleSale(schedRevive, c.now.Add(-10*claimDay)),
		}

		// Customer 2: solo locally ended schedule deleted out-of-band at NMI
		// before operator approval -> adopt_or_revive must refuse 409 incident_facts_moved.
		custGone := billing.CustomerID(uuid.New())
		vaultGone := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "1881"})
		schedGone := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: vaultGone, Plan: "monthly-19", Amount: "19.00", Months: 1,
			Created: start1, NextBilling: c.now.Add(18 * claimDay), Order: "solo-gone-" + vaultGone,
		})
		c.p.core.AddScheduleSale(schedGone, c.now.Add(-12*claimDay))

		// Customer 3: solo locally ended schedule still billing at NMI with 2
		// post-cancel charges (~42d ago and 12d ago) -> operator approves
		// cancel_and_refund (Match Local) which refunds ONLY the 12d charge.
		custStop := billing.CustomerID(uuid.New())
		vaultStop := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "3003"})
		schedStop := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: vaultStop, Plan: "monthly-19", Amount: "19.00", Months: 1,
			Created: start1, NextBilling: c.now.Add(16 * claimDay), Order: "solo-stop-" + vaultStop,
		})
		stopSales := []nmimock.Sale{
			c.p.core.AddScheduleSale(schedStop, c.now.Add(-12*claimDay).AddDate(0, -1, 0)),
			c.p.core.AddScheduleSale(schedStop, c.now.Add(-12*claimDay)),
		}

		// Customer 4: solo locally ended schedule whose only post-cancel charge
		// was 40 days ago (within StillBillingActiveWindow 60d, outside
		// IncidentRefundWindow 31d) -> blast_radius keeps TotalBilled=$19,
		// RecommendedRefundAmount=$0, and cancel_and_refund is omitted.
		custStale := billing.CustomerID(uuid.New())
		vaultStale := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4004"})
		schedStale := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: vaultStale, Plan: "monthly-19", Amount: "19.00", Months: 1,
			Created: start1, NextBilling: c.now.Add(14 * claimDay), Order: "solo-stale-" + vaultStale,
		})
		staleSales := []nmimock.Sale{
			c.p.core.AddScheduleSale(schedStale, c.now.Add(-40*claimDay)),
		}

		res := c.post(t, billing.DeclaredBilling{
			Customers: []billing.DeclaredCustomer{
				{Customer: custRevive},
				{Customer: custGone},
				{Customer: custStop},
				{Customer: custStale},
			},
			PaymentMethods: []billing.DeclaredPaymentMethod{
				{SourceID: "pm-revive", Customer: custRevive, Rail: "nmi", RailCustomerRef: vaultRevive},
				{SourceID: "pm-gone", Customer: custGone, Rail: "nmi", RailCustomerRef: vaultGone},
				{SourceID: "pm-stop", Customer: custStop, Rail: "nmi", RailCustomerRef: vaultStop},
				{SourceID: "pm-stale", Customer: custStale, Rail: "nmi", RailCustomerRef: vaultStale},
			},
			Subscriptions: []billing.DeclaredSubscription{
				{SourceID: "solo-revive", Customer: custRevive, Price: price19, Rail: "nmi", RailSubscriptionID: schedRevive, StartedAt: &start1, End: &billing.DeclaredEnd{At: ended1}},
				{SourceID: "solo-gone", Customer: custGone, Price: price19, Rail: "nmi", RailSubscriptionID: schedGone, StartedAt: &start1, End: &billing.DeclaredEnd{At: ended1}},
				{SourceID: "solo-stop", Customer: custStop, Price: price19, Rail: "nmi", RailSubscriptionID: schedStop, StartedAt: &start1, End: &billing.DeclaredEnd{At: ended1}},
				{SourceID: "solo-stale", Customer: custStale, Price: price19, Rail: "nmi", RailSubscriptionID: schedStale, StartedAt: &start1, End: &billing.DeclaredEnd{At: ended1}},
			},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.False(t, customerEntitled(t, c, custRevive))
		require.False(t, customerEntitled(t, c, custGone))
		require.False(t, customerEntitled(t, c, custStop))
		require.False(t, customerEntitled(t, c, custStale))

		fleet := quietFleet(t, c.a.world)
		_, err := fleet.Insert(t.Context(), jobargs.PSPHistoryArgs{MerchantID: c.a.alpha.MerchantID().UUID(), PSPID: psp.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.psp_history", "openrails.customer_converge", "openrails.psp_reads")
		settle(t, fleet, "openrails.psp_reads", "openrails.customer_converge")

		subRevive := subIDBySchedule(t, c, schedRevive)
		subGone := subIDBySchedule(t, c, schedGone)
		subStop := subIDBySchedule(t, c, schedStop)
		subStale := subIDBySchedule(t, c, schedStale)

		// Verify drift.* prefix query returns all 4 drift.still_billing_canceled incidents.
		allDrift, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), c.a.alpha, "ListIncidents", billing.IncidentListParams{Type: "drift.*"})
		require.NoError(t, err)
		require.Len(t, allDrift.Items, 4)

		reviveInc := incidentsOf(t, c.a.alpha, incidents.DriftStillBillingCanceled, stillBillingSubjectPrefix+subRevive.UUID().String(), "")
		goneInc := incidentsOf(t, c.a.alpha, incidents.DriftStillBillingCanceled, stillBillingSubjectPrefix+subGone.UUID().String(), "")
		stopInc := incidentsOf(t, c.a.alpha, incidents.DriftStillBillingCanceled, stillBillingSubjectPrefix+subStop.UUID().String(), "")
		staleInc := incidentsOf(t, c.a.alpha, incidents.DriftStillBillingCanceled, stillBillingSubjectPrefix+subStale.UUID().String(), "")
		require.Len(t, reviveInc, 1)
		require.Len(t, goneInc, 1)
		require.Len(t, stopInc, 1)
		require.Len(t, staleInc, 1)

		// Inspect upfront blast_radius, provider_schedule, local_subscription, and symmetric actions.
		reviveItems, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), c.a.alpha, "ListIncidentItems", reviveInc[0].ID, billing.IncidentItemListParams{})
		require.NoError(t, err)
		require.Len(t, reviveItems.Items, 1)
		require.Equal(t, []string{
			string(incidents.ActionAdoptOrRevive),
			string(incidents.ActionCancelProviderSchedule),
			string(incidents.ActionCancelAndRefund),
		}, reviveItems.Items[0].Actions)
		reviveLocal := reviveItems.Items[0].Body["local"].(map[string]any)
		require.Equal(t, "still_billing_canceled_solo", reviveLocal["drift_class"])
		require.Equal(t, "adopt_or_revive", reviveLocal["recommended_action"])
		psEv := reviveLocal["provider_schedule"].(map[string]any)
		require.Equal(t, "active", psEv["status"])
		require.Equal(t, schedRevive, psEv["rail_subscription_id"])
		lsEv := reviveLocal["local_subscription"].(map[string]any)
		require.Equal(t, subRevive.String(), lsEv["subscription_id"])
		require.Equal(t, "ended", lsEv["status"])
		blast := reviveLocal["blast_radius"].(map[string]any)
		require.Equal(t, "USD", blast["currency"])
		require.EqualValues(t, 38_000_000, blast["total_billed"], "total_billed still reflects full historical impact")
		require.EqualValues(t, 19_000_000, blast["recommended_refund_amount"], "only the single newest charge within 31d is targeted for refund")
		reviveCharges := blast["refundable_charges"].([]any)
		require.Len(t, reviveCharges, 2)
		require.Equal(t, true, reviveCharges[0].(map[string]any)["refundable"])
		require.Equal(t, false, reviveCharges[1].(map[string]any)["refundable"], "charge older than 31d is not refundable")

		// 1. Approve adopt_or_revive on Customer 1: revives local subscription,
		// restores access via RecomputeCustomerAccess, leaves NMI schedule & charges intact,
		// and resolves drift.still_billing_canceled.
		actRevive, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, c.a), "ActOnIncident",
			reviveInc[0].ID, incidents.ActionAdoptOrRevive,
			billing.IncidentActionParams{Items: []string{reviveItems.Items[0].Key}, Reason: "member wants active subscription"})
		require.NoError(t, err)
		require.Len(t, actRevive.Done, 1)
		require.Equal(t, billing.IncidentActionCompleted, actRevive.Done[0].Outcome)
		require.Equal(t, "revived", actRevive.Done[0].Execution["action"])
		require.Equal(t, true, actRevive.Done[0].Execution["access_recomputed"])

		revivedRow := c.stored(t, claimed{schedule: schedRevive})
		require.Equal(t, string(billing.SubscriptionActive), revivedRow.Status)
		require.Empty(t, revivedRow.EndReason)
		require.Nil(t, revivedRow.Ended)
		require.True(t, customerEntitled(t, c, custRevive), "RecomputeCustomerAccess restores active entitlement immediately")
		require.True(t, c.p.core.ScheduleLive(schedRevive))
		require.Equal(t, []int64{0, 0}, refundedCents(c.p.core, reviveSales), "adopt_or_revive issues zero refunds")
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.DriftStillBillingCanceled, stillBillingSubjectPrefix+subRevive.UUID().String(), ""))
		_, err = fleet.Insert(t.Context(), jobargs.CustomerConvergeArgs{MerchantID: c.a.alpha.MerchantID().UUID(), CustomerID: custRevive.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.customer_converge")
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.DriftStillBillingCanceled, stillBillingSubjectPrefix+subRevive.UUID().String(), ""))

		// 2. Delete Customer 2's schedule at NMI out-of-band: adopt_or_revive
		// must refuse with 409 incident_facts_moved and leave subscription ended with no access.
		c.p.core.DeleteSchedule(schedGone)
		_, err = invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, c.a), "ActOnIncident",
			goneInc[0].ID, incidents.ActionAdoptOrRevive,
			billing.IncidentActionParams{Reason: "try reviving deleted schedule"})
		requireCode(t, err, billing.CodeIncidentFactsMoved)
		require.Equal(t, string(billing.SubscriptionEnded), c.stored(t, claimed{schedule: schedGone}).Status)
		require.False(t, customerEntitled(t, c, custGone))

		// 3. Approve cancel_and_refund on Customer 3: deletes NMI schedule AND
		// refunds ONLY the newest post-cancel charge (leaving the ~42d-old
		// charge untouched), resolving drift.still_billing_canceled.
		actStop, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, c.a), "ActOnIncident",
			stopInc[0].ID, incidents.ActionCancelAndRefund,
			billing.IncidentActionParams{Reason: "stop still-billing schedule and refund latest post-cancel charge"})
		require.NoError(t, err)
		require.Len(t, actStop.Done, 1)
		require.Equal(t, billing.IncidentActionQueued, actStop.Done[0].Outcome)
		require.Equal(t, "queued", actStop.Done[0].Execution["provider_cancel"])
		require.Len(t, actStop.Done[0].Execution["refunds"].([]any), 1, "only the newest charge within 31d is refunded")

		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			return !c.p.core.ScheduleLive(schedStop) && slicesEqual(refundedCents(c.p.core, stopSales), []int64{0, 1900})
		}, time.Minute, 200*time.Millisecond, "NMI deletes solo schedule and refunds only the newest post-cancel charge")
		settleOperations(t, fleet)
		settle(t, fleet, "openrails.customer_converge")
		require.Equal(t, []int64{0, 1900}, refundedCents(c.p.core, stopSales), "the 42-day-old charge must never be refunded")
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.DriftStillBillingCanceled, stillBillingSubjectPrefix+subStop.UUID().String(), ""))
		require.Equal(t, string(billing.SubscriptionEnded), c.stored(t, claimed{schedule: schedStop}).Status)

		// 4. Customer 4 (40-day-old charge only): >31d charge is NOT refundable,
		// so cancel_and_refund is omitted while blast_radius keeps total_billed=$19.
		staleItems, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), c.a.alpha, "ListIncidentItems", staleInc[0].ID, billing.IncidentItemListParams{})
		require.NoError(t, err)
		require.Len(t, staleItems.Items, 1)
		require.Equal(t, []string{
			string(incidents.ActionAdoptOrRevive),
			string(incidents.ActionCancelProviderSchedule),
		}, staleItems.Items[0].Actions, "cancel_and_refund must be omitted when no charge falls within 31d")
		staleLocal := staleItems.Items[0].Body["local"].(map[string]any)
		staleBlast := staleLocal["blast_radius"].(map[string]any)
		require.EqualValues(t, 19_000_000, staleBlast["total_billed"])
		require.EqualValues(t, 0, staleBlast["recommended_refund_amount"])
		staleCharges := staleBlast["refundable_charges"].([]any)
		require.Len(t, staleCharges, 1)
		require.Equal(t, false, staleCharges[0].(map[string]any)["refundable"])
		require.Equal(t, []int64{0}, refundedCents(c.p.core, staleSales), "40-day-old charge is untouched")
	})

	t.Run("OR-J15-S326/winner-flip-clears-prior-still-billing-duplicate-incident", func(t *testing.T) {
		c := newClaimWorld(t)
		price19, price23 := newMonthlyNMIPrices(t, c)
		psp := nmiPSPID(t, c)
		mid := c.a.alpha.MerchantID()

		cust := billing.CustomerID(uuid.New())
		vaultOld := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"})
		vaultNew := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "2222"})
		oldStart := c.now.Add(-90 * claimDay)
		oldEnded := c.now.Add(-60 * claimDay)
		newStart := c.now.Add(-45 * claimDay)

		oldSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: vaultOld, Plan: "monthly-19", Amount: "19.00", Months: 1,
			Created: oldStart, NextBilling: c.now.Add(15 * claimDay), Order: "flip-old-" + vaultOld,
		})
		newSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: vaultNew, Plan: "monthly-23", Amount: "23.00", Months: 1,
			Created: newStart, NextBilling: c.now.Add(20 * claimDay), Order: "flip-new-" + vaultNew,
		})

		res := c.post(t, billing.DeclaredBilling{
			Customers: []billing.DeclaredCustomer{{Customer: cust}},
			PaymentMethods: []billing.DeclaredPaymentMethod{
				{SourceID: "pm-flip-old", Customer: cust, Rail: "nmi", RailCustomerRef: vaultOld},
				{SourceID: "pm-flip-new", Customer: cust, Rail: "nmi", RailCustomerRef: vaultNew},
			},
			Subscriptions: []billing.DeclaredSubscription{
				{SourceID: "flip-old", Customer: cust, Price: price19, Rail: "nmi", RailSubscriptionID: oldSched, StartedAt: &oldStart, End: &billing.DeclaredEnd{At: oldEnded}},
				{SourceID: "flip-new", Customer: cust, Price: price23, Rail: "nmi", RailSubscriptionID: newSched, StartedAt: &newStart},
			},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		oldSub := subIDBySchedule(t, c, oldSched)
		newSub := subIDBySchedule(t, c, newSched)

		// Pass 1: both schedules are live at NMI with zero observed charges yet.
		// Lower recurring rate ($19 < $23) picks oldSub, raising still_billing_canceled:<newSub>.
		require.NoError(t, c.p.persist(t.Context()))
		verifier := worldVerifier(c.a.world)
		drainReads(t, verifier, mid, psp.UUID())
		fleet := quietFleet(t, c.a.world)
		_, err := fleet.Insert(t.Context(), jobargs.CustomerConvergeArgs{MerchantID: mid.UUID(), CustomerID: cust.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.customer_converge")

		pass1 := incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix, "")
		require.Len(t, pass1, 1)
		require.Equal(t, stillBillingSubjectPrefix+newSub.UUID().String(), pass1[0].Subject)

		// Pass 2: a recent settled charge lands on newSched while oldSched remains dead.
		// Winner flips to newSub (HasRecentCharge = true), raising still_billing_canceled:<oldSub>
		// with the same symmetric duplicate item key; the prior incident must auto-clear.
		p23Obj, err := invoke[*billing.Price](t.Context(), c.a.alpha, "GetPrice", price23)
		require.NoError(t, err)
		productID := p23Obj.ProductID.UUID()
		var priceID uuid.UUID
		require.NoError(t, c.a.pool.QueryRow(t.Context(),
			"SELECT id FROM "+pgx.Identifier{c.a.schema, "prices"}.Sanitize()+" WHERE merchant_id = $1 AND key = $2",
			mid.UUID(), p23Obj.Key).Scan(&priceID))
		chargeAt := c.now.Add(-5 * claimDay)
		newSubUUID := newSub.UUID()
		flipBill := recordBill(t, c.a.world, observed.Bill{
			PSPID: psp.UUID(), CustomerID: cust.UUID(), SubscriptionID: &newSubUUID, Owner: observed.OwnerNMISchedule, Kind: "renewal",
			SourceKind: observed.SourceHistory, SourceKey: "txn-flip-new-5d", ProviderReference: newSched, Currency: "USD", Total: 23_000_000,
			PeriodStart: chargeAt, PeriodEnd: chargeAt.Add(30 * claimDay), DueAt: chargeAt,
			Lines: []observed.Line{{PriceID: &priceID, ProductID: &productID, Description: "Plan", Quantity: ptr(1), UnitAmount: 23_000_000, Amount: 23_000_000, BillingIntervalHours: ptr(720)}},
			Payment: &gen.BillingPayment{CustomerID: cust.UUID(), SubscriptionID: &newSubUUID, Rail: new(string(models.RailNMI)), TransactionID: "txn-flip-new-5d",
				Amount: 23_000_000, Currency: "USD", OccurredAt: chargeAt},
			Settled: true, SettlementSource: "cash",
		}, c.now)
		rt := internalengine.Graph(c.a.engine).Runtime
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
			txID := "txn-flip-new-5d"
			_, err := rt.DB.Gen(ctx).InsertPaymentAttempt(ctx, gen.InsertPaymentAttemptParams{
				ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: cust.UUID(), PspID: psp.UUID(),
				Rail: string(models.RailNMI), Kind: "rebill", Owner: "nmi_schedule", CardEntry: "saved",
				Source: "provider_schedule", ObservedVia: "pull", Outcome: "approved",
				TransactionID: &txID, Amount: 23_000_000, Currency: ptr("USD"), AttemptedAt: chargeAt,
				SubscriptionID: &newSubUUID, PaymentID: &flipBill.Payment.ID, RenewalDueAt: &chargeAt, InvoiceID: &flipBill.Invoice.ID,
			})
			return err
		}))
		_, err = fleet.Insert(t.Context(), jobargs.CustomerConvergeArgs{MerchantID: mid.UUID(), CustomerID: cust.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.customer_converge")

		pass2 := incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix, "")
		require.Len(t, pass2, 1, "winner flip must auto-clear the prior swapped duplicate incident")
		require.Equal(t, stillBillingSubjectPrefix+oldSub.UUID().String(), pass2[0].Subject)

		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), c.a.alpha, "ListIncidentItems", pass2[0].ID, billing.IncidentItemListParams{})
		require.NoError(t, err)
		require.Len(t, items.Items, 1)
		local := items.Items[0].Body["local"].(map[string]any)
		require.Equal(t, oldSub.String(), local["subscription_id"])
		require.Equal(t, newSub.String(), local["kept_subscription_id"])
		require.Equal(t, "cancel_provider_schedule", local["recommended_action"])

		// Prior incident must be resolved, not left open as a swapped twin.
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix+newSub.UUID().String(), ""))
	})

	t.Run("OR-J15-S327/staged-nmi-catchup-preserves-start-date-card-brand-and-idempotent-drift", func(t *testing.T) {
		c := newClaimWorld(t)
		price19, _ := newMonthlyNMIPrices(t, c)
		psp := nmiPSPID(t, c)
		mid := c.a.alpha.MerchantID()
		pspUUID := psp.UUID()

		// Stage 1: Import:
		//  - Customer 1 with a delayed-start active NMI subscription whose
		//    NMI start_date is 25 days in the future (+ delayed_condition=active)
		//    while its real historical started_at is ~5 days ago.
		//  - Customer 2 whose local subscription is active while its NMI
		//    schedule is absent (unheld at NMI).
		//  - An unlinked active NMI schedule on a vault with no local customer.
		delayedCust := billing.CustomerID(uuid.New())
		delayedVault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		delayedNext := c.now.Add(25 * claimDay).UTC().Truncate(24 * time.Hour)
		delayedStart := delayedNext.AddDate(0, -1, 0)
		delayedSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: delayedVault, Plan: "monthly-19", Amount: "19.00", Months: 1,
			Created: delayedNext, NextBilling: delayedNext, Order: "staged-delayed-" + delayedVault,
		})

		absentCust := billing.CustomerID(uuid.New())
		absentStart := c.now.Add(-40 * claimDay)
		absentSched := "rsub-staged-absent-1"

		unlinkedVault := c.p.core.AddVault(nmimock.Card{Brand: "mastercard", Last4: "8888"})
		unlinkedSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: unlinkedVault, Plan: "monthly-19", Amount: "19.00", Months: 1,
			Created: c.now.Add(-35 * claimDay), NextBilling: c.now.Add(20 * claimDay), Order: "staged-unlinked-" + unlinkedVault,
		})

		res := c.post(t, billing.DeclaredBilling{
			Customers: []billing.DeclaredCustomer{
				{Customer: delayedCust},
				{Customer: absentCust},
			},
			PaymentMethods: []billing.DeclaredPaymentMethod{
				{SourceID: "pm-staged-delayed", Customer: delayedCust, Rail: "nmi", RailCustomerRef: delayedVault},
			},
			Subscriptions: []billing.DeclaredSubscription{
				{
					SourceID: "staged-delayed", Customer: delayedCust, Price: price19,
					Rail: "nmi", RailSubscriptionID: delayedSched, StartedAt: &delayedStart,
				},
				{
					SourceID: "staged-absent", Customer: absentCust, Price: price19,
					Rail: "nmi", RailSubscriptionID: absentSched, StartedAt: &absentStart,
				},
			},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		assertWorldInvariants(t, c.a.world)

		delayedSub := subIDBySchedule(t, c, delayedSched)
		absentSub := subIDBySchedule(t, c, absentSched)

		// Stage 2: Run roster/reads + customer & merchant-wide drift converge.
		require.NoError(t, c.p.persist(t.Context()))
		verifier := worldVerifier(c.a.world)
		drainReads(t, verifier, mid, pspUUID)

		fleet := quietFleet(t, c.a.world)
		// The roster queues subscription convergence separately from customer convergence.
		settle(t, fleet, kindConverge)
		require.Len(t, incidentsOf(t, c.a.alpha, incidents.OrphanUnplaced,
			"customer.unlinked:"+pspUUID.String()+":"+unlinkedVault, billing.IncidentOpen), 1)

		convergeCustomers := func() {
			t.Helper()
			_, err := fleet.Insert(t.Context(), jobargs.CustomerConvergeArgs{MerchantID: mid.UUID(), CustomerID: delayedCust.UUID()}, nil)
			require.NoError(t, err)
			_, err = fleet.Insert(t.Context(), jobargs.CustomerConvergeArgs{MerchantID: mid.UUID(), CustomerID: absentCust.UUID()}, nil)
			require.NoError(t, err)
			settle(t, fleet, "openrails.customer_converge")
		}
		rt := internalengine.Graph(c.a.engine).Runtime
		observeDrift := func() {
			t.Helper()
			require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
				_, err := converge.NewConvergeEngine(rt.DB, c.a.clock).ObserveStillBilling(ctx, mid)
				return err
			}))
		}
		convergeCustomers()
		observeDrift()

		// Delayed-start subscription keeps its real historical started_at,
		// settles current_period_ends_at to next_billing_date, and clears psp_reads.
		delayedRow := c.stored(t, claimed{schedule: delayedSched})
		require.Equal(t, string(billing.SubscriptionActive), delayedRow.Status)
		require.NotNil(t, delayedRow.Started)
		sameInstant(t, delayedStart, *delayedRow.Started)
		require.NotNil(t, delayedRow.PeriodEnd)
		sameInstant(t, delayedNext, *delayedRow.PeriodEnd)
		require.Zero(t, c.count(t, "psp_reads", "subscription_id = $2", delayedSub.UUID()), "delayed-start schedule clears psp_reads")

		var mirroredStart *time.Time
		require.NoError(t, c.a.pool.QueryRow(t.Context(),
			"SELECT started_at FROM "+pgx.Identifier{c.a.schema, "provider_schedules"}.Sanitize()+
				" WHERE merchant_id = $1 AND psp_id = $2 AND rail_subscription_id = $3",
			mid.UUID(), pspUUID, delayedSched).Scan(&mirroredStart))
		require.Nil(t, mirroredStart, "future NMI start_date must not populate provider_schedules.started_at")

		// drift.provider_ended and drift.unlinked_schedule are surfaced cleanly.
		providerEnded := incidentsOf(t, c.a.alpha, incidents.DriftProviderEnded, "subscription:"+absentSub.UUID().String(), "")
		require.Len(t, providerEnded, 1, "locally active subscription absent at NMI surfaces drift.provider_ended")
		require.Equal(t, string(billing.SubscriptionActive), c.stored(t, claimed{schedule: absentSched}).Status)

		unlinked := incidentsOf(t, c.a.alpha, incidents.DriftUnlinkedSchedule, unlinkedSched, "")
		require.Len(t, unlinked, 1, "unlinked live NMI schedule surfaces drift.unlinked_schedule")
		assertWorldInvariants(t, c.a.world)

		// Stage 3: Add a recent settled NMI renewal charge (Visa 4242) + refund,
		// run history, the daily read + converge, and verify card_brand, refund
		// linking, and 100% idempotency on a second converge pass. The history
		// may have begun in the background already: NMI dates the charge now,
		// after it began, so the daily read is the one that finds it then.
		chargeAt := c.a.clock.Now()
		sale := c.p.core.AddScheduleSale(delayedSched, chargeAt)
		c.p.core.Settle(sale.TransactionID)
		refundTxnID := c.p.core.Refund(sale.TransactionID, 1900)
		c.a.clock.Advance(2 * time.Second)
		require.NoError(t, c.p.persist(t.Context()))

		readHistory(t, verifier, mid, pspUUID)
		runRegistered(t, fleet, "openrails.psp_transactions", 1)
		convergeCustomers()
		observeDrift()

		paymentsTable := pgx.Identifier{c.a.schema, "payments"}.Sanitize()
		var chargePayID uuid.UUID
		var chargeBrand, chargeLast4 *string
		var chargeSubID *uuid.UUID
		require.NoError(t, c.a.pool.QueryRow(t.Context(),
			"SELECT id, card_brand, card_last4, subscription_id FROM "+paymentsTable+
				" WHERE merchant_id = $1 AND transaction_id = $2",
			mid.UUID(), sale.TransactionID).Scan(&chargePayID, &chargeBrand, &chargeLast4, &chargeSubID))
		require.Equal(t, "visa", models.DerefStr(chargeBrand), "billing.payments.card_brand populated from NMI transaction")
		require.Equal(t, "4242", models.DerefStr(chargeLast4))
		require.NotNil(t, chargeSubID)
		require.Equal(t, delayedSub.UUID(), *chargeSubID)

		var revKind, revStatus, revBrand, revLast4 *string
		var refundedPayID *uuid.UUID
		require.NoError(t, c.a.pool.QueryRow(t.Context(),
			"SELECT reversal_kind, status, refunded_payment_id, card_brand, card_last4 FROM "+paymentsTable+
				" WHERE merchant_id = $1 AND transaction_id = $2",
			mid.UUID(), refundTxnID).Scan(&revKind, &revStatus, &refundedPayID, &revBrand, &revLast4))
		require.Equal(t, "refund", models.DerefStr(revKind))
		require.Equal(t, "succeeded", models.DerefStr(revStatus))
		require.NotNil(t, refundedPayID)
		require.Equal(t, chargePayID, *refundedPayID, "refund row links to its original renewal charge")
		require.Equal(t, "visa", models.DerefStr(revBrand))
		require.Equal(t, "4242", models.DerefStr(revLast4))

		// Delayed-start started_at remains untouched after history backfill.
		delayedAfter := c.stored(t, claimed{schedule: delayedSched})
		require.NotNil(t, delayedAfter.Started)
		sameInstant(t, delayedStart, *delayedAfter.Started)

		// Second converge pass is 100% idempotent: zero new incidents, zero
		// duplicate open incident items, and all world invariants hold.
		snapshotOpenIncidents := func() map[billing.IncidentID]string {
			t.Helper()
			page, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), c.a.alpha, "ListIncidents", billing.IncidentListParams{Status: billing.IncidentOpen})
			require.NoError(t, err)
			out := make(map[billing.IncidentID]string, len(page.Items))
			for _, inc := range page.Items {
				out[inc.ID] = inc.Type + ":" + inc.Subject
			}
			return out
		}
		openBefore := snapshotOpenIncidents()
		convergeCustomers()
		observeDrift()
		openAfter := snapshotOpenIncidents()
		require.Equal(t, openBefore, openAfter, "second converge pass must be 100% idempotent")
		require.Len(t, incidentsOf(t, c.a.alpha, incidents.DriftProviderEnded, "subscription:"+absentSub.UUID().String(), ""), 1)
		require.Len(t, incidentsOf(t, c.a.alpha, incidents.DriftUnlinkedSchedule, unlinkedSched, ""), 1)
		assertWorldInvariants(t, c.a.world)
	})

	t.Run("OR-J15-S339/a-provider-ended-subscription-whose-period-was-refunded-is-no-freeloader", func(t *testing.T) {
		c := newClaimWorld(t)
		mid := c.a.alpha.MerchantID()
		sold := c.now.Add(-2 * claimDay).Truncate(time.Second)
		m := c.schedule(t, sold.Add(-7*claimDay), sold.Add(7*claimDay))
		sale := c.p.core.AddScheduleSale(m.schedule, sold)
		c.p.core.Settle(sale.TransactionID)
		c.p.core.Refund(sale.TransactionID, 1000)
		res := c.post(t, billing.DeclaredBilling{
			Customers:     []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.NoError(t, c.p.persist(t.Context()))
		psp := pspIDOf(t, c.a.alpha, "nmi").UUID()
		verifier := worldVerifier(c.a.world)
		drainReads(t, verifier, mid, psp)
		readHistory(t, verifier, mid, psp)
		fleet := quietFleet(t, c.a.world)
		runRegistered(t, fleet, "openrails.psp_transactions", 1)

		// The full refund revoked the paid period's access; the membership
		// keeps renewing.
		sub := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionActive, sub.Status)
		require.Equal(t, 1, c.count(t, "payments", "subscription_id = $2 AND reversal_kind IS NULL AND access_revoked_at IS NOT NULL", sub.ID.UUID()))
		require.False(t, customerEntitled(t, c, m.customer))

		// NMI no longer holds the schedule: the next read finds it absent.
		c.p.core.ForgetSchedule(m.schedule)
		require.NoError(t, c.p.persist(t.Context()))
		rt := internalengine.Graph(c.a.engine).Runtime
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
			err := reconcile.QueuePSPReads(ctx, rt.DB, mid.UUID(), reconcile.PSPReadRequested, []uuid.UUID{sub.ID.UUID()}, c.a.clock.Now())
			if errors.Is(err, db.ErrNoRiverProducer) {
				return nil
			}
			return err
		}))
		drainReads(t, verifier, mid, psp)
		_, err := fleet.Insert(t.Context(), jobargs.CustomerConvergeArgs{MerchantID: mid.UUID(), CustomerID: m.customer.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.customer_converge")

		ended := incidentsOf(t, c.a.alpha, incidents.DriftProviderEnded, "subscription:"+sub.ID.UUID().String(), "")
		require.Len(t, ended, 1, "the locally live subscription NMI no longer holds is provider-ended drift")
		var hasAccess string
		require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT evidence->'local'->>'has_active_access' FROM "+pgx.Identifier{c.a.schema, "incidents"}.Sanitize()+
			" WHERE merchant_id = $1 AND id = $2", mid.UUID(), ended[0].ID.UUID()).Scan(&hasAccess))
		require.Equal(t, "false", hasAccess, "drift reads access as Check does: a refund-revoked period is no freeloader")
	})
}
