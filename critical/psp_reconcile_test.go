//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/destructive"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/grants"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// table is one of the world's tables, schema-qualified.
func (iw *importWorld) table(name string) string { return pgx.Identifier{iw.schema, name}.Sanitize() }

// heldRow is what a subscription records beyond the API: whose facts it
// keeps, and the schedule it accepted last.
type heldRow struct {
	Authority, Status, Schedule, Price string
	Started                            time.Time
	PeriodEnd                          *time.Time
}

func (iw *importWorld) held(t *testing.T, ref string) heldRow {
	t.Helper()
	var r heldRow
	require.NoError(t, iw.pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT s.facts_authority, s.status, COALESCE((SELECT ps.source_reference FROM %s ps
		WHERE ps.merchant_id = s.merchant_id AND ps.subscription_id = s.id ORDER BY ps.accepted_version DESC LIMIT 1), ''),
		(SELECT p.public_id FROM %s p WHERE p.merchant_id = s.merchant_id AND p.id = s.price_id), s.started_at, s.current_period_ends_at
		FROM %s s WHERE s.merchant_id = $1 AND s.rail_subscription_id = $2 AND s.deleted_at IS NULL`, iw.table("provider_schedules"), iw.table("prices"), iw.table("subscriptions")),
		iw.alpha.MerchantID().UUID(), ref).Scan(&r.Authority, &r.Status, &r.Schedule, &r.Price, &r.Started, &r.PeriodEnd))
	return r
}

// book is what an import could land: subscriptions with their state and row
// version, payments, cards, access windows and accepted schedules, byte for
// byte.
func (iw *importWorld) book(t *testing.T) string {
	t.Helper()
	var out string
	agg := func(table, invoice string) string {
		return fmt.Sprintf("(SELECT COALESCE(jsonb_agg(to_jsonb(x) ORDER BY %s), '[]') FROM %s x WHERE x.merchant_id = $1)", invoice, iw.table(table))
	}
	subs := fmt.Sprintf(`(SELECT COALESCE(jsonb_agg(jsonb_build_object('id', x.id, 'customer_id', x.customer_id, 'price_id', x.price_id, 'product_id', x.product_id,
		'rail_subscription_id', x.rail_subscription_id, 'payment_method_id', x.payment_method_id, 'started_at', x.started_at, 'facts_authority', x.facts_authority,
		'status', x.status, 'current_period_starts_at', x.current_period_starts_at, 'current_period_ends_at', x.current_period_ends_at, 'ended_at', x.ended_at,
		'canceled_at', x.canceled_at, 'cancel_type', x.cancel_type, 'row_version', x.row_version) ORDER BY x.id), '[]')
		FROM %s x WHERE x.merchant_id = $1)`, iw.table("subscriptions"))
	access := fmt.Sprintf(`(SELECT COALESCE(jsonb_agg(jsonb_build_object('id', x.id, 'product_id', x.product_id, 'source_type', x.source_type, 'payment_id', x.payment_id,
		'starts_at', x.starts_at, 'ends_at', x.ends_at, 'revoked_at', x.revoked_at, 'deleted_at', x.deleted_at) ORDER BY x.id), '[]')
		FROM %s x WHERE x.merchant_id = $1)`, iw.table("product_access"))
	require.NoError(t, iw.pool.QueryRow(t.Context(), "SELECT jsonb_build_object('subscriptions', "+subs+
		", 'payments', "+agg("payments", "x.id")+", 'payment_methods', "+agg("payment_methods", "x.id")+
		", 'product_access', "+access+", 'schedules', "+agg("provider_schedules", "x.subscription_id, x.accepted_version")+")::text",
		iw.alpha.MerchantID().UUID()).Scan(&out))
	return out
}

// proposals are the open proposals one import's pull raised.
func (iw *importWorld) proposals(t *testing.T, pull billing.PSPImportID) []billing.Finding {
	t.Helper()
	page, err := iw.alpha.ListProposals(t.Context(), billing.ProposalListParams{Pull: pull, PageRequest: billing.PageRequest{Limit: 100}})
	require.NoError(t, err)
	require.Empty(t, page.Next)
	return page.Items
}

// kinds counts proposals by change kind, per subscription when named.
func kinds(findings []billing.Finding) map[billing.ChangeKind]int {
	out := map[billing.ChangeKind]int{}
	for _, f := range findings {
		if f.Change != nil {
			out[f.Change.Kind]++
		}
	}
	return out
}

func proposalOf(t *testing.T, findings []billing.Finding, kind billing.ChangeKind, subject string) billing.Finding {
	t.Helper()
	for _, f := range findings {
		if f.Change != nil && f.Change.Kind == kind && (subject == "" || f.Change.Subject.ID == subject) {
			return f
		}
	}
	t.Fatalf("no %s proposal for %q in %d proposals", kind, subject, len(findings))
	return billing.Finding{}
}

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

// nmiNotice posts a signed NMI subscription event for ref.
func (iw *importWorld) nmiNotice(t *testing.T, id, ref string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"event_id": id, "event_type": "recurring.subscription.update",
		"event_body": map[string]any{"subscription_id": ref, "merchant": map[string]string{"id": "critical-import-gateway"}}})
	require.NoError(t, err)
	at := fmt.Sprint(time.Now().Unix())
	h := hmac.New(sha256.New, []byte("critical-import-webhook"))
	_, _ = h.Write([]byte(at + "."))
	_, _ = h.Write(body)
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, iw.server.URL+"/v1/webhooks/nmi/critical-import-gateway", bytes.NewReader(body))
	require.NoError(t, err)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Webhook-Signature", "t="+at+",s="+hex.EncodeToString(h.Sum(nil)))
	response, err := iw.server.Client().Do(r)
	require.NoError(t, err)
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
}

// premium is one product with an NMI provider price per plan.
func (iw *importWorld) premium(t *testing.T, plans ...string) map[string]*billing.Price {
	t.Helper()
	product, err := iw.alphaRemote.CreateProduct(t.Context(), billing.CreateProductParams{Key: "premium", DisplayName: "Premium", Entitlements: []string{"member:premium"}})
	require.NoError(t, err)
	out := map[string]*billing.Price{}
	for _, plan := range plans {
		out[plan], err = iw.alphaRemote.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-" + plan, PSP: "nmi", PlanID: plan, Archived: true})
		require.NoError(t, err)
	}
	return out
}

// hostBook lands a host's legacy book of NMI memberships.
func (iw *importWorld) hostBook(t *testing.T, asOf time.Time, subs ...billing.DeclaredSubscription) billing.BillingImportResult {
	t.Helper()
	return iw.hostBookPaid(t, asOf, nil, subs...)
}

// hostBookPaid is hostBook with the charges the book recorded.
func (iw *importWorld) hostBookPaid(t *testing.T, asOf time.Time, charges []billing.DeclaredTransaction, subs ...billing.DeclaredSubscription) billing.BillingImportResult {
	t.Helper()
	book := billing.DeclaredBilling{AsOf: asOf, DefaultPSP: billing.PSPRef{Key: "nmi"}, Subscriptions: subs, Transactions: charges}
	for _, s := range subs {
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: s.Customer})
	}
	res, err := iw.alpha.ImportBilling(t.Context(), book)
	require.NoError(t, err)
	return *res
}

// signup is a legacy book's record of a member's NMI signup sale, as NMI
// holds it: the charge that paid the schedule's first cycle.
func (iw *importWorld) signup(t *testing.T, schedule string, amount int64) billing.DeclaredTransaction {
	t.Helper()
	for _, s := range iw.nmi.Sales() {
		if s.ScheduleID == schedule && s.Approved() {
			return billing.DeclaredTransaction{RailSubscriptionID: schedule, TransactionID: s.TransactionID, Type: "sale", Success: true, Amount: amount, Currency: "USD", OccurredAt: s.At}
		}
	}
	t.Fatalf("NMI holds no sale of schedule %s", schedule)
	return billing.DeclaredTransaction{}
}

func TestPSPReconcile(t *testing.T) {
	t.Run("OR-J38-S20/manual-reconcile-proposes-and-writes-nothing", func(t *testing.T) {
		iw := newImportWorld(t, "nmi")
		start := openPeriod(iw)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.nmi.AddPlan(nmimock.Plan{ID: "silver", Name: "Silver", Amount: "10.00", Days: 30})
		iw.nmi.AddPlan(nmimock.Plan{ID: "retired", Name: "Retired", Amount: "15.00", Days: 30})
		carol := authtest.NewUser(t, iw.auth)
		renewed := iw.nmiMember(t, iw.alice.Email, "gold", "20.00", start)
		gone := iw.nmiMember(t, iw.bob.Email, "gold", "20.00", start)
		recarded := iw.nmiMember(t, carol.Email, "gold", "20.00", start)
		since := start.Add(-24 * time.Hour)
		first := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})
		for _, key := range []string{"gold", "silver"} {
			product, err := iw.alphaRemote.CreateProduct(t.Context(), billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{"member:" + key}})
			require.NoError(t, err)
			_, err = iw.alphaRemote.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-" + key, PSP: "nmi", PlanID: key, Archived: true})
			require.NoError(t, err)
		}
		require.NoError(t, iw.link(t, first.ID, billing.LinkPSPImportParams{}))
		recs := iw.apply(t, first.ID)
		for _, ref := range []string{renewed, gone, recarded} {
			require.Equal(t, billing.PSPImportImported, recs[ref].State, "%v", deref(recs[ref].Reason))
			require.Equal(t, "provider", iw.held(t, ref).Authority, "a PSP import lands provider facts")
		}

		// The provider moves on: a renewal OpenRails missed, a deleted
		// schedule, a replaced card, a new schedule on a vault OpenRails
		// holds, and a plan gone from the plan list.
		// The provider billed the renewal OpenRails has not seen.
		iw.renewEarly(renewed)
		iw.renewEarly(recarded)
		iw.nmi.DeleteSchedule(gone)
		vault := iw.nmi.Schedule(recarded).Vault
		iw.nmi.EditVault(vault, func(v *nmimock.Vault) { v.Card = nmimock.Card{Brand: "visa", Last4: "1111", Exp: "0131"} })
		added := iw.nmi.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "silver", Amount: "10.00", Days: 30, Created: iw.clock.Now(), NextBilling: iw.clock.Now().AddDate(0, 0, 30), Order: "invoice-silver-" + vault})
		iw.nmi.AddScheduleSale(added, iw.clock.Now())
		iw.nmi.RemovePlan("retired")

		writes := len(iw.nmi.Calls())
		before := iw.book(t)
		manual := iw.manual(t, "nmi")
		if diff := bookDiff(t, before, iw.book(t)); len(diff) > 0 {
			jobs, err := iw.fleet.JobList(t.Context(), river.NewJobListParams().First(200))
			require.NoError(t, err)
			var ran []string
			for _, j := range jobs.Jobs {
				ran = append(ran, j.Kind+":"+string(j.State))
			}
			t.Fatalf("a pull lands nothing, but %v; jobs %v", diff, ran)
		}
		recs = iw.records(t, manual.ID)
		require.Equal(t, billing.PSPImportLinked, recs[added].State, "%v", deref(recs[added].Reason))
		for _, ref := range []string{renewed, recarded, vault} {
			require.Equal(t, billing.PSPImportHeld, recs[ref].State, "%s: %v", ref, deref(recs[ref].Reason))
			require.Equal(t, "held", *recs[ref].LinkedVia)
		}
		require.NotContains(t, recs, gone, "a deleted schedule leaves the roster")
		retired := iw.catalog(t, billing.ProviderCatalogListParams{PSP: manual.PSP.String()})["price:retired"]
		require.NotNil(t, retired.DeletedAt, "a complete list lacking a plan marks it deleted")
		require.True(t, retired.Retired)

		open := iw.proposals(t, manual.ID)
		got := kinds(open)
		require.Equal(t, 2, got[billing.ChangeRecordCharge], "%v", got)
		require.Equal(t, 2, got[billing.ChangeAdoptSubscription], "%v", got)
		require.Equal(t, 1, got[billing.ChangeCancelSubscription], "%v %s", got, iw.findingDump(t))
		require.Equal(t, 1, got[billing.ChangeUpdateCard], "%v", got)
		for _, f := range open {
			require.Equal(t, manual.ID, *f.Pull, "every proposal names its pull")
			require.Equal(t, billing.ProposalSourcePull, *f.Source)
		}
		cancel := proposalOf(t, open, billing.ChangeCancelSubscription, subscriptionOf(t, iw, customerOf(iw.bob), gone).ID.String())
		require.True(t, cancel.Change.Effects.EndsAccess)
		view, err := iw.alpha.GetPSPImport(t.Context(), manual.ID)
		require.NoError(t, err)
		require.Equal(t, billing.PSPImportProposals{Open: 6, Corrections: 5}, view.Proposals)

		recs = iw.apply(t, manual.ID)
		require.Equal(t, billing.PSPImportImported, recs[added].State, "%v", deref(recs[added].Reason))
		require.Len(t, iw.subscriptions(t, customerOf(carol)), 2, "the new schedule landed")
		var run *billing.RunID
		outcomes := map[billing.ChangeKind][]string{}
		for _, f := range open {
			if f.ID == cancel.ID {
				continue
			}
			now, err := iw.alpha.GetFinding(t.Context(), f.ID)
			require.NoError(t, err)
			require.NotNil(t, now.Resolution, "%s %s is %s: %s", f.Change.Kind, f.Change.Subject.ID, now.Status, deref(now.Notes))
			outcomes[f.Change.Kind] = append(outcomes[f.Change.Kind], *now.Resolution+" "+fmt.Sprint(now.Evidence["resolution"]))
			if *now.Resolution != "approved" {
				continue
			}
			if run == nil {
				run = now.ApprovalRunID
			}
			require.Equal(t, *run, *now.ApprovalRunID, "one approval run for the import's corrections")
		}
		t.Logf("corrections: %v", outcomes)
		for _, kind := range []billing.ChangeKind{billing.ChangeRecordCharge, billing.ChangeUpdateCard} {
			for _, o := range outcomes[kind] {
				require.True(t, strings.HasPrefix(o, "approved"), "%s: %v", kind, outcomes)
			}
		}
		left := iw.proposals(t, manual.ID)
		require.Len(t, left, 1, "ending access waits for a person")
		require.Equal(t, cancel.ID, left[0].ID)
		require.True(t, iw.entitled(t, customerOf(iw.bob), "member:gold"))
		require.True(t, iw.entitled(t, customerOf(iw.alice), "member:gold"), "the recorded renewal pays for access")
		view, err = iw.alpha.GetPSPImport(t.Context(), manual.ID)
		require.NoError(t, err)
		require.Equal(t, billing.PSPImportProposals{Open: 1, Approved: 3, Superseded: 2}, view.Proposals, "renewals wait for their settled bill")
		require.Len(t, iw.nmi.Calls(), writes, "the pull, Apply and its corrections write nothing to NMI")

		// Applying again, as a retried Apply does, lands and approves nothing more.
		again := iw.book(t)
		iw.apply(t, manual.ID)
		require.Empty(t, bookDiff(t, again, iw.book(t)), "Apply again lands nothing")
		view, err = iw.alpha.GetPSPImport(t.Context(), manual.ID)
		require.NoError(t, err)
		require.Equal(t, billing.PSPImportProposals{Open: 1, Approved: 3, Superseded: 2}, view.Proposals, "Apply again approves nothing")
	})

	t.Run("OR-J38-S21/legacy-book-then-pull-provider-wins", func(t *testing.T) {
		iw := newImportWorld(t, "nmi")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		iw.nmi.AddPlan(nmimock.Plan{ID: "legacy23", Name: "Legacy", Amount: "23.00", Days: 30})
		iw.nmi.AddPlan(nmimock.Plan{ID: "current19", Name: "Current", Amount: "19.00", Days: 30})
		prices := iw.premium(t, "legacy23", "current19")
		schedule := iw.nmiMember(t, iw.alice.Email, "current19", "19.00", start)
		ended := iw.nmiMember(t, iw.bob.Email, "current19", "19.00", start)
		iw.nmi.DeleteSchedule(ended)
		// The book's paid-through is stale: NMI bills next later. The book
		// recorded each member's signup charge.
		stale, live := iw.clock.Now().Add(5*24*time.Hour), start.Add(30*24*time.Hour)
		res := iw.hostBookPaid(t, start.Add(24*time.Hour), []billing.DeclaredTransaction{iw.signup(t, schedule, 19_000_000), iw.signup(t, ended, 19_000_000)},
			billing.DeclaredSubscription{SourceID: "legacy-alice", Customer: customerOf(iw.alice), Price: prices["legacy23"].ID, Rail: "nmi", RailSubscriptionID: schedule,
				StartedAt: start.Add(5 * 24 * time.Hour), PaidThrough: &stale},
			billing.DeclaredSubscription{SourceID: "legacy-bob", Customer: customerOf(iw.bob), Price: prices["current19"].ID, Rail: "nmi", RailSubscriptionID: ended,
				StartedAt: start, PaidThrough: &live})
		require.ElementsMatch(t, []string{"legacy-alice", "legacy-bob"}, res.Imported, "%v", res.Reasons)
		require.Equal(t, "host", iw.held(t, schedule).Authority)

		imp := iw.manual(t, "nmi")
		open := iw.proposals(t, imp.ID)
		alice := subscriptionOf(t, iw, customerOf(iw.alice), schedule)
		correct := proposalOf(t, open, billing.ChangeCorrectSubscription, alice.ID.String())
		require.False(t, correct.Change.Effects.EndsAccess, "the same product keeps access")
		require.Equal(t, prices["current19"].ID.String(), correct.Change.To["price_id"])
		require.NotNil(t, correct.Change.To["schedule"])
		require.NotContains(t, correct.Change.To, "started_at", "a start its book recorded is never corrected to NMI's schedule date")
		bob := subscriptionOf(t, iw, customerOf(iw.bob), ended)
		cancel := proposalOf(t, open, billing.ChangeCancelSubscription, bob.ID.String())

		iw.apply(t, imp.ID)
		applied, err := iw.alpha.GetFinding(t.Context(), correct.ID)
		require.NoError(t, err)
		require.NotNil(t, applied.Resolution, "the apply left the correction unresolved; notes %q, evidence %v", deref(applied.Notes), applied.Evidence)
		require.Equal(t, "approved", *applied.Resolution, "notes %v, evidence %v", applied.Notes, applied.Evidence["resolution"])
		row := iw.held(t, schedule)
		require.Equal(t, prices["current19"].ID.String(), row.Price, "the provider's mapped price")
		require.Equal(t, "nmi_subscription:"+schedule, row.Schedule, "the provider's schedule terms")
		require.True(t, row.Started.Equal(start.Add(5*24*time.Hour)), "the recorded start stands: %s", row.Started)
		require.Equal(t, "provider", row.Authority)
		require.WithinDuration(t, stale, *row.PeriodEnd, time.Second, "the period moves only on a renewal charge; findings %s", iw.findingDump(t))
		require.Equal(t, "active", row.Status)
		require.Equal(t, "active", iw.held(t, ended).Status, "an ended schedule keeps access until a person approves")
		require.True(t, iw.entitled(t, customerOf(iw.bob), "member:premium"))

		out, err := iw.alpha.ApproveProposals(t.Context(), "end-bob-held", billing.ApproveProposalsParams{IDs: []billing.FindingID{cancel.ID}, Notes: "ended at NMI"})
		require.NoError(t, err)
		require.Equal(t, billing.ProposalHeld, out.Data[0].Outcome, "the kill switch holds an end of access")
		enableLifecycleMaintenance(t, iw.authorityWorld)
		out, err = iw.alpha.ApproveProposals(t.Context(), "end-bob", billing.ApproveProposalsParams{IDs: []billing.FindingID{cancel.ID}, Notes: "ended at NMI"})
		require.NoError(t, err)
		require.Equal(t, billing.ProposalApproved, out.Data[0].Outcome, "%+v", out.Data[0].Error)
		require.Equal(t, "canceled", iw.held(t, ended).Status)
		require.Equal(t, "provider", iw.held(t, ended).Authority, "approving a proposal hands the row to the provider")
		var grace, beyond int
		require.NoError(t, iw.pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT count(*) FILTER (WHERE source_type = 'grace'), count(*) FILTER (WHERE ends_at IS NULL OR ends_at > $3)
			FROM %s WHERE merchant_id = $1 AND customer_id = $2 AND deleted_at IS NULL AND revoked_at IS NULL`, iw.table("product_access")),
			iw.alpha.MerchantID().UUID(), customerOf(iw.bob).UUID(), live).Scan(&grace, &beyond))
		require.Zero(t, grace+beyond, "approving the cancel ends access at the paid-through date: %s", iw.accessDump(t, customerOf(iw.bob)))

		// Undoing Apply's approval run restores the corrected row's price. The
		// provider schedule it accepted stays: accepted schedule versions are
		// immutable.
		undo := func(args ...string) string {
			return hostCLI(t, iw.world, append([]string{"undo-run", "--merchant", "id:" + iw.alpha.MerchantID().String(), "--run", applied.ApprovalRunID.String()}, args...)...)
		}
		rows := regexp.MustCompile(`--expect-rows (\d+)`).FindStringSubmatch(undo())
		require.Len(t, rows, 2)
		undo("--apply", "--expect-rows", rows[1])
		row = iw.held(t, schedule)
		require.Equal(t, prices["legacy23"].ID.String(), row.Price, "undo restores the price")
		require.True(t, row.Started.Equal(start.Add(5*24*time.Hour)), "the start never moved: %s", row.Started)
		require.Equal(t, "nmi_subscription:"+schedule, row.Schedule, "the accepted provider schedule stays")
		require.True(t, iw.entitled(t, customerOf(iw.alice), "member:premium"))
	})

	t.Run("OR-J38-S22/pull-then-legacy-book-is-skipped", func(t *testing.T) {
		iw := newImportWorld(t, "nmi")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		iw.nmi.AddPlan(nmimock.Plan{ID: "current19", Name: "Current", Amount: "19.00", Days: 30})
		prices := iw.premium(t, "current19")
		schedule := iw.nmiMember(t, iw.alice.Email, "current19", "19.00", start)
		since := start.Add(-24 * time.Hour)
		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})
		iw.apply(t, imp.ID)
		require.Equal(t, "provider", iw.held(t, schedule).Authority)
		before := iw.book(t)

		older := start.Add(3 * 24 * time.Hour)
		carol := authtest.NewUser(t, iw.auth)
		// The member canceled before the book's as_of, access running to
		// the paid-through.
		decided := start.Add(12 * time.Hour)
		res := iw.hostBook(t, start.Add(24*time.Hour),
			billing.DeclaredSubscription{SourceID: "legacy-alice", Customer: customerOf(iw.alice), Price: prices["current19"].ID, Rail: "nmi", RailSubscriptionID: schedule,
				StartedAt: start, PaidThrough: &older, End: declaredEnd("user_canceled", &older, decided, false)})
		require.Equal(t, []string{"legacy-alice"}, res.Skipped)
		require.Equal(t, "provider_authority", res.Reasons["legacy-alice"])
		require.Equal(t, before, iw.book(t), "a host book never rewrites a provider row: row, schedule, charges and access")
		require.True(t, iw.entitled(t, customerOf(iw.alice), "member:premium"))

		paid := iw.clock.Now().Add(20 * 24 * time.Hour)
		// The book recorded carol's signup charge.
		signup := billing.DeclaredTransaction{RailSubscriptionID: "7000001", TransactionID: "8000000001", Type: "sale", Success: true, Amount: 19_000_000, Currency: "USD", OccurredAt: start}
		res = iw.hostBookPaid(t, iw.clock.Now(), []billing.DeclaredTransaction{signup}, billing.DeclaredSubscription{SourceID: "legacy-carol", Customer: customerOf(carol),
			Price: prices["current19"].ID, Rail: "nmi", RailSubscriptionID: "7000001", StartedAt: start, PaidThrough: &paid})
		require.Equal(t, []string{"legacy-carol"}, res.Imported, "%v", res.Reasons)
		require.Equal(t, "host", iw.held(t, "7000001").Authority, "a row new to OpenRails lands the host's")

		// A webhook converge reads the provider: the row is the provider's
		// from then on, and the next legacy book skips it.
		vault := iw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		iw.nmi.PutVault(nmimock.Vault{ID: vault, Card: nmimock.Card{Brand: "visa", Last4: "4242"}, Email: carol.Email})
		iw.nmi.AddSchedule(nmimock.Schedule{ID: "7000001", Vault: vault, Plan: "current19", Amount: "19.00", Days: 30, Created: start, NextBilling: paid})
		iw.nmiNotice(t, "evt_carol", "7000001")
		require.Eventually(t, func() bool { return iw.held(t, "7000001").Authority == "provider" }, 30*time.Second, 50*time.Millisecond)
		res = iw.hostBook(t, iw.clock.Now(), billing.DeclaredSubscription{SourceID: "legacy-carol", Customer: customerOf(carol), Price: prices["current19"].ID, Rail: "nmi",
			RailSubscriptionID: "7000001", StartedAt: start, PaidThrough: &older, End: declaredEnd("user_canceled", &older, older, false)})
		require.Equal(t, "provider_authority", res.Reasons["legacy-carol"])
		require.Equal(t, "active", iw.held(t, "7000001").Status)
	})

	t.Run("OR-J38-S23/legacy-row-landed-between-pull-and-apply-is-corrected-at-apply", func(t *testing.T) {
		iw := newImportWorld(t, "nmi")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		iw.nmi.AddPlan(nmimock.Plan{ID: "legacy23", Name: "Legacy", Amount: "23.00", Days: 30})
		iw.nmi.AddPlan(nmimock.Plan{ID: "current19", Name: "Current", Amount: "19.00", Days: 30})
		prices := iw.premium(t, "legacy23", "current19")
		schedule := iw.nmiMember(t, iw.alice.Email, "current19", "19.00", start)
		imp := iw.manual(t, "nmi")
		require.Equal(t, billing.PSPImportLinked, iw.records(t, imp.ID)[schedule].State)

		stale := start.Add(9 * 24 * time.Hour)
		res := iw.hostBookPaid(t, start.Add(24*time.Hour), []billing.DeclaredTransaction{iw.signup(t, schedule, 19_000_000)},
			billing.DeclaredSubscription{SourceID: "legacy-alice", Customer: customerOf(iw.alice), Price: prices["legacy23"].ID,
				Rail: "nmi", RailSubscriptionID: schedule, StartedAt: start.Add(5 * 24 * time.Hour), PaidThrough: &stale})
		require.Equal(t, []string{"legacy-alice"}, res.Imported, "%v", res.Reasons)

		recs := iw.apply(t, imp.ID)
		require.Equal(t, billing.PSPImportHeld, recs[schedule].State, "Apply finds it held, not landed twice: %v", deref(recs[schedule].Reason))
		require.Len(t, iw.subscriptions(t, customerOf(iw.alice)), 1)
		row := iw.held(t, schedule)
		require.Equal(t, prices["current19"].ID.String(), row.Price, "diffed and corrected at Apply")
		require.Equal(t, "nmi_subscription:"+schedule, row.Schedule)
		require.Equal(t, "provider", row.Authority)
	})

	t.Run("OR-J38-S24/reconcile-skips-rows-moved-since-the-pull", func(t *testing.T) {
		iw := newImportWorld(t, "nmi")
		start := openPeriod(iw)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.nmi.AddPlan(nmimock.Plan{ID: "silver", Name: "Silver", Amount: "10.00", Days: 30})
		iw.premium(t, "gold", "silver")
		schedule := iw.nmiMember(t, iw.alice.Email, "gold", "20.00", start)
		since := start.Add(-24 * time.Hour)
		first := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})
		iw.apply(t, first.ID)
		// NMI moved the schedule to another mapped plan and billed it.
		iw.nmi.EditSchedule(schedule, func(s *nmimock.Schedule) { s.Plan, s.Amount = "silver", "10.00" })
		iw.renewEarly(schedule)
		version := func() int64 {
			var v int64
			require.NoError(t, iw.pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT row_version FROM %s WHERE merchant_id = $1 AND rail_subscription_id = $2`, iw.table("subscriptions")),
				iw.alpha.MerchantID().UUID(), schedule).Scan(&v))
			return v
		}

		// The roster is read, then the history read fails. Meanwhile another
		// writer moves the row.
		iw.nmi.QueryUnavailable(true)
		imp, err := iw.alphaRemote.CreatePSPImport(t.Context(), billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			got, err := iw.alpha.GetPSPImport(t.Context(), imp.ID)
			return err == nil && got.PulledAt != nil
		}, 30*time.Second, 50*time.Millisecond)
		read := version()
		_, err = iw.pool.Exec(t.Context(), fmt.Sprintf(`UPDATE %s SET cancel_feedback = 'support note' WHERE merchant_id = $1 AND rail_subscription_id = $2`, iw.table("subscriptions")),
			iw.alpha.MerchantID().UUID(), schedule)
		require.NoError(t, err)
		require.Greater(t, version(), read)
		iw.nmi.QueryUnavailable(false)
		iw.await(t, imp.ID, billing.PSPImportPulled)

		open := iw.proposals(t, imp.ID)
		for _, f := range open {
			require.False(t, f.Change != nil && f.Change.Basis.RowVersion != nil, "no state change for a row moved since the roster read: %s", f.Change.Kind)
		}
		require.Zero(t, kinds(open)[billing.ChangeCorrectSubscription], "the plan move waits for the next reconcile")
		rec := iw.records(t, imp.ID)[schedule]
		require.Equal(t, billing.PSPImportHeld, rec.State)
		require.NotNil(t, rec.Reason, "row %+v; findings %s", iw.held(t, schedule), iw.findingDump(t))
		require.Equal(t, 1, kinds(open)[billing.ChangeRecordCharge], "its money facts are still proposed: %v", kinds(open))
		require.Contains(t, *rec.Reason, "changed after the pull read it")
	})

	t.Run("OR-J38-S25/product-change-waits-for-a-person", func(t *testing.T) {
		iw := newImportWorld(t, "stripe")
		iw.stripe.AddProduct("prod_basic", "Basic")
		iw.stripe.AddProduct("prod_pro", "Pro")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_basic", Product: "prod_basic", Amount: 999, Interval: "month"})
		iw.stripe.AddPrice(stripemock.Price{ID: "price_pro", Product: "prod_pro", Amount: 1999, Interval: "month"})
		prices := map[string]*billing.Price{}
		for rank, key := range []string{"basic", "pro"} {
			product, err := iw.alphaRemote.CreateProduct(t.Context(), billing.CreateProductParams{Key: key, DisplayName: key, TierGroup: new("membership"), TierRank: rank + 1, Entitlements: []string{"member:" + key}})
			require.NoError(t, err)
			prices[key], err = iw.alphaRemote.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: product.ID, Key: "stripe-" + key, PSP: "stripe", PriceID: "price_" + key})
			require.NoError(t, err)
		}
		start := iw.clock.Now().Add(-10 * 24 * time.Hour)
		customer := iw.stripe.AddCustomer(iw.alice.Email, "Alice", nil)
		sub := iw.stripe.AddSubscription(customer, "pm_alice", "price_basic", 999, start, start.AddDate(0, 1, 0))
		since := start.Add(-24 * time.Hour)
		first := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}, HistorySince: &since})
		iw.apply(t, first.ID)
		require.True(t, iw.entitled(t, customerOf(iw.alice), "member:basic"))

		// A move without a paid invoice for the new price proposes nothing.
		iw.stripe.PortalPriceChange(sub, "price_pro", 1999, 1000)
		writes := len(iw.stripe.Mutations(""))
		unpaid := iw.manual(t, "stripe")
		require.Zero(t, kinds(iw.proposals(t, unpaid.ID))[billing.ChangeCorrectSubscription])

		iw.stripe.PortalPriceChangePaid(sub, "price_pro", 1999, 1000)
		imp := iw.manual(t, "stripe")
		held := subscriptionOf(t, iw, customerOf(iw.alice), sub)
		correct := proposalOf(t, iw.proposals(t, imp.ID), billing.ChangeCorrectSubscription, held.ID.String())
		require.True(t, correct.Change.Effects.EndsAccess, "another product ends the old one's access")
		iw.apply(t, imp.ID)
		require.Equal(t, prices["basic"].ID, *subscriptionOf(t, iw, customerOf(iw.alice), sub).PriceID, "Apply leaves a product change open")
		require.Len(t, iw.proposals(t, imp.ID), 1)

		enableLifecycleMaintenance(t, iw.authorityWorld)
		out, err := iw.alpha.ApproveProposals(t.Context(), "move-alice", billing.ApproveProposalsParams{IDs: []billing.FindingID{correct.ID}})
		require.NoError(t, err)
		require.Equal(t, billing.ProposalApproved, out.Data[0].Outcome, "%+v", out.Data[0].Error)
		require.Equal(t, prices["pro"].ID, *subscriptionOf(t, iw, customerOf(iw.alice), sub).PriceID)
		var grace int
		require.NoError(t, iw.pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT count(*) FROM %s a JOIN %s p ON p.merchant_id = a.merchant_id AND p.id = a.product_id
			WHERE a.merchant_id = $1 AND a.customer_id = $2 AND a.source_type = 'grace' AND a.revoked_at IS NULL AND a.deleted_at IS NULL AND p.key = 'basic'`,
			iw.table("product_access"), iw.table("products")), iw.alpha.MerchantID().UUID(), customerOf(iw.alice).UUID()).Scan(&grace))
		require.Zero(t, grace, "the old product's grace is revoked: %s", iw.accessDump(t, customerOf(iw.alice)))
		require.Len(t, iw.stripe.Mutations(""), writes, "the pulls, Apply and the approval write nothing to Stripe")
	})

	t.Run("OR-J38-S26/reconcile-refuses-an-implausible-roster", func(t *testing.T) {
		iw := newImportWorld(t, "nmi")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.premium(t, "gold")
		var schedules []string
		for range 12 {
			u := authtest.NewUser(t, iw.auth)
			schedules = append(schedules, iw.nmiMember(t, u.Email, "gold", "20.00", start))
		}
		since := start.Add(-24 * time.Hour)
		first := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})
		iw.apply(t, first.ID)
		// Wrong credentials read another account: few schedules, another
		// plan list.
		for _, s := range schedules[1:] {
			iw.nmi.DeleteSchedule(s)
		}
		iw.nmi.AddPlan(nmimock.Plan{ID: "foreign", Name: "Foreign", Amount: "5.00", Days: 30})
		iw.nmi.RemovePlan("gold")
		iw.clock.Advance(time.Minute)
		imp, err := iw.alphaRemote.CreatePSPImport(t.Context(), billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}})
		require.NoError(t, err)
		got := iw.awaitFailed(t, imp.ID)
		require.Equal(t, billing.PSPImportRosterImplausible, *got.ErrorCode, "%v", got.Error)
		require.Empty(t, iw.proposals(t, imp.ID), "an implausible roster raises nothing")
		objects := iw.catalog(t, billing.ProviderCatalogListParams{PSP: "nmi"})
		require.Nil(t, objects["price:gold"].DeletedAt, "an implausible roster marks no plan gone")
		require.NotContains(t, objects, "price:foreign", "nor records the other account's")
		page, err := iw.alpha.ListProposals(t.Context(), billing.ProposalListParams{PageRequest: billing.PageRequest{Limit: 100}})
		require.NoError(t, err)
		require.Empty(t, page.Items)
	})

	t.Run("OR-J38-S27/proposal-routes-admit-a-person", func(t *testing.T) {
		iw := newImportWorld(t, "nmi")
		start := openPeriod(iw)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.premium(t, "gold")
		renewed := iw.nmiMember(t, iw.alice.Email, "gold", "20.00", start)
		gone := iw.nmiMember(t, iw.bob.Email, "gold", "20.00", start)
		since := start.Add(-24 * time.Hour)
		first := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})
		iw.apply(t, first.ID)
		iw.renewEarly(renewed)
		iw.nmi.DeleteSchedule(gone)
		imp := iw.manual(t, "nmi")

		// A later pull supersedes the first import: it is linked and applied
		// no more, and the later import keeps its proposals.
		raised := iw.proposals(t, imp.ID)
		_, err := iw.api.LinkPSPImport(t.Context(), first.ID, billing.LinkPSPImportParams{})
		require.ErrorIs(t, err, billing.ErrConflict, "relinking a superseded import")
		_, err = iw.alpha.ApplyPSPImport(t.Context(), first.ID)
		require.ErrorIs(t, err, billing.ErrConflict, "applying a superseded import")
		require.Equal(t, raised, iw.proposals(t, imp.ID))

		key := iw.alphaKey.Secret
		status, raw := iw.request(t, http.MethodGet, "/v1/merchant/proposals?pull_id="+imp.ID.String(), key, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var page billing.ListPage[billing.Finding]
		require.NoError(t, json.Unmarshal(raw, &page))
		require.NotEmpty(t, page.Items, "an API key lists proposals")
		charge := proposalOf(t, page.Items, billing.ChangeRecordCharge, "")
		cancel := proposalOf(t, page.Items, billing.ChangeCancelSubscription, "")

		approve := map[string]any{"ids": []string{charge.ID.String()}}
		for _, path := range []string{"/v1/merchant/proposals/approve", "/v1/merchant/proposals/dismiss", "/v1/merchant/psp-imports/" + imp.ID.String() + "/apply"} {
			status, raw = iw.request(t, http.MethodPost, path, key, map[string]any{"ids": []string{charge.ID.String()}, "notes": "automation"}, map[string]string{"Idempotency-Key": "key-" + path})
			require.Equal(t, http.StatusForbidden, status, "%s: %s", path, raw)
			require.Contains(t, string(raw), billing.CodePersonRequired)
		}
		status, raw = iw.request(t, http.MethodPost, "/v1/merchant/proposals/approve", iw.aliceToken, approve)
		require.Equal(t, http.StatusBadRequest, status, "approve needs an Idempotency-Key: %s", raw)
		var ids []string
		for range billing.MaxBatchItems + 1 {
			ids = append(ids, charge.ID.String())
		}
		status, _ = iw.request(t, http.MethodPost, "/v1/merchant/proposals/approve", iw.aliceToken, map[string]any{"ids": ids}, map[string]string{"Idempotency-Key": "too-many"})
		require.Equal(t, http.StatusBadRequest, status)
		status, raw = iw.request(t, http.MethodPost, "/v1/merchant/proposals/approve", iw.aliceToken, approve, map[string]string{"Idempotency-Key": "approve-charge"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var approved billing.ProposalResults
		require.NoError(t, json.Unmarshal(raw, &approved))
		require.Equal(t, billing.ProposalApproved, approved.Data[0].Outcome, "%+v", approved.Data[0].Error)
		status, again := iw.request(t, http.MethodPost, "/v1/merchant/proposals/approve", iw.aliceToken, approve, map[string]string{"Idempotency-Key": "approve-charge"})
		require.Equal(t, http.StatusOK, status)
		require.JSONEq(t, string(raw), string(again), "a replay answers the first response")
		status, raw = iw.request(t, http.MethodPost, "/v1/merchant/proposals/approve", iw.aliceToken, map[string]any{"ids": []string{cancel.ID.String()}}, map[string]string{"Idempotency-Key": "approve-charge"})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), billing.CodeIdempotencyKeyReused)

		status, raw = iw.request(t, http.MethodPost, "/v1/merchant/proposals/dismiss", iw.aliceToken, map[string]any{"ids": []string{cancel.ID.String()}})
		require.Equal(t, http.StatusBadRequest, status, "dismissing needs notes: %s", raw)
		status, raw = iw.request(t, http.MethodPost, "/v1/merchant/proposals/dismiss", iw.aliceToken, map[string]any{"ids": []string{cancel.ID.String()}, "notes": "kept by support"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var dismissed billing.ProposalResults
		require.NoError(t, json.Unmarshal(raw, &dismissed))
		require.Equal(t, billing.ProposalDismissed, dismissed.Data[0].Outcome)

		iw.nmi.QueryUnavailable(true)
		busy, err := iw.alphaRemote.CreatePSPImport(t.Context(), billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}})
		require.NoError(t, err)
		_, err = iw.alphaRemote.CreatePSPImport(t.Context(), billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}})
		status, code := refusalCode(t, err)
		require.Equal(t, http.StatusConflict, status)
		require.Equal(t, billing.CodePSPImportInProgress, code)
		require.ErrorIs(t, err, billing.ErrPSPImportInProgress)
		_, err = iw.alpha.CreatePSPImport(t.Context(), billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}})
		require.ErrorIs(t, err, billing.ErrPSPImportInProgress, "in-process too")
		require.Equal(t, billing.PSPImportPulling, busy.Status)
		iw.nmi.QueryUnavailable(false)
		iw.await(t, busy.ID, billing.PSPImportPulled)
		status, raw = iw.request(t, http.MethodPost, "/v1/merchant/psp-imports/"+busy.ID.String()+"/apply", iw.aliceToken, nil)
		require.Equal(t, http.StatusAccepted, status, "a person applies: %s", raw)
		iw.await(t, busy.ID, billing.PSPImportApplied)

		status, _ = iw.request(t, http.MethodPost, "/v1/merchant/psps/refresh", iw.aliceToken, nil)
		require.Equal(t, http.StatusMethodNotAllowed, status, "no refresh route: the pull is a PSP import (/psps/{id} takes no POST)")
		held := 0
		for _, r := range iw.records(t, busy.ID) {
			if r.State == billing.PSPImportHeld {
				held++
			}
		}
		require.Positive(t, held, "what OpenRails holds stays held")
	})

	t.Run("OR-J38-S71/proposal-cancel-holds-after-the-first-affected-target", func(t *testing.T) {
		iw := bootImportWorldDeclaring(t, true, func(w *world) {
			w.limits = func(l *destructive.Limits) { l.ActorPerHour = 1 }
		}, "nmi")
		iw.fleet.PeriodicJobs().Clear()
		iw.start(t)
		start := openPeriod(iw)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.premium(t, "gold")
		alice := iw.nmiMember(t, iw.alice.Email, "gold", "20.00", start)
		bob := iw.nmiMember(t, iw.bob.Email, "gold", "20.00", start)
		iw.nmiMember(t, "unlinked-roster@example.com", "gold", "20.00", start)
		first := iw.manual(t, "nmi")
		iw.apply(t, first.ID)
		aliceSub := subscriptionOf(t, iw, customerOf(iw.alice), alice)
		bobSub := subscriptionOf(t, iw, customerOf(iw.bob), bob)
		iw.nmi.DeleteSchedule(alice)
		iw.nmi.DeleteSchedule(bob)
		latest := iw.manual(t, "nmi")
		findings := iw.proposals(t, latest.ID)
		one := proposalOf(t, findings, billing.ChangeCancelSubscription, aliceSub.ID.String())
		two := proposalOf(t, findings, billing.ChangeCancelSubscription, bobSub.ID.String())
		enableLifecycleMaintenance(t, iw.authorityWorld)
		approve := func(key string, ids ...billing.FindingID) billing.ProposalResults {
			status, raw := iw.request(t, http.MethodPost, "/v1/merchant/proposals/approve", iw.aliceToken,
				billing.ApproveProposalsParams{IDs: ids}, map[string]string{"Idempotency-Key": key})
			require.Equal(t, http.StatusOK, status, string(raw))
			var results billing.ProposalResults
			require.NoError(t, json.Unmarshal(raw, &results))
			require.Len(t, results.Data, len(ids))
			return results
		}
		got := approve("approve-two-targets", one.ID, two.ID)
		require.Equal(t, billing.ProposalApproved, got.Data[0].Outcome, "%+v", got.Data[0].Error)
		require.Equal(t, billing.ProposalHeld, got.Data[1].Outcome, "%+v", got.Data[1].Error)
		require.Equal(t, billing.CodeDestructiveActionsHeld, got.Data[1].Error.Code)
		require.Equal(t, "canceled", iw.held(t, alice).Status)
		require.Equal(t, "active", iw.held(t, bob).Status)
		// A fresh HTTP key bypasses response replay and reaches proposal resolution.
		replay := approve("approve-first-again", one.ID)
		require.Equal(t, billing.ProposalAlreadyResolved, replay.Data[0].Outcome)
		var count int
		require.NoError(t, iw.pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT count(*) FROM %s WHERE merchant_id = $1 AND kind = 'cancel_subscription'`, iw.table("destructive_actions")), iw.alpha.MerchantID().UUID()).Scan(&count))
		require.Equal(t, 1, count, "only the applied cancellation spends the allowance")
	})

	t.Run("OR-J38-S28/a-dismissed-correction-is-never-applied", func(t *testing.T) {
		iw := newImportWorld(t, "nmi")
		start := openPeriod(iw)
		for _, p := range []nmimock.Plan{{ID: "legacy23", Name: "Legacy", Amount: "23.00", Days: 30}, {ID: "current19", Name: "Current", Amount: "19.00", Days: 30},
			{ID: "current17", Name: "Promo", Amount: "17.00", Days: 30}} {
			iw.nmi.AddPlan(p)
		}
		prices := iw.premium(t, "legacy23", "current19", "current17")
		schedule := iw.nmiMember(t, iw.alice.Email, "current19", "19.00", start)
		paid := start.AddDate(0, 0, 30)
		res := iw.hostBookPaid(t, start.Add(24*time.Hour), []billing.DeclaredTransaction{iw.signup(t, schedule, 19_000_000)},
			billing.DeclaredSubscription{SourceID: "legacy-alice", Customer: customerOf(iw.alice), Price: prices["legacy23"].ID,
				Rail: "nmi", RailSubscriptionID: schedule, StartedAt: start, PaidThrough: &paid})
		require.Equal(t, []string{"legacy-alice"}, res.Imported, "%v", res.Reasons)
		imp := iw.manual(t, "nmi")
		alice := subscriptionOf(t, iw, customerOf(iw.alice), schedule)
		correct := proposalOf(t, iw.proposals(t, imp.ID), billing.ChangeCorrectSubscription, alice.ID.String())
		out, err := iw.alpha.DismissProposals(t.Context(), billing.DismissProposalsParams{IDs: []billing.FindingID{correct.ID}, Notes: "the legacy price stands"})
		require.NoError(t, err)
		require.Equal(t, billing.ProposalDismissed, out.Data[0].Outcome)

		// NMI bills the next period: its record moves, the facts do not.
		iw.renewEarly(schedule)
		again := iw.manual(t, "nmi")
		iw.apply(t, again.ID)
		got, err := iw.alpha.GetFinding(t.Context(), correct.ID)
		require.NoError(t, err)
		require.Equal(t, "dismissed", deref(got.Resolution), "the same facts stay dismissed")
		require.Equal(t, prices["legacy23"].ID.String(), iw.held(t, schedule).Price)

		// NMI moves to another plan: the correction opens again, for a person.
		iw.nmi.EditSchedule(schedule, func(s *nmimock.Schedule) { s.Plan, s.Amount = "current17", "17.00" })
		third := iw.manual(t, "nmi")
		got, err = iw.alpha.GetFinding(t.Context(), correct.ID)
		require.NoError(t, err)
		require.Nil(t, got.Resolution, "other facts open it again")
		require.Equal(t, prices["current17"].ID.String(), got.Change.To["price_id"])
		iw.apply(t, third.ID)
		got, err = iw.alpha.GetFinding(t.Context(), correct.ID)
		require.NoError(t, err)
		require.Nil(t, got.Resolution, "Apply never approves a proposal a person dismissed")
		require.Equal(t, prices["legacy23"].ID.String(), iw.held(t, schedule).Price)
	})

	t.Run("OR-J38-S29/provider-refresh-leaves-a-pulls-proposals", func(t *testing.T) {
		iw := newImportWorld(t, "nmi")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		iw.nmi.AddPlan(nmimock.Plan{ID: "legacy23", Name: "Legacy", Amount: "23.00", Days: 30})
		iw.nmi.AddPlan(nmimock.Plan{ID: "current19", Name: "Current", Amount: "19.00", Days: 30})
		prices := iw.premium(t, "legacy23", "current19")
		schedule := iw.nmiMember(t, iw.alice.Email, "current19", "19.00", start)
		stale := iw.clock.Now().Add(5 * 24 * time.Hour)
		res := iw.hostBookPaid(t, start.Add(24*time.Hour), []billing.DeclaredTransaction{iw.signup(t, schedule, 19_000_000)},
			billing.DeclaredSubscription{SourceID: "legacy-alice", Customer: customerOf(iw.alice), Price: prices["legacy23"].ID,
				Rail: "nmi", RailSubscriptionID: schedule, StartedAt: start.Add(5 * 24 * time.Hour), PaidThrough: &stale})
		require.Equal(t, []string{"legacy-alice"}, res.Imported, "%v", res.Reasons)
		imp := iw.manual(t, "nmi")
		before := iw.pulled(t, imp.ID)
		require.Contains(t, before, string(billing.ChangeCorrectSubscription))

		// A provider outage leaves the requested refresh retryable. The same
		// job resumes between the pull and Apply when NMI comes back.
		iw.nmi.QueryUnavailable(true)
		job, err := iw.fleet.Insert(t.Context(), refreshMerchantJob{MerchantID: iw.alpha.MerchantID().UUID()}, &river.InsertOpts{Queue: "provider_refresh", MaxAttempts: 5})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			row, err := iw.fleet.JobGet(t.Context(), job.Job.ID)
			return err == nil && row.State == rivertype.JobStateRetryable
		}, 20*time.Second, 25*time.Millisecond)
		iw.nmi.QueryUnavailable(false)
		_, err = iw.fleet.JobRetry(t.Context(), job.Job.ID)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			row, err := iw.fleet.JobGet(t.Context(), job.Job.ID)
			return err == nil && row.State == rivertype.JobStateCompleted
		}, 30*time.Second, 25*time.Millisecond)
		require.Equal(t, before, iw.pulled(t, imp.ID), "the refresh leaves the pull's proposals")
		var engine int
		require.NoError(t, iw.pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT count(*) FROM %s WHERE merchant_id = $1 AND finding_type = 'pull.subscription.facts' AND pull_id IS NULL`,
			iw.table("reconciliation_findings")), iw.alpha.MerchantID().UUID()).Scan(&engine))
		require.Zero(t, engine, "the refresh proposes no fact corrections")

		iw.apply(t, imp.ID)
		changes := func(rows string) map[string]string {
			var list []struct {
				ID     string          `json:"id"`
				Change json.RawMessage `json:"change"`
			}
			require.NoError(t, json.Unmarshal([]byte(rows), &list))
			out := map[string]string{}
			for _, r := range list {
				out[r.ID] = string(r.Change)
			}
			return out
		}
		require.Equal(t, changes(before), changes(iw.pulled(t, imp.ID)), "Apply approves the changes the pull proposed")
		correct := proposalOf(t, iw.proposalsAll(t, imp.ID), billing.ChangeCorrectSubscription, subscriptionOf(t, iw, customerOf(iw.alice), schedule).ID.String())
		require.NotNil(t, correct.Resolution)
		require.Equal(t, "approved", *correct.Resolution, "notes %v", correct.Notes)
		require.Equal(t, prices["current19"].ID.String(), iw.held(t, schedule).Price)
	})

	t.Run("OR-J38-S35/correction-adopts-an-ended-rows-cancel-facts", func(t *testing.T) {
		iw := newImportWorld(t, "stripe")
		iw.stripe.AddProduct("prod_basic", "Basic")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_basic", Product: "prod_basic", Amount: 999, Interval: "month"})
		product, err := iw.alphaRemote.CreateProduct(t.Context(), billing.CreateProductParams{Key: "basic", DisplayName: "Basic", Entitlements: []string{"member:basic"}})
		require.NoError(t, err)
		price, err := iw.alphaRemote.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: product.ID, Key: "stripe-basic", PSP: "stripe", PriceID: "price_basic"})
		require.NoError(t, err)
		start := iw.clock.Now().Add(-10 * 24 * time.Hour)
		carol, dave := authtest.NewUser(t, iw.auth), authtest.NewUser(t, iw.auth)
		member := func(u authtest.User) string {
			return iw.stripe.AddSubscription(iw.stripe.AddCustomer(u.Email, u.Username, nil), "pm_"+u.ID, "price_basic", 999, start, start.AddDate(0, 1, 0))
		}
		subs := map[string]string{"alice": member(iw.alice), "bob": member(iw.bob), "carol": member(carol), "dave": member(dave)}
		customers := map[string]billing.CustomerID{"alice": customerOf(iw.alice), "bob": customerOf(iw.bob), "carol": customerOf(carol), "dave": customerOf(dave)}
		// Dave's legacy book has a chargeback; at Stripe, OpenRails' own
		// dispute cancel reads as requested.
		iw.stripe.CancelSubscription(subs["dave"])
		paid, disputed := start.AddDate(0, 1, 0), start.Add(24*time.Hour)
		_, err = iw.alpha.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: iw.clock.Now(), DefaultPSP: billing.PSPRef{Key: "stripe"},
			Customers: []billing.DeclaredCustomer{{Customer: customers["dave"]}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "legacy-dave", Customer: customers["dave"], Price: price.ID, Rail: "stripe", RailSubscriptionID: subs["dave"],
				StartedAt: start, PaidThrough: &paid, End: declaredEnd("chargeback", &paid, disputed, false)}}})
		require.NoError(t, err)
		since := start.Add(-24 * time.Hour)
		iw.apply(t, iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}, HistorySince: &since}).ID)
		require.True(t, iw.entitled(t, customers["alice"], "member:basic"))

		// At Stripe: Alice cancels; Bob's subscription ends in a dispute;
		// Carol asked to cancel, then went unpaid, so Stripe has not ended
		// it. OpenRails hears two days later and records each end as the
		// provider's, that day.
		canceledAt := time.Unix(int64(iw.stripe.CancelSubscription(subs["alice"])["canceled_at"].(float64)), 0).UTC()
		iw.stripe.EndSubscription(subs["bob"], "payment_disputed")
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
			require.NoError(t, iw.pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT cancel_type, canceled_at FROM %s WHERE merchant_id = $1 AND rail_subscription_id = $2`, iw.table("subscriptions")),
				iw.alpha.MerchantID().UUID(), subs[who]).Scan(&f.Kind, &f.At))
			f.At = f.At.UTC()
			return f
		}
		before := map[string]facts{}
		for who := range subs {
			before[who] = cancel(who)
		}
		require.Equal(t, map[string]string{"alice": "provider", "bob": "provider", "carol": "provider", "dave": "chargeback"},
			map[string]string{"alice": before["alice"].Kind, "bob": before["bob"].Kind, "carol": before["carol"].Kind, "dave": before["dave"].Kind})
		require.False(t, before["alice"].At.Truncate(24*time.Hour).Equal(canceledAt.Truncate(24*time.Hour)), "recorded on another day: %s", before["alice"].At)
		accessColumns := func(who string) string {
			var out string
			require.NoError(t, iw.pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT jsonb_build_object('status', status, 'price_id', price_id, 'product_id', product_id,
				'current_period_starts_at', current_period_starts_at, 'current_period_ends_at', current_period_ends_at, 'ended_at', ended_at)::text
				FROM %s WHERE merchant_id = $1 AND rail_subscription_id = $2`, iw.table("subscriptions")), iw.alpha.MerchantID().UUID(), subs[who]).Scan(&out))
			return out
		}
		rows, access := map[string]string{}, map[string]string{}
		for who := range subs {
			rows[who], access[who] = accessColumns(who), iw.accessDump(t, customers[who])
		}
		writes := len(iw.stripe.Mutations(""))

		imp := iw.manual(t, "stripe")
		open := iw.proposals(t, imp.ID)
		correct := proposalOf(t, open, billing.ChangeCorrectSubscription, subscriptionOf(t, iw, customers["alice"], subs["alice"]).ID.String())
		require.False(t, correct.Change.Effects.EndsAccess, "cancel facts are metadata")
		require.Equal(t, "user", correct.Change.To["cancel_type"])
		require.Equal(t, canceledAt.Format(time.RFC3339), correct.Change.To["canceled_at"])
		require.Equal(t, 1, kinds(open)[billing.ChangeCorrectSubscription],
			"no correction moves a row into or out of a chargeback, and an unpaid subscription has not ended: %s", iw.findingDump(t))
		iw.apply(t, imp.ID)
		applied, err := iw.alpha.GetFinding(t.Context(), correct.ID)
		require.NoError(t, err)
		require.NotNil(t, applied.Resolution, "Apply approves it as a correction: %s, notes %v, %v", applied.Status, deref(applied.Notes), applied.Evidence["resolution"])
		require.Equal(t, "approved", *applied.Resolution, "notes %v", deref(applied.Notes))
		settle(t, iw.fleet, kindConverge, "openrails.customer_converge")
		require.Equal(t, facts{"user", canceledAt}, cancel("alice"), "the provider's cancel kind and date")
		for who := range subs {
			if who != "alice" {
				require.Equal(t, before[who], cancel(who), "%s keeps its cancel", who)
			}
			require.Equal(t, rows[who], accessColumns(who), "%s: status, period and end stand", who)
			require.Equal(t, access[who], iw.accessDump(t, customers[who]), "%s: access stays byte-identical", who)
		}
		require.Len(t, iw.stripe.Mutations(""), writes, "the pull, Apply and the correction write nothing to Stripe")

		again := iw.manual(t, "stripe")
		require.Zero(t, kinds(iw.proposals(t, again.ID))[billing.ChangeCorrectSubscription], "the adopted facts agree")
	})
}

