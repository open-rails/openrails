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
		found := incidentsOf(t, c.a.alpha, incidents.BillingDuplicate, stillBillingSubjectPrefix, "")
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
		rec := local["recommendation"].(map[string]any)
		require.Equal(t, "cancel_and_refund", rec["action"])
		recParams := rec["params"].(map[string]any)
		require.Equal(t, newSub.String(), recParams["subscription_id"])
		require.Equal(t, oldSub.String(), recParams["kept_subscription_id"])
		require.Equal(t, "latest", recParams["refund_scope"])
		require.NotEmpty(t, recParams["refund_payment_id"])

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
		require.Empty(t, oldRow.CancelType)
		require.Nil(t, oldRow.Ended)
		require.True(t, customerEntitled(t, c, customer), "customer keeps active membership access through revived $19 schedule")

		newRow := c.stored(t, claimed{schedule: newSched})
		require.Equal(t, string(billing.SubscriptionCanceled), newRow.Status)
		require.Equal(t, "merchant", newRow.CancelType)

		// Incident auto-resolved and stays resolved on re-converge.
		eventually(t, func() bool {
			return len(incidentsOf(t, c.a.alpha, incidents.BillingDuplicate, stillBillingSubjectPrefix, "")) == 0
		}, time.Minute, 200*time.Millisecond, "incident auto-resolves once cancel + refund succeed")
		_, err = fleet.Insert(t.Context(), jobargs.CustomerConvergeArgs{MerchantID: c.a.alpha.MerchantID().UUID(), CustomerID: customer.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.customer_converge")
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.BillingDuplicate, stillBillingSubjectPrefix, ""))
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

		found := incidentsOf(t, c.a.alpha, incidents.BillingDuplicate, stillBillingSubjectPrefix, "")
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
			return len(incidentsOf(t, c.a.alpha, incidents.BillingDuplicate, stillBillingSubjectPrefix, "")) == 0
		}, time.Minute, 200*time.Millisecond, "incident auto-resolves")
		// Re-converge must NOT re-open the incident once provider_cancel succeeded.
		_, err = fleet.Insert(t.Context(), jobargs.CustomerConvergeArgs{MerchantID: c.a.alpha.MerchantID().UUID(), CustomerID: customer.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.customer_converge")
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.BillingDuplicate, stillBillingSubjectPrefix, ""))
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

		// Customer A: verified against NMI, revived to active, access restored, no open access.missing incident.
		rowA := c.stored(t, claimed{schedule: schedA})
		require.Equal(t, string(billing.SubscriptionActive), rowA.Status, "live solo canceled/unknown schedule revives to active")
		require.Empty(t, rowA.CancelType)
		require.Nil(t, rowA.Ended)
		require.NotNil(t, rowA.Read)
		require.True(t, customerEntitled(t, c, custA), "revived solo customer receives active product access")

		subA := subIDBySchedule(t, c, schedA)
		subB := subIDBySchedule(t, c, schedB)
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.AccessMissing, stillBillingSubjectPrefix+subA.UUID().String(), ""))

		// Customer B: verified once (provider_read_at stamped, no psp_reads loop),
		// stays canceled, and surfaces critical access.missing with grant_access.
		rowB := c.stored(t, claimed{schedule: schedB})
		require.Equal(t, string(billing.SubscriptionCanceled), rowB.Status)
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
		recB := localB["recommendation"].(map[string]any)
		require.Equal(t, "grant_access", recB["action"])

		// Operator grants access via incident action -> access granted and incident resolves.
		_, err = invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, c.a), "ActOnIncident",
			missing[0].ID, incidents.ActionGrantAccess,
			billing.IncidentActionParams{Items: []string{missingItems.Items[0].Key}, Reason: "customer paid 10 days ago"})
		require.NoError(t, err)
		require.True(t, customerEntitled(t, c, custB))
		settle(t, fleet, "openrails.customer_converge")
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.AccessMissing, stillBillingSubjectPrefix+subB.UUID().String(), ""))
	})
}
