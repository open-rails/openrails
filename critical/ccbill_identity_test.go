//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/ccbillmock"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	ccbillrail "github.com/open-rails/openrails/internal/rails/ccbill"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

// A CCBill subscription id is a number: a legacy bigint column kept the
// 19-digit id CCBill sends without its leading 0.
const (
	ccbillStored   = "112233445566778899"
	ccbillProvider = "0112233445566778899"
)

// ccbillWebhookWorld is alpha with a sandbox CCBill account whose webhooks
// come from loopback: CCBill signs nothing, so the source address is its
// authentication.
func ccbillWebhookWorld(t *testing.T, configure ...func(*world)) *authorityWorld {
	t.Helper()
	return newAuthorityWorld(t, func(w *world) {
		w.deps.ProviderEndpoints = embedded.ProviderEndpoints{CCBillWebhookSources: []string{"127.0.0.1/32"}}
		m := cfgMerchant(w.cfg, "alpha")
		m.PSPs = billing.PSPs{"ccbill": billing.CCBillPSP{ClientAccnum: "999999", Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentSandbox,
			Salts: map[string]string{"0000": "critical-ccbill-salt"}}.PSPConfig()}
		setCfgMerchant(&w.cfg, "alpha", m)
		for _, change := range configure {
			change(w)
		}
	})
}

// ccbillMemberPrice is a 10.00 USD 30-day CCBill price granting ccbill:member.
func ccbillMemberPrice(t *testing.T, client *openrails.Client) billing.PriceID {
	t.Helper()
	return ccbillMemberPriceAt(t, client, 10_000_000)
}

func ccbillMemberPriceAt(t *testing.T, client *openrails.Client, amount int64) billing.PriceID {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: "ccbill-member", DisplayName: "CCBill member", Entitlements: []string{"ccbill:member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), client, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "ccbill-monthly", PSP: "ccbill", FlexID: "critical-flex",
		Currency: "USD", UnitAmount: ptr(decUSD(amount)), BillingIntervalHours: ptr(720)})
	require.NoError(t, err)
	return price.ID
}

// ccbillSale is the charge that paid a CCBill member through the end of
// paidThrough's day.
type ccbillSale struct {
	transaction string
	paidThrough time.Time
}

// legacyCCBillMember is a host's book row of a CCBill membership under the id
// ref (a legacy column may have dropped its leading 0), and the sale that
// paid it through paidThrough's day.
func legacyCCBillMember(customer billing.CustomerID, price billing.PriceID, ref, sale string, paidThrough time.Time) (billing.DeclaredSubscription, ccbillSale) {
	return billing.DeclaredSubscription{SourceID: "legacy-" + ref, Customer: customer, Price: price, Rail: "ccbill", RailSubscriptionID: ref},
		ccbillSale{transaction: sale, paidThrough: paidThrough}
}

// importLegacyCCBill lands each member as the host's book; CCBill then bills
// its sale, a renewal a cycle before its paid-through, under the id the book
// gave: the book lands it awaiting CCBill, the renewal pays its period. A
// member the book ended is not billed.
func importLegacyCCBill(t *testing.T, a *authorityWorld, asOf time.Time) func(billing.DeclaredSubscription, ccbillSale) {
	t.Helper()
	accnum, subacc := ccbillAccount(t, a.alpha)
	return importLegacyCCBillVia(t, a, asOf, func(event string, fields map[string]any) (int, string) {
		return ccbillNoticeTo(t, a, accnum, subacc, event, fields)
	})
}

// importLegacyCCBillVia is importLegacyCCBill posting CCBill's renewal with
// post.
func importLegacyCCBillVia(t *testing.T, a *authorityWorld, asOf time.Time, post func(event string, fields map[string]any) (int, string)) func(billing.DeclaredSubscription, ccbillSale) {
	t.Helper()
	return func(sub billing.DeclaredSubscription, sale ccbillSale) {
		t.Helper()
		book := billing.DeclaredBilling{AsOf: asOf, DefaultPSP: billing.PSPRef{Key: "ccbill"}, Customers: []billing.DeclaredCustomer{{Customer: sub.Customer}},
			Subscriptions: []billing.DeclaredSubscription{sub}}
		res, err := a.alpha.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.Equal(t, []string{sub.SourceID}, res.Imported, "%v", res.Reasons)
		if sub.End != nil {
			return
		}
		at := sale.paidThrough.UTC().Add(-720 * time.Hour)
		status, body := post("RenewalSuccess", map[string]any{"subscriptionId": sub.RailSubscriptionID, "transactionId": sale.transaction,
			"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": at.Format(time.DateTime), "renewalDate": at.Format(time.DateOnly),
			"nextRenewalDate": sale.paidThrough.UTC().Format(time.DateOnly)})
		require.Equal(t, http.StatusOK, status, body)
	}
}

// ccbillAccount is the merchant's CCBill account and default subaccount.
func ccbillAccount(t *testing.T, client *openrails.Client) (string, string) {
	t.Helper()
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), client, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	for _, psp := range psps.Items {
		if psp.Rail == billing.RailCCBill {
			subacc := ""
			for _, s := range psp.Subaccounts {
				if s.Default {
					subacc = s.Subaccount
					break
				}
			}
			if subacc == "" && len(psp.Subaccounts) > 0 {
				subacc = psp.Subaccounts[0].Subaccount
			}
			return psp.ClientAccnum, subacc
		}
	}
	t.Fatal("the merchant declares no CCBill PSP")
	return "", ""
}

// ccbillPaidThrough is the end of paid's day: CCBill pays through a date.
func ccbillPaidThrough(paid time.Time) time.Time {
	return ccbill.DayEnd(paid.UTC().Truncate(24 * time.Hour))
}

// ccbillNotice posts a CCBill webhook as CCBill sends it and returns the
// status and body.
func ccbillNotice(t *testing.T, a *authorityWorld, eventType string, fields map[string]any) (int, string) {
	t.Helper()
	return ccbillNoticeTo(t, a, "999999", "0000", eventType, fields)
}

// ccbillNoticeTo is ccbillNotice for the CCBill account accnum and payload subaccount subacc.
func ccbillNoticeTo(t *testing.T, a *authorityWorld, accnum, subacc, eventType string, fields map[string]any) (int, string) {
	t.Helper()
	body := map[string]any{"clientAccnum": accnum, "clientSubacc": subacc, "timestamp": a.clock.Now().UTC().Format(time.DateTime)}
	for k, v := range fields {
		body[k] = v
	}
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.server.URL+"/v1/webhooks/ccbill/"+accnum+"?eventType="+eventType, bytes.NewReader(raw))
	require.NoError(t, err)
	r.Header.Set("Content-Type", "application/json")
	response, err := a.server.Client().Do(r)
	require.NoError(t, err)
	defer response.Body.Close()
	out, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, string(out)
}

// requireCCBillCard: the customer's payment of the CCBill transaction names
// the card CCBill reported.
func requireCCBillCard(t *testing.T, client *openrails.Client, customer billing.CustomerID, transaction, brand, last4 string) {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), client, "ListPayments", billing.PaymentListParams{CustomerID: customer})
	require.NoError(t, err)
	for _, payment := range page.Items {
		if payment.TransactionID == ccbill.TransactionID(transaction) {
			require.NotNil(t, payment.Card, "the CCBill payment names its card")
			require.Equal(t, brand, *payment.Card.Brand)
			require.Equal(t, last4, *payment.Card.Last4)
			return
		}
	}
	t.Fatalf("no payment of CCBill transaction %s", transaction)
}

func onlySubscription(t *testing.T, client *openrails.Client, customer billing.CustomerID) billing.Subscription {
	t.Helper()
	subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), client, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Len(t, subs.Items, 1)
	return subs.Items[0]
}

func entitledTo(t *testing.T, client *openrails.Client, customer billing.CustomerID, entitlement string) bool {
	t.Helper()
	access, err := client.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{entitlement}})
	require.NoError(t, err)
	return access.Entitlements[entitlement]
}

