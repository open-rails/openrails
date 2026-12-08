package stripe

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/pspimport"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/transient"
)

type recordedRequest struct {
	Method string
	Path   string
	Query  url.Values
}

type requestRecorder struct {
	mu   sync.Mutex
	reqs []recordedRequest
}

func (r *requestRecorder) add(req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := url.Values{}
	for k, vs := range req.URL.Query() {
		q[k] = append([]string(nil), vs...)
	}
	r.reqs = append(r.reqs, recordedRequest{Method: req.Method, Path: req.URL.Path, Query: q})
}

func (r *requestRecorder) all() []recordedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedRequest(nil), r.reqs...)
}

func (r *requestRecorder) countPath(path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, req := range r.reqs {
		if req.Path == path {
			n++
		}
	}
	return n
}

func (r *requestRecorder) countPrefix(prefix string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, req := range r.reqs {
		if strings.HasPrefix(req.Path, prefix) {
			n++
		}
	}
	return n
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func newTestStripeClient(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *stripeapi.Factory, string) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	factory := stripeapi.NewFactory(stripeapi.HostRewriteTransport(srv.URL), controls.Fixed(controls.Full))
	key := "sk_test_bulk_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	return srv, factory, key
}

func makeTestSubscription(subID, cusID, pmID, priceID string, amount int64, periodStart, periodEnd time.Time) map[string]any {
	return map[string]any{
		"object":               "subscription",
		"id":                   subID,
		"status":               "active",
		"customer":             cusID,
		"currency":             "usd",
		"created":              periodStart.Unix(),
		"start_date":           periodStart.Unix(),
		"current_period_start": periodStart.Unix(),
		"current_period_end":   periodEnd.Unix(),
		"default_payment_method": map[string]any{
			"object":   "payment_method",
			"id":       pmID,
			"type":     "card",
			"customer": cusID,
			"card": map[string]any{
				"brand":     "visa",
				"last4":     "4242",
				"exp_month": 12,
				"exp_year":  2035,
			},
		},
		"items": map[string]any{
			"object":   "list",
			"has_more": false,
			"data": []map[string]any{{
				"id":                   "si_" + subID,
				"current_period_start": periodStart.Unix(),
				"current_period_end":   periodEnd.Unix(),
				"price": map[string]any{
					"object":      "price",
					"id":          priceID,
					"unit_amount": amount,
					"currency":    "usd",
				},
			}},
		},
	}
}

func makeTestCharge(chID, piID, cusID, pmID string, amount int64, created time.Time) map[string]any {
	return map[string]any{
		"object":          "charge",
		"id":              chID,
		"payment_intent":  piID,
		"customer":        cusID,
		"payment_method":  pmID,
		"amount":          amount,
		"amount_captured": amount,
		"currency":        "usd",
		"status":          "succeeded",
		"paid":            true,
		"captured":        true,
		"created":         created.Unix(),
	}
}

func makeTestInvoice(invID, subID, cusID, piID, priceID string, amount int64, created, periodStart, periodEnd time.Time) map[string]any {
	return map[string]any{
		"object":                 "invoice",
		"id":                     invID,
		"customer":               cusID,
		"currency":               "usd",
		"status":                 "paid",
		"billing_reason":         "subscription_cycle",
		"total":                  amount,
		"amount_due":             amount,
		"amount_paid":            amount,
		"amount_remaining":       0,
		"amount_paid_off_stripe": 0,
		"created":                created.Unix(),
		"status_transitions": map[string]any{
			"finalized_at": created.Unix(),
			"paid_at":      created.Unix(),
		},
		"parent": map[string]any{
			"subscription_details": map[string]any{
				"subscription": subID,
			},
		},
		"lines": map[string]any{
			"object":   "list",
			"has_more": false,
			"data": []map[string]any{{
				"id":       "il_" + invID,
				"amount":   amount,
				"quantity": 1,
				"period": map[string]any{
					"start": periodStart.Unix(),
					"end":   periodEnd.Unix(),
				},
				"pricing": map[string]any{
					"price_details": map[string]any{
						"price": priceID,
					},
				},
			}},
		},
		"payments": map[string]any{
			"object":   "list",
			"has_more": false,
			"data": []map[string]any{{
				"id":          "inpay_" + invID,
				"invoice":     invID,
				"status":      "paid",
				"currency":    "usd",
				"amount_paid": amount,
				"status_transitions": map[string]any{
					"paid_at": created.Unix(),
				},
				"payment": map[string]any{
					"type":           "payment_intent",
					"payment_intent": piID,
				},
			}},
		},
	}
}

