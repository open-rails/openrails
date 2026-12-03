//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// orphanTypes are the findings whose records are provider facts OpenRails
// cannot place, one finding per cause.
var orphanTypes = []string{"catalog.price.unmapped", "life.charge.unknown", "life.customer.unlinked", "life.subscription.unknown"}

// orphan is one open orphan record: its finding's type and cause, and what
// it keeps.
type orphan struct {
	Type     string
	Cause    string
	Subject  string
	Evidence map[string]any
}

// openOrphans are alpha's open orphan records, by the provider reference
// their subject names (a subscription's, a price's, an event's).
func openOrphans(t *testing.T, w *world) map[string]orphan {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT r.finding_type, f.cause_key, r.subject_key, r.evidence FROM "+pgx.Identifier{w.schema, "operator_finding_records"}.Sanitize()+
		" r JOIN "+pgx.Identifier{w.schema, "operator_findings"}.Sanitize()+" f ON f.merchant_id = r.merchant_id AND f.id = r.finding_id"+
		" WHERE r.merchant_id = $1 AND r.cleared_at IS NULL AND r.finding_type = ANY($2)", w.alpha.MerchantID().UUID(), orphanTypes)
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]orphan{}
	for rows.Next() {
		var o orphan
		var raw []byte
		require.NoError(t, rows.Scan(&o.Type, &o.Cause, &o.Subject, &raw))
		require.NoError(t, json.Unmarshal(raw, &o.Evidence))
		out[subjectRef(o.Subject)] = o
	}
	require.NoError(t, rows.Err())
	return out
}

// causeRef is the provider reference a cause key names last
// (price.unmapped:<psp>:<ref>), else the key.
func causeRef(key string) string {
	parts := strings.SplitN(key, ":", 3)
	if len(parts) == 3 {
		if _, err := uuid.Parse(parts[1]); err == nil {
			return parts[2]
		}
	}
	return key
}

// subjectRef is the provider reference an orphan record's subject names
// (subscription:<ref>), else the subject.
func subjectRef(subject string) string {
	for _, kind := range []string{"subscription:", "price:", "event:", "transaction:"} {
		if ref, ok := strings.CutPrefix(subject, kind); ok {
			return ref
		}
	}
	return subject
}

