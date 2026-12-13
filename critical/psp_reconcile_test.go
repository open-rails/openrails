//go:build integration

package critical_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/stripemock"
)

// table is one of the world's tables, schema-qualified.
func (iw *importWorld) table(name string) string { return pgx.Identifier{iw.schema, name}.Sanitize() }

func subscriptionOf(t *testing.T, iw *importWorld, customer billing.CustomerID, ref string) billing.Subscription {
	t.Helper()
	for _, s := range iw.subscriptions(t, customer) {
		if s.RailSubscriptionID != nil && *s.RailSubscriptionID == ref {
			return s
		}
	}
	t.Fatalf("customer %s holds no subscription %s", customer, ref)
	return billing.Subscription{}
}

// manual pulls the PSP again, as a person reconciling it.
func (iw *importWorld) manual(t *testing.T, psp string) *billing.PSPImport {
	t.Helper()
	return iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: psp}})
}

// premium is one product with an NMI provider price per plan.
func (iw *importWorld) premium(t *testing.T, plans ...string) map[string]*billing.Price {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), iw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "premium", DisplayName: "Premium", Entitlements: []string{"member:premium"}})
	require.NoError(t, err)
	out := map[string]*billing.Price{}
	for _, plan := range plans {
		out[plan], err = invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-" + plan, PSP: "nmi", PlanID: plan, Archived: true})
		require.NoError(t, err)
	}
	return out
}