func TestFetcherBulkFetchAvoidsNPlusOneAndJoinsInO1(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-24 * time.Hour)
	until := now
	periodStart := now.Add(-12 * time.Hour)
	periodEnd := periodStart.Add(30 * 24 * time.Hour)

	subs := []map[string]any{
		makeTestSubscription("sub_1", "cus_1", "pm_1", "price_basic", 1000, periodStart, periodEnd),
		makeTestSubscription("sub_2", "cus_2", "pm_2", "price_basic", 1000, periodStart, periodEnd),
		makeTestSubscription("sub_3", "cus_3", "pm_3", "price_basic", 1000, periodStart, periodEnd),
	}
	charges := []map[string]any{
		makeTestCharge("ch_1", "pi_1", "cus_1", "pm_1", 1000, periodStart),
		makeTestCharge("ch_2", "pi_2", "cus_2", "pm_2", 1000, periodStart),
		makeTestCharge("ch_3", "pi_3", "cus_3", "pm_3", 1000, periodStart),
	}
	draft := makeTestInvoice("in_draft", "sub_1", "cus_1", "pi_draft", "price_basic", 1000, periodStart, periodStart, periodEnd)
	draft["status"] = "draft"
	oneOff := makeTestInvoice("in_oneoff", "", "cus_1", "pi_oneoff", "price_basic", 500, periodStart, periodStart, periodEnd)
	invoices := []map[string]any{
		makeTestInvoice("in_1", "sub_1", "cus_1", "pi_1", "price_basic", 1000, periodStart, periodStart, periodEnd),
		makeTestInvoice("in_2", "sub_2", "cus_2", "pi_2", "price_basic", 1000, periodStart, periodStart, periodEnd),
		makeTestInvoice("in_3", "sub_3", "cus_3", "pi_3", "price_basic", 1000, periodStart, periodStart, periodEnd),
		draft,
		oneOff,
	}

	var rec requestRecorder
	_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		switch r.URL.Path {
		case "/v1/subscriptions":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": subs})
		case "/v1/charges":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": charges})
		case "/v1/invoices":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": invoices})
		case "/v1/refunds", "/v1/disputes":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{}})
		default:
			t.Errorf("unexpected N+1 request: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	fetcher := &Fetcher{SecretKey: key, HTTPClient: factory.ReadOnlyClient(10 * time.Second)}
	snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: until, ObservedAt: now})
	require.NoError(t, err)

	// Exact request counts: 1 list per collection, ZERO N+1 GETs.
	require.Equal(t, 1, rec.countPath("/v1/subscriptions"))
	require.Equal(t, 1, rec.countPath("/v1/charges"))
	require.Equal(t, 1, rec.countPath("/v1/invoices"))
	require.Equal(t, 1, rec.countPath("/v1/refunds"))
	require.Equal(t, 1, rec.countPath("/v1/disputes"))
	require.Equal(t, 0, rec.countPrefix("/v1/invoices/"))
	require.Equal(t, 0, rec.countPrefix("/v1/payment_intents"))
	require.Equal(t, 0, rec.countPrefix("/v1/charges/"))
	require.Len(t, rec.all(), 5)

	// Verify /v1/invoices was date-bounded and requested expansions.
	var invReq recordedRequest
	for _, req := range rec.all() {
		if req.Path == "/v1/invoices" {
			invReq = req
		}
	}
	require.Equal(t, strconv.FormatInt(since.Add(-invoiceDraftLookback).Unix(), 10), invReq.Query.Get("created[gte]"))
	require.Equal(t, strconv.FormatInt(until.Unix(), 10), invReq.Query.Get("created[lte]"))
	require.Equal(t, "100", invReq.Query.Get("limit"))
	require.Empty(t, invReq.Query.Get("subscription"))
	require.Contains(t, invReq.Query["expand[]"], "data.payments")
	require.Contains(t, invReq.Query["expand[]"], "data.amount_paid_off_stripe")

	// Verify snapshot contains all 3 subscriptions, 3 charges with O(1)-joined ProviderBill, and 3 bill facts.
	require.Len(t, snap.Subscriptions, 3)
	require.True(t, snap.Capabilities.Chargebacks)
	var matchedCharges, billFacts int
	for _, txn := range snap.Transactions {
		switch txn.Type {
		case reconcile.TransactionTypeSale:
			require.NotNil(t, txn.ProviderBill, "charge %s should be joined to its bill in O(1)", txn.TransactionID)
			bill := txn.ProviderBill.(*StripeBill)
			require.Len(t, bill.Payments, 1)
			require.Equal(t, txn.TransactionID, bill.Payments[0].ChargeID)
			require.True(t, strings.HasPrefix(bill.Payments[0].PaymentMethodRef, "pm_"))
			matchedCharges++
		case reconcile.TransactionTypeSettlement:
			billFacts++
		}
	}
	require.Equal(t, 3, matchedCharges)
	require.Equal(t, 3, billFacts)
}

func TestFetcherBulkFetchFallsBackForOutOfWindowCharge(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-24 * time.Hour)
	periodStart := now.Add(-12 * time.Hour)
	periodEnd := periodStart.Add(30 * 24 * time.Hour)

	subs := []map[string]any{
		makeTestSubscription("sub_1", "cus_1", "pm_1", "price_basic", 1000, periodStart, periodEnd),
		makeTestSubscription("sub_2", "cus_2", "pm_2", "price_basic", 1000, periodStart, periodEnd),
	}
	// Only ch_1 is in the charge window; ch_2 is outside and requires targeted fallback.
	charges := []map[string]any{
		makeTestCharge("ch_1", "pi_1", "cus_1", "pm_1", 1000, periodStart),
	}
	invoices := []map[string]any{
		makeTestInvoice("in_1", "sub_1", "cus_1", "pi_1", "price_basic", 1000, periodStart, periodStart, periodEnd),
		makeTestInvoice("in_2", "sub_2", "cus_2", "pi_2", "price_basic", 1000, periodStart, periodStart, periodEnd),
	}

	var rec requestRecorder
	_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		switch r.URL.Path {
		case "/v1/subscriptions":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": subs})
		case "/v1/charges":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": charges})
		case "/v1/invoices":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": invoices})
		case "/v1/payment_intents/pi_2":
			writeJSON(w, map[string]any{
				"object":          "payment_intent",
				"id":              "pi_2",
				"status":          "succeeded",
				"currency":        "usd",
				"amount_received": 1000,
				"latest_charge":   "ch_2",
			})
		case "/v1/charges/ch_2":
			writeJSON(w, makeTestCharge("ch_2", "pi_2", "cus_2", "pm_2", 1000, periodStart.Add(-48*time.Hour)))
		case "/v1/refunds", "/v1/disputes":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{}})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	fetcher := &Fetcher{SecretKey: key, HTTPClient: factory.ReadOnlyClient(10 * time.Second)}
	snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: now, ObservedAt: now})
	require.NoError(t, err)
	require.Equal(t, 0, rec.countPath("/v1/payment_intents/pi_1"), "in-window charge resolves without PI GET")
	require.Equal(t, 0, rec.countPath("/v1/charges/ch_1"), "in-window charge resolves without Charge GET")
	require.Equal(t, 1, rec.countPath("/v1/payment_intents/pi_2"), "out-of-window charge falls back to PI GET")
	require.Equal(t, 1, rec.countPath("/v1/charges/ch_2"), "out-of-window charge falls back to Charge GET")
	require.Len(t, snap.Subscriptions, 2)
}