// TestOrphans is journey J62's provider facts with no home: each is a record
// of its cause's finding, placed again when the cause is released.
func TestOrphans(t *testing.T) {
	t.Run("OR-J62-S09/mapping-a-price-lands-its-orphaned-subscriptions-and-clears-its-import-records", func(t *testing.T) {
		tw := newTrailWorld(t, "nmi")
		tw.nmi.AddPlan(nmimock.Plan{ID: "silver", Name: "Silver", Amount: "10.00", Days: 30})

		// Bob's schedule on the unmapped plan is staged by an import that
		// links his vault: its Apply cannot land it, so the record waits in
		// the import, and the import, applied, hands it to its orphans.
		bobVault := tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"})
		staged := tw.nmiSchedule(t, bobVault, "silver", "10.00")
		imp := tw.pulled(t, "nmi")
		recs := tw.records(t, imp.ID)
		require.NoError(t, tw.link(t, imp.ID, billing.LinkPSPImportParams{Links: []billing.PSPImportLink{{Record: recs[bobVault].ID, Customer: new(customerOf(tw.bob))}}}))
		recs = tw.apply(t, imp.ID)
		require.Equal(t, billing.PSPImportBlocked, recs[staged].State, "its plan is unmapped")
		require.NotNil(t, recs[staged].Customer, "it keeps its customer while it waits")
		require.Equal(t, "catalog.price.unmapped", tw.orphan(t, staged).Type, "the applied import hands it over")

		// Alice's schedule on the same plan arrives by webhook: one cause,
		// one finding, two records.
		aliceVault := tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "2222"})
		tw.ownVault(t, customerOf(tw.alice), aliceVault)
		live := tw.nmiSchedule(t, aliceVault, "silver", "10.00")
		nmiNotice(t, tw.server.URL, "evt_live", "recurring.subscription.add", map[string]any{"subscription_id": live})
		completedOnce(t, tw.fleet, kindConverge)
		cause := "price.unmapped:" + tw.psp(t, "nmi").UUID().String() + ":silver"
		for _, ref := range []string{staged, live} {
			require.Equal(t, cause, tw.orphan(t, ref).Cause)
		}
		finding := tw.findings(t, "catalog.price.unmapped")["silver"]
		require.EqualValues(t, 2, finding.SubjectCount)
		require.Empty(t, tw.subscriptions(t, customerOf(tw.bob)))
		require.Empty(t, tw.subscriptions(t, customerOf(tw.alice)))

		// Mapping the plan places both and returns the import's record to
		// its review queue.
		product, err := invoke[*billing.Product](t.Context(), tw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "silver", DisplayName: "Silver", Entitlements: []string{"member:silver"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), tw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-silver", PSP: "nmi", PlanID: "silver"})
		require.NoError(t, err)
		completedOnce(t, tw.fleet, kindPlace, kindConverge)
		for _, who := range []billing.CustomerID{customerOf(tw.bob), customerOf(tw.alice)} {
			awaitActive(t, tw, who)
			subs := tw.subscriptions(t, who)
			require.Len(t, subs, 1)
			require.Equal(t, price.ID, *subs[0].PriceID)
			require.True(t, tw.entitled(t, who, "member:silver"))
		}
		require.Empty(t, tw.orphans(t), "each landed and its record cleared")
		require.NotNil(t, tw.findings(t, "catalog.price.unmapped")["silver"].ResolvedAt, "the finding closes with its last record")
		// Mapping returned the import's record to linked; the placement's
		// adoption landed it as that record, which its read settled.
		require.Equal(t, billing.PSPImportRead, tw.records(t, imp.ID)[staged].State, "the import's record waits no longer")
	})

	t.Run("OR-J62-S10/a-stripe-dispute-on-an-unknown-charge-attaches-when-the-charge-appears", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_gold", "Gold")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		tw.mapStripe(t, tw.stripeProduct(t, "gold", "member:gold"), "stripe-gold", "price_gold")
		start := tw.clock.Now().Add(-time.Hour)
		customer := tw.stripe.AddCustomer(tw.alice.Email, "Alice", nil)
		sub := tw.stripe.AddSubscription(customer, "pm_alice", "price_gold", 1500, start, start.AddDate(0, 1, 0))
		tw.stripe.TagSubscription(sub, "user_id", tw.alice.ID, start)
		charge := tw.stripe.LatestCharge(sub)

		// The dispute arrives before OpenRails records the charge, its
		// evidence naming the cardholder.
		dispute := "dp_before_charge"
		tw.send(t, "charge.dispute.created", stripemock.Object{"id": dispute, "object": "dispute", "amount": int64(1500), "currency": "usd", "charge": charge,
			"status": "needs_response", "reason": "fraudulent", "created": tw.clock.Now().Unix(),
			"evidence": map[string]any{"customer_email_address": "kept-cardholder@example.com", "customer_name": "Kept Cardholder",
				"billing_address": "1 Kept Street", "customer_purchase_ip": "203.0.113.9"},
			"payment_method_details": map[string]any{"type": "card", "card": map[string]any{"brand": "visa", "case_type": "chargeback", "network_reason_code": "10.4"}}})
		o := tw.orphan(t, dispute)
		require.Equal(t, "life.charge.unknown", o.Type)
		require.Equal(t, charge, causeRef(o.Cause))
		require.Nil(t, disputePayment(t, tw.world, dispute), "recorded on no charge")
		kept, err := json.Marshal(o.Evidence)
		require.NoError(t, err)
		for _, personal := range []string{"kept-cardholder@example.com", "Kept Cardholder", "1 Kept Street", "203.0.113.9"} {
			require.NotContains(t, string(kept), personal, "a kept event holds no one's details")
		}

		// The charge is recorded: the dispute applies as it would have.
		tw.invoicePaid(t, sub)
		completedOnce(t, tw.fleet, kindConverge)
		var paid uuid.UUID
		require.NoError(t, tw.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{tw.schema, "payments"}.Sanitize()+" WHERE merchant_id = $1 AND transaction_id = $2",
			tw.alpha.MerchantID().UUID(), charge).Scan(&paid), "the charge is recorded")
		require.Eventually(t, func() bool {
			got := disputePayment(t, tw.world, dispute)
			return got != nil && *got == paid
		}, 30*time.Second, 50*time.Millisecond, "the dispute attaches to its charge")
		require.Eventually(t, func() bool {
			read, err := tw.alpha.Payments().Get(t.Context(), billing.PaymentID(paid))
			return err == nil && len(read.Refunds) == 1
		}, 30*time.Second, 50*time.Millisecond, "its chargeback reverses the charge once")
		// The placement clears the record after the replay commits.
		require.Eventually(t, func() bool { return len(tw.orphans(t)) == 0 }, 30*time.Second, 50*time.Millisecond, "the kept event clears once placed")
		require.NotNil(t, tw.findings(t, "life.charge.unknown")[charge].ResolvedAt)
	})

	t.Run("OR-J62-S11/an-unknown-object-webhook-past-its-race-is-kept-and-placed-later", func(t *testing.T) {
		a, _, lines, page := ccbillMembership(t)
		fleet := quietFleet(t, a.world)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: lines, ExpectedTotal: ptr(int64(10_000_000)),
			Payment: &billing.PaymentParams{PSPID: &page, ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "ccbill-raced-page"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		reservation := ccbillReservation(t, raw)
		subscription, sale := "0778899001122334499", "0812233445566778899"

		// CCBill voids the sale before it announces it: the void is answered
		// and kept, with no person asked while the sale may still come.
		status, body := ccbillNotice(t, a, "Void", map[string]any{"subscriptionId": subscription, "transactionId": sale, "amount": "10.00", "currencyCode": "840", "reason": "voided"})
		require.Equal(t, http.StatusOK, status, body)
		kept := openOrphans(t, a.world)
		require.Len(t, kept, 1)
		o, ok := kept[ccbillEventKey(t, kept)]
		require.True(t, ok)
		require.Equal(t, "life.subscription.unknown", o.Type)
		require.Equal(t, strings.TrimLeft(subscription, "0"), causeRef(o.Cause))
		f := causeFinding(t, a.alpha, "life.subscription.unknown")
		require.Equal(t, billing.FindingStatus("reconcile_required"), f.Status, "within its race no person is asked")

		// Its race over with the sale still unknown, a person is asked.
		advanceTo(a.world, a.clock.Now().Add(61*time.Minute))
		settle(t, fleet, kindPlace)
		f = causeFinding(t, a.alpha, "life.subscription.unknown")
		require.Equal(t, billing.FindingStatus("requires_review"), f.Status)
		require.Len(t, openOrphans(t, a.world), 1, "it is still kept")

		// The sale lands at last: the kept void applies to it.
		status, body = ccbillNotice(t, a, "NewSaleSuccess", ccbillLateSale(a, reservation, subscription, sale))
		require.Equal(t, http.StatusOK, status, body)
		require.Eventually(t, func() bool {
			return recoveryCount(t, a.world, "payments", "transaction_id = '"+payments.VoidTransactionID(sale[1:])+"'") == 1
		}, 30*time.Second, 50*time.Millisecond, "the void reverses the sale")
		sub := onlySubscription(t, a.alpha, customerOf(a.alice))
		require.Equal(t, billing.SubscriptionCanceled, sub.Status, "a voided sale grants nothing")
		require.Empty(t, openOrphans(t, a.world))
		require.True(t, findingClosed(t, a.alpha, f.ID), "its finding closes with its last record")
	})

	t.Run("OR-J62-S12/a-blocked-psp-read-makes-no-provider-call-until-its-cause-is-released", func(t *testing.T) {
		h := newHeldWorld(t)
		c := h.claimWorld
		customer := nmiMembers(t, c, 1)[0]
		sub := onlySubscription(t, c.a.alpha, customer)
		psp := pspIDOf(t, c.a.alpha, "nmi")
		cause := "psp.credentials:" + psp.UUID().String()

		// The key leaves Vault; a person asks to read the member anyway.
		h.putPSP(t, false)
		h.announce(t)
		require.Eventually(t, func() bool { return h.keyConfigured(t) == 0 }, 20*time.Second, 50*time.Millisecond, "the PSP is served without its key")
		fleet := quietFleet(t, c.a.world)
		traffic, scheduleReads := nmiTraffic(c.p.core), c.p.core.Reads()["v5:subscriptions/{id}"]
		_, err := invoke[*billing.ProviderReadRequest](t.Context(), c.a.alphaRemote, "CreateProviderRead", billing.CreateProviderReadParams{PSP: psp, Subscriptions: []billing.SubscriptionID{sub.ID}})
		require.NoError(t, err)
		waitRecovery(t, h, fleet, func() bool { return blockedReads(t, c.a.world, cause) == 1 && len(recoveryJobs(t, fleet)) == 0 }, "the read waits on the PSP's credentials")
		f := causeFinding(t, c.a.alpha, "life.block.psp_credentials")
		require.Equal(t, cause, f.CauseKey)
		require.EqualValues(t, 1, f.Evidence["reads"], "its finding counts the read")

		// Nothing polls it: hours on, the billing pass's read retry scan and
		// a wake read nothing.
		advanceTo(c.a.world, c.a.clock.Now().Add(3*time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		wakeJobs(t, fleet, "openrails.psp_reads")
		require.Never(t, func() bool { return nmiTraffic(c.p.core) != traffic }, 2*time.Second, 100*time.Millisecond, "nothing reaches NMI")
		require.Equal(t, 1, blockedReads(t, c.a.world, cause))
		require.Empty(t, recoveryJobs(t, fleet), "no job waits to poll it")

		// The key comes back: its release reads the member once.
		h.putPSP(t, true)
		h.announce(t)
		require.Eventually(t, func() bool {
			return blockedReads(t, c.a.world, cause) == 0 && c.count(t, "psp_reads", "'requested' = ANY(reasons)") == 0
		}, 30*time.Second, 50*time.Millisecond, "the release reads it")
		require.Greater(t, c.p.core.Reads()["v5:subscriptions/{id}"], scheduleReads, "the read reached NMI")
		require.True(t, findingClosed(t, c.a.alpha, f.ID), "the release closes the cause's finding")
	})
}

// ccbillEventKey is the one key kept holds: a CCBill event is kept under the
// key its deduplication names.
func ccbillEventKey(t *testing.T, kept map[string]orphan) string {
	t.Helper()
	for key := range kept {
		return key
	}
	t.Fatal("nothing is kept")
	return ""
}

// TestOrphansKept is J62's kept facts: never thrown away without a person
// saying why, never in a merchant's archive, and a large book lands in one
// import with no lock per row.
func TestOrphansKept(t *testing.T) {
	t.Run("OR-J62-S13/a-book-of-two-thousand-members-lands-in-one-import-with-no-lock-per-row", func(t *testing.T) {
		c := newClaimWorld(t)
		// As many as one request takes (a body is at most 1 MiB).
		const members = 2_000
		psp := pspIDOf(t, c.a.alpha, "nmi").UUID().String()
		book := billing.DeclaredBilling{}
		var causes []string
		for i := range members {
			customer := billing.CustomerID(uuid.New())
			vault, schedule := fmt.Sprintf("bulk-vault-%05d", i), fmt.Sprintf("bulk-schedule-%05d", i)
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: customer})
			book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{SourceID: "card-" + vault, Customer: customer, Rail: "nmi", RailCustomerRef: vault, RailMethodRef: "bill-" + vault})
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: schedule, Customer: customer, Price: c.price, Rail: "nmi", RailSubscriptionID: schedule})
			if i%100 == 0 {
				causes = append(causes, "openrails.cause:"+c.a.alpha.MerchantID().UUID().String()+":subscription.unknown:"+psp+":"+schedule,
					"openrails.cause:"+c.a.alpha.MerchantID().UUID().String()+":customer.unlinked:"+psp+":"+vault)
			}
		}
		// While the book lands, none of its rows' causes is locked.
		held := "SELECT EXISTS (SELECT 1 FROM pg_locks l, unnest($1::text[]) AS c(key) WHERE l.locktype = 'advisory' AND l.objsubid = 1" +
			" AND l.classid = ((hashtextextended(c.key, 0) >> 32) & 4294967295)::oid AND l.objid = (hashtextextended(c.key, 0) & 4294967295)::oid)"
		done, locked := make(chan struct{}), make(chan bool, 1)
		go func() {
			seen := false
			for {
				select {
				case <-done:
					locked <- seen
					return
				case <-time.After(5 * time.Millisecond):
				}
				var any bool
				if err := c.a.pool.QueryRow(context.Background(), held, causes).Scan(&any); err == nil && any {
					seen = true
				}
			}
		}()
		res := c.post(t, book)
		close(done)
		require.False(t, <-locked, "landing a row locks no cause")
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, members, c.count(t, "subscriptions", "rail_subscription_id LIKE 'bulk-schedule-%'"))
	})

	t.Run("OR-J62-S14/a-kept-fact-is-discarded-only-by-a-person-saying-why-and-a-discarded-one-still-stores-what-comes", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		dispute := func(status string) stripemock.Object {
			return stripemock.Object{"id": "dp_kept", "object": "dispute", "amount": int64(1500), "currency": "usd", "charge": "ch_never_recorded",
				"status": status, "reason": "fraudulent", "created": tw.clock.Now().Unix(),
				"payment_method_details": map[string]any{"type": "card", "card": map[string]any{"brand": "visa", "case_type": "chargeback", "network_reason_code": "10.4"}}}
		}
		tw.send(t, "charge.dispute.created", dispute("needs_response"))
		f := causeFinding(t, tw.alpha, "life.charge.unknown")

		// Resolving it whole would throw the provider's report away.
		_, err := invoke[*billing.FindingResolution](t.Context(), tw.alphaRemote, "ResolveFinding", f.ID, billing.ResolveFindingParams{Outcome: billing.FindingResolve, Notes: "not ours"})
		_, code := refusalCode(t, err)
		require.Equal(t, billing.CodeFindingNotActionable, code)
		_, err = invoke[*billing.FindingResolution](t.Context(), tw.alphaRemote, "ResolveFinding", f.ID, billing.ResolveFindingParams{Outcome: billing.FindingDismiss, SubjectKey: "event:dp_kept"})
		_, code = refusalCode(t, err)
		require.Equal(t, billing.CodeInvalidParam, code, "a discard says why")
		require.Equal(t, "life.charge.unknown", tw.orphan(t, "dp_kept").Type, "it is still kept")

		// A person discards it, saying why: their name and reason stay on it.
		_, err = invoke[*billing.FindingResolution](t.Context(), tw.alphaRemote, "ResolveFinding", f.ID, billing.ResolveFindingParams{Outcome: billing.FindingDismiss, SubjectKey: "event:dp_kept", Notes: "a charge of another merchant"})
		require.NoError(t, err)
		require.Empty(t, tw.orphans(t))
		require.True(t, findingClosed(t, tw.alpha, f.ID))
		record := keptRecord(t, tw.world, "event:dp_kept")
		require.NotNil(t, record.DismissedBy)
		require.Equal(t, "a charge of another merchant", record.Evidence["dismissed_notes"])

		// Stripe reports the case again: nothing reopens, and the report is
		// stored on the discarded record.
		tw.send(t, "charge.dispute.updated", dispute("lost"))
		require.True(t, findingClosed(t, tw.alpha, f.ID), "a discarded fact seen again asks no one")
		record = keptRecord(t, tw.world, "event:dp_kept")
		require.Equal(t, "lost", record.Evidence["event"].(map[string]any)["status"], "what came is stored")
		require.Equal(t, "a charge of another merchant", record.Evidence["dismissed_notes"], "beside why it was discarded")
	})

	t.Run("OR-J62-S15/a-merchant-with-kept-facts-is-refused-an-archive-until-they-are-placed", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_gold", "Gold")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		start := tw.clock.Now().Add(-time.Hour)
		sub := tw.stripe.AddSubscription(tw.stripe.AddCustomer(tw.alice.Email, "Alice", nil), "pm_alice", "price_gold", 1500, start, start.AddDate(0, 1, 0))
		tw.stripe.TagSubscription(sub, "user_id", tw.alice.ID, start)
		tw.invoicePaid(t, sub)
		completedOnce(t, tw.fleet, kindConverge)
		require.Equal(t, "catalog.price.unmapped", tw.orphan(t, sub).Type)

		var archive bytes.Buffer
		err := exportArchive(t.Context(), tw.alpha, &archive)
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, billing.CodeBillingArchiveUnsupportedState, refused.Code)
		require.Equal(t, "operator_finding_records", refused.Metadata["table"], "an archive would drop what is kept")
		require.Empty(t, archive.Bytes())

		tw.mapStripe(t, tw.stripeProduct(t, "gold", "member:gold"), "stripe-gold", "price_gold")
		completedOnce(t, tw.fleet, kindPlace, kindConverge)
		require.Empty(t, tw.orphans(t))
		if err := exportArchive(t.Context(), tw.alpha, &archive); errors.As(err, &refused) {
			require.NotEqual(t, "operator_finding_records", refused.Metadata["table"], "nothing kept refuses it")
		}
	})

	t.Run("OR-J62-S16/a-kept-fact-that-will-not-place-asks-a-person-and-is-not-tried-again", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_gold", "Gold")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		tw.mapStripe(t, tw.stripeProduct(t, "gold", "member:gold"), "stripe-gold", "price_gold")
		start := tw.clock.Now().Add(-time.Hour)
		sub := tw.stripe.AddSubscription(tw.stripe.AddCustomer(tw.alice.Email, "Alice", nil), "pm_alice", "price_gold", 1500, start, start.AddDate(0, 1, 0))
		tw.stripe.TagSubscription(sub, "user_id", tw.alice.ID, start)
		charge := tw.stripe.LatestCharge(sub)
		dispute := "dp_unplaceable"
		tw.send(t, "charge.dispute.created", stripemock.Object{"id": dispute, "object": "dispute", "amount": int64(1500), "currency": "usd", "charge": charge,
			"status": "needs_response", "reason": "fraudulent", "created": tw.clock.Now().Unix(),
			"payment_method_details": map[string]any{"type": "card", "card": map[string]any{"brand": "visa", "case_type": "chargeback", "network_reason_code": "10.4"}}})
		require.Equal(t, "life.charge.unknown", tw.orphan(t, dispute).Type)

		// What it kept no longer applies: no handler reads its type.
		_, err := tw.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{tw.schema, "operator_finding_records"}.Sanitize()+
			` SET evidence = jsonb_set(evidence, '{event_type}', '"charge.unreadable"') WHERE merchant_id = $1 AND subject_key = $2`, tw.alpha.MerchantID().UUID(), "event:"+dispute)
		require.NoError(t, err)

		// The charge is recorded: its placement fails until its attempts run
		// out, the last asking a person instead of failing.
		tw.invoicePaid(t, sub)
		completedOnce(t, tw.fleet, kindConverge)
		ran := failing(t, tw.fleet, 0, kindPlace)
		require.Contains(t, ran.Errors[0].Error, "no such kept event")
		_, err = tw.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{tw.schema + "_river", "river_job"}.Sanitize()+" SET max_attempts = attempt + 1 WHERE id = $1", ran.ID)
		require.NoError(t, err)
		jobs := settle(t, tw.fleet, kindPlace)
		require.Len(t, jobs, 1)
		require.Equal(t, rivertype.JobStateCompleted, jobs[0].State, "%v", jobs[0].Errors)
		require.Contains(t, tw.orphan(t, dispute).Evidence["placement_error"], "no such kept event")
		require.Equal(t, billing.FindingStatus("requires_review"), causeFinding(t, tw.alpha, "life.charge.unknown").Status)
		require.Nil(t, disputePayment(t, tw.world, dispute))

		// Nothing tries it again: the recheck of the open causes queues no
		// placement of it.
		placed := lastJob(t, tw.fleet, kindPlace)
		runRegistered(t, tw.fleet, "openrails.block_recheck", 1)
		require.Equal(t, placed, lastJob(t, tw.fleet, kindPlace))
		require.Contains(t, tw.orphan(t, dispute).Evidence["placement_error"], "no such kept event", "it waits for a person")
	})
}

