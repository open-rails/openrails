//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/jobargs"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/nmimock"
	nmirail "github.com/open-rails/openrails/internal/rails/nmi"
)

// duplicateSubscriptions is the billing.duplicate subject of subscriptions
// one account holds twice.
const duplicateSubscriptions = "subscription"

// dupWorld is a member NMI bills twice for one product: a schedule begun 30
// days ago, and a second on the same card begun 12 days ago, both in one
// book, both read live.
type dupWorld struct {
	*claimWorld
	fleet           *river.Client[pgx.Tx]
	psp             billing.PSPID
	kept            claimed
	second          string
	keptSales       []nmimock.Sale
	secondSales     []nmimock.Sale
	keptSub, dupSub billing.SubscriptionID
}

// dupSetup varies the second schedule: another product granting the
// member's entitlement, or another customer sharing the member's email.
type dupSetup struct {
	newSKU      bool
	otherRecord bool
}

func newDupWorld(t *testing.T) *dupWorld { return newDupWorldWith(t, dupSetup{}) }

func newDupWorldWith(t *testing.T, setup dupSetup) *dupWorld {
	t.Helper()
	c := newClaimWorld(t)
	start := c.now.Add(-30 * claimDay)
	kept := c.schedule(t, start, c.now.Add(5*claimDay))
	w := &dupWorld{claimWorld: c, kept: kept}
	for at := start; at.Before(c.now); at = at.Add(7 * claimDay) {
		w.keptSales = append(w.keptSales, c.p.core.AddScheduleSale(kept.schedule, at))
	}
	second := claimed{customer: kept.customer, vault: kept.vault}
	plan, amount, price := "weekly", "10.00", c.price
	if setup.newSKU {
		// A newer SKU of the same membership: its own product and plan. Two
		// recurring products granting one entitlement share a tier group.
		c.p.core.AddPlan(nmimock.Plan{ID: "weekly-v2", Name: "Weekly v2", Amount: "10.00", Days: 7})
		older, err := invoke[*billing.Price](t.Context(), c.a.alpha, "GetPrice", c.price)
		require.NoError(t, err)
		_, err = invoke[*billing.Product](t.Context(), c.a.alpha, "UpdateProduct", older.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("nmi-membership"), TierRank: catalog.Value(1)})
		require.NoError(t, err)
		product, err := invoke[*billing.Product](t.Context(), c.a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-membership-v2", DisplayName: "NMI membership v2",
			TierGroup: ptr("nmi-membership"), TierRank: 2, Entitlements: []string{"nmi:member"}})
		require.NoError(t, err)
		v2, err := invoke[*billing.Price](t.Context(), c.a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-weekly-v2", PSP: "nmi", PlanID: "weekly-v2", Currency: "USD"})
		require.NoError(t, err)
		plan, price = "weekly-v2", v2.ID
	}
	customers := []billing.DeclaredCustomer{{Customer: kept.customer}}
	if setup.otherRecord {
		// The member registered again under the same email.
		second = claimed{customer: billing.CustomerID(uuid.New()), vault: c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "1881"})}
		customers = []billing.DeclaredCustomer{{Customer: kept.customer, Contact: &billing.DeclaredContact{Email: "member@example.com"}},
			{Customer: second.customer, Contact: &billing.DeclaredContact{Email: "Member@Example.com"}}}
	}
	secondStart := c.now.Add(-12 * claimDay)
	w.second = c.p.core.AddSchedule(nmimock.Schedule{Vault: second.vault, Plan: plan, Amount: amount, Days: 7, Created: secondStart,
		NextBilling: c.now.Add(2 * claimDay), Order: "second-" + second.vault})
	second.schedule = w.second
	w.secondSales = []nmimock.Sale{c.p.core.AddScheduleSale(w.second, secondStart), c.p.core.AddScheduleSale(w.second, secondStart.Add(7*claimDay))}
	row := c.subscription(second, "legacy-second", nil)
	row.Price = price
	res := c.post(t, billing.DeclaredBilling{Customers: customers, Subscriptions: []billing.DeclaredSubscription{c.subscription(kept, "legacy-kept", nil), row}})
	require.Empty(t, res.Blocked, "%v", res.Reasons)
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), c.a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.Len(t, psps.Items, 1)
	w.psp = psps.Items[0].ID
	w.fleet = quietFleet(t, c.a.world)
	w.read(t, kept.schedule, w.second)
	w.keptSub, w.dupSub = w.subscriptionOf(t, kept.schedule), w.subscriptionOf(t, w.second)
	return w
}

// read runs the queued reads of the schedules to their end, and what they
// queued after them: the PSP's history and its customers' converges.
func (w *dupWorld) read(t *testing.T, schedules ...string) {
	t.Helper()
	wakeJobs(t, w.fleet, "openrails.psp_reads")
	subscriptions := pgx.Identifier{w.a.schema, "subscriptions"}.Sanitize()
	eventually(t, func() bool {
		for _, s := range schedules {
			if w.count(t, "subscriptions", "rail_subscription_id = $2 AND provider_read_at IS NOT NULL", s) == 0 ||
				w.count(t, "psp_reads", "reasons <> '{unverified}' AND subscription_id IN (SELECT s.id FROM "+subscriptions+" s WHERE s.merchant_id = $1 AND s.rail_subscription_id = $2)", s) > 0 {
				return false
			}
		}
		return true
	}, 3*time.Minute, 100*time.Millisecond, "a read of NMI settles each subscription")
	settle(t, w.fleet, "openrails.psp_reads", "openrails.psp_history", "openrails.customer_converge")
}

func (w *dupWorld) subscriptionOf(t *testing.T, schedule string) billing.SubscriptionID {
	t.Helper()
	var id billing.SubscriptionID
	require.NoError(t, w.a.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{w.a.schema, "subscriptions"}.Sanitize()+
		" WHERE merchant_id = $1 AND rail_subscription_id = $2", w.a.alpha.MerchantID().UUID(), schedule).Scan(&id))
	return id
}

// subject is the item the pair raises.
func (w *dupWorld) subject() string { return duplicatePair(w.dupSub, w.keptSub) }

// duplicatePair is the item of two subscriptions, whichever began first:
// the lower id first.
func duplicatePair(a, b billing.SubscriptionID) string {
	x, y := a.UUID().String(), b.UUID().String()
	if x > y {
		x, y = y, x
	}
	return "duplicate:" + x + ":" + y
}

// duplicates are the duplicate-subscription incidents in state ("" open)
// and the items of the one there may be.
func (w *dupWorld) duplicates(t *testing.T, state billing.IncidentStatus) ([]billing.Incident, []billing.IncidentItem) {
	t.Helper()
	found := incidentsOf(t, w.a.alpha, incidents.DriftDuplicateBilling, duplicateSubscriptions, state)
	if len(found) != 1 {
		return found, nil
	}
	items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), w.a.alpha, "ListIncidentItems", found[0].ID, billing.IncidentItemListParams{IncludeCleared: true})
	require.NoError(t, err)
	return found, items.Items
}

// converge runs the member's converge now.
func (w *dupWorld) converge(t *testing.T) {
	t.Helper()
	_, err := w.fleet.Insert(t.Context(), jobargs.CustomerConvergeArgs{MerchantID: w.a.alpha.MerchantID().UUID(), CustomerID: w.kept.customer.UUID()}, nil)
	require.NoError(t, err)
	settle(t, w.fleet, "openrails.customer_converge")
}

func (w *dupWorld) entitled(t *testing.T) bool {
	t.Helper()
	check, err := w.a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: w.kept.customer, Entitlements: []string{"nmi:member"}})
	require.NoError(t, err)
	return check.Entitlements["nmi:member"]
}

func refundedCents(core *nmimock.Mock, sales []nmimock.Sale) []int64 {
	out := make([]int64, 0, len(sales))
	for _, s := range sales {
		now, _ := core.Sale(s.TransactionID)
		out = append(out, now.RefundedCents)
	}
	return out
}