func TestCCBillIdentity(t *testing.T) {
	t.Run("OR-J38-S37", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		carol, dave := authtest.NewUser(t, a.auth), authtest.NewUser(t, a.auth)
		alice, bob, carolID, daveID := customerOf(a.alice), customerOf(a.bob), customerOf(carol), customerOf(dave)
		// Payments are never in the future: the business clock stays put, and
		// alice's and dave's paid periods have just ended.
		now := a.clock.Now().UTC().Truncate(time.Second)
		paid, due := now.Add(5*24*time.Hour), now.Add(-25*time.Hour)
		land := importLegacyCCBill(t, a, now)
		land(legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", due))
		land(legacyCCBillMember(bob, price, "223344556677889900", "0812233445566778802", paid))
		land(legacyCCBillMember(carolID, price, "334455667788990011", "0812233445566778803", paid))
		land(legacyCCBillMember(daveID, price, "445566778899001122", "0812233445566778804", due))
		for _, c := range []billing.CustomerID{bob, carolID} {
			require.True(t, entitledTo(t, a.alpha, c, "ccbill:member"))
		}

		t.Run("another-number-matches-nothing", func(t *testing.T) {
			for _, other := range []string{"0112233445566778898", "1122334455667788990"} {
				status, body := ccbillNotice(t, a, "Cancellation", map[string]any{"subscriptionId": other, "reason": "user", "source": "webAdmin"})
				require.Equal(t, http.StatusOK, status, "%s names no subscription: %s", other, body)
			}
			sub := onlySubscription(t, a.alpha, alice)
			require.Equal(t, ccbillStored, *sub.RailSubscriptionID)
			require.NotEqual(t, billing.SubscriptionEnded, sub.Status)
			require.Nil(t, sub.CanceledAt)
		})

		t.Run("cancellation-applies-and-takes-the-providers-spelling", func(t *testing.T) {
			status, body := ccbillNotice(t, a, "Cancellation", map[string]any{"subscriptionId": "0223344556677889900", "reason": "user", "source": "webAdmin"})
			require.Equal(t, http.StatusOK, status, body)
			sub := onlySubscription(t, a.alpha, bob)
			require.Equal(t, "0223344556677889900", *sub.RailSubscriptionID, "the provider's spelling wins")
			require.NotNil(t, sub.CanceledAt, "status %s", sub.Status)
			require.True(t, entitledTo(t, a.alpha, bob, "ccbill:member"), "a cancellation keeps the paid period")
		})

		t.Run("chargeback-applies-and-takes-the-providers-spelling", func(t *testing.T) {
			status, body := ccbillNotice(t, a, "Chargeback", map[string]any{"subscriptionId": "0334455667788990011", "transactionId": "0812233445566778803",
				"amount": "10.00", "currencyCode": "840", "reason": "fraud"})
			require.Equal(t, http.StatusOK, status, body)
			sub := onlySubscription(t, a.alpha, carolID)
			require.Equal(t, "0334455667788990011", *sub.RailSubscriptionID)
			require.Equal(t, billing.SubscriptionEnded, sub.Status)
			require.Equal(t, "chargeback", string(*sub.EndReason))
			require.False(t, entitledTo(t, a.alpha, carolID, "ccbill:member"), "a chargeback ends access now")
			payments := ccbillPayments(t, a.world, carolID)
			require.Contains(t, payments, "chargeback:812233445566778803", "%v", payments)
		})

		t.Run("renewal-extends-paid-through-and-access", func(t *testing.T) {
			at := a.clock.Now().UTC()
			require.True(t, onlySubscription(t, a.alpha, alice).CurrentPeriodEndsAt.Equal(ccbillPaidThrough(due)))
			next := due.Add(720 * time.Hour)
			status, body := ccbillNotice(t, a, "RenewalSuccess", map[string]any{"subscriptionId": ccbillProvider, "transactionId": "0912233445566778801",
				"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": at.Format(time.DateTime), "nextRenewalDate": next.Format(time.DateOnly),
				"cardType": "VISA", "last4": "1111"})
			require.Equal(t, http.StatusOK, status, body)
			sub := onlySubscription(t, a.alpha, alice)
			require.Equal(t, ccbillProvider, *sub.RailSubscriptionID, "the provider's spelling wins")
			require.Equal(t, billing.SubscriptionStatus("active"), sub.Status)
			require.True(t, sub.CurrentPeriodEndsAt.Equal(time.Date(next.Year(), next.Month(), next.Day(), 23, 59, 59, 0, time.UTC)), "paid through %s", sub.CurrentPeriodEndsAt)
			require.True(t, entitledTo(t, a.alpha, alice, "ccbill:member"))
			require.EqualValues(t, 10_000_000, ccbillPayments(t, a.world, alice)["912233445566778801"])
			requireCCBillCard(t, a.alpha, alice, "0912233445566778801", "visa", "1111")
		})

		t.Run("an-invoice-sale-names-the-card-ccbill-billed", func(t *testing.T) {
			// Selling a FlexForm is a provider write.
			a := ccbillWebhookWorld(t, func(w *world) { w.posture = "full" })
			price := ccbillMemberPrice(t, a.alpha)
			erin := authtest.NewUser(t, a.auth)
			token := signIn(t, a.auth, erin).AccessToken
			// The page names the customer: the options say what it still needs,
			// and paying without it is refused in the customer's words.
			requires := func(token string) []string {
				t.Helper()
				status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", token, billing.PreviewMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}})
				require.Equal(t, http.StatusOK, status, string(raw))
				var preview billing.Preview
				require.NoError(t, json.Unmarshal(raw, &preview))
				require.Len(t, preview.PaymentOptions, 1)
				require.Equal(t, billing.RailCCBill, preview.PaymentOptions[0].Rail)
				return preview.PaymentOptions[0].Requires
			}
			require.Empty(t, requires(token), "a verified email and username name the customer")
			unverified, err := a.auth.Users().Create(t.Context(), iam.NewUser{Email: "unverified-" + erin.Username + "@example.com", Username: "unverified" + erin.Username[4:], Password: authtest.Password})
			require.NoError(t, err)
			pending := signIn(t, a.auth, authtest.User{User: unverified, Password: authtest.Password}).AccessToken
			require.Equal(t, []string{"verified_email"}, requires(pending))
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", pending, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(decUSD(10_000_000)),
				Payment: &billing.PaymentParams{ReturnURL: alphaSite + "/paid"}},
				map[string]string{"Idempotency-Key": "ccbill-unverified-invoice"})
			require.Equal(t, http.StatusBadRequest, status, string(raw))
			require.Contains(t, string(raw), "customer_email_required")
			require.Contains(t, string(raw), "Verify your email and set a username to pay with CCBill.")
			status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", token, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(decUSD(10_000_000)),
				Payment: &billing.PaymentParams{ReturnURL: alphaSite + "/paid"}},
				map[string]string{"Idempotency-Key": "ccbill-card-invoice"})
			require.Equal(t, http.StatusCreated, status, string(raw))
			invoice := readCheckout(t, raw)
			require.NotNil(t, invoice.Payment.NextAction, string(raw))
			page, err := url.Parse(*invoice.Payment.NextAction.URL)
			require.NoError(t, err)
			attempt, ok := strings.CutPrefix(page.Query().Get("reservationId"), "pin_")
			require.True(t, ok, "a CCBill page names its collection")
			next := a.clock.Now().UTC().Add(720 * time.Hour)
			status, body := ccbillNotice(t, a, "NewSaleSuccess", map[string]any{"subscriptionId": "0556677889900112233", "transactionId": "0812233445566778809",
				"reservationId": "pin_" + attempt, "flexId": "critical-flex", "username": erin.Username,
				"billedInitialPrice": "10.00", "billedRecurringPrice": "10.00", "billedCurrencyCode": "840", "nextRenewalDate": next.Format(time.DateOnly),
				"cardType": "MASTERCARD", "last4": "5100"})
			require.Equal(t, http.StatusOK, status, body)
			requireCCBillCard(t, a.alpha, customerOf(erin), "0812233445566778809", "mastercard", "5100")
		})

		t.Run("an-upgrade-names-the-card-ccbill-billed", func(t *testing.T) {
			upper, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "ccbill-plus", DisplayName: "CCBill plus", Entitlements: []string{"ccbill:plus"}})
			require.NoError(t, err)
			_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: upper.ID, Key: "ccbill-plus-monthly", PSP: "ccbill", FlexID: "critical-plus-flex",
				Currency: "USD", UnitAmount: ptr(decUSD(20_000_000)), BillingIntervalHours: ptr(720)})
			require.NoError(t, err)
			next := a.clock.Now().UTC().Add(720 * time.Hour)
			status, body := ccbillNotice(t, a, "UpgradeSuccess", map[string]any{"originalSubscriptionId": "0223344556677889900", "subscriptionId": "0667788990011223344",
				"transactionId": "0812233445566778810", "flexId": "critical-plus-flex", "billedInitialPrice": "20.00", "billedRecurringPrice": "20.00", "recurringPeriod": "30",
				"billedCurrencyCode": "840", "nextRenewalDate": next.Format(time.DateOnly), "cardType": "AMEX", "last4": "0005"})
			require.Equal(t, http.StatusOK, status, body)
			requireCCBillCard(t, a.alpha, bob, "0812233445566778810", "amex", "0005")
		})

		t.Run("a-replayed-legacy-book-names-the-respelled-row", func(t *testing.T) {
			renewed := onlySubscription(t, a.alpha, alice)
			sub, _ := legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", due)
			res, err := a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "ccbill"},
				Customers: []billing.DeclaredCustomer{{Customer: alice}}, Subscriptions: []billing.DeclaredSubscription{sub}})
			require.NoError(t, err)
			require.Empty(t, res.Blocked, "%v", res.Reasons)
			require.Equal(t, []string{sub.SourceID}, res.Skipped, "the book names the row it landed")
			after := onlySubscription(t, a.alpha, alice)
			require.Equal(t, ccbillProvider, *after.RailSubscriptionID, "a host book never respells a row")
			require.Equal(t, billing.SubscriptionStatus("active"), after.Status, "the book names the row it holds: nothing is absent")
			require.True(t, after.CurrentPeriodEndsAt.Equal(*renewed.CurrentPeriodEndsAt))
			require.True(t, entitledTo(t, a.alpha, alice, "ccbill:member"))
		})

		t.Run("expiration-ends-a-lapsed-membership", func(t *testing.T) {
			status, body := ccbillNotice(t, a, "Expiration", map[string]any{"subscriptionId": "0445566778899001122"})
			require.Equal(t, http.StatusOK, status, body)
			sub := onlySubscription(t, a.alpha, daveID)
			require.Equal(t, "0445566778899001122", *sub.RailSubscriptionID)
			require.Equal(t, billing.SubscriptionEnded, sub.Status)
			require.False(t, entitledTo(t, a.alpha, daveID, "ccbill:member"))
		})
	})

	t.Run("OR-J38-S144/an-upgrade-moves-every-access-of-its-subscription-and-a-move-back-reopens-the-first-product", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		bob := customerOf(a.bob)
		now := a.clock.Now().UTC().Truncate(time.Second)
		paid := now.Add(5 * 24 * time.Hour)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(bob, price, "223344556677889900", "0812233445566778802", paid))
		require.True(t, entitledTo(t, a.alpha, bob, "ccbill:member"))
		upper, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "ccbill-plus", DisplayName: "CCBill plus", Entitlements: []string{"ccbill:plus"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: upper.ID, Key: "ccbill-plus-monthly", PSP: "ccbill", FlexID: "critical-plus-flex",
			Currency: "USD", UnitAmount: ptr(decUSD(20_000_000)), BillingIntervalHours: ptr(720)})
		require.NoError(t, err)

		next := a.clock.Now().UTC().Add(720 * time.Hour)
		status, body := ccbillNotice(t, a, "UpgradeSuccess", map[string]any{"originalSubscriptionId": "0223344556677889900", "subscriptionId": "0667788990011223344",
			"transactionId": "0812233445566778810", "flexId": "critical-plus-flex", "billedInitialPrice": "20.00", "billedRecurringPrice": "20.00", "recurringPeriod": "30",
			"billedCurrencyCode": "840", "nextRenewalDate": next.Format(time.DateOnly), "cardType": "VISA", "last4": "1111"})
		require.Equal(t, http.StatusOK, status, body)
		require.True(t, entitledTo(t, a.alpha, bob, "ccbill:plus"))
		require.False(t, entitledTo(t, a.alpha, bob, "ccbill:member"), "the upgrade ends the first product now")
		// Past the first product's paid period, where its renewal grace would
		// have run.
		a.clock.advanceTo(ccbillPaidThrough(paid).Add(time.Hour))
		require.False(t, entitledTo(t, a.alpha, bob, "ccbill:member"), "the upgrade ended the first product's grace with it")
		require.True(t, entitledTo(t, a.alpha, bob, "ccbill:plus"))

		back := a.clock.Now().UTC().Add(720 * time.Hour)
		status, body = ccbillNotice(t, a, "UpgradeSuccess", map[string]any{"originalSubscriptionId": "0667788990011223344", "subscriptionId": "0778899001122334455",
			"transactionId": "0812233445566778811", "flexId": "critical-flex", "billedInitialPrice": "10.00", "billedRecurringPrice": "10.00", "recurringPeriod": "30",
			"billedCurrencyCode": "840", "nextRenewalDate": back.Format(time.DateOnly), "cardType": "VISA", "last4": "1111"})
		require.Equal(t, http.StatusOK, status, body)
		require.True(t, entitledTo(t, a.alpha, bob, "ccbill:member"), "a move back opens the first product again")
		require.False(t, entitledTo(t, a.alpha, bob, "ccbill:plus"))
	})
	t.Run("OR-J38-S165/an-upgrade-billed-in-another-currency-than-its-price-is-not-booked-and-raises-an-incident", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		bob := customerOf(a.bob)
		now := a.clock.Now().UTC().Truncate(time.Second)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(bob, price, "223344556677889900", "0812233445566778802", now.Add(5*24*time.Hour)))
		before := onlySubscription(t, a.alpha, bob)
		upper, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "ccbill-plus", DisplayName: "CCBill plus", Entitlements: []string{"ccbill:plus"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: upper.ID, Key: "ccbill-plus-monthly", PSP: "ccbill", FlexID: "critical-plus-flex",
			Currency: "USD", UnitAmount: ptr(decUSD(20_000_000)), BillingIntervalHours: ptr(720)})
		require.NoError(t, err)

		const transaction = "0812233445566778812"
		next := a.clock.Now().UTC().Add(720 * time.Hour)
		// 20.00 EUR against a 20.00 USD price: the number matches, the money does not.
		status, body := ccbillNotice(t, a, "UpgradeSuccess", map[string]any{"originalSubscriptionId": "0223344556677889900", "subscriptionId": "0667788990011223344",
			"transactionId": transaction, "flexId": "critical-plus-flex", "billedInitialPrice": "20.00", "billedRecurringPrice": "20.00", "recurringPeriod": "30",
			"billedCurrencyCode": "978", "nextRenewalDate": next.Format(time.DateOnly), "cardType": "VISA", "last4": "1111"})
		require.NotEqual(t, http.StatusOK, status, body)
		require.NotContains(t, ccbillPayments(t, a.world, bob), ccbill.TransactionID(transaction), "no payment is booked")
		same(t, before, onlySubscription(t, a.alpha, bob))
		require.True(t, entitledTo(t, a.alpha, bob, "ccbill:member"))
		require.False(t, entitledTo(t, a.alpha, bob, "ccbill:plus"))
		unbooked := incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", billing.IncidentOpen)
		require.Len(t, unbooked, 1)
		require.Equal(t, "amount_mismatch", unbooked[0].Evidence["operation"])
		require.Equal(t, ccbill.TransactionID(transaction), unbooked[0].Evidence["transaction_id"])

		// A yen amount with cents does not parse in yen; the currency still decides.
		const yen = "0812233445566778813"
		status, body = ccbillNotice(t, a, "UpgradeSuccess", map[string]any{"originalSubscriptionId": "0223344556677889900", "subscriptionId": "0667788990011223345",
			"transactionId": yen, "flexId": "critical-plus-flex", "billedInitialPrice": "20.50", "billedRecurringPrice": "20.50", "recurringPeriod": "30",
			"billedCurrencyCode": "392", "nextRenewalDate": next.Format(time.DateOnly), "cardType": "VISA", "last4": "1111"})
		require.NotEqual(t, http.StatusOK, status, body)
		require.NotContains(t, ccbillPayments(t, a.world, bob), ccbill.TransactionID(yen))
		same(t, before, onlySubscription(t, a.alpha, bob))
		var raised []any
		for _, inc := range incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", billing.IncidentOpen) {
			if inc.Evidence["operation"] == "amount_mismatch" {
				raised = append(raised, inc.Evidence["transaction_id"])
			}
		}
		require.Contains(t, raised, any(ccbill.TransactionID(yen)))
	})
	t.Run("OR-J38-S82/a-postback-names-its-customer-by-a-username-many-others-contain", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		name := "member" + uuid.NewString()[:8]
		user := func(username string) iam.User {
			t.Helper()
			u, err := a.auth.Users().Create(t.Context(), iam.NewUser{Email: username + "@example.com", Username: username, Password: authtest.Password, EmailVerified: true})
			require.NoError(t, err)
			return u
		}
		// More than one search's worth of people whose usernames contain the
		// buyer's join the host's directory first.
		for i := range 55 {
			user(fmt.Sprintf("%sx%02d", name, i))
		}
		buyer := billing.CustomerID(uuid.MustParse(user(name).ID))
		status, body := ccbillNotice(t, a, "NewSaleFailure", map[string]any{"transactionId": "0912233445566778897", "username": name,
			"flexId": "critical-flex", "billedCurrencyCode": "840", "failureCode": "15", "failureReason": "Insufficient funds"})
		require.Equal(t, http.StatusOK, status, body)
		require.True(t, factEmitted(t, a.alpha, "payment_method_failed", buyer), "the decline names the one customer whose username it is")
	})
	t.Run("OR-J38-S75/a-host-books-terminated-end-is-a-lapse-a-later-renewal-revives", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		due := now.Add(-time.Hour)
		sub, sale := legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", due)
		sub.End = &billing.DeclaredEnd{At: due}
		importLegacyCCBill(t, a, now)(sub, sale)
		ended := onlySubscription(t, a.alpha, alice)
		require.Equal(t, billing.SubscriptionEnded, ended.Status)
		require.NotNil(t, ended.EndReason)
		require.Equal(t, "unknown", string(*ended.EndReason), "a host's book is no provider: an end it gives no reason for is unknown")
		// CCBill renews it: the end was the source's word, and the charge revives it.
		next := now.Add(720 * time.Hour)
		status, body := ccbillNotice(t, a, "RenewalSuccess", map[string]any{"subscriptionId": ccbillProvider, "transactionId": "0912233445566778801",
			"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": now.Format(time.DateTime), "nextRenewalDate": next.Format(time.DateOnly),
			"cardType": "VISA", "last4": "1111"})
		require.Equal(t, http.StatusOK, status, body)
		after := onlySubscription(t, a.alpha, alice)
		require.Equal(t, billing.SubscriptionStatus("active"), after.Status, "the provider's charge outranks the source's end")
		require.Nil(t, after.EndReason)
		require.True(t, entitledTo(t, a.alpha, alice, "ccbill:member"))
		require.EqualValues(t, 10_000_000, ccbillPayments(t, a.world, alice)["912233445566778801"])
	})

	t.Run("OR-J38-S97/a-second-rebill-past-the-cycles-billing-day-is-an-extra-capture", func(t *testing.T) {
		// One in the morning UTC: the cycle fell due the evening before, so
		// CCBill's next renewal date is a day off the cadence.
		a := ccbillWebhookWorld(t, func(w *world) { w.clock.advanceTo(w.clock.nextLocalMidnight(time.UTC).Add(time.Hour)) })
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC()
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", now.Add(-3*time.Hour)))
		rebill := func(txn string, at time.Time) {
			t.Helper()
			status, body := ccbillNotice(t, a, "RenewalSuccess", map[string]any{"subscriptionId": ccbillProvider, "transactionId": txn,
				"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": at.Format(time.DateTime), "nextRenewalDate": at.Add(720 * time.Hour).Format(time.DateOnly),
				"cardType": "VISA", "last4": "1111"})
			require.Equal(t, http.StatusOK, status, body)
		}
		rebill("0912233445566778801", now.Add(-30*time.Minute))
		renewed := onlySubscription(t, a.alpha, alice)
		next := now.Add(720 * time.Hour)
		require.True(t, renewed.CurrentPeriodEndsAt.Equal(time.Date(next.Year(), next.Month(), next.Day(), 23, 59, 59, 0, time.UTC)), "paid through %s", renewed.CurrentPeriodEndsAt)

		rebill("0912233445566778802", now.Add(-20*time.Minute))
		after := onlySubscription(t, a.alpha, alice)
		require.Equal(t, billing.SubscriptionStatus("active"), after.Status)
		require.True(t, after.CurrentPeriodEndsAt.Equal(*renewed.CurrentPeriodEndsAt), "an extra capture moves nothing: %s", after.CurrentPeriodEndsAt)
		paid := ccbillPayments(t, a.world, alice)
		require.EqualValues(t, 10_000_000, paid["912233445566778801"])
		require.EqualValues(t, 10_000_000, paid["912233445566778802"], "the second charge is kept")
	})

	t.Run("OR-J38-S136/a-rebill-at-half-past-one-utc-on-ccbills-own-dates-sets-its-first-terms-and-is-billed", func(t *testing.T) {
		// Half past one UTC is the evening before in CCBill's Arizona: its
		// renewal date and the next one are a day behind the charge's UTC day.
		a := ccbillWebhookWorld(t, func(w *world) { w.clock.advanceTo(w.clock.nextLocalMidnight(time.UTC).Add(90 * time.Minute)) })
		price := ccbillMemberPrice(t, a.alpha)
		now := a.clock.Now().UTC().Truncate(time.Second)
		day, ended := now.Truncate(24*time.Hour).Add(-24*time.Hour), now.Add(-2*time.Hour)
		land := importLegacyCCBill(t, a, now)
		// The book ended both, so each renewal states its first terms: Alice's
		// with CCBill's renewal date, Bob's without one.
		for _, m := range []struct {
			customer            billing.CustomerID
			stored, sub, rebill string
			dated               bool
		}{{customerOf(a.alice), ccbillStored, ccbillProvider, "0912233445566778801", true},
			{customerOf(a.bob), "223344556677889900", "0223344556677889900", "0912233445566778802", false}} {
			member, sale := legacyCCBillMember(m.customer, price, m.stored, "0812233445566778801", ended)
			member.End = &billing.DeclaredEnd{At: ended}
			land(member, sale)
			fields := map[string]any{"subscriptionId": m.sub, "transactionId": m.rebill, "billedAmount": "10.00", "billedCurrencyCode": "840",
				"timestamp": now.Format(time.DateTime), "nextRenewalDate": day.AddDate(0, 0, 30).Format(time.DateOnly), "cardType": "VISA", "last4": "1111"}
			if m.dated {
				fields["renewalDate"] = day.Format(time.DateOnly)
			}
			status, body := ccbillNotice(t, a, "RenewalSuccess", fields)
			require.Equal(t, http.StatusOK, status, body)
			after := onlySubscription(t, a.alpha, m.customer)
			require.Equal(t, billing.SubscriptionStatus("active"), after.Status, "the charge revives it")
			require.EqualValues(t, 10_000_000, ccbillPayments(t, a.world, m.customer)[ccbill.TransactionID(m.rebill)])
			require.Equal(t, 1, recoveryCount(t, a.world, "subscriptions", "id = $2 AND terms_due_at = $3 AND terms_cadence_hours = 720", after.ID.UUID(), day),
				"its terms bill from CCBill's own renewal day")
		}
	})

	t.Run("OR-J38-S138/a-rebill-dated-the-day-after-its-charges-utc-day-bills-from-the-charges-day", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		day, ended := now.Truncate(24*time.Hour), now.Add(-2*time.Hour)
		member, sale := legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", ended)
		member.End = &billing.DeclaredEnd{At: ended}
		importLegacyCCBill(t, a, now)(member, sale)
		// CCBill dates the renewal the day after the charge's UTC day.
		renewed := day.AddDate(0, 0, 1)
		status, body := ccbillNotice(t, a, "RenewalSuccess", map[string]any{"subscriptionId": ccbillProvider, "transactionId": "0912233445566778801",
			"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": now.Format(time.DateTime), "renewalDate": renewed.Format(time.DateOnly),
			"nextRenewalDate": renewed.AddDate(0, 0, 30).Format(time.DateOnly), "cardType": "VISA", "last4": "1111"})
		require.Equal(t, http.StatusOK, status, body)
		after := onlySubscription(t, a.alpha, alice)
		require.Equal(t, billing.SubscriptionStatus("active"), after.Status, "the charge revives it")
		require.EqualValues(t, 10_000_000, ccbillPayments(t, a.world, alice)["912233445566778801"])
		require.Equal(t, 1, recoveryCount(t, a.world, "subscriptions", "id = $2 AND terms_due_at = $3", after.ID.UUID(), day),
			"its terms bill from the charge's day, which the charge renews")
	})

	t.Run("OR-J38-S139/a-rebill-on-another-cadence-than-its-accepted-terms-raises-an-incident-never-a-500", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "ccbill-weekly", DisplayName: "CCBill weekly", Entitlements: []string{"ccbill:weekly"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "ccbill-weekly", PSP: "ccbill", FlexID: "critical-weekly-flex",
			Currency: "USD", UnitAmount: ptr(decUSD(10_000_000)), BillingIntervalHours: ptr(168)})
		require.NoError(t, err)
		alice := customerOf(a.alice)
		// Charges are never in the future: the first rebill was eight days
		// ago, the second is now.
		now := a.clock.Now().UTC().Truncate(time.Second)
		first := now.AddDate(0, 0, -8)
		member, sale := legacyCCBillMember(alice, price.ID, ccbillStored, "0812233445566778801", first.Add(-2*time.Hour))
		member.End = &billing.DeclaredEnd{At: first.Add(-2 * time.Hour)}
		importLegacyCCBill(t, a, first.Add(-time.Hour))(member, sale)
		offCadence := func() []billing.Incident {
			t.Helper()
			return incidentsOf(t, a.alpha, incidents.SubscriptionTerms, "off_cadence:", "")
		}
		// The CCBill option bills every 8 days, the price every 7.
		rebill := func(txn string, at time.Time, dated bool) {
			t.Helper()
			fields := map[string]any{"subscriptionId": ccbillProvider, "transactionId": txn, "billedAmount": "10.00", "billedCurrencyCode": "840",
				"timestamp": at.Format(time.DateTime), "nextRenewalDate": at.AddDate(0, 0, 8).Format(time.DateOnly), "cardType": "VISA", "last4": "1111"}
			if dated {
				fields["renewalDate"] = at.Format(time.DateOnly)
			}
			status, body := ccbillNotice(t, a, "RenewalSuccess", fields)
			require.Equal(t, http.StatusOK, status, body)
		}
		// Without its renewal date, 8 days from the charge's UTC day may be 7
		// in CCBill's: the first rebill binds the 7-day price.
		rebill("0912233445566778801", first, false)
		require.Empty(t, offCadence(), "a next date a day off the cadence may be CCBill's own calendar")

		rebill("0912233445566778802", now, true)
		found := offCadence()
		require.Len(t, found, 1, "dated by CCBill, the second charge's cycle is 8 days")
		require.Equal(t, "off_cadence:subscription:"+onlySubscription(t, a.alpha, alice).ID.UUID().String(), found[0].Subject)
		require.EqualValues(t, 10_000_000, ccbillPayments(t, a.world, alice)["912233445566778802"], "the charge is booked")
		require.Len(t, cycleInvoices(t, a, onlySubscription(t, a.alpha, alice).ID), 2, "on a cycle of its price, as any charge is")
		next := now.AddDate(0, 0, 8)
		require.True(t, onlySubscription(t, a.alpha, alice).CurrentPeriodEndsAt.Equal(time.Date(next.Year(), next.Month(), next.Day(), 23, 59, 59, 0, time.UTC)),
			"paid through CCBill's next date, no gap")
	})

	t.Run("OR-J38-S140/a-rebill-on-a-moved-billing-date-re-anchors-its-terms-from-ccbills-next-date", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		day := now.Truncate(24 * time.Hour)
		// Paid through two days ago; CCBill's retry moved the billing date to
		// today, a 30-day cycle on.
		paid := now.Add(-2 * 24 * time.Hour)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", paid))
		next := day.AddDate(0, 0, 30)
		status, body := ccbillNotice(t, a, "RenewalSuccess", map[string]any{"subscriptionId": ccbillProvider, "transactionId": "0912233445566778801",
			"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": now.Format(time.DateTime), "renewalDate": day.Format(time.DateOnly),
			"nextRenewalDate": next.Format(time.DateOnly), "cardType": "VISA", "last4": "1111"})
		require.Equal(t, http.StatusOK, status, body)
		sub := onlySubscription(t, a.alpha, alice)
		require.Equal(t, 1, recoveryCount(t, a.world, "subscriptions", "id = $2 AND terms_due_at = $3", sub.ID.UUID(), next), "the terms bill from CCBill's next date")
		require.Equal(t, 1, recoveryCount(t, a.world, "subscription_changes", "subscription_id = $2 AND kind = 'terms' AND to_due_at = $3", sub.ID.UUID(), next),
			"the earlier anchor is a terms change")
		cycles := cycleInvoices(t, a, sub.ID)
		require.True(t, cycles[len(cycles)-1].start.Equal(paid.Truncate(24*time.Hour)), "the charge renews the cycle it was due for, on its price")
		require.True(t, sub.CurrentPeriodEndsAt.Equal(time.Date(next.Year(), next.Month(), next.Day(), 23, 59, 59, 0, time.UTC)), "paid through CCBill's next date: %s", sub.CurrentPeriodEndsAt)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.SubscriptionTerms, "off_cadence:", ""), "a moved date is no other cadence")
	})

	t.Run("OR-J38-S79/a-ccbill-cancel-the-pull-lands-is-restored-by-its-rebill", func(t *testing.T) {
		// The Cancellation webhook never came; DataLink reports it, with the
		// time paid for ending two days ago.
		var feed *httptest.Server
		var canceled, due time.Time
		a := ccbillWebhookWorld(t, func(w *world) {
			canceled = w.clock.Now().UTC().Truncate(time.Second).Add(-30 * time.Minute)
			due = w.clock.Now().UTC().Truncate(time.Second).Add(-48 * time.Hour)
			feed = dataLinkCancellationFeed(t, ccbillProvider, canceled, due)
			declareCCBill(w, feed.URL)
			w.deps.ProviderEndpoints.CCBillWebhookSources = []string{"127.0.0.1/32"}
			// Lifecycle repairs need full writes: a readonly merchant's pull
			// observes, and never reads its unverified rows.
			w.posture = "full"
		})
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", due))
		armDestructive(t, a, true)
		fleet := quietFleet(t, a.world)
		refreshMerchant(t, fleet, a.alpha.MerchantID().UUID())
		ended := onlySubscription(t, a.alpha, alice)
		require.Equal(t, billing.SubscriptionEnded, ended.Status, "the pull lands the cancel")
		require.NotNil(t, ended.EndReason)
		require.Equal(t, "unknown", string(*ended.EndReason), "a cancel CCBill dates after the paid time ran out may be its failed rebill's: no member's")
		decided, err := ccbill.ParseDate(canceled.UTC().Format(time.DateOnly))
		require.NoError(t, err)
		require.NotNil(t, ended.CanceledAt)
		require.True(t, ended.CanceledAt.Equal(decided), "decided on CCBill's cancel date: %s", ended.CanceledAt)
		require.False(t, entitledTo(t, a.alpha, alice, "ccbill:member"))

		// The member reactivates at CCBill and is rebilled.
		status, body := ccbillNoticeTo(t, a, "945280", "0001", "UserReactivation", map[string]any{"subscriptionId": ccbillProvider, "transactionId": "0912233445566778800"})
		require.Equal(t, http.StatusOK, status, body)
		next := due.Add(720 * time.Hour)
		status, body = ccbillNoticeTo(t, a, "945280", "0001", "RenewalSuccess", map[string]any{"subscriptionId": ccbillProvider, "transactionId": "0912233445566778801",
			"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": now.Format(time.DateTime), "nextRenewalDate": next.Format(time.DateOnly),
			"cardType": "VISA", "last4": "1111"})
		require.Equal(t, http.StatusOK, status, body)
		restored := onlySubscription(t, a.alpha, alice)
		require.Equal(t, billing.SubscriptionActive, restored.Status, "the rebill restores the canceled membership")
		require.True(t, entitledTo(t, a.alpha, alice, "ccbill:member"))
	})

	t.Run("OR-J38-S80/a-ccbill-cancellation-is-undone-by-reactivation-not-by-a-late-rebill", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		bob, carol := customerOf(a.bob), customerOf(authtest.NewUser(t, a.auth))
		now := a.clock.Now().UTC().Truncate(time.Second)
		paid, due := now.Add(5*24*time.Hour), now.Add(-25*time.Hour)
		land := importLegacyCCBill(t, a, now)
		land(legacyCCBillMember(bob, price, "223344556677889900", "0812233445566778802", paid))
		land(legacyCCBillMember(carol, price, "334455667788990011", "0812233445566778803", due))
		cancel := func(sub string, at time.Time) {
			t.Helper()
			status, body := ccbillNotice(t, a, "Cancellation", map[string]any{"subscriptionId": sub, "reason": "user", "source": "webAdmin", "timestamp": at.Format(time.DateTime)})
			require.Equal(t, http.StatusOK, status, body)
		}
		// Inside its paid period, a reactivation resumes it.
		cancel("0223344556677889900", now)
		canceled := onlySubscription(t, a.alpha, bob)
		require.Equal(t, billing.SubscriptionActive, canceled.Status)
		require.True(t, canceled.CancelAtPeriodEnd)
		require.Equal(t, "user", string(*canceled.EndReason), "a CCBill cancellation is its member's")
		status, body := ccbillNotice(t, a, "UserReactivation", map[string]any{"subscriptionId": "0223344556677889900", "transactionId": "0912233445566778802"})
		require.Equal(t, http.StatusOK, status, body)
		resumed := onlySubscription(t, a.alpha, bob)
		require.Equal(t, billing.SubscriptionActive, resumed.Status, "the reactivation resumes it")
		require.False(t, resumed.CancelAtPeriodEnd, "the reactivation clears period-end cancel")
		require.True(t, entitledTo(t, a.alpha, bob, "ccbill:member"))
		// CCBill dates the member's cancel a day before the paid time ran
		// out, its callback arriving after: past it, the member's cancel
		// stands, CCBill's late rebill recorded, its refund proposed, and
		// nothing restored.
		cancel("0334455667788990011", due.Add(-24*time.Hour))
		lapsed := onlySubscription(t, a.alpha, carol)
		require.Equal(t, billing.SubscriptionEnded, lapsed.Status)
		require.Equal(t, "user", string(*lapsed.EndReason))
		next := due.Add(720 * time.Hour)
		status, body = ccbillNotice(t, a, "RenewalSuccess", map[string]any{"subscriptionId": "0334455667788990011", "transactionId": "0912233445566778803",
			"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": now.Format(time.DateTime), "nextRenewalDate": next.Format(time.DateOnly),
			"cardType": "VISA", "last4": "1111"})
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, billing.SubscriptionEnded, onlySubscription(t, a.alpha, carol).Status, "a late rebill revives no member's cancel")
		require.False(t, entitledTo(t, a.alpha, carol, "ccbill:member"))
		require.EqualValues(t, 10_000_000, ccbillPayments(t, a.world, carol)["912233445566778803"])
	})

	t.Run("OR-J38-S110/a-reactivation-past-the-paid-time-is-restored-by-ccbills-next-rebill", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		dave := customerOf(authtest.NewUser(t, a.auth))
		now := a.clock.Now().UTC().Truncate(time.Second)
		due := now.Add(-25 * time.Hour)
		const ref = "0445566778899001122"
		importLegacyCCBill(t, a, now)(legacyCCBillMember(dave, price, ref[1:], "0812233445566778804", due))
		status, body := ccbillNotice(t, a, "Cancellation", map[string]any{"subscriptionId": ref, "reason": "user", "source": "webAdmin", "timestamp": due.Add(-24 * time.Hour).Format(time.DateTime)})
		require.Equal(t, http.StatusOK, status, body)
		canceled := onlySubscription(t, a.alpha, dave)
		require.Equal(t, billing.SubscriptionEnded, canceled.Status)

		// No paid time is left to resume: CCBill's next rebill is to restore it.
		status, body = ccbillNotice(t, a, "UserReactivation", map[string]any{"subscriptionId": ref, "transactionId": "0912233445566778804"})
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, billing.SubscriptionEnded, onlySubscription(t, a.alpha, dave).Status)
		unapplied := incidentsOf(t, a.alpha, incidents.ProviderUnapplied, "ccbill_reactivation", "")
		require.Len(t, unapplied, 1)
		require.Contains(t, incidentItems(t, a.alpha, unapplied[0].ID), "subscription:"+canceled.ID.UUID().String())

		status, body = ccbillNotice(t, a, "RenewalSuccess", map[string]any{"subscriptionId": ref, "transactionId": "0912233445566778805",
			"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": now.Format(time.DateTime), "nextRenewalDate": now.Add(720 * time.Hour).Format(time.DateOnly),
			"cardType": "VISA", "last4": "1111"})
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, billing.SubscriptionActive, onlySubscription(t, a.alpha, dave).Status, "the member's reactivation is restored by the rebill")
		require.True(t, entitledTo(t, a.alpha, dave, "ccbill:member"))
		closed, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", unapplied[0].ID)
		require.NoError(t, err)
		require.Equal(t, billing.IncidentResolved, closed.Status, "the rebill resolves the reactivation's incident")
	})

	t.Run("OR-J38-S166/a-ccbill-reactivation-inside-the-paid-period-revives-a-staff-cancel", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		account := fmt.Sprintf("%06d", 100000+rand.IntN(900000))
		a := ccbillWebhookWorld(t, func(w *world) {
			declareCCBillAccount(w, account, dataLink.URL())
			w.deps.ProviderEndpoints.CCBillWebhookSources = []string{"127.0.0.1/32"}
			dataLink.SetClock(w.clock.Now)
			w.posture = "full"
		})
		armDestructive(t, a, true)
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		paid := now.Add(5 * 24 * time.Hour)
		const ref = "0889900112233445566"
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, ref[1:], "0812233445566778866", paid))
		dataLink.SetStatus(ccbillmock.Status{SubscriptionID: ref, Status: 2, Recurring: true, Signup: now.Add(-25 * 24 * time.Hour), Expires: paid})

		sub := onlySubscription(t, a.alpha, alice)
		_, err := a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "staff period-end cancel"})
		require.NoError(t, err)
		canceled := onlySubscription(t, a.alpha, alice)
		require.Equal(t, billing.SubscriptionActive, canceled.Status)
		require.True(t, canceled.CancelAtPeriodEnd)
		require.NotNil(t, canceled.EndReason)
		require.Equal(t, billing.EndReasonMerchant, *canceled.EndReason)

		// Staff/API resume stays refused for a merchant cancel.
		_, err = invoke[*billing.Subscription](t.Context(), a.alpha, "ResumeSubscription", sub.ID)
		require.Error(t, err)

		// CCBill UserReactivation inside the paid period revives the staff
		// cancel cleanly and supersedes the queued provider cancel.
		status, body := ccbillNoticeTo(t, a, account, "0001", "UserReactivation", map[string]any{"subscriptionId": ref, "transactionId": "0912233445566778866"})
		require.Equal(t, http.StatusOK, status, body)
		revived := onlySubscription(t, a.alpha, alice)
		require.Equal(t, billing.SubscriptionActive, revived.Status)
		require.False(t, revived.CancelAtPeriodEnd)
		require.Nil(t, revived.EndReason)
		require.Nil(t, revived.CanceledAt)
		require.True(t, entitledTo(t, a.alpha, alice, "ccbill:member"))
		require.Empty(t, incidentsOf(t, a.alpha, incidents.ProviderUnapplied, "ccbill_reactivation", ""))

		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			return recoveryCount(t, a.world, "actions", "subscription_id = $2 AND status = 'superseded'", sub.ID.UUID()) == 1
		}, 15*time.Second, 20*time.Millisecond, "queued CCBill cancel is superseded once reactivated")
	})

	t.Run("OR-J38-S163/a-ccbill-cancellation-older-than-a-rebill-is-ignored-and-older-than-a-reactivation-is-held-for-ccbills-read", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		account := fmt.Sprintf("%06d", 100000+rand.IntN(900000))
		a := ccbillWebhookWorld(t, func(w *world) {
			declareCCBillAccount(w, account, dataLink.URL())
			w.deps.ProviderEndpoints.CCBillWebhookSources = []string{"127.0.0.1/32"}
			dataLink.SetClock(w.clock.Now)
			w.posture = "full"
		})
		armDestructive(t, a, true)
		price := ccbillMemberPrice(t, a.alpha)
		bob, carol, dave := customerOf(a.bob), customerOf(authtest.NewUser(t, a.auth)), customerOf(authtest.NewUser(t, a.auth))
		eve, frank := customerOf(authtest.NewUser(t, a.auth)), customerOf(authtest.NewUser(t, a.auth))
		now := a.clock.Now().UTC().Truncate(time.Second)
		paid, due := now.Add(5*24*time.Hour), now.Add(-25*time.Hour)
		land := importLegacyCCBill(t, a, now)
		land(legacyCCBillMember(bob, price, "223344556677889900", "0812233445566778802", paid))
		land(legacyCCBillMember(carol, price, "334455667788990011", "0812233445566778803", due))
		land(legacyCCBillMember(dave, price, "556677889900112233", "0812233445566778805", paid))
		land(legacyCCBillMember(eve, price, "667788990011223344", "0812233445566778806", paid))
		land(legacyCCBillMember(frank, price, "778899001122334455", "0812233445566778807", due))
		notice := func(event string, fields map[string]any) {
			t.Helper()
			status, body := ccbillNoticeTo(t, a, account, "0001", event, fields)
			require.Equal(t, http.StatusOK, status, body, "answered, so CCBill stops retrying it")
		}
		cancel := func(sub, reason string, at time.Time) {
			t.Helper()
			notice("Cancellation", map[string]any{"subscriptionId": sub, "reason": reason, "source": reason, "timestamp": at.Format(time.DateTime)})
		}
		subOf := func(customer billing.CustomerID) uuid.UUID { return onlySubscription(t, a.alpha, customer).ID.UUID() }
		queued := func(customer billing.CustomerID) int {
			t.Helper()
			return recoveryCount(t, a.world, "psp_reads", "subscription_id = $2 AND 'unverified' = ANY(reasons)", subOf(customer))
		}
		held := func(customer billing.CustomerID, why string) {
			t.Helper()
			sub := onlySubscription(t, a.alpha, customer)
			require.Equal(t, "unverified", subscriptionReadState(t, a.world, sub.ID), why)
			require.Nil(t, sub.CanceledAt, why)
			require.True(t, entitledTo(t, a.alpha, customer, "ccbill:member"), "a held cancel keeps access")
			require.Equal(t, 1, queued(customer), "CCBill's status read is queued")
			require.Equal(t, 1, recoveryCount(t, a.world, "subscription_changes", "subscription_id = $2 AND kind = 'status' AND decision = 'notice_disputed'", sub.ID.UUID()),
				"the held cancel is in the subscription's history, once")
			require.Zero(t, recoveryCount(t, a.world, "actions", "subscription_id = $2", sub.ID.UUID()), "nothing is canceled at CCBill")
		}
		ended := func(customer billing.CustomerID, kind, reason string) billing.Subscription {
			t.Helper()
			sub := onlySubscription(t, a.alpha, customer)
			require.Equal(t, billing.SubscriptionEnded, sub.Status)
			require.Equal(t, kind, string(*sub.EndReason), "the end keeps the kind the held notice stated where CCBill's read states none")
			require.Positive(t, recoveryCount(t, a.world, "subscription_changes", "subscription_id = $2 AND kind = 'status' AND cancel_action IS NOT NULL AND reason = $3", sub.ID.UUID(), reason), "the notice's reason is kept")
			require.Zero(t, recoveryCount(t, a.world, "subscription_changes", "subscription_id = $2 AND kind = 'status' AND cancel_action IS NOT NULL AND reason LIKE 'provider_confirmed:%'", sub.ID.UUID()), "not the read's own")
			return sub
		}

		// Carol cancels two hours ago and that post fails; CCBill rebills her
		// an hour ago and retries the cancel after. Both are CCBill's dates:
		// the cancel is stale and changes nothing.
		notice("RenewalSuccess", map[string]any{"subscriptionId": "0334455667788990011", "transactionId": "0912233445566778803",
			"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": now.Add(-time.Hour).Format(time.DateTime), "nextRenewalDate": now.Add(720 * time.Hour).Format(time.DateOnly),
			"cardType": "VISA", "last4": "1111"})
		cancel("0334455667788990011", "user", now.Add(-2*time.Hour))
		require.Equal(t, billing.SubscriptionActive, onlySubscription(t, a.alpha, carol).Status, "a cancel older than the rebill it arrives after cancels nothing")
		require.True(t, entitledTo(t, a.alpha, carol, "ccbill:member"))
		require.Zero(t, queued(carol), "no read is needed")
		require.Zero(t, recoveryCount(t, a.world, "actions", "subscription_id = $2", subOf(carol)))

		// Bob cancels and that post fails; his reactivation finds his row live,
		// and CCBill retries the cancel after it, dated before it on a clock
		// OpenRails cannot compare: the cancel is held for CCBill's read. A
		// second one finds the row already unverified and adds nothing.
		notice("UserReactivation", map[string]any{"subscriptionId": "0223344556677889900", "transactionId": "0912233445566778802"})
		cancel("0223344556677889900", "user", now.Add(-time.Hour))
		held(bob, "a cancel dated before the reactivation it arrives after is held")
		cancel("0223344556677889900", "user", now.Add(-2*time.Hour))
		held(bob, "an unverified row stays as it is")

		// Dave's cancel lands and his reactivation resumes it; an older cancel
		// CCBill retried arrives after.
		cancel("0556677889900112233", "user", now.Add(-2*time.Hour))
		require.True(t, onlySubscription(t, a.alpha, dave).CancelAtPeriodEnd, "the member's cancel keeps the paid period")
		notice("UserReactivation", map[string]any{"subscriptionId": "0556677889900112233", "transactionId": "0912233445566778805"})
		require.Equal(t, billing.SubscriptionActive, onlySubscription(t, a.alpha, dave).Status)
		cancel("0556677889900112233", "user", now.Add(-90*time.Minute))
		held(dave, "a cancel dated before the resume it arrives after is held")

		// Eve reactivates; CCBill's older failed-rebill cancel is held.
		notice("UserReactivation", map[string]any{"subscriptionId": "0667788990011223344", "transactionId": "0912233445566778806"})
		cancel("0667788990011223344", "failedRB", now.Add(-time.Hour))
		held(eve, "a failed-rebill cancel dated before the reactivation is held")

		// Frank's rebill declined; he reactivates while past due, and the
		// older cancel is held too.
		notice("RenewalFailure", map[string]any{"subscriptionId": "0778899001122334455", "transactionId": "0912233445566778807",
			"nextRetryDate": now.Add(24 * time.Hour).Format(time.DateOnly), "renewalDate": due.Format(time.DateOnly)})
		require.Equal(t, billing.SubscriptionStatus("past_due"), onlySubscription(t, a.alpha, frank).Status)
		notice("UserReactivation", map[string]any{"subscriptionId": "0778899001122334455", "transactionId": "0912233445566778808"})
		cancel("0778899001122334455", "user", now.Add(-time.Hour))
		held(frank, "a past-due row's older cancel is held")

		// CCBill's read decides: Bob rebills, Dave stopped rebilling, Eve's
		// membership is over.
		dataLink.SetStatus(ccbillmock.Status{SubscriptionID: "0223344556677889900", Status: 2, Recurring: true, Signup: now.Add(-25 * 24 * time.Hour), Expires: paid})
		dataLink.SetStatus(ccbillmock.Status{SubscriptionID: "0556677889900112233", Status: 1, Recurring: true, Signup: now.Add(-25 * 24 * time.Hour), Cancel: now.Add(-30 * time.Minute), Expires: paid})
		dataLink.SetStatus(ccbillmock.Status{SubscriptionID: "0667788990011223344", Status: 0, Recurring: true, Signup: now.Add(-25 * 24 * time.Hour), Expires: now.Add(-time.Hour)})
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		verifier := worldVerifier(a.world)
		verifier.Builder.WireClient = liveDataLink
		read := func() { drainReads(t, verifier, a.alpha.MerchantID(), psps.Items[0].ID.UUID()) }

		// Verified provider read cancellations converge locally immediately even
		// while destructive_armed=false, with zero writes to CCBill.
		armDestructive(t, a, false)
		read()
		bobSub := onlySubscription(t, a.alpha, bob)
		require.Equal(t, billing.SubscriptionActive, bobSub.Status, "CCBill says Bob rebills")
		require.Equal(t, "verified", subscriptionReadState(t, a.world, bobSub.ID), "CCBill says Bob rebills")
		require.True(t, entitledTo(t, a.alpha, bob, "ccbill:member"))
		require.Zero(t, queued(bob))
		decided, err := ccbill.ParseDate(now.Add(-30 * time.Minute).UTC().Format(time.DateOnly))
		require.NoError(t, err)
		daveEnd := ended(dave, "user", "user")
		require.NotNil(t, daveEnd.CanceledAt)
		require.True(t, daveEnd.CanceledAt.Equal(decided), "decided on CCBill's cancel date: %s", daveEnd.CanceledAt)
		require.True(t, entitledTo(t, a.alpha, dave, "ccbill:member"), "the time paid for is kept")
		ended(eve, "dunning_exhausted", "failedRB")
		require.Empty(t, dataLink.Mutations(), "nothing is written to CCBill")

		// A cancel dated after the reactivation is the member's newer word.
		a.clock.advanceTo(a.clock.Now().Add(time.Minute))
		cancel("0223344556677889900", "user", a.clock.Now().UTC().Truncate(time.Second))
		newer := onlySubscription(t, a.alpha, bob)
		require.True(t, newer.CancelAtPeriodEnd, "a newer cancel still cancels, at the end of the paid period")
		require.Equal(t, "user", string(*newer.EndReason))
	})

	t.Run("OR-J38-S48/a-notice-for-a-subscription-openrails-does-not-hold-answers-200-and-a-rebill-retries-until-it-books", func(t *testing.T) {
		a := ccbillWebhookWorld(t, func(w *world) { w.clock.advanceTo(w.clock.nextLocalMidnight(time.UTC).Add(time.Hour)) })
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		paid := now.Add(5 * 24 * time.Hour)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", paid))
		before := onlySubscription(t, a.alpha, alice)
		require.Equal(t, billing.SubscriptionActive, before.Status)
		require.Nil(t, before.CanceledAt)
		paymentsBefore, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{})
		require.NoError(t, err)
		const unknown = "0998877665544332211"
		for _, notice := range []struct {
			event  string
			fields map[string]any
		}{
			{"Cancellation", map[string]any{"reason": "user", "source": "webAdmin"}},
			{"Expiration", map[string]any{}},
			{"BillingDateChange", map[string]any{"nextRenewalDate": paid.Format(time.DateOnly)}},
			{"CustomerDataUpdate", map[string]any{}},
			{"RenewalFailure", map[string]any{"transactionId": "0912233445566779901", "nextRetryDate": paid.Format(time.DateOnly), "renewalDate": now.Format(time.DateOnly)}},
			{"UserReactivation", map[string]any{"transactionId": "0912233445566779902"}},
		} {
			t.Run(notice.event, func(t *testing.T) {
				notice.fields["subscriptionId"] = unknown
				for range 2 {
					status, body := ccbillNotice(t, a, notice.event, notice.fields)
					require.Equal(t, http.StatusOK, status, body)
					same(t, before, onlySubscription(t, a.alpha, alice))
					require.True(t, entitledTo(t, a.alpha, alice, "ccbill:member"))
					payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{})
					require.NoError(t, err)
					same(t, paymentsBefore.Items, payments.Items, "no payment is recorded")
					findings, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
					require.NoError(t, err)
					require.Empty(t, findings.Items)
				}
			})
		}
		t.Run("RenewalSuccess", func(t *testing.T) {
			bob := customerOf(a.bob)
			at := now.Add(-time.Hour)
			const transaction = "0912233445566779903"
			fields := map[string]any{"subscriptionId": unknown, "transactionId": transaction, "billedAmount": "10.00", "billedCurrencyCode": "840",
				"timestamp": at.Format(time.DateTime), "nextRenewalDate": at.Add(720 * time.Hour).Format(time.DateOnly), "cardType": "VISA", "last4": "1111"}
			for range 2 {
				status, body := ccbillNotice(t, a, "RenewalSuccess", fields)
				require.Equal(t, http.StatusInternalServerError, status, body)
				findings, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
				require.NoError(t, err)
				require.Len(t, findings.Items, 1)
				require.Equal(t, "provider_bill_unresolved", findings.Items[0].Evidence["operation"])
				require.EqualValues(t, 1, findings.Items[0].OpenItems)
				require.True(t, strings.HasPrefix(findings.Items[0].ItemKey, "ccbill:renewal:"))
				require.True(t, strings.HasSuffix(findings.Items[0].ItemKey, ":"+ccbill.TransactionID(transaction)))
				require.Equal(t, ccbill.TransactionID(transaction), findings.Items[0].Evidence["transaction_id"])
				require.Contains(t, *findings.Items[0].Action, "only while the PSP's refresh watermark (psp_sync_state) is still before the rebill")
				require.Empty(t, ccbillPayments(t, a.world, bob))
			}
			importLegacyCCBill(t, a, now)(legacyCCBillMember(bob, price, unknown[1:], "0812233445566779903", now.Add(-3*time.Hour)))
			for range 2 {
				status, body := ccbillNotice(t, a, "RenewalSuccess", fields)
				require.Equal(t, http.StatusOK, status, body)
				require.EqualValues(t, 10_000_000, ccbillPayments(t, a.world, bob)[ccbill.TransactionID(transaction)])
				payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: bob})
				require.NoError(t, err)
				require.Len(t, payments.Items, 2, "its sale and one rebill")
				findings, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
				require.NoError(t, err)
				require.Empty(t, findings.Items, "booking clears the renewal repair on every replay")
			}
		})
	})

	t.Run("OR-J38-S81/a-failed-rebill-cancel-on-a-decided-end-keeps-it-decided", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		alice, carol := customerOf(a.alice), customerOf(a.bob)
		now := a.clock.Now().UTC().Truncate(time.Second)
		due := now.Add(-time.Hour)
		// Alice canceled; Carol's end is a chargeback.
		provided, sale := legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", due)
		provided.End = &billing.DeclaredEnd{At: due, EndReason: billing.EndReasonUser}
		land := importLegacyCCBill(t, a, now)
		land(provided, sale)
		land(legacyCCBillMember(carol, price, "334455667788990011", "0812233445566778803", due))
		status, body := ccbillNotice(t, a, "Chargeback", map[string]any{"subscriptionId": "0334455667788990011", "transactionId": "0812233445566778803",
			"amount": "10.00", "currencyCode": "840", "reason": "fraud"})
		require.Equal(t, http.StatusOK, status, body)
		// A member's cancel and a chargeback are decided: CCBill's rebill
		// restores neither. Alice's book ended her, so her rebill states her
		// first terms, a cycle from the charge; Carol's bills her own.
		for _, member := range []struct {
			customer    billing.CustomerID
			sub, rebill string
			kind        string
			restored    bool
			next        time.Time
		}{{alice, ccbillProvider, "0912233445566778801", "user", false, now.Add(720 * time.Hour)},
			{carol, "0334455667788990011", "0912233445566778803", "chargeback", false, due.Add(720 * time.Hour)}} {
			require.Equal(t, member.kind, string(*onlySubscription(t, a.alpha, member.customer).EndReason))
			// CCBill then reports a failed-rebill cancel, and bills again.
			status, body := ccbillNotice(t, a, "Cancellation", map[string]any{"subscriptionId": member.sub, "reason": "failedRB", "source": "failedRB"})
			require.Equal(t, http.StatusOK, status, body)
			require.Equal(t, member.kind, string(*onlySubscription(t, a.alpha, member.customer).EndReason), "a lapse never replaces a decided end")
			status, body = ccbillNotice(t, a, "RenewalSuccess", map[string]any{"subscriptionId": member.sub, "transactionId": member.rebill,
				"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": now.Format(time.DateTime), "nextRenewalDate": member.next.Format(time.DateOnly),
				"cardType": "VISA", "last4": "1111"})
			require.Equal(t, http.StatusOK, status, body)
			after := onlySubscription(t, a.alpha, member.customer)
			if member.restored {
				require.Equal(t, billing.SubscriptionActive, after.Status, "CCBill billed the member again")
				require.True(t, entitledTo(t, a.alpha, member.customer, "ccbill:member"))
				continue
			}
			require.Equal(t, billing.SubscriptionEnded, after.Status, "%s stays ended", member.kind)
			require.Equal(t, member.kind, string(*after.EndReason))
			require.False(t, entitledTo(t, a.alpha, member.customer, "ccbill:member"))
		}
	})

	t.Run("OR-J38-S176/a-ccbill-expiration-mirrors-the-unknown-end-it-records", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", now.Add(-25*time.Hour)))
		status, body := ccbillNotice(t, a, "Expiration", map[string]any{"subscriptionId": ccbillProvider, "timestamp": now.Format(time.DateTime)})
		require.Equal(t, http.StatusOK, status, body)
		sub := onlySubscription(t, a.alpha, alice)
		require.Equal(t, billing.SubscriptionEnded, sub.Status)
		require.Equal(t, "unknown", string(*sub.EndReason), "an expiry names no cause")
		require.Equal(t, "unknown", ccbillMirroredEndReason(t, a.world), "the provider's schedule says what the subscription says")
	})

	t.Run("OR-J38-S177/a-ccbill-expiration-and-a-failed-rebill-cancel-end-the-same-in-either-order", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		expiredFirst, canceledFirst := customerOf(a.alice), customerOf(a.bob)
		now := a.clock.Now().UTC().Truncate(time.Second)
		lapsed := now.Add(-25 * time.Hour)
		land := importLegacyCCBill(t, a, now)
		land(legacyCCBillMember(expiredFirst, price, "223344556600001771", "0812233445500001771", lapsed))
		land(legacyCCBillMember(canceledFirst, price, "223344556600001772", "0812233445500001772", lapsed))
		notice := func(event, ref string, fields map[string]any) {
			t.Helper()
			fields["subscriptionId"], fields["timestamp"] = ref, now.Format(time.DateTime)
			status, body := ccbillNotice(t, a, event, fields)
			require.Equal(t, http.StatusOK, status, body)
		}
		expire := func(ref string) { notice("Expiration", ref, map[string]any{}) }
		failed := func(ref string) {
			notice("Cancellation", ref, map[string]any{"reason": "Failed Rebill", "source": "failedRB"})
		}
		deliver := func() {
			expire("0223344556600001771")
			failed("0223344556600001771")
			failed("0223344556600001772")
			expire("0223344556600001772")
		}
		ends := func() {
			t.Helper()
			for _, customer := range []billing.CustomerID{expiredFirst, canceledFirst} {
				sub := onlySubscription(t, a.alpha, customer)
				require.Equal(t, billing.SubscriptionEnded, sub.Status)
				require.Equal(t, "dunning_exhausted", string(*sub.EndReason), "CCBill states a failed rebill, whichever notice came first")
				require.False(t, entitledTo(t, a.alpha, customer, "ccbill:member"))
			}
			require.Equal(t, []string{"access_ended"}, ccbillEndedNotices(t, a.world, expiredFirst), "one end, one notice: the expiry's")
			require.Equal(t, []string{"expired"}, ccbillEndedNotices(t, a.world, canceledFirst), "one end, one notice: the failed rebill's")
		}
		deliver()
		ends()
		told := [][]string{ccbillEndedNotices(t, a.world, expiredFirst), ccbillEndedNotices(t, a.world, canceledFirst)}
		// CCBill redelivers them: nothing changes and nobody is told again.
		deliver()
		ends()
		require.Equal(t, told, [][]string{ccbillEndedNotices(t, a.world, expiredFirst), ccbillEndedNotices(t, a.world, canceledFirst)})
	})

	t.Run("OR-J38-S178/a-ccbill-expiration-on-the-expiry-day-ends-access-at-the-period-end-never-earlier", func(t *testing.T) {
		a := ccbillWebhookWorld(t, func(w *world) { w.clock.advanceTo(w.clock.nextLocalMidnight(time.UTC).Add(time.Hour)) })
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		// Paid through the end of today; CCBill expires it this morning.
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", now))
		status, body := ccbillNotice(t, a, "Expiration", map[string]any{"subscriptionId": ccbillProvider, "timestamp": now.Format(time.DateTime)})
		require.Equal(t, http.StatusOK, status, body)
		sub := onlySubscription(t, a.alpha, alice)
		require.Equal(t, billing.SubscriptionActive, sub.Status, "the paid day is kept")
		require.True(t, sub.CancelAtPeriodEnd, "the expiry is recorded, not ignored")
		require.Equal(t, "unknown", string(*sub.EndReason))
		require.True(t, sub.CurrentPeriodEndsAt.Equal(ccbillPaidThrough(now)), "paid through %s", sub.CurrentPeriodEndsAt)
		require.True(t, entitledTo(t, a.alpha, alice, "ccbill:member"))
		a.clock.advanceTo(ccbillPaidThrough(now).Add(time.Minute))
		require.False(t, entitledTo(t, a.alpha, alice, "ccbill:member"), "access ends with the paid day")
	})

	t.Run("OR-J38-S179/a-ccbill-expiration-before-its-subscription-lands-is-kept-and-applied-when-it-lands", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		fleet := quietFleet(t, a.world)
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		status, body := ccbillNotice(t, a, "Expiration", map[string]any{"subscriptionId": ccbillProvider, "timestamp": now.Format(time.DateTime)})
		require.Equal(t, http.StatusOK, status, body, "answered, so CCBill stops retrying it")
		require.Len(t, incidentsOf(t, a.alpha, incidents.OrphanUnplaced, "subscription.unknown:", ""), 1, "kept for its subscription, not dropped")

		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, ccbillStored, "0812233445566778801", now.Add(-25*time.Hour)))
		wakeJobs(t, fleet, kindPlace)
		eventually(t, func() bool { return onlySubscription(t, a.alpha, alice).Status == billing.SubscriptionEnded }, 30*time.Second, 100*time.Millisecond,
			"the kept expiry ends the membership once it lands")
		require.Equal(t, "unknown", string(*onlySubscription(t, a.alpha, alice).EndReason))
		require.False(t, entitledTo(t, a.alpha, alice, "ccbill:member"))
	})

	t.Run("OR-J38-S180/a-ccbill-cancellation-with-no-known-paid-period-keeps-access-until-ccbills-read-states-it", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		account := fmt.Sprintf("%06d", 100000+rand.IntN(900000))
		a := ccbillWebhookWorld(t, func(w *world) {
			declareCCBillAccount(w, account, dataLink.URL())
			w.deps.ProviderEndpoints.CCBillWebhookSources = []string{"127.0.0.1/32"}
			dataLink.SetClock(w.clock.Now)
			w.posture = "full"
		})
		armDestructive(t, a, true)
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		// The book lands the membership with no paid period; CCBill has not
		// been read yet.
		importCCBillBook(t, a.alpha, now, billing.DeclaredSubscription{SourceID: "legacy-" + ccbillStored, Customer: alice, Price: price, Rail: "ccbill", RailSubscriptionID: ccbillStored})
		landed := onlySubscription(t, a.alpha, alice)
		require.Nil(t, landed.CurrentPeriodEndsAt)
		entitled := entitledTo(t, a.alpha, alice, "ccbill:member")

		status, body := ccbillNoticeTo(t, a, account, "0001", "Cancellation", map[string]any{"subscriptionId": ccbillProvider, "reason": "user", "source": "webAdmin",
			"timestamp": now.Format(time.DateTime)})
		require.Equal(t, http.StatusOK, status, body)
		held := onlySubscription(t, a.alpha, alice)
		require.NotEqual(t, billing.SubscriptionEnded, held.Status, "with no paid period known, the cancel ends nothing yet")
		require.Equal(t, landed.Status, held.Status)
		require.Equal(t, "unverified", subscriptionReadState(t, a.world, held.ID), "CCBill's status read decides")
		require.Equal(t, entitled, entitledTo(t, a.alpha, alice, "ccbill:member"), "access is as it was")
		require.Zero(t, recoveryCount(t, a.world, "actions", "subscription_id = $2", held.ID.UUID()), "nothing is canceled at CCBill")

		// CCBill's read: renewal stopped, paid through ten days from now.
		paid := now.Add(10 * 24 * time.Hour)
		dataLink.SetStatus(ccbillmock.Status{SubscriptionID: ccbillProvider, Status: 1, Recurring: true, Signup: now.Add(-20 * 24 * time.Hour), Cancel: now, Expires: paid})
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		verifier := worldVerifier(a.world)
		verifier.Builder.WireClient = liveDataLink
		drainReads(t, verifier, a.alpha.MerchantID(), psps.Items[0].ID.UUID())
		read := onlySubscription(t, a.alpha, alice)
		require.Equal(t, "user", string(*read.EndReason), "CCBill's read dates the cancel inside the paid time")
		require.NotNil(t, read.CurrentPeriodEndsAt)
		require.True(t, read.CurrentPeriodEndsAt.Equal(ccbillPaidThrough(paid)), "paid through what CCBill states: %s", read.CurrentPeriodEndsAt)
		require.True(t, entitledTo(t, a.alpha, alice, "ccbill:member"), "the paid time CCBill states is kept")
		require.Empty(t, dataLink.Mutations(), "nothing is written to CCBill")
	})

	t.Run("OR-J38-S181/a-malformed-ccbill-upgrade-commits-dedupe-with-one-incident-while-a-transient-db-error-retries", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		bob := customerOf(a.bob)
		now := a.clock.Now().UTC().Truncate(time.Second)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(bob, price, "223344556677889900", "0812233445566778802", now.Add(5*24*time.Hour)))
		before := onlySubscription(t, a.alpha, bob)
		upper, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "ccbill-plus", DisplayName: "CCBill plus", Entitlements: []string{"ccbill:plus"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: upper.ID, Key: "ccbill-plus-monthly", PSP: "ccbill", FlexID: "critical-plus-flex",
			Currency: "USD", UnitAmount: ptr(decUSD(20_000_000)), BillingIntervalHours: ptr(720)})
		require.NoError(t, err)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		pspID := psps.Items[0].ID.UUID().String()
		dedupeCount := func(eventID string) int {
			t.Helper()
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(),
				"SELECT count(*) FROM "+pgx.Identifier{a.schema, "webhook_events"}.Sanitize()+" WHERE merchant_id = $1 AND op = 'webhook.ccbill.UpgradeSuccess' AND event_id = $2",
				a.alpha.MerchantID().UUID(), eventID).Scan(&n))
			return n
		}
		next := a.clock.Now().UTC().Add(720 * time.Hour)

		t.Run("malformed-with-transaction-records-one-incident-and-dedupes", func(t *testing.T) {
			const malformedTx = "0812233445566778818"
			fields := map[string]any{"originalSubscriptionId": "0223344556677889900", "subscriptionId": "0667788990011223344",
				"transactionId": malformedTx, "flexId": "critical-plus-flex", "billedInitialPrice": "not-a-number", "billedRecurringPrice": "20.00", "recurringPeriod": "30",
				"billedCurrencyCode": "840", "nextRenewalDate": next.Format(time.DateOnly)}
			for range 2 {
				status, body := ccbillNotice(t, a, "UpgradeSuccess", fields)
				require.Equal(t, http.StatusOK, status, body)
			}
			require.Equal(t, 1, dedupeCount("tx:"+ccbill.TransactionID(malformedTx)), "terminal dedupe committed for the malformed upgrade")
			require.NotContains(t, ccbillPayments(t, a.world, bob), ccbill.TransactionID(malformedTx))
			same(t, before, onlySubscription(t, a.alpha, bob))
			unbooked := incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", billing.IncidentOpen)
			require.Len(t, unbooked, 1)
			require.EqualValues(t, 1, unbooked[0].OpenItems)
			require.Equal(t, "malformed_upgrade", unbooked[0].Evidence["operation"])
			require.Equal(t, ccbill.TransactionID(malformedTx), unbooked[0].Evidence["transaction_id"])
			require.Equal(t, "ccbill:upgrade_malformed:"+pspID+":"+ccbill.TransactionID(malformedTx), unbooked[0].ItemKey)
		})

		t.Run("malformed-without-transaction-dedupes-with-no-incident", func(t *testing.T) {
			fields := map[string]any{"originalSubscriptionId": "0223344556677889900", "subscriptionId": "0667788990011223344",
				"transactionId": "", "flexId": "critical-plus-flex", "billedInitialPrice": "20.00", "billedRecurringPrice": "20.00", "recurringPeriod": "30",
				"billedCurrencyCode": "840", "nextRenewalDate": next.Format(time.DateOnly)}
			for range 2 {
				status, body := ccbillNotice(t, a, "UpgradeSuccess", fields)
				require.Equal(t, http.StatusOK, status, body)
			}
			unbooked := incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", billing.IncidentOpen)
			require.Len(t, unbooked, 1)
			require.EqualValues(t, 1, unbooked[0].OpenItems, "a malformed upgrade with no transaction reference raises no new incident")
		})

		t.Run("transient-db-error-retries-and-books-once", func(t *testing.T) {
			const tx = "0812233445566778819"
			canon := ccbill.TransactionID(tx)
			fn := pgx.Identifier{a.schema, "refuse_ccbill_upgrade_payment"}.Sanitize()
			table := pgx.Identifier{a.schema, "payments"}.Sanitize()
			_, err := a.pool.Exec(t.Context(), "CREATE FUNCTION "+fn+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'critical upgrade storage fault'; END $$; "+
				"CREATE TRIGGER critical_refuse_ccbill_upgrade BEFORE INSERT ON "+table+" FOR EACH ROW WHEN (NEW.transaction_id = '"+canon+"') EXECUTE FUNCTION "+fn+"()")
			require.NoError(t, err)

			fields := map[string]any{"originalSubscriptionId": "0223344556677889900", "subscriptionId": "0667788990011223344",
				"transactionId": tx, "flexId": "critical-plus-flex", "billedInitialPrice": "20.00", "billedRecurringPrice": "20.00", "recurringPeriod": "30",
				"billedCurrencyCode": "840", "nextRenewalDate": next.Format(time.DateOnly), "cardType": "VISA", "last4": "1111"}
			status, body := ccbillNotice(t, a, "UpgradeSuccess", fields)
			require.Equal(t, http.StatusInternalServerError, status, body)
			require.Equal(t, 0, dedupeCount("tx:"+canon), "a transient DB error must not commit terminal dedupe")
			require.NotContains(t, ccbillPayments(t, a.world, bob), canon)

			_, err = a.pool.Exec(t.Context(), "DROP TRIGGER critical_refuse_ccbill_upgrade ON "+table+"; DROP FUNCTION "+fn+"()")
			require.NoError(t, err)

			for range 2 {
				status, body = ccbillNotice(t, a, "UpgradeSuccess", fields)
				require.Equal(t, http.StatusOK, status, body)
			}
			require.Equal(t, 1, dedupeCount("tx:"+canon))
			require.EqualValues(t, 20_000_000, ccbillPayments(t, a.world, bob)[canon])
			payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: bob})
			require.NoError(t, err)
			require.Len(t, payments.Items, 2, "original sale plus one upgrade booking")
			require.True(t, entitledTo(t, a.alpha, bob, "ccbill:plus"))
			require.False(t, entitledTo(t, a.alpha, bob, "ccbill:member"))
		})
	})

	t.Run("OR-J38-S39/provider-refresh-respells-and-records-the-rebill", func(t *testing.T) {
		var feed *httptest.Server
		var rebill time.Time
		a := ccbillWebhookWorld(t, func(w *world) {
			rebill = w.clock.Now().Truncate(time.Second).Add(-24 * time.Hour)
			feed = dataLinkFeedFor(t, ccbillProvider, "0912233445566778801", rebill)
			declareCCBill(w, feed.URL)
			w.deps.ProviderEndpoints.CCBillWebhookSources = []string{"127.0.0.1/32"}
		})
		price := ccbillMemberPrice(t, a.alpha)
		customer := billing.CustomerID(uuid.New())
		importLegacyCCBill(t, a, a.clock.Now())(legacyCCBillMember(customer, price, ccbillStored, "0812233445566778801", rebill))
		fleet := quietFleet(t, a.world)
		refreshMerchant(t, fleet, a.alpha.MerchantID().UUID())
		require.Equal(t, ccbillProvider, *onlySubscription(t, a.alpha, customer).RailSubscriptionID, "the roster's spelling wins")
		payments := ccbillPayments(t, a.world, customer)
		require.EqualValues(t, 10_000_000, payments["912233445566778801"], "the pull records the rebill of the row it names: %v", payments)
	})

	t.Run("OR-J38-S40", func(t *testing.T) {
		var feed *httptest.Server
		var rebill time.Time
		a := ccbillWebhookWorld(t, func(w *world) {
			rebill = w.clock.Now().Truncate(time.Second).Add(-10 * 24 * time.Hour)
			feed = dataLinkFeedFor(t, ccbillProvider, "0912233445566778801", rebill)
			declareCCBill(w, feed.URL)
			w.deps.ProviderEndpoints.CCBillWebhookSources = []string{"127.0.0.1/32"}
		})
		price := ccbillMemberPrice(t, a.alpha)
		customer := billing.CustomerID(uuid.New())
		// The book's row, paid through a cycle past the rebill DataLink holds.
		importLegacyCCBill(t, a, a.clock.Now())(legacyCCBillMember(customer, price, ccbillStored, "0912233445566778801", rebill.Add(720*time.Hour)))
		require.Equal(t, billing.SubscriptionStatus("active"), onlySubscription(t, a.alpha, customer).Status)

		for _, pass := range []struct {
			name      string
			mode      reconcile.Mode
			mutations *reconcile.LocalMutationPolicy
		}{
			{"advisory-matches-by-identity", reconcile.ModeAdvisory, nil},
			{"enforce-without-insert-matches-by-identity", reconcile.ModeEnforce, &reconcile.LocalMutationPolicy{Overwrite: true}},
		} {
			t.Run(pass.name, func(t *testing.T) {
				run := ccbillPull(t, a.world, feed, rebill.Add(-24*time.Hour), pass.mode, pass.mutations)
				for _, f := range run.Findings {
					require.NotContains(t, []reconcile.FindingType{reconcile.FindingRemoteSubMissingLocal, reconcile.FindingLocalActiveRemoteDead, reconcile.FindingStatusMismatch},
						f.Type, "the roster names the held row: %s %s", f.Type, f.CauseKey)
				}
				sub := onlySubscription(t, a.alpha, customer)
				require.Equal(t, billing.SubscriptionStatus("active"), sub.Status)
				require.Nil(t, sub.CanceledAt)
				require.Equal(t, ccbillStored, *sub.RailSubscriptionID, "only a mirror write respells the row")
			})
		}
	})

	t.Run("OR-J38-S43/a-late-sale-on-an-invoice-paid-by-card-is-kept-for-refund", func(t *testing.T) {
		a, provider := newPaymentWorld(t, func(w *world) {
			w.deps.ProviderEndpoints = embedded.ProviderEndpoints{CCBillWebhookSources: []string{"127.0.0.1/32"}}
			m := cfgMerchant(w.cfg, "alpha")
			m.PSPs["ccbill"] = billing.CCBillPSP{ClientAccnum: "999999", Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentSandbox, Salts: map[string]string{"0000": "critical-ccbill-salt"}}.PSPConfig()
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		armDestructive(t, a, true)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "member", DisplayName: "Member", Entitlements: []string{"member:paid"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "member-monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000),
			BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "member-ccbill", PSP: "ccbill", FlexID: "critical-flex",
			Currency: "USD", UnitAmount: ptr(decUSD(10_000_000)), BillingIntervalHours: ptr(720)})
		require.NoError(t, err)
		lines := []billing.LineParams{{PriceID: price.ID}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{Lines: lines})
		require.Equal(t, http.StatusOK, status, string(raw))
		var preview billing.Preview
		require.NoError(t, json.Unmarshal(raw, &preview))
		var page billing.PSPID
		for _, option := range preview.PaymentOptions {
			if option.Rail == "ccbill" {
				page = option.PSPID
			}
		}
		require.False(t, page.IsZero(), "the card sale's FlexForm stands in for it: %s", raw)

		// Alice opens the CCBill page and leaves; once it lapses she pays by card.
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: lines, ExpectedTotal: ptr(decUSD(10_000_000)),
			Payment: &billing.PaymentParams{PSPID: &page, ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "ccbill-page"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := readCheckout(t, raw)
		require.NotNil(t, invoice.Payment.NextAction, string(raw))
		link, err := url.Parse(*invoice.Payment.NextAction.URL)
		require.NoError(t, err)
		a.clock.Advance(61 * time.Minute)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+invoice.ID.String()+"/pay", a.aliceToken, billing.PayParams{ExpectedTotal: decUSD(10_000_000), Reusable: ptr(true),
			Payment: billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}, map[string]string{"Idempotency-Key": "card-after-page"})
		require.Equal(t, http.StatusOK, status, string(raw))
		invoice = readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, invoice.Status, string(raw))
		require.NotNil(t, invoice.InvoiceID)
		card := *invoice.Payment.PaymentID

		// The page is completed after all: CCBill charged her twice and bills a
		// subscription OpenRails never took. Its sale is kept for refund, once.
		alice := customerOf(a.alice)
		sale := map[string]any{"subscriptionId": "0778899001122334455", "transactionId": "0812233445566778820", "reservationId": link.Query().Get("reservationId"),
			"flexId": "critical-flex", "username": a.alice.Username, "billedInitialPrice": "10.00", "billedRecurringPrice": "10.00", "billedCurrencyCode": "840",
			"nextRenewalDate": a.clock.Now().UTC().Add(720 * time.Hour).Format(time.DateOnly), "cardType": "VISA", "last4": "1111"}
		for range 2 {
			status, body := ccbillNotice(t, a, "NewSaleSuccess", sale)
			require.Equal(t, http.StatusOK, status, body)
			a.clock.Advance(time.Second)
		}
		paid, err := a.alpha.Invoices().Get(t.Context(), *invoice.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		require.Equal(t, card, *paid.Payment.PaymentID, "the card still pays the invoice")
		listed, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: alice})
		require.NoError(t, err)
		var held []billing.Payment
		for _, p := range listed.Items {
			if p.TransactionID == "812233445566778820" {
				held = append(held, p)
			}
		}
		require.Len(t, held, 1, "the second charge is recorded once: %+v", listed.Items)
		require.Equal(t, billing.PaymentSucceeded, held[0].Status)
		require.Equal(t, decUSD(10_000_000), held[0].Amount)
		require.Equal(t, billing.RailCCBill, *held[0].Rail)
		require.Equal(t, invoice.InvoiceID, held[0].InvoiceID)
		require.Nil(t, held[0].SubscriptionID, "the sale grants nothing")
		require.Equal(t, billing.RailStripe, onlySubscription(t, a.alpha, alice).Rail, "the card's membership is the only one")
		late := incidentsOf(t, a.alpha, incidents.ChargeUnexpected, incidents.ChargeLateInvoice, "")
		require.Len(t, late, 1)
		require.Equal(t, held[0].ID.UUID().String(), late[0].ItemKey)
		require.True(t, late[0].NeedsPerson)
		require.Contains(t, *late[0].Action, "queued refund")
		require.Empty(t, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", ""), "its refund is queued, not left to a person")
		// Its PSP declares no DataLink login: a person refunds and cancels it at CCBill.
		runToEnd(t, a.world, operationOf(t, a.world, intents.TypeRefund, held[0].ID), intents.StatusFailedTerminal)
		unbooked, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
		require.NoError(t, err)
		require.Len(t, unbooked.Items, 1, "one repair: refund and cancel the subscription at CCBill")
		require.Equal(t, intents.TypeRefund, unbooked.Items[0].Evidence["operation"])
		require.Equal(t, "0778899001122334455", unbooked.Items[0].Evidence["metadata"].(map[string]any)["rail_subscription_id"])
		require.Contains(t, *unbooked.Items[0].Action, "no DataLink credentials")
		effects := provider.effects(t)
		require.Len(t, effects, 1, "the card is never refunded for CCBill's charge")
		require.Equal(t, "charge", effects[0].Kind)
	})

	t.Run("OR-J38-S51/a-second-late-sale-on-a-closed-invoice-is-kept-for-refund-beside-the-first", func(t *testing.T) {
		t.Run("canceled", func(t *testing.T) { secondLateSale(t, true) })
		t.Run("expired", func(t *testing.T) { secondLateSale(t, false) })
	})

	t.Run("OR-J38-S52/a-late-challenge-on-an-invoice-a-late-sale-holds-is-kept-for-refund-beside-it", func(t *testing.T) {
		t.Run("closed", func(t *testing.T) { lateChallengeBesideSale(t, true) })
		t.Run("completed", func(t *testing.T) { lateChallengeBesideSale(t, false) })
	})
}