func TestFetcherScopedFetchSkipsAccountWideDisputes(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-48 * time.Hour)
	periodStart := now.Add(-24 * time.Hour)
	periodEnd := periodStart.Add(30 * 24 * time.Hour)

	sub := makeTestSubscription("sub_scoped", "cus_scoped", "pm_scoped", "price_basic", 1000, periodStart, periodEnd)
	ch := makeTestCharge("ch_scoped", "pi_scoped", "cus_scoped", "pm_scoped", 1000, periodStart)
	inv := makeTestInvoice("in_scoped", "sub_scoped", "cus_scoped", "pi_scoped", "price_basic", 1000, periodStart, periodStart, periodEnd)

	for _, tc := range []struct {
		name   string
		params reconcile.FetchParams
	}{
		{
			name:   "single subscription",
			params: reconcile.FetchParams{Since: since, Until: now, ObservedAt: now, SubscriptionID: "sub_scoped", CustomerID: "cus_scoped"},
		},
		{
			name:   "single customer",
			params: reconcile.FetchParams{Since: since, Until: now, ObservedAt: now, CustomerID: "cus_scoped"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rec requestRecorder
			_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
				rec.add(r)
				switch r.URL.Path {
				case "/v1/subscriptions/sub_scoped":
					writeJSON(w, sub)
				case "/v1/subscriptions":
					writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{sub}})
				case "/v1/charges":
					writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{ch}})
				case "/v1/invoices":
					writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{inv}})
				case "/v1/refunds":
					writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{}})
				case "/v1/disputes":
					t.Errorf("scoped Fetch must NOT pull account-wide /v1/disputes")
					w.WriteHeader(http.StatusInternalServerError)
				default:
					t.Errorf("unexpected request: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
					w.WriteHeader(http.StatusNotFound)
				}
			})

			fetcher := &Fetcher{SecretKey: key, HTTPClient: factory.ReadOnlyClient(10 * time.Second)}
			snap, err := fetcher.Fetch(t.Context(), tc.params)
			require.NoError(t, err)
			require.Equal(t, 0, rec.countPath("/v1/disputes"))
			require.False(t, snap.Capabilities.Chargebacks)
			require.Equal(t, 0, rec.countPrefix("/v1/invoices/"))
			require.Equal(t, 0, rec.countPrefix("/v1/payment_intents"))
			require.Equal(t, 0, rec.countPrefix("/v1/charges/"))
			require.Len(t, snap.Subscriptions, 1)
			if tc.params.SubscriptionID != "" {
				for _, req := range rec.all() {
					if req.Path == "/v1/invoices" {
						require.Equal(t, tc.params.SubscriptionID, req.Query.Get("subscription"))
						require.Empty(t, req.Query.Get("created[gte]"), "single-sub invoice query must omit created[gte] so late-paid bills are never dropped")
						require.Empty(t, req.Query.Get("created[lte]"), "single-sub invoice query must omit created[lte]")
					}
				}
			}
		})
	}
}

func TestImportSourceRosterAndHistoryAvoidNPlusOneAndDoubleRoster(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-24 * time.Hour)
	until := now
	periodStart := now.Add(-12 * time.Hour)
	periodEnd := periodStart.Add(30 * 24 * time.Hour)

	customers := []map[string]any{
		{
			"object":  "customer",
			"id":      "cus_1",
			"email":   "a@example.com",
			"name":    "Alice",
			"created": since.Unix(),
			"invoice_settings": map[string]any{
				"default_payment_method": map[string]any{
					"object": "payment_method",
					"id":     "pm_1",
					"type":   "card",
					"card":   map[string]any{"brand": "visa", "last4": "4242", "exp_month": 12, "exp_year": 2035},
				},
			},
		},
		{
			"object":           "customer",
			"id":               "cus_2",
			"email":            "b@example.com",
			"name":             "Bob",
			"created":          since.Unix(),
			"invoice_settings": map[string]any{"default_payment_method": nil},
		},
	}
	subs := []map[string]any{
		makeTestSubscription("sub_1", "cus_1", "pm_1", "price_basic", 1000, periodStart, periodEnd),
		makeTestSubscription("sub_2", "cus_2", "pm_2", "price_basic", 1000, periodStart, periodEnd),
	}
	charges := []map[string]any{
		makeTestCharge("ch_1", "pi_1", "cus_1", "pm_1", 1000, periodStart),
		makeTestCharge("ch_2", "pi_2", "cus_2", "pm_2", 1000, periodStart),
	}
	invoices := []map[string]any{
		makeTestInvoice("in_1", "sub_1", "cus_1", "pi_1", "price_basic", 1000, periodStart, periodStart, periodEnd),
		makeTestInvoice("in_2", "sub_2", "cus_2", "pi_2", "price_basic", 1000, periodStart, periodStart, periodEnd),
	}

	var rec requestRecorder
	_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		switch r.URL.Path {
		case "/v1/customers":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": customers})
		case "/v1/subscriptions":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": subs})
		case "/v1/charges":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": charges})
		case "/v1/invoices":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": invoices})
		case "/v1/refunds":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{}})
		case "/v1/payment_methods":
			t.Errorf("Roster must NOT call /v1/payment_methods per customer")
			w.WriteHeader(http.StatusInternalServerError)
		default:
			t.Errorf("unexpected N+1 request: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	src := &importSource{fetcher: &Fetcher{SecretKey: key, HTTPClient: factory.ReadOnlyClient(10 * time.Second)}}
	roster, err := src.Roster(t.Context())
	require.NoError(t, err)
	require.Len(t, roster, 4)

	// Verify customer records consumed expanded payment methods from both customer & subscription.
	cardsByCustomer := map[string][]pspimport.CardData{}
	for _, r := range roster {
		if r.Kind == billing.PSPImportCustomer {
			data := r.Data.(pspimport.CustomerData)
			cardsByCustomer[r.Ref] = data.Cards
		}
	}
	require.Len(t, cardsByCustomer["cus_1"], 1)
	require.Equal(t, "pm_1", cardsByCustomer["cus_1"][0].MethodRef)
	require.True(t, cardsByCustomer["cus_1"][0].Primary)
	require.Len(t, cardsByCustomer["cus_2"], 1)
	require.Equal(t, "pm_2", cardsByCustomer["cus_2"][0].MethodRef)
	require.True(t, cardsByCustomer["cus_2"][0].Primary)

	history, err := src.History(t.Context(), since, until, true)
	require.NoError(t, err)
	require.Len(t, history, 2)
	for _, h := range history {
		td := h.Data.(pspimport.TransactionData)
		require.NotNil(t, td.Remote.ProviderBill, "sale %s must carry hydrated ProviderBill", h.Ref)
		require.NotEmpty(t, h.SubscriptionRef)
		require.NotEmpty(t, h.CustomerRef)
	}

	// Exact request audit across both Roster and History:
	require.Equal(t, 1, rec.countPath("/v1/customers"))
	require.Equal(t, 1, rec.countPath("/v1/subscriptions"), "History must not re-fetch StripeRoster")
	require.Equal(t, 0, rec.countPath("/v1/payment_methods"))
	require.Equal(t, 1, rec.countPath("/v1/charges"))
	require.Equal(t, 1, rec.countPath("/v1/refunds"))
	require.Equal(t, 1, rec.countPath("/v1/invoices"))
	require.Equal(t, 0, rec.countPrefix("/v1/invoices/"))
	require.Equal(t, 0, rec.countPrefix("/v1/payment_intents"))
	require.Equal(t, 0, rec.countPrefix("/v1/charges/"))
}

