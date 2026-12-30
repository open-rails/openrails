//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/message"
	"github.com/open-rails/user-intelligence/inbox"
	"github.com/open-rails/user-intelligence/outbox"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians/basistheory"
	"github.com/open-rails/openrails/internal/db/models"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
)

// writeLog records each request but a read that reaches the wire it wraps.
type writeLog struct {
	next  http.RoundTripper
	mu    sync.Mutex
	paths []string
}

func (l *writeLog) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		l.mu.Lock()
		l.paths = append(l.paths, r.Method+" "+r.URL.Path)
		l.mu.Unlock()
	}
	return l.next.RoundTrip(r)
}

func (l *writeLog) writes() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.paths...)
}

// requireNewMerchantControls: the merchant has the controls OpenRails gives a
// new one, and no change recorded.
func requireNewMerchantControls(t *testing.T, client *openrails.Client) {
	t.Helper()
	c, err := invoke[*ops.MerchantControls](t.Context(), client, "GetMerchantControls")
	require.NoError(t, err)
	require.Equal(t, ops.ProviderWritesReadOnly, c.Writes, "a new merchant writes nothing")
	require.False(t, c.DestructiveArmed)
	require.Equal(t, billing.CatalogSourceFile, c.CatalogSource, "its catalog comes from a file")
	require.Nil(t, c.ChangedBy, "no one changed them")
}

// pspArmed waits until the merchant's one PSP is armed.
func pspArmed(t *testing.T, a *authorityWorld) billing.PSP {
	t.Helper()
	var armed billing.PSP
	eventually(t, func() bool {
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		if err != nil || len(psps.Items) != 1 || !psps.Items[0].Armed {
			return false
		}
		armed = psps.Items[0]
		return true
	}, 20*time.Second, 20*time.Millisecond, "its credentials check and arm it")
	return armed
}

// refusedWrite requires a customer request the merchant's readonly writes
// refuse.
func refusedWrite(t *testing.T, a *authorityWorld, method, path string, body any, key string) {
	t.Helper()
	status, raw := a.request(t, method, path, a.aliceToken, body, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusServiceUnavailable, status, "%s %s: %s", method, path, raw)
	require.Contains(t, string(raw), string(billing.CodeProviderWritesDisabled))
}