func TestDuplicateSubscriptions(t *testing.T) {
	t.Run("OR-J15-S22/two-live-subscriptions-of-one-product-raise-one-duplicate-item", func(t *testing.T) {
		w := newDupWorld(t)
		require.Equal(t, string(billing.SubscriptionActive), w.stored(t, w.kept).Status)
		require.Equal(t, string(billing.SubscriptionActive), w.stored(t, claimed{schedule: w.second}).Status, "both are read live")

		found, records := w.duplicates(t, "")
		require.Len(t, found, 1, "one incident for the PSP")
		require.Equal(t, w.psp, *found[0].PSPID)
		require.EqualValues(t, 1, found[0].OpenItems)
		require.Len(t, records, 1, "one item: the later-begun schedule duplicates the first")
		require.Equal(t, w.subject(), records[0].Key)
		local := records[0].Body["local"].(map[string]any)
		require.Equal(t, w.dupSub.String(), local["duplicate"].(map[string]any)["subscription_id"])
		require.Equal(t, w.keptSub.String(), local["kept"].(map[string]any)["subscription_id"])
		require.NotNil(t, local["kept"].(map[string]any)["last_charge_at"])
		blast := local["blast_radius"].(map[string]any)
		charges := blast["refundable_charges"].([]any)
		require.Len(t, charges, len(w.secondSales), "what the duplicate charged since the first began")
		require.Equal(t, true, charges[0].(map[string]any)["refundable"], "most recent charge within 31d is targeted")
		require.Equal(t, false, charges[1].(map[string]any)["refundable"], "earlier charge is not targeted")
		require.Equal(t, "latest", local["refund_scope"])
		require.Equal(t, float64(1), local["refundable_count"])
		require.Equal(t, map[string]any{"USD": "20000000"}, local["totals"], "totals still show full historical billed amount")
		require.Equal(t, map[string]any{"USD": "10000000"}, local["refundable_totals"], "only the single most recent charge within 31d is refundable")
		require.Equal(t, "credit_and_takeover", local["recommended_action"], "convertible same-currency duplicate recommends credit_and_takeover by default")
		actions := local["actions"].(map[string]any)
		cancelRefund := actions["cancel_and_refund"].(map[string]any)
		require.Equal(t, w.dupSub.String(), cancelRefund["subscription_id"])
		require.Equal(t, w.keptSub.String(), cancelRefund["kept_subscription_id"])
		require.Equal(t, "latest", cancelRefund["refund_scope"])
		require.NotEmpty(t, cancelRefund["refund_payment_id"])
		cancelOnly := actions["cancel_provider_schedule"].(map[string]any)
		require.Equal(t, w.dupSub.String(), cancelOnly["subscription_id"])
		require.Equal(t, w.keptSub.String(), cancelOnly["kept_subscription_id"])
		require.EqualValues(t, 20_000_000, blast["total_billed"])
		require.EqualValues(t, 10_000_000, blast["recommended_refund_amount"])
		require.Contains(t, local, "local_subscription")

		// A read that finds the duplicate ended raises nothing more; its end
		// is a cancellation, which waits for arming.
		armDestructive(t, w.a, true)
		w.p.core.DeleteSchedule(w.second)
		_, err := invoke[*billing.ProviderReadRequest](t.Context(), w.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: w.psp, Subscriptions: []billing.SubscriptionID{w.dupSub}})
		require.NoError(t, err)
		eventually(t, func() bool {
			return w.stored(t, claimed{schedule: w.second}).Status == string(billing.SubscriptionEnded)
		},
			time.Minute, 100*time.Millisecond, "NMI ended it")
		settle(t, w.fleet, "openrails.psp_reads", "openrails.customer_converge")
		open, _ := w.duplicates(t, "")
		require.Empty(t, open, "the item cleared and its incident resolved")
	})

	t.Run("OR-J15-S23/cancel-duplicate-and-refund-refunds-its-charges-and-cancels-it-at-nmi", func(t *testing.T) {
		w := newDupWorld(t)
		armDestructive(t, w.a, true)
		found, records := w.duplicates(t, "")
		require.Len(t, records, 1)

		res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, w.a), "ActOnIncident", found[0].ID, incidents.ActionCancelAndRefund, billing.IncidentActionParams{Items: []string{records[0].Key}, Reason: "billed twice"})
		require.NoError(t, err)
		require.Equal(t, "canceled", res.Done[0].Execution["cancel"])
		refunds := res.Done[0].Execution["refunds"].([]any)
		require.Len(t, refunds, 1, "only the single most recent duplicate charge is refunded")
		for _, r := range refunds {
			require.Contains(t, []any{"completed", "queued"}, r.(map[string]any)["refund"], "%v", r)
		}

		wakeJobs(t, w.fleet, "openrails.provider_operation")
		eventually(t, func() bool {
			wakeJobs(t, w.fleet, "openrails.provider_operation")
			return !w.p.core.ScheduleLive(w.second) && slicesEqual(refundedCents(w.p.core, w.secondSales), []int64{0, 1000})
		}, time.Minute, 200*time.Millisecond, "NMI refunds only the newest duplicate charge and deletes the schedule")
		require.Equal(t, make([]int64, len(w.keptSales)), refundedCents(w.p.core, w.keptSales), "the kept schedule's charges stand")
		require.True(t, w.p.core.ScheduleLive(w.kept.schedule))

		dup := w.stored(t, claimed{schedule: w.second})
		require.Equal(t, string(billing.SubscriptionEnded), dup.Status)
		require.Equal(t, "merchant", dup.EndReason)
		require.Contains(t, cancelReason(t, w.a.world, w.a.alpha.MerchantID().UUID(), w.dupSub.UUID()), "duplicate of "+w.keptSub.String())
		require.Equal(t, string(billing.SubscriptionActive), w.stored(t, w.kept).Status)
		require.True(t, w.entitled(t), "access continues through the kept subscription")
		settleOperations(t, w.fleet)
		settle(t, w.fleet, "openrails.customer_converge")
		open, _ := w.duplicates(t, "")
		require.Empty(t, open, "the item is approved")
	})

	t.Run("OR-J15-S323/cancel-provider-schedule-cancels-active-duplicates-in-bulk-without-refund", func(t *testing.T) {
		w := newDupWorld(t)
		armDestructive(t, w.a, true)

		// Add a third live schedule so the billing.duplicate incident holds two
		// open items and exercises bulk multi-item execution in one call.
		thirdStart := w.now.Add(-5 * claimDay)
		third := w.p.core.AddSchedule(nmimock.Schedule{
			Vault: w.kept.vault, Plan: "weekly", Amount: "10.00", Days: 7,
			Created: thirdStart, NextBilling: w.now.Add(2 * claimDay), Order: "third-" + w.kept.vault,
		})
		thirdSales := []nmimock.Sale{w.p.core.AddScheduleSale(third, thirdStart)}
		book := w.post(t, billing.DeclaredBilling{
			Customers: []billing.DeclaredCustomer{{Customer: w.kept.customer}},
			Subscriptions: []billing.DeclaredSubscription{
				w.subscription(claimed{customer: w.kept.customer, schedule: third, vault: w.kept.vault}, "legacy-third", nil),
			},
		})
		require.Empty(t, book.Blocked, "%v", book.Reasons)
		w.read(t, third)
		thirdSub := w.subscriptionOf(t, third)

		found, records := w.duplicates(t, "")
		require.Len(t, found, 1)
		require.Len(t, records, 2)
		wantActions := []string{string(incidents.ActionCancelAndRefund), string(incidents.ActionCancelProviderSchedule), string(incidents.ActionCreditAndTakeover)}
		keys := make([]string, 0, len(records))
		for _, rec := range records {
			require.Equal(t, wantActions, rec.Actions, "each duplicate item offers cancel_and_refund, cancel_provider_schedule, and credit_and_takeover")
			keys = append(keys, rec.Key)
		}

		res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, w.a), "ActOnIncident",
			found[0].ID, incidents.ActionCancelProviderSchedule,
			billing.IncidentActionParams{Items: keys, Reason: "stop duplicate schedules without refund"})
		require.NoError(t, err)
		require.Len(t, res.Done, 2)
		for _, d := range res.Done {
			require.Equal(t, billing.IncidentActionQueued, d.Outcome)
			require.Equal(t, "canceled", d.Execution["cancel"])
			require.Equal(t, "queued", d.Execution["provider_cancel"])
			require.NotContains(t, d.Execution, "refunds", "cancel_provider_schedule queues no refunds")
			require.Len(t, d.Operations, 1, "only provider_cancel is queued")
		}

		eventually(t, func() bool {
			wakeJobs(t, w.fleet, "openrails.provider_operation")
			return !w.p.core.ScheduleLive(w.second) && !w.p.core.ScheduleLive(third)
		}, time.Minute, 200*time.Millisecond, "NMI deletes both duplicate schedules")
		settleOperations(t, w.fleet)
		settle(t, w.fleet, "openrails.customer_converge")

		require.Equal(t, []int64{0, 0}, refundedCents(w.p.core, w.secondSales), "zero refunds on first duplicate")
		require.Equal(t, []int64{0}, refundedCents(w.p.core, thirdSales), "zero refunds on second duplicate")
		require.Equal(t, make([]int64, len(w.keptSales)), refundedCents(w.p.core, w.keptSales), "zero refunds on kept schedule")
		require.Zero(t, w.count(t, "actions", "intent_type = 'refund'"), "no refund operations queued")
		require.True(t, w.p.core.ScheduleLive(w.kept.schedule), "kept schedule stays live at NMI")

		for _, sched := range []string{w.second, third} {
			row := w.stored(t, claimed{schedule: sched})
			require.Equal(t, string(billing.SubscriptionEnded), row.Status)
			require.Equal(t, "merchant", row.EndReason)
		}
		require.Contains(t, cancelReason(t, w.a.world, w.a.alpha.MerchantID().UUID(), w.dupSub.UUID()), "duplicate of "+w.keptSub.String())
		require.Contains(t, cancelReason(t, w.a.world, w.a.alpha.MerchantID().UUID(), thirdSub.UUID()), "duplicate of "+w.keptSub.String())
		require.Equal(t, string(billing.SubscriptionActive), w.stored(t, w.kept).Status)
		require.True(t, w.entitled(t), "access continues through the kept subscription")

		eventually(t, func() bool {
			open, _ := w.duplicates(t, "")
			return len(open) == 0
		}, time.Minute, 200*time.Millisecond, "billing.duplicate resolves once both provider cancels succeed")
	})

	t.Run("OR-J15-S324/cancel-provider-schedule-stops-ended-still-billing-duplicate-without-refund-and-refuses-gone", func(t *testing.T) {
		c := newClaimWorld(t)
		armDestructive(t, c.a, true)
		psp := nmiPSPID(t, c)
		customer := billing.CustomerID(uuid.New())
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})

		// Active kept schedule.
		keptStart := c.now.Add(-90 * claimDay)
		keptSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: vault, Plan: "weekly", Amount: "10.00", Days: 7,
			Created: keptStart, NextBilling: c.now.Add(5 * claimDay), Order: "kept-" + vault,
		})
		keptSales := []nmimock.Sale{c.p.core.AddScheduleSale(keptSched, c.now.Add(-10*claimDay))}

		// Already-ended duplicate schedule still billing live at NMI.
		dupStart := c.now.Add(-60 * claimDay)
		dupEnded := c.now.Add(-45 * claimDay)
		dupSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: vault, Plan: "weekly", Amount: "10.00", Days: 7,
			Created: dupStart, NextBilling: c.now.Add(4 * claimDay), Order: "dup-ended-" + vault,
		})
		dupSales := []nmimock.Sale{
			c.p.core.AddScheduleSale(dupSched, c.now.Add(-20*claimDay)),
			c.p.core.AddScheduleSale(dupSched, c.now.Add(-6*claimDay)),
		}

		// Second already-ended duplicate schedule that will be deleted at NMI
		// out-of-band before approval to prove incident_facts_moved refusal.
		goneStart := c.now.Add(-55 * claimDay)
		goneEnded := c.now.Add(-40 * claimDay)
		goneSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: vault, Plan: "weekly", Amount: "10.00", Days: 7,
			Created: goneStart, NextBilling: c.now.Add(3 * claimDay), Order: "dup-gone-" + vault,
		})
		c.p.core.AddScheduleSale(goneSched, c.now.Add(-5*claimDay))

		res := c.post(t, billing.DeclaredBilling{
			Customers: []billing.DeclaredCustomer{{Customer: customer}},
			Subscriptions: []billing.DeclaredSubscription{
				{SourceID: "legacy-kept", Customer: customer, Price: c.price, Rail: "nmi", RailSubscriptionID: keptSched, StartedAt: &keptStart},
				{SourceID: "legacy-dup-ended", Customer: customer, Price: c.price, Rail: "nmi", RailSubscriptionID: dupSched, StartedAt: &dupStart, End: &billing.DeclaredEnd{At: dupEnded}},
				{SourceID: "legacy-dup-gone", Customer: customer, Price: c.price, Rail: "nmi", RailSubscriptionID: goneSched, StartedAt: &goneStart, End: &billing.DeclaredEnd{At: goneEnded}},
			},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			return c.count(t, "subscriptions", "rail_subscription_id = $2 AND provider_read_at IS NOT NULL", keptSched) == 1
		}, 2*time.Minute, 100*time.Millisecond, "kept schedule read settles")
		_, err := fleet.Insert(t.Context(), jobargs.PSPHistoryArgs{MerchantID: c.a.alpha.MerchantID().UUID(), PSPID: psp.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.psp_reads", "openrails.psp_history", "openrails.customer_converge")

		dupSub := subIDBySchedule(t, c, dupSched)
		goneSub := subIDBySchedule(t, c, goneSched)
		dupInc := incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix+dupSub.UUID().String(), "")
		goneInc := incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix+goneSub.UUID().String(), "")
		require.Len(t, dupInc, 1)
		require.Len(t, goneInc, 1)

		dupItems, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), c.a.alpha, "ListIncidentItems", dupInc[0].ID, billing.IncidentItemListParams{})
		require.NoError(t, err)
		require.Len(t, dupItems.Items, 1)
		require.Equal(t, []string{string(incidents.ActionCancelAndRefund), string(incidents.ActionCancelProviderSchedule), string(incidents.ActionCreditAndTakeover)}, dupItems.Items[0].Actions)
		local := dupItems.Items[0].Body["local"].(map[string]any)
		require.Equal(t, string(incidents.ActionCreditAndTakeover), local["recommended_action"])

		// Delete goneSched at NMI out-of-band: cancel_provider_schedule refuses
		// with incident_facts_moved and queues nothing.
		c.p.core.DeleteSchedule(goneSched)
		_, err = invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, c.a), "ActOnIncident",
			goneInc[0].ID, incidents.ActionCancelProviderSchedule,
			billing.IncidentActionParams{Reason: "stop gone schedule"})
		requireCode(t, err, billing.CodeIncidentFactsMoved)
		require.Zero(t, c.count(t, "actions", "subscription_id = $2 AND intent_type = 'provider_cancel'", goneSub.UUID()))

		// Approve cancel_provider_schedule on the live already-ended duplicate
		// (omitting Items to exercise single-item default).
		actRes, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, c.a), "ActOnIncident",
			dupInc[0].ID, incidents.ActionCancelProviderSchedule,
			billing.IncidentActionParams{Reason: "stop still-billing legacy duplicate without refund"})
		require.NoError(t, err)
		require.Len(t, actRes.Done, 1)
		require.Equal(t, billing.IncidentActionQueued, actRes.Done[0].Outcome)
		require.Equal(t, "noop_already_canceled", actRes.Done[0].Execution["cancel"])
		require.Equal(t, "queued", actRes.Done[0].Execution["provider_cancel"])
		require.NotContains(t, actRes.Done[0].Execution, "refunds")
		require.Len(t, actRes.Done[0].Operations, 1)

		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			return !c.p.core.ScheduleLive(dupSched)
		}, time.Minute, 200*time.Millisecond, "NMI deletes still-billing ended duplicate schedule")
		settleOperations(t, fleet)
		settle(t, fleet, "openrails.customer_converge")

		require.Equal(t, []int64{0, 0}, refundedCents(c.p.core, dupSales), "zero refunds issued")
		require.Equal(t, []int64{0}, refundedCents(c.p.core, keptSales), "kept schedule untouched")
		require.Zero(t, c.count(t, "actions", "intent_type = 'refund'"), "no refund operations queued")
		require.True(t, c.p.core.ScheduleLive(keptSched), "kept schedule remains live")
		require.True(t, customerEntitled(t, c, customer), "customer stays entitled")

		eventually(t, func() bool {
			return len(incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix+dupSub.UUID().String(), "")) == 0
		}, time.Minute, 200*time.Millisecond, "incident auto-resolves once provider_cancel succeeds")
		_, err = fleet.Insert(t.Context(), jobargs.CustomerConvergeArgs{MerchantID: c.a.alpha.MerchantID().UUID(), CustomerID: customer.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.customer_converge")
		require.Empty(t, incidentsOf(t, c.a.alpha, incidents.DriftDuplicateBilling, stillBillingSubjectPrefix+dupSub.UUID().String(), ""), "re-converge does not reopen after provider_cancel succeeded")
	})

	t.Run("OR-J15-S24/a-read-only-merchant-records-the-approval-and-holds-the-writes", func(t *testing.T) {
		w := newDupWorld(t)
		armDestructive(t, w.a, true)
		setWritePosture(t, w.a.world, "readonly", w.a.alpha.MerchantID())
		found, records := w.duplicates(t, "")
		require.Len(t, records, 1)

		res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, w.a), "ActOnIncident", found[0].ID, incidents.ActionCancelAndRefund, billing.IncidentActionParams{Items: []string{records[0].Key}, Reason: "billed twice"})
		require.NoError(t, err, "the approval stands while writes are held")
		require.Equal(t, "canceled", res.Done[0].Execution["cancel"])
		for _, r := range res.Done[0].Execution["refunds"].([]any) {
			require.Equal(t, "queued", r.(map[string]any)["refund"], "%v", r)
		}
		require.Equal(t, string(billing.SubscriptionEnded), w.stored(t, claimed{schedule: w.second}).Status, "canceled in OpenRails")
		// The item names who approved it and waits for its held refund.
		open, records := w.duplicates(t, "")
		require.Len(t, open, 1)
		require.NotNil(t, records[0].Action)
		require.NotNil(t, records[0].ActedBy)
		require.Len(t, records[0].Operations, 2, "it waits on the latest refund and the delete")
		require.Nil(t, records[0].ClearedAt, "it clears once its refund and delete ran")
		require.Nil(t, records[0].DismissedAt)

		// Each held operation sleeps until the writes change.
		wakeJobs(t, w.fleet, "openrails.provider_operation")
		settleOperations(t, w.fleet)
		require.True(t, w.p.core.ScheduleLive(w.second), "no delete reaches NMI")
		require.Zero(t, w.p.core.ScheduleDeletes(w.second))
		require.Equal(t, []int64{0, 0}, refundedCents(w.p.core, w.secondSales), "no refund reaches NMI")
		require.Equal(t, 2, w.count(t, "actions", "intent_type IN ('refund', 'provider_cancel') AND status <> 'succeeded'"),
			"the latest refund and the delete wait on the ledger")
	})

	t.Run("OR-J15-S303/a-failed-cancel-and-refund-is-offered-again-and-its-retry-stops-and-refunds-once", func(t *testing.T) {
		w := newDupWorld(t)
		armDestructive(t, w.a, true)
		setWritePosture(t, w.a.world, "readonly", w.a.alpha.MerchantID())
		found, records := w.duplicates(t, "")
		require.Len(t, records, 1)
		approve := func() billing.IncidentActionDone {
			t.Helper()
			res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, w.a), "ActOnIncident", found[0].ID, incidents.ActionCancelAndRefund,
				billing.IncidentActionParams{Items: []string{records[0].Key}, Reason: "billed twice"})
			require.NoError(t, err)
			require.Len(t, res.Done, 1)
			return res.Done[0]
		}
		record := func() billing.IncidentItem {
			t.Helper()
			open, items := w.duplicates(t, "")
			require.Len(t, open, 1, "the record stays open")
			require.Len(t, items, 1)
			return items[0]
		}
		operations := func() int { return w.count(t, "actions", "intent_type IN ('refund', 'provider_cancel')") }

		// Approved while writes are read-only: canceled here, its delete and
		// refunds wait.
		first := approve()
		require.Equal(t, billing.IncidentActionQueued, first.Outcome)
		require.Equal(t, "canceled", first.Execution["cancel"])
		require.Len(t, first.Operations, 2, "the latest refund and the delete")
		require.Empty(t, record().Actions, "its work may still run")
		// A person cancels the waiting work: the approval failed, and it is
		// offered again. A converge meanwhile leaves the record to a person.
		status, raw := w.a.request(t, http.MethodPost, "/v1/provider-operations/cancel", w.a.aliceToken,
			billing.CancelProviderOperationsParams{IDs: first.Operations, Reason: "not now"})
		require.Equal(t, http.StatusOK, status, string(raw))
		w.converge(t)
		failed := record()
		require.True(t, failed.ActionFailed)
		require.Equal(t, []string{string(incidents.ActionCancelAndRefund), string(incidents.ActionCancelProviderSchedule)}, failed.Actions)

		// Approved again: the duplicate is canceled already, so the retry
		// stops the schedule NMI still bills and refunds its latest charge anew,
		// each an operation of its own.
		retry := approve()
		require.Equal(t, billing.IncidentActionQueued, retry.Outcome)
		require.Equal(t, "noop_already_canceled", retry.Execution["cancel"])
		require.Equal(t, "queued", retry.Execution["provider_cancel"])
		require.Len(t, retry.Operations, 2)
		for _, op := range retry.Operations {
			require.NotContains(t, first.Operations, op, "a new operation, not a canceled one")
		}
		queued := operations()
		require.Equal(t, 4, queued)
		// A second retry while the first waits is refused: it answers the
		// waiting operations and queues nothing.
		again := approve()
		require.Equal(t, billing.IncidentActionQueued, again.Outcome)
		require.Equal(t, retry.Operations, again.Operations)
		require.Equal(t, queued, operations())
		require.Empty(t, record().Actions)

		// Writes on: NMI deletes the schedule once and refunds the latest charge
		// once, and the record clears as its approver's.
		setWritePosture(t, w.a.world, "full", w.a.alpha.MerchantID())
		eventually(t, func() bool {
			wakeJobs(t, w.fleet, "openrails.provider_operation")
			return !w.p.core.ScheduleLive(w.second) && slicesEqual(refundedCents(w.p.core, w.secondSales), []int64{0, 1000})
		}, time.Minute, 200*time.Millisecond, "NMI refunds only the newest duplicate charge and deletes the schedule")
		settleOperations(t, w.fleet)
		require.Equal(t, 1, w.p.core.ScheduleDeletes(w.second), "the schedule is deleted once")
		require.Equal(t, []int64{0, 1000}, refundedCents(w.p.core, w.secondSales), "only the newest charge is refunded once")
		require.Equal(t, make([]int64, len(w.keptSales)), refundedCents(w.p.core, w.keptSales), "the kept schedule's charges stand")
		eventually(t, func() bool {
			open, _ := w.duplicates(t, "")
			return len(open) == 0
		}, time.Minute, 200*time.Millisecond, "its work ran: the record clears")
		resolved, items := w.duplicates(t, billing.IncidentResolved)
		require.Len(t, resolved, 1)
		require.NotNil(t, resolved[0].ResolvedBy, "as its approver's")
		require.Len(t, items, 1)
		require.NotNil(t, items[0].ClearedAt)
	})

	t.Run("OR-J15-S25/a-dismissed-item-closes-as-the-persons-and-is-not-raised-again", func(t *testing.T) {
		w := newDupWorld(t)
		found, records := w.duplicates(t, "")
		require.Len(t, records, 1)

		_, err := invoke[*billing.Incident](t.Context(), w.a.alphaRemote, "DismissIncident", found[0].ID, billing.DismissIncidentParams{Item: records[0].Key})
		requireCode(t, err, billing.CodeInvalidParam) // a dismissal says why
		res, err := invoke[*billing.Incident](t.Context(), w.a.alphaRemote, "DismissIncident", found[0].ID, billing.DismissIncidentParams{Item: records[0].Key, Reason: "both wanted"})
		require.NoError(t, err)
		require.Equal(t, billing.IncidentResolved, res.Status, "its last item dismissed, it resolved")
		require.NotNil(t, res.ResolvedBy, "as the person's")

		w.converge(t)
		open, _ := w.duplicates(t, "")
		require.Empty(t, open, "seen again, it raises nothing")
		closed, records := w.duplicates(t, billing.IncidentResolved)
		require.Len(t, closed, 1)
		require.Equal(t, found[0].Episode, closed[0].Episode, "nor opens an episode")
		require.Len(t, records, 1)
		require.NotNil(t, records[0].DismissedAt)
		require.NotNil(t, records[0].DismissedBy)
		require.Equal(t, string(billing.SubscriptionActive), w.stored(t, claimed{schedule: w.second}).Status, "a dismissal changes no subscription")
		require.True(t, w.p.core.ScheduleLive(w.second))

		// A read finds the duplicate began before the kept one: the same pair
		// the other way round raises nothing.
		w.p.core.EditSchedule(w.second, func(s *nmimock.Schedule) { s.Created = w.kept.start.Add(-2 * claimDay) })
		_, err = invoke[*billing.ProviderReadRequest](t.Context(), w.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: w.psp, Subscriptions: []billing.SubscriptionID{w.dupSub}})
		require.NoError(t, err)
		eventually(t, func() bool {
			started := w.stored(t, claimed{schedule: w.second}).Started
			return started != nil && started.Before(w.kept.start)
		}, time.Minute, 100*time.Millisecond, "the read recovers its earlier start")
		settle(t, w.fleet, "openrails.psp_reads", "openrails.psp_history", "openrails.customer_converge")
		w.converge(t)
		open, _ = w.duplicates(t, "")
		require.Empty(t, open, "the pair reordered is the same pair")

		// A third subscription of the product is another pair: it raises.
		third := w.p.core.AddSchedule(nmimock.Schedule{Vault: w.kept.vault, Plan: "weekly", Amount: "10.00", Days: 7, Created: w.now.Add(-5 * claimDay),
			NextBilling: w.now.Add(2 * claimDay), Order: "third-" + w.kept.vault})
		w.p.core.AddScheduleSale(third, w.now.Add(-5*claimDay))
		book := w.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: w.kept.customer}},
			Subscriptions: []billing.DeclaredSubscription{w.subscription(claimed{customer: w.kept.customer, schedule: third, vault: w.kept.vault}, "legacy-third", nil)}})
		require.Empty(t, book.Blocked, "%v", book.Reasons)
		w.read(t, third)
		thirdSub := w.subscriptionOf(t, third)
		open, records = w.duplicates(t, "")
		require.Len(t, open, 1, "another pair is a new sighting")
		require.Equal(t, found[0].Episode+1, open[0].Episode)
		require.Len(t, records, 2)
		for _, item := range records {
			if item.Key == w.subject() {
				require.NotNil(t, item.DismissedAt, "the dismissed pair stays the person's")
				continue
			}
			require.Nil(t, item.ClearedAt)
			require.Equal(t, thirdSub.String(), item.Body["local"].(map[string]any)["duplicate"].(map[string]any)["subscription_id"])
		}
	})
}