func TestProbeSubscriptionConsumesExpandedLatestInvoice(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	periodStart := now.Add(-24 * time.Hour)
	periodEnd := periodStart.Add(30 * 24 * time.Hour)

	chObj := makeTestCharge("ch_probe", "pi_probe", "cus_probe", "pm_probe", 1000, periodStart)
	invObj := makeTestInvoice("in_probe", "sub_probe", "cus_probe", "pi_probe", "price_basic", 1000, periodStart, periodStart, periodEnd)
	// Return payment_intent expanded with latest_charge expanded (or string IDs) — verify ZERO /v1/invoices/in_probe GET!
	invObj["payments"] = map[string]any{
		"object":   "list",
		"has_more": false,
		"data": []map[string]any{{
			"id":          "inpay_probe",
			"invoice":     "in_probe",
			"status":      "paid",
			"currency":    "usd",
			"amount_paid": 1000,
			"status_transitions": map[string]any{
				"paid_at": periodStart.Unix(),
			},
			"payment": map[string]any{
				"type": "payment_intent",
				"payment_intent": map[string]any{
					"object":          "payment_intent",
					"id":              "pi_probe",
					"status":          "succeeded",
					"currency":        "usd",
					"amount_received": 1000,
					"latest_charge":   chObj,
				},
			},
		}},
	}
	subObj := makeTestSubscription("sub_probe", "cus_probe", "pm_probe", "price_basic", 1000, periodStart, periodEnd)
	subObj["latest_invoice"] = invObj

	var rec requestRecorder
	_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		switch r.URL.Path {
		case "/v1/subscriptions/sub_probe":
			writeJSON(w, subObj)
		default:
			t.Errorf("ProbeSubscription made redundant GET: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	prober := &HTTPStripeLivenessProber{SecretKey: key, HTTPClient: factory.ReadOnlyClient(10 * time.Second)}
	liveness, err := prober.ProbeSubscription(t.Context(), "sub_probe")
	require.NoError(t, err)
	require.True(t, liveness.Found)
	require.Equal(t, "in_probe", liveness.LatestInvoiceID)
	require.NotNil(t, liveness.LatestBill)
	require.Equal(t, "in_probe", liveness.LatestBill.ID)
	require.Len(t, liveness.LatestBill.Payments, 1)
	require.Equal(t, "ch_probe", liveness.LatestBill.Payments[0].ChargeID)
	require.Equal(t, "pm_probe", liveness.LatestBill.Payments[0].PaymentMethodRef)

	reqs := rec.all()
	require.Len(t, reqs, 1, "ProbeSubscription must consume expanded latest_invoice in a single GET")
	require.Equal(t, "/v1/subscriptions/sub_probe", reqs[0].Path)
	require.Contains(t, reqs[0].Query["expand[]"], "latest_invoice")
	require.Contains(t, reqs[0].Query["expand[]"], "latest_invoice.payments")
	require.Contains(t, reqs[0].Query["expand[]"], "latest_invoice.amount_paid_off_stripe")
}

func TestCustomerPaymentStateConsumesExpandedPaymentMethods(t *testing.T) {
	var rec requestRecorder
	_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		switch r.URL.Path {
		case "/v1/customers/cus_state":
			writeJSON(w, map[string]any{
				"object": "customer",
				"id":     "cus_state",
				"invoice_settings": map[string]any{
					"default_payment_method": map[string]any{
						"object":   "payment_method",
						"id":       "pm_cus",
						"customer": "cus_state",
						"card":     map[string]any{"brand": "visa", "last4": "4242", "exp_month": 12, "exp_year": 2035, "fingerprint": "fp_cus"},
					},
				},
			})
		case "/v1/subscriptions":
			writeJSON(w, map[string]any{
				"object":   "list",
				"has_more": false,
				"data": []map[string]any{
					{
						"id": "sub_expanded",
						"default_payment_method": map[string]any{
							"object":   "payment_method",
							"id":       "pm_sub",
							"customer": "cus_state",
							"card":     map[string]any{"brand": "mastercard", "last4": "5555", "exp_month": 10, "exp_year": 2034, "fingerprint": "fp_sub"},
						},
					},
					{
						"id":                     "sub_inherits_cus",
						"default_payment_method": nil,
					},
					{
						"id":                     "sub_unexpanded",
						"default_payment_method": "pm_fallback",
					},
				},
			})
		case "/v1/payment_methods/pm_fallback":
			writeJSON(w, map[string]any{
				"object":   "payment_method",
				"id":       "pm_fallback",
				"customer": "cus_state",
				"card":     map[string]any{"brand": "amex", "last4": "0005", "exp_month": 5, "exp_year": 2033, "fingerprint": "fp_fb"},
			})
		default:
			t.Errorf("unexpected redundant GET: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	reader := &HTTPStripePaymentStateReader{SecretKey: key, HTTPClient: factory.ReadOnlyClient(10 * time.Second)}
	state, err := reader.CustomerPaymentState(t.Context(), "cus_state")
	require.NoError(t, err)
	require.Equal(t, "cus_state", state.CustomerID)
	require.Len(t, state.Subscriptions, 3)
	require.Equal(t, "pm_sub", state.Subscriptions[0].PaymentMethod.ID)
	require.Equal(t, "pm_cus", state.Subscriptions[1].PaymentMethod.ID)
	require.Equal(t, "pm_fallback", state.Subscriptions[2].PaymentMethod.ID)

	// Expanded pm_cus and pm_sub must NOT trigger GET /v1/payment_methods/{id}.
	require.Equal(t, 0, rec.countPath("/v1/payment_methods/pm_cus"))
	require.Equal(t, 0, rec.countPath("/v1/payment_methods/pm_sub"))
	require.Equal(t, 1, rec.countPath("/v1/payment_methods/pm_fallback"))
}

func TestReadEngineRenewalBoundsPaymentIntentsWithCreatedGte(t *testing.T) {
	periodStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	expectedGte := strconv.FormatInt(periodStart.Add(-renewalHistorySlack).Unix(), 10)

	var rec requestRecorder
	_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		switch r.URL.Path {
		case "/v1/payment_intents":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mid, pspID, cusID, opID, mandateID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	svc := NewAccountStripeService(mid, pspID, "acct_renewal", key)
	svc.StripeClients = factory

	params := StripeEnginePaymentParams{
		MerchantID:  mid,
		PSPID:       pspID,
		CustomerID:  cusID,
		OperationID: opID,
		Instrument: rails.EngineInstrument{
			PSPID:           pspID,
			Custodian:       models.CustodianStripe,
			CustodianID:     uuid.New(),
			RailCustomerRef: "cus_engine123",
			RailMethodRef:   "pm_engine123",
			Mandate:         &charge.Mandate{ID: mandateID, InitialTransactionID: "pi_initial123"},
		},
		AmountMinor: 1500,
		Currency:    "USD",
		Renewal: &StripeRenewal{
			Obligation:  uuid.NewString(),
			Attempt:     1,
			TermsSHA256: strings.Repeat("a", 64),
			PeriodStart: periodStart,
		},
	}

	_, found, err := svc.ReadEngineRenewal(t.Context(), params)
	require.NoError(t, err)
	require.False(t, found)

	reqs := rec.all()
	require.Len(t, reqs, 1)
	require.Equal(t, "/v1/payment_intents", reqs[0].Path)
	require.Equal(t, "cus_engine123", reqs[0].Query.Get("customer"))
	require.Equal(t, expectedGte, reqs[0].Query.Get("created[gte]"))

	// Even when PeriodStart is omitted, created[gte] is still bounded (never unbounded).
	params.Renewal.PeriodStart = time.Time{}
	_, found, err = svc.ReadEngineRenewal(t.Context(), params)
	require.NoError(t, err)
	require.False(t, found)
	reqs = rec.all()
	require.Len(t, reqs, 2)
	fallbackGte, err := strconv.ParseInt(reqs[1].Query.Get("created[gte]"), 10, 64)
	require.NoError(t, err)
	require.Greater(t, fallbackGte, int64(0))
}

func TestOversizedStripeResponsesFailWithSizeLimitError(t *testing.T) {
	oversized := bytes.Repeat([]byte("x"), int(stripeapi.MaxResponseBytes)+1024)
	_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(oversized)
	})
	client := factory.ReadOnlyClient(10 * time.Second)

	t.Run("Fetcher.StripeGet", func(t *testing.T) {
		f := &Fetcher{SecretKey: key, HTTPClient: client}
		_, _, err := f.StripeGet(t.Context(), "/v1/prices/price_big")
		require.ErrorIs(t, err, stripeapi.ErrResponseTooLarge)
	})

	t.Run("HTTPStripeLivenessProber.ProbeSubscription", func(t *testing.T) {
		p := &HTTPStripeLivenessProber{SecretKey: key, HTTPClient: client}
		_, err := p.ProbeSubscription(t.Context(), "sub_big")
		require.ErrorIs(t, err, stripeapi.ErrResponseTooLarge)
	})

	t.Run("HTTPStripeLivenessProber.ReadBill", func(t *testing.T) {
		p := &HTTPStripeLivenessProber{SecretKey: key, HTTPClient: client}
		_, err := p.ReadBill(t.Context(), "in_big")
		require.ErrorIs(t, err, stripeapi.ErrResponseTooLarge)
	})

	t.Run("HTTPStripePaymentStateReader.PaymentMethod", func(t *testing.T) {
		r := &HTTPStripePaymentStateReader{SecretKey: key, HTTPClient: client}
		_, err := r.PaymentMethod(t.Context(), "pm_big")
		require.ErrorIs(t, err, stripeapi.ErrResponseTooLarge)
	})

	t.Run("StripeCatalogService.webhookPost", func(t *testing.T) {
		svc := &StripeCatalogService{StripeClients: factory}
		ctx := merchant.WithID(t.Context(), billing.MerchantID(uuid.New()))
		_, _, err := svc.webhookPost(ctx, key, fmt.Sprintf("%s/v1/webhook_endpoints", stripeapi.APIBase), url.Values{})
		require.ErrorIs(t, err, stripeapi.ErrResponseTooLarge)
	})
}

func TestFetcherBulkFetchCoversPreWindowDraftAndDunningInvoices(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-24 * time.Hour)
	until := now
	periodEnd := now.Add(30 * 24 * time.Hour)

	// (a) Renewal invoice pre-created as draft 2h before Since, paid inside [Since, Until].
	earlyCreated := since.Add(-2 * time.Hour)
	earlyPaid := since.Add(1 * time.Hour)
	invEarly := makeTestInvoice("in_early", "sub_1", "cus_1", "pi_early", "price_basic", 1000, earlyCreated, earlyCreated, periodEnd)
	invEarly["status_transitions"] = map[string]any{"finalized_at": earlyPaid.Unix(), "paid_at": earlyPaid.Unix()}

	// (b) 14-day-old dunning invoice paid inside [Since, Until], visible via sub_2.latest_invoice.
	dunningCreated := since.Add(-14 * 24 * time.Hour)
	dunningPaid := since.Add(2 * time.Hour)
	invDunningLatest := makeTestInvoice("in_dunning_latest", "sub_2", "cus_2", "pi_dunning_latest", "price_basic", 1000, dunningCreated, dunningCreated, periodEnd)
	invDunningLatest["status_transitions"] = map[string]any{"finalized_at": dunningCreated.Unix(), "paid_at": dunningPaid.Unix()}

	// (c) 14-day-old Smart-Retry invoice paid inside [Since, Until], NOT in /v1/invoices
	// and NOT sub_3.latest_invoice (resolved via /v1/invoice_payments -> ReadBill).
	invDunningOlder := makeTestInvoice("in_dunning_older", "sub_3", "cus_3", "pi_dunning_older", "price_basic", 1000, dunningCreated, dunningCreated, periodEnd)
	invDunningOlder["status_transitions"] = map[string]any{"finalized_at": dunningCreated.Unix(), "paid_at": dunningPaid.Unix()}

	sub1 := makeTestSubscription("sub_1", "cus_1", "pm_1", "price_basic", 1000, earlyCreated, periodEnd)
	sub2 := makeTestSubscription("sub_2", "cus_2", "pm_2", "price_basic", 1000, dunningCreated, periodEnd)
	sub2["latest_invoice"] = invDunningLatest
	sub3 := makeTestSubscription("sub_3", "cus_3", "pm_3", "price_basic", 1000, dunningCreated, periodEnd)

	charges := []map[string]any{
		makeTestCharge("ch_early", "pi_early", "cus_1", "pm_1", 1000, earlyPaid),
		makeTestCharge("ch_dunning_latest", "pi_dunning_latest", "cus_2", "pm_2", 1000, dunningPaid),
		makeTestCharge("ch_dunning_older", "pi_dunning_older", "cus_3", "pm_3", 1000, dunningPaid),
	}

	var rec requestRecorder
	_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		switch r.URL.Path {
		case "/v1/subscriptions":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{sub1, sub2, sub3}})
		case "/v1/charges":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": charges})
		case "/v1/invoices":
			// Only return invoices created >= created[gte]; invEarly qualifies because
			// created[gte] = Since - 48h, while 14-day-old dunning invoices do not.
			gte, _ := strconv.ParseInt(r.URL.Query().Get("created[gte]"), 10, 64)
			var data []any
			if earlyCreated.Unix() >= gte {
				data = append(data, invEarly)
			}
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": data})
		case "/v1/invoice_payments":
			if r.URL.Query().Get("payment[type]") == "payment_intent" && r.URL.Query().Get("payment[payment_intent]") == "pi_dunning_older" {
				writeJSON(w, map[string]any{
					"object":   "list",
					"has_more": false,
					"data": []map[string]any{{
						"id":      "inpay_older",
						"invoice": "in_dunning_older",
						"status":  "paid",
						"payment": map[string]any{"type": "payment_intent", "payment_intent": "pi_dunning_older"},
					}},
				})
				return
			}
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{}})
		case "/v1/invoices/in_dunning_older":
			writeJSON(w, invDunningOlder)
		case "/v1/refunds", "/v1/disputes":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{}})
		default:
			t.Errorf("unexpected request: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	fetcher := &Fetcher{SecretKey: key, HTTPClient: factory.ReadOnlyClient(10 * time.Second)}
	snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: until, ObservedAt: now})
	require.NoError(t, err)

	billsByCharge := map[string]string{}
	for _, txn := range snap.Transactions {
		if txn.Type == reconcile.TransactionTypeSale && txn.ProviderBill != nil {
			billsByCharge[txn.TransactionID] = txn.ProviderBill.(*StripeBill).ID
		}
	}
	require.Equal(t, "in_early", billsByCharge["ch_early"], "invoice created 2h before Since must be reconciled")
	require.Equal(t, "in_dunning_latest", billsByCharge["ch_dunning_latest"], "14-day-old dunning latest_invoice paid in window must be reconciled")
	require.Equal(t, "in_dunning_older", billsByCharge["ch_dunning_older"], "14-day-old Smart-Retry invoice must be resolved via invoice_payments")
	require.Equal(t, 1, rec.countPath("/v1/invoice_payments"), "only the unmatched dunning charge should query /v1/invoice_payments")
	require.Equal(t, 0, rec.countPrefix("/v1/payment_intents"), "charges already in window resolve in O(1) without PI GETs")
}

