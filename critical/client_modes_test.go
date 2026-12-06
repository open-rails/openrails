//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/helpers/eventlog"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/stripemock"
)

// The Go client's operations run in process (Engine.Merchant), calling the
// service their handler calls, and over HTTP (NewRemote against the same
// engine). Each answers alike in both.

type clientMode struct {
	name string
	c    *openrails.Client
}

func clientModes(a *authorityWorld) []clientMode {
	return []clientMode{{"embedded", a.alpha}, {"remote", a.alphaRemote}}
}

// masked is v as its JSON with what two fresh objects differ in masked:
// ids, instants, references, request ids and revisions (the modes write one
// after the other), and a grant's granted_by, its subject: the host in
// process, the credential's subject over HTTP.
func masked(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	var out any
	require.NoError(t, json.Unmarshal(raw, &out))
	var mask func(any) any
	mask = func(v any) any {
		switch v := v.(type) {
		case map[string]any:
			for k, e := range v {
				if k == "id" || k == "number" || k == "reference" || k == "granted_by" || k == "request_id" || k == "key" || strings.HasSuffix(k, "_id") || strings.HasSuffix(k, "_at") || strings.HasSuffix(k, "_key") || k == "revision" || strings.HasSuffix(k, "_revision") {
					v[k] = "*"
					continue
				}
				v[k] = mask(e)
			}
		case []any:
			for i := range v {
				v[i] = mask(v[i])
			}
		}
		return v
	}
	return mask(out)
}

// collect is every item of a list.
func collect[T any](t *testing.T, seq iter.Seq2[T, error]) []T {
	t.Helper()
	var out []T
	for item, err := range seq {
		require.NoError(t, err)
		out = append(out, item)
	}
	return out
}

// alike runs op in each mode and requires the same answer, masked when the
// modes made fresh objects.
func alike(t *testing.T, a *authorityWorld, mask bool, op func(m clientMode) (any, error)) {
	t.Helper()
	var answers []any
	for _, m := range clientModes(a) {
		out, err := op(m)
		require.NoError(t, err, m.name)
		if mask {
			answers = append(answers, masked(t, out))
		} else {
			raw, err := json.Marshal(out)
			require.NoError(t, err)
			answers = append(answers, string(raw))
		}
	}
	require.Equal(t, answers[0], answers[1], "in process and over HTTP")
}

// refusedAlike runs op in each mode and requires the same refusal.
func refusedAlike(t *testing.T, a *authorityWorld, code billing.ErrorCode, op func(c *openrails.Client) error) {
	t.Helper()
	var got []billing.StatusError
	for _, m := range clientModes(a) {
		failure := requireCode(t, op(m.c), code)
		got = append(got, billing.StatusError{Status: failure.Status, ErrorDetails: billing.ErrorDetails{Type: failure.Type, Code: failure.Code, Param: failure.Param, Message: failure.Message}})
	}
	same(t, got[0], got[1], "in process and over HTTP")
}

// modesCatalog is a monthly plan granting "modes", a credit pack, and a
// vote allowance no price prices.
const modesCatalog = `schema_version: 1
meters:
  mode-votes: {event_type: mode-vote, aggregation: count}
allowances:
  mode-votes-weekly: {meter: mode-votes, amount: "3", usage_period: {interval: "1 week"}}
products:
  modes-plan:
    display_name: Plan
    entitlements: [modes]
    prices:
      monthly: {kind: fixed, currency: USD, fixed: {amount: 10 USD, billing_interval_months: 1}}
      yearly: {kind: fixed, currency: USD, fixed: {amount: 100 USD, billing_interval_months: 12}}
      legacy-embedded: {kind: fixed, currency: USD, fixed: {amount: 9 USD, billing_interval_months: 1}}
      legacy-remote: {kind: fixed, currency: USD, fixed: {amount: 9 USD, billing_interval_months: 1}}
  modes-extra:
    display_name: Extra
    entitlements: [extra]
    prices:
      monthly-extra: {kind: fixed, currency: USD, fixed: {amount: 10 USD, billing_interval_months: 1}}
  modes-pack:
    display_name: Pack
    ownership: consumable
    credit_grant: {amount: 5 CREDITS, expires_after_days: 30}
    prices:
      once: {kind: fixed, currency: USD, fixed: {amount: 5 USD}}
`

type modesWorld struct {
	*creditShop
	monthly, yearly, pack, extra billing.PriceID
	legacy                       map[string]billing.PriceID
	product                      billing.ProductID
}