func TestDuplicateSubscriptionMatches(t *testing.T) {
	duplicateMatch := func(t *testing.T, match string, setup dupSetup) {
		w := newDupWorldWith(t, setup)
		found, records := w.duplicates(t, "")
		require.Len(t, found, 1)
		require.Len(t, records, 1, "one item names the later-begun schedule")
		require.Equal(t, w.subject(), records[0].Key)
		local := records[0].Body["local"].(map[string]any)
		require.Equal(t, match, local["match"], "the item states how they match")
		require.Equal(t, map[string]any{"USD": "20000000"}, local["totals"])
		require.Equal(t, map[string]any{"USD": "10000000"}, local["refundable_totals"])
	}
	t.Run("OR-J15-S26/an-older-and-a-newer-sku-granting-one-entitlement-are-a-duplicate", func(t *testing.T) { duplicateMatch(t, "customer", dupSetup{newSKU: true}) })
	t.Run("OR-J15-S27/two-customer-records-sharing-an-email-are-a-likely-duplicate", func(t *testing.T) { duplicateMatch(t, "email", dupSetup{otherRecord: true}) })
}

func TestEmailDuplicates(t *testing.T) {
	t.Run("OR-J15-S33/approving-an-email-matched-record-cancels-and-refunds-the-duplicate-on-its-own-customer", func(t *testing.T) {
		w := newDupWorldWith(t, dupSetup{otherRecord: true})
		armDestructive(t, w.a, true)
		found, records := w.duplicates(t, "")
		require.Len(t, records, 1)
		require.Equal(t, "email", records[0].Body["local"].(map[string]any)["match"])

		res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, w.a), "ActOnIncident", found[0].ID, incidents.ActionCancelAndRefund, billing.IncidentActionParams{Items: []string{records[0].Key}, Reason: "registered twice"})
		require.NoError(t, err, "a shared email is one account")
		require.Equal(t, "canceled", res.Done[0].Execution["cancel"])
		require.Len(t, res.Done[0].Execution["refunds"].([]any), 1)
		eventually(t, func() bool {
			wakeJobs(t, w.fleet, "openrails.provider_operation")
			return !w.p.core.ScheduleLive(w.second) && slicesEqual(refundedCents(w.p.core, w.secondSales), []int64{0, 1000})
		}, time.Minute, 200*time.Millisecond, "NMI refunds only the duplicate's newest charge and deletes its schedule")
		require.Equal(t, make([]int64, len(w.keptSales)), refundedCents(w.p.core, w.keptSales))
		require.Equal(t, "merchant", w.stored(t, claimed{schedule: w.second}).EndReason)
		require.Equal(t, string(billing.SubscriptionActive), w.stored(t, w.kept).Status, "the kept one stays on the other customer record")
		require.True(t, w.entitled(t))
	})

	t.Run("OR-J15-S34/the-kept-subscription-ending-clears-an-email-matched-record-at-once", func(t *testing.T) {
		w := newDupWorldWith(t, dupSetup{otherRecord: true})
		_, records := w.duplicates(t, "")
		require.Len(t, records, 1)

		// The kept one ends at NMI; the record is the other customer's.
		armDestructive(t, w.a, true)
		w.p.core.DeleteSchedule(w.kept.schedule)
		_, err := invoke[*billing.ProviderReadRequest](t.Context(), w.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: w.psp, Subscriptions: []billing.SubscriptionID{w.keptSub}})
		require.NoError(t, err)
		eventually(t, func() bool {
			return w.stored(t, w.kept).Status == string(billing.SubscriptionEnded)
		}, time.Minute, 100*time.Millisecond, "NMI ended it")
		settle(t, w.fleet, "openrails.psp_reads", "openrails.customer_converge")
		open, _ := w.duplicates(t, "")
		require.Empty(t, open, "the customer sharing its email converges too, and the record clears")
	})
}

