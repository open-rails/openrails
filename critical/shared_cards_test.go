//go:build integration

package critical_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
)

// sharedCardWorld is NMI members each on a schedule and a vault of their
// own, landed by one book and read live: Ann and Ben pay with one card, Cat
// and Dan with another, Eve with a card no one else holds. NMI keeps no
// fingerprint, so a card is its brand, last four and expiry.
type sharedCardWorld struct {
	*claimWorld
	fleet                   *river.Client[pgx.Tx]
	psp                     billing.PSPID
	ann, ben, cat, dan, eve claimed
}

func newSharedCardWorld(t *testing.T) *sharedCardWorld {
	t.Helper()
	c := newClaimWorld(t)
	w := &sharedCardWorld{claimWorld: c}
	start := c.now.Add(-20 * claimDay)
	w.cat = w.member(t, nmimock.Card{Brand: "visa", Last4: "1881"}, start)
	w.dan = w.member(t, nmimock.Card{Brand: "visa", Last4: "1881"}, start.Add(claimDay))
	w.eve = w.member(t, nmimock.Card{Brand: "mastercard", Last4: "4444"}, start.Add(2*claimDay))
	w.ann = w.member(t, nmimock.Card{Brand: "visa", Last4: "4242"}, start.Add(3*claimDay))
	w.ben = w.member(t, nmimock.Card{Brand: "visa", Last4: "4242"}, start.Add(4*claimDay))
	var book billing.DeclaredBilling
	for name, m := range w.members() {
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer, Contact: &billing.DeclaredContact{Email: w.email(name)}})
		book.Subscriptions = append(book.Subscriptions, c.subscription(m, "shared-"+name, nil))
	}
	res := c.post(t, book)
	require.Empty(t, res.Blocked, "%v", res.Reasons)
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), c.a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.Len(t, psps.Items, 1)
	w.psp = psps.Items[0].ID
	w.fleet = quietFleet(t, c.a.world)
	w.read(t, w.cat, w.dan, w.eve, w.ann, w.ben)
	return w
}

func (w *sharedCardWorld) members() map[string]claimed {
	return map[string]claimed{"ann": w.ann, "ben": w.ben, "cat": w.cat, "dan": w.dan, "eve": w.eve}
}

func (w *sharedCardWorld) email(name string) string { return name + "@shared-card.invalid" }

// member is a customer on a weekly schedule of its own vault, paid once.
func (w *sharedCardWorld) member(t *testing.T, card nmimock.Card, start time.Time) claimed {
	t.Helper()
	vault := w.p.core.AddVault(card)
	id := w.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "weekly", Amount: "10.00", Days: 7, Created: start, NextBilling: w.now.Add(2 * claimDay), Order: "shared-" + vault})
	w.p.core.AddScheduleSale(id, start)
	return claimed{customer: billing.CustomerID(uuid.New()), schedule: id, vault: vault, start: start}
}

// read runs the queued reads of ms's schedules to their end, and what they
// queued after them.
func (w *sharedCardWorld) read(t *testing.T, ms ...claimed) {
	t.Helper()
	subscriptions := pgx.Identifier{w.a.schema, "subscriptions"}.Sanitize()
	require.Eventually(t, func() bool {
		wakeJobs(t, w.fleet, "openrails.psp_reads")
		for _, m := range ms {
			if w.count(t, "subscriptions", "rail_subscription_id = $2 AND provider_read_at IS NOT NULL", m.schedule) == 0 ||
				w.count(t, "psp_reads", "reasons <> '{unverified}' AND subscription_id IN (SELECT s.id FROM "+subscriptions+" s WHERE s.merchant_id = $1 AND s.rail_subscription_id = $2)", m.schedule) > 0 {
				return false
			}
		}
		return true
	}, 3*time.Minute, 200*time.Millisecond, "a read of NMI settles each subscription")
	settle(t, w.fleet, "openrails.psp_reads", "openrails.psp_history", "openrails.customer_converge")
}

func (w *sharedCardWorld) subscriptionOf(t *testing.T, m claimed) billing.SubscriptionID {
	t.Helper()
	var id billing.SubscriptionID
	require.NoError(t, w.a.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{w.a.schema, "subscriptions"}.Sanitize()+
		" WHERE merchant_id = $1 AND rail_subscription_id = $2", w.a.alpha.MerchantID().UUID(), m.schedule).Scan(&id))
	return id
}