// ccbillMembership is a world whose alpha sells a monthly membership by card
// or on a CCBill FlexForm: the lines that buy it and the FlexForm's PSP.
func ccbillMembership(t *testing.T, configure ...func(*world)) (*authorityWorld, *providerLedger, []billing.LineParams, billing.PSPID) {
	t.Helper()
	a, provider := newPaymentWorld(t, append([]func(*world){func(w *world) {
		w.deps.ProviderEndpoints = embedded.ProviderEndpoints{CCBillWebhookSources: []string{"127.0.0.1/32"}}
		m := cfgMerchant(w.cfg, "alpha")
		m.PSPs["ccbill"] = billing.CCBillPSP{ClientAccnum: "999999", Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentSandbox, Salts: map[string]string{"0000": "critical-ccbill-salt"}}.PSPConfig()
		setCfgMerchant(&w.cfg, "alpha", m)
	}}, configure...)...)
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "member", DisplayName: "Member", Entitlements: []string{"member:paid"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "member-monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000),
		BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
	require.NoError(t, err)
	_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "member-ccbill", PSP: "ccbill", FlexID: "critical-flex",
		Currency: "USD", UnitAmount: ptr(decUSD(10_000_000)), BillingIntervalHours: ptr(720)})
	require.NoError(t, err)
	lines := []billing.LineParams{{PriceID: price.ID}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{Lines: lines})
	require.Equal(t, http.StatusOK, status, string(raw))
	var preview billing.Preview
	require.NoError(t, json.Unmarshal(raw, &preview))
	var page billing.PSPID
	for _, option := range preview.PaymentOptions {
		if option.Rail == "ccbill" {
			page = option.PSPID
		}
	}
	require.False(t, page.IsZero(), string(raw))
	return a, provider, lines, page
}

