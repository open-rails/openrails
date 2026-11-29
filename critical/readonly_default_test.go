//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"io/fs"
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
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/railresolve"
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
func requireNewMerchantControls(t *testing.T, client interface {
	GetMerchantControls(context.Context) (*billing.MerchantControls, error)
}) {
	t.Helper()
	c, err := client.GetMerchantControls(t.Context())
	require.NoError(t, err)
	require.Equal(t, billing.ProviderWritesReadOnly, c.Writes, "a new merchant writes nothing")
	require.True(t, c.RebillsHeld, "its renewals wait")
	require.False(t, c.DestructiveArmed)
	require.Nil(t, c.ChangedBy, "no one changed them")
}

// pspArmed waits until the merchant's one PSP is armed.
func pspArmed(t *testing.T, a *authorityWorld) billing.PSP {
	t.Helper()
	var armed billing.PSP
	require.Eventually(t, func() bool {
		psps, err := a.alpha.ListPSPs(t.Context(), billing.PSPListParams{})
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

// migrationNamed is the file name of the migration whose name follows its
// number.
func migrationNamed(t *testing.T, name string) string {
	t.Helper()
	names, err := fs.Glob(postgresmigrations.FS, "*_"+name+".up.sql")
	require.NoError(t, err)
	require.Len(t, names, 1, "one migration is named %s", name)
	return names[0]
}

func TestReadonlyDefault(t *testing.T) {
	t.Run("OR-J06-S88/a-new-merchant-is-readonly-rebills-held-and-sends-nothing-to-its-providers", func(t *testing.T) {
		t.Run("nmi", func(t *testing.T) {
			a, p := newNMIWorld(t, asCreated)
			requireNewMerchantControls(t, a.alpha)
			require.Regexp(t, `alpha\s+readonly\s+held\s+disarmed`, hostCLI(t, a.world, "merchant", "controls", "--merchant", "alpha"))
			psp := pspArmed(t, a)
			card := p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"})
			refusedWrite(t, a, http.MethodPost, "/v1/me/invoices", billing.CreateMyInvoiceParams{Lines: []billing.InvoiceLineParams{{PriceID: nmiCheckoutPrice(t, a, "readonly-sale", false)}},
				ExpectedTotal: ptr(int64(5_000_000)), Payment: &billing.InvoicePaymentParams{Token: card, BillingDetails: billedTo("US", "10001")}}, "readonly-nmi-sale")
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
			psp := pspArmed(t, a)
			refusedWrite(t, a, http.MethodPost, "/v1/me/invoices", saleInput(t, a, p), "readonly-stripe-sale")
			status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken,
				billing.CreatePaymentMethodParams{PSPID: psp.ID, Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})})
			require.NotEqual(t, http.StatusCreated, status, string(raw))
			fleet := startFleet(t, a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			require.Empty(t, wire.writes(), "no Stripe write: no customer, intent, setup or webhook endpoint")
			require.Empty(t, p.effects(t))
		})
	})
	t.Run("OR-J06-S89/the-upgrade-keeps-every-existing-merchant-as-it-was", func(t *testing.T) {
		ctx := t.Context()
		readonlyDefault := migrationNamed(t, "readonly_by_default")
		pool, schema, logger := schemaBefore(t, readonlyDefault)
		table := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }
		without, held, deleted, later := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		for _, m := range []struct {
			id           uuid.UUID
			slug, status string
		}{{without, "upgrade-without-controls", "active"}, {held, "upgrade-held", "active"}, {deleted, "upgrade-deleted", "deleted"}} {
			_, err := pool.Exec(ctx, "INSERT INTO "+table("merchants")+" (id, slug, status, deleted_at) VALUES ($1, $2, $3, CASE WHEN $3 = 'deleted' THEN now() END)", m.id, m.slug, m.status)
			require.NoError(t, err)
		}
		_, err := pool.Exec(ctx, "INSERT INTO "+table("merchant_controls")+" (merchant_id, writes, rebills_held, destructive_armed, changed_by, reason, changed_at) VALUES ($1, 'limited', true, false, 'an operator', 'incident', now())", held)
		require.NoError(t, err)

		require.NoError(t, migrate.Apply(ctx, pool, migrate.Options{Schema: schema, Logger: logger}), "the upgrade")

		database, err := db.NewWithPGXPool(logger, pool, schema)
		require.NoError(t, err)
		q := database.GenDirectory()
		for _, id := range []uuid.UUID{without, deleted} {
			c, err := controls.Load(ctx, q, id)
			require.NoError(t, err)
			require.Equal(t, controls.Full, c.Writes, "a merchant without controls keeps writing")
			require.False(t, c.RebillsHeld, "and rebilling")
			require.False(t, c.DestructiveArmed)
			require.Equal(t, "migration readonly_by_default", c.ChangedBy, "the upgrade names itself")
			require.NotEmpty(t, c.Reason)
		}
		c, err := controls.Load(ctx, q, held)
		require.NoError(t, err)
		require.Equal(t, controls.Limited, c.Writes, "a merchant with controls keeps them")
		require.True(t, c.RebillsHeld)
		require.Equal(t, "an operator", c.ChangedBy)
		_, err = pool.Exec(ctx, "INSERT INTO "+table("merchants")+" (id, slug, status) VALUES ($1, 'upgrade-later', 'active')", later)
		require.NoError(t, err)
		c, err = controls.Load(ctx, q, later)
		require.NoError(t, err)
		require.Equal(t, controls.ReadOnly, c.Writes, "a merchant created after the upgrade is readonly")
		require.True(t, c.RebillsHeld)
		require.False(t, c.DestructiveArmed)
	})
	t.Run("OR-J06-S90/writes-turn-on-only-explicitly-by-the-go-method-the-console-route-or-the-cli-each-in-the-history", func(t *testing.T) {
		a, p := newPaymentWorld(t, asCreated)
		requireNewMerchantControls(t, a.alpha)
		pspArmed(t, a)
		input := saleInput(t, a, p)
		refusedWrite(t, a, http.MethodPost, "/v1/me/invoices", input, "before-writes")

		// An embedded host turns writes on in its own setup.
		after, err := a.alpha.UpdateMerchantControls(t.Context(), billing.UpdateMerchantControlsParams{Writes: catalog.Value(billing.ProviderWritesFull), Reason: "host setup: the PSP is reviewed"})
		require.NoError(t, err)
		require.Equal(t, billing.ProviderWritesFull, after.Writes)
		require.True(t, after.RebillsHeld, "a control not named keeps its value")
		require.Equal(t, "host", *after.ChangedBy)
		status, raw := a.request(t, http.MethodPost, "/v1/me/invoices", a.aliceToken, input, map[string]string{"Idempotency-Key": "after-host-writes"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Len(t, p.effects(t), 1, "the customer's purchase reaches Stripe")

		// The CLI holds it again.
		operator(t, a.world, "writes", "readonly", "alpha", "incident")
		refusedWrite(t, a, http.MethodPost, "/v1/me/invoices", input, "after-cli-readonly")

		// The console's route: a person, with a reason.
		_, err = a.alphaRemote.UpdateMerchantControls(t.Context(), billing.UpdateMerchantControlsParams{Writes: catalog.Value(billing.ProviderWritesFull), Reason: "an API key"})
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, billing.CodePersonRequired, refused.Code, "an API key does not turn writes on")
		status, raw = a.request(t, http.MethodPatch, "/v1/merchant/controls", a.aliceToken, map[string]any{"writes": "full"})
		require.Equal(t, http.StatusBadRequest, status, "a change needs its reason: %s", raw)
		status, raw = a.request(t, http.MethodPatch, "/v1/merchant/controls", a.aliceToken, map[string]any{"writes": "full", "rebills_held": false, "reason": "incident resolved"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var console billing.MerchantControls
		require.NoError(t, json.Unmarshal(raw, &console))
		require.Equal(t, billing.ProviderWritesFull, console.Writes)
		require.False(t, console.RebillsHeld)
		require.Equal(t, a.alice.ID, *console.ChangedBy)
		read, err := a.alphaRemote.GetMerchantControls(t.Context())
		require.NoError(t, err)
		require.Equal(t, console, *read, "configuration readers see the controls")
		status, raw = a.request(t, http.MethodPost, "/v1/me/invoices", a.aliceToken, saleInput2(t, a, p), map[string]string{"Idempotency-Key": "after-console-writes"})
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
		heldBefore, heldAfter := changedField(t, byReason["incident resolved"], "rebills_held")
		require.Equal(t, true, heldBefore)
		require.Equal(t, false, heldAfter)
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
		require.Eventually(t, func() bool { return strings.Contains(log.String(), "merchant startup: manifest applied") }, 90*time.Second, 200*time.Millisecond, "the boot applies its manifest: %s", log)
		require.Regexp(t, `manifest-shop\s+readonly\s+held\s+disarmed`, hostCLI(t, w, "merchant", "controls", "--merchant", "manifest-shop"),
			"the merchant the boot created writes nothing until an operator turns writes on")
	})
	t.Run("OR-J06-S92/a-stripe-write-that-names-no-merchant-is-refused-before-the-wire", func(t *testing.T) {
		w := newWorld(t, fullWrites)
		stripe := stripemock.NewUnstarted(stripemock.Options{})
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
func saleInput2(t *testing.T, a *authorityWorld, p *providerLedger) billing.CreateMyInvoiceParams {
	t.Helper()
	product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "sale-again", DisplayName: "Sale again", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"sale:again"}})
	require.NoError(t, err)
	price, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: product.ID, Key: "sale-again", UnitAmount: 30_000_000, Currency: "USD"})
	require.NoError(t, err)
	return billing.CreateMyInvoiceParams{Lines: []billing.InvoiceLineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(int64(30_000_000)), Payment: &billing.InvoicePaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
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
			c, err := railresolve.BasisTheoryClient(t.Context(), postures, id, basistheory.Config{APIKey: "key_test_critical", BaseURL: server.URL})
			require.NoError(t, err)
			return c
		}
		readonly := client(w.alpha.MerchantID())
		require.True(t, readonly.ReadOnly(), "the client of a readonly merchant is readonly")
		_, err := readonly.UpdateCard(t.Context(), "tok_critical", "readonly-update")
		require.ErrorIs(t, err, basistheory.ErrProviderReadOnly)
		unnamed, err := railresolve.BasisTheoryClient(t.Context(), postures, billing.MerchantID{}, basistheory.Config{APIKey: "key_test_critical", BaseURL: server.URL})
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
		gold := s.planTier(t, sub, "gold", 3, 40_000_000, 336)
		setWritePosture(t, s.world, "readonly", s.alpha.MerchantID())
		status, raw := s.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", s.aliceToken, map[string]any{"price_id": gold.ID})
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeProviderWritesDisabled))
		require.Empty(t, s.changeOperations(t), "no change is prepared")

		// Below the route, the cranker itself signs nothing for a readonly
		// merchant, nor for work naming no merchant.
		crankers := embedded.Graph(s.engine).Runtime.SolanaCrankers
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
		member, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "ccbill-tier-member", DisplayName: "Member", TierGroup: ptr("ccbill-tiers"), TierRank: 1, Entitlements: []string{"ccbill:member"}})
		require.NoError(t, err)
		price, err := a.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: member.ID, Key: "ccbill-tier-member", PSP: "ccbill", FlexID: "critical-flex",
			Currency: "USD", UnitAmount: ptr(int64(10_000_000)), BillingIntervalHours: ptr(720)})
		require.NoError(t, err)
		plus, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "ccbill-tier-plus", DisplayName: "Plus", TierGroup: ptr("ccbill-tiers"), TierRank: 2, Entitlements: []string{"ccbill:plus"}})
		require.NoError(t, err)
		upper, err := a.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: plus.ID, Key: "ccbill-tier-plus", PSP: "ccbill", FlexID: "critical-plus-flex",
			Currency: "USD", UnitAmount: ptr(int64(20_000_000)), BillingIntervalHours: ptr(720)})
		require.NoError(t, err)
		now := a.clock.Now().UTC().Truncate(time.Second)
		importLegacyCCBill(t, a.alpha, now)(legacyCCBillMember(customerOf(a.alice), price.ID, "334455667788990011", "0812233445566778899", now.Add(5*24*time.Hour)))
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
	t.Run("OR-J39-S28/a-readonly-merchants-customer-messages-end-readonly-and-are-never-sent", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = mail })
		alice := customerOf(a.alice)
		lines := messageSale(t, a)
		// Readonly takes no new bill, so each is opened while the merchant writes.
		bills := map[string]billing.InvoiceID{}
		for _, key := range []string{"queued-then-readonly", "recorded-readonly", "after-writes"} {
			invoice, err := a.alpha.CreateInvoice(t.Context(), key, billing.CreateInvoiceParams{CustomerID: alice, Lines: lines})
			require.NoError(t, err)
			bills[key] = invoice.ID
		}
		paid := func(key string) {
			t.Helper()
			_, err := a.alpha.RecordExternalPayment(t.Context(), billing.RecordExternalPaymentParams{InvoiceID: bills[key], Amount: 10_000_000, TransactionID: "bank-" + key})
			require.NoError(t, err)
		}
		fleet, held := heldFleet(t, a.world)

		// Queued while the merchant wrote, sent after it turned readonly.
		paid("queued-then-readonly")
		operator(t, a.world, "writes", "readonly", "alpha", "legacy system still emails")
		held.send(t, fleet)
		// Recorded while readonly: it ends at once, with no job.
		paid("recorded-readonly")
		messagesSettled(t, fleet)
		log := settledMessages(t, a.world, alice, 2)
		for _, m := range log {
			require.Equal(t, billing.MessageReadOnly, m.Status, "%s", m.ID)
		}
		require.Empty(t, mail.all())

		// Turning writes on sends none of them later.
		operator(t, a.world, "writes", "full", "alpha", "cut over")
		held.send(t, fleet)
		paid("after-writes")
		held.send(t, fleet)
		log = settledMessages(t, a.world, alice, 3)
		statuses := map[billing.MessageStatus]int{}
		for _, m := range log {
			statuses[m.Status]++
		}
		require.Equal(t, map[billing.MessageStatus]int{billing.MessageReadOnly: 2, billing.MessageSent: 1}, statuses)
		require.Len(t, mail.to(a.alice.Email), 1, "only the message recorded once writes were on is sent")
	})
}