func TestImportSourceHistoryCoversDraftLookbackDunningAndCrossWindowRefund(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-24 * time.Hour)
	until := now
	periodEnd := now.Add(30 * 24 * time.Hour)

	earlyCreated := since.Add(-2 * time.Hour)
	earlyPaid := since.Add(1 * time.Hour)
	dunningCreated := since.Add(-14 * 24 * time.Hour)
	dunningPaid := since.Add(2 * time.Hour)
	prevChargeAt := since.Add(-10 * 24 * time.Hour)
	refundAt := since.Add(3 * time.Hour)

	invEarly := makeTestInvoice("in_early", "sub_1", "cus_1", "pi_early", "price_basic", 1000, earlyCreated, earlyCreated, periodEnd)
	invDunning := makeTestInvoice("in_dunning", "sub_2", "cus_2", "pi_dunning", "price_basic", 1000, dunningCreated, dunningCreated, periodEnd)
	invPrev := makeTestInvoice("in_prev", "sub_3", "cus_3", "pi_prev", "price_basic", 1000, prevChargeAt, prevChargeAt, periodEnd)

	charges := []map[string]any{
		makeTestCharge("ch_early", "pi_early", "cus_1", "pm_1", 1000, earlyPaid),
		makeTestCharge("ch_dunning", "pi_dunning", "cus_2", "pm_2", 1000, dunningPaid),
	}
	refunds := []map[string]any{
		{
			"object":         "refund",
			"id":             "re_cross",
			"charge":         "ch_prev",
			"payment_intent": "pi_prev",
			"amount":         1000,
			"currency":       "usd",
			"status":         "succeeded",
			"created":        refundAt.Unix(),
		},
	}

	_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/charges":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": charges})
		case "/v1/refunds":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": refunds})
		case "/v1/invoices":
			gte, _ := strconv.ParseInt(r.URL.Query().Get("created[gte]"), 10, 64)
			var data []any
			if earlyCreated.Unix() >= gte {
				data = append(data, invEarly)
			}
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": data})
		case "/v1/charges/ch_prev":
			writeJSON(w, makeTestCharge("ch_prev", "pi_prev", "cus_3", "pm_3", 1000, prevChargeAt))
		case "/v1/invoice_payments":
			switch r.URL.Query().Get("payment[payment_intent]") {
			case "pi_dunning":
				writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []map[string]any{{"id": "inpay_dun", "invoice": "in_dunning", "status": "paid"}}})
			case "pi_prev":
				writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []map[string]any{{"id": "inpay_prev", "invoice": "in_prev", "status": "paid"}}})
			default:
				writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{}})
			}
		case "/v1/invoices/in_dunning":
			writeJSON(w, invDunning)
		case "/v1/invoices/in_prev":
			writeJSON(w, invPrev)
		default:
			t.Errorf("unexpected request: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// Fresh importSource (simulating a resumed window with empty billOf).
	src := &importSource{fetcher: &Fetcher{SecretKey: key, HTTPClient: factory.ReadOnlyClient(10 * time.Second)}}
	recs, err := src.History(t.Context(), since, until, true)
	require.NoError(t, err)
	require.Len(t, recs, 3)

	byRef := map[string]rails.ImportRecord{}
	for _, r := range recs {
		byRef[r.Ref] = r
	}
	require.Equal(t, "sub_1", byRef["ch_early"].SubscriptionRef)
	require.NotNil(t, byRef["ch_early"].Data.(pspimport.TransactionData).Remote.ProviderBill)
	require.Equal(t, "sub_2", byRef["ch_dunning"].SubscriptionRef)
	require.NotNil(t, byRef["ch_dunning"].Data.(pspimport.TransactionData).Remote.ProviderBill)
	require.Equal(t, "cus_3", byRef["re_cross"].CustomerRef, "cross-window refund must resolve CustomerRef")
	require.Equal(t, "sub_3", byRef["re_cross"].SubscriptionRef, "cross-window refund must resolve SubscriptionRef")
}