func slicesEqual(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func creditDuplicate(t *testing.T, w *dupWorld) *billing.DuplicateResolution {
	t.Helper()
	armDestructive(t, w.a, true)
	found, records := w.duplicates(t, "")
	require.Len(t, found, 1)
	require.Len(t, records, 1)

	act, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, w.a), "ActOnIncident",
		found[0].ID, incidents.ActionCreditAndTakeover,
		billing.IncidentActionParams{Items: []string{records[0].Key}, Reason: "billed twice"})
	require.NoError(t, err)
	require.Len(t, act.Done, 1)
	rawID, ok := act.Done[0].Execution["duplicate_resolution_id"].(string)
	require.True(t, ok, "%v", act.Done[0].Execution)
	id, err := billing.ParseDuplicateResolutionID(rawID)
	require.NoError(t, err)

	eventually(t, func() bool {
		wakeJobs(t, w.fleet, "openrails.provider_operation")
		return !w.p.core.ScheduleLive(w.second)
	}, time.Minute, 200*time.Millisecond, "NMI deletes the duplicate schedule")
	settleOperations(t, w.fleet)
	settle(t, w.fleet, "openrails.customer_converge")

	res, err := w.a.alpha.DuplicateResolutions().Get(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, billing.DuplicateResolutionCredited, res.Status)
	require.Equal(t, decUSD(20_000_000), res.CreditAmount)
	require.Equal(t, decUSD(20_000_000), res.RemainingCredit)
	return res
}