// ccbillReservation is the CCBill page an invoice's answer sends its customer to.
func ccbillReservation(t *testing.T, raw []byte) string {
	t.Helper()
	var result struct {
		Payment billing.PaymentState `json:"payment"`
	}
	require.NoError(t, json.Unmarshal(raw, &result))
	require.NotNil(t, result.Payment.NextAction, string(raw))
	link, err := url.Parse(*result.Payment.NextAction.URL)
	require.NoError(t, err)
	return link.Query().Get("reservationId")
}

// ccbillLateSale is CCBill's sale on the page of reservation.
func ccbillLateSale(a *authorityWorld, reservation, subscription, transaction string) map[string]any {
	return map[string]any{"subscriptionId": subscription, "transactionId": transaction, "reservationId": reservation,
		"flexId": "critical-flex", "username": a.alice.Username, "billedInitialPrice": "10.00", "billedRecurringPrice": "10.00", "billedCurrencyCode": "840",
		"nextRenewalDate": a.clock.Now().UTC().Add(720 * time.Hour).Format(time.DateOnly), "cardType": "VISA", "last4": "1111"}
}

// secondLateSale: two CCBill sales land on a checkout Alice expired (canceled)
// or that timed out, after she bought the membership by card instead.
func secondLateSale(t *testing.T, canceled bool) {
	a, provider, lines, page := ccbillMembership(t)
	armDestructive(t, a, true)

	// Alice opens a CCBill page, lets it lapse and opens another; the invoice
	// closes, and she buys the membership by card instead.
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: lines, ExpectedTotal: ptr(decUSD(10_000_000)),
		Payment: &billing.PaymentParams{PSPID: &page, ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "ccbill-page-1"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := readCheckout(t, raw)
	first := ccbillReservation(t, raw)
	a.clock.Advance(61 * time.Minute)
	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+invoice.ID.String()+"/pay", a.aliceToken, billing.PayParams{ExpectedTotal: decUSD(10_000_000),
		Payment: billing.PaymentParams{PSPID: &page, ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "ccbill-page-2"})
	require.Equal(t, http.StatusOK, status, string(raw))
	second := ccbillReservation(t, raw)
	require.NotEqual(t, first, second)
	if canceled {
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+invoice.ID.String()+"/expire", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
	} else {
		require.False(t, invoice.ExpiresAt.IsZero())
		a.clock.advanceTo(invoice.ExpiresAt.Add(time.Minute))
	}
	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: lines, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}, map[string]string{"Idempotency-Key": "card"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	bought := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, bought.Status, string(raw))

	// Both pages are completed after all. Each sale is held for refund
	// with its refund queued; the second is not refused as a duplicate.
	alice := customerOf(a.alice)
	status, body := ccbillNotice(t, a, "NewSaleSuccess", ccbillLateSale(a, first, "0778899001122334461", "0812233445566778831"))
	require.Equal(t, http.StatusOK, status, body)
	a.clock.Advance(time.Second)
	for range 2 {
		status, body = ccbillNotice(t, a, "NewSaleSuccess", ccbillLateSale(a, second, "0778899001122334462", "0812233445566778832"))
		require.Equal(t, http.StatusOK, status, body)
		a.clock.Advance(time.Second)
	}
	// The first sale replayed changes nothing either.
	status, body = ccbillNotice(t, a, "NewSaleSuccess", ccbillLateSale(a, first, "0778899001122334461", "0812233445566778831"))
	require.Equal(t, http.StatusOK, status, body)

	closed, err := a.alpha.Checkouts().Get(t.Context(), invoice.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CheckoutSessionExpired, closed.Status)
	require.Nil(t, closed.InvoiceID)
	listed, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: alice})
	require.NoError(t, err)
	held := map[string]billing.Payment{}
	for _, p := range listed.Items {
		if p.TransactionID == "812233445566778831" || p.TransactionID == "812233445566778832" {
			_, twice := held[p.TransactionID]
			require.False(t, twice, "each sale is recorded once: %+v", listed.Items)
			held[p.TransactionID] = p
		}
	}
	require.Len(t, held, 2, "both sales are recorded: %+v", listed.Items)
	for _, p := range held {
		require.Equal(t, &invoice.ID, p.CheckoutSessionID)
		require.Nil(t, p.InvoiceID)
		require.Nil(t, p.SubscriptionID, "a held sale grants nothing")
	}
	require.Equal(t, billing.RailStripe, onlySubscription(t, a.alpha, alice).Rail, "the card's membership is the only one")
	late := incidentsOf(t, a.alpha, incidents.ChargeUnexpected, incidents.ChargeLateCheckout, "")
	require.Len(t, late, 1, "late payments are one incident")
	require.Len(t, incidentItems(t, a.alpha, late[0].ID), 2, "each sale is an item to be refunded")
	require.Empty(t, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", ""), "each sale's refund is queued")
	// Its PSP declares no DataLink login: each is refunded and canceled at CCBill by a person.
	for _, p := range held {
		runToEnd(t, a.world, operationOf(t, a.world, intents.TypeRefund, p.ID), intents.StatusFailedTerminal)
	}
	unbooked, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
	require.NoError(t, err)
	require.Len(t, unbooked.Items, 1, "unbookable events are one incident")
	repairs, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", unbooked.Items[0].ID, billing.IncidentItemListParams{})
	require.NoError(t, err)
	require.Len(t, repairs.Items, 2, "each CCBill subscription is an item to be refunded and canceled")
	subscriptions := map[any]bool{}
	for _, repair := range repairs.Items {
		require.Equal(t, intents.TypeRefund, repair.Body["operation"])
		subscriptions[repair.Body["metadata"].(map[string]any)["rail_subscription_id"]] = true
	}
	require.True(t, subscriptions["0778899001122334462"], "the second sale's subscription is named")
}

