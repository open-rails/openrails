//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians/basistheory"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

const storedCardRefresh = "openrails.stored_card_refresh"

// vaultCards is a merchant whose new cards a Basis Theory vault holds (its own
// or the platform's), charged through the NMI gateway by number.
type vaultCards struct {
	*authorityWorld
	vendor   *merchantBT
	journal  *nmiJournal
	psp      billing.PSPID
	platform bool
	vault    *vaulttest.Vault
}

func newVaultCards(t *testing.T, platform, armed bool, configure ...func(*world)) *vaultCards {
	t.Helper()
	vendor := newMerchantBT(t)
	t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
	t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
	vault := vaulttest.New(t)
	a, journal := newNMIWorld(t, append([]func(*world){func(w *world) {
		w.cfg.Vault = vault.Config()
		w.deps.Vault = vault.Client()
		if platform {
			w.cfg.CardVault = billing.CardVaultConfig{TenantID: merchantBTTenant, KVMount: vault.Config().KVMount}
		}
		vendor.gateway = w.deps.NMITransport
		target, err := url.Parse(vendor.server.URL)
		require.NoError(t, err)
		wire := http.DefaultTransport.(*http.Transport).Clone()
		t.Cleanup(wire.CloseIdleConnections)
		w.deps.BasisTheoryTransport = custodianProbeWire{loopback: loopbackWire{target: target, wire: wire}, wire: wire}
		for i := range w.cfg.Merchants {
			w.cfg.Merchants[i].MerchantDocument = billing.MerchantDocument{Slug: w.cfg.Merchants[i].Slug}
		}
	}}, configure...)...)
	v := &vaultCards{authorityWorld: a, vendor: vendor, journal: journal, platform: platform, vault: vault}
	custody := "owned"
	if platform {
		custody = billing.PlatformCardVault
		v.armPlatform(t, armed)
	} else {
		_, err := invoke[*billing.CardVault](t.Context(), a.alphaRemote, "SetCardVault", "owned", billing.SetCardVaultParams{ExpectedRevision: 0, Kind: "basis_theory", Environment: "test", AccountID: merchantBTTenant,
			Settings: map[string]any{"public_api_key": "public-merchant", "account_updater": armed}, Credentials: map[string]string{"api_key": "private-merchant"}})
		require.NoError(t, err)
	}
	_, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", billing.CreatePSPParams{Key: "nmi", Rail: billing.RailNMI, Environment: "test", CardVault: custody, PSPAccount: billing.PSPAccount{GatewayID: "critical-gateway"}, TokenizationKey: "critical-collect-key", Credentials: map[string]string{"security_key": "critical-nmi-key", "webhook_signing_secret": "critical-nmi-webhook"}})
	require.NoError(t, err)
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.Len(t, psps.Items, 1)
	v.psp = psps.Items[0].ID
	_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", v.psp, billing.UpdatePSPParams{TakesNewPayments: ptr(true)})
	require.NoError(t, err)
	return v
}

// armPlatform writes the operator's platform vault document.
func (v *vaultCards) armPlatform(t *testing.T, armed bool) {
	t.Helper()
	v.writePlatform(t, map[string]any{"account_updater": armed})
}

func (v *vaultCards) writePlatform(t *testing.T, updater map[string]any) {
	t.Helper()
	doc := map[string]any{"api_key": "private-merchant",
		"collection_applications": map[string]any{v.alpha.MerchantID().UUID().String(): map[string]string{"id": merchantBTApplication, "public_api_key": "public-merchant"}}}
	for k, value := range updater {
		doc[k] = value
	}
	_, err := v.deps.Vault.Logical().WriteWithContext(t.Context(), v.cfg.Vault.KVMount+"/data/openrails/platform_vault/"+merchantBTTenant, map[string]any{"data": doc})
	require.NoError(t, err)
}

func (v *vaultCards) token(t *testing.T, last4 string) string {
	t.Helper()
	v.vendor.mu.Lock()
	defer v.vendor.mu.Unlock()
	for id, token := range v.vendor.tokens {
		if token.Card != nil && token.Card.Last4 == last4 {
			return id
		}
	}
	t.Fatalf("no vault token ends in %s", last4)
	return ""
}

