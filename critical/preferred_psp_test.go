//go:build integration

package critical_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/stretchr/testify/require"
)

const backupKey = "critical-nmi-key-backup"

// preferredWorld is a merchant whose new cards its own Basis Theory vault
// holds, with two NMI accounts naming it: "nmi", where purchases go, and
// "backup", which takes new payments too.
func preferredWorld(t *testing.T) (*vaultCards, billing.PSPID) {
	t.Helper()
	v := newVaultCards(t, false, false)
	return v, backupAccount(t, v.authorityWorld)
}

// backupAccount declares alpha's NMI account "backup" on the vault "owned",
// taking new payments.
func backupAccount(t *testing.T, a *authorityWorld) billing.PSPID {
	t.Helper()
	return nmiAccountOn(t, a, "backup", "owned")
}

// nmiAccountOn declares alpha's NMI account key storing new cards in custodian
// (its own vault when ""), taking new payments.
func nmiAccountOn(t *testing.T, a *authorityWorld, key, custodian string) billing.PSPID {
	t.Helper()
	params := nmiAccount(key, "critical-"+key)
	params.Custodian = custodian
	psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", params)
	require.NoError(t, err)
	setNewPayments(t, a, psp.ID, true)
	return psp.ID
}

// routePSPs replaces alpha's routing rules.
func routePSPs(t *testing.T, a *authorityWorld, rules ...billing.PSPRoutingRule) {
	t.Helper()
	_, err := a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{MerchantSettings: &billing.MerchantSettings{PSPRouting: &rules}})
	require.NoError(t, err)
}

// prefer is a rule for every purchase: these PSPs, in order.
func prefer(keys ...string) billing.PSPRoutingRule { return billing.PSPRoutingRule{Prefer: keys} }

// selectCard is alice choosing card for her subscription.
func selectCard(t *testing.T, a *authorityWorld, sub billing.SubscriptionID, card billing.PaymentMethodID) (int, []byte) {
	t.Helper()
	return a.request(t, http.MethodPut, "/v1/me/subscriptions/"+sub.String()+"/payment-method", a.aliceToken, billing.SetSubscriptionPaymentMethodParams{PaymentMethodID: &card})
}

// followDefault is alice putting her subscription on her default card.
func followDefault(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) {
	t.Helper()
	status, raw := a.request(t, http.MethodPut, "/v1/me/subscriptions/"+sub.String()+"/payment-method", a.aliceToken, billing.SetSubscriptionPaymentMethodParams{})
	require.Equal(t, http.StatusOK, status, string(raw))
}

// sentWith are the gateway requests of kind (sale, validate) one account's
// security key sent.
func sentWith(j *nmiJournal, kind, key string) []nmimock.Call {
	return j.core.CallsTo(http.MethodPost, "transact.php", func(v url.Values) bool { return v.Get("type") == kind && v.Get("security_key") == key })
}

// renewsOn is the PSP sub renews through and the one its live recurring
// agreement is on.
func renewsOn(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) (billing.PSPID, billing.PSPID) {
	t.Helper()
	current, err := a.alpha.Subscriptions().Get(t.Context(), sub)
	require.NoError(t, err)
	var agreement uuid.UUID
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT psp_id FROM "+pgx.Identifier{a.schema, "mandates"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'recurring' AND status = 'active'", a.alpha.MerchantID().UUID(), sub.UUID()).Scan(&agreement))
	return current.PSPID, billing.PSPID(agreement)
}

// renewalInvoice is sub's renewal invoice of the period that began at start.
func renewalInvoice(t *testing.T, a *authorityWorld, sub billing.SubscriptionID, start time.Time) billing.Invoice {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{SubscriptionID: sub, Origin: billing.InvoiceOriginSubscription})
	require.NoError(t, err)
	for _, invoice := range page.Items {
		if invoice.Renewal != nil && invoice.Renewal.PeriodStartsAt.Equal(start) {
			return invoice
		}
	}
	t.Fatalf("subscription %s has no renewal invoice from %s", sub, start)
	return billing.Invoice{}
}

