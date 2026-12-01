//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
)

// claimWorld is a merchant importing a legacy book of weekly NMI schedules
// whose source says they ended while NMI may still bill them.
type claimWorld struct {
	a     *authorityWorld
	p     *nmiJournal
	price billing.PriceID
	now   time.Time
}

const claimDay = 24 * time.Hour

func newClaimWorld(t *testing.T) *claimWorld {
	t.Helper()
	a, p := newNMIWorld(t)
	p.core.AddPlan(nmimock.Plan{ID: "weekly", Name: "Weekly", Amount: "10.00", Days: 7})
	product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "nmi-membership", DisplayName: "NMI membership", Entitlements: []string{"nmi:member"}})
	require.NoError(t, err)
	price, err := a.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-weekly", PSP: "nmi", PlanID: "weekly", Currency: "USD"})
	require.NoError(t, err)
	return &claimWorld{a: a, p: p, price: price.ID, now: a.clock.Now()}
}

// claimed is one imported member the source says ended (kind) at end, paid
// through it, on an NMI schedule started at start that next bills at next.
type claimed struct {
	customer billing.CustomerID
	schedule string
	vault    string
	start    time.Time
	end      time.Time
}

// schedule seeds the member's NMI schedule and its first sale at start.
func (c *claimWorld) schedule(t *testing.T, start, next time.Time) claimed {
	t.Helper()
	vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	id := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "weekly", Amount: "10.00", Days: 7, Created: start, NextBilling: next, Order: "legacy-" + vault})
	return claimed{customer: billing.CustomerID(uuid.New()), schedule: id, vault: vault, start: start, end: start.Add(7 * claimDay)}
}

// land imports the members as the source has them: canceled (kind) at their
// paid-through end, the schedule not confirmed dead.
func (c *claimWorld) land(t *testing.T, kind string, members ...claimed) {
	t.Helper()
	c.landEnded(t, kind, true, members...)
}

// landEnded imports the members ended (kind) at their paid-through end, the
// schedule live or confirmed dead as the source says.
func (c *claimWorld) landEnded(t *testing.T, kind string, live bool, members ...claimed) {
	t.Helper()
	book := billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}}
	for _, m := range members {
		initial := c.p.core.AddScheduleSale(m.schedule, m.start)
		vault := c.p.core.Vault(m.vault)
		end := m.end
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
		book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{Customer: m.customer, Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: vault.BillingID,
			RecurringTransactionID: initial.TransactionID, CreatedAt: m.start, Card: &billing.CardDetails{Brand: ptr("visa"), Last4: ptr("4242")}})
		book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi",
			RailSubscriptionID: m.schedule, StartedAt: m.start, PaidThrough: &end,
			PaymentMethod: &billing.PaymentMethodRef{Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: vault.BillingID},
			End:           declaredEnd(kind, nil, end, live)})
		book.Transactions = append(book.Transactions, billing.DeclaredTransaction{SourceID: "legacy-" + m.schedule + "-initial", RailSubscriptionID: m.schedule,
			TransactionID: initial.TransactionID, Type: "sale", Success: true, Amount: 10_000_000, Currency: "USD", OccurredAt: m.start, NextBillingAt: &end})
	}
	require.NoError(t, c.p.persist(t.Context()))
	res, err := c.a.alpha.ImportBilling(t.Context(), book)
	require.NoError(t, err)
	require.Empty(t, res.Blocked, "%v", res.Reasons)
}

// count counts rows of table matching where for alpha.
func (c *claimWorld) count(t *testing.T, table, where string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{c.a.schema, table}.Sanitize()+" WHERE merchant_id = $1 AND "+where,
		append([]any{c.a.alpha.MerchantID().UUID()}, args...)...).Scan(&n))
	return n
}

