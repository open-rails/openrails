//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	openrailsfiber "github.com/open-rails/openrails/adapters/fiber"
	openrailsgin "github.com/open-rails/openrails/adapters/gin"
	openrailshttp "github.com/open-rails/openrails/adapters/http"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"
)

func TestPublicLifecycle(t *testing.T) {
	t.Run("OR-J38-S95/customer-cancel-preserves-usage-and-merchant-invoices", func(t *testing.T) {
		a, customer, usage := openUsageInvoice(t)
		_, price := publicSale(t, a, "merchant-cancel", 5_000_000, nil)
		created, err := a.alphaRemote.Invoices().Create(t.Context(), "merchant-cancel", billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: price.ID}}})
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOriginMerchant, created.Origin)
		for _, id := range []billing.InvoiceID{usage, created.ID} {
			status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+id.String()+"/cancel", a.aliceToken, nil)
			require.Contains(t, []int{http.StatusNotFound, http.StatusMethodNotAllowed}, status, string(raw))
			invoice, err := a.alphaRemote.Invoices().Get(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, billing.InvoiceOpen, invoice.Status)
		}
		billed, err := a.alphaRemote.Invoices().Get(t.Context(), usage)
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"metered:compute": 30_000_000}, usageLines(billed), "the usage invoice still bills its owed")
		owedIsReceivable(t, a, customer, billed.Total)
		voided, err := invoke[*billing.Invoice](t.Context(), a.alphaRemote, "VoidInvoice", created.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceVoid, voided.Status)
	})

	t.Run("OR-J04-S02/cached-catalog-and-credentials-remain-merchant-bound", func(t *testing.T) {
		a := newAuthorityWorld(t)
		alpha, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "shared-key", DisplayName: "Alpha original"})
		require.NoError(t, err)
		beta, err := invoke[*billing.Product](t.Context(), a.beta, "CreateProduct", billing.CreateProductParams{Key: "shared-key", DisplayName: "Beta private"})
		require.NoError(t, err)
		remote, err := openrails.NewRemote(a.server.URL, openrails.RemoteOptions{Credentials: map[billing.MerchantID]openrails.RemoteCredential{a.alpha.MerchantID(): {APIKey: a.alphaKey.Secret}, a.beta.MerchantID(): {APIKey: a.betaKey.Secret}}})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, remote.Close(context.Background())) })
		left, err := remote.Merchant(a.alpha.MerchantID())
		require.NoError(t, err)
		right, err := remote.Merchant(a.beta.MerchantID())
		require.NoError(t, err)
		for _, sample := range []struct {
			client *openrails.Client
			id     billing.ProductID
			name   string
		}{{left, alpha.ID, "Alpha original"}, {right, beta.ID, "Beta private"}, {left, alpha.ID, "Alpha original"}} {
			page, err := invoke[*billing.ListPage[billing.Product]](t.Context(), sample.client, "ListProducts", billing.ProductListParams{Keys: []string{"shared-key"}})
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			require.Equal(t, sample.id, page.Items[0].ID)
			require.Equal(t, sample.name, page.Items[0].DisplayName)
		}
		_, err = invoke[*billing.Product](t.Context(), right, "GetProduct", alpha.ID)
		require.ErrorIs(t, err, billing.ErrNotFound)
		_, err = invoke[*billing.Product](t.Context(), left, "UpdateProduct", alpha.ID, billing.UpdateProductParams{DisplayName: catalog.Value("Alpha changed")})
		require.NoError(t, err)
		fresh, err := invoke[*billing.Product](t.Context(), left, "GetProduct", alpha.ID)
		require.NoError(t, err)
		require.Equal(t, "Alpha changed", fresh.DisplayName, "own mutation invalidates the old cached answer")
		unchanged, err := invoke[*billing.Product](t.Context(), right, "GetProduct", beta.ID)
		require.NoError(t, err)
		require.Equal(t, "Beta private", unchanged.DisplayName)
		wrong := a.remote(t, a.alpha.MerchantID(), a.betaKey.Secret)
		_, err = invoke[*billing.Product](t.Context(), wrong, "GetProduct", beta.ID)
		var mismatch *openrails.BoundMerchantError
		require.ErrorAs(t, err, &mismatch)
		require.NoError(t, remote.Close(t.Context()))
		stillUsable, err := invoke[*billing.Product](t.Context(), left, "GetProduct", alpha.ID)
		require.NoError(t, err, "Remote.Close releases its cache work but does not close the server's engine")
		require.Equal(t, alpha.ID, stillUsable.ID)
	})
	t.Run("OR-J04-S05/close-preserves-borrowed-pool-and-worker-fleet", func(t *testing.T) {
		a := newAuthorityWorld(t)
		w := a.world
		_, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "before-network-close", DisplayName: "Mounted authority control"})
		require.NoError(t, err)
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "durable-before-close", DisplayName: "Durable"})
		require.NoError(t, err)
		_, err = invoke[*billing.Product](t.Context(), w.alpha, "GetProduct", product.ID)
		require.NoError(t, err)
		_, err = invoke[*billing.ListPage[billing.Product]](t.Context(), w.alpha, "ListProducts", billing.ProductListParams{Keys: []string{product.Key}})
		require.NoError(t, err)
		require.Error(t, w.engine.Ready(t.Context()))
		// The host's own jobs run on its own River, apart from OpenRails'.
		host, chores := hostRiver(t, w, w.schema+"_host")
		require.NoError(t, host.Start(context.Background()))
		ctx, cancel := context.WithCancel(context.Background())
		require.NoError(t, w.engine.Start(ctx))
		cancel()
		require.NoError(t, w.engine.Ready(t.Context()), "ending Start's context does not shut down the engine")
		require.NoError(t, w.engine.Close(t.Context()))
		require.NoError(t, w.pool.Ping(t.Context()))
		select {
		case <-host.Stopped():
			t.Fatal("closing OpenRails stopped its host's own River")
		default:
		}
		chore, err := host.Insert(t.Context(), hostChore{}, &river.InsertOpts{Queue: "host"})
		require.NoError(t, err)
		select {
		case id := <-chores.ran:
			require.Equal(t, chore.Job.ID, id, "the host's River still works its jobs")
		case <-time.After(20 * time.Second):
			t.Fatal("the host's River stopped working its jobs when OpenRails closed")
		}
		_, readErr := invoke[*billing.Product](t.Context(), w.alpha, "GetProduct", product.ID)
		_, writeErr := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "after-close", DisplayName: "Must not commit"})
		_, batchErr := invoke[*billing.ListPage[billing.Product]](t.Context(), w.alpha, "ListProducts", billing.ProductListParams{Keys: []string{product.Key}})
		_, uncachedErr := invoke[*billing.ListPage[billing.Invoice]](t.Context(), w.alpha, "ListInvoices", billing.InvoiceListParams{})
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		_, localErr := withTx(t, w.alpha, tx).Charges().Stop(t.Context(), "closed-owner", billing.StopRunningChargeParams{})
		require.NoError(t, tx.Rollback(t.Context()))
		status, raw := a.request(t, "POST", "/v1/catalog/products", a.alphaKey.Secret, billing.CreateProductParams{Key: "after-network-close", DisplayName: "Must not commit over mounted HTTP"})
		t.Logf("after Close: warm read=%v; write=%v; batched cache=%v; uncached read=%v; local transaction=%v", readErr, writeErr, batchErr, uncachedErr, localErr)
		require.ErrorIs(t, readErr, billing.ErrUnreachable, "closed handles cannot serve cached state")
		require.ErrorIs(t, writeErr, billing.ErrUnreachable, "closed handles cannot commit new mutations")
		require.ErrorIs(t, batchErr, billing.ErrUnreachable)
		require.ErrorIs(t, uncachedErr, billing.ErrUnreachable)
		require.ErrorIs(t, localErr, billing.ErrUnreachable)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		_, err = invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "after-remote-close", DisplayName: "Closed HTTP owner"})
		require.ErrorIs(t, err, billing.ErrUnreachable)
		reopened, err := openrails.New(t.Context(), w.cfg, w.deps)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, reopened.Close(context.Background())) })
		client, err := reopened.Merchant(w.alpha.MerchantID())
		require.NoError(t, err)
		kept, err := invoke[*billing.Product](t.Context(), client, "GetProduct", product.ID)
		require.NoError(t, err)
		require.Equal(t, "Durable", kept.DisplayName)
		require.Equal(t, product.ID, kept.ID)
		created, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: "reopened-owner", DisplayName: "Reopened"})
		require.NoError(t, err)
		require.NotEqual(t, product.ID, created.ID)
		absent, err := invoke[*billing.ListPage[billing.Product]](t.Context(), client, "ListProducts", billing.ProductListParams{Keys: []string{"after-close", "after-network-close", "after-remote-close"}})
		require.NoError(t, err)
		require.Empty(t, absent.Items, "the refused old handle created no durable row")
	})
	t.Run("OR-J04-S06/adapters-preserve-credential-and-encoded-path-boundaries", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		_, price := publicSale(t, a, "adapter-control", 9_990_000, nil)
		invoice, err := a.alpha.Invoices().Create(t.Context(), "adapter-owned-invoice", billing.CreateInvoiceParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Lines: []billing.LineParams{{PriceID: price.ID}}})
		require.NoError(t, err)
		selection := openrails.Routes{Prefix: "/billing", Auth: a.auth.Authenticator()}
		missing := selection
		missing.Auth = nil
		bad := selection
		bad.Prefix = "/billing/../escape"
		for _, name := range []string{"http", "gin", "fiber"} {
			t.Run(name, func(t *testing.T) {
				var request func(*http.Request) (*http.Response, error)
				switch name {
				case "http":
					require.Error(t, openrailshttp.Mount(http.NewServeMux(), a.engine, missing))
					require.Error(t, openrailshttp.Mount(http.NewServeMux(), a.engine, bad))
					mux := http.NewServeMux()
					require.NoError(t, openrailshttp.Mount(mux, a.engine, selection))
					server := httptest.NewServer(mux)
					t.Cleanup(server.Close)
					request = func(r *http.Request) (*http.Response, error) {
						r.URL.Scheme = "http"
						r.URL.Host = strings.TrimPrefix(server.URL, "http://")
						return server.Client().Do(r)
					}
				case "gin":
					require.Error(t, openrailsgin.Mount(gin.New(), a.engine, missing))
					require.Error(t, openrailsgin.Mount(gin.New(), a.engine, bad))
					app := gin.New()
					require.NoError(t, openrailsgin.Mount(app, a.engine, selection))
					server := httptest.NewServer(app)
					t.Cleanup(server.Close)
					request = func(r *http.Request) (*http.Response, error) {
						r.URL.Scheme = "http"
						r.URL.Host = strings.TrimPrefix(server.URL, "http://")
						return server.Client().Do(r)
					}
				case "fiber":
					require.Error(t, openrailsfiber.Mount(fiber.New(), a.engine, missing))
					require.Error(t, openrailsfiber.Mount(fiber.New(), a.engine, bad))
					app := fiber.New(fiber.Config{CaseSensitive: true, StrictRouting: true})
					require.NoError(t, openrailsfiber.Mount(app, a.engine, selection))
					t.Cleanup(func() { require.NoError(t, app.Shutdown()) })
					request = func(r *http.Request) (*http.Response, error) {
						return app.Test(r, fiber.TestConfig{Timeout: 10 * time.Second})
					}
				}
				for _, sample := range []struct {
					path, token string
					status      int
				}{
					{"/billing/v1/me", a.aliceToken, 200},
					{"/billing/v1/me", "", 401},
					{"/billing/v1/me", "invalid-credential", 401},
					{"/billing/v1/me/invoices/" + invoice.ID.String(), a.aliceToken, 200},
					{"/billing/v1/me/invoices/" + strings.Replace(invoice.ID.String(), "in_", "%69n_", 1), a.aliceToken, 200},
					{"/billing/v1/me/invoices/" + invoice.ID.String() + "%2Fextra", a.aliceToken, 404},
					{"/billing/v1/me/invoices/" + invoice.ID.String(), a.bobToken, 404},
				} {
					r, err := http.NewRequestWithContext(t.Context(), "GET", "http://critical.invalid"+sample.path, nil)
					require.NoError(t, err)
					if sample.token != "" {
						present(t, a.auth, r, sample.token)
					}
					response, err := request(r)
					require.NoError(t, err)
					raw, err := io.ReadAll(response.Body)
					require.NoError(t, err)
					require.NoError(t, response.Body.Close())
					require.Equal(t, sample.status, response.StatusCode, sample.path+": "+string(raw))
					if sample.status == 200 {
						var body struct {
							ID string `json:"id"`
						}
						require.NoError(t, json.Unmarshal(raw, &body))
						if strings.HasSuffix(sample.path, "/me") {
							require.Equal(t, a.alice.ID, body.ID)
						} else {
							require.Equal(t, invoice.ID.String(), body.ID)
						}
					}
				}
			})
		}
	})
}
