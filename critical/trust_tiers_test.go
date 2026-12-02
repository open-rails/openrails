//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	riverhelpers "github.com/open-rails/helpers/river"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// tieredSales is a world of $10 Stripe sales whose merchant graduates its
// customers by tiers: the default tier spends $5 a month, a graduated one
// $50. Alice and Bob are funded to spend; credit grants are no payment.
func tieredSales(t *testing.T, tiers ...billing.TrustTier) *sales {
	t.Helper()
	s := newSales(t, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.BillingPolicies = []billing.BillingPolicy{
			{Name: "starter"},
			{Name: "graduated"},
		}
		m.BillingPolicyBindings = []billing.BillingPolicyBinding{{PolicyName: "starter"}}
		for _, tier := range tiers {
			m.BillingPolicyBindings = append(m.BillingPolicyBindings, billing.BillingPolicyBinding{PolicyName: "graduated", Tier: tier.Name})
		}
		m.TrustTiers = tiers
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	var document strings.Builder
	document.WriteString("schema_version: 1\nlimits:\n  free-quota: {meter: rated-spend, unit: USD, capacity: '5000000', reset: {kind: month}}\n")
	for _, tier := range tiers {
		document.WriteString(fmt.Sprintf("  %s-quota: {meter: rated-spend, unit: USD, capacity: '50000000', reset: {kind: month}}\n", tier.Name))
	}
	document.WriteString("tier_entitlements:\n  free: [free-quota]\n")
	for _, tier := range tiers {
		document.WriteString(fmt.Sprintf("  %s: [%s-quota]\n", tier.Name, tier.Name))
	}
	applyLimits(t, s.a.alpha, document.String())
	for _, c := range []billing.CustomerID{alice(s), bob(s)} {
		fund(t, s.a.alpha, c, "funded-"+c.String(), 1_000_000_000)
	}
	return s
}

// freeTier is the default tier.
const freeTier = "free"

func alice(s *sales) billing.CustomerID { return billing.CustomerID(uuid.MustParse(s.a.alice.ID)) }
func bob(s *sales) billing.CustomerID   { return billing.CustomerID(uuid.MustParse(s.a.bob.ID)) }

func usdTier(name string, netPaid int64, days int) billing.TrustTier {
	return billing.TrustTier{Name: name, Requirements: []billing.TrustTierRequirement{{Currency: "USD", NetPaidAmount: netPaid, DaysSinceFirstPayment: days}}}
}

// requireTrust asserts a customer's effective USD trust tier, where it came
// from and the net amount paid the rules read.
func requireTrust(t *testing.T, s *sales, customer billing.CustomerID, level string, source billing.TrustLevelSource, netPaid int64) billing.EffectiveTrustLevel {
	t.Helper()
	c, err := s.a.alpha.GetCustomer(t.Context(), customer)
	require.NoError(t, err)
	for _, l := range c.TrustLevels {
		if l.Currency == "USD" {
			require.Equal(t, level, l.TrustLevel)
			require.Equal(t, source, l.Source)
			require.EqualValues(t, netPaid, l.NetPaidAmount)
			return l
		}
	}
	t.Fatalf("customer %s has no USD trust level: %+v", customer, c.TrustLevels)
	return billing.EffectiveTrustLevel{}
}

// requireGraduated checks a $20 request against the tier's monthly quota.
func requireGraduated(t *testing.T, s *sales, customer billing.CustomerID, id string, graduated bool) {
	t.Helper()
	d := admitOne(t, s.a.alpha, reservation(customer, id, 20_000_000))
	if graduated {
		require.True(t, d.Allowed(), "the graduated tier's window admits it")
		d.release(t)
		return
	}
	requireLimitReached(t, d, "free-quota")
}

// trustViews resolves the customer's own USD requests.
func trustViews(t *testing.T, s *sales, customers ...billing.CustomerID) *billing.SyncLeasesResult {
	t.Helper()
	views := make([]billing.ViewParams, 0, len(customers))
	for _, c := range customers {
		views = append(views, billing.ViewParams{CustomerID: c, Invoker: c.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD"})
	}
	out := syncLease(t, s.a.alpha, billing.SyncLeasesParams{LeaseID: newLease(), Views: views})
	require.Len(t, out.LimitSets, len(customers))
	return out
}

// requireTierView checks the stored tier and its metered limit in a fresh view.
func requireTierView(t *testing.T, out *billing.SyncLeasesResult, i int, customer billing.CustomerID, tier string, source billing.TrustLevelSource, capacity int64) {
	t.Helper()
	set := out.LimitSets[i]
	require.NotNil(t, set)
	require.Nil(t, set.Refusal)
	require.Equal(t, tier, set.TrustLevel)
	require.Equal(t, source, set.TrustLevelSource)
	key := tier + "-quota"
	view := viewOf(t, out, customer)
	require.Len(t, view.Limits, 2, "balance and the customer's tier quota")
	line := lineOf(t, view, key)
	require.Equal(t, catalog.RatedSpendMeter, line.Meter)
	require.EqualValues(t, capacity, line.Capacity)
	require.Contains(t, set.Limits, key)
}

func TestTrustTiers(t *testing.T) {
	t.Run("OR-J23-S43/a-customer-graduates-once-its-net-amount-paid-reaches-a-tier", func(t *testing.T) {
		s := tieredSales(t, usdTier("builder", 15_000_000, 0))
		first := s.buy(t, "amount-1")
		paid := requireTrust(t, s, alice(s), freeTier, billing.TrustLevelDefault, 10_000_000)
		require.NotNil(t, paid.FirstPaidAt)
		require.True(t, paid.FirstPaidAt.Equal(first.CreatedAt), "the first payment starts the days")
		requireGraduated(t, s, alice(s), "short", false)
		s.buy(t, "amount-2")
		paid = requireTrust(t, s, alice(s), "builder", billing.TrustLevelRule, 20_000_000)
		require.True(t, paid.FirstPaidAt.Equal(first.CreatedAt), "a later payment keeps the first")
		requireGraduated(t, s, alice(s), "graduated", true)
		requireTrust(t, s, bob(s), freeTier, billing.TrustLevelDefault, 0)
	})

	t.Run("OR-J23-S44/a-tier-asking-days-since-the-first-payment-is-reached-once-they-pass", func(t *testing.T) {
		s := tieredSales(t, usdTier("patient", 0, 7))
		requireTrust(t, s, alice(s), freeTier, billing.TrustLevelDefault, 0)
		s.buy(t, "days-1")
		// Payments come first: none is dated ahead of the database's clock.
		first := *requireTrust(t, s, alice(s), freeTier, billing.TrustLevelDefault, 10_000_000).FirstPaidAt
		advanceTo(s.a.world, first.Add(7*24*time.Hour-time.Minute))
		requireTrust(t, s, alice(s), freeTier, billing.TrustLevelDefault, 10_000_000)
		requireTierView(t, trustViews(t, s, alice(s)), 0, alice(s), freeTier, billing.TrustLevelDefault, 5_000_000)
		advanceTo(s.a.world, first.Add(7*24*time.Hour))
		requireTrust(t, s, alice(s), freeTier, billing.TrustLevelDefault, 10_000_000)
		runRegistered(t, startFleet(t, s.a.world), "openrails.billing_pass", 1)
		requireTrust(t, s, alice(s), "patient", billing.TrustLevelRule, 10_000_000)
		out := trustViews(t, s, alice(s), bob(s))
		requireTierView(t, out, 0, alice(s), "patient", billing.TrustLevelRule, 50_000_000)
		requireTierView(t, out, 1, bob(s), freeTier, billing.TrustLevelDefault, 5_000_000)
	})

	t.Run("OR-J23-S45/a-tier-asking-an-amount-and-days-needs-both", func(t *testing.T) {
		s := tieredSales(t, usdTier("veteran", 15_000_000, 7))
		s.buy(t, "both-alice-1")
		s.buyAs(t, s.a.bobToken, "both-bob-1")
		s.buyAs(t, s.a.bobToken, "both-bob-2")
		requireTrust(t, s, alice(s), freeTier, billing.TrustLevelDefault, 10_000_000)
		first := *requireTrust(t, s, bob(s), freeTier, billing.TrustLevelDefault, 20_000_000).FirstPaidAt
		requireGraduated(t, s, bob(s), "paid-not-long", false)
		advanceTo(s.a.world, first.Add(7*24*time.Hour))
		runRegistered(t, startFleet(t, s.a.world), "openrails.billing_pass", 1)
		requireTrust(t, s, alice(s), freeTier, billing.TrustLevelDefault, 10_000_000)
		requireTrust(t, s, bob(s), "veteran", billing.TrustLevelRule, 20_000_000)
		out := trustViews(t, s, alice(s), bob(s))
		requireTierView(t, out, 0, alice(s), freeTier, billing.TrustLevelDefault, 5_000_000)
		requireTierView(t, out, 1, bob(s), "veteran", billing.TrustLevelRule, 50_000_000)
	})

	t.Run("OR-J23-S46/a-chargeback-or-refund-lowers-the-net-amount-paid-and-the-tier-drops", func(t *testing.T) {
		s := tieredSales(t, usdTier("builder", 15_000_000, 0))
		charged := s.buy(t, "drop-alice-1")
		s.buy(t, "drop-alice-2")
		refunded := s.buyAs(t, s.a.bobToken, "drop-bob-1")
		s.buyAs(t, s.a.bobToken, "drop-bob-2")
		requireTrust(t, s, alice(s), "builder", billing.TrustLevelRule, 20_000_000)
		requireTrust(t, s, bob(s), "builder", billing.TrustLevelRule, 20_000_000)
		requireGraduated(t, s, alice(s), "before-chargeback", true)

		s.chargeback(t, charged.ID, "dp_trust_drop")
		paid := requireTrust(t, s, alice(s), freeTier, billing.TrustLevelDefault, 10_000_000)
		require.NotNil(t, paid.FirstPaidAt, "the first payment was made, whatever became of it")
		requireGraduated(t, s, alice(s), "after-chargeback", false)

		_, err := s.a.alpha.RefundPayment(t.Context(), "trust-refund", refunded.ID, billing.RefundPaymentParams{Full: true, RefundReason: billing.RefundRequestedByCustomer})
		require.NoError(t, err)
		requireTrust(t, s, bob(s), freeTier, billing.TrustLevelDefault, 10_000_000)
	})

	t.Run("OR-J23-S47/an-assigned-tier-is-a-floor-under-the-earned-tier", func(t *testing.T) {
		s := tieredSales(t, usdTier("builder", 15_000_000, 0), usdTier("pro", 25_000_000, 0), usdTier("elite", 35_000_000, 0))
		assign := func(tier string) {
			t.Helper()
			_, err := s.a.alpha.UpdateCustomer(t.Context(), alice(s), billing.UpdateCustomerParams{TrustLevels: []billing.TrustLevel{{Currency: "USD", TrustLevel: tier}}})
			require.NoError(t, err)
		}
		s.buy(t, "floor-1")
		s.buy(t, "floor-2")
		requireTrust(t, s, alice(s), "builder", billing.TrustLevelRule, 20_000_000)

		// Below the earned tier, an assignment changes nothing.
		assign(freeTier)
		requireTrust(t, s, alice(s), "builder", billing.TrustLevelRule, 20_000_000)
		requireGraduated(t, s, alice(s), "assigned-below", true)

		// Above it, the assigned tier applies.
		assign("pro")
		requireTrust(t, s, alice(s), "pro", billing.TrustLevelExplicit, 20_000_000)
		requireTierView(t, trustViews(t, s, alice(s)), 0, alice(s), "pro", billing.TrustLevelExplicit, 50_000_000)

		// The earned tier rising past it takes over, with no refresh.
		s.buy(t, "floor-3")
		s.buy(t, "floor-4")
		requireTrust(t, s, alice(s), "elite", billing.TrustLevelRule, 40_000_000)
		requireTierView(t, trustViews(t, s, alice(s)), 0, alice(s), "elite", billing.TrustLevelRule, 50_000_000)

		// A tier the merchant does not declare outranks the declared ones.
		assign("partner")
		requireTrust(t, s, alice(s), "partner", billing.TrustLevelExplicit, 40_000_000)

		// Clearing the assignment leaves the earned tier, evaluated all along.
		assign("")
		requireTrust(t, s, alice(s), "elite", billing.TrustLevelRule, 40_000_000)
		c, err := s.a.alpha.GetCustomer(t.Context(), alice(s))
		require.NoError(t, err)
		require.Empty(t, c.Settings.TrustLevels)
	})

	t.Run("OR-J23-S48/a-gates-view-carries-the-computed-tier-and-its-policy", func(t *testing.T) {
		s := tieredSales(t, usdTier("builder", 15_000_000, 0))
		s.buy(t, "view-1")
		s.buy(t, "view-2")
		out := trustViews(t, s, alice(s), bob(s))
		requireTierView(t, out, 0, alice(s), "builder", billing.TrustLevelRule, 50_000_000)
		requireTierView(t, out, 1, bob(s), freeTier, billing.TrustLevelDefault, 5_000_000)
		// The gate decides on the set the view carries.
		requireGraduated(t, s, alice(s), "on-the-view", true)
		requireGraduated(t, s, bob(s), "on-the-view", false)
	})

	t.Run("OR-J23-S50/the-credit-line-and-delinquency-grace-follow-the-computed-tiers-policy", func(t *testing.T) {
		// The default tier's policy lends $10 with the merchant's grace (none);
		// a customer who paid $5 is a builder, lent $25 with 30 days' grace.
		a, _, customer := usageBillingWorld(t, true, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.BillingPolicies = []billing.BillingPolicy{{Name: "starter", OutstandingCapAmount: 10_000_000}, {Name: "builder", OutstandingCapAmount: 25_000_000, DelinquencyGraceDays: ptr(30)}}
			m.BillingPolicyBindings = []billing.BillingPolicyBinding{{PolicyName: "starter"}, {PolicyName: "builder", Tier: "builder"}}
			m.TrustTiers = []billing.TrustTier{usdTier("builder", 5_000_000, 0)}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		view := func() *billing.LimitSet {
			t.Helper()
			return syncLease(t, a.alpha, billing.SyncLeasesParams{LeaseID: newLease(), Views: []billing.ViewParams{computeView(customer)}}).LimitSets[0]
		}
		set := view()
		require.Equal(t, freeTier, set.TrustLevel)
		require.EqualValues(t, 10_000_000, set.CreditLine, "the default tier's cap")

		product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "starter-pack", DisplayName: "Starter pack"})
		require.NoError(t, err)
		price, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: product.ID, Key: "starter-pack", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 5_000_000}})
		require.NoError(t, err)
		invoice, err := a.alpha.CreateInvoice(t.Context(), "graduating-sale", billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: price.ID}}})
		require.NoError(t, err)
		_, err = a.alpha.RecordExternalPayment(t.Context(), billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: 5_000_000, TransactionID: "bank-receipt-graduates"})
		require.NoError(t, err)
		set = view()
		require.Equal(t, "builder", set.TrustLevel, "money the merchant recorded counts as paid")
		require.Equal(t, billing.TrustLevelRule, set.TrustLevelSource)
		require.EqualValues(t, 25_000_000, set.CreditLine, "the graduated tier's cap")

		usage := func() billing.Invoice {
			t.Helper()
			rows, err := a.alpha.ListInvoices(t.Context(), billing.InvoiceListParams{CustomerID: customer})
			require.NoError(t, err)
			for _, row := range rows.Items {
				if row.Usage != nil {
					return row
				}
			}
			require.FailNow(t, "no usage invoice")
			return billing.Invoice{}
		}
		oneUsage(t, a.alpha, usageInput(customer, "owed-by-a-builder", 3))
		a.clock.Advance(time.Second)
		fleet := quietFleet(t, a.world)
		runUsageDue(t, fleet)
		due := usage().Usage.DueAt
		advanceTo(a.world, nextHour(due))
		require.False(t, runPass(t, fleet))
		require.False(t, usage().Usage.Delinquent, "the graduated tier's 30 days' grace, not the merchant's none")
		advanceTo(a.world, nextHour(due.Add(30*24*time.Hour)))
		require.False(t, runPass(t, fleet))
		require.True(t, usage().Usage.Delinquent, "delinquent once the tier's grace ends")
	})

	t.Run("OR-J23-S54/a-tier-awaiting-refresh-serves-the-last-tier-and-refuses-no-batch", func(t *testing.T) {
		s := tieredSales(t, usdTier("builder", 15_000_000, 0))
		meterForCapture(t, s.a.world)
		s.buy(t, "last-1")
		s.buy(t, "last-2")
		requireTrust(t, s, alice(s), "builder", billing.TrustLevelRule, 20_000_000)

		// Another replica publishes a $5 builder; this one still serves $15.
		replica := tierReplica(t, s.a.world, usdTier("builder", 5_000_000, 0))
		s.buy(t, "last-3")
		s.buyAs(t, s.a.bobToken, "first-bob")
		requireTrust(t, s, alice(s), "builder", billing.TrustLevelRule, 30_000_000)
		requireTrust(t, s, bob(s), freeTier, billing.TrustLevelDefault, 10_000_000)
		require.Positive(t, tierRefreshesQueued(t, s.a.world), "a refresh waits")

		// Bob's first tier is pending: his view alone is refused.
		out := syncLease(t, s.a.alpha, billing.SyncLeasesParams{LeaseID: newLease(), Views: []billing.ViewParams{
			{CustomerID: alice(s), Invoker: alice(s).String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD"},
			{CustomerID: bob(s), Invoker: bob(s).String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD"},
		}})
		requireTierView(t, out, 0, alice(s), "builder", billing.TrustLevelRule, 50_000_000)
		require.Nil(t, out.LimitSets[1])
		require.Len(t, out.RefusedViews, 1)
		require.Equal(t, 1, out.RefusedViews[0].Index)
		require.Equal(t, http.StatusServiceUnavailable, out.RefusedViews[0].Status)
		require.Equal(t, billing.CodeTrustTierPending, out.RefusedViews[0].Error.Code)
		// One batch of both customers' usage, a failed request of Bob's among
		// it, settles all of it: Bob's counts in the default tier.
		usage := func(c billing.CustomerID, id string) billing.LeaseUsage {
			return billing.LeaseUsage{CustomerID: c, Invoker: c.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD",
				EventType: "compute", Dimensions: map[string]int64{"units": 1}, Amount: ptr(int64(1_000_000)), Source: "critical", SourceID: id}
		}
		failed := usage(bob(s), "bob-failed-work")
		failed.Outcome = billing.UsageFailed
		settleUsage(t, s.a.alpha, newLease(), numbered(1, usage(alice(s), "alice-work"), usage(bob(s), "bob-work"), failed)...)

		// A replica serving the active rules takes the refresh at once.
		startReplicaFleet(t, s.a.world, replica)
		awaitTrust(t, s, bob(s), "builder")
		requireTrust(t, s, bob(s), "builder", billing.TrustLevelRule, 10_000_000)
		requireTrust(t, s, alice(s), "builder", billing.TrustLevelRule, 30_000_000)
	})

	t.Run("OR-J23-S55/publishing-trust-rules-locks-no-tier-and-a-refresh-recomputes-them", func(t *testing.T) {
		s := tieredSales(t, usdTier("builder", 15_000_000, 0))
		s.buy(t, "rules-alice")
		s.buyAs(t, s.a.bobToken, "rules-bob")
		requireTrust(t, s, alice(s), freeTier, billing.TrustLevelDefault, 10_000_000)
		requireTrust(t, s, bob(s), freeTier, billing.TrustLevelDefault, 10_000_000)

		// A payment write in flight holds Alice's tier.
		held, err := s.a.pool.Begin(t.Context())
		require.NoError(t, err)
		_, err = held.Exec(t.Context(), "SELECT 1 FROM "+pgx.Identifier{s.a.schema, "money_accounts"}.Sanitize()+" WHERE merchant_id = $1 AND customer_id = $2 FOR NO KEY UPDATE",
			s.a.alpha.MerchantID().UUID(), alice(s).UUID())
		require.NoError(t, err)

		// Another replica publishes a $5 builder without waiting for it.
		type started struct {
			engine *openrails.Engine
			err    error
		}
		done := make(chan started, 1)
		go func() {
			engine, err := openrails.New(t.Context(), tierConfig(s.a.world, usdTier("builder", 5_000_000, 0)), s.a.deps)
			done <- started{engine, err}
		}()
		var replica *openrails.Engine
		t.Cleanup(func() {
			_ = held.Rollback(context.Background())
			if replica == nil {
				if r := <-done; r.engine != nil {
					_ = r.engine.Close(context.Background())
				}
			}
		})
		select {
		case r := <-done:
			require.NoError(t, r.err)
			replica = r.engine
			t.Cleanup(func() { require.NoError(t, replica.Close(context.Background())) })
		case <-time.After(20 * time.Second):
			require.FailNow(t, "publishing the rules waited on a customer's tier")
		}
		// The tiers computed under the $15 rules serve until recomputed.
		requireTrust(t, s, alice(s), freeTier, billing.TrustLevelDefault, 10_000_000)
		requireTrust(t, s, bob(s), freeTier, billing.TrustLevelDefault, 10_000_000)
		require.Positive(t, tierRefreshesQueued(t, s.a.world), "the publish queues their refresh")
		require.NoError(t, held.Rollback(t.Context()))

		startReplicaFleet(t, s.a.world, replica)
		awaitTrust(t, s, alice(s), "builder")
		awaitTrust(t, s, bob(s), "builder")
		requireTrust(t, s, alice(s), "builder", billing.TrustLevelRule, 10_000_000)
	})

	t.Run("OR-J23-S49/trust-tiers-that-cannot-be-met-in-order-are-refused", func(t *testing.T) {
		bound := func(tiers ...billing.TrustTier) billing.MerchantDeclaration {
			m := billing.MerchantDeclaration{MerchantDocument: billing.MerchantDocument{DisplayName: "Tiered", MerchantSettings: billing.MerchantSettings{
				BillingPolicies:       []billing.BillingPolicy{{Name: "capped", OutstandingCapAmount: 50_000_000}},
				BillingPolicyBindings: []billing.BillingPolicyBinding{{PolicyName: "capped", Tier: "builder"}, {PolicyName: "capped", Tier: "veteran"}},
				TrustTiers:            tiers,
			}}}
			return m
		}
		refused := map[string]struct {
			m    billing.MerchantDeclaration
			want string
		}{
			"twice":    {bound(usdTier("builder", 5_000_000, 0), usdTier("builder", 15_000_000, 0)), `trust_tiers names "builder" twice`},
			"default":  {bound(usdTier(freeTier, 5_000_000, 0)), `trust_tiers[0].name "free" is the default tier`},
			"unbound":  {bound(usdTier("ghost", 5_000_000, 0)), `trust tier "ghost" has no billing_policy_bindings entry`},
			"lower":    {bound(usdTier("builder", 15_000_000, 0), usdTier("veteran", 5_000_000, 7)), `trust_tiers[1] (veteran) asks no more than builder in USD`},
			"same":     {bound(usdTier("builder", 15_000_000, 7), usdTier("veteran", 15_000_000, 7)), `trust_tiers[1] (veteran) asks no more than builder in USD`},
			"scale":    {bound(usdTier("builder", 50, 0)), `trust_tiers[0].requirements[0].net_paid_amount 50 is not whole minor units of USD`},
			"nothing":  {bound(usdTier("builder", 0, 0)), `trust_tiers[0].requirements[0] asks nothing`},
			"negative": {bound(usdTier("builder", -10_000, 0)), `trust_tiers[0].requirements[0]: net_paid_amount must be >= 0`},
			"twice-in": {bound(billing.TrustTier{Name: "builder", Requirements: []billing.TrustTierRequirement{{Currency: "USD", NetPaidAmount: 10_000}, {Currency: "usd", DaysSinceFirstPayment: 1}}}), `trust_tiers[0] (builder) names USD twice`},
			"empty":    {bound(billing.TrustTier{Name: "builder"}), `trust_tiers[0] (builder) has no requirements`},
		}
		w := newWorld(t, func(w *world) {
			setCfgMerchant(&w.cfg, "alpha", bound(usdTier("builder", 5_000_000, 0), usdTier("veteran", 5_000_000, 7)))
			for slug, c := range refused {
				setCfgMerchant(&w.cfg, slug, c.m)
			}
		})
		state := configurationState(t, w.engine)
		for slug, c := range refused {
			require.ErrorContains(t, state, "merchants."+slug+".merchant: settings: "+c.want, slug)
		}
		require.NotContains(t, state.Error(), "merchants.alpha.", "tiers asking more of days alone serve")
		served, err := w.alpha.GetMerchantConfiguration(t.Context())
		require.NoError(t, err)
		require.Len(t, served.TrustTiers, 2)

		a, _ := newPSPWorld(t)
		valid := bound(usdTier("builder", 5_000_000, 0)).MerchantSettings
		edited, err := a.alphaRemote.UpdateMerchantConfiguration(t.Context(), billing.UpdateMerchantConfigurationParams{MerchantSettings: &valid})
		require.NoError(t, err)
		require.Equal(t, []billing.TrustTier{usdTier("builder", 5_000_000, 0)}, edited.TrustTiers)
		for slug, c := range refused {
			_, err := a.alphaRemote.UpdateMerchantConfiguration(t.Context(), billing.UpdateMerchantConfigurationParams{MerchantSettings: &c.m.MerchantSettings})
			refusal := requireCode(t, err, billing.CodeInvalidParam)
			require.Contains(t, refusal.Message, c.want, slug)
		}
		after, err := a.alphaRemote.GetMerchantConfiguration(t.Context())
		require.NoError(t, err)
		require.Equal(t, edited.Revision, after.Revision, "a refused edit writes nothing")
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "tier-receipt", DisplayName: "Tier receipt"})
		require.NoError(t, err)
		price, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: product.ID, Key: "tier-receipt", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 5_000_000}})
		require.NoError(t, err)
		invoice, err := a.alpha.CreateInvoice(t.Context(), "tier-policy-sale", billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: price.ID}}})
		require.NoError(t, err)
		_, err = a.alpha.RecordExternalPayment(t.Context(), billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: 5_000_000, TransactionID: "tier-policy-receipt"})
		require.NoError(t, err)
		s := &sales{a: a}
		requireTrust(t, s, customer, "builder", billing.TrustLevelRule, 5_000_000)
		startFleet(t, a.world)
		stricter := bound(usdTier("builder", 6_000_000, 0)).MerchantSettings
		_, err = a.alphaRemote.UpdateMerchantConfiguration(t.Context(), billing.UpdateMerchantConfigurationParams{MerchantSettings: &stricter})
		require.NoError(t, err)
		awaitTrust(t, s, customer, freeTier)
		requireTrust(t, s, customer, freeTier, billing.TrustLevelDefault, 5_000_000)

	})
}