// imported checks what the import left of a claimed member: an expired end,
// its claim, its product held, and nothing queued for NMI.
func (c *claimWorld) imported(t *testing.T, m claimed) billing.Subscription {
	t.Helper()
	sub := onlySubscription(t, c.a.alpha, m.customer)
	require.Equal(t, billing.SubscriptionCanceled, sub.Status)
	require.NotNil(t, sub.CancelType)
	require.Equal(t, "unknown", *sub.CancelType, "the source recorded the end, not why: no provider's word")
	require.Equal(t, 1, c.count(t, "subscription_end_claims", "subscription_id = $2", sub.ID.UUID()), "the source's end is a claim")
	require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND deletion_scheduled_at IS NOT NULL", sub.ID.UUID()), "its product is held while NMI may bill it")
	require.Zero(t, c.count(t, "provider_intents", "subscription_id = $2", sub.ID.UUID()), "an import queues no provider write")
	return sub
}

func TestEndClaims(t *testing.T) {
	t.Run("OR-J15-S81/a-claimed-end-nmi-still-charges-lands-live", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-21*claimDay), c.now.Add(7*claimDay))
		// NMI went on charging the schedule the source called void.
		c.p.core.AddScheduleSale(m.schedule, m.start.Add(14*claimDay))
		c.p.core.AddScheduleSale(m.schedule, c.now)
		c.land(t, "unknown", m)
		sub := c.imported(t, m)

		fleet := quietFleet(t, c.a.world)
		catchUpsSettled(t, fleet)
		live := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionActive, live.Status, "NMI's charges after the claimed end make it live")
		require.Nil(t, live.CancelType)
		require.NotNil(t, live.CurrentPeriodEndsAt)
		require.True(t, live.CurrentPeriodEndsAt.Equal(c.now.Add(7*claimDay)), "paid through NMI's next charge: %s", live.CurrentPeriodEndsAt)
		require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"))
		findings, err := c.a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.import.end_contradicted"})
		require.NoError(t, err)
		require.Len(t, findings.Items, 1, "the merchant is told the source was wrong")
		require.Zero(t, c.count(t, "subscription_end_claims", "subscription_id = $2", sub.ID.UUID()), "the read settled the claim")
		require.Zero(t, c.count(t, "provider_intents", "intent_type = 'nmi_delete_subscription'"))
		require.True(t, c.p.core.ScheduleLive(m.schedule))
	})

	t.Run("OR-J15-S82/a-claimed-end-nmi-holds-without-a-charge-is-a-proposal-a-person-approves", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-35*claimDay), c.now.Add(-28*claimDay))
		// NMI kept trying the card the source called void: every try declined.
		c.p.core.EditVault(m.vault, func(v *nmimock.Vault) { v.Card.Decline = "202" })
		for range 4 {
			c.p.core.RenewSchedule(m.schedule, false)
		}
		c.land(t, "unknown", m)
		sub := c.imported(t, m)

		fleet := quietFleet(t, c.a.world)
		catchUpsSettled(t, fleet)
		require.Equal(t, billing.SubscriptionCanceled, onlySubscription(t, c.a.alpha, m.customer).Status)
		open, err := c.a.alpha.ListProposals(t.Context(), billing.ProposalListParams{PageRequest: billing.PageRequest{Limit: 100}})
		require.NoError(t, err)
		proposal := proposalOf(t, open.Items, billing.ChangeCancelProviderSchedule, sub.ID.String())
		require.Equal(t, billing.ProposalSourceVerification, *proposal.Source)
		require.Zero(t, c.count(t, "subscription_end_claims", "subscription_id = $2", sub.ID.UUID()), "the proposal holds it now")
		require.Zero(t, c.count(t, "provider_intents", "intent_type = 'nmi_delete_subscription'"), "nothing is sent until a person approves")
		require.True(t, c.p.core.ScheduleLive(m.schedule))

		// An application's key is no person; the switch off holds the delete.
		status, raw := c.a.request(t, http.MethodPost, "/v1/merchant/pending-actions/proposals/approve", c.a.alphaKey.Secret,
			billing.ApproveProposalsParams{IDs: []billing.FindingID{proposal.ID}, Notes: "legacy void"}, map[string]string{"Idempotency-Key": "claim-approve-key"})
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodePersonRequired))
		out, err := c.a.alpha.ApproveProposals(t.Context(), "claim-approve-held", billing.ApproveProposalsParams{IDs: []billing.FindingID{proposal.ID}, Notes: "legacy void"})
		require.NoError(t, err)
		require.Equal(t, billing.ProposalHeld, out.Data[0].Outcome, "disarmed destructive actions hold a provider delete")
		require.Zero(t, c.count(t, "provider_intents", "intent_type = 'nmi_delete_subscription'"))

		armDestructive(t, c.a, true)
		out, err = c.a.alpha.ApproveProposals(t.Context(), "claim-approve", billing.ApproveProposalsParams{IDs: []billing.FindingID{proposal.ID}, Notes: "legacy void"})
		require.NoError(t, err)
		require.Equal(t, billing.ProposalApproved, out.Data[0].Outcome, "%+v", out.Data[0].Error)
		require.Equal(t, 1, c.count(t, "provider_intents", "intent_type = 'nmi_delete_subscription' AND subscription_id = $2 AND destructive_action_id IS NOT NULL", sub.ID.UUID()),
			"approving queues the delete as the approver's command")
		wakeOperations(t, fleet)
		require.Eventually(t, func() bool { return !c.p.core.ScheduleLive(m.schedule) }, 20*time.Second, 20*time.Millisecond, "under full writes, armed, NMI deletes it")
	})

	t.Run("OR-J15-S83/a-claimed-end-nmi-no-longer-holds-needs-nothing", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-35*claimDay), c.now.Add(-28*claimDay))
		c.p.core.DeleteSchedule(m.schedule)
		c.land(t, "unknown", m)
		sub := c.imported(t, m)

		fleet := quietFleet(t, c.a.world)
		catchUpsSettled(t, fleet)
		require.Equal(t, billing.SubscriptionCanceled, onlySubscription(t, c.a.alpha, m.customer).Status)
		require.Zero(t, c.count(t, "subscription_end_claims", "subscription_id = $2", sub.ID.UUID()))
		require.Zero(t, c.count(t, "subscriptions", "id = $2 AND deletion_scheduled_at IS NOT NULL", sub.ID.UUID()), "nothing bills it: its product is free again")
		require.Zero(t, c.count(t, "provider_intents", "subscription_id = $2", sub.ID.UUID()))
		require.Zero(t, c.count(t, "reconciliation_findings", "subject_key IN ($2, $3)", sub.ID.UUID().String(), "subscription:"+sub.ID.UUID().String()), "no proposal, no finding")
	})

	t.Run("OR-J15-S84/a-host-books-end-of-no-recorded-reason-lands-unknown-with-its-claim", func(t *testing.T) {
		c := newClaimWorld(t)
		voided := c.schedule(t, c.now.Add(-35*claimDay), c.now.Add(-28*claimDay))
		canceled := c.schedule(t, c.now.Add(-35*claimDay), c.now.Add(-28*claimDay))
		c.land(t, "unknown", voided)
		c.land(t, "user_canceled", canceled)
		c.imported(t, voided)
		user := onlySubscription(t, c.a.alpha, canceled.customer)
		require.Equal(t, "user", *user.CancelType, "the customer's own cancel keeps its kind")
		var kinds []string
		rows, err := c.a.pool.Query(t.Context(), "SELECT kind FROM "+pgx.Identifier{c.a.schema, "subscription_end_claims"}.Sanitize()+" WHERE merchant_id = $1 ORDER BY kind", c.a.alpha.MerchantID().UUID())
		require.NoError(t, err)
		kinds, err = pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		require.Equal(t, []string{"unknown", "user_canceled"}, kinds, "each claim keeps what the source said")
		require.Zero(t, c.count(t, "provider_intents", "true"), "an import queues no provider write")
	})
}

// declaredEnd is a book's end: a member's or a dispute's cancel at canceled
// of a subscription paid through paid (a member's runs to the later of the
// two), or an end of unknown reason at canceled.
func declaredEnd(reason string, paid *time.Time, canceled time.Time, live bool) *billing.DeclaredEnd {
	if reason == "provider_terminated" || reason == string(billing.EndUnknown) {
		return &billing.DeclaredEnd{At: canceled, Reason: billing.EndUnknown, ScheduleLive: live}
	}
	end := canceled
	if reason == string(billing.EndUserCanceled) && paid != nil && paid.After(end) {
		end = *paid
	}
	return &billing.DeclaredEnd{At: end, Reason: billing.EndReason(reason), CanceledAt: &canceled, ScheduleLive: live}
}