func TestReadonlyDefault(t *testing.T) {
	t.Run("OR-J06-S88/a-new-merchant-is-readonly-and-sends-nothing-to-its-providers", func(t *testing.T) {
		t.Run("nmi", func(t *testing.T) {
			a, p := newNMIWorld(t, asCreated)
			requireNewMerchantControls(t, a.alpha)
			catalogFromDashboard(t, a.world)
			require.Regexp(t, `alpha\s+readonly\s+disarmed`, hostCLI(t, a.world, "merchant", "controls", "--merchant", merchantRef(a.alpha.MerchantID())))
			psp := pspArmed(t, a)
			card := p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"})
			refusedWrite(t, a, http.MethodPost, "/v1/me/checkout-sessions", billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: nmiCheckoutPrice(t, a, "readonly-sale", false)}},
				ExpectedTotal: ptr(decUSD(5_000_000)), Payment: &billing.PaymentParams{Token: card, BillingDetails: billedTo("US", "10001")}}, "readonly-nmi-sale")
			status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken,
				billing.CreatePaymentMethodParams{PSPID: psp.ID, Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "1111"}), BillingDetails: billedTo("US", "10001")})
			require.NotEqual(t, http.StatusCreated, status, string(raw))
			fleet := startFleet(t, a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			require.Empty(t, p.core.Calls(), "no NMI mutation: no sale, vault, validation or schedule")
			p.money(t, 0, 0)
		})
		t.Run("stripe", func(t *testing.T) {
			var wire *writeLog
			a, p := newPaymentWorld(t, asCreated, func(w *world) {
				wire = &writeLog{next: w.deps.StripeTransport}
				w.deps.StripeTransport = wire
			})
			requireNewMerchantControls(t, a.alpha)
			catalogFromDashboard(t, a.world)
			psp := pspArmed(t, a)
			refusedWrite(t, a, http.MethodPost, "/v1/me/checkout-sessions", saleInput(t, a, p), "readonly-stripe-sale")
			status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken,
				billing.CreatePaymentMethodParams{PSPID: psp.ID, Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})})
			require.NotEqual(t, http.StatusCreated, status, string(raw))
			fleet := startFleet(t, a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			require.Empty(t, wire.writes(), "no Stripe write: no customer, intent, setup or webhook endpoint")
			require.Empty(t, p.effects(t))
		})
	})
	t.Run("OR-J06-S90/writes-turn-on-only-explicitly-by-the-go-method-the-console-route-or-the-cli-each-in-the-history", func(t *testing.T) {
		a, p := newPaymentWorld(t, asCreated)
		requireNewMerchantControls(t, a.alpha)
		catalogFromDashboard(t, a.world)
		pspArmed(t, a)
		input := saleInput(t, a, p)
		refusedWrite(t, a, http.MethodPost, "/v1/me/checkout-sessions", input, "before-writes")

		// An embedded host turns writes on in its own setup.
		after, err := invoke[*ops.MerchantControls](t.Context(), a.alpha, "UpdateMerchantControls", ops.UpdateMerchantControlsParams{Writes: catalog.Value(ops.ProviderWritesFull), Reason: "host setup: the PSP is reviewed"})
		require.NoError(t, err)
		require.Equal(t, ops.ProviderWritesFull, after.Writes)
		require.False(t, after.DestructiveArmed, "a control not named keeps its value")
		require.Equal(t, "host", *after.ChangedBy)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "after-host-writes"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Len(t, p.effects(t), 1, "the customer's purchase reaches Stripe")

		// The CLI holds it again.
		operator(t, a.world, "writes", "readonly", merchantRef(a.alpha.MerchantID()), "incident")
		refusedWrite(t, a, http.MethodPost, "/v1/me/checkout-sessions", input, "after-cli-readonly")

		// The console's route: a person, with a reason.
		_, err = invoke[*ops.MerchantControls](t.Context(), a.alphaRemote, "UpdateMerchantControls", ops.UpdateMerchantControlsParams{Writes: catalog.Value(ops.ProviderWritesFull), Reason: "an API key"})
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, billing.CodePersonRequired, refused.Code, "an API key does not turn writes on")
		status, raw = a.request(t, http.MethodPatch, "/v1/controls", a.aliceToken, map[string]any{"writes": "full"})
		require.Equal(t, http.StatusBadRequest, status, "a change needs its reason: %s", raw)
		status, raw = a.request(t, http.MethodPatch, "/v1/controls", a.aliceToken, map[string]any{"writes": "full", "rebills_held": false, "reason": "retired key"})
		require.Equal(t, http.StatusBadRequest, status, "retired rebills_held must fail loudly: %s", raw)
		require.Contains(t, string(raw), "rebills_held")
		status, raw = a.request(t, http.MethodPatch, "/v1/controls", a.aliceToken, map[string]any{"writes": "full", "destructive_armed": true, "reason": "incident resolved"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var console ops.MerchantControls
		require.NoError(t, json.Unmarshal(raw, &console))
		require.Equal(t, ops.ProviderWritesFull, console.Writes)
		require.True(t, console.DestructiveArmed)
		require.Equal(t, a.alice.ID, *console.ChangedBy)
		read, err := invoke[*ops.MerchantControls](t.Context(), a.alphaRemote, "GetMerchantControls")
		require.NoError(t, err)
		same(t, console, *read, "configuration readers see the controls")
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, saleInput2(t, a, p), map[string]string{"Idempotency-Key": "after-console-writes"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Len(t, p.effects(t), 2)

		// The CLI stamps the wall clock, the engine the world's: find each by
		// its reason.
		entries := controlsHistory(t, a.alpha)
		require.Len(t, entries, 3, "one entry per change")
		byReason := map[string]billing.LogEntry{}
		for _, entry := range entries {
			byReason[*entry.Reason] = entry
		}
		for reason, want := range map[string]struct {
			source        billing.LogSource
			before, after string
		}{
			"host setup: the PSP is reviewed": {billing.LogSourceAPI, "readonly", "full"},
			"incident":                        {billing.LogSourceCLI, "full", "readonly"},
			"incident resolved":               {billing.LogSourceConsole, "readonly", "full"},
		} {
			entry, ok := byReason[reason]
			require.True(t, ok, "a change recorded for %q", reason)
			require.Equal(t, want.source, entry.Source, reason)
			before, after := changedField(t, entry, "writes")
			require.Equal(t, want.before, before, reason)
			require.Equal(t, want.after, after, reason)
		}
		armedBefore, armedAfter := changedField(t, byReason["incident resolved"], "destructive_armed")
		require.Equal(t, false, armedBefore)
		require.Equal(t, true, armedAfter)
	})
	t.Run("OR-J06-S157/a-manifest-with-misplaced-keys-boots-and-names-where-each-belongs", func(t *testing.T) {
		w := bareWorld(t)
		t.Cleanup(func() {
			_, _ = w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{w.schema + "_auth"}.Sanitize()+" CASCADE")
		})
		manifest := filepath.Join(t.TempDir(), "merchant.yaml")
		require.NoError(t, os.WriteFile(manifest, []byte("version: 1\nusers:\n  - email: ops@misplaced.example\ncatalogs: {}\nmerchants:\n  misplaced-shop:\n    slug: other-shop\n    display_name: Misplaced Shop\n  typo-shop:\n    display_nam: Typo Shop\n"), 0o600))
		settings := map[string]any{"public_url": criticalPublicURL, "auth": map[string]any{"keys": map[string]any{"path": staffKeys(t)}}}
		cmd := hostCLICommand(t, w, settings, "run-worker", "--merchant-manifest", manifest)
		log := &lockedBuffer{}
		cmd.Stdout, cmd.Stderr = log, log
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		eventually(t, func() bool { return strings.Contains(log.String(), "merchant startup: manifest applied") }, 90*time.Second, 200*time.Millisecond, "misplaced keys never stop the boot: %s", log)
		for _, want := range []string{"ignoring a field OpenRails does not read", "push-auth-bootstrap", "openrails catalog apply", "is its slug"} {
			require.Contains(t, log.String(), want, "the warning names where each key belongs")
		}
		// A near miss refuses that merchant's document alone; the boot goes on.
		require.Contains(t, log.String(), "looks like a typo")
		require.Contains(t, log.String(), "display_nam")
		require.Regexp(t, `typo-shop\s+readonly`, hostCLI(t, w, "merchant", "controls", "--merchant", "typo-shop"), "the merchant exists; its document is not served")
		require.Regexp(t, `misplaced-shop\s+readonly`, hostCLI(t, w, "merchant", "controls", "--merchant", "misplaced-shop"), "the merchant is its key's, never the slug field's")
	})
	t.Run("OR-J06-S91/a-merchant-a-standalone-boot-creates-from-its-manifest-is-readonly", func(t *testing.T) {
		w := bareWorld(t)
		t.Cleanup(func() {
			_, _ = w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{w.schema + "_auth"}.Sanitize()+" CASCADE")
		})
		manifest := filepath.Join(t.TempDir(), "merchant.yaml")
		require.NoError(t, os.WriteFile(manifest, []byte("version: 1\nmerchants:\n  manifest-shop:\n    display_name: Manifest Shop\n"), 0o600))
		settings := map[string]any{"public_url": criticalPublicURL, "auth": map[string]any{"keys": map[string]any{"path": staffKeys(t)}}}
		cmd := hostCLICommand(t, w, settings, "run-worker", "--merchant-manifest", manifest)
		log := &lockedBuffer{}
		cmd.Stdout, cmd.Stderr = log, log
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		eventually(t, func() bool { return strings.Contains(log.String(), "merchant startup: manifest applied") }, 90*time.Second, 200*time.Millisecond, "the boot applies its manifest: %s", log)
		require.Regexp(t, `manifest-shop\s+readonly\s+disarmed`, hostCLI(t, w, "merchant", "controls", "--merchant", "manifest-shop"),
			"the merchant the boot created writes nothing until an operator turns writes on")
	})
	t.Run("OR-J06-S92/a-stripe-write-that-names-no-merchant-is-refused-before-the-wire", func(t *testing.T) {
		w := newWorld(t, fullWrites)
		stripe := stripemock.NewUnstarted(stripemock.Options{Clock: w.clock.Now})
		factory := stripeapi.NewWiredFactory(stripe, controls.View{DB: worldDB(t, w)})
		name := strings.ReplaceAll(uuid.NewString(), "-", "")
		key := "sk_test_acct_" + name
		factory.RegisterPosture("critical/"+name, w.alpha.MerchantID().UUID(), uuid.New(), "acct_"+name, key)
		send := func(ctx context.Context) error {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, stripeapi.APIBase+"/v1/customers", strings.NewReader("email=a%40example.com"))
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+key)
			response, err := factory.Client(0).Do(req)
			if response != nil {
				_ = response.Body.Close()
			}
			return err
		}
		err := send(t.Context())
		require.ErrorIs(t, err, stripeapi.ErrProviderReadOnly, "no merchant, no posture: readonly")
		require.Empty(t, stripe.Submitted("/v1/customers"))
		require.NoError(t, send(merchant.WithID(t.Context(), w.alpha.MerchantID())), "the merchant's own write goes out")
		require.Len(t, stripe.Submitted("/v1/customers"), 1)
	})
}