func TestImportSourceRosterCardFallbacks(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	periodEnd := now.Add(30 * 24 * time.Hour)

	customers := []map[string]any{
		{
			"object":  "customer",
			"id":      "cus_expanded",
			"email":   "exp@example.com",
			"created": now.Unix(),
			"invoice_settings": map[string]any{
				"default_payment_method": map[string]any{
					"object": "payment_method",
					"id":     "pm_exp",
					"type":   "card",
					"card":   map[string]any{"brand": "visa", "last4": "1111", "exp_month": 12, "exp_year": 2035},
				},
			},
		},
		{
			"object":           "customer",
			"id":               "cus_unexpanded",
			"email":            "str@example.com",
			"created":          now.Unix(),
			"invoice_settings": map[string]any{"default_payment_method": "pm_str"},
		},
		{
			"object":           "customer",
			"id":               "cus_setup_only",
			"email":            "setup@example.com",
			"created":          now.Unix(),
			"invoice_settings": map[string]any{"default_payment_method": nil},
		},
	}
	subUnexp := makeTestSubscription("sub_unexp", "cus_unexpanded", "pm_str", "price_basic", 1000, now, periodEnd)
	subUnexp["default_payment_method"] = "pm_str"

	var rec requestRecorder
	_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		switch r.URL.Path {
		case "/v1/customers":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": customers})
		case "/v1/subscriptions":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{subUnexp}})
		case "/v1/payment_methods/pm_str":
			writeJSON(w, map[string]any{
				"object": "payment_method",
				"id":     "pm_str",
				"type":   "card",
				"card":   map[string]any{"brand": "mastercard", "last4": "2222", "exp_month": 6, "exp_year": 2034},
			})
		case "/v1/payment_methods":
			require.Equal(t, "cus_setup_only", r.URL.Query().Get("customer"), "only customers without default PM should sweep /v1/payment_methods")
			writeJSON(w, map[string]any{
				"object":   "list",
				"has_more": false,
				"data": []map[string]any{{
					"object": "payment_method",
					"id":     "pm_setup",
					"type":   "card",
					"card":   map[string]any{"brand": "amex", "last4": "3333", "exp_month": 9, "exp_year": 2033},
				}},
			})
		default:
			t.Errorf("unexpected request: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	src := &importSource{fetcher: &Fetcher{SecretKey: key, HTTPClient: factory.ReadOnlyClient(10 * time.Second)}}
	roster, err := src.Roster(t.Context())
	require.NoError(t, err)

	cardsByCustomer := map[string][]pspimport.CardData{}
	for _, r := range roster {
		if r.Kind == billing.PSPImportCustomer {
			cardsByCustomer[r.Ref] = r.Data.(pspimport.CustomerData).Cards
		}
	}
	require.Len(t, cardsByCustomer["cus_expanded"], 1)
	require.Equal(t, "pm_exp", cardsByCustomer["cus_expanded"][0].MethodRef)
	require.Len(t, cardsByCustomer["cus_unexpanded"], 1)
	require.Equal(t, "pm_str", cardsByCustomer["cus_unexpanded"][0].MethodRef)
	require.Len(t, cardsByCustomer["cus_setup_only"], 1)
	require.Equal(t, "pm_setup", cardsByCustomer["cus_setup_only"][0].MethodRef)

	require.Equal(t, 1, rec.countPath("/v1/payment_methods/pm_str"), "unexpanded PM string must be fetched once and deduped across customer & sub")
	require.Equal(t, 1, rec.countPath("/v1/payment_methods"), "only cus_setup_only should fall back to /v1/payment_methods")
}

