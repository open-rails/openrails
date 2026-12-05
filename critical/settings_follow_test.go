//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

const settingsFollowKind = "openrails.settings_follow"

// settingsFollows counts the settings follow-ups in states.
func settingsFollows(t *testing.T, fleet *river.Client[pgx.Tx], states ...rivertype.JobState) int {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(settingsFollowKind).States(states...).First(100))
	require.NoError(t, err)
	return len(jobs.Jobs)
}

// queuedFollows counts the follow-ups waiting in the world's River schema,
// read without a fleet.
func queuedFollows(t *testing.T, w *world) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()+
		" WHERE kind = $1 AND state = 'available'", settingsFollowKind).Scan(&n))
	return n
}

// followed waits until every settings follow-up queued has completed.
func followed(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	eventually(t, func() bool {
		return settingsFollows(t, fleet, rivertype.JobStateAvailable, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled, rivertype.JobStatePending) == 0 &&
			settingsFollows(t, fleet, rivertype.JobStateCompleted) > 0
	}, 20*time.Second, 20*time.Millisecond, "the settings follow-ups ran")
}

// setVault rewrites the merchant's vault with settings, as an operator does.
func setVault(t *testing.T, v *vaultCards, settings map[string]any) {
	t.Helper()
	vaults, err := invoke[*billing.ListPage[billing.Custodian]](t.Context(), v.alphaRemote, "ListCustodians")
	require.NoError(t, err)
	var revision int64
	for _, item := range vaults.Items {
		if item.Key == "owned" {
			revision = item.Revision
		}
	}
	all := map[string]any{"public_api_key": "public-merchant"}
	for key, value := range settings {
		all[key] = value
	}
	_, err = invoke[*billing.Custodian](t.Context(), v.alphaRemote, "SetCustodian", "owned", billing.SetCustodianParams{ExpectedRevision: revision, Kind: "basis_theory", Environment: "test",
		AccountID: merchantBTTenant, Settings: all, Credentials: map[string]string{"api_key": "private-merchant"}})
	require.NoError(t, err)
}

// graduatedMeter prices compute usage in graduated bands: the first unit of a
// period at $10, each later one at $1.
func graduatedMeter(t *testing.T, client *openrails.Client) {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: "usage-compute", DisplayName: "Usage compute"})
	require.NoError(t, err)
	one := decQty(catalog.Unit)
	price := billing.CreatePriceParams{ProductID: product.ID, Key: "compute", Kind: catalog.PriceMetered, Currency: "USD",
		Metered: &catalog.MeteredPrice{Meter: "compute", MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelTiered,
			Tiered: &catalog.TieredPrice{Mode: catalog.TierModeGraduated, Tiers: []catalog.RateTier{{UpTo: &one, UnitAmount: decUSD(10_000_000)}, {UnitAmount: decUSD(1_000_000)}}}}}}}
	_, err = setMeterAndPrice(t.Context(), client, "compute", billing.SetMeterParams{EventType: "compute", ValueProperty: "units", Aggregation: catalog.AggregationSum}, price)
	require.NoError(t, err)
}

// sessionCatalog is three uses an hour its first use opens, for every
// customer.
const sessionCatalog = `schema_version: 1
meters:
  session-uses: {event_type: session-use, aggregation: count}
allowances:
  sessions: {meter: session-uses, amount: "3", usage_period: {interval: "1 hour", anchor: first_use}}
`

func sessionLine(t *testing.T, client *openrails.Client, customer billing.CustomerID) billing.CustomerAllowance {
	t.Helper()
	for _, line := range mustAllowances(t, client, customer) {
		if line.Allowance == "sessions" {
			return line
		}
	}
	t.Fatalf("customer %s holds no session", customer)
	return billing.CustomerAllowance{}
}

