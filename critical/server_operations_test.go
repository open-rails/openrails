//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/stretchr/testify/require"
)

// newServerOpsWorld is a standalone server whose merchant configuration is
// Vault's, with a fake NMI gateway and alpha's customer mapped to Alice: a
// hosted product calling server.Server's merchant operations.
func newServerOpsWorld(t *testing.T) (*standaloneWorld, *nmimock.Mock, *vaulttest.Vault) {
	t.Helper()
	vault := standaloneVault(t)
	gateway := nmimock.New(nmimock.Options{})
	t.Cleanup(gateway.Close)
	w := newStandaloneWorld(t, func(s map[string]any) {
		s["VaultAddr"], s["VaultToken"], s["VaultMount"], s["NMIURL"] = vault.Addr, vault.Token, vault.Mount, gateway.URL()
		s["MappedCustomers"] = true
	})
	for _, slug := range []string{"alpha", "beta"} {
		require.Empty(t, w.hostResult(t, map[string]any{"Op": "host-writes", "Merchant": w.Merchants[slug].ID.String(), "ID": string(ops.ProviderWritesFull)}, nil))
	}
	return w, gateway, vault
}

// standaloneVault is a fresh KV mount of the critical Vault for a standalone
// world's merchant configuration: its merchants then declare CREDITS.
func standaloneVault(t *testing.T) *vaulttest.Vault {
	t.Helper()
	addr, token := os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"), os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN")
	require.NotEmpty(t, addr, "critical configuration cases require real Vault")
	t.Setenv(vaulttest.AddrEnv, addr)
	t.Setenv(vaulttest.TokenEnv, token)
	return vaulttest.New(t)
}

// serverCall runs fixture command op, one server.Server method for merchant
// slug, decoding its result into out. A refusal answers its code and
// status; any other failure fails t.
func (w *standaloneWorld) serverCall(t *testing.T, op, slug, id string, body, out any) (billing.ErrorCode, int) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"Op": op, "Merchant": w.Merchants[slug].ID.String(), "ID": id, "Body": body})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, w.ControlURL, bytes.NewReader(data))
	require.NoError(t, err)
	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	require.NoError(t, err)
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	var envelope struct {
		Result json.RawMessage
		Error  string
		Code   billing.ErrorCode
		Status int
	}
	require.NoError(t, json.Unmarshal(raw, &envelope), string(raw))
	if envelope.Error != "" {
		require.NotEmpty(t, envelope.Code, "%s failed without a refusal: %s", op, envelope.Error)
		return envelope.Code, envelope.Status
	}
	if out != nil {
		require.NoError(t, json.Unmarshal(envelope.Result, out), string(envelope.Result))
	}
	return "", 0
}

// walletCall is the fixture's wallet command arguments.
type walletCall struct {
	Customer billing.CustomerID
	IDs      []billing.PaymentMethodID
	ID       billing.PaymentMethodID
	Invoker  *auth.Invoker
	Invoice  billing.InvoiceID
	Key      string
}

// serverPSP arms an NMI PSP on slug through the server and turns its new
// payments on.
func serverPSP(t *testing.T, w *standaloneWorld, slug, key string) billing.PSP {
	t.Helper()
	var created, on billing.PSP
	code, _ := w.serverCall(t, "server-create-psp", slug, "", nmiAccount(key, "critical-gateway-"+key), &created)
	require.Empty(t, code)
	code, _ = w.serverCall(t, "server-update-psp", slug, created.ID.String(), billing.UpdatePSPParams{ExpectedRevision: &created.Revision, TakesNewPayments: ptr(true)}, &on)
	require.Empty(t, code)
	return on
}

func newGatedNMIConfigWorld(t *testing.T, gate **vaultGate) *authorityWorld {
	t.Helper()
	gateway := nmimock.New(nmimock.Options{})
	t.Cleanup(gateway.Close)
	target, err := url.Parse(gateway.URL())
	require.NoError(t, err)
	wire := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(wire.CloseIdleConnections)
	a, _ := newPSPWorld(t, func(w *world) {
		w.deps.NMITransport = loopbackWire{target: target, wire: wire}
		*gate = gateVault(t, w)
	})
	return a
}