func grantMoves(t *testing.T, w *world, grant billing.CreditGrantID) []string {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT type, amount FROM "+booksTable(w, "credit_transactions")+
		" WHERE merchant_id = $1 AND grant_id = $2 ORDER BY created_at, id",
		w.alpha.MerchantID().UUID(), grant.UUID())
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var typ string
		var amt int64
		require.NoError(t, rows.Scan(&typ, &amt))
		out = append(out, fmt.Sprintf("%s:%d", typ, amt))
	}
	require.NoError(t, rows.Err())
	return out
}

// returnedGrants are the customer's grants of conversion refunds given back:
// funding:priority:expiry:amount/remaining, oldest first.
func returnedGrants(t *testing.T, w *world, customer billing.CustomerID) []string {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT funding_source, priority, expires_at IS NULL, amount, remaining FROM "+booksTable(w, "credit_grants")+
		" WHERE merchant_id = $1 AND customer_id = $2 AND source = 'duplicate_refund_return' ORDER BY created_at, id",
		w.alpha.MerchantID().UUID(), customer.UUID())
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var funding string
		var priority int16
		var never bool
		var amount, remaining int64
		require.NoError(t, rows.Scan(&funding, &priority, &never, &amount, &remaining))
		expiry := "expires"
		if never {
			expiry = "never"
		}
		out = append(out, fmt.Sprintf("%s:%d:%s:%d/%d", funding, priority, expiry, amount, remaining))
	}
	require.NoError(t, rows.Err())
	return out
}