func TestReadEngineRenewalUsesPreviousPeriodEndOnRecoveryRenewal(t *testing.T) {
	day0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	day35 := day0.Add(35 * 24 * time.Hour)
	day65 := day35.Add(30 * 24 * time.Hour)

	payload := subscriptions.SubscriptionCollectionPayload{
		OrderReference:    uuid.NewString(),
		Attempt:           2,
		PreviousPeriodEnd: day0,
		Renewal: subscriptions.RenewalTerms{
			PriceID:     uuid.New(),
			ProductID:   uuid.New(),
			Amount:      15000000,
			Currency:    "USD",
			PeriodStart: day35,
			PeriodEnd:   day65,
		},
	}
	renewal, err := subscriptions.NewStripeRenewal(payload)
	require.NoError(t, err)
	require.True(t, renewal.PreviousPeriodEnd.Equal(day0))
	require.True(t, renewal.PeriodStart.Equal(day35))

	var rec requestRecorder
	_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{}})
	})

	mid, pspID, cusID, opID, mandateID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	svc := NewAccountStripeService(mid, pspID, "acct_recovery", key)
	svc.StripeClients = factory

	params := StripeEnginePaymentParams{
		MerchantID:  mid,
		PSPID:       pspID,
		CustomerID:  cusID,
		OperationID: opID,
		Instrument: rails.EngineInstrument{
			PSPID:           pspID,
			Custodian:       models.CustodianStripe,
			CustodianID:     uuid.New(),
			RailCustomerRef: "cus_recovery123",
			RailMethodRef:   "pm_recovery123",
			Mandate:         &charge.Mandate{ID: mandateID, InitialTransactionID: "pi_initial123"},
		},
		AmountMinor: 1500,
		Currency:    "USD",
		Renewal:     &renewal,
	}

	_, found, err := svc.ReadEngineRenewal(t.Context(), params)
	require.NoError(t, err)
	require.False(t, found)

	reqs := rec.all()
	require.Len(t, reqs, 1)
	gotGte, err := strconv.ParseInt(reqs[0].Query.Get("created[gte]"), 10, 64)
	require.NoError(t, err)
	require.Equal(t, day0.Add(-renewalHistorySlack).Unix(), gotGte, "recovery renewal must bound created[gte] by PreviousPeriodEnd - 7d, not PeriodStart")
}

func TestFetcherListRawHalvesLimitOnOversizedPage(t *testing.T) {
	items := []map[string]any{
		{"id": "ch_1", "pad": strings.Repeat("a", 120)},
		{"id": "ch_2", "pad": strings.Repeat("b", 120)},
		{"id": "ch_3", "pad": strings.Repeat("c", 120)},
		{"id": "ch_4", "pad": strings.Repeat("d", 120)},
	}
	var limitsSeen []int
	_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		limitsSeen = append(limitsSeen, limit)
		after := r.URL.Query().Get("starting_after")
		start := 0
		if after != "" {
			for i, it := range items {
				if it["id"] == after {
					start = i + 1
					break
				}
			}
		}
		end := min(len(items), start+limit)
		writeJSON(w, map[string]any{
			"object":   "list",
			"has_more": end < len(items),
			"data":     items[start:end],
		})
	})

	fetcher := &Fetcher{
		SecretKey:            key,
		HTTPClient:           factory.ReadOnlyClient(10 * time.Second),
		PageLimit:            4,
		maxListResponseBytes: 420,
	}
	got, err := fetcher.listRaw(t.Context(), "/v1/charges", reconcile.FetchParams{}, nil)
	require.NoError(t, err)
	require.Len(t, got, 4)
	require.Equal(t, []int{4, 2, 2}, limitsSeen, "oversized page should halve limit from 4 to 2 and paginate cleanly")
}