func TestSettingsFollow(t *testing.T) {
	t.Run("OR-J25-S53/a-changed-default-low-line-tells-customers-under-it-once-whatever-the-order-or-retries", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		meterForCapture(t, a.world)
		setLines := func(amount int64) {
			t.Helper()
			_, err := a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{MerchantSettings: &billing.MerchantSettings{
				BalanceNotices: &billing.BalanceNoticeSettings{LowAmounts: []billing.BalanceNoticeAmount{{Currency: walletUnit, Amount: decCredits(amount)}}}}})
			require.NoError(t, err)
		}
		setLines(600)
		inherits, _ := fundForBalance(t, a.world, 1000, nil)
		own, _ := fundForBalance(t, a.world, 1000, nil)
		_, err := a.alpha.Customers().Update(t.Context(), own, billing.UpdateCustomerParams{LowBalanceLines: []billing.LowBalanceLine{{Currency: walletUnit, Amount: ptr(decCredits(500))}}})
		require.NoError(t, err)
		spend(t, a.alpha, inherits, "above-600", 300)
		spend(t, a.alpha, own, "above-500", 300)
		require.Empty(t, balanceFacts(t, a.world, inherits, "balance.low"), "700 is above the merchant's 600")

		// Each change commits its follow-up with itself; no process has run
		// them, and they run in whatever order the fleet takes them.
		queued := queuedFollows(t, a.world)
		setLines(800)
		setLines(700)
		setLines(800)
		require.Equal(t, queued+3, queuedFollows(t, a.world), "each change queued its own follow-up")
		require.Empty(t, balanceFacts(t, a.world, inherits, "balance.low"))

		fleet := quietFleet(t, a.world)
		followed(t, fleet)
		low := balanceFacts(t, a.world, inherits, "balance.low")
		require.Len(t, low, 1, "under the changed line, told once")
		require.Equal(t, "8", low[0]["low_balance_amount"])
		require.Empty(t, balanceFacts(t, a.world, own, "balance.low"), "a customer's own line is its own")

		// A follow-up River runs again tells no one twice.
		done, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(settingsFollowKind).States(rivertype.JobStateCompleted).First(100))
		require.NoError(t, err)
		for _, job := range done.Jobs {
			_, err := fleet.JobRetry(t.Context(), job.ID)
			require.NoError(t, err)
		}
		followed(t, fleet)
		require.Len(t, balanceFacts(t, a.world, inherits, "balance.low"), 1, "a retried follow-up re-tells nothing")
	})

	t.Run("OR-J12-S95/arming-a-vaults-updater-checks-the-cards-renewals-already-pay-on", func(t *testing.T) {
		v := newVaultCards(t, false, false)
		card := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		v.subscribe(t, v.aliceToken, "daily", 24, 23_000_000, card)
		v.saveCard(t, v.aliceToken, "4000056655665556", "visa", "5556")
		fleet := startVaultFleet(t, v)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Empty(t, v.vendor.updaterAsked(), "an unarmed vault's cards are never checked")

		// Armed while the renewal stands: no renewal change marks the card.
		// It is due once every replica serves the change.
		setVault(t, v, map[string]any{"account_updater": true})
		followed(t, fleet)
		v.clock.Advance(time.Minute)
		checkAhead(t, v, fleet, 1)
		require.Equal(t, []string{v.token(t, "1111")}, v.vendor.updaterAsked(), "the renewing card, inside its window, is checked now; the unused card is not")

		// Another change marks it again; checked since its window opened, it
		// is not asked again.
		jobs := refreshJobs(t, fleet)
		setVault(t, v, map[string]any{"account_updater": true, "account_updater_lookahead_days": 20})
		followed(t, fleet)
		v.clock.Advance(time.Minute)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Equal(t, jobs, refreshJobs(t, fleet), "no refresh is queued")
		require.Len(t, v.vendor.updaterAsked(), 1)
	})

	t.Run("OR-J12-S96/network-tokens-turned-on-are-provisioned-for-renewing-cards-with-no-customer-present", func(t *testing.T) {
		v := newVaultCards(t, false, false)
		card := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		v.subscribe(t, v.aliceToken, "daily", 24, 23_000_000, card)
		other := v.saveCard(t, v.aliceToken, "4000056655665556", "visa", "5556")
		fleet := startVaultFleet(t, v)
		sales := len(v.journal.core.Sales())

		setVault(t, v, map[string]any{"network_tokens": true})
		followed(t, fleet)
		v.clock.Advance(time.Minute)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Equal(t, []string{v.token(t, "1111")}, v.vendor.networkTokensAsked(), "the renewing card only")
		var token *string
		require.NoError(t, v.pool.QueryRow(t.Context(), "SELECT network_token_id FROM "+pgx.Identifier{v.schema, "payment_methods"}.Sanitize()+" WHERE id = $1", card.ID.UUID()).Scan(&token))
		require.NotNil(t, token)
		require.Equal(t, "nt-"+v.token(t, "1111"), *token, "the card keeps its network token")
		require.Len(t, v.journal.core.Sales(), sales, "provisioning charged nothing and asked no customer")

		// A card that starts renewing later gets its token at its next look.
		v.subscribe(t, v.aliceToken, "weekly", 7*24, 9_000_000, other)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.ElementsMatch(t, []string{v.token(t, "1111"), v.token(t, "5556")}, v.vendor.networkTokensAsked())

		// Turned off and on again, the cards holding a token get no other.
		setVault(t, v, map[string]any{"network_tokens": false})
		setVault(t, v, map[string]any{"network_tokens": true})
		followed(t, fleet)
		v.clock.Advance(time.Minute)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Len(t, v.vendor.networkTokensAsked(), 2)
	})

	t.Run("OR-J26-S79/a-changed-billing-day-moves-inheriting-accounts-and-their-pricing-from-their-next-bill", func(t *testing.T) {
		a, _, customer := usageBillingAccount(t, false)
		graduatedMeter(t, a.alpha)
		oneUsage(t, a.alpha, usageInput(customer, "before-the-change", 1))
		bill := billDate(a.clock.Now())
		sameInstant(t, bill, nextUsageBill(t, a.alpha, customer).UTC())
		c, err := a.alpha.Customers().Get(t.Context(), customer)
		require.NoError(t, err)
		require.Nil(t, c.Settings.UsageBilling[0].BillingAnchor, "the customer bills on the merchant's day, no anchor of its own")

		// The 20th falls inside the period that ends on the 25th: it ends on its
		// scheduled date, and usage in it keeps its place in the bands.
		a.restartWith(t, func(cfg *openrails.Config) {
			m := cfgMerchant(*cfg, "alpha")
			terms := *m.UsageBilling
			terms.BillingDay = 20
			m.UsageBilling = &terms
			setCfgMerchant(cfg, "alpha", m)
		})
		sameInstant(t, bill, nextUsageBill(t, a.alpha, customer).UTC(), "the bill already scheduled keeps its date")
		oneUsage(t, a.alpha, usageInput(customer, "after-the-change", 1))
		a.clock.advanceTo(bill.Add(time.Second))
		fleet := startFleet(t, a.world)
		runUsageDue(t, fleet)
		var invoices []billing.Invoice
		eventually(t, func() bool { invoices = usageInvoices(t, a.alpha, customer); return len(invoices) == 1 }, 20*time.Second, 50*time.Millisecond)
		require.Equal(t, decUSD(11_000_000), invoices[0].Total, "one period: the second unit is priced past the first band")

		// A unit dated before the bill, arriving after it, is priced in the
		// period it belongs to: its third unit.
		available := func() int64 {
			t.Helper()
			b, err := invoke[*billing.Wallet](t.Context(), a.alpha, "GetWallet", customer, billing.GetWalletParams{Currency: "USD"})
			require.NoError(t, err)
			return parseUSD(t, b.AvailableAmount)
		}
		before := available()
		late := usageInput(customer, "late-before-the-bill", 1)
		dated := bill.Add(-10 * time.Minute)
		late.Timestamp, late.AdmittedAt = dated, ptr(dated)
		a.clock.Advance(10 * time.Minute)
		settleUsage(t, a.alpha, streamMintedAt(dated), late)
		require.EqualValues(t, 1_000_000, before-available(), "the late unit is priced in the period the bill ended, past the first band")

		oneUsage(t, a.alpha, usageInput(customer, "after-the-bill", 1))
		sameInstant(t, dayOfMonth(bill, 20), nextUsageBill(t, a.alpha, customer).UTC(), "the next bill runs to the new day")
	})

	t.Run("OR-J23-S74/a-sessions-length-is-read-from-its-declaration-while-it-counts-usage", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, sessionCatalog)
		customer := billing.CustomerID(uuid.New())
		use := func(key string) {
			t.Helper()
			out, err := invoke[*billing.Consumption](t.Context(), a.alpha, "Consume", key, strict(customer, key, "session-use"))
			require.NoError(t, err)
			require.Nil(t, out.Refusal)
		}
		resize := func(interval string) error {
			t.Helper()
			current, err := invoke[*billing.Allowance](t.Context(), a.alpha, "GetAllowance", "sessions")
			require.NoError(t, err)
			_, err = invoke[*billing.Allowance](t.Context(), a.alpha, "SetAllowance", "sessions", billing.SetAllowanceParams{Meter: *current.Meter, Amount: current.Amount,
				UsagePeriod: &catalog.UsagePeriod{Interval: interval, Anchor: catalog.AnchorFirstUse}, Overrun: current.Overrun, ExpectedRevision: &current.Revision})
			return err
		}
		use("first")
		opened := sessionLine(t, a.alpha, customer).WindowStartsAt
		require.NotNil(t, opened)

		// Lengthened: the open session takes the new length from its start, and
		// a use inside it counts there.
		require.NoError(t, resize("2 days"), "a first-use window's length changes while it counts usage")
		line := sessionLine(t, a.alpha, customer)
		same(t, opened, line.WindowStartsAt)
		sameInstant(t, opened.Add(48*time.Hour), *line.ResetsAt, "the open session runs its new length")
		a.clock.Advance(61 * time.Minute)
		use("second")
		line = sessionLine(t, a.alpha, customer)
		require.Equal(t, decQty(2*catalog.Unit), line.Used, "the same session")
		same(t, opened, line.WindowStartsAt)

		// Shortened past now: the open session has ended, and the next use
		// opens one of the new length.
		a.clock.Advance(40 * time.Minute)
		require.NoError(t, resize("30 minutes"))
		require.Nil(t, sessionLine(t, a.alpha, customer).WindowStartsAt, "shortened past now, the open session ended")
		use("third")
		line = sessionLine(t, a.alpha, customer)
		require.Equal(t, decQty(catalog.Unit), line.Used)
		// It opens at the 30-second bucket the use falls in (a sixtieth of the
		// window), where the store counts a synced use of that instant.
		sameInstant(t, a.clock.Now().UTC().Truncate(30*time.Second), line.WindowStartsAt.UTC())
		sameInstant(t, line.WindowStartsAt.Add(30*time.Minute), *line.ResetsAt)
	})
}