func TestDuplicateCreditRefunds(t *testing.T) {
	isNMIRefund := func(r *http.Request) bool {
		return r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/payments/") && strings.HasSuffix(r.URL.Path, "/refund")
	}
	refuseNMIRefund := func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"type":"invalid","error_code":"E_INVALID","message":"Refund amount may not exceed the transaction balance"}`)),
			Request:    r,
		}, nil
	}

	t.Run("OR-J15-S331/a-refused-conversion-refund-gives-the-credit-back-and-a-retry-refunds-once", func(t *testing.T) {
		// Proves a refused conversion refund gives the credit back as a new grant like the original and lets a retry refund each duplicate charge once.
		w := newDupWorld(t)
		res := creditDuplicate(t, w)

		w.p.core.Intercept(isNMIRefund, refuseNMIRefund)
		first, err := w.a.alpha.DuplicateResolutions().ConvertToRefund(t.Context(), res.ID, billing.ConvertDuplicateResolutionToRefundParams{Reason: "customer asked for cash"}, openrails.WithIdempotencyKey("first"))
		require.NoError(t, err)
		require.False(t, first.AlreadySpent)
		require.Equal(t, decUSD(0), first.Settled.Amount)
		require.Equal(t, decUSD(0), first.Pending.Amount)
		require.Equal(t, decUSD(20_000_000), first.Returned.Amount)
		require.Equal(t, billing.DuplicateResolutionCredited, first.Resolution.Status)
		require.Equal(t, decUSD(20_000_000), first.RemainingCredit)
		require.Equal(t, []int64{0, 0}, refundedCents(w.p.core, w.secondSales))

		got, err := w.a.alpha.DuplicateResolutions().Get(t.Context(), res.ID)
		require.NoError(t, err)
		require.Equal(t, billing.DuplicateResolutionCredited, got.Status)
		require.Equal(t, decUSD(0), got.RefundedAmount)
		require.Equal(t, decUSD(20_000_000), got.RemainingCredit)
		require.Nil(t, got.RefundedAt)
		require.Equal(t, decUSD(0), got.PendingRefundAmount)

		grant, err := w.a.alpha.Customers().GetCreditGrant(t.Context(), res.CreditGrantID)
		require.NoError(t, err)
		require.Equal(t, decUSD(0), grant.RemainingAmount)
		require.Equal(t, []string{"deposit:20000000", "refund:-10000000", "refund:-10000000"}, grantMoves(t, w.a.world, res.CreditGrantID))
		require.Equal(t, []string{"grant:1:never:10000000/10000000", "grant:1:never:10000000/10000000"}, returnedGrants(t, w.a.world, res.CustomerID))
		booksAudited(t, w.a.world)

		w.p.core.ClearIntercepts()
		retry, err := w.a.alpha.DuplicateResolutions().ConvertToRefund(t.Context(), res.ID, billing.ConvertDuplicateResolutionToRefundParams{Reason: "customer asked for cash"}, openrails.WithIdempotencyKey("deliberate-retry"))
		require.NoError(t, err)
		require.False(t, retry.AlreadySpent)
		require.Equal(t, decUSD(20_000_000), retry.Settled.Amount)
		require.Len(t, retry.Settled.RefundIDs, 2)
		for _, id := range retry.Settled.RefundIDs {
			require.NotContains(t, first.Returned.RefundIDs, id)
		}
		require.Equal(t, []int64{1000, 1000}, refundedCents(w.p.core, w.secondSales))

		got, err = w.a.alpha.DuplicateResolutions().Get(t.Context(), res.ID)
		require.NoError(t, err)
		require.Equal(t, billing.DuplicateResolutionRefunded, got.Status)
		require.Equal(t, decUSD(20_000_000), got.RefundedAmount)
		require.Equal(t, decUSD(0), got.RemainingCredit)
		require.Equal(t, []string{"grant:1:never:10000000/0", "grant:1:never:10000000/0"}, returnedGrants(t, w.a.world, res.CustomerID))

		third, err := w.a.alpha.DuplicateResolutions().ConvertToRefund(t.Context(), res.ID, billing.ConvertDuplicateResolutionToRefundParams{Reason: "customer asked for cash"}, openrails.WithIdempotencyKey("spent"))
		require.NoError(t, err)
		require.True(t, third.AlreadySpent)
		require.Equal(t, []int64{1000, 1000}, refundedCents(w.p.core, w.secondSales))
		booksAudited(t, w.a.world)
	})

	t.Run("OR-J15-S337/conversion-replay-follows-the-original-refunds-through-release", func(t *testing.T) {
		w := newDupWorld(t)
		res := creditDuplicate(t, w)
		req := billing.ConvertDuplicateResolutionToRefundParams{Reason: "Customer requested cash"}
		convert := func(key string) (*billing.DuplicateResolutionRefundResult, error) {
			return w.a.alphaRemote.DuplicateResolutions().ConvertToRefund(t.Context(), res.ID, req, openrails.WithIdempotencyKey(key))
		}
		_, err := convert("")
		requireCode(t, err, billing.CodeIdempotencyKeyRequired)
		setWritePosture(t, w.a.world, "readonly", w.a.alpha.MerchantID())
		// Confirm in two tabs while provider writes are held.
		type confirmation struct {
			key string
			out *billing.DuplicateResolutionRefundResult
			err error
		}
		start := make(chan struct{})
		replies := make(chan confirmation, 2)
		for _, key := range []string{"confirmation", "second-tab"} {
			go func() {
				<-start
				out, err := w.a.alpha.DuplicateResolutions().ConvertToRefund(t.Context(), res.ID, req, openrails.WithIdempotencyKey(key))
				replies <- confirmation{key: key, out: out, err: err}
			}()
		}
		close(start)
		first, tab := <-replies, <-replies
		require.NoError(t, first.err)
		require.NoError(t, tab.err)
		if first.out.AlreadySpent {
			first, tab = tab, first
		}
		require.True(t, tab.out.AlreadySpent)
		require.Len(t, first.out.Pending.RefundIDs, 2)
		require.Equal(t, decUSD(20_000_000), first.out.Pending.Amount)
		// Lose the winning tab's reply and replay that request over HTTP.
		replay, err := convert(first.key)
		require.NoError(t, err)
		require.ElementsMatch(t, first.out.Pending.RefundIDs, replay.Pending.RefundIDs)
		require.False(t, replay.AlreadySpent)
		var unused int
		require.NoError(t, w.a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+booksTable(w.a.world, "destructive_actions")+" d WHERE d.merchant_id=$1 AND d.kind='refund' AND d.state='reserved' AND NOT EXISTS (SELECT 1 FROM "+
				booksTable(w.a.world, "actions")+" a WHERE a.merchant_id=d.merchant_id AND a.destructive_action_id=d.id)",
			w.a.alpha.MerchantID().UUID()).Scan(&unused))
		require.Zero(t, unused, "the losing confirmation leaves no unused refund admission")
		got, err := w.a.alpha.DuplicateResolutions().Get(t.Context(), res.ID)
		require.NoError(t, err)
		require.Equal(t, decUSD(0), got.RefundedAmount)
		require.Nil(t, got.RefundedAt)
		require.Equal(t, decUSD(20_000_000), got.PendingRefundAmount)
		require.Equal(t, decUSD(0), got.RemainingCredit)

		req.Reason = "Changed after confirmation"
		_, err = convert(first.key)
		requireCode(t, err, billing.CodeIdempotencyKeyReused)
		req.Reason = "Customer requested cash"

		w.a.clock.Advance(time.Minute)
		w.p.core.Intercept(isNMIRefund, refuseNMIRefund)
		setWritePosture(t, w.a.world, "full", w.a.alpha.MerchantID())
		eventually(t, func() bool {
			wakeJobs(t, w.fleet, "openrails.provider_operation")
			got, err := w.a.alpha.DuplicateResolutions().Get(t.Context(), res.ID)
			return err == nil && got.RemainingCredit == decUSD(20_000_000)
		}, 20*time.Second, 50*time.Millisecond)

		w.p.core.ClearIntercepts()
		replay, err = convert(first.key)
		require.NoError(t, err)
		require.ElementsMatch(t, first.out.Pending.RefundIDs, replay.Returned.RefundIDs)
		require.Equal(t, decUSD(20_000_000), replay.RemainingCredit)
		require.True(t, replay.Resolution.UpdatedAt.After(got.UpdatedAt))
		tabReplay, err := convert(tab.key)
		require.NoError(t, err)
		require.True(t, tabReplay.AlreadySpent)
		require.Equal(t, []int64{0, 0}, refundedCents(w.p.core, w.secondSales))

		retry, err := convert("new-confirmation")
		require.NoError(t, err)
		require.Equal(t, decUSD(20_000_000), retry.Settled.Amount)
		require.Equal(t, decUSD(0), retry.RemainingCredit)
		require.NotNil(t, retry.Resolution.RefundedAt)
		require.Equal(t, []int64{1000, 1000}, refundedCents(w.p.core, w.secondSales))
		booksAudited(t, w.a.world)
	})

	t.Run("OR-J15-S338/conversion-leaves-credit-smaller-than-a-rail-minor-unit", func(t *testing.T) {
		w := newDupWorld(t)
		res := creditDuplicate(t, w)
		rt := internalengine.Graph(w.a.engine).Runtime
		ctx := merchant.WithID(t.Context(), w.a.alpha.MerchantID())
		require.NoError(t, rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			book := ledger.NewBook(rt.DB.NewWithPgxTx(tx).Gen(ctx), w.a.alpha.MerchantID().UUID(), w.a.clock.Now)
			_, err := book.Spend(ctx, res.CustomerID.UUID(), "USD", 19_001_000, "critical", "consumable",
				ledger.Coord{Operation: ledger.OpCapture, Source: "critical", SourceID: "fractional-spend"})
			return err
		}))
		unrelated, err := w.a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{
			{CustomerID: res.CustomerID, Currency: "USD", Amount: decUSD(5_000_000), Source: "critical", SourceID: "unrelated"},
		})
		require.NoError(t, err)
		require.Len(t, unrelated, 1)

		got, err := w.a.alpha.DuplicateResolutions().Get(t.Context(), res.ID)
		require.NoError(t, err)
		require.Equal(t, decUSD(999_000), got.RemainingCredit)
		require.Equal(t, decUSD(990_000), got.Refundable180dAmount)

		converted, err := w.a.alpha.DuplicateResolutions().ConvertToRefund(t.Context(), res.ID,
			billing.ConvertDuplicateResolutionToRefundParams{}, openrails.WithIdempotencyKey("fractional-conversion"))
		require.NoError(t, err)
		require.Equal(t, decUSD(990_000), converted.Settled.Amount)
		require.Equal(t, decUSD(9_000), converted.RemainingCredit)
		require.Equal(t, decUSD(0), converted.Resolution.Refundable180dAmount)
		require.Equal(t, []int64{0, 99}, refundedCents(w.p.core, w.secondSales))
		grant, err := w.a.alpha.Customers().GetCreditGrant(t.Context(), unrelated[0].ID)
		require.NoError(t, err)
		require.Equal(t, decUSD(5_000_000), grant.RemainingAmount)
		booksAudited(t, w.a.world)
	})

	t.Run("OR-J15-S335/a-chargeback-returns-credit-reserved-for-an-unsent-conversion-refund", func(t *testing.T) {
		w := newDupWorldWith(t, dupSetup{otherRecord: true})
		res := creditDuplicate(t, w)
		setWritePosture(t, w.a.world, "readonly", w.a.alpha.MerchantID())
		conv, err := w.a.alpha.DuplicateResolutions().ConvertToRefund(t.Context(), res.ID, billing.ConvertDuplicateResolutionToRefundParams{Reason: "Customer requested cash"}, openrails.WithIdempotencyKey("first"))
		require.NoError(t, err)
		require.Equal(t, decUSD(20_000_000), conv.Pending.Amount)
		require.Equal(t, decUSD(0), conv.RemainingCredit)
		require.Len(t, conv.Pending.RefundIDs, 2)

		txn := w.secondSales[0].TransactionID
		page, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), w.a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: w.dupSub, TransactionID: txn})
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		charge := page.Items[0]
		require.NotEqual(t, charge.CustomerID, res.CustomerID)
		const ref = "conversion-chargeback"
		status, body := nmiSignedDelivery(t, w.a, map[string]any{
			"event_id": ref, "event_type": "chargeback.batch.complete", "event_body": map[string]any{
				"merchant": map[string]string{"id": "critical-gateway"}, "count": 1,
				"chargebacks": []map[string]string{{
					"id": ref, "transaction_id": txn, "date": w.a.clock.Now().UTC().Format(time.DateOnly),
					"cc_number": "************1881", "amount": "10.00", "reason_code": "10.4", "reason": "Fraud",
				}},
			},
		}, ref)
		require.Equal(t, http.StatusOK, status, body)
		dispute := disputeOf(t, w.a, charge.ID)
		require.NotNil(t, dispute.ReversalPaymentID)

		got, err := w.a.alpha.DuplicateResolutions().Get(t.Context(), res.ID)
		require.NoError(t, err)
		require.Equal(t, billing.DuplicateResolutionCredited, got.Status)
		require.Equal(t, decUSD(0), got.RefundedAmount)
		require.Equal(t, decUSD(10_000_000), got.PendingRefundAmount)
		require.Equal(t, decUSD(10_000_000), got.RemainingCredit)
		require.Equal(t, []string{"grant:1:never:10000000/10000000"}, returnedGrants(t, w.a.world, res.CustomerID))
		require.Equal(t, []int64{0, 0}, refundedCents(w.p.core, w.secondSales))
		booksAudited(t, w.a.world)
	})

	t.Run("OR-J15-S332/an-approved-conversion-refund-withdraws-the-credit-once", func(t *testing.T) {
		// Proves an approved conversion withdraws the credit once, refunds both duplicate charges, and rejects a replay as already spent.
		w := newDupWorld(t)
		res := creditDuplicate(t, w)

		conv, err := w.a.alpha.DuplicateResolutions().ConvertToRefund(t.Context(), res.ID, billing.ConvertDuplicateResolutionToRefundParams{Reason: "customer asked for cash"}, openrails.WithIdempotencyKey("first"))
		require.NoError(t, err)
		require.False(t, conv.AlreadySpent)
		require.Equal(t, []int64{1000, 1000}, refundedCents(w.p.core, w.secondSales))

		got, err := w.a.alpha.DuplicateResolutions().Get(t.Context(), res.ID)
		require.NoError(t, err)
		require.Equal(t, billing.DuplicateResolutionRefunded, got.Status)
		require.Equal(t, decUSD(20_000_000), got.RefundedAmount)
		require.Equal(t, decUSD(0), got.RemainingCredit)
		require.Empty(t, returnedGrants(t, w.a.world, res.CustomerID))
		require.Equal(t, []string{"deposit:20000000", "refund:-10000000", "refund:-10000000"}, grantMoves(t, w.a.world, res.CreditGrantID))

		again, err := w.a.alpha.DuplicateResolutions().ConvertToRefund(t.Context(), res.ID, billing.ConvertDuplicateResolutionToRefundParams{Reason: "customer asked for cash"}, openrails.WithIdempotencyKey("spent"))
		require.NoError(t, err)
		require.True(t, again.AlreadySpent)
		require.Equal(t, []int64{1000, 1000}, refundedCents(w.p.core, w.secondSales))
		require.Equal(t, []string{"deposit:20000000", "refund:-10000000", "refund:-10000000"}, grantMoves(t, w.a.world, res.CreditGrantID))
		booksAudited(t, w.a.world)
	})

	t.Run("OR-J15-S336/only-the-exact-failed-reservation-can-fund-a-conversion-retry", func(t *testing.T) {
		w := newDupWorld(t)
		res := creditDuplicate(t, w)
		key := "dupr-return:" + res.ID.UUID().String() + ":" + uuid.NewString()
		for _, item := range []billing.CreateCreditGrantParams{
			{CustomerID: res.CustomerID, Currency: "USD", Amount: decUSD(5_000_000), Source: "duplicate_refund_return", SourceID: "other"},
			{CustomerID: res.CustomerID, Currency: "USD", Amount: decUSD(5_000_000), Source: "critical", SourceID: key},
		} {
			_, err := w.a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{item})
			requireCode(t, err, billing.CodeInvalidParam)
		}
		// A grant carrying the label and resolution prefix still needs a real reservation.
		ctx := merchant.WithID(t.Context(), w.a.alpha.MerchantID())
		rt := internalengine.Graph(w.a.engine).Runtime
		require.NoError(t, rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			book := ledger.NewBook(rt.DB.NewWithPgxTx(tx).Gen(ctx), w.a.alpha.MerchantID().UUID(), w.a.clock.Now)
			_, err := book.Issue(ctx, ledger.Issue{Customer: res.CustomerID.UUID(), Currency: "USD", Amount: 5_000_000,
				Funding: ledger.Grant, Source: "duplicate_refund_return", SourceID: key, Invoker: "critical"})
			return err
		}))
		read, err := w.a.alpha.DuplicateResolutions().Get(t.Context(), res.ID)
		require.NoError(t, err)
		require.Equal(t, decUSD(20_000_000), read.RemainingCredit)
	})

	t.Run("OR-J15-S333/a-lost-conversion-refund-resolved-not-executed-gives-the-credit-back", func(t *testing.T) {
		// Proves an ambiguous conversion refund keeps credit debited until an operator resolves it not-executed, which gives the credit back as a new grant.
		w := newDupWorld(t)
		res := creditDuplicate(t, w)

		w.p.core.Intercept(isNMIRefund, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadGateway,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    r,
			}, nil
		})
		conv, err := w.a.alpha.DuplicateResolutions().ConvertToRefund(t.Context(), res.ID, billing.ConvertDuplicateResolutionToRefundParams{Reason: "customer asked for cash"}, openrails.WithIdempotencyKey("first"))
		require.NoError(t, err)
		require.False(t, conv.AlreadySpent)
		require.Equal(t, decUSD(0), conv.Settled.Amount)
		require.Equal(t, decUSD(20_000_000), conv.Pending.Amount)
		require.Equal(t, decUSD(0), conv.Returned.Amount)
		require.Equal(t, 2, w.count(t, "actions", "intent_type = 'refund' AND status = 'unknown_needs_verify'"))

		got, err := w.a.alpha.DuplicateResolutions().Get(t.Context(), res.ID)
		require.NoError(t, err)
		require.Equal(t, decUSD(0), got.RemainingCredit)

		w.p.core.ClearIntercepts()
		w.a.clock.Advance(nmirail.RefundReleaseWait + time.Minute)
		rows, err := w.a.pool.Query(t.Context(), "SELECT id FROM "+booksTable(w.a.world, "actions")+
			" WHERE merchant_id = $1 AND intent_type = 'refund' ORDER BY created_at, id", w.a.alpha.MerchantID().UUID())
		require.NoError(t, err)
		actionIDs, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		require.NoError(t, err)
		require.Len(t, actionIDs, 2)
		for _, actionID := range actionIDs {
			resolved, err := resolveOperation(t, w.a.world, actionID, intents.Resolution{
				NotExecuted: true,
				Actor:       "operator",
				Reason:      "NMI shows no refund",
			})
			require.NoError(t, err)
			require.Equal(t, intents.StatusFailedTerminal, resolved.Status)
		}

		require.Equal(t, []int64{0, 0}, refundedCents(w.p.core, w.secondSales))
		got, err = w.a.alpha.DuplicateResolutions().Get(t.Context(), res.ID)
		require.NoError(t, err)
		require.Equal(t, billing.DuplicateResolutionCredited, got.Status)
		require.Equal(t, decUSD(0), got.RefundedAmount)
		require.Equal(t, decUSD(20_000_000), got.RemainingCredit)

		grant, err := w.a.alpha.Customers().GetCreditGrant(t.Context(), res.CreditGrantID)
		require.NoError(t, err)
		require.Equal(t, decUSD(0), grant.RemainingAmount)
		require.Equal(t, []string{"deposit:20000000", "refund:-10000000", "refund:-10000000"}, grantMoves(t, w.a.world, res.CreditGrantID))
		require.Equal(t, []string{"grant:1:never:10000000/10000000", "grant:1:never:10000000/10000000"}, returnedGrants(t, w.a.world, res.CustomerID))
		booksAudited(t, w.a.world)
	})

	t.Run("OR-J15-S334/one-refused-slice-of-a-conversion-gives-back-only-its-own-credit", func(t *testing.T) {
		// Proves refusing one slice of a multi-slice conversion gives back only that slice's credit as a new grant, leaves the resolution partially refunded, and lets a retry finish the remaining slice.
		w := newDupWorld(t)
		res := creditDuplicate(t, w)
		require.True(t, w.secondSales[1].At.After(w.secondSales[0].At))

		newer := w.secondSales[1]
		w.p.core.Intercept(func(r *http.Request) bool {
			return isNMIRefund(r) && strings.Contains(r.URL.Path, "/payments/"+newer.TransactionID+"/refund")
		}, refuseNMIRefund)
		first, err := w.a.alpha.DuplicateResolutions().ConvertToRefund(t.Context(), res.ID, billing.ConvertDuplicateResolutionToRefundParams{Reason: "customer asked for cash"}, openrails.WithIdempotencyKey("first"))
		require.NoError(t, err)
		require.False(t, first.AlreadySpent)
		require.Equal(t, decUSD(10_000_000), first.Settled.Amount)
		require.Equal(t, decUSD(0), first.Pending.Amount)
		require.Equal(t, decUSD(10_000_000), first.Returned.Amount)
		require.Equal(t, []int64{1000, 0}, refundedCents(w.p.core, w.secondSales))

		got, err := w.a.alpha.DuplicateResolutions().Get(t.Context(), res.ID)
		require.NoError(t, err)
		require.Equal(t, billing.DuplicateResolutionPartiallyRefunded, got.Status)
		require.Equal(t, decUSD(10_000_000), got.RefundedAmount)
		require.Equal(t, decUSD(10_000_000), got.RemainingCredit)
		require.Equal(t, []string{"deposit:20000000", "refund:-10000000", "refund:-10000000"}, grantMoves(t, w.a.world, res.CreditGrantID))
		require.Equal(t, []string{"grant:1:never:10000000/10000000"}, returnedGrants(t, w.a.world, res.CustomerID))
		booksAudited(t, w.a.world)

		w.p.core.ClearIntercepts()
		retry, err := w.a.alpha.DuplicateResolutions().ConvertToRefund(t.Context(), res.ID, billing.ConvertDuplicateResolutionToRefundParams{Reason: "customer asked for cash"}, openrails.WithIdempotencyKey("deliberate-retry"))
		require.NoError(t, err)
		require.False(t, retry.AlreadySpent)
		require.Equal(t, decUSD(10_000_000), retry.Settled.Amount)
		require.Equal(t, []int64{1000, 1000}, refundedCents(w.p.core, w.secondSales))

		got, err = w.a.alpha.DuplicateResolutions().Get(t.Context(), res.ID)
		require.NoError(t, err)
		require.Equal(t, billing.DuplicateResolutionRefunded, got.Status)
		require.Equal(t, decUSD(20_000_000), got.RefundedAmount)
		require.Equal(t, decUSD(0), got.RemainingCredit)
		require.Equal(t, []string{"grant:1:never:10000000/0"}, returnedGrants(t, w.a.world, res.CustomerID))
		booksAudited(t, w.a.world)
	})
}