func TestCreateEnginePaymentClassifiesPreDispatchRateLimitAsNotDispatched(t *testing.T) {
	var postCount int
	_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postCount++
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
	})

	mid, pspID := uuid.New(), uuid.New()
	ctx := merchant.WithID(t.Context(), billing.MerchantID(mid))

	// Put the account in a long backoff via a prior read.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, stripeapi.APIBase+"/v1/customers", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := factory.ReadOnlyClient(10 * time.Second).Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, stripeapi.ErrRateLimited)

	// Now CreateEnginePayment is rejected before a byte is sent -> ErrNotDispatched.
	svc := NewAccountStripeService(mid, pspID, "acct_ratelimit", key)
	svc.StripeClients = factory
	_, err = svc.CreateEnginePayment(ctx, enginePayment(mid, pspID))
	require.ErrorIs(t, err, charge.ErrNotDispatched)
	require.Equal(t, 0, postCount, "pre-dispatch rate limit must not send POST /v1/payment_intents")
}

func TestFetcherRecordsUnreadableInvoiceWithoutStallingWindow(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-24 * time.Hour)
	until := now
	periodEnd := now.Add(30 * 24 * time.Hour)

	invGood := makeTestInvoice("in_good", "sub_good", "cus_good", "pi_good", "price_basic", 1000, since.Add(time.Hour), since.Add(time.Hour), periodEnd)
	invBad := makeTestInvoice("in_bad", "sub_bad", "cus_bad", "pi_bad", "price_basic", 1000, since.Add(2*time.Hour), since.Add(2*time.Hour), periodEnd)
	invBad["lines"] = map[string]any{"object": "list", "has_more": true, "data": []any{}}

	subGood := makeTestSubscription("sub_good", "cus_good", "pm_good", "price_basic", 1000, since, periodEnd)
	subBad := makeTestSubscription("sub_bad", "cus_bad", "pm_bad", "price_basic", 1000, since, periodEnd)
	subDunningBad := makeTestSubscription("sub_dunning_bad", "cus_dunning_bad", "pm_dunning_bad", "price_basic", 1000, since.Add(-14*24*time.Hour), periodEnd)

	charges := []map[string]any{
		makeTestCharge("ch_good", "pi_good", "cus_good", "pm_good", 1000, since.Add(time.Hour)),
		makeTestCharge("ch_bad", "pi_bad", "cus_bad", "pm_bad", 1000, since.Add(2*time.Hour)),
		makeTestCharge("ch_dunning_bad", "pi_dunning_bad", "cus_dunning_bad", "pm_dunning_bad", 1000, since.Add(3*time.Hour)),
	}

	_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/subscriptions":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{subGood, subBad, subDunningBad}})
		case "/v1/charges":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": charges})
		case "/v1/invoices":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{invGood, invBad}})
		case "/v1/invoices/in_bad/lines":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"resource_missing","message":"no lines"}}`))
		case "/v1/invoice_payments":
			if r.URL.Query().Get("payment[payment_intent]") == "pi_dunning_bad" {
				writeJSON(w, map[string]any{
					"object":   "list",
					"has_more": false,
					"data": []map[string]any{{
						"id":      "inpay_dunning_bad",
						"invoice": "in_dunning_bad",
						"status":  "paid",
						"payment": map[string]any{"type": "payment_intent", "payment_intent": "pi_dunning_bad"},
					}},
				})
				return
			}
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{}})
		case "/v1/invoices/in_dunning_bad":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"resource_missing","message":"no invoice"}}`))
		case "/v1/refunds", "/v1/disputes":
			writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{}})
		default:
			t.Errorf("unexpected request: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	fetcher := &Fetcher{SecretKey: key, HTTPClient: factory.ReadOnlyClient(10 * time.Second)}
	snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: until, ObservedAt: now})
	require.NoError(t, err)

	billsByCharge := map[string]string{}
	for _, txn := range snap.Transactions {
		if txn.Type == reconcile.TransactionTypeSale && txn.ProviderBill != nil {
			billsByCharge[txn.TransactionID] = txn.ProviderBill.(*StripeBill).ID
		}
	}
	require.Equal(t, "in_good", billsByCharge["ch_good"], "healthy invoice in the same window must still hydrate")
	require.NotContains(t, billsByCharge, "ch_bad")
	require.NotContains(t, billsByCharge, "ch_dunning_bad")

	unreadableByInv := map[string]reconcile.UnreadableBill{}
	for _, u := range snap.UnreadableBills {
		unreadableByInv[u.InvoiceID] = u
	}
	require.Len(t, unreadableByInv, 2)
	require.Equal(t, "sub_bad", unreadableByInv["in_bad"].SubscriptionID)
	require.Equal(t, []string{"ch_bad"}, unreadableByInv["in_bad"].ChargeIDs)
	require.Equal(t, []string{"ch_dunning_bad"}, unreadableByInv["in_dunning_bad"].ChargeIDs)
}

func TestFetcherAbortsOnTransientOrAuthInvoiceErrors(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-24 * time.Hour)
	until := now
	periodEnd := now.Add(30 * 24 * time.Hour)

	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{name: "transient_503", status: http.StatusServiceUnavailable, want: transient.ErrUnavailable},
		{name: "timeout_408", status: http.StatusRequestTimeout, want: transient.ErrUnavailable},
		{name: "auth_401", status: http.StatusUnauthorized, want: rails.ErrKeyRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv := makeTestInvoice("in_fail", "sub_1", "cus_1", "pi_1", "price_basic", 1000, since.Add(time.Hour), since.Add(time.Hour), periodEnd)
			inv["lines"] = map[string]any{"object": "list", "has_more": true, "data": []any{}}
			sub := makeTestSubscription("sub_1", "cus_1", "pm_1", "price_basic", 1000, since, periodEnd)
			ch := makeTestCharge("ch_1", "pi_1", "cus_1", "pm_1", 1000, since.Add(time.Hour))

			_, factory, key := newTestStripeClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/subscriptions":
					writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{sub}})
				case "/v1/charges":
					writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{ch}})
				case "/v1/invoices":
					writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{inv}})
				case "/v1/invoices/in_fail/lines":
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(`{"error":{"message":"unavailable"}}`))
				default:
					writeJSON(w, map[string]any{"object": "list", "has_more": false, "data": []any{}})
				}
			})

			fetcher := &Fetcher{SecretKey: key, HTTPClient: factory.ReadOnlyClient(10 * time.Second)}
			_, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: until, ObservedAt: now})
			require.ErrorIs(t, err, tc.want, "transient and auth errors must abort Fetch rather than recording an unreadable invoice finding")
		})
	}
}