// endDan: NMI deletes Dan's schedule and a read ends his subscription, so
// Cat is the only one subscribed on their card. The end is a cancellation,
// which waits for arming.
func (w *sharedCardWorld) endDan(t *testing.T) {
	t.Helper()
	armDestructive(t, w.a, true)
	w.p.core.DeleteSchedule(w.dan.schedule)
	_, err := invoke[*billing.ProviderReadRequest](t.Context(), w.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: w.psp, Subscriptions: []billing.SubscriptionID{w.subscriptionOf(t, w.dan)}})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		wakeJobs(t, w.fleet, "openrails.psp_reads")
		return w.stored(t, w.dan).Status == string(billing.SubscriptionCanceled)
	}, time.Minute, 200*time.Millisecond, "NMI ended Dan's schedule")
	settle(t, w.fleet, "openrails.psp_reads", "openrails.customer_converge")
}

// sharedCards reads every group, a page of limit at a time.
func (w *sharedCardWorld) sharedCards(t *testing.T, params billing.SharedCardListParams) []billing.SharedCard {
	t.Helper()
	var out []billing.SharedCard
	for {
		page, err := invoke[*billing.ListPage[billing.SharedCard]](t.Context(), w.a.alphaRemote, "ListSharedCards", params)
		require.NoError(t, err)
		out = append(out, page.Items...)
		if page.Next == "" {
			return out
		}
		params.Cursor = page.Next
	}
}

func sharedCardIDs(group billing.SharedCard) []billing.CustomerID {
	ids := make([]billing.CustomerID, 0, len(group.Customers))
	for _, c := range group.Customers {
		ids = append(ids, c.ID)
	}
	return ids
}

func TestSharedCards(t *testing.T) {
	t.Run("OR-J15-S121/customers-sharing-a-card-are-listed-while-two-of-them-subscribe", func(t *testing.T) {
		w := newSharedCardWorld(t)
		price, err := invoke[*billing.Price](t.Context(), w.a.alpha, "GetPrice", w.price)
		require.NoError(t, err)

		// Newest shared subscription first, one group a page.
		groups := w.sharedCards(t, billing.SharedCardListParams{PageRequest: billing.PageRequest{Limit: 1}})
		require.Len(t, groups, 2, "Eve's card is hers alone")
		require.Equal(t, []billing.CustomerID{w.ben.customer, w.ann.customer}, sharedCardIDs(groups[0]))
		require.Equal(t, []billing.CustomerID{w.dan.customer, w.cat.customer}, sharedCardIDs(groups[1]))

		w.endDan(t)
		groups = w.sharedCards(t, billing.SharedCardListParams{})
		require.Len(t, groups, 1, "a card only Cat still subscribes on is not listed")
		group := groups[0]
		require.Equal(t, billing.SharedCardMatchCardDetails, group.Match, "NMI keeps no fingerprint")
		require.Equal(t, "visa", strings.ToLower(*group.Card.Brand))
		require.Equal(t, "4242", *group.Card.Last4)
		require.Equal(t, 12, *group.Card.ExpMonth)
		require.Equal(t, 2035, *group.Card.ExpYear)
		require.Equal(t, 2, group.CustomerCount)
		require.Equal(t, []billing.CustomerID{w.ben.customer, w.ann.customer}, sharedCardIDs(group))
		for i, name := range []string{"ben", "ann"} {
			customer := group.Customers[i]
			require.NotNil(t, customer.Contact)
			require.Equal(t, w.email(name), *customer.Contact.Email)
			require.Len(t, customer.Subscriptions, 1)
			sub := customer.Subscriptions[0]
			require.Equal(t, w.subscriptionOf(t, w.members()[name]), sub.ID)
			require.Equal(t, price.ProductID, sub.ProductID)
			require.Equal(t, "NMI membership", sub.ProductName)
			require.NotNil(t, sub.Amount)
			require.EqualValues(t, 10_000_000, *sub.Amount, "what NMI bills a cycle, in micros")
			require.Equal(t, "USD", string(*sub.Currency))
			require.NotNil(t, sub.StartedAt)
		}

		// A customer's own groups: the note on its page.
		mine := w.sharedCards(t, billing.SharedCardListParams{CustomerID: w.ann.customer})
		require.Len(t, mine, 1)
		require.ElementsMatch(t, []billing.CustomerID{w.ann.customer, w.ben.customer}, sharedCardIDs(mine[0]))
		require.Empty(t, w.sharedCards(t, billing.SharedCardListParams{CustomerID: w.cat.customer}))
		require.Empty(t, w.sharedCards(t, billing.SharedCardListParams{CustomerID: w.eve.customer}))

		// A discovery view, not a finding: nothing is raised for it.
		findings, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), w.a.alpha, "ListFindings", billing.FindingListParams{Type: findingDuplicateSubscription})
		require.NoError(t, err)
		require.Empty(t, findings.Items, "separate accounts sharing a card are no duplicate")
	})
}
