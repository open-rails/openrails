//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/message"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/stripemock"
)

// renewalWorld sells one daily membership at 24.95 USD and mails its
// customers.
type renewalWorld struct {
	*authorityWorld
	provider *providerLedger
	mail     *alertMailbox
	fleet    *river.Client[pgx.Tx]
	product  *billing.Product
	price    *billing.Price
	alice    billing.CustomerID
}

func newRenewalWorld(t *testing.T) *renewalWorld {
	t.Helper()
	w := &renewalWorld{mail: &alertMailbox{}}
	w.authorityWorld, w.provider = newPaymentWorld(t, withDirectEmail(t, w.mail), alphaProfile, atMicrosecond)
	w.alice = customerOf(w.authorityWorld.alice)
	w.product = w.plan(t, "membership", 1)
	var err error
	w.price, err = invoke[*billing.Price](t.Context(), w.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: w.product.ID, Key: "daily", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(24_950_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)},
	})
	require.NoError(t, err)
	w.fleet = quietFleet(t, w.world)
	return w
}

// plan is a product of the membership's tier group.
func (w *renewalWorld) plan(t *testing.T, key string, rank int) *billing.Product {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{
		Key: key, DisplayName: "Membership", TierGroup: ptr("membership"), TierRank: rank, Entitlements: []string{"member:" + key},
	})
	require.NoError(t, err)
	return product
}

// wave asks customers to renew by ends, under key; "" previews it.
func (w *renewalWorld) wave(t *testing.T, client *openrails.Client, key string, ends time.Time, items ...billing.RequestAccessRenewalItem) []billing.RequestAccessRenewalItemResult {
	t.Helper()
	var opts []openrails.CallOption
	if key != "" {
		opts = append(opts, openrails.WithIdempotencyKey(key))
	}
	res, err := client.Entitlements().RequestRenewal(t.Context(), billing.RequestAccessRenewalParams{ProductID: w.product.ID, GraceEndsAt: ends, DryRun: key == "", Items: items}, opts...)
	require.NoError(t, err)
	require.Len(t, res.Items, len(items))
	return res.Items
}

func (w *renewalWorld) holds(t *testing.T, customer billing.CustomerID, at time.Time) bool {
	t.Helper()
	check, err := w.alphaRemote.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"member:membership"}, At: at})
	require.NoError(t, err)
	return check.Entitlements["member:membership"]
}

func (w *renewalWorld) grants(t *testing.T, customer billing.CustomerID) []billing.EntitlementGrant {
	t.Helper()
	var out []billing.EntitlementGrant
	for g, err := range w.alphaRemote.Entitlements().ListGrants(t.Context(), billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{customer}}) {
		require.NoError(t, err)
		out = append(out, g)
	}
	return out
}

// mailed waits for alice's nth email and returns it.
func (w *renewalWorld) mailed(t *testing.T, n int) string {
	t.Helper()
	noticesDelivered(t, w.world)
	var got []message.Message
	eventually(t, func() bool { got = w.mail.to(w.authorityWorld.alice.Email); return len(got) >= n }, 20*time.Second, 20*time.Millisecond, "email %d is sent", n)
	require.Len(t, got, n)
	return mailText(got[n-1])
}