func newModesWorld(t *testing.T) *modesWorld {
	t.Helper()
	// Credits are the merchant's own unit, which every world declares.
	s := newCreditShop(t)
	catalogFromFile(t, s.a.world)
	doc, err := catalog.ParseApplicationYAML([]byte(modesCatalog))
	require.NoError(t, err)
	_, err = s.a.alpha.Catalog().Apply(t.Context(), doc)
	require.NoError(t, err)
	m := &modesWorld{creditShop: s, legacy: map[string]billing.PriceID{}}
	for _, p := range collect(t, s.a.alpha.Catalog().ListProducts(t.Context(), billing.ProductListParams{Keys: []string{"modes-plan", "modes-extra", "modes-pack"}})) {
		for _, price := range p.Prices {
			switch price.Key {
			case "monthly":
				m.monthly, m.product = price.ID, p.ID
			case "yearly":
				m.yearly = price.ID
			case "once":
				m.pack = price.ID
			case "monthly-extra":
				m.extra = price.ID
			case "legacy-embedded", "legacy-remote":
				m.legacy[strings.TrimPrefix(price.Key, "legacy-")] = price.ID
			}
		}
	}
	require.False(t, m.monthly.IsZero() || m.yearly.IsZero() || m.pack.IsZero())
	return m
}

// subscribe buys the monthly plan for alice by card: her subscription.
func (m *modesWorld) subscribe(t *testing.T, key string) billing.SubscriptionID {
	t.Helper()
	return m.subscribeTo(t, key, m.monthly)
}

// subscribeTo buys a monthly price for alice by card: its subscription.
func (m *modesWorld) subscribeTo(t *testing.T, key string, price billing.PriceID) billing.SubscriptionID {
	t.Helper()
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: m.p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := m.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", m.a.aliceToken, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	require.Equal(t, billing.InvoicePaid, paidCheckoutInvoice(t, m.a, raw).Status)
	subs := collect(t, m.a.alpha.Subscriptions().List(t.Context(), billing.SubscriptionListParams{CustomerID: m.customer, PriceID: price}))
	require.NotEmpty(t, subs)
	return subs[0].ID
}