// pulled is what one import's pull proposed, as stored.
func (iw *importWorld) pulled(t *testing.T, pull billing.PSPImportID) string {
	t.Helper()
	var out string
	require.NoError(t, iw.pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT COALESCE(jsonb_agg(jsonb_build_object('id', id, 'status', status, 'change', change,
		'digest', evidence_digest, 'updated_at', updated_at) ORDER BY id), '[]')::text FROM %s WHERE merchant_id = $1 AND pull_id = $2`, iw.table("reconciliation_findings")),
		iw.alpha.MerchantID().UUID(), pull.UUID()).Scan(&out))
	return out
}

// proposalsAll are one import's proposals in any status.
func (iw *importWorld) proposalsAll(t *testing.T, pull billing.PSPImportID) []billing.Finding {
	t.Helper()
	var out []billing.Finding
	for _, status := range []billing.FindingStatus{"reconcile_required", "requires_review", "fixed", "ignored"} {
		page, err := iw.alpha.ListProposals(t.Context(), billing.ProposalListParams{Pull: pull, Status: status, PageRequest: billing.PageRequest{Limit: 100}})
		require.NoError(t, err)
		out = append(out, page.Items...)
	}
	return out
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

// accessDump lists a customer's access windows, for a failure message.
func (iw *importWorld) accessDump(t *testing.T, customer billing.CustomerID) string {
	t.Helper()
	var out string
	require.NoError(t, iw.pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT COALESCE(jsonb_agg(to_jsonb(a))::text, '[]') FROM %s a WHERE a.merchant_id = $1 AND a.customer_id = $2`,
		iw.table("product_access")), iw.alpha.MerchantID().UUID(), customer.UUID()).Scan(&out))
	return out
}

