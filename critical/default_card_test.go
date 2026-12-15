//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/stretchr/testify/require"
)

// defaultCard is the customer's default card at the merchant c serves.
func defaultCard(t *testing.T, c *openrails.Client, customer billing.CustomerID) *billing.PaymentMethodID {
	t.Helper()
	read, err := c.Customers().Get(t.Context(), customer)
	require.NoError(t, err)
	return read.DefaultPaymentMethodID
}

// chargedCard is the card sub charges: its own, else its customer's default.
func chargedCard(t *testing.T, a *authorityWorld, sub *billing.Subscription) billing.PaymentMethodID {
	t.Helper()
	if sub.PaymentMethodID != nil {
		return *sub.PaymentMethodID
	}
	card := defaultCard(t, a.alpha, sub.CustomerID)
	require.NotNil(t, card, "subscription %s charges a card", sub.ID)
	return *card
}

// agreementOf is the card sub's live recurring agreement is on, and the
// storing transaction it cites.
func agreementOf(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) (billing.PaymentMethodID, string) {
	t.Helper()
	var card uuid.UUID
	var initial string
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT payment_method_id, initial_transaction_id FROM "+pgx.Identifier{a.schema, "mandates"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'recurring' AND status = 'active'", a.alpha.MerchantID().UUID(), sub.UUID()).Scan(&card, &initial))
	return billing.PaymentMethodID(card), initial
}

// ownCard is the card sub keeps as its own; nil while it follows the default.
func ownCard(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) *billing.PaymentMethodID {
	t.Helper()
	current, err := a.alpha.Subscriptions().Get(t.Context(), sub)
	require.NoError(t, err)
	return current.PaymentMethodID
}

// lastSale is the latest approved sale on the card ending last4.
func lastSale(t *testing.T, j *nmiJournal, last4 string) nmimock.Sale {
	t.Helper()
	var out *nmimock.Sale
	for _, sale := range j.core.Sales() {
		if sale.Card.Last4 == last4 && sale.Declined == "" {
			out = &sale
		}
	}
	require.NotNil(t, out, "a sale on the card ending %s", last4)
	return *out
}

// vaultHolding is the NMI vault holding the card ending last4.
func vaultHolding(t *testing.T, j *nmiJournal, last4 string) string {
	t.Helper()
	for _, v := range j.core.Vaults() {
		if v.Card.Last4 == last4 {
			return v.ID
		}
	}
	t.Fatalf("no vault holds %s", last4)
	return ""
}

// scheduleUpdates counts the schedule updates NMI received.
func scheduleUpdates(j *nmiJournal) int {
	return len(j.core.CallsTo(http.MethodPost, "transact.php", func(v url.Values) bool { return v.Get("recurring") == "update_subscription" }))
}

// scheduleSwaps are the statuses of sub's payment-source swaps, oldest first.
func scheduleSwaps(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) []string {
	t.Helper()
	rows, err := a.pool.Query(t.Context(), "SELECT status FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'nmi_payment_source_update' ORDER BY created_at, id", a.alpha.MerchantID().UUID(), sub.UUID())
	require.NoError(t, err)
	statuses, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return statuses
}

// followingSchedule is alice's imported NMI schedule moved onto a card she
// saved and made her default, which it then follows; it returns the schedule
// and the card.
func followingSchedule(t *testing.T, a *authorityWorld, j *nmiJournal) (*billing.Subscription, billing.PaymentMethod) {
	t.Helper()
	sub, _ := importNMISchedule(t, a, j, catalog.Field[int]{}, nil)
	card := saveStoredCard(t, a, a.aliceToken, billing.PSPID(pspIDs(t, a.alpha)["nmi"]), j.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "1881", Exp: "1235"}))
	setDefaultCard(t, a, a.aliceToken, card.ID)
	status, raw := a.request(t, http.MethodPut, "/v1/me/subscriptions/"+sub.ID.String()+"/payment-method", a.aliceToken, billing.SetSubscriptionPaymentMethodParams{})
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Equal(t, vaultHolding(t, j, "1881"), j.core.Schedule(*sub.RailSubscriptionID).Vault)
	require.Nil(t, ownCard(t, a, sub.ID))
	return sub, card
}