// saleInput2 is another sale for the same customer and price as saleInput's.
func saleInput2(t *testing.T, a *authorityWorld, p *providerLedger) billing.CreateMyCheckoutSessionParams {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "sale-again", DisplayName: "Sale again", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"sale:again"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "sale-again", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(30_000_000)}})
	require.NoError(t, err)
	return billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(30_000_000)), Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
}

func TestReadonlyGates(t *testing.T) {
	t.Run("OR-J12-S74/a-readonly-merchants-basis-theory-client-refuses-every-write-at-its-transport", func(t *testing.T) {
		w := newWorld(t)
		setWritePosture(t, w, "full", w.beta.MerchantID())
		var mu sync.Mutex
		var received []string
		server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			mu.Lock()
			received = append(received, r.Method+" "+r.URL.Path)
			mu.Unlock()
			rw.Header().Set("Content-Type", "application/json")
			_, _ = rw.Write([]byte(`{}`))
		}))
		t.Cleanup(server.Close)
		postures := controls.View{DB: worldDB(t, w)}
		client := func(id billing.MerchantID) *basistheory.Client {
			c, err := basistheory.ClientForMerchant(t.Context(), postures, id, basistheory.Config{APIKey: "key_test_critical", BaseURL: server.URL})
			require.NoError(t, err)
			return c
		}
		readonly := client(w.alpha.MerchantID())
		require.True(t, readonly.ReadOnly(), "the client of a readonly merchant is readonly")
		_, err := readonly.UpdateCard(t.Context(), "tok_critical", "readonly-update")
		require.ErrorIs(t, err, basistheory.ErrProviderReadOnly)
		unnamed, err := basistheory.ClientForMerchant(t.Context(), postures, billing.MerchantID{}, basistheory.Config{APIKey: "key_test_critical", BaseURL: server.URL})
		require.NoError(t, err)
		require.True(t, unnamed.ReadOnly(), "a client for no merchant writes nothing")
		mu.Lock()
		require.Empty(t, received, "nothing reaches the custodian")
		mu.Unlock()
		require.False(t, client(w.beta.MerchantID()).ReadOnly(), "a merchant that writes gets a client that writes")
	})
	t.Run("OR-J37-S76/a-readonly-merchants-tier-change-is-refused-and-no-cranker-signs-for-it", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		gold := s.planTier(t, sub, "gold", 3, amount("40 USD"), 336)
		setWritePosture(t, s.world, "readonly", s.alpha.MerchantID())
		status, raw := s.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", s.aliceToken, map[string]any{"price_id": gold.ID})
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeProviderWritesDisabled))
		require.Empty(t, s.changeOperations(t), "no change is prepared")

		// Below the route, the cranker itself signs nothing for a readonly
		// merchant, nor for work naming no merchant.
		crankers := internalengine.Graph(s.engine).Runtime.SolanaCrankers
		require.NotNil(t, crankers)
		signer, err := crankers.Owner(t.Context(), s.cranker.PublicKey())
		require.NoError(t, err)
		message := []byte("a pull the merchant did not authorize")
		_, err = signer.SignMessage(merchant.WithID(t.Context(), s.alpha.MerchantID()), message)
		require.ErrorIs(t, err, recurring.ErrWritesReadOnly)
		_, err = signer.SignMessage(t.Context(), message)
		require.ErrorIs(t, err, recurring.ErrWritesReadOnly)

		setWritePosture(t, s.world, "full", s.alpha.MerchantID())
		signature, err := signer.SignMessage(merchant.WithID(t.Context(), s.alpha.MerchantID()), message)
		require.NoError(t, err)
		require.True(t, signature.Verify(s.cranker.PublicKey(), message))
		change, _ := s.prepareChange(t, sub, gold)
		require.Equal(t, "now", change.Effective, "with writes on the same change is prepared")
	})
	t.Run("OR-J18-S11/a-readonly-merchant-signs-no-ccbill-upgrade-link", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		member, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "ccbill-tier-member", DisplayName: "Member", TierGroup: ptr("ccbill-tiers"), TierRank: 1, Entitlements: []string{"ccbill:member"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: member.ID, Key: "ccbill-tier-member", PSP: "ccbill", FlexID: "critical-flex",
			Currency: "USD", UnitAmount: ptr(decUSD(10_000_000)), BillingIntervalHours: ptr(720)})
		require.NoError(t, err)
		plus, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "ccbill-tier-plus", DisplayName: "Plus", TierGroup: ptr("ccbill-tiers"), TierRank: 2, Entitlements: []string{"ccbill:plus"}})
		require.NoError(t, err)
		upper, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: plus.ID, Key: "ccbill-tier-plus", PSP: "ccbill", FlexID: "critical-plus-flex",
			Currency: "USD", UnitAmount: ptr(decUSD(20_000_000)), BillingIntervalHours: ptr(720)})
		require.NoError(t, err)
		now := a.clock.Now().UTC().Truncate(time.Second)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(customerOf(a.alice), price.ID, "334455667788990011", "0812233445566778899", now.Add(5*24*time.Hour)))
		sub := onlySubscription(t, a.alpha, customerOf(a.alice))
		change := func(key string) (int, []byte) {
			return a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": upper.ID}, map[string]string{"Idempotency-Key": key})
		}
		status, raw := change("readonly-upgrade")
		require.Equal(t, http.StatusServiceUnavailable, status, "a signed link lets CCBill charge: %s", raw)
		require.Contains(t, string(raw), string(billing.CodeProviderWritesDisabled))
		require.NotContains(t, string(raw), "redirect_to_url")

		setWritePosture(t, a.world, "limited", a.alpha.MerchantID())
		status, raw = change("limited-upgrade")
		require.Equal(t, http.StatusOK, status, string(raw))
		var link billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &link))
		require.Equal(t, "requires_action", link.Status)
		require.NotNil(t, link.NextAction)
		require.Equal(t, "redirect_to_url", link.NextAction.Type, "what the customer asks for runs under limited")
	})
}