// bookDiff names each field of each row that differs between two books.
func bookDiff(t *testing.T, a, b string) []string {
	t.Helper()
	var before, after map[string][]map[string]any
	require.NoError(t, json.Unmarshal([]byte(a), &before))
	require.NoError(t, json.Unmarshal([]byte(b), &after))
	var out []string
	for table, rows := range after {
		was := map[string]map[string]any{}
		for _, r := range before[table] {
			was[fmt.Sprint(r["id"], r["subscription_id"], r["accepted_version"])] = r
		}
		if len(rows) != len(before[table]) {
			out = append(out, fmt.Sprintf("%s: %d rows, was %d", table, len(rows), len(before[table])))
		}
		for _, r := range rows {
			old, ok := was[fmt.Sprint(r["id"], r["subscription_id"], r["accepted_version"])]
			if !ok {
				out = append(out, fmt.Sprintf("%s: new row %v %v %v %v", table, r["id"], r["transaction_id"], r["source_type"], r["created_at"]))
				continue
			}
			for k, v := range r {
				if fmt.Sprint(v) != fmt.Sprint(old[k]) {
					out = append(out, fmt.Sprintf("%s %v.%s: %v -> %v", table, r["id"], k, old[k], v))
				}
			}
		}
	}
	return out
}

// findingDump lists every finding, for a failure message.
func (iw *importWorld) findingDump(t *testing.T) string {
	t.Helper()
	var out string
	require.NoError(t, iw.pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT COALESCE(string_agg(finding_type || ' ' || status || ' ' || COALESCE(resolution, '-') || ' ' ||
		COALESCE(change->>'kind', '-') || ' ' || COALESCE(change->'to'->>'transition', '') || ' notes=' || COALESCE(operator_notes, '') || ' ' || left(COALESCE(evidence::text, ''), 120), E'\n'), '') FROM %s WHERE merchant_id = $1`,
		iw.table("reconciliation_findings")), iw.alpha.MerchantID().UUID()).Scan(&out))
	return out
}

// awaitFailed is the import once its job failed.
func (iw *importWorld) awaitFailed(t *testing.T, id billing.PSPImportID) *billing.PSPImport {
	t.Helper()
	var got *billing.PSPImport
	require.Eventually(t, func() bool {
		imp, err := iw.alpha.GetPSPImport(t.Context(), id)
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
			declaration.PSPs = billing.PSPs{"ccbill": importCCBillPSP("0001", "critical-password")}
			setCfgMerchant(&w.cfg, "alpha", declaration)
		})
		customer := customerOf(a.alice)
		product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "comp", DisplayName: "Comp", Entitlements: []string{"comp:read"}})
		require.NoError(t, err)
		start := a.clock.Now().UTC().Truncate(time.Microsecond)
		native, err := a.alpha.CreateProductAccess(t.Context(), "native-staff", []billing.CreateProductAccessParams{{CustomerID: customer, ProductID: product.ID, Reason: billing.GrantReasonStaff}})
		require.NoError(t, err)
		require.Len(t, native, 1)
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		// Purchase/subscription sources can share a textual id with a comp.
		require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			ledger := grants.New(database.NewWithPgxTx(tx).Gen(ctx), a.alpha.MerchantID().UUID())
			for _, source := range []grants.SourceType{grants.Purchase, grants.Subscription} {
				g, _, err := ledger.GrantAccessOnce(ctx, grants.GrantInput{Customer: customer.UUID(), Product: ptr(product.ID.UUID()), Source: source, SourceID: "legacy-comp", StartsAt: start})
				if err != nil {
					return err
				}
				if err := ledger.MaterializeGrant(ctx, g); err != nil {
					return err
				}
			}
			// A root made by the old importer has no import metadata.
			_, _, err := ledger.GrantProduct(ctx, customer.UUID(), product.ID.UUID(), "old-import", start, ptr(start.Add(time.Hour)), "import", grants.ReasonImport, nil)
			return err
		}))
		state := func(nativeOnly bool) string {
			t.Helper()
			var result string
			filter := ""
			if nativeOnly {
				filter = " AND g.actor IS DISTINCT FROM 'import'"
			}
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT COALESCE(jsonb_agg(jsonb_build_object('grant', g, 'access', pa) ORDER BY g.id), '[]')::text FROM "+pgx.Identifier{a.schema, "grants"}.Sanitize()+" g LEFT JOIN "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" pa ON pa.merchant_id=g.merchant_id AND pa.grant_id=g.id WHERE g.merchant_id=$1"+filter, a.alpha.MerchantID().UUID()).Scan(&result))
			return result
		}
		nativeBefore := state(true)
		decl := billing.DeclaredAdminGrant{Customer: customer, Product: product.ID, SourceID: "legacy-comp", StartsAt: start, EndsAt: ptr(start.Add(24 * time.Hour))}
		book := billing.DeclaredBilling{AsOf: start.Add(2 * time.Hour), AdminGrants: []billing.DeclaredAdminGrant{decl}}
		res, err := a.alphaRemote.ImportBilling(t.Context(), book)
		require.NoError(t, err)
		require.Equal(t, []string{decl.SourceID}, res.Imported)
		// Removal travels through the public HTTP contract without a window.
		book.AsOf = start.Add(3 * time.Hour)
		book.AdminGrants[0] = billing.DeclaredAdminGrant{Customer: customer, Product: product.ID, SourceID: decl.SourceID, Removed: true}
		_, err = a.alphaRemote.ImportBilling(t.Context(), book)
		require.NoError(t, err)
		require.Equal(t, nativeBefore, state(true), "staff, purchase and subscription grants and windows remain identical")
		// An old-format imported grant can be extended after expiry.
		decl.SourceID = "old-import"
		book.AdminGrants[0] = decl
		_, err = a.alphaRemote.ImportBilling(t.Context(), book)
		require.NoError(t, err)
		before := state(false)
		for _, refused := range []billing.DeclaredAdminGrant{
			{Customer: customer, Product: product.ID, SourceID: native[0].SourceID, Removed: true},
			{Customer: customer, Product: product.ID, SourceID: native[0].SourceID, StartsAt: start},
			{Customer: customerOf(a.bob), Product: product.ID, SourceID: "old-import", StartsAt: start},
			{Customer: customer, Product: billing.ProductID(uuid.New()), SourceID: "old-import", StartsAt: start},
		} {
			res, err := a.alphaRemote.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: start.Add(4 * time.Hour), AdminGrants: []billing.DeclaredAdminGrant{refused}})
			require.NoError(t, err)
			require.Equal(t, []string{refused.SourceID}, res.Blocked)
			require.NotEmpty(t, res.Reasons[refused.SourceID])
			require.Empty(t, res.Imported)
			require.Empty(t, res.Skipped)
			require.Equal(t, before, state(false), "refusal changes neither the source nor its projection")
		}
		for _, invalid := range []billing.DeclaredAdminGrant{
			{Customer: customer, Product: product.ID, SourceID: "invalid-window", StartsAt: start, EndsAt: &start},
			{Product: product.ID, SourceID: "removed-without-customer", Removed: true},
			{Customer: customer, SourceID: "removed-without-product", Removed: true},
			{Customer: customer, Product: product.ID, Removed: true},
		} {
			// A valid row sorts first: a malformed book rolls it back too.
			valid := decl
			valid.SourceID = "a-rolled-back"
			_, err := a.alphaRemote.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: start.Add(4 * time.Hour), AdminGrants: []billing.DeclaredAdminGrant{valid, invalid}})
			require.ErrorIs(t, err, billing.ErrInvalid)
			require.Equal(t, before, state(false))
		}
		_, err = a.alphaRemote.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: start.Add(4 * time.Hour), AdminGrants: []billing.DeclaredAdminGrant{decl, decl}})
		require.ErrorIs(t, err, billing.ErrInvalid)
		require.Equal(t, before, state(false))
		// Merchant scoping permits the same source id in another merchant.
		otherProduct, err := a.beta.CreateProduct(t.Context(), billing.CreateProductParams{Key: "comp", DisplayName: "Comp"})
		require.NoError(t, err)
		other := decl
		other.Product = otherProduct.ID
		_, err = a.betaRemote.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: start, AdminGrants: []billing.DeclaredAdminGrant{other}})
		require.NoError(t, err)
		require.Equal(t, before, state(false))
		// One refused source must not roll back a subscription or another comp.
		price, err := a.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: product.ID, Key: "recurring-comp", PSP: "ccbill", FlexID: "681cb38f-afb9-4665-931f-2b896072178a", RecurringBillingOptionID: "0000000023", UnitAmount: ptr(int64(1_000_000)), Currency: "USD", BillingIntervalHours: ptr(24 * 30)})
		require.NoError(t, err)
		valid := decl
		valid.SourceID = "a-valid-comp"
		valid.Customer = customerOf(a.bob)
		refused := decl
		refused.SourceID = native[0].SourceID
		mixed := billing.DeclaredBilling{AsOf: start.Add(4 * time.Hour), DefaultPSP: billing.PSPRef{Key: "ccbill"},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "valid-subscription", Customer: customer, Price: price.ID, Rail: "ccbill", RailSubscriptionID: "0112233445", StartedAt: start, PaidThrough: ptr(start.Add(30 * 24 * time.Hour))}},
			AdminGrants:   []billing.DeclaredAdminGrant{valid, refused}}
		res, err = a.alphaRemote.ImportBilling(t.Context(), mixed)
		require.NoError(t, err)
		require.Equal(t, []string{valid.SourceID, "valid-subscription"}, res.Imported, "result: %+v", res)
		require.Equal(t, []string{refused.SourceID}, res.Blocked)
		require.Contains(t, res.Reasons[refused.SourceID], "non-import grant")
		require.Empty(t, res.Skipped)
		var subscriptions, compWindows, subscriptionWindows int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id=$1 AND rail_subscription_id='0112233445'", a.alpha.MerchantID().UUID()).Scan(&subscriptions))
		require.Equal(t, 1, subscriptions)
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FILTER (WHERE source_type='grant' AND source_id=$2), count(*) FILTER (WHERE source_type='subscription') FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" WHERE merchant_id=$1 AND deleted_at IS NULL AND revoked_at IS NULL", a.alpha.MerchantID().UUID(), valid.SourceID).Scan(&compWindows, &subscriptionWindows))
		require.Equal(t, 1, compWindows)
		require.Equal(t, 2, subscriptionWindows, "the original synthetic window and the book's subscription both remain")
		beforeReplay := state(false)
		res, err = a.alphaRemote.ImportBilling(t.Context(), mixed)
		require.NoError(t, err)
		require.Empty(t, res.Imported)
		require.Equal(t, []string{valid.SourceID, "valid-subscription"}, res.Skipped)
		require.Equal(t, []string{refused.SourceID}, res.Blocked)
		require.Equal(t, beforeReplay, state(false))

		// The host's declaration wins over a staff revoke: even an identical
		// window is re-granted at the later AsOf, then replays without new rows.
		a.clock.Advance(5 * time.Hour)
		access, err := a.alphaRemote.ListProductAccess(t.Context(), billing.ProductAccessListParams{CustomerIDs: []billing.CustomerID{valid.Customer}})
		require.NoError(t, err)
		require.Len(t, access.Items, 1)
		require.NoError(t, a.alphaRemote.RevokeProductAccess(t.Context(), access.Items[0].ID, billing.RevokeProductAccessParams{Reason: "staff ended imported comp"}))
		check := func(at time.Time, allowed bool) {
			t.Helper()
			got, err := a.alphaRemote.CheckEntitlements(t.Context(), billing.CheckEntitlementsParams{CustomerID: valid.Customer, Entitlements: []string{"comp:read"}, At: at})
			require.NoError(t, err)
			require.Equal(t, allowed, got.Entitlements["comp:read"])
		}
		check(start.Add(5*time.Hour+time.Minute), false)
		redeclared := billing.DeclaredBilling{AsOf: start.Add(6 * time.Hour), AdminGrants: []billing.DeclaredAdminGrant{valid}}
		res, err = a.alphaRemote.ImportBilling(t.Context(), redeclared)
		require.NoError(t, err)
		require.Equal(t, []string{valid.SourceID}, res.Imported)
		require.Empty(t, res.Blocked)
		check(start.Add(5*time.Hour+time.Minute), false)
		check(redeclared.AsOf, true)
		beforeReplay = state(false)
		res, err = a.alphaRemote.ImportBilling(t.Context(), redeclared)
		require.NoError(t, err)
		require.Equal(t, []string{valid.SourceID}, res.Skipped)
		require.Equal(t, beforeReplay, state(false))
	})
	t.Run("OR-J27-S12/imported-grant-concurrent-and-lost-response-replay", func(t *testing.T) {
		w := newWorld(t)
		product, err := w.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "comp", DisplayName: "Comp"})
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
				go func() { <-ready; result, err := w.alpha.ImportBilling(t.Context(), book); out <- outcome{result, err} }()
			}
			close(ready)
			changed, skipped := 0, 0
			for range 2 {
				o := <-out
				require.NoError(t, o.err)
				changed += len(o.result.Imported)
				skipped += len(o.result.Skipped)
			}
			require.Equal(t, 1, changed)
			require.Equal(t, 1, skipped)
		}
		book.AsOf = start.Add(2 * time.Hour)
		book.AdminGrants[0].Removed = true
		lost := errors.New("lost import response")
		remove := failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
			if site.Point == failpoint.Committed && site.Kind == "billing_import" {
				return lost
			}
			return nil
		})
		t.Cleanup(remove)
		_, err = w.alpha.ImportBilling(t.Context(), book)
		var failure *billing.StatusError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, http.StatusInternalServerError, failure.Status)
		remove()
		res, err := w.alpha.ImportBilling(t.Context(), book)
		require.NoError(t, err)
		require.Empty(t, res.Imported)
		require.Equal(t, []string{decl.SourceID}, res.Skipped)
		var count int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "grants"}.Sanitize()).Scan(&count))
		require.Equal(t, 4, count, "one root, one supersede/replacement, one removal")
	})
}