// tierConfig is w's configuration with merchant alpha declaring tiers.
func tierConfig(w *world, tiers ...billing.TrustTier) openrails.Config {
	cfg := w.cfg
	cfg.Merchants = append([]billing.MerchantDeclaration(nil), w.cfg.Merchants...)
	m := cfgMerchant(cfg, "alpha")
	m.TrustTiers = tiers
	setCfgMerchant(&cfg, "alpha", m)
	return cfg
}

// tierReplica is another engine on w's database on tierConfig: loading it
// publishes the tiers while w's engine still serves its own.
func tierReplica(t *testing.T, w *world, tiers ...billing.TrustTier) *openrails.Engine {
	t.Helper()
	engine, err := openrails.New(t.Context(), tierConfig(w, tiers...), w.deps)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, engine.Close(context.Background())) })
	return engine
}

// startReplicaFleet runs engine's jobs on a fleet of its own.
func startReplicaFleet(t *testing.T, w *world, engine *openrails.Engine) {
	t.Helper()
	fleet, err := riverhelpers.New(t.Context(), w.pool, &river.Config{Schema: w.schema + "_river", Logger: w.deps.Logger,
		Queues: map[string]river.QueueConfig{openrails.QueueBilling: {MaxWorkers: 2}}}, engine.RiverJobs())
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, fleet.StopAndCancel(ctx))
	})
	require.NoError(t, engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
	require.NoError(t, fleet.Start(t.Context()))
}

// tierRefreshesQueued is how many tier refreshes wait to run.
func tierRefreshesQueued(t *testing.T, w *world) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()+
		" WHERE kind = 'openrails.tier_refresh' AND state IN ('available', 'pending', 'retryable', 'scheduled')").Scan(&n))
	return n
}

// awaitTrust waits for a refresh to bring the customer's USD tier to level.
func awaitTrust(t *testing.T, s *sales, customer billing.CustomerID, level string) {
	t.Helper()
	require.Eventually(t, func() bool {
		c, err := s.a.alpha.GetCustomer(t.Context(), customer)
		if err != nil {
			return false
		}
		for _, l := range c.TrustLevels {
			if l.Currency == "USD" {
				return l.TrustLevel == level
			}
		}
		return false
	}, 20*time.Second, 50*time.Millisecond, "the refresh brings %s to %s", customer, level)
}