func TestServerOperations(t *testing.T) {
	t.Run("OR-J32-S21/a-hosted-product-arms-lists-changes-and-archives-psps-through-the-server", func(t *testing.T) {
		w, _, vault := newServerOpsWorld(t)
		alpha := w.Merchants["alpha"]

		var created billing.PSP
		code, _ := w.serverCall(t, "server-create-psp", "alpha", "", nmiAccount("primary", "critical-gateway-primary"), &created)
		require.Empty(t, code)
		require.Equal(t, "primary", created.Key)
		require.Equal(t, billing.RailNMI, created.Rail)
		require.True(t, created.Armed, "the route's view: its credentials resolve")
		require.Equal(t, billing.PSPStatusActive, created.Status)
		require.False(t, created.TakesNewPayments, "a created PSP starts off")
		raw, err := json.Marshal(created)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "critical-nmi-key-primary", "credentials are write-only")
		var doc map[string]any
		require.NotZero(t, vault.Get(t, "openrails/merchants/"+alpha.ID.String()+"/psps/primary", &doc), "the PSP is a Vault document")

		var on billing.PSP
		code, _ = w.serverCall(t, "server-update-psp", "alpha", created.ID.String(), billing.UpdatePSPParams{ExpectedRevision: &created.Revision, TakesNewPayments: ptr(true)}, &on)
		require.Empty(t, code)
		require.True(t, on.TakesNewPayments)
		require.Greater(t, on.Revision, created.Revision)
		code, status := w.serverCall(t, "server-update-psp", "alpha", created.ID.String(), billing.UpdatePSPParams{ExpectedRevision: &created.Revision, TakesNewPayments: ptr(false)}, nil)
		require.Equal(t, billing.CodeRevisionMismatch, code, "an edit naming a revision the PSP moved past is refused")
		require.Equal(t, http.StatusConflict, status)

		var listed billing.ListPage[billing.PSP]
		code, _ = w.serverCall(t, "server-list-psps", "alpha", "", billing.PSPListParams{}, &listed)
		require.Empty(t, code)
		require.Len(t, listed.Items, 1)
		require.Equal(t, billing.ConfigurationApplied, on.ApplicationStatus)
		on.ApplicationStatus = ""
		same(t, on, listed.Items[0])
		overHTTP, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), w.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		same(t, *overHTTP, listed, "the server answers the route's view")

		// Another merchant's call never reaches alpha's PSP.
		code, status = w.serverCall(t, "server-update-psp", "beta", created.ID.String(), billing.UpdatePSPParams{TakesNewPayments: ptr(false)}, nil)
		require.Equal(t, billing.CodeResourceNotFound, code)
		require.Equal(t, http.StatusNotFound, status)
		var foreign billing.ListPage[billing.PSP]
		code, _ = w.serverCall(t, "server-list-psps", "beta", "", billing.PSPListParams{IDs: []billing.PSPID{created.ID}}, &foreign)
		require.Empty(t, code)
		require.Empty(t, foreign.Items)

		code, status = w.serverCall(t, "server-update-psp", "alpha", created.ID.String(), billing.UpdatePSPParams{Archived: ptr(true)}, nil)
		require.Equal(t, billing.CodePSPLastActive, code, "the rail's last active PSP archives only with allow_last")
		require.Equal(t, http.StatusConflict, status)
		var archived billing.PSP
		code, _ = w.serverCall(t, "server-update-psp", "alpha", created.ID.String(), billing.UpdatePSPParams{Archived: ptr(true), AllowLast: true}, &archived)
		require.Empty(t, code)
		require.True(t, archived.Archived)
		require.Equal(t, billing.PSPStatusArchived, archived.Status)
		read, err := invoke[*billing.PSP](t.Context(), w.alpha, "GetPSP", created.ID)
		require.NoError(t, err)
		require.Equal(t, billing.ConfigurationApplied, archived.ApplicationStatus)
		archived.ApplicationStatus = ""
		same(t, archived, *read)

		var edits int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "destructive_actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND kind = 'configuration_change' AND actor_issuer = 'openrails:host' AND actor_id = 'host' AND state = 'succeeded'", alpha.ID.UUID()).Scan(&edits))
		require.GreaterOrEqual(t, edits, 3, "each configuration edit is admitted and recorded as the host's")

		// A merchant that is not live is refused as its route refuses it.
		require.Empty(t, w.hostResult(t, map[string]any{"Op": "host-delete", "Merchant": w.Merchants["beta"].ID.String()}, nil))
		code, status = w.serverCall(t, "server-list-psps", "beta", "", billing.PSPListParams{}, nil)
		require.Equal(t, billing.CodeMerchantUnresolved, code)
		require.Equal(t, http.StatusForbidden, status)

		t.Run("concurrent archives on one rail", func(t *testing.T) {
			var gate *vaultGate
			a := newGatedNMIConfigWorld(t, &gate)
			first := takingPSP(t, a.alphaRemote, nmiAccount("first", "critical-gateway-first"))
			second := takingPSP(t, a.alphaRemote, nmiAccount("second", "critical-gateway-second"))
			parked := make(chan struct{})
			var park sync.Once
			gate.hold(func(r *http.Request) bool {
				if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/psps/first") {
					park.Do(func() { close(parked) })
					return true
				}
				return false
			})
			defer gate.release()
			spent := configurationActions(t, a)
			ctx := t.Context()
			type reply struct {
				code int
				raw  []byte
				err  error
			}
			archive := func(psp *billing.PSP, out chan<- reply) {
				status, raw, err := a.do(ctx, http.MethodPatch, "/v1/psps/"+psp.ID.String(), a.alphaKey.Secret,
					billing.UpdatePSPParams{ExpectedRevision: &psp.Revision, Archived: ptr(true)})
				out <- reply{status, raw, err}
			}
			firstReply, secondReply := make(chan reply, 1), make(chan reply, 1)
			go archive(first, firstReply)
			select {
			case <-parked:
			case <-time.After(5 * time.Second):
				t.Fatal("first archive did not reach Vault")
			}
			go archive(second, secondReply)
			// Wait for the second request to either queue on the archive lock or
			// pass the old rail check and start its admission.
			eventually(t, func() bool {
				var waiting bool
				err := a.pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND objid = (hashtextextended($1,0) & 4294967295)::oid)",
					"openrails:PSP-archive:"+a.schema+":"+a.alpha.MerchantID().String()).Scan(&waiting)
				require.NoError(t, err)
				return waiting || len(configurationActions(t, a)) == len(spent)+2
			}, 5*time.Second, 10*time.Millisecond)
			gate.release()
			one, two := <-firstReply, <-secondReply
			require.NoError(t, one.err)
			require.NoError(t, two.err)
			require.Equal(t, http.StatusOK, one.code, string(one.raw))
			require.Equal(t, http.StatusConflict, two.code, string(two.raw))
			require.Contains(t, string(two.raw), `"code":"psp_last_active"`)
			page, err := invoke[*billing.ListPage[billing.PSP]](ctx, a.alphaRemote, "ListPSPs", billing.PSPListParams{})
			require.NoError(t, err)
			require.Len(t, page.Items, 2)
			for _, psp := range page.Items {
				require.Equal(t, psp.ID == first.ID, psp.Archived)
			}
		})
	})

	t.Run("OR-J32-S24/a-merchant-whose-first-request-applies-its-catalog-loads-its-configuration-first", func(t *testing.T) {
		w, _, vault := newServerOpsWorld(t)
		// The host provisions a merchant and another process writes its
		// document: the server has never loaded its configuration.
		m := hostProvision(t, w, "first-apply")
		vault.Put(t, "openrails/merchants/"+m.MerchantID.String()+"/merchant", map[string]any{
			"display_name":  "First Apply",
			"pricing_units": []any{map[string]any{"code": "CREDITS", "name": "Credits", "scale": 2}},
		})
		var key iam.APIKeyCreated
		w.command(t, map[string]any{"Op": "host-key", "Merchant": m.MerchantID}, &key)

		// The first load makes the merchant's declared unit available to the
		// catalog apply.
		document := json.RawMessage(`{"schema_version":1,"products":{"pack":{"display_name":"Pack","credit_grant":{"amount":"10 CREDITS"},"prices":{"once":{"kind":"fixed","fixed":{"amount":"5 USD"}}}}}}`)
		status, raw := w.request(t, http.MethodPost, "/v1/catalog/apply", key.Secret, document)
		require.Equal(t, http.StatusOK, status, string(raw))
		var receipt billing.CatalogApplicationReceipt
		require.NoError(t, json.Unmarshal(raw, &receipt))
		require.Len(t, receipt.Changes, 2, "the product and its price")
	})

	t.Run("OR-J32-S22/a-hosted-products-wallet-reads-and-removes-a-customers-cards-and-reads-its-invoice-receipt", func(t *testing.T) {
		w, gateway, _ := newServerOpsWorld(t)
		alpha := w.Merchants["alpha"]
		psp := serverPSP(t, w, "alpha", "primary")
		customer := alpha.CustomerID
		_, err := w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{})
		require.NoError(t, err)

		// The customer pays an invoice with a pay key.
		price := hostProduct(t, w.alpha, "wallet-pass")
		invoice, err := w.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: price.ID}}}, openrails.WithIdempotencyKey("wallet-invoice"))
		require.NoError(t, err)
		pay, err := json.Marshal(billing.PayParams{ExpectedTotal: decUSD(10_000_000), Reusable: ptr(true),
			Payment: billing.PaymentParams{Token: gateway.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")}})
		require.NoError(t, err)
		status, _, body := w.exchange(t, http.MethodPost, "/__mapped/alpha/me/invoices/"+invoice.ID.String()+"/pay", w.AliceToken, pay,
			map[string]string{"Content-Type": "application/json", "Idempotency-Key": "wallet-pay"})
		require.Equal(t, http.StatusOK, status, string(body))

		var receipt billing.PaymentIntent
		code, _ := w.serverCall(t, "wallet-receipt", "alpha", "", walletCall{Invoice: invoice.ID, Key: "wallet-pay"}, &receipt)
		require.Empty(t, code)
		require.Equal(t, billing.PaymentIntentSucceeded, receipt.Status)
		require.NotNil(t, receipt.InvoiceID)
		require.Equal(t, invoice.ID, *receipt.InvoiceID)
		require.Equal(t, customer, receipt.CustomerID)
		require.Equal(t, psp.ID, receipt.PSPID)
		require.Equal(t, decUSD(10_000_000), receipt.Amount)
		require.NotNil(t, receipt.PaymentID)
		readCustomer, err := w.alpha.Customers().Get(t.Context(), customer)
		require.NoError(t, err)
		require.Len(t, readCustomer.PaymentSummaries, 1)
		require.Equal(t, catalog.Currency("USD"), readCustomer.PaymentSummaries[0].Currency)
		require.Equal(t, decUSD(10_000_000), readCustomer.PaymentSummaries[0].NetPaidAmount)
		require.NotNil(t, readCustomer.PaymentSummaries[0].FirstPaidAt)
		overHTTP, err := invoke[*billing.PaymentIntent](t.Context(), w.alpha, "GetInvoicePaymentIntent", invoice.ID, billing.GetPaymentIntentParams{IdempotencyKey: "wallet-pay"})
		require.NoError(t, err)
		require.Equal(t, *overHTTP, receipt, "the server answers the route's receipt")
		code, status = w.serverCall(t, "wallet-receipt", "alpha", "", walletCall{Invoice: invoice.ID, Key: "another-pay"}, nil)
		require.Equal(t, billing.CodeResourceNotFound, code, "another key made no collection")
		require.Equal(t, http.StatusNotFound, status)
		code, _ = w.serverCall(t, "wallet-receipt", "beta", "", walletCall{Invoice: invoice.ID, Key: "wallet-pay"}, nil)
		require.Equal(t, billing.CodeResourceNotFound, code, "another merchant's invoice is not found")

		// The customer keeps two cards.
		var cards []billing.PaymentMethodID
		for _, last4 := range []string{"4111", "1881"} {
			save, err := json.Marshal(billing.CreatePaymentMethodParams{PSPID: psp.ID, Token: gateway.Tokenize(nmimock.Card{Brand: "visa", Last4: last4, Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
			require.NoError(t, err)
			status, _, body := w.exchange(t, http.MethodPost, "/__mapped/alpha/me/payment-methods", w.AliceToken, save, map[string]string{"Content-Type": "application/json"})
			require.Equal(t, http.StatusCreated, status, string(body))
			var saved billing.PaymentMethod
			require.NoError(t, json.Unmarshal(body, &saved))
			cards = append(cards, saved.ID)
		}
		unknown := billing.PaymentMethodID(uuid.New())
		var methods []billing.PaymentMethod
		code, _ = w.serverCall(t, "wallet-methods", "alpha", "", walletCall{Customer: customer, IDs: append([]billing.PaymentMethodID{unknown}, cards...)}, &methods)
		require.Empty(t, code)
		require.Len(t, methods, 2, "the customer's cards among the ids")
		require.ElementsMatch(t, cards, []billing.PaymentMethodID{methods[0].ID, methods[1].ID})
		for _, m := range methods {
			require.Equal(t, customer, m.CustomerID)
			require.Equal(t, billing.PaymentMethodActive, m.Status)
		}
		listed, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), w.alpha, "ListPaymentMethods", customer, billing.PaymentMethodListParams{IDs: append([]billing.PaymentMethodID{unknown}, cards...)})
		require.NoError(t, err)
		same(t, listed.Items, methods, "the server answers the route's view")
		stranger := billing.CustomerID(uuid.New())
		for _, other := range []struct {
			slug     string
			customer billing.CustomerID
		}{{"alpha", stranger}, {"beta", w.Merchants["beta"].CustomerID}} {
			var none []billing.PaymentMethod
			code, _ = w.serverCall(t, "wallet-methods", other.slug, "", walletCall{Customer: other.customer, IDs: cards}, &none)
			require.Empty(t, code)
			require.Empty(t, none, "%s's %s holds none of them", other.slug, other.customer)
		}

		// Removal: another customer's is not found; the host's own, then a
		// person's, each recorded as its actor's.
		code, status = w.serverCall(t, "wallet-remove", "alpha", "", walletCall{Customer: stranger, ID: cards[0]}, nil)
		require.Equal(t, billing.CodeResourceNotFound, code)
		require.Equal(t, http.StatusNotFound, status)
		code, _ = w.serverCall(t, "wallet-remove", "alpha", "", walletCall{Customer: customer, ID: cards[0]}, nil)
		require.Empty(t, code)
		person := auth.Invoker{Issuer: "https://alpha.critical.invalid", ID: "support-agent"}
		code, _ = w.serverCall(t, "wallet-remove", "alpha", "", walletCall{Customer: customer, ID: cards[1], Invoker: &person}, nil)
		require.Empty(t, code)
		code, _ = w.serverCall(t, "wallet-remove", "alpha", "", walletCall{Customer: customer, ID: cards[0]}, nil)
		require.Empty(t, code, "a retry answers the confirmed removal")
		code, _ = w.serverCall(t, "wallet-methods", "alpha", "", walletCall{Customer: customer, IDs: cards}, &methods)
		require.Empty(t, code)
		require.Len(t, methods, 2)
		for _, m := range methods {
			require.Equal(t, billing.PaymentMethodRemoved, m.Status)
		}
		rows, err := w.pool.Query(t.Context(), "SELECT DISTINCT actor_issuer, actor_id FROM "+pgx.Identifier{w.schema, "destructive_actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND kind = 'delete_payment_method'", alpha.ID.UUID())
		require.NoError(t, err)
		actors, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (auth.Invoker, error) {
			var a auth.Invoker
			return a, row.Scan(&a.Issuer, &a.ID)
		})
		require.NoError(t, err)
		require.ElementsMatch(t, []auth.Invoker{{Issuer: "openrails:host", ID: "host"}, person}, actors, "a person's removal is theirs, the host's its own")
	})
}