// saveCard saves a card with its own number for the bearer's customer.
func (v *vaultCards) saveCard(t *testing.T, bearer, number, brand, last4 string) billing.PaymentMethod {
	t.Helper()
	v.journal.core.AddNumber(number, nmimock.Card{Brand: brand, Last4: last4})
	token := v.vendor.collectCard(merchantBTTenant, number, basistheory.CardDetails{Brand: brand, Last4: last4, ExpirationMonth: 12, ExpirationYear: 2035})
	status, raw := v.request(t, http.MethodPost, "/v1/me/payment-methods", bearer, billing.CreatePaymentMethodParams{PSPID: v.psp, Token: token, BillingDetails: billedTo("US", "10001")})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var method billing.PaymentMethod
	require.NoError(t, json.Unmarshal(raw, &method))
	require.Equal(t, billing.PaymentMethodActive, method.Status)
	return method
}

// subscribe buys a membership renewing every hours with a saved card.
func (v *vaultCards) subscribe(t *testing.T, bearer, key string, hours int, amount int64, method billing.PaymentMethod) billing.Subscription {
	t.Helper()
	return v.buy(t, bearer, key, hours, amount, method, false)
}

// subscribeKeeping is subscribe keeping the customer's default card: the
// membership keeps method as its own.
func (v *vaultCards) subscribeKeeping(t *testing.T, bearer, key string, hours int, amount int64, method billing.PaymentMethod) billing.Subscription {
	t.Helper()
	return v.buy(t, bearer, key, hours, amount, method, true)
}

func (v *vaultCards) buy(t *testing.T, bearer, key string, hours int, amount int64, method billing.PaymentMethod, keepDefault bool) billing.Subscription {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), v.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{key + ":member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), v.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), BillingIntervalHours: ptr(hours)}})
	require.NoError(t, err)
	buy := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(amount)), Payment: &billing.PaymentParams{PaymentMethodID: &method.ID}, KeepDefault: keepDefault}
	status, raw := v.request(t, http.MethodPost, "/v1/me/checkout-sessions", bearer, buy, map[string]string{"Idempotency-Key": "buy-" + key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, v.authorityWorld, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status, string(raw))
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	sub, err := v.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	require.Equal(t, "engine", string(sub.CollectionPolicy))
	return *sub
}

func (v *vaultCards) card(t *testing.T, method billing.PaymentMethod) billing.PaymentMethod {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), v.alpha, "ListPaymentMethods", method.CustomerID, billing.PaymentMethodListParams{})
	require.NoError(t, err)
	for _, item := range page.Items {
		if item.ID == method.ID {
			return item
		}
	}
	t.Fatalf("payment method %s is gone", method.ID)
	return billing.PaymentMethod{}
}

func noticeCount(t *testing.T, a *authorityWorld, kind string) int {
	t.Helper()
	return len(loggedFacts(t, a.world, kind))
}

// refreshJobs counts the refresh jobs queued ahead of renewals.
func refreshJobs(t *testing.T, fleet *river.Client[pgx.Tx], states ...rivertype.JobState) int {
	t.Helper()
	params := river.NewJobListParams().Kinds(storedCardRefresh).First(100)
	if len(states) > 0 {
		params = params.States(states...)
	}
	jobs, err := fleet.JobList(t.Context(), params)
	require.NoError(t, err)
	n := 0
	for _, job := range jobs.Jobs {
		var args struct {
			Declined bool `json:"declined"`
		}
		require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
		if !args.Declined {
			n++
		}
	}
	return n
}

// refreshesDue runs the refreshes the ahead-of-renewal passes queued. A pass
// spreads them over the hour after it, so the clock moves to the last one's
// turn, at most an hour on, and each is released.
func refreshesDue(t *testing.T, v *vaultCards, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(storedCardRefresh).States(rivertype.JobStateScheduled).First(100))
	require.NoError(t, err)
	for _, job := range jobs.Jobs {
		if job.ScheduledAt.After(v.clock.Now()) {
			v.clock.advanceTo(job.ScheduledAt)
		}
	}
	releaseDue(t, fleet)
}