func TestReadonlyMessages(t *testing.T) {
	t.Run("OR-J39-S28/a-readonly-merchant-sends-its-customers-nothing", func(t *testing.T) {
		mail := &alertMailbox{}
		var de *inbox.DirectEmail
		a, _ := newPaymentWorld(t, withDirectEmail(t, mail, captureDirectEmail(&de)))
		alice := customerOf(a.alice)
		lines := messageSale(t, a)
		// Readonly takes no new bill, so each is opened while the merchant writes.
		bills := map[string]billing.InvoiceID{}
		for _, key := range []string{"queued-then-readonly", "recorded-readonly", "after-writes"} {
			invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: alice, Lines: lines}, openrails.WithIdempotencyKey(key))
			require.NoError(t, err)
			bills[key] = invoice.ID
		}
		paid := func(key string) {
			t.Helper()
			_, err := invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: bills[key], Amount: decUSD(10_000_000), TransactionID: "bank-" + key})
			require.NoError(t, err)
		}
		fleet, held := heldFleet(t, a.world)

		// Queued while the merchant wrote, its job runs after it turned
		// readonly: published to User Intelligence, held by DeliveryModeOf,
		// so zero emails send.
		paid("queued-then-readonly")
		operator(t, a.world, "writes", "readonly", merchantRef(a.alpha.MerchantID()), "legacy system still emails")
		held.send(t, fleet)
		// Recorded while readonly: one-time historical receipt queues no job.
		paid("recorded-readonly")
		messagesSettled(t, fleet)
		require.Len(t, messageArgs(t, a.world), 1, "a one-time fact recorded while readonly queues no notice")
		scopedOut, err := de.Outbox().ForScope(a.alpha.MerchantID().String())
		require.NoError(t, err)
		heldPage, err := scopedOut.ListDeliveries(t.Context(), outbox.ListDeliveriesOptions{Status: outbox.StatusHeld})
		require.NoError(t, err)
		require.Len(t, heldPage.Items, 1, "the queued-then-readonly notice is held in User Intelligence outbox")
		require.Empty(t, mail.all())

		// Turning writes on sends only the new live message (held items wait for operator release/discard).
		operator(t, a.world, "writes", "full", merchantRef(a.alpha.MerchantID()), "cut over")
		held.send(t, fleet)
		paid("after-writes")
		held.send(t, fleet)
		jobs := messageArgs(t, a.world)
		require.Len(t, jobs, 2)
		eventually(t, func() bool { return len(mail.to(a.alice.Email)) == 1 }, 20*time.Second, 20*time.Millisecond,
			"only the message recorded once writes were on is sent")
		sent := mail.to(a.alice.Email)
		require.Len(t, sent, 1)
	})

	t.Run("OR-J39-S101/held-mail-is-inspected-discarded-or-released-explicitly-and-erasure-clears-notifications-and-outbox", func(t *testing.T) {
		emailLog := filepath.Join(t.TempDir(), "emails.jsonl")
		w := newStandaloneWorld(t, func(c map[string]any) { c["Email"] = emailLog })
		alphaID := w.Merchants["alpha"].ID
		betaID := w.Merchants["beta"].ID
		cust1 := w.Merchants["alpha"].CustomerID
		cust2 := billing.CustomerID(uuid.New())
		var cust2Tok billing.CustomerToken
		w.command(t, map[string]any{
			"Op":       "customer-token",
			"Merchant": "alpha",
			"ID":       cust2.String(),
			"Email":    "second-alpha@critical.invalid",
		}, &cust2Tok)
		require.NoError(t, w.alpha.Customers().Ensure(t.Context(), []billing.CustomerID{cust1, cust2}))
		require.NoError(t, w.beta.Customers().Ensure(t.Context(), []billing.CustomerID{w.Merchants["beta"].CustomerID}))
		// Provision customer emails into AuthKit's remote directory via SCIM so
		// the standalone server's DirectEmail contact lookup resolves them.
		provisionSCIM := func(slug string, cust billing.CustomerID, username, email string) {
			t.Helper()
			status, raw := w.request(t, http.MethodPost, hostDirectoryPath+"/Users", w.Merchants[slug].DirectoryKey, map[string]any{
				"schemas":     []string{hostSCIMUserSchema},
				"externalId":  cust.String(),
				"userName":    username,
				"displayName": username,
				"emails":      []any{map[string]any{"value": email, "primary": true}},
				"active":      true,
			})
			require.Equal(t, http.StatusCreated, status, string(raw))
		}
		provisionSCIM("alpha", cust1, "alpha-one", "alpha@critical.invalid")
		provisionSCIM("alpha", cust2, "alpha-two", "second-alpha@critical.invalid")
		provisionSCIM("beta", w.Merchants["beta"].CustomerID, "beta-one", "beta@critical.invalid")
		gotCust1, err := w.alpha.Customers().Get(t.Context(), cust1)
		require.NoError(t, err)
		require.NotNil(t, gotCust1.Contact)
		require.NotNil(t, gotCust1.Contact.Email)
		require.Equal(t, "alpha@critical.invalid", *gotCust1.Contact.Email)

		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		recordPaymentIssue := func(mid billing.MerchantID, cust billing.CustomerID, product string) string {
			t.Helper()
			factID := uuid.New()
			raw, err := json.Marshal(models.NotificationData{
				SubscriptionID: billing.SubscriptionID(uuid.New()),
				ProductName:    product,
				Amount:         ptr(int64(10_000_000)),
				Currency:       "USD",
				RecoveryAction: billing.NotificationRecoveryUpdatePaymentMethod,
			})
			require.NoError(t, err)
			require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), mid), func(ctx context.Context, tx pgx.Tx) error {
				_, err := billingfact.Record(ctx, database.NewWithPgxTx(tx).Gen(ctx), billingfact.Fact{
					ID:         factID,
					MerchantID: mid.UUID(),
					CustomerID: cust.UUID(),
					EventType:  string(models.NotificationPaymentMethodFailed),
					Data:       raw,
				})
				return err
			}))
			return billingfact.EventID(factID)
		}

		sentEmails := func() []message.Message {
			t.Helper()
			raw, err := os.ReadFile(emailLog)
			if os.IsNotExist(err) {
				return nil
			}
			require.NoError(t, err)
			var out []message.Message
			for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
				if len(line) == 0 {
					continue
				}
				var m message.Message
				require.NoError(t, json.Unmarshal(line, &m))
				out = append(out, m)
			}
			return out
		}

		type heldItem struct {
			ID         string              `json:"id"`
			MessageID  string              `json:"message_id"`
			CustomerID *billing.CustomerID `json:"customer_id"`
			Channel    string              `json:"channel"`
			Category   string              `json:"category"`
			Address    string              `json:"address"`
			Title      string              `json:"title"`
			CreatedAt  time.Time           `json:"created_at"`
		}
		type heldPage struct {
			Items      []heldItem `json:"items"`
			NextCursor string     `json:"next_cursor"`
			HasMore    bool       `json:"has_more"`
		}
		type heldSummary struct {
			Count    int64      `json:"count"`
			OldestAt *time.Time `json:"oldest_at"`
			NewestAt *time.Time `json:"newest_at"`
		}

		// 1. Both merchants start readonly: ongoing notices hold in <schema>_messages.outbox
		// with zero emails sent, scoped strictly per merchant.
		oldCust1EventID := recordPaymentIssue(alphaID, cust1, "Alpha Plan One")
		recordPaymentIssue(alphaID, cust2, "Alpha Plan Two")
		recordPaymentIssue(betaID, w.Merchants["beta"].CustomerID, "Beta Plan")

		var alphaSum, betaSum heldSummary
		eventually(t, func() bool {
			w.command(t, map[string]any{"Op": "held-mail-summary", "Merchant": alphaID.String()}, &alphaSum)
			w.command(t, map[string]any{"Op": "held-mail-summary", "Merchant": betaID.String()}, &betaSum)
			return alphaSum.Count == 2 && betaSum.Count == 1
		}, 20*time.Second, 50*time.Millisecond, "readonly notices are held per merchant")
		require.NotNil(t, alphaSum.OldestAt)
		require.NotNil(t, alphaSum.NewestAt)
		require.Empty(t, sentEmails(), "readonly sends zero customer emails")

		var page heldPage
		w.command(t, map[string]any{"Op": "held-mail-list", "Merchant": alphaID.String(), "Body": map[string]any{}}, &page)
		require.Len(t, page.Items, 2, "alpha sees only its own two held emails")
		var id1, id2 string
		for _, it := range page.Items {
			require.NotNil(t, it.CustomerID)
			switch *it.CustomerID {
			case cust1:
				id1 = it.ID
			case cust2:
				id2 = it.ID
			default:
				t.Fatalf("unexpected customer %s in alpha held mail", *it.CustomerID)
			}
		}
		require.NotEmpty(t, id1)
		require.NotEmpty(t, id2)

		cliListJSON := standaloneCLIStdout(t, w, "merchant", "held-mail", "list", "--merchant", "alpha", "--format", "json")
		var cliPage heldPage
		require.NoError(t, json.Unmarshal([]byte(cliListJSON), &cliPage))
		require.Len(t, cliPage.Items, 2)

		ctrlBefore, err := invoke[*ops.MerchantControls](t.Context(), w.alpha, "GetMerchantControls")
		require.NoError(t, err)
		require.Equal(t, int64(2), ctrlBefore.HeldMailCount)

		// 2. Release is refused while readonly (both via Server method and CLI).
		releaseErr := w.commandError(t, map[string]any{
			"Op":       "held-mail-release",
			"Merchant": alphaID.String(),
			"Body": map[string]any{
				"ids":    []string{id1},
				"by":     "ops-early",
				"reason": "attempt while readonly",
			},
		})
		require.Contains(t, releaseErr, "conflict")
		require.Contains(t, releaseErr, "readonly")
		cliRelOut, err := standaloneCLIResult(t, w, "merchant", "held-mail", "release",
			"--merchant", "alpha", "--ids", id1, "--by", "ops-early", "--reason", "attempt while readonly")
		require.Error(t, err, "CLI release must fail while readonly: %s", cliRelOut)
		require.Empty(t, sentEmails())

		// 3. Discarding held mail #1 while readonly succeeds, records non-PII audit + outbox.error.
		cliDiscardOut := standaloneCLIStdout(t, w, "merchant", "held-mail", "discard",
			"--merchant", "alpha", "--ids", id1, "--by", "ops-discard", "--reason", "stale dry-run notice", "--format", "json")
		var discardRes struct {
			Discarded int64 `json:"discarded"`
		}
		require.NoError(t, json.Unmarshal([]byte(cliDiscardOut), &discardRes))
		require.Equal(t, int64(1), discardRes.Discarded)

		outboxTbl := pgx.Identifier{w.schema + "_messages", "outbox"}.Sanitize()
		var status1, errNote1 string
		require.NoError(t, w.pool.QueryRow(t.Context(),
			`SELECT status, coalesce(error, '') FROM `+outboxTbl+` WHERE scope = $1 AND id = $2::uuid`,
			alphaID.String(), id1).Scan(&status1, &errNote1))
		require.Equal(t, "discarded", status1)
		require.Equal(t, "discarded by ops-discard: stale dry-run notice", errNote1)

		changesPage, err := invoke[*billing.ListPage[billing.LogEntry]](t.Context(), w.alpha, "ListChanges", billing.LogListParams{
			ObjectType: billing.LogObjectHeldMail,
		})
		require.NoError(t, err)
		require.Len(t, changesPage.Items, 1)
		discardEntry := changesPage.Items[0]
		require.Equal(t, billing.LogObjectHeldMail, discardEntry.ObjectType)
		require.Equal(t, alphaID.String(), discardEntry.ObjectID)
		require.Equal(t, billing.LogActionDelete, discardEntry.Action)
		require.Equal(t, billing.LogActor("staff:ops-discard"), discardEntry.Actor)
		require.Equal(t, billing.LogSourceCLI, discardEntry.Source)
		require.NotNil(t, discardEntry.Reason)
		require.Equal(t, "stale dry-run notice", *discardEntry.Reason)
		require.NotContains(t, string(discardEntry.Changes), "alpha@critical.invalid", "audit payload must carry no email PII")
		require.Empty(t, sentEmails())

		ctrlAfterDiscard, err := invoke[*ops.MerchantControls](t.Context(), w.alpha, "GetMerchantControls")
		require.NoError(t, err)
		require.Equal(t, int64(1), ctrlAfterDiscard.HeldMailCount)

		// 4. Raising writes via CLI prints the held-mail offer and never sends held mail silently.
		writesOut := standaloneCLI(t, w, "merchant", "writes", "full",
			"--merchant", "alpha", "--by", "ops-cutover", "--reason", "go live")
		for _, want := range []string{
			"1 customer email remains held from read-only mode",
			"none were sent automatically",
			"openrails merchant held-mail list --merchant alpha",
			"openrails merchant held-mail release --merchant alpha",
			"openrails merchant held-mail discard --merchant alpha",
		} {
			require.Contains(t, writesOut, want, "writes full must offer held-mail controls:\n%s", writesOut)
		}
		var advanced time.Time
		w.command(t, map[string]any{"Op": "advance", "ID": "1m"}, &advanced)
		holds(t, func() bool { return len(sentEmails()) == 0 }, 500*time.Millisecond, 50*time.Millisecond,
			"raising writes never sends held mail automatically")

		// 5. Explicitly releasing held mail #2 records audit and delivers email #2 exactly once.
		var releaseRes struct {
			Released int64 `json:"released"`
		}
		w.command(t, map[string]any{
			"Op":       "held-mail-release",
			"Merchant": alphaID.String(),
			"Body": map[string]any{
				"ids":    []string{id2},
				"by":     "ops-release",
				"reason": "deliver after cutover",
			},
		}, &releaseRes)
		require.Equal(t, int64(1), releaseRes.Released)

		eventually(t, func() bool { return len(sentEmails()) == 1 }, 20*time.Second, 50*time.Millisecond,
			"released held email delivers once")
		delivered := sentEmails()
		require.Len(t, delivered, 1)
		require.Equal(t, "second-alpha@critical.invalid", delivered[0].To.Email)

		// A second release is a 0-row no-op and writes no duplicate audit entry.
		var repeatRes struct {
			Released int64 `json:"released"`
		}
		w.command(t, map[string]any{
			"Op":       "held-mail-release",
			"Merchant": alphaID.String(),
			"Body": map[string]any{
				"ids":    []string{id2},
				"by":     "ops-release",
				"reason": "idempotent retry",
			},
		}, &repeatRes)
		require.Equal(t, int64(0), repeatRes.Released)

		changesPage, err = invoke[*billing.ListPage[billing.LogEntry]](t.Context(), w.alpha, "ListChanges", billing.LogListParams{
			ObjectType: billing.LogObjectHeldMail,
		})
		require.NoError(t, err)
		require.Len(t, changesPage.Items, 2)
		byReason := make(map[string]billing.LogEntry, len(changesPage.Items))
		for _, entry := range changesPage.Items {
			require.NotNil(t, entry.Reason)
			byReason[*entry.Reason] = entry
		}
		releaseEntry, ok := byReason["deliver after cutover"]
		require.True(t, ok, "missing held_mail release audit entry")
		require.Equal(t, billing.LogActionUpdate, releaseEntry.Action)
		require.Equal(t, billing.LogActor("staff:ops-release"), releaseEntry.Actor)
		require.Equal(t, billing.LogSourceAPI, releaseEntry.Source)
		require.NotContains(t, string(releaseEntry.Changes), "second-alpha@critical.invalid", "audit payload must carry no email PII")
		discardAudit, ok := byReason["stale dry-run notice"]
		require.True(t, ok, "missing held_mail discard audit entry")
		require.Equal(t, billing.LogActionDelete, discardAudit.Action)
		require.Equal(t, billing.LogActor("staff:ops-discard"), discardAudit.Actor)
		require.Equal(t, billing.LogSourceCLI, discardAudit.Source)

		ctrlAfterRelease, err := invoke[*ops.MerchantControls](t.Context(), w.alpha, "GetMerchantControls")
		require.NoError(t, err)
		require.Equal(t, int64(0), ctrlAfterRelease.HeldMailCount)
		// Beta's held email remains untouched.
		w.command(t, map[string]any{"Op": "held-mail-summary", "Merchant": betaID.String()}, &betaSum)
		require.Equal(t, int64(1), betaSum.Count)
		holds(t, func() bool { return len(sentEmails()) == 1 }, 300*time.Millisecond, 50*time.Millisecond,
			"discarded email #1 is never sent and released email #2 sends only once")

		// 6. Customer erasure deletes every notice of cust1 from BOTH <schema>_messages.notifications
		// and <schema>_messages.outbox (including an older notice whose eventlog row was already pruned)
		// and stamps notification_recipients.erased_at, while leaving cust2's notices intact.
		recordPaymentIssue(alphaID, cust1, "Alpha Plan Recent")
		notifTbl := pgx.Identifier{w.schema + "_messages", "notifications"}.Sanitize()
		recipTbl := pgx.Identifier{w.schema + "_messages", "notification_recipients"}.Sanitize()
		eventTbl := pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()

		countNotif := func(cust billing.CustomerID) int {
			t.Helper()
			var n int
			require.NoError(t, w.pool.QueryRow(t.Context(),
				`SELECT count(*) FROM `+notifTbl+` WHERE scope = $1 AND audience = 'user' AND recipient = $2`,
				alphaID.String(), cust.String()).Scan(&n))
			return n
		}
		countOutbox := func(cust billing.CustomerID) int {
			t.Helper()
			var n int
			require.NoError(t, w.pool.QueryRow(t.Context(),
				`SELECT count(*) FROM `+outboxTbl+` WHERE scope = $1 AND user_id = $2`,
				alphaID.String(), cust.String()).Scan(&n))
			return n
		}
		recipientErased := func(cust billing.CustomerID) bool {
			t.Helper()
			var erased bool
			err := w.pool.QueryRow(t.Context(),
				`SELECT erased_at IS NOT NULL FROM `+recipTbl+` WHERE scope = $1 AND audience = 'user' AND recipient = $2`,
				alphaID.String(), cust.String()).Scan(&erased)
			if err == pgx.ErrNoRows {
				return false
			}
			require.NoError(t, err)
			return erased
		}

		eventually(t, func() bool {
			return countNotif(cust1) >= 2 && countOutbox(cust1) >= 2 && countNotif(cust2) >= 1 && countOutbox(cust2) >= 1
		}, 20*time.Second, 50*time.Millisecond, "both customers have stored notifications and outbox rows")

		// Simulate 90-day event-log retention pruning of cust1's older ntf_* fact so
		// billingfact.EraseCustomer cannot see it; direct-email erasure must still remove it.
		tag, err := w.pool.Exec(t.Context(),
			`DELETE FROM `+eventTbl+` WHERE merchant_id = $1 AND id = $2`,
			alphaID.UUID(), oldCust1EventID)
		require.NoError(t, err)
		require.Equal(t, int64(1), tag.RowsAffected())

		_, err = w.alpha.Customers().Delete(t.Context(), cust1)
		require.NoError(t, err)

		eventually(t, func() bool {
			return countNotif(cust1) == 0 && countOutbox(cust1) == 0 && recipientErased(cust1)
		}, 20*time.Second, 50*time.Millisecond,
			"erasure clears every notification and outbox row for cust1 and stamps erased_at")
		require.GreaterOrEqual(t, countNotif(cust2), 1, "cust2 notifications stay intact")
		require.GreaterOrEqual(t, countOutbox(cust2), 1, "cust2 outbox rows stay intact")
		require.False(t, recipientErased(cust2), "cust2 must not be marked erased")
	})
}