func TestClientModes(t *testing.T) {
	t.Run("OR-J63-S01/each-operation-answers-alike-in-process-and-over-http", func(t *testing.T) {
		m := newModesWorld(t)
		a, ctx, customer := m.a, t.Context(), m.customer
		payment, _ := m.buy(t, m.pack, 5_000_000, "modes-pack")
		sub := m.subscribe(t, "modes-plan")

		// Catalog: each mode adds a product to the file.
		added := map[string]catalog.ApplyProduct{}
		alike(t, a, true, func(md clientMode) (any, error) {
			doc, err := catalog.ParseApplicationYAML([]byte(modesCatalog))
			require.NoError(t, err)
			added["modes-"+md.name] = catalog.ApplyProduct{DisplayName: catalog.Value("Mode " + md.name)}
			maps.Copy(doc.Products, added)
			return md.c.Catalog().Apply(ctx, doc)
		})
		alike(t, a, false, func(md clientMode) (any, error) {
			return collect(t, md.c.Catalog().ListProducts(ctx, billing.ProductListParams{Keys: []string{"modes-plan", "modes-pack"}})), nil
		})
		alike(t, a, false, func(md clientMode) (any, error) {
			return collect(t, md.c.Catalog().ListPrices(ctx, billing.PriceListParams{ProductID: m.product})), nil
		})
		alike(t, a, false, func(md clientMode) (any, error) {
			return md.c.Catalog().PreviewMigration(ctx, billing.CreatePriceMigrationParams{FromPriceID: m.monthly, ToPriceID: m.yearly})
		})
		alike(t, a, true, func(md clientMode) (any, error) {
			migration, err := md.c.Catalog().Migrate(ctx, billing.CreatePriceMigrationParams{FromPriceID: m.legacy[md.name], ToPriceID: m.yearly})
			if migration != nil {
				// Each mode migrates its own legacy price, which its warning
				// names: the file archives it.
				for i, warning := range migration.Warnings {
					migration.Warnings[i] = strings.ReplaceAll(warning, "legacy-"+md.name, "legacy-*")
				}
			}
			return migration, err
		})

		// Access. Alice holds the plan, so each comp queues after her paid month.
		comps := map[string]billing.EntitlementGrantID{}
		alike(t, a, true, func(md clientMode) (any, error) {
			out, err := md.c.Entitlements().Grant(ctx, []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: m.product, Hours: ptr(24), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("comp-"+md.name))
			if err == nil && len(out) == 1 {
				comps[md.name] = out[0].ID
			}
			return out, err
		})
		alike(t, a, false, func(md clientMode) (any, error) {
			return md.c.Entitlements().Check(ctx, billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"modes", "absent"}, Tenure: true})
		})
		alike(t, a, false, func(md clientMode) (any, error) {
			return collect(t, md.c.Entitlements().List(ctx, billing.EntitlementListParams{CustomerIDs: []billing.CustomerID{customer}})), nil
		})
		alike(t, a, false, func(md clientMode) (any, error) {
			return collect(t, md.c.Entitlements().ListGrants(ctx, billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{customer}, LiveOnly: true})), nil
		})
		require.Len(t, comps, 2, "one comp from each mode")
		alike(t, a, false, func(md clientMode) (any, error) {
			return collect(t, md.c.Entitlements().ListGrants(ctx, billing.EntitlementGrantListParams{IDs: []billing.EntitlementGrantID{comps["embedded"], comps["remote"]}})), nil
		})
		for _, md := range clientModes(a) {
			{
				_, err := md.c.Entitlements().Revoke(ctx, comps[md.name], billing.RevokeEntitlementGrantParams{Reason: "mode check"})
				require.NoError(t, err)
			}
		}

		// Customers.
		alike(t, a, false, func(md clientMode) (any, error) { return md.c.Customers().Get(ctx, customer) })
		alike(t, a, false, func(md clientMode) (any, error) {
			return md.c.Customers().Update(ctx, customer, billing.UpdateCustomerParams{})
		})
		alike(t, a, true, func(md clientMode) (any, error) {
			return md.c.Customers().Credit(ctx, []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1_000_000), Source: "critical", SourceID: "modes-" + md.name}})
		})
		alike(t, a, false, func(md clientMode) (any, error) {
			fresh := billing.CustomerID(uuid.New())
			if err := md.c.Customers().Ensure(ctx, []billing.CustomerID{fresh}); err != nil {
				return nil, err
			}
			read, err := md.c.Customers().Get(ctx, fresh)
			if err != nil {
				return nil, err
			}
			_, err = md.c.Customers().Delete(ctx, fresh)
			return masked(t, read), err
		})

		// Subscriptions.
		alike(t, a, false, func(md clientMode) (any, error) {
			return collect(t, md.c.Subscriptions().List(ctx, billing.SubscriptionListParams{CustomerID: customer})), nil
		})
		alike(t, a, false, func(md clientMode) (any, error) { return md.c.Subscriptions().Get(ctx, sub) })

		// Checkouts and invoices.
		lines := []billing.LineParams{{PriceID: m.pack}}
		alike(t, a, false, func(md clientMode) (any, error) {
			return md.c.Checkouts().Preview(ctx, billing.PreviewParams{CustomerID: customer, Lines: lines})
		})
		sessions := map[string]billing.CheckoutSessionID{}
		alike(t, a, true, func(md clientMode) (any, error) {
			out, err := md.c.Checkouts().Create(ctx, billing.CreateCheckoutSessionParams{CustomerID: customer, Lines: lines}, openrails.WithIdempotencyKey("checkout-"+md.name))
			if err == nil {
				sessions[md.name] = out.ID
			}
			return out, err
		})
		alike(t, a, false, func(md clientMode) (any, error) { return md.c.Checkouts().Get(ctx, sessions["embedded"]) })
		invoices := map[string]billing.InvoiceID{}
		alike(t, a, true, func(md clientMode) (any, error) {
			out, err := md.c.Invoices().Create(ctx, billing.CreateInvoiceParams{CustomerID: customer, Lines: lines}, openrails.WithIdempotencyKey("invoice-"+md.name))
			if err == nil {
				invoices[md.name] = out.ID
			}
			return out, err
		})
		alike(t, a, false, func(md clientMode) (any, error) { return md.c.Invoices().Get(ctx, invoices["remote"]) })

		// Payments.
		alike(t, a, false, func(md clientMode) (any, error) { return md.c.Payments().Get(ctx, payment) })
		alike(t, a, true, func(md clientMode) (any, error) {
			return md.c.Payments().Refund(ctx, payment, billing.RefundPaymentParams{Amount: decUSD(1_000_000), Reason: "mode check"}, openrails.WithIdempotencyKey("refund-"+md.name))
		})

		// Charges.
		alike(t, a, true, func(md clientMode) (any, error) {
			return md.c.UsageSessions().Start(ctx, billing.StartUsageSessionParams{Reference: "rent-" + md.name, CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(3600)})
		})
		alike(t, a, false, func(md clientMode) (any, error) { return md.c.UsageSessions().Get(ctx, "rent-embedded") })
		alike(t, a, false, func(md clientMode) (any, error) {
			return collect(t, md.c.UsageSessions().List(ctx, billing.UsageSessionListParams{CustomerID: customer})), nil
		})
		alike(t, a, true, func(md clientMode) (any, error) {
			return md.c.UsageSessions().Stop(ctx, "rent-"+md.name, billing.StopUsageSessionParams{})
		})

		// Merchant configuration and events.
		alike(t, a, false, func(md clientMode) (any, error) { return md.c.Uncached().Merchant().Get(ctx) })
		alike(t, a, false, func(md clientMode) (any, error) {
			return md.c.Merchant().Import(ctx, billing.DeclaredBilling{AsOf: a.clock.Now().Add(-time.Hour)})
		})
		alike(t, a, false, func(md clientMode) (any, error) {
			return md.c.Events().ListEvents(ctx, eventlog.Query{Limit: 1})
		})

		// Merchant configuration edits need Vault; each mode's edit is the
		// next revision.
		p, _ := newPSPWorld(t)
		for _, md := range clientModes(p) {
			before, err := md.c.Uncached().Merchant().Get(ctx)
			require.NoError(t, err, md.name)
			edited, err := md.c.Merchant().Update(ctx, billing.UpdateMerchantConfigurationParams{ExpectedRevision: &before.Revision, DisplayName: ptr("Alpha " + md.name)})
			require.NoError(t, err, md.name)
			require.Equal(t, before.Revision+1, edited.Revision, md.name)
			require.Equal(t, "Alpha "+md.name, edited.DisplayName, md.name)
		}

		// The subscription ends the same way in either mode: at once, since a
		// plan canceled at its period's end is still owned and is not bought
		// again.
		alike(t, a, true, func(md clientMode) (any, error) {
			if md.name == "remote" {
				sub = m.subscribe(t, "modes-plan-again")
			}
			return md.c.Subscriptions().Cancel(ctx, sub, billing.CancelSubscriptionParams{Reason: "mode check", RevokeAccess: true})
		})

		// A charged-back payment nests its chargeback, read alone and in a
		// list: an empty list is [] at every depth, in either mode.
		disputed, _ := m.buy(t, m.pack, 5_000_000, "modes-disputed")
		paid, err := a.alpha.Payments().Get(ctx, disputed)
		require.NoError(t, err)
		var charge, intent string
		for _, effect := range m.p.effects(t) {
			if effect.ID == paid.TransactionID || effect.Operation == paid.TransactionID {
				charge, intent = effect.ID, effect.Operation
			}
		}
		require.NotEmpty(t, charge, "the sale's Stripe charge")
		dispute := stripemock.Object{"id": "dp_modes", "object": "dispute", "amount": int64(500), "currency": "usd", "charge": charge, "payment_intent": intent,
			"status": "needs_response", "reason": "fraudulent", "created": a.clock.Now().Unix(),
			"payment_method_details": map[string]any{"type": "card", "card": map[string]any{"brand": "visa", "case_type": "chargeback", "network_reason_code": "10.4"}}}
		for _, notice := range [][2]string{{"evt_modes_created", "charge.dispute.created"}, {"evt_modes_withdrawn", "charge.dispute.funds_withdrawn"}} {
			body := stripeNotice(t, notice[0], notice[1], dispute)
			status, raw := callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
			require.Equal(t, http.StatusOK, status, raw)
		}
		read, err := a.alpha.Payments().Get(ctx, disputed)
		require.NoError(t, err)
		require.Len(t, read.Refunds, 1)
		require.Equal(t, billing.PaymentChargeback, read.Refunds[0].Kind)
		chargeback := read.Refunds[0].ID
		for _, md := range clientModes(a) {
			nested, err := md.c.Payments().Get(ctx, disputed)
			require.NoError(t, err)
			require.NotNil(t, nested.Refunds[0].Refunds, "%s: a nested reversal's refunds are []", md.name)
			require.Empty(t, nested.Refunds[0].Refunds)
		}
		alike(t, a, false, func(md clientMode) (any, error) { return md.c.Payments().Get(ctx, disputed) })
		alike(t, a, false, func(md clientMode) (any, error) { return md.c.Payments().Get(ctx, chargeback) })
		alike(t, a, false, func(md clientMode) (any, error) {
			return invoke[*billing.ListPage[billing.Payment]](ctx, md.c, "ListPayments", billing.PaymentListParams{IDs: []billing.PaymentID{disputed, chargeback}})
		})
	})

	t.Run("OR-J63-S02/each-operation-refuses-alike-in-process-and-over-http", func(t *testing.T) {
		m := newModesWorld(t)
		a, ctx, customer := m.a, t.Context(), m.customer
		unknown := billing.CustomerID(uuid.New())
		refusedAlike(t, a, billing.CodeInvalidRequestBody, func(c *openrails.Client) error {
			_, err := c.Catalog().Apply(ctx, &catalog.Application{})
			return err
		})
		refusedAlike(t, a, billing.CodeInvalidQuery, func(c *openrails.Client) error {
			return firstErr(c.Uncached().Catalog().ListProducts(ctx, billing.ProductListParams{PageRequest: billing.PageRequest{Limit: billing.MaxPageLimit + 1}}))
		})
		refusedAlike(t, a, billing.CodeInvalidParam, func(c *openrails.Client) error {
			return firstErr(c.Uncached().Catalog().ListPrices(ctx, billing.PriceListParams{Kind: "bogus"}))
		})
		refusedAlike(t, a, billing.CodeInvalidParam, func(c *openrails.Client) error {
			_, err := c.Entitlements().Check(ctx, billing.CheckEntitlementsParams{Entitlements: []string{"modes"}})
			return err
		})
		refusedAlike(t, a, billing.CodeInvalidParam, func(c *openrails.Client) error {
			_, err := c.Entitlements().Check(ctx, billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"modes"}, At: a.clock.Now().Add(time.Hour), Tenure: true})
			return err
		})
		refusedAlike(t, a, billing.CodeIdempotencyKeyRequired, func(c *openrails.Client) error {
			_, err := c.Entitlements().Grant(ctx, []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: m.product}})
			return err
		})
		refusedAlike(t, a, billing.CodeInvalidParam, func(c *openrails.Client) error {
			_, err := c.Entitlements().Revoke(ctx, billing.EntitlementGrantID(uuid.New()), billing.RevokeEntitlementGrantParams{})
			return err
		})
		refusedAlike(t, a, billing.CodeResourceNotFound, func(c *openrails.Client) error {
			_, err := c.Entitlements().Revoke(ctx, billing.EntitlementGrantID(uuid.New()), billing.RevokeEntitlementGrantParams{Reason: "none"})
			return err
		})
		refusedAlike(t, a, billing.CodeResourceNotFound, func(c *openrails.Client) error {
			_, err := c.Customers().Get(ctx, unknown)
			return err
		})
		refusedAlike(t, a, billing.CodeInvalidParam, func(c *openrails.Client) error {
			return c.Customers().Ensure(ctx, nil)
		})
		refusedAlike(t, a, billing.CodeInvalidParam, func(c *openrails.Client) error {
			_, err := c.Customers().Credit(ctx, nil)
			return err
		})
		refusedAlike(t, a, billing.CodeResourceNotFound, func(c *openrails.Client) error {
			_, err := c.Subscriptions().Get(ctx, billing.SubscriptionID(uuid.New()))
			return err
		})
		refusedAlike(t, a, billing.CodeIdempotencyKeyRequired, func(c *openrails.Client) error {
			_, err := c.Checkouts().Create(ctx, billing.CreateCheckoutSessionParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: m.pack}}})
			return err
		})
		refusedAlike(t, a, billing.CodeInvalidParam, func(c *openrails.Client) error {
			_, err := c.Checkouts().Create(ctx, billing.CreateCheckoutSessionParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: m.pack}}}, openrails.WithIdempotencyKey("4242424242424242"))
			return err
		})
		refusedAlike(t, a, billing.CodeResourceNotFound, func(c *openrails.Client) error {
			_, err := c.Checkouts().Get(ctx, billing.CheckoutSessionID(uuid.New()))
			return err
		})
		refusedAlike(t, a, billing.CodeIdempotencyKeyRequired, func(c *openrails.Client) error {
			_, err := c.Invoices().Create(ctx, billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: m.pack}}}, openrails.WithIdempotencyKey(" "))
			return err
		})
		refusedAlike(t, a, billing.CodeResourceNotFound, func(c *openrails.Client) error {
			_, err := c.Invoices().Get(ctx, billing.InvoiceID(uuid.New()))
			return err
		})
		refusedAlike(t, a, billing.CodeResourceNotFound, func(c *openrails.Client) error {
			_, err := c.Payments().Get(ctx, billing.PaymentID(uuid.New()))
			return err
		})
		refusedAlike(t, a, billing.CodeInvalidParam, func(c *openrails.Client) error {
			_, err := c.Payments().Refund(ctx, billing.PaymentID(uuid.New()), billing.RefundPaymentParams{Full: true, Amount: catalog.Decimal("1")}, openrails.WithIdempotencyKey("both"))
			return err
		})
		refusedAlike(t, a, billing.CodeIdempotencyKeyRequired, func(c *openrails.Client) error {
			_, err := c.Payments().Refund(ctx, billing.PaymentID(uuid.New()), billing.RefundPaymentParams{Full: true})
			return err
		})
		refusedAlike(t, a, billing.CodeResourceNotFound, func(c *openrails.Client) error {
			_, err := c.UsageSessions().Get(ctx, "never-started")
			return err
		})
		refusedAlike(t, a, billing.CodeAsOfRequired, func(c *openrails.Client) error {
			_, err := c.Merchant().Import(ctx, billing.DeclaredBilling{})
			return err
		})
		// Without Vault the deployment mounts no configuration edit: HTTP
		// serves the path's read alone, and in process the edit is no route.
		edit := billing.UpdateMerchantConfigurationParams{DisplayName: ptr("Unmounted")}
		_, err := a.alpha.Merchant().Update(ctx, edit)
		requireCode(t, err, billing.CodeRouteNotFound)
		_, err = a.alphaRemote.Merchant().Update(ctx, edit)
		requireCode(t, err, billing.CodeMethodNotAllowed)
	})

	t.Run("OR-J63-S03/a-keyed-write-made-in-one-mode-replays-in-the-other", func(t *testing.T) {
		m := newModesWorld(t)
		a, ctx, customer := m.a, t.Context(), m.customer
		payment, _ := m.buy(t, m.pack, 5_000_000, "replay-pack")
		lines := []billing.LineParams{{PriceID: m.pack}}
		for _, order := range [][2]*openrails.Client{{a.alpha, a.alphaRemote}, {a.alphaRemote, a.alpha}} {
			first, then := order[0], order[1]
			key := fmt.Sprintf("replay-%p", first)
			made, err := first.Invoices().Create(ctx, billing.CreateInvoiceParams{CustomerID: customer, Lines: lines}, openrails.WithIdempotencyKey(key))
			require.NoError(t, err)
			again, err := then.Invoices().Create(ctx, billing.CreateInvoiceParams{CustomerID: customer, Lines: lines}, openrails.WithIdempotencyKey(key))
			require.NoError(t, err)
			require.Equal(t, made.ID, again.ID, "the invoice its key made")
			session, err := first.Checkouts().Create(ctx, billing.CreateCheckoutSessionParams{CustomerID: customer, Lines: lines}, openrails.WithIdempotencyKey(key))
			require.NoError(t, err)
			replayed, err := then.Checkouts().Create(ctx, billing.CreateCheckoutSessionParams{CustomerID: customer, Lines: lines}, openrails.WithIdempotencyKey(key))
			require.NoError(t, err)
			require.Equal(t, session.ID, replayed.ID, "the checkout its key made")
			grants, err := first.Entitlements().Grant(ctx, []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: m.product, Hours: ptr(1)}}, openrails.WithIdempotencyKey(key))
			require.NoError(t, err)
			regranted, err := then.Entitlements().Grant(ctx, []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: m.product, Hours: ptr(1)}}, openrails.WithIdempotencyKey(key))
			require.NoError(t, err)
			require.Equal(t, grants[0].ID, regranted[0].ID, "the grant its key made")
			refund, err := first.Payments().Refund(ctx, payment, billing.RefundPaymentParams{Amount: decUSD(500_000), Reason: "replay"}, openrails.WithIdempotencyKey(key))
			require.NoError(t, err)
			refunded, err := then.Payments().Refund(ctx, payment, billing.RefundPaymentParams{Amount: decUSD(500_000), Reason: "replay"}, openrails.WithIdempotencyKey(key))
			require.NoError(t, err)
			require.Equal(t, refund.ID, refunded.ID, "the refund its key made")
			_, err = then.Payments().Refund(ctx, payment, billing.RefundPaymentParams{Amount: decUSD(600_000), Reason: "replay"}, openrails.WithIdempotencyKey(key))
			requireCode(t, err, billing.CodeIdempotencyKeyReused)
		}
	})

	t.Run("OR-J63-S04/a-strict-admission-takes-exactly-its-allowance-in-either-mode-replays-by-request-and-releases", func(t *testing.T) {
		m := newModesWorld(t)
		a, ctx := m.a, t.Context()
		customer := billing.CustomerID(uuid.New())
		gates := map[string]*openrails.Gate{}
		for _, md := range clientModes(a) {
			gates[md.name] = newGate(t, md.c, openrails.GateDeps{})
		}
		vote := func(g *openrails.Gate, id string) *openrails.Ticket {
			ticket, err := g.Admit(ctx, billing.AdmitParams{RequestID: id, CustomerID: customer, Strict: true, Usage: &billing.UsageEstimate{EventType: "mode-vote"}})
			require.NoError(t, err)
			return ticket
		}
		first := vote(gates["embedded"], "vote-1")
		require.True(t, first.Allowed())
		require.True(t, vote(gates["remote"], "vote-1").Allowed(), "the same request replays over HTTP")
		require.True(t, vote(gates["remote"], "4242424242424242").Allowed(), "a request id is the host's: digits that pass Luhn are no card")
		third := vote(gates["embedded"], "vote-3")
		require.True(t, third.Allowed())
		refused := vote(gates["remote"], "vote-4")
		require.False(t, refused.Allowed(), "three a week: the fourth never overshoots")
		require.Equal(t, billing.DenyAllowanceExhausted, refused.Refusal().DenyCode)
		require.NoError(t, third.Release(ctx))
		for _, md := range clientModes(a) {
			_, err := gates[md.name].Admit(ctx, billing.AdmitParams{RequestID: "vote-3", CustomerID: customer, Strict: true, Usage: &billing.UsageEstimate{EventType: "mode-vote"}})
			requireCode(t, err, billing.CodeResourceConflict)
		}
		require.True(t, vote(gates["remote"], "vote-5").Allowed(), "a released vote comes back")
		require.NoError(t, first.Capture(ctx, nil), "a strict ticket is already taken: Capture confirms it")
		for _, md := range clientModes(a) {
			_, err := gates[md.name].Admit(ctx, billing.AdmitParams{RequestID: "priced", CustomerID: customer, Strict: true, EstimatedAmount: catalog.Decimal("1")})
			requireCode(t, err, billing.CodeInvalidParam)
		}
	})

	t.Run("OR-J63-S05/deleting-a-customer-cancels-its-live-subscriptions-as-an-account-deletion-and-erases-it", func(t *testing.T) {
		m := newModesWorld(t)
		a, ctx, customer := m.a, t.Context(), m.customer
		sub := m.subscribe(t, "deleted-plan")
		// An OpenRails-owned subscription its provider could not confirm, as an
		// import lands one: unverified.
		unconfirmed := m.subscribeTo(t, "deleted-extra", m.extra)
		_, err := a.pool.Exec(ctx, "UPDATE "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" SET status = 'unverified', unverified_reason = 'unconfirmed' WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), unconfirmed.UUID())
		require.NoError(t, err)
		{
			_, err := a.alpha.Customers().Delete(ctx, customer)
			require.NoError(t, err, "in process: the host's own account deletion")
		}
		for _, id := range []billing.SubscriptionID{sub, unconfirmed} {
			ended, err := a.alpha.Subscriptions().Get(ctx, id)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionCanceled, ended.Status, "the account's subscriptions end with it, the unverified one too")
		}
		check, err := a.alpha.Entitlements().Check(ctx, billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"modes", "extra"}})
		require.NoError(t, err)
		require.False(t, check.Entitlements["modes"] || check.Entitlements["extra"], "its access ended now")
		require.NotEmpty(t, collect(t, a.alpha.Subscriptions().List(ctx, billing.SubscriptionListParams{CustomerID: customer})), "its billing stays")
		{
			_, err := a.alpha.Customers().Delete(ctx, customer)
			require.NoError(t, err, "deleting again changes nothing")
		}
	})

	t.Run("OR-J63-S06/a-withtx-charge-commits-with-the-hosts-transaction-and-nothing-else-runs-on-it", func(t *testing.T) {
		w := newWorld(t)
		ctx := t.Context()
		customer := billing.CustomerID(uuid.New())
		_, err := w.alpha.Customers().Credit(ctx, []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(10_000_000), Source: "critical", SourceID: "withtx"}})
		require.NoError(t, err)
		start := billing.StartUsageSessionParams{Reference: "in-tx", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(3600)}
		tx, err := w.pool.Begin(ctx)
		require.NoError(t, err)
		host := withTx(t, w.alpha, tx)
		_, err = host.UsageSessions().Start(ctx, start)
		require.NoError(t, err)
		_, err = host.Customers().Get(ctx, customer)
		require.ErrorContains(t, err, "WithTx")
		_, err = host.Merchant().Get(ctx)
		require.ErrorContains(t, err, "WithTx", "a cached read too")
		require.ErrorContains(t, firstErr(host.Catalog().ListProducts(ctx, billing.ProductListParams{Keys: []string{"modes-plan"}})), "WithTx", "and a batched catalog read")
		require.NoError(t, tx.Rollback(ctx))
		_, err = w.alpha.UsageSessions().Get(ctx, "in-tx")
		requireCode(t, err, billing.CodeResourceNotFound)
		require.NoError(t, pgx.BeginFunc(ctx, w.pool, func(tx pgx.Tx) error {
			_, err := withTx(t, w.alpha, tx).UsageSessions().Start(ctx, start)
			return err
		}))
		charge, err := w.alpha.UsageSessions().Get(ctx, "in-tx")
		require.NoError(t, err)
		require.Equal(t, "in-tx", charge.Reference)
		_, err = embedded.WithTx(w.alpha, nil)
		require.Error(t, err)
	})

	t.Run("OR-J63-S07/a-check-asking-tenure-answers-what-the-tenure-route-does", func(t *testing.T) {
		m := newModesWorld(t)
		a, ctx, customer := m.a, t.Context(), m.customer
		m.subscribe(t, "tenure-plan")
		a.clock.Advance(3 * time.Hour)
		for _, md := range clientModes(a) {
			check, err := md.c.Entitlements().Check(ctx, billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"modes", "absent"}, Tenure: true})
			require.NoError(t, err)
			route, err := invoke[*billing.AccessTenure](ctx, md.c, "GetAccessTenure", customer, billing.GetAccessTenureParams{Entitlements: []string{"modes", "absent"}})
			require.NoError(t, err)
			require.Equal(t, route.Seconds, check.Tenure, md.name)
			require.GreaterOrEqual(t, check.Tenure["modes"], int64(3*3600))
			plain, err := md.c.Entitlements().Check(ctx, billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"modes"}})
			require.NoError(t, err)
			require.Nil(t, plain.Tenure, "tenure only when asked")
			prefixed, err := md.c.Entitlements().Check(ctx, billing.CheckEntitlementsParams{CustomerID: customer, Prefixes: []string{"mod"}, Tenure: true})
			require.NoError(t, err, "a prefix check may ask for tenure: %s", md.name)
			require.Equal(t, map[string]int64{}, prefixed.Tenure, "of each requested key: none")
		}
	})

	t.Run("OR-J63-S08/a-withtx-call-needs-no-connection-but-the-hosts-transaction", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(10_000_000), Source: "critical", SourceID: "one-connection"}})
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		tx, err := w.pool.Begin(ctx)
		require.NoError(t, err)
		// The engine's pool has no connection free but the host's: one taken
		// would wait out the deadline.
		var held []*pgxpool.Conn
		for range w.pool.Config().MaxConns - 1 {
			conn, err := w.pool.Acquire(ctx)
			require.NoError(t, err)
			held = append(held, conn)
		}
		host := withTx(t, w.alpha, tx)
		_, err = host.UsageSessions().Start(ctx, billing.StartUsageSessionParams{Reference: "one-connection", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(3600)})
		require.NoError(t, err)
		_, err = host.UsageSessions().Stop(ctx, "one-connection", billing.StopUsageSessionParams{})
		require.NoError(t, err)
		require.NoError(t, tx.Commit(ctx))
		for _, conn := range held {
			conn.Release()
		}
		charge, err := w.alpha.UsageSessions().Get(t.Context(), "one-connection")
		require.NoError(t, err)
		require.Equal(t, billing.UsageSessionStopped, charge.Status)
	})

	t.Run("OR-J63-S09/a-deletion-whose-cancels-cannot-all-run-changes-nothing", func(t *testing.T) {
		m := newModesWorld(t)
		a, ctx, customer := m.a, t.Context(), m.customer
		plan, extra := m.subscribe(t, "two-plan"), m.subscribeTo(t, "two-extra", m.extra)
		a.setLimits(func(l *destructive.Limits) { l.Merchant.Hour = flat(1) })
		_, err := a.alpha.Customers().Delete(ctx, customer)
		requireCode(t, err, billing.CodeRateLimitExceeded)
		for _, id := range []billing.SubscriptionID{plan, extra} {
			sub, err := a.alpha.Subscriptions().Get(ctx, id)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, sub.Status, "one cancel the limit refuses leaves both subscriptions live")
		}
		check, err := a.alpha.Entitlements().Check(ctx, billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"modes", "extra"}})
		require.NoError(t, err)
		require.True(t, check.Entitlements["modes"] && check.Entitlements["extra"], "and its access")
	})

	t.Run("OR-J63-S10/the-merchants-controls-change-live-in-either-mode", func(t *testing.T) {
		m := newModesWorld(t)
		a, ctx := m.a, t.Context()
		payment, _ := m.buy(t, m.pack, 5_000_000, "controls-pack")
		m.fleet = quietFleet(t, a.world)
		refunds := func() int {
			n := 0
			for _, effect := range m.p.effects(t) {
				if effect.Kind == "refund" {
					n++
				}
			}
			return n
		}
		// Over HTTP the controls need a person's credential: the console's.
		person := a.remote(t, a.alpha.MerchantID(), a.aliceToken)
		_, err := a.alphaRemote.Merchant().UpdateControls(ctx, ops.UpdateMerchantControlsParams{Writes: catalog.Value(ops.ProviderWritesReadOnly), Reason: "an API key"})
		requireCode(t, err, billing.CodePersonRequired)
		for _, md := range []struct {
			name            string
			controls, staff *openrails.Client
		}{{"embedded", a.alpha, a.alpha}, {"remote", person, a.alphaRemote}} {
			held, err := md.controls.Merchant().UpdateControls(ctx, ops.UpdateMerchantControlsParams{Writes: catalog.Value(ops.ProviderWritesReadOnly), Reason: "review " + md.name})
			require.NoError(t, err, md.name)
			require.Equal(t, ops.ProviderWritesReadOnly, held.Writes)
			read, err := md.controls.Merchant().GetControls(ctx)
			require.NoError(t, err)
			require.Equal(t, ops.ProviderWritesReadOnly, read.Writes, "read back at once")
			require.Equal(t, "review "+md.name, *read.Reason)
			before := refunds()
			_, err = md.staff.Payments().Refund(ctx, payment, billing.RefundPaymentParams{Amount: decUSD(1_000_000), Reason: "controls"}, openrails.WithIdempotencyKey("parked-"+md.name))
			require.NoError(t, err, "accepted: it waits on the writes")
			settleOperations(t, m.fleet)
			require.Equal(t, before, refunds(), "readonly: nothing reaches the provider")
			raised, err := md.controls.Merchant().UpdateControls(ctx, ops.UpdateMerchantControlsParams{Writes: catalog.Value(ops.ProviderWritesFull), Reason: "review done " + md.name})
			require.NoError(t, err)
			require.Equal(t, ops.ProviderWritesFull, raised.Writes)
			eventually(t, func() bool { return refunds() == before+1 }, 20*time.Second, 50*time.Millisecond, "full: the parked refund runs (%s)", md.name)
		}
	})
}

// firstErr is the first error a list meets.
func firstErr[T any](seq iter.Seq2[T, error]) error {
	for _, err := range seq {
		if err != nil {
			return err
		}
	}
	return nil
}