// checkAhead runs the ahead-of-renewal pass and waits for the refreshes it
// queued: the vault has then answered calls times in all.
func checkAhead(t *testing.T, v *vaultCards, fleet *river.Client[pgx.Tx], calls int) {
	t.Helper()
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	refreshesDue(t, v, fleet)
	eventually(t, func() bool {
		return len(v.vendor.updaterAsked()) == calls && refreshJobs(t, fleet, rivertype.JobStateCompleted) == refreshJobs(t, fleet)
	}, 20*time.Second, 20*time.Millisecond)
}

// startVaultFleet starts the host fleet and waits out its startup
// ahead-of-renewal pass, so only the passes a test runs see its steps.
func startVaultFleet(t *testing.T, v *vaultCards) *river.Client[pgx.Tx] {
	t.Helper()
	fleet := startFleet(t, v.world)
	eventually(t, func() bool {
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.billing_pass").States(rivertype.JobStateCompleted).First(1))
		require.NoError(t, err)
		return len(jobs.Jobs) == 1
	}, 20*time.Second, 20*time.Millisecond)
	return fleet
}

// operationsIdle reports no provider operation running or queued to run: each
// woken attempt has recorded its outcome. A released action is still work
// while it waits for its database-clock slot.
// River keeps a wake inserted at a time already past scheduled until its
// leader's scheduler releases it on a tick of its own. Each is released here,
// so no tick runs it later on a clock the scenario has moved since.
func operationsIdle(t *testing.T, fleet *river.Client[pgx.Tx]) bool {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation").States(rivertype.JobStateAvailable, rivertype.JobStateRunning, rivertype.JobStateScheduled).First(200))
	require.NoError(t, err)
	idle := true
	for _, job := range jobs.Jobs {
		switch {
		case job.State == rivertype.JobStateScheduled:
			if job.ScheduledAt.After(riverNow(fleet)) {
				continue
			}
			_, err := fleet.JobRetry(t.Context(), job.ID)
			require.NoError(t, err)
			idle = false
		case !jobAsleep(fleet, job):
			idle = false
		}
	}
	if !idle {
		return false
	}
	entry, ok := engineFleets.Load(fleet)
	require.True(t, ok, "provider operations belong to an engine fleet")
	state := entry.(fleetState)
	pending, _, err := operationReleases(t.Context(), state.database, state.businessClock.Now(), nil)
	require.NoError(t, err)
	return !pending
}

// driveOperations runs provider operations waiting on their backoff; the
// caller has advanced the business clock past it.
func driveOperations(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation").States(rivertype.JobStateScheduled, rivertype.JobStateRetryable, rivertype.JobStateAvailable).First(200))
	require.NoError(t, err)
	for _, job := range jobs.Jobs {
		if !jobWaits(fleet, job) {
			continue
		}
		_, err := fleet.JobRetry(t.Context(), job.ID)
		require.NoError(t, err)
	}
}

// expiredRenewal declines a vault card's renewal as expired after an
// ahead-of-renewal check found nothing; the vault then answers reissue.
func expiredRenewal(t *testing.T, v *vaultCards, reissue btReissue) (billing.PaymentMethod, billing.Subscription, *river.Client[pgx.Tx], string) {
	t.Helper()
	method := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
	sub := v.subscribe(t, v.aliceToken, "vault-renewal", 24, 23_000_000, method)
	v.journal.money(t, 1, 2300)
	fleet := startVaultFleet(t, v)
	checkAhead(t, v, fleet, 1)
	require.Zero(t, noticeCount(t, v.authorityWorld, "payment_method_update_required"), "a check ahead of renewal asks nobody")
	old := v.token(t, "1111")
	if reissue.code != "" {
		v.vendor.reissue(old, reissue)
	}
	v.journal.core.SetDecline("1111", "223")
	v.clock.advanceTo(*sub.CurrentPeriodEndsAt)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	return method, sub, fleet, old
}