// TestOrphanHandOffs is J62's facts moving between their holders: one
// finding holds a fact at a time, and an import's hand-off is waited for.
func TestOrphanHandOffs(t *testing.T) {
	t.Run("OR-J62-S17/a-schedule-between-no-plan-and-an-unmapped-plan-is-held-by-one-finding-at-a-time", func(t *testing.T) {
		tw := newTrailWorld(t, "nmi")
		tw.nmi.AddPlan(nmimock.Plan{ID: "silver", Name: "Silver", Amount: "10.00", Days: 30})
		sub := tw.nmiSchedule(t, tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"}), "", "10.00")
		subject := "subscription:" + sub
		converge := func(event string) {
			nmiNotice(t, tw.server.URL, event, "recurring.subscription.update", map[string]any{"subscription_id": sub})
			completedOnce(t, tw.fleet, kindConverge)
		}
		converge("evt_planless")
		require.True(t, openRecord(t, tw.world, "life.subscription.unattributed", subject), "it names no plan")
		require.Empty(t, tw.waiting(t))
		planless := tw.findings(t, "life.subscription.unattributed")[sub]

		// NMI puts it on a plan OpenRails does not map: it waits on the plan,
		// and leaves the finding that said it had none.
		tw.nmi.EditSchedule(sub, func(s *nmimock.Schedule) { s.Plan = "silver" })
		converge("evt_planned")
		require.Equal(t, "catalog.price.unmapped", tw.orphan(t, sub).Type)
		require.False(t, openRecord(t, tw.world, "life.subscription.unattributed", subject))
		require.True(t, findingClosed(t, tw.alpha, planless.ID), "its last record left")
		unmapped := tw.findings(t, "catalog.price.unmapped")["silver"]

		// Its plan taken off again, it goes back the other way.
		tw.nmi.EditSchedule(sub, func(s *nmimock.Schedule) { s.Plan = "" })
		converge("evt_unplanned")
		require.Empty(t, tw.waiting(t))
		require.True(t, openRecord(t, tw.world, "life.subscription.unattributed", subject))
		require.True(t, findingClosed(t, tw.alpha, unmapped.ID), "the plan's finding closes with its last record")
	})

	t.Run("OR-J62-S18/a-converge-asking-whether-an-import-holds-a-subscription-waits-for-the-import-handing-it-over", func(t *testing.T) {
		tw := newTrailWorld(t, "nmi")
		tw.nmi.AddPlan(nmimock.Plan{ID: "silver", Name: "Silver", Amount: "10.00", Days: 30})
		sub := tw.nmiSchedule(t, tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"}), "silver", "10.00")
		imp := tw.pulled(t, "nmi")
		require.Contains(t, tw.records(t, imp.ID), sub, "the import's review holds it")

		// The import's deletion is under way: it has handed the schedule to
		// its orphans and is held, uncommitted, by a reader of its records.
		ctx := context.Background()
		hold, err := tw.pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = hold.Rollback(ctx) }()
		_, err = hold.Exec(ctx, "SELECT 1 FROM "+pgx.Identifier{tw.schema, "import_records"}.Sanitize()+" WHERE merchant_id = $1 AND import_id = $2 FOR UPDATE",
			tw.alpha.MerchantID().UUID(), imp.ID.UUID())
		require.NoError(t, err)
		deleted := make(chan error, 1)
		go func() { deleted <- invokeErr(ctx, tw.api, "DeletePSPImport", imp.ID) }()
		awaitLockWait(t, tw.world, "DeletePSPImport", nil)

		// NMI reports the schedule meanwhile: its converge asks whether the
		// import holds it, and waits for the deletion to answer.
		nmiNotice(t, tw.server.URL, "evt_during_delete", "recurring.subscription.update", map[string]any{"subscription_id": sub})
		awaitLockWait(t, tw.world, "LockLatestPSPImport", func() {
			jobs, err := tw.fleet.JobList(ctx, river.NewJobListParams().Kinds(kindConverge).States(rivertype.JobStateScheduled, rivertype.JobStateAvailable))
			if err != nil {
				return
			}
			for _, j := range jobs.Jobs {
				if jobWaits(j) {
					_, _ = tw.fleet.JobRetry(ctx, j.ID)
				}
			}
		})

		require.NoError(t, hold.Rollback(ctx))
		require.NoError(t, <-deleted)
		completedOnce(t, tw.fleet, kindConverge)
		require.Equal(t, "catalog.price.unmapped", tw.orphan(t, sub).Type, "the deleted import's schedule waits on its plan")
		require.Nil(t, tw.findings(t, "catalog.price.unmapped")["silver"].ResolvedAt)
	})
}

// nmiTraffic is every request NMI has served: its reads and its writes.
func nmiTraffic(m *nmimock.Mock) int {
	n := len(m.Calls())
	for _, reads := range m.Reads() {
		n += reads
	}
	return n
}

// openRecord reports an open record of subject on alpha's findings of
// findingType.
func openRecord(t *testing.T, w *world, findingType, subject string) bool {
	t.Helper()
	var open bool
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM "+pgx.Identifier{w.schema, "operator_finding_records"}.Sanitize()+
		" WHERE merchant_id = $1 AND finding_type = $2 AND subject_key = $3 AND cleared_at IS NULL)", w.alpha.MerchantID().UUID(), findingType, subject).Scan(&open))
	return open
}