// lateChallengeBesideSale: Alice lets a CCBill page lapse, pays by a card her
// bank challenges and cancels the invoice before answering it. The page's
// sale lands first; the challenge she answers after is held for refund beside
// it. elsewhere: she bought the membership by card meanwhile, so the sale is
// held on the canceled invoice; otherwise the sale completes it.
func lateChallengeBesideSale(t *testing.T, elsewhere bool) {
	a, provider, lines, page := ccbillMembership(t)
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: lines, ExpectedTotal: ptr(decUSD(10_000_000)),
		Payment: &billing.PaymentParams{PSPID: &page, ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "ccbill-page"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := readCheckout(t, raw)
	reservation := ccbillReservation(t, raw)
	a.clock.Advance(61 * time.Minute)
	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+invoice.ID.String()+"/pay", a.aliceToken, billing.PayParams{ExpectedTotal: decUSD(10_000_000), Reusable: ptr(true),
		Payment: billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242", Decline: "auth"})}}, map[string]string{"Idempotency-Key": "challenged"})
	require.Equal(t, http.StatusOK, status, string(raw))
	challenged := readCheckout(t, raw)
	require.Equal(t, billing.PaymentIntentRequiresAction, challenged.Payment.Status, string(raw))
	require.NotNil(t, challenged.Payment.NextAction, string(raw))
	intent, _, ok := strings.Cut(challenged.Payment.NextAction.Payload["client_secret"], "_secret_")
	require.True(t, ok)
	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+invoice.ID.String()+"/expire", a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	alice := customerOf(a.alice)
	if elsewhere {
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: lines, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "mastercard", Last4: "4444"})}}, map[string]string{"Idempotency-Key": "card"})
		require.Equal(t, http.StatusCreated, status, string(raw))
	}
	status, body := ccbillNotice(t, a, "NewSaleSuccess", ccbillLateSale(a, reservation, "0778899001122334471", "0812233445566778841"))
	require.Equal(t, http.StatusOK, status, body)
	a.clock.Advance(time.Second)

	// Her bank's challenge is answered after all, before the abandoned
	// payment is canceled at Stripe, and its sale runs again.
	require.True(t, provider.core.Authenticate(intent))
	rt := internalengine.Graph(a.engine).Runtime
	var operation string
	require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
		var id uuid.UUID
		if err := a.pool.QueryRow(ctx, "SELECT id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE payload->>'checkout_session_id'=$1", invoice.ID.UUID().String()).Scan(&id); err != nil {
			return err
		}
		row, err := rt.IntentRunner().ExecuteNowByID(ctx, id)
		operation = row.Status
		return err
	}))
	require.Equal(t, intents.StatusSucceeded, operation, "the challenged sale settles")

	closed, err := a.alpha.Checkouts().Get(t.Context(), invoice.ID)
	require.NoError(t, err)
	listed, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: alice})
	require.NoError(t, err)
	var sale, card []billing.Payment
	for _, p := range listed.Items {
		switch {
		case p.TransactionID == "812233445566778841":
			sale = append(sale, p)
		case p.Kind == billing.PaymentCharge && ((p.CheckoutSessionID != nil && *p.CheckoutSessionID == invoice.ID) ||
			(p.InvoiceID != nil && closed.InvoiceID != nil && *p.InvoiceID == *closed.InvoiceID)):
			card = append(card, p)
		}
	}
	require.Len(t, sale, 1, "%+v", listed.Items)
	require.Len(t, card, 1, "the challenged charge is recorded once: %+v", listed.Items)
	require.Equal(t, billing.RailStripe, *card[0].Rail)
	require.Equal(t, billing.PaymentSucceeded, card[0].Status)
	require.Equal(t, decUSD(10_000_000), card[0].Amount)
	require.Nil(t, card[0].SubscriptionID, "the held charge grants nothing")
	require.NotNil(t, closed.Payment.PaymentID)
	require.Equal(t, sale[0].ID, *closed.Payment.PaymentID, "the sale still holds the invoice")
	membership := billing.RailCCBill
	if elsewhere {
		require.Equal(t, billing.CheckoutSessionExpired, closed.Status)
		membership = billing.RailStripe
	} else {
		require.Equal(t, billing.CheckoutSessionComplete, closed.Status)
	}
	require.Equal(t, membership, onlySubscription(t, a.alpha, alice).Rail, "one membership, never the held charge's")
	subject := incidents.ChargeLateInvoice
	if elsewhere {
		subject = incidents.ChargeLateCheckout
	}
	late := incidentsOf(t, a.alpha, incidents.ChargeUnexpected, subject, "")
	require.Len(t, late, 1)
	require.Contains(t, incidentItems(t, a.alpha, late[0].ID), card[0].ID.UUID().String(), "the held charge is to be refunded")
	require.True(t, late[0].NeedsPerson)
	require.Contains(t, *late[0].Action, "queued refund")
}