// renewedPast waits for sub's period to end after end.
func renewedPast(t *testing.T, a *authorityWorld, sub billing.SubscriptionID, end time.Time) {
	t.Helper()
	require.Eventually(t, func() bool {
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub)
		return err == nil && current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.After(end)
	}, 20*time.Second, 20*time.Millisecond, "the renewal is collected")
}

func TestPreferredPSP(t *testing.T) {
	t.Run("OR-J12-S97/a-card-change-moves-the-subscription-and-its-open-invoice-to-the-preferred-psp", func(t *testing.T) {
		v, backup := preferredWorld(t)
		card := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		sub := v.subscribe(t, v.aliceToken, "preferred-renewal", 24, 23_000_000, card)
		require.Equal(t, v.psp, sub.PSPID, "bought through the account purchases route to")
		v.journal.money(t, 1, 2300)
		fleet := startVaultFleet(t, v)

		// The renewal declines on its account: its invoice waits there.
		v.journal.core.SetDecline("1111", "202")
		due := *sub.CurrentPeriodEndsAt
		v.clock.Advance(due.Sub(v.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, v.authorityWorld, sub.ID, "past_due")
		open := renewalInvoice(t, v.authorityWorld, sub.ID, due)
		require.Equal(t, billing.InvoiceOpen, open.Status)
		require.Equal(t, &v.psp, open.CollectionPSPID)

		// The merchant now prefers the other account. The customer gives a
		// new card: its agreement is stored there, and the subscription and
		// its open invoice move with it.
		routePSPs(t, v.authorityWorld, prefer("backup", "nmi"))
		replacement := v.saveCard(t, v.aliceToken, "4242424242424242", "visa", "4242")
		status, raw := selectCard(t, v.authorityWorld, sub.ID, replacement.ID)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, sentWith(v.journal, "validate", backupKey), 1, "the agreement is stored on the preferred account")
		on, agreement := renewsOn(t, v.authorityWorld, sub.ID)
		require.Equal(t, backup, on)
		require.Equal(t, backup, agreement)
		open = renewalInvoice(t, v.authorityWorld, sub.ID, due)
		require.Equal(t, billing.InvoiceOpen, open.Status)
		require.Equal(t, &backup, open.CollectionPSPID, "the open invoice follows")

		// Its retry, and the renewal after it, charge through the preferred account.
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, v.authorityWorld, sub.ID, "active")
		paid := renewalInvoice(t, v.authorityWorld, sub.ID, due)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		require.Equal(t, &backup, paid.CollectionPSPID)
		require.Len(t, sentWith(v.journal, "sale", backupKey), 1)
		v.journal.money(t, 2, 4600)
		current, err := v.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		next := *current.CurrentPeriodEndsAt
		v.clock.Advance(next.Sub(v.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewedPast(t, v.authorityWorld, sub.ID, next)
		require.Len(t, sentWith(v.journal, "sale", backupKey), 2)
		require.Equal(t, &backup, renewalInvoice(t, v.authorityWorld, sub.ID, next).CollectionPSPID)
		v.journal.money(t, 3, 6900)
	})

	t.Run("OR-J12-S98/an-attempt-in-flight-completes-on-its-psp-and-its-invoice-stays-there", func(t *testing.T) {
		v, backup := preferredWorld(t)
		card := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		sub := v.subscribe(t, v.aliceToken, "in-flight-renewal", 24, 23_000_000, card)
		fleet := startVaultFleet(t, v)
		routePSPs(t, v.authorityWorld, prefer("backup", "nmi"))

		// The renewal's charge reaches the gateway of its account, which
		// answers late: the attempt is in flight there.
		held := v.journal.core.Hold(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "transact.php") }, nmimock.HoldResponse)
		defer held.Release()
		due := *sub.CurrentPeriodEndsAt
		v.clock.Advance(due.Sub(v.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		select {
		case <-held.Arrived():
		case <-time.After(20 * time.Second):
			t.Fatal("the renewal never reached its gateway")
		}

		// A card change waits for it: nothing moves.
		status, raw := selectCard(t, v.authorityWorld, sub.ID, card.ID)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"rebill_terms_committed"`)
		on, agreement := renewsOn(t, v.authorityWorld, sub.ID)
		require.Equal(t, v.psp, on)
		require.Equal(t, v.psp, agreement)
		inFlight := renewalInvoice(t, v.authorityWorld, sub.ID, due)
		require.Equal(t, billing.PaymentIntentProcessing, inFlight.Payment.Status)
		require.Equal(t, &v.psp, inFlight.CollectionPSPID)

		// It completes on its own account.
		held.Release()
		renewedPast(t, v.authorityWorld, sub.ID, due)
		paid := renewalInvoice(t, v.authorityWorld, sub.ID, due)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		require.Equal(t, &v.psp, paid.CollectionPSPID)
		require.Empty(t, sentWith(v.journal, "sale", backupKey))
		v.journal.money(t, 2, 4600)

		// The next card change moves the subscription; the invoice stays
		// with the account that collected it.
		status, raw = selectCard(t, v.authorityWorld, sub.ID, card.ID)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, sentWith(v.journal, "validate", backupKey), 1)
		on, agreement = renewsOn(t, v.authorityWorld, sub.ID)
		require.Equal(t, backup, on)
		require.Equal(t, backup, agreement)
		require.Equal(t, &v.psp, renewalInvoice(t, v.authorityWorld, sub.ID, due).CollectionPSPID)
	})

	t.Run("OR-J12-S99/a-psp-vault-card-and-a-provider-owned-subscription-stay-on-their-psp", func(t *testing.T) {
		a, journal, vendor := custodyWorld(t)
		created, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiAccount("nmi", "critical-gateway"))
		require.NoError(t, err)
		nmi := created.ID
		setNewPayments(t, a, nmi, true)
		v := &vaultCards{authorityWorld: a, vendor: vendor, journal: journal, psp: nmi}

		// One subscription pays with a card NMI's own vault holds, one with a
		// card the merchant's vault holds; NMI runs a third's schedule.
		vaulted := saveStoredCard(t, a, a.aliceToken, nmi, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "1881", Exp: "1235"}))
		bound := v.subscribe(t, a.aliceToken, "psp-vault", 24, 10_000_000, vaulted)
		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", nmi, billing.UpdatePSPParams{Custodian: ptr("owned")})
		require.NoError(t, err)
		neutral := saveStoredCard(t, a, a.aliceToken, nmi, vendor.collect(merchantBTTenant))
		free := v.subscribe(t, a.aliceToken, "merchant-vault", 24, 10_000_000, neutral)
		schedule, _ := importNMISchedule(t, a, journal, catalog.Field[int]{}, nil)
		require.Equal(t, nmi, schedule.PSPID)
		require.NotNil(t, schedule.PaymentMethodID)

		// The merchant prefers another account; its customer chooses the
		// card each already pays with.
		backup := backupAccount(t, a)
		routePSPs(t, a, prefer("backup", "nmi"))
		for _, chosen := range []struct {
			sub  billing.SubscriptionID
			card billing.PaymentMethodID
		}{{bound.ID, vaulted.ID}, {schedule.ID, *schedule.PaymentMethodID}} {
			status, raw := selectCard(t, a, chosen.sub, chosen.card)
			require.Equal(t, http.StatusOK, status, string(raw))
			current, err := a.alpha.Subscriptions().Get(t.Context(), chosen.sub)
			require.NoError(t, err)
			require.Equal(t, nmi, current.PSPID, "subscription %s stays on its PSP", chosen.sub)
		}
		on, agreement := renewsOn(t, a, bound.ID)
		require.Equal(t, nmi, on)
		require.Equal(t, nmi, agreement, "a card its PSP's vault holds keeps its agreement there")
		current, err := a.alpha.Subscriptions().Get(t.Context(), schedule.ID)
		require.NoError(t, err)
		require.Equal(t, "nmi_schedule", current.CollectionPolicy, "its provider still runs it")
		require.Empty(t, sentWith(journal, "validate", backupKey), "nothing is stored on the preferred account")

		// The merchant-vault card's subscription moves.
		status, raw := selectCard(t, a, free.ID, neutral.ID)
		require.Equal(t, http.StatusOK, status, string(raw))
		on, agreement = renewsOn(t, a, free.ID)
		require.Equal(t, backup, on)
		require.Equal(t, backup, agreement)
		require.Len(t, sentWith(journal, "validate", backupKey), 1)
	})

	t.Run("OR-J12-S100/an-account-preferred-for-another-currency-takes-none-of-a-subscriptions-renewals", func(t *testing.T) {
		v, backup := preferredWorld(t)
		routePSPs(t, v.authorityWorld, billing.PSPRoutingRule{Match: billing.PSPRoutingMatch{Currency: "EUR"}, Prefer: []string{"backup", "nmi"}}, prefer("nmi", "backup"))
		card := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		sub := v.subscribe(t, v.aliceToken, "dollar-renewal", 24, 23_000_000, card)
		require.Equal(t, v.psp, sub.PSPID)

		// The other account is the merchant's choice for euros only: a dollar
		// subscription's card storing leaves it where it is.
		status, raw := selectCard(t, v.authorityWorld, sub.ID, card.ID)
		require.Equal(t, http.StatusOK, status, string(raw))
		on, agreement := renewsOn(t, v.authorityWorld, sub.ID)
		require.Equal(t, v.psp, on)
		require.Equal(t, v.psp, agreement)
		require.Empty(t, sentWith(v.journal, "validate", backupKey), "nothing is stored on an account preferred for another currency")

		// Preferred for dollars too, the next card storing moves it.
		routePSPs(t, v.authorityWorld, prefer("backup", "nmi"))
		status, raw = selectCard(t, v.authorityWorld, sub.ID, card.ID)
		require.Equal(t, http.StatusOK, status, string(raw))
		on, agreement = renewsOn(t, v.authorityWorld, sub.ID)
		require.Equal(t, backup, on)
		require.Equal(t, backup, agreement)
		require.Len(t, sentWith(v.journal, "validate", backupKey), 1)
	})

	t.Run("OR-J12-S101/a-default-card-change-moves-subscriptions-from-two-psps-to-the-preferred-one", func(t *testing.T) {
		// Only "nmi" names the merchant's vault, so a card of it may be the
		// default; "third" and "backup" charge its cards all the same.
		v := newVaultCards(t, false, false)
		third, backup := nmiAccountOn(t, v.authorityWorld, "third", ""), nmiAccountOn(t, v.authorityWorld, "backup", "")
		card := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		setDefaultCard(t, v.authorityWorld, v.aliceToken, card.ID)
		first := v.subscribe(t, v.aliceToken, "first-plan", 24, 10_000_000, card)
		second := v.subscribe(t, v.aliceToken, "second-plan", 24, 10_000_000, card)
		require.Nil(t, first.PaymentMethodID, "it follows the default")
		require.Nil(t, second.PaymentMethodID, "it follows the default")

		// The second moves to the account the merchant then preferred.
		routePSPs(t, v.authorityWorld, prefer("third", "nmi"))
		followDefault(t, v.authorityWorld, second.ID)
		on, agreement := renewsOn(t, v.authorityWorld, second.ID)
		require.Equal(t, third, on)
		require.Equal(t, third, agreement)

		// A new default moves both, from their two accounts, to the one now
		// preferred: one verification there stores both agreements.
		routePSPs(t, v.authorityWorld, prefer("backup", "nmi", "third"))
		replacement := v.saveCard(t, v.aliceToken, "4242424242424242", "visa", "4242")
		setDefaultCard(t, v.authorityWorld, v.aliceToken, replacement.ID)
		for _, sub := range []billing.SubscriptionID{first.ID, second.ID} {
			on, agreement := renewsOn(t, v.authorityWorld, sub)
			require.Equal(t, backup, on, "subscription %s", sub)
			require.Equal(t, backup, agreement, "subscription %s", sub)
		}
		require.Len(t, sentWith(v.journal, "validate", backupKey), 1)
	})

	t.Run("OR-J12-S102/paying-a-renewal-invoice-with-another-card-moves-the-subscription", func(t *testing.T) {
		v, backup := preferredWorld(t)
		card := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		sub := v.subscribe(t, v.aliceToken, "paid-renewal", 24, 23_000_000, card)
		fleet := startVaultFleet(t, v)
		v.journal.core.SetDecline("1111", "202")
		due := *sub.CurrentPeriodEndsAt
		v.clock.Advance(due.Sub(v.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, v.authorityWorld, sub.ID, "past_due")
		open := renewalInvoice(t, v.authorityWorld, sub.ID, due)
		require.Equal(t, &v.psp, open.CollectionPSPID)

		// The customer pays it with another card: the card's agreement is
		// stored on the preferred account, which then takes the payment.
		routePSPs(t, v.authorityWorld, prefer("backup", "nmi"))
		replacement := v.saveCard(t, v.aliceToken, "4242424242424242", "visa", "4242")
		status, raw := payMyRenewal(t, v.authorityWorld, open, replacement.ID, "pay-on-the-preferred-account")
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Eventually(t, func() bool {
			return renewalInvoice(t, v.authorityWorld, sub.ID, due).Status == billing.InvoicePaid
		}, 20*time.Second, 20*time.Millisecond, "the renewal is paid")
		require.Equal(t, &backup, renewalInvoice(t, v.authorityWorld, sub.ID, due).CollectionPSPID)
		require.Len(t, sentWith(v.journal, "validate", backupKey), 1)
		require.Len(t, sentWith(v.journal, "sale", backupKey), 1)
		on, agreement := renewsOn(t, v.authorityWorld, sub.ID)
		require.Equal(t, backup, on)
		require.Equal(t, backup, agreement)
		v.journal.money(t, 2, 4600)
	})

	t.Run("OR-J12-S103/a-card-change-the-preferred-psp-refuses-stays-on-its-psp", func(t *testing.T) {
		v, backup := preferredWorld(t)
		card := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		sub := v.subscribe(t, v.aliceToken, "refused-move", 24, 23_000_000, card)
		routePSPs(t, v.authorityWorld, prefer("backup", "nmi"))

		// The preferred account declines the verification: the card change
		// still succeeds, on the account that already holds its agreement.
		v.journal.core.DeclineValidations(1)
		status, raw := selectCard(t, v.authorityWorld, sub.ID, card.ID)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, sentWith(v.journal, "validate", backupKey), 1, "the preferred account was asked first")
		on, agreement := renewsOn(t, v.authorityWorld, sub.ID)
		require.Equal(t, v.psp, on)
		require.Equal(t, v.psp, agreement)

		// Once it verifies, the next card change moves the subscription.
		status, raw = selectCard(t, v.authorityWorld, sub.ID, card.ID)
		require.Equal(t, http.StatusOK, status, string(raw))
		on, agreement = renewsOn(t, v.authorityWorld, sub.ID)
		require.Equal(t, backup, on)
		require.Equal(t, backup, agreement)
	})

	t.Run("OR-J12-S104/a-staff-card-selection-moves-nothing", func(t *testing.T) {
		v, backup := preferredWorld(t)
		card := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		sub := v.subscribe(t, v.aliceToken, "staff-selection", 24, 23_000_000, card)
		routePSPs(t, v.authorityWorld, prefer("backup", "nmi"))

		// Staff choose the card without the customer present: no agreement
		// is stored on the preferred account and nothing moves.
		_, err := invoke[*billing.Subscription](t.Context(), v.alphaRemote, "SetSubscriptionPaymentMethod", sub.ID, billing.SetSubscriptionPaymentMethodParams{PaymentMethodID: &card.ID})
		require.NoError(t, err)
		on, agreement := renewsOn(t, v.authorityWorld, sub.ID)
		require.Equal(t, v.psp, on)
		require.Equal(t, v.psp, agreement)
		require.Empty(t, sentWith(v.journal, "validate", backupKey))

		// The customer's own choice moves it.
		status, raw := selectCard(t, v.authorityWorld, sub.ID, card.ID)
		require.Equal(t, http.StatusOK, status, string(raw))
		on, agreement = renewsOn(t, v.authorityWorld, sub.ID)
		require.Equal(t, backup, on)
		require.Equal(t, backup, agreement)
	})
}