// buyWithNewCard checks out a weekly engine plan paid with a new card ending
// last4, keeping the customer's default when keep.
func buyWithNewCard(t *testing.T, a *authorityWorld, j *nmiJournal, key, last4 string, keep bool) *billing.Subscription {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{key + ":member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key + "-weekly", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(7 * 24), AccessDurationHours: ptr(7 * 24)}})
	require.NoError(t, err)
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true), KeepDefault: keep,
		Payment: &billing.PaymentParams{Token: j.core.Tokenize(nmimock.Card{Brand: "visa", Last4: last4, Exp: "1235"}), BillingDetails: billedTo("US", "10001")}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	return sub
}

func TestDefaultCard(t *testing.T) {
	t.Run("OR-J12-S206/two-buys-with-two-cards-follow-the-latest-default", func(t *testing.T) {
		v := newVaultCards(t, false, false)
		first := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		second := v.saveCard(t, v.aliceToken, "4242424242424242", "visa", "4242")
		alice := first.CustomerID

		// The first card paid with becomes the default; the subscription
		// follows it.
		older := v.subscribe(t, v.aliceToken, "older-plan", 24, 10_000_000, first)
		require.Nil(t, older.PaymentMethodID, "buying sets no card of its own")
		require.Equal(t, &first.ID, defaultCard(t, v.alpha, alice))

		// Paying with another card makes it the default: the most recent card
		// wins, and the older subscription's agreement moves to it.
		newer := v.subscribe(t, v.aliceToken, "newer-plan", 24, 10_000_000, second)
		require.Nil(t, newer.PaymentMethodID)
		require.Equal(t, &second.ID, defaultCard(t, v.alpha, alice))
		for _, sub := range []billing.SubscriptionID{older.ID, newer.ID} {
			require.Nil(t, ownCard(t, v.authorityWorld, sub), "subscription %s follows the default", sub)
			card, _ := agreementOf(t, v.authorityWorld, sub)
			require.Equal(t, second.ID, card, "subscription %s renews on the default", sub)
		}

		// Both renew on the new default, each citing its own agreement.
		fleet := startVaultFleet(t, v)
		due := *older.CurrentPeriodEndsAt
		v.clock.advanceTo(due)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewedPast(t, v.authorityWorld, older.ID, due)
		renewedPast(t, v.authorityWorld, newer.ID, *newer.CurrentPeriodEndsAt)
		require.Equal(t, 1, approvedSales(v.journal, "1111"), "the first card paid its purchase only")
		require.Equal(t, 3, approvedSales(v.journal, "4242"))
		_, cited := agreementOf(t, v.authorityWorld, older.ID)
		require.NotEmpty(t, cited)
		require.Equal(t, cited, lastSale(t, v.journal, "4242").Initial)
	})

	t.Run("OR-J12-S207/an-explicit-pin-holds-through-a-purchase-and-a-default-change", func(t *testing.T) {
		v := newVaultCards(t, false, false)
		first := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		second := v.saveCard(t, v.aliceToken, "4242424242424242", "visa", "4242")
		third := v.saveCard(t, v.aliceToken, "5555555555554444", "mastercard", "4444")
		alice := first.CustomerID
		pinned := v.subscribe(t, v.aliceToken, "pinned-plan", 24, 10_000_000, first)

		// The customer charges it to the first card explicitly.
		status, raw := selectCard(t, v.authorityWorld, pinned.ID, first.ID)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, &first.ID, ownCard(t, v.authorityWorld, pinned.ID))

		// A purchase with another card and a default change move only what
		// follows the default.
		following := v.subscribe(t, v.aliceToken, "following-plan", 24, 10_000_000, second)
		require.Equal(t, &second.ID, defaultCard(t, v.alpha, alice))
		setDefaultCard(t, v.authorityWorld, v.aliceToken, third.ID)
		require.Equal(t, &first.ID, ownCard(t, v.authorityWorld, pinned.ID))
		card, _ := agreementOf(t, v.authorityWorld, pinned.ID)
		require.Equal(t, first.ID, card, "the pinned subscription keeps its card")
		require.Nil(t, ownCard(t, v.authorityWorld, following.ID))
		card, _ = agreementOf(t, v.authorityWorld, following.ID)
		require.Equal(t, third.ID, card, "the following one moves")

		// Unpinned, it follows the default.
		followDefault(t, v.authorityWorld, pinned.ID)
		require.Nil(t, ownCard(t, v.authorityWorld, pinned.ID))
		card, _ = agreementOf(t, v.authorityWorld, pinned.ID)
		require.Equal(t, third.ID, card)
	})

	t.Run("OR-J12-S208/a-default-change-moves-an-unpinned-renewal", func(t *testing.T) {
		v := newVaultCards(t, false, false)
		first := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		second := v.saveCard(t, v.aliceToken, "4242424242424242", "visa", "4242")
		sub := v.subscribe(t, v.aliceToken, "moved-renewal", 24, 10_000_000, first)
		require.Nil(t, sub.PaymentMethodID)

		// A new default takes the subscription's agreement, stored by a
		// verification on its account.
		setDefaultCard(t, v.authorityWorld, v.aliceToken, second.ID)
		card, cited := agreementOf(t, v.authorityWorld, sub.ID)
		require.Equal(t, second.ID, card)

		// The next renewal charges it, citing that agreement.
		fleet := startVaultFleet(t, v)
		due := *sub.CurrentPeriodEndsAt
		v.clock.advanceTo(due)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewedPast(t, v.authorityWorld, sub.ID, due)
		require.Equal(t, 1, approvedSales(v.journal, "1111"))
		require.Equal(t, 1, approvedSales(v.journal, "4242"))
		require.Equal(t, cited, lastSale(t, v.journal, "4242").Initial)
	})

	t.Run("OR-J12-S209/keeping-the-default-at-checkout-gives-the-purchase-its-own-card", func(t *testing.T) {
		v := newVaultCards(t, false, false)
		first := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		second := v.saveCard(t, v.aliceToken, "4242424242424242", "visa", "4242")
		alice := first.CustomerID
		older := v.subscribe(t, v.aliceToken, "default-plan", 24, 10_000_000, first)

		// The customer keeps their default: the new card pays its own
		// subscription and nothing else moves.
		kept := v.subscribeKeeping(t, v.aliceToken, "kept-plan", 24, 10_000_000, second)
		require.Equal(t, &first.ID, defaultCard(t, v.alpha, alice))
		require.Equal(t, &second.ID, kept.PaymentMethodID, "the purchase keeps the card it chose")
		card, _ := agreementOf(t, v.authorityWorld, kept.ID)
		require.Equal(t, second.ID, card)
		require.Nil(t, ownCard(t, v.authorityWorld, older.ID))
		card, _ = agreementOf(t, v.authorityWorld, older.ID)
		require.Equal(t, first.ID, card)
	})

	t.Run("OR-J12-S210/paying-a-renewal-with-another-card-makes-it-the-default", func(t *testing.T) {
		v := newVaultCards(t, false, false)
		first := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		second := v.saveCard(t, v.aliceToken, "4242424242424242", "visa", "4242")
		sub := v.subscribe(t, v.aliceToken, "paid-renewal", 7*24, 10_000_000, first)
		fleet := startVaultFleet(t, v)
		v.journal.core.SetDecline("1111", "202")
		due := *sub.CurrentPeriodEndsAt
		v.clock.advanceTo(due)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, v.authorityWorld, sub.ID, "past_due")

		// The customer pays the renewal with another card: it becomes the
		// default, which the subscription keeps following.
		status, raw := payMyRenewal(t, v.authorityWorld, renewalInvoice(t, v.authorityWorld, sub.ID, due), second.ID, "pay-with-another-card")
		require.Equal(t, http.StatusOK, status, string(raw))
		eventually(t, func() bool {
			return renewalInvoice(t, v.authorityWorld, sub.ID, due).Status == billing.InvoicePaid
		}, 20*time.Second, 20*time.Millisecond, "the renewal is paid")
		require.Equal(t, &second.ID, defaultCard(t, v.alpha, first.CustomerID))
		require.Nil(t, ownCard(t, v.authorityWorld, sub.ID), "it still follows the default")
		card, _ := agreementOf(t, v.authorityWorld, sub.ID)
		require.Equal(t, second.ID, card)
	})

	t.Run("OR-J12-S211/one-customer-has-a-default-at-each-merchant", func(t *testing.T) {
		a, journal := newNMIWorld(t, func(w *world) {
			beta := cfgMerchant(w.cfg, "beta")
			beta.PSPs = billing.PSPs{"nmi": billing.NMIPSP{GatewayID: "critical-gateway-beta", Environment: billing.EnvironmentTest, SecurityKey: "critical-nmi-key-beta",
				WebhookSigningSecret: "critical-nmi-webhook-beta", TokenizationKey: "critical-collect-key-beta"}.PSPConfig()}
			setCfgMerchant(&w.cfg, "beta", beta)
		})
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		atBeta := a.signedToken(t, func(_ map[string]any, claims map[string]any) {
			claims["group_id"] = a.beta.MerchantID().String()
		})
		status, raw := a.request(t, http.MethodGet, "/v1/me", atBeta, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		card := func(last4 string) string {
			return journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: last4, Exp: "1235"})
		}

		// The same customer saves a card at each merchant and makes it the
		// default there.
		alphaCard := saveStoredCard(t, a, a.aliceToken, billing.PSPID(pspIDs(t, a.alpha)["nmi"]), card("1881"))
		betaCard := saveStoredCard(t, a, atBeta, billing.PSPID(pspIDs(t, a.beta)["nmi"]), card("2992"))
		require.Equal(t, alice, alphaCard.CustomerID)
		require.Equal(t, alice, betaCard.CustomerID)
		setDefaultCard(t, a, a.aliceToken, alphaCard.ID)
		setDefaultCard(t, a, atBeta, betaCard.ID)

		// A purchase at one merchant with a new card makes it the default
		// there alone.
		sub := buyNMIEngine(t, a, journal, a.aliceToken, "alpha-plan", "3003")
		bought := defaultCard(t, a.alpha, alice)
		require.NotNil(t, bought)
		require.NotEqual(t, alphaCard.ID, *bought, "the card paid with is alpha's default")
		agreed, _ := agreementOf(t, a, sub.ID)
		require.Equal(t, *bought, agreed)
		require.Equal(t, &betaCard.ID, defaultCard(t, a.beta, alice), "beta's default is its own")

		// A default changed at the other merchant leaves this one's.
		another := saveStoredCard(t, a, atBeta, billing.PSPID(pspIDs(t, a.beta)["nmi"]), card("4114"))
		setDefaultCard(t, a, atBeta, another.ID)
		require.Equal(t, &another.ID, defaultCard(t, a.beta, alice))
		require.Equal(t, bought, defaultCard(t, a.alpha, alice))

		// Neither merchant's card can be the other's default.
		status, raw = a.request(t, http.MethodPut, "/v1/me/default-payment-method", atBeta, billing.SetDefaultPaymentMethodParams{PaymentMethodID: alphaCard.ID})
		require.Equal(t, http.StatusNotFound, status, string(raw))
	})

	t.Run("OR-J12-S213/a-checkout-with-another-card-moves-the-default-and-swaps-a-following-nmi-schedule", func(t *testing.T) {
		a, j := newNMIWorld(t)
		sub, previous := followingSchedule(t, a, j)
		swaps, updates := len(scheduleSwaps(t, a, sub.ID)), scheduleUpdates(j)

		// The card paid with becomes the default, which the purchase follows.
		bought := buyWithNewCard(t, a, j, "newer-plan", "3003", false)
		card := defaultCard(t, a.alpha, sub.CustomerID)
		require.NotNil(t, card)
		require.NotEqual(t, previous.ID, *card, "the card paid with is the default")
		require.Nil(t, bought.PaymentMethodID)
		agreed, _ := agreementOf(t, a, bought.ID)
		require.Equal(t, *card, agreed)

		// Settlement only queues the schedule's swap: NMI is not asked yet.
		queued := scheduleSwaps(t, a, sub.ID)
		require.Len(t, queued, swaps+1)
		require.Equal(t, "pending", queued[swaps])
		require.Equal(t, updates, scheduleUpdates(j))
		require.Equal(t, vaultHolding(t, j, "1881"), j.core.Schedule(*sub.RailSubscriptionID).Vault)

		// The operation executor runs it.
		quietFleet(t, a.world)
		eventually(t, func() bool {
			return j.core.Schedule(*sub.RailSubscriptionID).Vault == vaultHolding(t, j, "3003") && scheduleSwaps(t, a, sub.ID)[swaps] == "succeeded"
		}, 20*time.Second, 20*time.Millisecond, "the schedule bills the new default")
		require.Equal(t, updates+1, scheduleUpdates(j))
		require.Nil(t, ownCard(t, a, sub.ID), "it still follows the default")
		agreed, _ = agreementOf(t, a, sub.ID)
		require.Equal(t, *card, agreed)
	})

	t.Run("OR-J12-S214/keeping-the-default-at-checkout-leaves-a-following-nmi-schedule-on-its-card", func(t *testing.T) {
		a, j := newNMIWorld(t)
		sub, previous := followingSchedule(t, a, j)
		swaps, updates := len(scheduleSwaps(t, a, sub.ID)), scheduleUpdates(j)

		kept := buyWithNewCard(t, a, j, "kept-plan", "3003", true)
		require.Equal(t, &previous.ID, defaultCard(t, a.alpha, sub.CustomerID))
		require.NotNil(t, kept.PaymentMethodID, "the purchase keeps the card it paid with")
		require.NotEqual(t, previous.ID, *kept.PaymentMethodID)
		require.Len(t, scheduleSwaps(t, a, sub.ID), swaps, "no swap is queued")
		require.Equal(t, updates, scheduleUpdates(j))
		require.Equal(t, vaultHolding(t, j, "1881"), j.core.Schedule(*sub.RailSubscriptionID).Vault)
		require.Nil(t, ownCard(t, a, sub.ID))
		agreed, _ := agreementOf(t, a, sub.ID)
		require.Equal(t, previous.ID, agreed)
	})

	t.Run("OR-J12-S239/a-confirmed-card-switch-records-the-vault-nmi-bills-and-frees-the-old-card", func(t *testing.T) {
		a, j := newNMIWorld(t)
		sub, current := followingSchedule(t, a, j)
		require.Equal(t, []string{"succeeded"}, scheduleSwaps(t, a, sub.ID))
		schedule := *sub.RailSubscriptionID
		mid := a.alpha.MerchantID()
		methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", sub.CustomerID, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		i := slices.IndexFunc(methods.Items, func(m billing.PaymentMethod) bool { return m.ID != current.ID })
		require.GreaterOrEqual(t, i, 0)
		old := methods.Items[i]
		var oldVault string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT rail_customer_ref FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), old.ID.UUID()).Scan(&oldVault))
		newVault := vaultHolding(t, j, "1881")
		readMirror := func() (vault, source string, observedAt time.Time) {
			t.Helper()
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT remote_customer_ref, observation_source, observed_at FROM "+pgx.Identifier{a.schema, "provider_schedules"}.Sanitize()+
				" WHERE merchant_id = $1 AND rail_subscription_id = $2", mid.UUID(), schedule).Scan(&vault, &source, &observedAt))
			return vault, source, observedAt
		}
		recorded, source, observedAt := readMirror()
		require.Equal(t, newVault, recorded)
		require.Equal(t, string(reconcile.ObservationSourceAction), source)

		rt := internalengine.Graph(a.engine).Runtime
		mirror := func(vault string, at time.Time, source reconcile.ProviderObservationSource) {
			t.Helper()
			require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
				return reconcile.MirrorProviderSchedule(ctx, rt.DB.Gen(ctx), mid.UUID(), sub.PSPID.UUID(), reconcile.ProviderNMI, reconcile.RemoteSubscription{
					RailSubscriptionID: schedule, CustomerID: vault, Status: reconcile.SubscriptionStatusActive,
				}, at, source, nil)
			}))
		}
		mirror(oldVault, observedAt.Add(-time.Minute), reconcile.ObservationSourceProbe)
		mirror(oldVault, observedAt, reconcile.ObservationSourceRoster)
		recorded, source, _ = readMirror()
		require.Equal(t, newVault, recorded)
		require.Equal(t, string(reconcile.ObservationSourceAction), source)

		status, raw := a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+old.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Nil(t, j.core.Vault(oldVault))
		require.Equal(t, newVault, j.core.Schedule(schedule).Vault)

		a.clock.Advance(time.Minute)
		third := saveStoredCard(t, a, a.aliceToken, sub.PSPID, j.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "3773", Exp: "1235"}))
		thirdVault := vaultHolding(t, j, "3773")
		updatesBefore := len(j.core.ScheduleUpdates(schedule))
		j.core.FailRequests(func(r *http.Request) bool {
			return recordOf(schedule)(r) && len(j.core.ScheduleUpdates(schedule)) > updatesBefore
		}, http.StatusServiceUnavailable, 1)
		setDefaultCard(t, a, a.aliceToken, third.ID)

		swapID := subscriptionOperation(t, a.world, intents.TypeNMIPaymentSourceUpdate, sub.ID)
		var swapStatus string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND id = $2", mid.UUID(), swapID).Scan(&swapStatus))
		require.Equal(t, intents.StatusUnknownNeedsVerify, swapStatus)

		j.core.EditSchedule(schedule, func(s *nmimock.Schedule) { s.NextBilling = time.Time{} })
		runToEnd(t, a.world, swapID, intents.StatusSucceeded)
		recorded, source, _ = readMirror()
		require.Equal(t, thirdVault, recorded)
		require.Equal(t, string(reconcile.ObservationSourceAction), source)
		require.Equal(t, updatesBefore+1, len(j.core.ScheduleUpdates(schedule)))
		var actionObservation bool
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM "+booksTable(a.world, "provider_schedule_observations")+
			" WHERE merchant_id = $1 AND psp_id = $2 AND rail_subscription_id = $3 AND remote_customer_ref = $4 AND observation_source = 'action')",
			mid.UUID(), sub.PSPID.UUID(), schedule, thirdVault).Scan(&actionObservation))
		require.True(t, actionObservation, "the confirmed vault distinguishes a later external move from an unchanged read")
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
			row, err := intents.NewStore(rt.DB).Get(ctx, swapID)
			if err == nil {
				require.Empty(t, row.Payload, "payload pruning leaves the confirmed vault evidence usable")
			}
			return err
		}))

		// Both readers retain the vault NMI confirmed, even if a prior mirror
		// observation still names the previous default.
		_, err = a.pool.Exec(t.Context(), "UPDATE "+booksTable(a.world, "provider_schedules")+
			" SET remote_customer_ref = $3, observed_at = $4 WHERE merchant_id = $1 AND rail_subscription_id = $2",
			mid.UUID(), schedule, newVault, observedAt)
		require.NoError(t, err)
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
			q := rt.DB.Gen(ctx)
			ids := []uuid.UUID{current.ID.UUID(), third.ID.UUID()}
			facts, err := payments.LoadCardRetentionFacts(ctx, q, mid.UUID(), ids, a.clock.Now())
			if err != nil {
				return err
			}
			require.Len(t, facts, 2)
			dependent, err := q.ListNMIScheduleDependentMethods(ctx, gen.ListNMIScheduleDependentMethodsParams{MerchantID: mid.UUID(), Ids: ids, Now: a.clock.Now()})
			if err != nil {
				return err
			}
			require.ElementsMatch(t, ids, dependent)
			for _, card := range facts {
				require.True(t, card.HasNMIScheduleDependency, "card %s", card.ID)
			}
			return nil
		}))

		a.clock.Advance(time.Minute)
		mirror("", a.clock.Now(), reconcile.ObservationSourceRoster)
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
			dependent, err := rt.DB.Gen(ctx).ListNMIScheduleDependentMethods(ctx, gen.ListNMIScheduleDependentMethodsParams{
				MerchantID: mid.UUID(), Ids: []uuid.UUID{third.ID.UUID()}, Now: a.clock.Now(),
			})
			require.Equal(t, []uuid.UUID{third.ID.UUID()}, dependent, "a newer observation without a vault cannot displace the confirmed vault")
			return err
		}))
		a.clock.Advance(time.Minute)
		j.core.EditSchedule(schedule, func(s *nmimock.Schedule) { s.Vault = newVault })
		mirror(newVault, a.clock.Now(), reconcile.ObservationSourceProbe)
		checkDependencies := func(want []uuid.UUID) {
			t.Helper()
			require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
				dependent, err := rt.DB.Gen(ctx).ListNMIScheduleDependentMethods(ctx, gen.ListNMIScheduleDependentMethodsParams{
					MerchantID: mid.UUID(), Ids: []uuid.UUID{current.ID.UUID(), third.ID.UUID()}, Now: a.clock.Now(),
				})
				require.ElementsMatch(t, want, dependent)
				return err
			}))
		}
		checkDependencies([]uuid.UUID{current.ID.UUID()})

		setWritePosture(t, a.world, "readonly", mid)
		canceled, err := a.alphaRemote.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "customer request"})
		require.NoError(t, err)
		require.True(t, canceled.CancelAtPeriodEnd)
		require.True(t, j.core.ScheduleLive(schedule))
		checkDependencies([]uuid.UUID{current.ID.UUID()})

		a.clock.Advance(time.Minute)
		j.core.DeleteSchedule(schedule)
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
			return reconcile.MarkProviderScheduleCanceled(ctx, rt.DB.Gen(ctx), mid.UUID(), sub.PSPID.UUID(), models.RailNMI, schedule,
				"canceled", nil, nil, a.clock.Now(), reconcile.ObservationSourceAction)
		}))
		checkDependencies(nil)
	})

	t.Run("OR-J12-S215/billing-ui-offers-keeping-the-default-and-sends-keep-default", func(t *testing.T) {
		a, j := newNMIWorld(t)
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		psp := billing.PSPID(pspIDs(t, a.alpha)["nmi"])
		token := func(last4 string) string {
			return j.core.Tokenize(nmimock.Card{Brand: "visa", Last4: last4, Exp: "1235"})
		}
		kept := saveStoredCard(t, a, a.aliceToken, psp, token("1881"))
		other := saveStoredCard(t, a, a.aliceToken, psp, token("2992"))
		setDefaultCard(t, a, a.aliceToken, kept.ID)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "keep-default", DisplayName: "Download", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"download:owned"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "keep-default", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)}})
		require.NoError(t, err)
		issued, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: alice, Lines: []billing.LineParams{{PriceID: price.ID}}}, openrails.WithIdempotencyKey("keep-default-invoice"))
		require.NoError(t, err)

		// The customer pays with their other card in billing-ui, ticking keep.
		invoicePage(t, a, map[string]any{"invoiceId": issued.ID.String(), "token": a.aliceToken,
			"keep": map[string]string{"defaultLast4": "1881", "otherLast4": "2992", "other": other.ID.String()}}, "OR-ORDERPAY-07")
		paid, err := a.alpha.Invoices().Get(t.Context(), issued.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		require.Equal(t, 1, approvedSales(j, "2992"))
		require.Equal(t, &kept.ID, defaultCard(t, a.alpha, alice), "the customer kept their default")
	})

	t.Run("OR-J12-S247/a-schedule-is-not-moved-onto-a-card-whose-removal-is-admitted", func(t *testing.T) {
		a, j := newNMIWorld(t)
		sub, _ := importNMISchedule(t, a, j, catalog.Field[int]{}, nil)
		originalVault := j.core.Schedule(*sub.RailSubscriptionID).Vault
		card := saveStoredCard(t, a, a.aliceToken, billing.PSPID(pspIDs(t, a.alpha)["nmi"]), j.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "1881", Exp: "1235"}))

		// Establish a recurring lineage on card before switching writes readonly so
		// VerifyNMIScheduleMove passes and the swap itself reaches ExecutePaymentSourceUpdate.
		prod, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "swap-erasure-lineage", DisplayName: "Swap Erasure Lineage"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: prod.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(9_990_000), BillingIntervalHours: ptr(720)},
		})
		require.NoError(t, err)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			ExpectedTotal: ptr(decUSD(9_990_000)),
			KeepDefault:   true,
			Payment:       &billing.PaymentParams{PaymentMethodID: &card.ID},
		}, map[string]string{"Idempotency-Key": "swap-erasure-lineage"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Zero(t, scheduleUpdates(j))

		armRetentionMerchant(t, a, ops.ProviderWritesReadOnly, false)

		status, raw = a.request(t, http.MethodPut, "/v1/me/subscriptions/"+sub.ID.String()+"/payment-method", a.aliceToken, billing.SetSubscriptionPaymentMethodParams{PaymentMethodID: &card.ID})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), billing.CodeResourceConflict)
		require.Equal(t, []string{"pending"}, scheduleSwaps(t, a, sub.ID))
		require.Zero(t, scheduleUpdates(j))

		// Simulate a deletion admitted between the route's chargeable check and the swap's execution.
		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+
				" SET status = 'removed', erasure_operation_id = $3 WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), card.ID.UUID(), uuid.New())
		require.NoError(t, err)

		armRetentionMerchant(t, a, ops.ProviderWritesFull, true)

		var swapID uuid.UUID
		var nextAttempt time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT id, next_attempt_at FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'nmi_payment_source_update' ORDER BY created_at DESC, id DESC LIMIT 1",
			a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&swapID, &nextAttempt))
		if !a.clock.Now().After(nextAttempt) {
			a.clock.advanceTo(nextAttempt.Add(time.Second))
		}
		runner := internalengine.Graph(a.engine).Runtime.IntentRunner()
		_, err = runner.ExecuteDueByID(merchant.WithID(t.Context(), a.alpha.MerchantID()), swapID)
		require.NoError(t, err)

		require.Equal(t, []string{"failed_terminal"}, scheduleSwaps(t, a, sub.ID), "swap onto a card with an admitted removal must fail terminally")
		require.Zero(t, scheduleUpdates(j), "NMI must receive no schedule update")
		require.Equal(t, originalVault, j.core.Schedule(*sub.RailSubscriptionID).Vault, "NMI schedule must stay on its original vault")
	})
}

func approvedSales(p *nmiJournal, last4 string) int {
	n := 0
	for _, sale := range p.core.Sales() {
		if sale.Card.Last4 == last4 && sale.Declined == "" {
			n++
		}
	}
	return n
}