// completeRoster claims the roster it reads is complete. CCBill's never does:
// it is the strongest absence evidence a pull can hold.
type completeRoster struct{ reconcile.RailFetcher }

func (c completeRoster) Unwrap() reconcile.RailFetcher { return c.RailFetcher }

func (c completeRoster) Fetch(ctx context.Context, params reconcile.FetchParams) (*reconcile.RemoteSnapshot, error) {
	snap, err := c.RailFetcher.Fetch(ctx, params)
	if snap != nil {
		snap.Coverage.SubscriptionsExhaustive = true
	}
	return snap, err
}

// ccbillPull runs alpha's CCBill provider pull over feed in mode, with the
// policy a caller may hold that the provider refresh never does.
func ccbillPull(t *testing.T, w *world, feed *httptest.Server, since time.Time, mode reconcile.Mode, mutations *reconcile.LocalMutationPolicy) *reconcile.RunResult {
	t.Helper()
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)
	dl := ccbill.NewDataLinkClient(slog.Default(), &billing.CCBillPSP{ClientAccnum: "945280", Subaccounts: []string{"0001"}, Environment: billing.EnvironmentSandbox,
		DatalinkUsername: "critical-datalink", DatalinkPassword: "critical-datalink-password"})
	dl.BaseURL = feed.URL
	engine := reconcile.NewEngine(database, internalengine.Graph(w.engine).Config, nil, map[reconcile.Provider]reconcile.RailFetcher{reconcile.ProviderCCBill: completeRoster{ccbillrail.NewFetcher(dl)}}, nil)
	engine.Now = w.clock.Now
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), w.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.Len(t, psps.Items, 1)
	binding := reconcile.PSPBinding{ID: psps.Items[0].ID.UUID(), Rail: "ccbill", AccountID: "945280"}
	var res *reconcile.RunResult
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), w.alpha.MerchantID()), func(ctx context.Context) error {
		res, err = engine.Run(ctx, reconcile.RunParams{Mode: mode, Mutations: mutations, Providers: []reconcile.Provider{reconcile.ProviderCCBill},
			PSPs: map[reconcile.Provider]reconcile.PSPBinding{reconcile.ProviderCCBill: binding}, Since: since, Until: w.clock.Now()})
		return err
	}))
	return res
}