func TestAccessRenewals(t *testing.T) {
	t.Run("OR-J04-S144/a-comped-customer-asked-to-renew-subscribes-and-renews-at-the-discounted-price", func(t *testing.T) {
		w := newRenewalWorld(t)
		comp := billing.CreateEntitlementGrantParams{CustomerID: w.alice, ProductID: w.product.ID, Hours: ptr(90 * 24), Reason: billing.GrantReasonComp}
		granted, err := w.alphaRemote.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{comp}, openrails.WithIdempotencyKey("launch-comp"))
		require.NoError(t, err)
		discount, err := w.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name: "Legacy rate", Kind: billing.DiscountKindFixed, Amount: ptr(decUSD(10_000_000)), Currency: ptr(catalog.Currency("USD")), Duration: billing.DiscountDurationForever,
		})
		require.NoError(t, err)
		w.clock.Advance(24 * time.Hour)
		ends := w.clock.Now().Add(7 * 24 * time.Hour)
		ask := billing.RequestAccessRenewalItem{CustomerID: w.alice, DiscountID: discount.ID}

		// Staff preview full batches first: strangers are given nothing, and a
		// preview changes nothing and leaves the wave its rate limit.
		staff, err := embedded.ActingFor(w.alpha, holdReviewer)
		require.NoError(t, err)
		batch := []billing.RequestAccessRenewalItem{ask}
		for len(batch) < billing.MaxBatchItems {
			batch = append(batch, billing.RequestAccessRenewalItem{CustomerID: billing.CustomerID(uuid.New())})
		}
		for range 2 {
			preview := w.wave(t, staff, "", ends, batch...)
			require.Equal(t, billing.AccessRenewalOutcomeScheduled, preview[0].Outcome)
			require.Len(t, preview[0].CutGrants, 1)
			require.Equal(t, granted[0].ID, preview[0].CutGrants[0].GrantID)
			require.Equal(t, billing.GrantReasonComp, preview[0].CutGrants[0].Reason)
			require.Nil(t, preview[0].GrantID)
			require.True(t, preview[0].DiscountAttached)
			require.True(t, preview[0].NoticeQueued)
			require.Equal(t, billing.AccessRenewalOutcomeSkippedNoAccess, preview[1].Outcome)
		}
		require.True(t, w.holds(t, w.alice, ends))

		refused := func(ends time.Time, code billing.ErrorCode) {
			t.Helper()
			_, err := staff.Entitlements().RequestRenewal(t.Context(), billing.RequestAccessRenewalParams{ProductID: w.product.ID, GraceEndsAt: ends, Items: []billing.RequestAccessRenewalItem{ask}}, openrails.WithIdempotencyKey("wave-1"))
			requireCode(t, err, code)
		}
		refused(w.clock.Now().Add(billing.MinAccessRenewalGrace-time.Second), billing.CodeInvalidParam)
		changePosture(t, w.authorityWorld, ops.ProviderWritesReadOnly)
		refused(ends, billing.CodeProviderWritesDisabled)
		changePosture(t, w.authorityWorld, ops.ProviderWritesFull)
		require.True(t, w.holds(t, w.alice, ends), "a refused wave cuts nothing")

		sent := w.wave(t, staff, "wave-1", ends, batch...)
		require.Equal(t, billing.AccessRenewalOutcomeScheduled, sent[0].Outcome)
		require.NotNil(t, sent[0].GrantID)
		same(t, sent, w.wave(t, staff, "wave-1", ends, batch...), "a retry answers the same")
		require.True(t, w.holds(t, w.alice, ends.Add(-time.Microsecond)))
		require.False(t, w.holds(t, w.alice, ends))
		require.Empty(t, w.grants(t, batch[1].CustomerID))
		text := w.mailed(t, 1)
		require.Contains(t, text, "Your Membership access ends on "+ends.UTC().Format("January 2, 2006")+".")
		require.Contains(t, text, "Your grandfathered rate of 14.95 USD per day (regularly 24.95 USD) applies automatically at checkout")
		again, err := w.alphaRemote.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{comp}, openrails.WithIdempotencyKey("launch-comp"))
		require.NoError(t, err, "the host's own retry of the comp still answers")
		require.Equal(t, granted[0].ID, again[0].ID)

		// Neither the comp nor the grace stands in the way of the sale.
		status, raw := w.request(t, http.MethodPost, "/v1/me/checkout-sessions", w.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: w.price.ID}}, ExpectedTotal: ptr(decUSD(14_950_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: w.provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})},
		}, map[string]string{"Idempotency-Key": "renewal-checkout"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.EqualValues(t, 1_495, lastCharge(t, w.provider, 1))
		require.Len(t, loggedFacts(t, w.world, "notice_resolved"), 1, "subscribing withdraws the notice")
		bought := paidCheckoutInvoice(t, w.authorityWorld, raw)
		require.NotNil(t, bought.Lines[0].SubscriptionID)
		sub, err := w.alpha.Subscriptions().Get(t.Context(), *bought.Lines[0].SubscriptionID)
		require.NoError(t, err)

		due := *sub.CurrentPeriodEndsAt
		renewedAt(t, w.authorityWorld, w.fleet, sub.ID, due, due)
		require.EqualValues(t, 1_495, lastCharge(t, w.provider, 2), "the discount holds at the renewal")
		var free []billing.EntitlementGrant
		for _, g := range w.grants(t, w.alice) {
			if g.SourceType == billing.EntitlementGrantSourceGrant {
				free = append(free, g)
			}
		}
		require.Len(t, free, 2, "the cut comp's time is not moved after the paid periods")
	})

	t.Run("OR-J04-S145/a-wave-leaves-buyers-and-staff-alone-and-never-shortens-the-grace-an-earlier-one-promised", func(t *testing.T) {
		w := newRenewalWorld(t)
		sibling := w.plan(t, "membership-plus", 2)
		buyer, siblingBuyer, staff := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		now := w.clock.Now()
		sale := func(source string, customer billing.CustomerID, product billing.ProductID) billing.DeclaredPurchase {
			return billing.DeclaredPurchase{SourceID: source, Customer: customer, Rail: "stripe", TransactionID: "ch_" + source, PaidAt: now.Add(-48 * time.Hour), Lines: []billing.DeclaredPurchaseLine{{Product: product}}}
		}
		legacy := billing.DeclaredAdminGrant{SourceID: "legacy-comp", Customer: w.alice, Product: w.product.ID, StartsAt: now.Add(-48 * time.Hour), Note: "legacy biller"}
		book := billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "stripe"},
			Purchases:   []billing.DeclaredPurchase{sale("lifetime", buyer, w.product.ID), sale("lifetime-plus", siblingBuyer, sibling.ID)},
			AdminGrants: []billing.DeclaredAdminGrant{legacy}}
		res, err := w.alpha.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.Len(t, res.Imported, 3, "%v", res.Reasons)
		legacy.Note = "legacy biller, kept until the wave"
		res, err = w.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: now, AdminGrants: []billing.DeclaredAdminGrant{legacy}})
		require.NoError(t, err)
		require.Equal(t, []string{"legacy-comp"}, res.Updated, "a comp's note is corrected in place")
		// The plus buyer also holds a comp of the membership itself.
		_, err = w.alphaRemote.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{
			{CustomerID: siblingBuyer, ProductID: w.product.ID, Reason: billing.GrantReasonComp}, {CustomerID: staff, ProductID: w.product.ID},
		}, openrails.WithIdempotencyKey("free-access"))
		require.NoError(t, err)

		w.clock.Advance(time.Hour)
		all := []billing.RequestAccessRenewalItem{{CustomerID: buyer}, {CustomerID: siblingBuyer}, {CustomerID: staff}, {CustomerID: w.alice}}
		first := w.clock.Now().Add(7 * 24 * time.Hour)
		sent := w.wave(t, w.alphaRemote, "wave-1", first, all...)
		for i, outcome := range []billing.AccessRenewalOutcome{billing.AccessRenewalOutcomeSkippedPaid, billing.AccessRenewalOutcomeSkippedPaid, billing.AccessRenewalOutcomeSkippedStaff, billing.AccessRenewalOutcomeScheduled} {
			require.Equal(t, outcome, sent[i].Outcome, i)
		}
		require.Len(t, sent[3].CutGrants, 1)
		require.Equal(t, billing.GrantReasonImport, sent[3].CutGrants[0].Reason)
		require.Equal(t, &legacy.Note, sent[3].CutGrants[0].Note)
		require.Nil(t, sent[3].CutGrants[0].EndsAt)
		for _, customer := range []billing.CustomerID{buyer, siblingBuyer, staff} {
			require.True(t, w.holds(t, customer, first.Add(365*24*time.Hour)))
		}
		require.False(t, w.holds(t, w.alice, first))
		require.Contains(t, w.mailed(t, 1), first.UTC().Format("January 2, 2006"))

		// An earlier deadline changes nothing; a later one extends, by email.
		earlier := w.wave(t, w.alphaRemote, "wave-2", first.Add(-4*24*time.Hour), all[3])[0]
		require.Equal(t, billing.AccessRenewalOutcomeGraceKept, earlier.Outcome)
		sameInstant(t, first, *earlier.GraceEndsAt)
		require.False(t, earlier.NoticeQueued)
		require.True(t, w.holds(t, w.alice, first.Add(-time.Microsecond)))
		w.mailed(t, 1)
		later := first.Add(7 * 24 * time.Hour)
		extended := w.wave(t, w.alphaRemote, "wave-3", later, all[3])[0]
		require.Equal(t, billing.AccessRenewalOutcomeScheduled, extended.Outcome)
		require.Empty(t, extended.CutGrants)
		require.True(t, extended.NoticeQueued)
		require.True(t, w.holds(t, w.alice, later.Add(-time.Microsecond)))
		require.False(t, w.holds(t, w.alice, later))
		require.Contains(t, w.mailed(t, 2), later.UTC().Format("January 2, 2006"))
		require.Len(t, loggedFacts(t, w.world, "notice_resolved"), 1, "the notice of the earlier deadline is withdrawn")

		// The first wave sent again once its stored answer has expired.
		_, err = w.pool.Exec(t.Context(), "DELETE FROM "+pgx.Identifier{w.schema, "idempotency_keys"}.Sanitize()+" WHERE operation = 'entitlements.request_renewal'")
		require.NoError(t, err)
		replayed := w.wave(t, w.alphaRemote, "wave-1", first, all[3])[0]
		require.Equal(t, billing.AccessRenewalOutcomeGraceKept, replayed.Outcome)
		sameInstant(t, later, *replayed.GraceEndsAt)
		require.True(t, w.holds(t, w.alice, later.Add(-time.Microsecond)))

		// Access past the deadline withdraws the notice of it.
		_, err = w.alphaRemote.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: w.alice, ProductID: w.product.ID}}, openrails.WithIdempotencyKey("kept-by-staff"))
		require.NoError(t, err)
		require.Len(t, loggedFacts(t, w.world, "notice_resolved"), 2)
		w.mailed(t, 2)
	})

	t.Run("OR-J04-S146/an-unanswered-renewal-is-reminded-once-and-access-ends-at-its-deadline", func(t *testing.T) {
		w := newRenewalWorld(t)
		_, err := w.alphaRemote.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: w.alice, ProductID: w.product.ID, Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("comp"))
		require.NoError(t, err)
		w.clock.Advance(time.Hour)
		ends := w.clock.Now().Add(7 * 24 * time.Hour)
		w.wave(t, w.alphaRemote, "wave", ends, billing.RequestAccessRenewalItem{CustomerID: w.alice})
		w.mailed(t, 1)
		health := func(at time.Time) {
			t.Helper()
			w.clock.advanceTo(at)
			runRegistered(t, w.fleet, "openrails.merchant_health", 1)
		}
		health(ends.Add(-49 * time.Hour))
		w.mailed(t, 1)
		health(ends.Add(-47 * time.Hour))
		require.Contains(t, w.mailed(t, 2), "This is a final reminder that your Membership access ends on "+ends.UTC().Format("January 2, 2006")+".")
		health(ends.Add(-46 * time.Hour))
		w.mailed(t, 2)
		require.True(t, w.holds(t, w.alice, w.clock.Now()))

		health(ends.Add(time.Hour))
		require.False(t, w.holds(t, w.alice, w.clock.Now()))
		require.Equal(t, 1, accessEndedNotices(t, w.world, w.alice))
		require.Len(t, loggedFacts(t, w.world, "notice_resolved"), 2, "the notice and its reminder are withdrawn")
		require.Len(t, loggedFacts(t, w.world, "access_renewal_reminder"), 1)
	})
}