func TestPSPReconcile(t *testing.T) {
	t.Run("OR-J38-S26/reconcile-refuses-an-implausible-roster", func(t *testing.T) {
		iw := bootImportWorld(t, "nmi")
		iw.fleet.PeriodicJobs().Clear()
		iw.start(t)
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		prices := iw.premium(t, "gold")
		var schedules []string
		for range 12 {
			u := authtest.NewUser(t, iw.auth)
			schedules = append(schedules, iw.nmiMember(t, u.Email, "gold", "20.00", start))
		}
		since := start.Add(-24 * time.Hour)
		first := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})
		iw.apply(t, first.ID)
		iw.settled(t, first.ID, schedules...)
		settle(t, iw.fleet, "openrails.psp_reads", "openrails.subscription_converge", "openrails.psp_catch_up")
		// Wrong credentials read another account: few schedules, another
		// plan list.
		for _, s := range schedules[1:] {
			iw.nmi.DeleteSchedule(s)
		}
		iw.nmi.AddPlan(nmimock.Plan{ID: "foreign", Name: "Foreign", Amount: "5.00", Days: 30})
		iw.nmi.RemovePlan("gold")
		iw.clock.Advance(time.Minute)
		imp, err := invoke[*billing.PSPImport](t.Context(), iw.alphaRemote, "CreatePSPImport", billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}})
		require.NoError(t, err)
		got := iw.awaitFailed(t, imp.ID)
		require.Equal(t, billing.PSPImportRosterImplausible, *got.ErrorCode, "%v", got.Error)
		gold, err := invoke[*billing.Price](t.Context(), iw.alpha, "GetPrice", prices["gold"].ID)
		require.NoError(t, err)
		require.False(t, gold.Provider.Retired, "an implausible roster flags no bound plan")
		recs := iw.records(t, first.ID)
		for _, s := range schedules {
			require.Equal(t, billing.PSPImportRead, recs[s].Status, "an implausible roster takes no record into its import")
		}
	})

	t.Run("OR-J38-S167/reconcile-settles-more-than-25-provider-absent-subscriptions-in-readonly-mode", func(t *testing.T) {
		iw := bootImportWorld(t, "nmi")
		iw.fleet.PeriodicJobs().Clear()
		iw.start(t)
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.premium(t, "gold")
		const total, gone = 40, 30 // 30 > old 25 cap; 10/40 = 25% >= 10% roster breaker floor
		customers := make([]billing.CustomerID, 0, total)
		schedules := make([]string, 0, total)
		for range total {
			u := authtest.NewUser(t, iw.auth)
			customers = append(customers, customerOf(u))
			schedules = append(schedules, iw.nmiMember(t, u.Email, "gold", "20.00", start))
		}
		since := start.Add(-24 * time.Hour)
		first := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})
		iw.apply(t, first.ID)
		iw.settled(t, first.ID, schedules...)
		settle(t, iw.fleet, "openrails.psp_reads", "openrails.subscription_converge", "openrails.psp_catch_up")
		for i := range total {
			sub := subscriptionOf(t, iw, customers[i], schedules[i])
			require.Equal(t, billing.SubscriptionActive, sub.Status)
			require.Equal(t, "verified", subscriptionReadState(t, iw.world, sub.ID))
			require.True(t, iw.entitled(t, customers[i], "member:premium"))
		}

		// Explicitly enforce readonly + disarmed controls: verified local
		// convergence still runs while no outbound provider mutation is sent.
		setWritePosture(t, iw.world, "readonly", iw.alpha.MerchantID())
		armDestructive(t, iw.authorityWorld, false)
		controls, err := iw.alpha.Merchant().GetControls(t.Context())
		require.NoError(t, err)
		require.Equal(t, ops.ProviderWritesReadOnly, controls.Writes)
		require.False(t, controls.DestructiveArmed)

		// Provider ends 30 of the 40 schedules; 10 remain live (plausible roster).
		for _, s := range schedules[:gone] {
			iw.nmi.DeleteSchedule(s)
		}
		writesBefore := len(iw.nmi.CallsTo("POST", "/api/transact.php", nil)) +
			len(iw.nmi.CallsTo("DELETE", "/v5/", nil)) +
			len(iw.nmi.CallsTo("POST", "/v5/", nil))

		iw.clock.Advance(2 * time.Minute)
		job, err := iw.fleet.Insert(t.Context(), refreshMerchantJob{MerchantID: iw.alpha.MerchantID().UUID()}, &river.InsertOpts{Queue: "provider_refresh", MaxAttempts: 5})
		require.NoError(t, err)
		eventually(t, func() bool {
			current, err := iw.fleet.JobGet(t.Context(), job.Job.ID)
			return err == nil && current.State == rivertype.JobStateCompleted
		}, 2*time.Minute, 50*time.Millisecond, "provider refresh completes in one pass without hitting a local cancel cap")

		for i := range gone {
			sub := subscriptionOf(t, iw, customers[i], schedules[i])
			require.Equal(t, billing.SubscriptionEnded, sub.Status, "provider-absent schedule %d settles to ended in one pass", i)
			require.NotNil(t, sub.CanceledAt, "provider-absent schedule %d records canceled_at", i)
			require.NotNil(t, sub.EndedAt, "provider-absent schedule %d records ended_at", i)
		}
		for i := gone; i < total; i++ {
			sub := subscriptionOf(t, iw, customers[i], schedules[i])
			require.Equal(t, billing.SubscriptionActive, sub.Status, "still-live schedule %d stays active", i)
			require.True(t, iw.entitled(t, customers[i], "member:premium"), "still-live schedule %d keeps access", i)
		}
		openIncidents, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), iw.alpha, "ListIncidents", billing.IncidentListParams{Status: billing.IncidentOpen})
		require.NoError(t, err)
		require.Empty(t, openIncidents.Items, "no cancellation-cap or other open incident is raised")
		writesAfter := len(iw.nmi.CallsTo("POST", "/api/transact.php", nil)) +
			len(iw.nmi.CallsTo("DELETE", "/v5/", nil)) +
			len(iw.nmi.CallsTo("POST", "/v5/", nil))
		require.Equal(t, writesBefore, writesAfter, "readonly local convergence sends zero outbound NMI writes")
		// Once the already-paid 30-day period expires, ended schedules lose access.
		iw.clock.Advance(21 * 24 * time.Hour)
		for i := range gone {
			require.False(t, iw.entitled(t, customers[i], "member:premium"), "ended schedule %d loses access after paid period", i)
		}
	})

	t.Run("OR-J38-S143/a-local-correction-a-pull-adopts-is-applied-and-raises-no-incident", func(t *testing.T) {
		// CCBill billed a canceled member: an enforcing pull records the
		// charge it states, with no person, and records no incident of it.
		a, feed, member, due := canceledCCBillMember(t)
		ccbillPull(t, a.world, feed, due.Add(-time.Hour), reconcile.ModeEnforce, nil)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: member.Customer})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1, "the pull recorded the provider's charge")
		for _, state := range []billing.IncidentStatus{billing.IncidentOpen, billing.IncidentResolved, billing.IncidentDismissed} {
			require.Empty(t, incidentsOf(t, a.alpha, incidents.PullChargeMissing, "", state), "no %s incident records the charge it applied", state)
		}
		// Read again, it stays applied and raises nothing.
		ccbillPull(t, a.world, feed, due.Add(-time.Hour), reconcile.ModeEnforce, nil)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.PullChargeMissing, "", billing.IncidentResolved))
		payments, err = invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: member.Customer})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1, "recorded once")
	})
	t.Run("OR-J38-S27/incident-actions-and-import-applies-admit-a-person", func(t *testing.T) {
		iw := newImportWorld(t, "nmi")
		start := openPeriod(iw)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.premium(t, "gold")
		alice := iw.nmiMember(t, iw.alice.Email, "gold", "20.00", start)
		since := start.Add(-24 * time.Hour)
		first := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})
		iw.apply(t, first.ID)
		iw.settled(t, first.ID, alice)
		imp := iw.manual(t, "nmi")

		// A later pull supersedes the first import: it is linked and applied
		// no more.
		_, err := invoke[*billing.PSPImport](t.Context(), iw.api, "LinkPSPImport", first.ID, billing.LinkPSPImportParams{})
		require.ErrorIs(t, err, billing.ErrConflict, "relinking a superseded import")
		_, err = invoke[*billing.PSPImport](t.Context(), iw.alpha, "ApplyPSPImport", first.ID)
		require.ErrorIs(t, err, billing.ErrConflict, "applying a superseded import")

		// An API key acts on no incident and applies nothing: a person does.
		key := iw.alphaKey.Secret
		for _, path := range []string{"/v1/incidents/" + billing.IncidentID(uuid.New()).String() + "/actions/refund_charge", "/v1/psp-imports/" + imp.ID.String() + "/apply"} {
			status, raw := iw.request(t, http.MethodPost, path, key, map[string]any{"reason": "automation"}, map[string]string{"Idempotency-Key": "key-" + path})
			require.Equal(t, http.StatusForbidden, status, "%s: %s", path, raw)
			require.Contains(t, string(raw), billing.CodePersonRequired)
		}

		iw.nmi.QueryUnavailable(true)
		busy, err := invoke[*billing.PSPImport](t.Context(), iw.alphaRemote, "CreatePSPImport", billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}})
		require.NoError(t, err)
		_, err = invoke[*billing.PSPImport](t.Context(), iw.alphaRemote, "CreatePSPImport", billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}})
		status, code := refusalCode(t, err)
		require.Equal(t, http.StatusConflict, status)
		require.Equal(t, billing.CodePSPImportInProgress, code)
		require.ErrorIs(t, err, billing.ErrPSPImportInProgress)
		_, err = invoke[*billing.PSPImport](t.Context(), iw.alpha, "CreatePSPImport", billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}})
		require.ErrorIs(t, err, billing.ErrPSPImportInProgress, "in-process too")
		require.Equal(t, billing.PSPImportPulling, busy.Status)
		iw.nmi.QueryUnavailable(false)
		iw.await(t, busy.ID, billing.PSPImportPulled)
		status, raw := iw.request(t, http.MethodPost, "/v1/psp-imports/"+busy.ID.String()+"/apply", iw.aliceToken, nil)
		require.Equal(t, http.StatusAccepted, status, "a person applies: %s", raw)
		iw.await(t, busy.ID, billing.PSPImportApplied)

		status, _ = iw.request(t, http.MethodPost, "/v1/psps/refresh", iw.aliceToken, nil)
		require.Equal(t, http.StatusMethodNotAllowed, status, "no refresh route: the pull is a PSP import (/psps/{id} takes no POST)")
		require.Equal(t, billing.PSPImportRead, iw.records(t, busy.ID)[alice].Status, "what a read settled stays settled")
		require.Len(t, iw.subscriptions(t, customerOf(iw.alice)), 1, "nothing lands twice")
	})

	t.Run("OR-J38-S35/a-providers-end-records-its-cancel-kind-and-date-and-needs-no-correction", func(t *testing.T) {
		iw := newImportWorld(t, "stripe")
		iw.stripe.AddProduct("prod_basic", "Basic")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_basic", Product: "prod_basic", Amount: 999, Interval: "month"})
		product, err := invoke[*billing.Product](t.Context(), iw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "basic", DisplayName: "Basic", Entitlements: []string{"member:basic"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "stripe-basic", PSP: "stripe", PriceID: "price_basic"})
		require.NoError(t, err)
		start := iw.clock.Now().Add(-10 * 24 * time.Hour)
		carol, dave := authtest.NewUser(t, iw.auth), authtest.NewUser(t, iw.auth)
		member := func(u authtest.User) string {
			return iw.stripe.AddSubscription(iw.stripe.AddCustomer(u.Email, u.Username, nil), "pm_"+u.ID, "price_basic", 999, start, start.AddDate(0, 1, 0))
		}
		subs := map[string]string{"alice": member(iw.alice), "bob": member(iw.bob), "carol": member(carol), "dave": member(dave)}
		customers := map[string]billing.CustomerID{"alice": customerOf(iw.alice), "bob": customerOf(iw.bob), "carol": customerOf(carol), "dave": customerOf(dave)}
		// Dave's book records a chargeback; at Stripe, OpenRails' own
		// dispute cancel reads as requested.
		iw.stripe.CancelSubscription(subs["dave"])
		paid, disputed := start.AddDate(0, 1, 0), start.Add(24*time.Hour)
		_, err = iw.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: iw.clock.Now(), DefaultPSP: billing.PSPRef{Key: "stripe"},
			Customers: []billing.DeclaredCustomer{{Customer: customers["dave"]}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "legacy-dave", Customer: customers["dave"], Price: price.ID, Rail: "stripe", RailSubscriptionID: subs["dave"],
				End: &billing.DeclaredEnd{At: paid, CanceledAt: &disputed, EndReason: billing.EndReasonChargeback}}}})
		require.NoError(t, err)
		since := start.Add(-24 * time.Hour)
		iw.apply(t, iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}, HistorySince: &since}).ID)
		iw.converge(t, customers["alice"], subs["alice"])
		require.True(t, iw.entitled(t, customers["alice"], "member:basic"))

		// At Stripe: Alice cancels; Bob's subscription ends in a dispute;
		// Carol asked to cancel, then went unpaid, so Stripe has not ended
		// it. OpenRails hears two days later and records each end as Stripe
		// states it: whose, and when it was decided.
		canceledAt := time.Unix(int64(iw.stripe.CancelSubscription(subs["alice"])["canceled_at"].(float64)), 0).UTC()
		disputedAt := time.Unix(int64(iw.stripe.EndSubscription(subs["bob"], "payment_disputed")["canceled_at"].(float64)), 0).UTC()
		iw.stripe.CancelSubscription(subs["carol"])
		iw.stripe.SetSubscriptionStatus(subs["carol"], "unpaid", false)
		iw.clock.Advance(2 * 24 * time.Hour)
		armDestructive(t, iw.authorityWorld, true)
		iw.stripe.SendWebhooksTo(iw.server.URL+"/v1/webhooks/stripe/acct_import", "whsec_import")
		for _, who := range []string{"alice", "bob", "carol"} {
			_, err = iw.stripe.SendEvent(t.Context(), "customer.subscription.updated", iw.stripe.Subscription(subs[who]))
			require.NoError(t, err)
		}
		settle(t, iw.fleet, kindConverge, "openrails.customer_converge")
		type facts struct {
			Kind string
			At   time.Time
		}
		cancel := func(who string) facts {
			var f facts
			require.NoError(t, iw.pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT end_reason, canceled_at FROM %s WHERE merchant_id = $1 AND rail_subscription_id = $2`, iw.table("subscriptions")),
				iw.alpha.MerchantID().UUID(), subs[who]).Scan(&f.Kind, &f.At))
			f.At = f.At.UTC()
			return f
		}
		same(t, facts{"user", canceledAt}, cancel("alice"), "her own cancel, decided when Stripe says")
		same(t, facts{"chargeback", disputedAt}, cancel("bob"), "a dispute's end is a chargeback, never the provider's")
		require.Equal(t, "provider_ended", cancel("carol").Kind, "Stripe has not ended Carol: her end is OpenRails' dunning's")
		require.Equal(t, "chargeback", cancel("dave").Kind, "the book's chargeback stands")
		require.False(t, iw.entitled(t, customers["bob"], "member:basic"), "a chargeback ends access at once")
		writes := len(iw.stripe.Mutations(""))

		// A later pull writes nothing to Stripe.
		iw.manual(t, "stripe")
		require.Len(t, iw.stripe.Mutations(""), writes, "the pull writes nothing to Stripe")
	})
}

// openPeriod is a 30-day member's start whose period ends tomorrow: the
// background lifecycle leaves a period alone until it lapses.
func openPeriod(iw *importWorld) time.Time {
	return iw.clock.Now().Truncate(24*time.Hour).AddDate(0, 0, -29)
}

// renewEarly is NMI billing the next period at today's midnight, a day
// before the period OpenRails holds ends: a renewal it has not seen.
func (iw *importWorld) renewEarly(ref string) {
	iw.nmi.EditSchedule(ref, func(s *nmimock.Schedule) { s.NextBilling = iw.clock.Now().Truncate(24 * time.Hour) })
	iw.nmi.RenewSchedule(ref, true)
}

// awaitFailed is the import once its job failed.
func (iw *importWorld) awaitFailed(t *testing.T, id billing.PSPImportID) *billing.PSPImport {
	t.Helper()
	var got *billing.PSPImport
	eventually(t, func() bool {
		imp, err := invoke[*billing.PSPImport](t.Context(), iw.alpha, "GetPSPImport", id)
		got = imp
		return err == nil && imp.Status == billing.PSPImportFailed
	}, 60*time.Second, 50*time.Millisecond)
	return got
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func TestDeclaredAdminGrantImport(t *testing.T) {
	t.Run("OR-J27-S11/imported-grant-ownership-and-atomicity", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) {
			declaration := cfgMerchant(w.cfg, "alpha")
			declaration.PSPs = billing.PSPs{"ccbill": importCCBillPSP("999999", "0000", "critical-password")}
			setCfgMerchant(&w.cfg, "alpha", declaration)
		})
		customer := customerOf(a.alice)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "comp", DisplayName: "Comp", Entitlements: []string{"comp:read"}})
		require.NoError(t, err)
		start := a.clock.Now().UTC().Truncate(time.Microsecond)
		native, err := a.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID, Reason: billing.GrantReasonStaff}}, openrails.WithIdempotencyKey("native-staff"))
		require.NoError(t, err)
		require.Len(t, native, 1)
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		// Purchase and book_history sources can share a textual id with a comp.
		require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			access := entitlements.NewAccess(database.NewWithPgxTx(tx).Gen(ctx), a.alpha.MerchantID().UUID(), nil)
			for _, source := range []models.AccessSourceType{models.AccessSourcePurchase, models.AccessSourceBookHistory} {
				var endsAt *time.Time
				if source == models.AccessSourceBookHistory {
					endsAt = ptr(start.Add(48 * time.Hour))
				}
				if _, _, err := access.Grant(ctx, entitlements.GrantInput{Customer: customer.UUID(), Product: product.ID.UUID(), Source: source, SourceID: "legacy-comp", StartsAt: start, EndsAt: endsAt}); err != nil {
					return err
				}
			}
			return nil
		}))
		state := func(nativeOnly bool) string {
			t.Helper()
			var result string
			filter := ""
			if nativeOnly {
				filter = " AND pa.actor IS DISTINCT FROM 'import'"
			}
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT COALESCE(jsonb_agg(pa ORDER BY pa.id), '[]')::text FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" pa WHERE pa.merchant_id=$1"+filter, a.alpha.MerchantID().UUID()).Scan(&result))
			return result
		}
		nativeBefore := state(true)
		decl := billing.DeclaredAdminGrant{Customer: customer, Product: product.ID, SourceID: "legacy-comp", StartsAt: start, EndsAt: ptr(start.Add(24 * time.Hour))}
		res, err := a.alphaRemote.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: start.Add(2 * time.Hour), AdminGrants: []billing.DeclaredAdminGrant{decl}})
		require.NoError(t, err)
		require.Equal(t, []string{decl.SourceID}, res.Imported)
		// A later book ends it by its source id alone, through the public
		// HTTP contract.
		res, err = a.alphaRemote.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: start.Add(3 * time.Hour),
			AdminGrants: []billing.DeclaredAdminGrant{{SourceID: decl.SourceID, EndsAt: &start}}})
		require.NoError(t, err)
		require.Equal(t, []string{decl.SourceID}, res.Updated)
		require.Equal(t, nativeBefore, state(true), "staff, purchase and subscription grants and windows remain identical")
		before := state(false)
		for _, refused := range []struct {
			grant billing.DeclaredAdminGrant
			code  billing.ImportReason
		}{
			{billing.DeclaredAdminGrant{Customer: customerOf(a.bob), Product: product.ID, SourceID: decl.SourceID, StartsAt: start}, billing.ImportReasonSourceMoved},
			{billing.DeclaredAdminGrant{Customer: customer, Product: billing.ProductID(uuid.New()), SourceID: "unknown-product", StartsAt: start}, billing.ImportReasonUnknownProduct},
			{billing.DeclaredAdminGrant{Customer: customer, SourceID: "no-product", StartsAt: start}, billing.ImportReasonInvalid},
			{billing.DeclaredAdminGrant{SourceID: decl.SourceID}, billing.ImportReasonInvalid},
		} {
			res, err := a.alphaRemote.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: start.Add(4 * time.Hour), AdminGrants: []billing.DeclaredAdminGrant{refused.grant}})
			require.NoError(t, err)
			require.Equal(t, []string{refused.grant.SourceID}, res.Blocked)
			require.Equal(t, refused.code, billing.ImportReasonOf(res.Reasons[refused.grant.SourceID]), res.Reasons[refused.grant.SourceID])
			require.Empty(t, res.Imported)
			require.Empty(t, res.Skipped)
			require.Equal(t, before, state(false), "refusal changes neither the source nor its projection")
		}
		res, err = a.alphaRemote.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: start.Add(4 * time.Hour),
			AdminGrants: []billing.DeclaredAdminGrant{{SourceID: "never-landed", EndsAt: &start}}})
		require.NoError(t, err)
		require.Equal(t, []string{"never-landed"}, res.Skipped, "ending a comp no book landed ends nothing")
		require.Equal(t, before, state(false))
		// A malformed source id refuses the book: the valid row before it
		// rolls back too.
		valid := decl
		valid.SourceID = "a-rolled-back"
		_, err = a.alphaRemote.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: start.Add(4 * time.Hour),
			AdminGrants: []billing.DeclaredAdminGrant{valid, {Customer: customer, Product: product.ID, SourceID: " padded", StartsAt: start}}})
		require.ErrorIs(t, err, billing.ErrInvalid)
		require.Equal(t, before, state(false))
		// Merchant scoping permits the same source id in another merchant.
		otherProduct, err := invoke[*billing.Product](t.Context(), a.beta, "CreateProduct", billing.CreateProductParams{Key: "comp", DisplayName: "Comp"})
		require.NoError(t, err)
		other := decl
		other.Product = otherProduct.ID
		res, err = a.betaRemote.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: start, AdminGrants: []billing.DeclaredAdminGrant{other}})
		require.NoError(t, err)
		require.Equal(t, []string{other.SourceID}, res.Imported)
		require.Equal(t, before, state(false))
		// One refused source must not roll back a subscription or another comp.
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "recurring-comp", PSP: "ccbill", FlexID: "681cb38f-afb9-4665-931f-2b896072178a", RecurringBillingOptionID: "0000000023", UnitAmount: ptr(decUSD(1_000_000)), Currency: "USD", BillingIntervalHours: ptr(24 * 30)})
		require.NoError(t, err)
		valid = decl
		valid.SourceID = "a-valid-comp"
		valid.Customer = customerOf(a.bob)
		refused := billing.DeclaredAdminGrant{Customer: customerOf(a.bob), Product: product.ID, SourceID: decl.SourceID, StartsAt: start}
		mixed := billing.DeclaredBilling{AsOf: start.Add(4 * time.Hour), DefaultPSP: billing.PSPRef{Key: "ccbill"},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "valid-subscription", Customer: customer, Price: price.ID, Rail: "ccbill", RailSubscriptionID: "0112233445"}},
			AdminGrants:   []billing.DeclaredAdminGrant{valid, refused}}
		res, err = a.alphaRemote.Merchant().Import(t.Context(), mixed)
		require.NoError(t, err)
		require.Equal(t, []string{valid.SourceID, "valid-subscription"}, res.Imported, "result: %+v", res)
		require.Equal(t, []string{refused.SourceID}, res.Blocked)
		require.Equal(t, billing.ImportReasonSourceMoved, billing.ImportReasonOf(res.Reasons[refused.SourceID]))
		require.Empty(t, res.Skipped)
		var subscriptions, compWindows int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id=$1 AND rail_subscription_id='0112233445'", a.alpha.MerchantID().UUID()).Scan(&subscriptions))
		require.Equal(t, 1, subscriptions)
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FILTER (WHERE source_type='grant' AND customer_id=$2) FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" WHERE merchant_id=$1 AND deleted_at IS NULL AND revoked_at IS NULL", a.alpha.MerchantID().UUID(), valid.Customer.UUID()).Scan(&compWindows))
		require.Equal(t, 1, compWindows)
		custGrants, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{customer}})
		require.NoError(t, err)
		subscriptionWindows := 0
		for _, g := range custGrants.Items {
			if g.SourceType == billing.EntitlementGrantSourceSubscription && g.RevokedAt == nil {
				subscriptionWindows++
			}
		}
		require.Zero(t, subscriptionWindows, "the book's subscription adds no paid window until its provider is read")
		beforeReplay := state(false)
		res, err = a.alphaRemote.Merchant().Import(t.Context(), mixed)
		require.NoError(t, err)
		require.Empty(t, res.Imported)
		require.Equal(t, []string{valid.SourceID, "valid-subscription"}, res.Skipped)
		require.Equal(t, []string{refused.SourceID}, res.Blocked)
		require.Equal(t, beforeReplay, state(false))
	})
	t.Run("OR-J27-S12/imported-grant-concurrent-and-lost-response-replay", func(t *testing.T) {
		w := newWorld(t)
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "comp", DisplayName: "Comp"})
		require.NoError(t, err)
		start := w.clock.Now().UTC().Truncate(time.Microsecond)
		decl := billing.DeclaredAdminGrant{Customer: billing.CustomerID(uuid.New()), Product: product.ID, SourceID: "concurrent-comp", StartsAt: start, EndsAt: ptr(start.Add(time.Hour))}
		book := billing.DeclaredBilling{AsOf: start, AdminGrants: []billing.DeclaredAdminGrant{decl}}
		for round := range 2 {
			if round == 1 {
				book.AsOf = start.Add(time.Hour)
				book.AdminGrants[0].EndsAt = ptr(start.Add(24 * time.Hour))
			}
			type outcome struct {
				result *billing.BillingImportResult
				err    error
			}
			out := make(chan outcome, 2)
			ready := make(chan struct{})
			for range 2 {
				go func() {
					<-ready
					result, err := w.alpha.Merchant().Import(t.Context(), book)
					out <- outcome{result, err}
				}()
			}
			close(ready)
			changed, skipped := 0, 0
			for range 2 {
				o := <-out
				require.NoError(t, o.err)
				changed += len(o.result.Imported) + len(o.result.Updated)
				skipped += len(o.result.Skipped)
			}
			require.Equal(t, 1, changed)
			require.Equal(t, 1, skipped)
		}
		// A later book ends it, and its response is lost after the commit.
		book.AsOf = start.Add(2 * time.Hour)
		book.AdminGrants[0] = billing.DeclaredAdminGrant{SourceID: decl.SourceID, EndsAt: &start}
		lost := errors.New("lost import response")
		remove := failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
			if site.Point == failpoint.Committed && site.Kind == "billing_import" {
				return lost
			}
			return nil
		})
		t.Cleanup(remove)
		_, err = w.alpha.Merchant().Import(t.Context(), book)
		var failure *billing.StatusError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, http.StatusInternalServerError, failure.Status)
		remove()
		res, err := w.alpha.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.Empty(t, res.Imported)
		require.Equal(t, []string{decl.SourceID}, res.Skipped)
		var count int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "product_access"}.Sanitize()).Scan(&count))
		require.Equal(t, 2, count, "one root and its replacement")
	})
}