// awaitLockWait waits until a statement of w's named query (its sqlc name)
// waits on a lock, calling nudge before each look.
func awaitLockWait(t *testing.T, w *world, query string, nudge func()) {
	t.Helper()
	require.Eventually(t, func() bool {
		if nudge != nil {
			nudge()
		}
		var waiting bool
		err := w.pool.QueryRow(context.Background(), "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE wait_event_type = 'Lock'"+
			" AND query LIKE '%name: ' || $1 || ' %' AND position($2 in query) > 0)", query, w.schema).Scan(&waiting)
		return err == nil && waiting
	}, 30*time.Second, 50*time.Millisecond, "%s waits on a lock", query)
}

// keptRecord is alpha's orphan record of subject, open or not.
type keptRow struct {
	DismissedBy *string
	Evidence    map[string]any
}

func keptRecord(t *testing.T, w *world, subject string) keptRow {
	t.Helper()
	var out keptRow
	var raw []byte
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT dismissed_by, evidence FROM "+pgx.Identifier{w.schema, "operator_finding_records"}.Sanitize()+
		" WHERE merchant_id = $1 AND subject_key = $2 AND finding_type = ANY($3)", w.alpha.MerchantID().UUID(), subject, orphanTypes).Scan(&out.DismissedBy, &raw))
	require.NoError(t, json.Unmarshal(raw, &out.Evidence))
	return out
}

// disputePayment is the charge alpha's dispute providerRef is recorded on,
// nil for none.
func disputePayment(t *testing.T, w *world, providerRef string) *uuid.UUID {
	t.Helper()
	var payment *uuid.UUID
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT payment_id FROM "+pgx.Identifier{w.schema, "disputes"}.Sanitize()+" WHERE merchant_id = $1 AND provider_ref = $2",
		w.alpha.MerchantID().UUID(), providerRef).Scan(&payment))
	return payment
}