// dataLinkCancellationFeed is CCBill's DataLink after sub was canceled at
// canceled, paid through expires: no active member, and the cancellation in
// its export.
func dataLinkCancellationFeed(t *testing.T, sub string, canceled, expires time.Time) *httptest.Server {
	t.Helper()
	mst := time.FixedZone("MST", -7*60*60)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		if r.ParseForm() != nil || r.URL.Path != "/data/main.cgi" {
			http.Error(out, "unexpected DataLink request", http.StatusBadRequest)
			return
		}
		if r.Form.Get("transactionTypes") == "ACTIVEMEMBERS" {
			return
		}
		from, errFrom := time.ParseInLocation("20060102150405", r.Form.Get("startTime"), mst)
		until, errUntil := time.ParseInLocation("20060102150405", r.Form.Get("endTime"), mst)
		if errFrom != nil || errUntil != nil {
			http.Error(out, "unbounded DataLink export", http.StatusBadRequest)
			return
		}
		if until.Sub(from) > 24*time.Hour {
			fmt.Fprint(out, "Error: Selected period is greater than 24 hours.")
			return
		}
		if !canceled.Before(from) && !canceled.After(until) {
			fmt.Fprintf(out, "\"CANCELLATION\",\"945280\",\"0001\",\"%s\",\"%s\",\"%s\",\"N\"\n", sub, expires.UTC().Format(time.DateOnly), canceled.UTC().Format(time.DateOnly))
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// dataLinkFeedFor is CCBill's DataLink holding one active membership sub,
// rebilled by txn at rebill.
func dataLinkFeedFor(t *testing.T, sub, txn string, rebill time.Time) *httptest.Server {
	t.Helper()
	mst := time.FixedZone("MST", -7*60*60)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		if r.ParseForm() != nil || r.URL.Path != "/data/main.cgi" {
			http.Error(out, "unexpected DataLink request", http.StatusBadRequest)
			return
		}
		if r.Form.Get("transactionTypes") == "ACTIVEMEMBERS" {
			fmt.Fprintf(out, "\"ACTIVEMEMBERS\",\"945280\",\"0001\",\"%s\",\"%s\",\"member\",\"member@critical.invalid\",\"1\",\"%s\",\"\"\n",
				sub, rebill.Add(-720*time.Hour).Format("2006-01-02"), rebill.Add(720*time.Hour).Format("2006-01-02"))
			return
		}
		from, errFrom := time.ParseInLocation("20060102150405", r.Form.Get("startTime"), mst)
		until, errUntil := time.ParseInLocation("20060102150405", r.Form.Get("endTime"), mst)
		if errFrom != nil || errUntil != nil {
			http.Error(out, "unbounded DataLink export", http.StatusBadRequest)
			return
		}
		if until.Sub(from) > 24*time.Hour {
			fmt.Fprint(out, "Error: Selected period is greater than 24 hours.")
			return
		}
		if !rebill.Before(from) && !rebill.After(until) {
			fmt.Fprintf(out, "REBILL,945280,0001,%s,%s,%s,10.00\n", sub, rebill.UTC().Format("2006-01-02 15:04:05"), txn)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// ccbillMirroredEndReason is the end reason alpha's one CCBill schedule
// mirrors.
func ccbillMirroredEndReason(t *testing.T, w *world) string {
	t.Helper()
	var reason *string
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT end_reason FROM "+pgx.Identifier{w.schema, "provider_schedules"}.Sanitize()+" WHERE merchant_id = $1 AND rail = 'ccbill'",
		w.alpha.MerchantID().UUID()).Scan(&reason))
	require.NotNil(t, reason)
	return *reason
}

// ccbillEndedNotices are the reasons of the subscription_ended notices
// customer was given, oldest first.
func ccbillEndedNotices(t *testing.T, w *world, customer billing.CustomerID) []string {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT data->>'reason' FROM "+pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()+
		" WHERE merchant_id = $1 AND source = 'notification' AND event_type = 'subscription_ended' AND subject_id = $2 ORDER BY position",
		w.alpha.MerchantID().UUID(), customer.String())
	require.NoError(t, err)
	reasons, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return reasons
}