// renewedOn waits for the renewal waiting on the card to be collected.
func renewedOn(t *testing.T, v *vaultCards, fleet *river.Client[pgx.Tx], sub billing.Subscription, last4 string) {
	t.Helper()
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	eventually(t, func() bool {
		current, err := v.alpha.Subscriptions().Get(t.Context(), sub.ID)
		return err == nil && current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.After(*sub.CurrentPeriodEndsAt)
	}, 20*time.Second, 20*time.Millisecond, "the renewal is collected on the updated card")
	current, err := v.alpha.Subscriptions().Get(t.Context(), sub.ID)
	require.NoError(t, err)
	require.Equal(t, "active", string(current.Status))
	v.journal.money(t, 2, 4600)
	last := v.journal.core.LastSale()
	require.NotNil(t, last)
	require.Equal(t, last4, last.Card.Last4)
	require.Equal(t, 1, noticeCount(t, v.authorityWorld, "payment_method_failed"))
	require.Zero(t, noticeCount(t, v.authorityWorld, "payment_method_update_required"), "an updated card never asks the customer")
}

func TestStoredCardRefresh(t *testing.T) {
	for _, profile := range []string{"merchant-owned-vault", "hosted-isolated-vault"} {
		t.Run("OR-J12-S08/"+profile, func(t *testing.T) {
			v := newVaultCards(t, profile == "hosted-isolated-vault", true)
			method, sub, fleet, old := expiredRenewal(t, v, btReissue{code: basistheory.AUUpdatedPAN, number: "4242424242424242",
				card: basistheory.CardDetails{Brand: "visa", Last4: "4242", ExpirationMonth: 11, ExpirationYear: 2031}})
			eventually(t, func() bool {
				card := v.card(t, method)
				return card.Card.Last4 != nil && *card.Card.Last4 == "4242"
			}, 20*time.Second, 20*time.Millisecond, "the declined card is reissued at its vault")
			refreshed := v.card(t, method)
			require.Equal(t, billing.PaymentMethodActive, refreshed.Status)
			require.EqualValues(t, 11, *refreshed.Card.ExpMonth)
			require.EqualValues(t, 2031, *refreshed.Card.ExpYear)
			require.Equal(t, []string{old, old}, v.vendor.updaterAsked(), "asked again at the decline")
			v.journal.money(t, 1, 2300)
			renewedOn(t, v, fleet, sub, "4242")
			require.Len(t, v.vendor.updaterAsked(), 2)
		})
	}

	t.Run("OR-J12-S203/expiry-only-update", func(t *testing.T) {
		v := newVaultCards(t, false, true)
		method, sub, fleet, old := expiredRenewal(t, v, btReissue{code: basistheory.AUUpdatedExpDate,
			card: basistheory.CardDetails{Brand: "visa", Last4: "1111", ExpirationMonth: 11, ExpirationYear: 2031}})
		eventually(t, func() bool {
			card := v.card(t, method)
			return card.Card.ExpYear != nil && *card.Card.ExpYear == 2031
		}, 20*time.Second, 20*time.Millisecond, "the card keeps its token and takes the new expiry")
		eventually(t, func() bool { return refreshJobsDeclinedDone(t, fleet) }, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, []string{old, old}, v.vendor.updaterAsked())
		require.Equal(t, old, v.token(t, "1111"))
		require.Zero(t, noticeCount(t, v.authorityWorld, "payment_method_update_required"), "a new expiry on the same token is an update")
		// The issuer accepts the card with its new expiry.
		v.journal.core.SetDecline("1111", "")
		renewedOn(t, v, fleet, sub, "1111")
	})

	t.Run("OR-J12-S09/unchanged-vault-card-asks-the-customer", func(t *testing.T) {
		v := newVaultCards(t, false, true)
		method, sub, fleet, _ := expiredRenewal(t, v, btReissue{})
		subscriptionSubState(t, v.authorityWorld, sub.ID, "past_due", "awaiting_method")
		eventually(t, func() bool { return refreshJobsDeclinedDone(t, fleet) }, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, 1, noticeCount(t, v.authorityWorld, "payment_method_failed"), "no new card at the vault: the case's failure notice asks the customer")
		require.Zero(t, noticeCount(t, v.authorityWorld, "payment_method_update_required"), "and nothing more in the same case")
		require.Len(t, v.vendor.updaterAsked(), 2, "asked again at the decline")
		require.Equal(t, "1111", *v.card(t, method).Card.Last4)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionSubState(t, v.authorityWorld, sub.ID, "past_due", "awaiting_method")
		v.journal.money(t, 1, 2300)
		require.Len(t, v.vendor.updaterAsked(), 2)
		require.Zero(t, noticeCount(t, v.authorityWorld, "payment_method_update_required"))
	})

	t.Run("OR-J12-S10/ahead-of-renewal-pass-picks-due-cards-of-armed-vaults", func(t *testing.T) {
		v := newVaultCards(t, true, false)
		// Malformed optional updater settings leave the vault unarmed and its
		// checkout working.
		v.writePlatform(t, map[string]any{"account_updater": "true", "account_updater_lookahead_days": 200})
		renewing := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		daily := v.subscribe(t, v.aliceToken, "daily", 24, 23_000_000, renewing)
		v.saveCard(t, v.aliceToken, "4000056655665556", "visa", "5556")
		waiting := v.saveCard(t, v.bobToken, "4012888888881881", "visa", "1881")
		declined := v.subscribe(t, v.bobToken, "bob-daily", 24, 17_000_000, waiting)
		v.journal.money(t, 2, 4000)
		fleet := startVaultFleet(t, v)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Zero(t, refreshJobs(t, fleet), "an unarmed vault's cards are never refreshed")

		// An unarmed vault's declined card asks its customer.
		v.journal.core.SetDecline("1881", "223")
		v.clock.advanceTo(*declined.CurrentPeriodEndsAt)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionSubState(t, v.authorityWorld, declined.ID, "past_due", "awaiting_method")
		eventually(t, func() bool { return refreshJobsDeclinedDone(t, fleet) }, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, 1, noticeCount(t, v.authorityWorld, "payment_method_failed"), "the case's failure notice asks the customer")
		require.Zero(t, noticeCount(t, v.authorityWorld, "payment_method_update_required"))
		require.Empty(t, v.vendor.updaterAsked())
		// Alice's renewal is paced behind Bob's on the one NMI account, so it
		// may land after his decline.
		eventually(t, func() bool {
			current, err := v.alpha.Subscriptions().Get(t.Context(), daily.ID)
			return err == nil && current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.After(*daily.CurrentPeriodEndsAt)
		}, 20*time.Second, 20*time.Millisecond, "alice's renewal is collected")
		v.journal.money(t, 3, 6300)

		v.armPlatform(t, true)
		// The monthly keeps its card; the daily stays on the default.
		monthly := v.saveCard(t, v.aliceToken, "5555555555554444", "mastercard", "4444")
		v.subscribeKeeping(t, v.aliceToken, "monthly", 30*24, 31_000_000, monthly)
		v.journal.money(t, 4, 9400)
		checkAhead(t, v, fleet, 2)
		asked := v.vendor.updaterAsked()
		v.vendor.mu.Lock()
		var last4s []string
		for _, id := range asked {
			last4s = append(last4s, v.vendor.tokens[id].Card.Last4)
		}
		v.vendor.mu.Unlock()
		slices.Sort(last4s)
		require.Equal(t, []string{"1111", "1881"}, last4s, "the renewed and the awaiting-method cards; not the unused card or the renewal beyond the lookahead")

		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Equal(t, 2, refreshJobs(t, fleet), "a card checked for its renewal is not checked again")
		require.Len(t, v.vendor.updaterAsked(), 2)
		require.Zero(t, noticeCount(t, v.authorityWorld, "payment_method_update_required"), "a refresh ahead of renewal asks nobody")
	})

	t.Run("OR-J12-S204/throttled-vault-is-retried-without-checking-the-card", func(t *testing.T) {
		v := newVaultCards(t, false, true)
		card := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		sub := v.subscribe(t, v.aliceToken, "daily", 24, 23_000_000, card)
		v.vendor.setThrottle(true)
		fleet := startVaultFleet(t, v)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		refreshesDue(t, v, fleet)
		eventually(t, func() bool {
			return v.vendor.throttledCalls() == 1 && refreshJobs(t, fleet, rivertype.JobStateCompleted) == refreshJobs(t, fleet)
		}, 20*time.Second, 20*time.Millisecond)
		// More throttled attempts than any give-up: each waits its backoff.
		// The clock moves only once an attempt's retry is recorded.
		for attempt := 2; attempt <= 5; attempt++ {
			v.clock.Advance(3 * time.Hour)
			driveOperations(t, fleet)
			eventually(t, func() bool { return v.vendor.throttledCalls() == attempt && operationsIdle(t, fleet) }, 20*time.Second, 20*time.Millisecond)
		}
		require.Empty(t, v.vendor.updaterAsked())
		// Throttling ends. The card was never marked checked, so the next
		// day's look asks again before its renewal.
		v.vendor.setThrottle(false)
		v.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(time.Minute))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		refreshesDue(t, v, fleet)
		eventually(t, func() bool { return len(v.vendor.updaterAsked()) == 1 }, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, 5, v.vendor.throttledCalls())
		require.Zero(t, noticeCount(t, v.authorityWorld, "payment_method_update_required"))
	})

	t.Run("OR-J12-S30/marked-cards-never-starve-a-planned-check", func(t *testing.T) {
		v := newVaultCards(t, false, true)
		card := v.saveCard(t, v.aliceToken, "5555555555554444", "mastercard", "4444")
		sub := v.subscribe(t, v.aliceToken, "monthly", 30*24, 31_000_000, card)
		fleet := startVaultFleet(t, v)
		require.Zero(t, refreshJobs(t, fleet), "the check is planned ahead of the renewal")
		// A thousand other cards' renewals changed: each is marked for a look.
		pm, checks := pgx.Identifier{v.schema, "payment_methods"}.Sanitize(), pgx.Identifier{v.schema, "stored_card_checks"}.Sanitize()
		_, err := v.pool.Exec(t.Context(), `INSERT INTO `+pm+` SELECT (jsonb_populate_record(pm, jsonb_build_object('id', uuidv7(),
			'rail_method_ref', CASE WHEN pm.rail_method_ref IS NULL THEN NULL ELSE pm.rail_method_ref || '-' || g END))).*
			FROM `+pm+` pm, generate_series(1, 1000) g WHERE pm.id = $1`, uuid.UUID(card.ID))
		require.NoError(t, err)
		_, err = v.pool.Exec(t.Context(), `INSERT INTO `+checks+` (merchant_id, payment_method_id, due_at)
			SELECT merchant_id, id, '-infinity' FROM `+pm+` WHERE id <> $1`, uuid.UUID(card.ID))
		require.NoError(t, err)
		v.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(-13 * 24 * time.Hour))
		checkAhead(t, v, fleet, 1)
	})

	t.Run("OR-J12-S11/psp-held-card-declined-as-expired-asks-the-customer", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		p.core.SetDecline("4242", "expired_card")
		a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
		eventually(t, func() bool { return noticeCount(t, a, "payment_method_update_required") == 1 }, 20*time.Second, 20*time.Millisecond)
		require.Zero(t, noticeCount(t, a, "payment_method_failed"), "the PSP charged its current card: nothing to re-read")
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(storedCardRefresh))
		require.NoError(t, err)
		require.Empty(t, jobs.Jobs)
	})
}

// refreshJobsDeclinedDone reports every decline refresh finished.
func refreshJobsDeclinedDone(t *testing.T, fleet *river.Client[pgx.Tx]) bool {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(storedCardRefresh).First(100))
	require.NoError(t, err)
	for _, job := range jobs.Jobs {
		if job.State != rivertype.JobStateCompleted {
			return false
		}
	}
	return len(jobs.Jobs) > 0
}
