//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

func TestStripeRefreshUnreadableInvoice(t *testing.T) {
	t.Run("OR-J15-S321/an-unreadable-stripe-invoice-records-a-finding-without-stalling-refresh-progress", func(t *testing.T) {
		iw := newImportWorld(t, "stripe")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_refresh_plan", Product: "prod_refresh_plan", Amount: 1000, Interval: "month"})
		product, err := invoke[*billing.Product](t.Context(), iw.alphaRemote, "CreateProduct", billing.CreateProductParams{
			Key: "refresh-plan", DisplayName: "Refresh Plan", Entitlements: []string{"member:refresh"},
		})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{
			ProductID: product.ID, Key: "stripe-refresh-plan", PSP: "stripe", PriceID: "price_refresh_plan",
		})
		require.NoError(t, err)

		start := iw.clock.Now().Add(-10 * 24 * time.Hour)
		cusGood := iw.stripe.AddCustomer(iw.alice.Email, iw.alice.Username, nil)
		cusBad := iw.stripe.AddCustomer(iw.bob.Email, iw.bob.Username, nil)
		subGood := iw.stripe.AddSubscription(cusGood, "pm_good", "price_refresh_plan", 1000, start, start.AddDate(0, 1, 0))
		subBad := iw.stripe.AddSubscription(cusBad, "pm_bad", "price_refresh_plan", 1000, start, start.AddDate(0, 1, 0))
		goodCustID, badCustID := customerOf(iw.alice), customerOf(iw.bob)

		since := start.Add(-24 * time.Hour)
		iw.apply(t, iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}, HistorySince: &since}).ID)
		iw.converge(t, goodCustID, subGood)
		iw.converge(t, badCustID, subBad)

		rt := internalengine.Graph(iw.engine).Runtime
		mid := iw.alpha.MerchantID()
		pspID := pspIDs(t, iw.alpha)["stripe"]
		watermarkBase := iw.clock.Now()

		scoped := func(fn func(context.Context, *gen.Queries) error) {
			t.Helper()
			require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
				return fn(ctx, rt.DB.Gen(ctx))
			}))
		}
		setAppliedWatermark := func(at time.Time) {
			scoped(func(ctx context.Context, q *gen.Queries) error {
				_, err := rt.DB.DataPool().Exec(ctx, "DELETE FROM "+iw.table("psp_refresh_watermarks")+" WHERE merchant_id = $1 AND psp_id = $2 AND event_domain = 'applied_events'", mid.UUID(), pspID)
				if err != nil {
					return err
				}
				return q.UpsertPSPAppliedRefreshWatermark(ctx, gen.UpsertPSPAppliedRefreshWatermarkParams{
					MerchantID: mid.UUID(), PspID: pspID, WatermarkAt: at.UTC(),
				})
			})
		}
		appliedWatermark := func() (at time.Time) {
			scoped(func(ctx context.Context, q *gen.Queries) (err error) {
				at, err = q.GetPSPAppliedRefreshWatermark(ctx, gen.GetPSPAppliedRefreshWatermarkParams{
					MerchantID: mid.UUID(), PspID: pspID,
				})
				return err
			})
			return at.UTC()
		}
		setAppliedWatermark(watermarkBase)

		// Window 1 (t0 + 6h): renew both subBad and subGood.
		iw.clock.Advance(6 * time.Hour)
		badInvObj := iw.stripe.RenewSubscription(subBad, true)
		badInvID, _ := badInvObj["id"].(string)
		require.NotEmpty(t, badInvID)
		badChargeID := iw.stripe.LatestCharge(subBad)
		require.NotEmpty(t, badChargeID)

		iw.stripe.RenewSubscription(subGood, true)
		goodCharge1 := iw.stripe.LatestCharge(subGood)
		require.NotEmpty(t, goodCharge1)

		// Window 2 (t0 + 48h): renew subGood again in a later refresh window.
		iw.clock.Advance(42 * time.Hour)
		iw.stripe.RenewSubscription(subGood, true)
		goodCharge2 := iw.stripe.LatestCharge(subGood)
		require.NotEmpty(t, goodCharge2)

		// Advance past Window 2 so the horizon covers both windows.
		iw.clock.Advance(24 * time.Hour)

		// Corrupt badInvID so its nested lines list reports has_more=true and
		// GET /v1/invoices/<badInvID>/lines answers 404 (permanent unreadable
		// invoice).
		var corruptBad atomic.Bool
		corruptBad.Store(true)
		iw.stripe.Intercept(func(r *http.Request) bool {
			return corruptBad.Load() && (r.URL.Path == "/v1/invoices" || r.URL.Path == "/v1/subscriptions" || r.URL.Path == "/v1/invoices/"+badInvID+"/lines")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			if r.URL.Path == "/v1/invoices/"+badInvID+"/lines" {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"resource_missing","message":"No such invoice lines"}}`)),
				}, nil
			}
			resp := serve()
			if resp == nil || resp.Body == nil || resp.StatusCode != http.StatusOK {
				return resp, nil
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				return resp, err
			}
			mutated := markStripeInvoiceLinesTruncated(t, body, badInvID)
			resp.Body = io.NopCloser(bytes.NewReader(mutated))
			resp.ContentLength = int64(len(mutated))
			return resp, nil
		})

		refresh := &riverjobs.ProviderRefreshWorker{
			Rails: rt.Rails, DB: rt.DB, Config: rt.Config, Clock: iw.clock,
			Merchants: rt.Merchants, DeferDelete: rt.DeferredDeletes, Contacts: rt.Contacts,
			Batch: 24 * time.Hour, Overlap: time.Hour, Log: slog.Default(),
		}
		runRefreshToHorizon := func() {
			t.Helper()
			job := &river.Job[riverjobs.ProviderRefreshRequestArgs]{
				JobRow: &rivertype.JobRow{},
				Args:   riverjobs.ProviderRefreshRequestArgs{MerchantID: mid.UUID()},
			}
			var snooze *rivertype.JobSnoozeError
			for i := range 10 {
				err := refresh.Work(t.Context(), job)
				if err == nil {
					return
				}
				if errors.As(err, &snooze) {
					continue
				}
				require.NoError(t, err, "refresh window %d failed instead of advancing past unreadable invoice", i)
			}
			t.Fatal("provider refresh did not reach horizon within 10 windows")
		}

		// Run multi-window refresh while badInvID is unreadable.
		runRefreshToHorizon()

		// 1. Watermark advanced past Window 1 and Window 2 all the way to horizon.
		wantHorizon := iw.clock.Now().Add(-5 * time.Minute)
		require.WithinDuration(t, wantHorizon, appliedWatermark(), time.Second, "applied_events watermark must advance past the unreadable invoice to horizon")

		// 2. Healthy subscription received BOTH renewals across Window 1 and Window 2.
		goodPayments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), iw.alpha, "ListPayments", billing.PaymentListParams{CustomerID: goodCustID})
		require.NoError(t, err)
		goodTxns := map[string]bool{}
		for _, p := range goodPayments.Items {
			goodTxns[p.TransactionID] = true
		}
		require.True(t, goodTxns[goodCharge1], "healthy Window 1 renewal must be recorded despite sibling unreadable invoice")
		require.True(t, goodTxns[goodCharge2], "healthy Window 2 renewal must be recorded after watermark advances")

		// 3. Unreadable invoice was recorded as an open pull.bill.unresolved finding,
		// and no synthetic payment was created for badChargeID.
		badPayments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), iw.alpha, "ListPayments", billing.PaymentListParams{CustomerID: badCustID})
		require.NoError(t, err)
		for _, p := range badPayments.Items {
			require.NotEqual(t, badChargeID, p.TransactionID, "unreadable invoice charge must not be booked without verified bill")
		}
		openIncidents, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), iw.alpha, "ListIncidents", billing.IncidentListParams{
			Type: incidents.PullBillUnresolved, Status: billing.IncidentOpen,
		})
		require.NoError(t, err)
		var foundBad *billing.Incident
		for i := range openIncidents.Items {
			if openIncidents.Items[i].Subject == "invoice:"+badInvID {
				foundBad = &openIncidents.Items[i]
				break
			}
		}
		require.NotNil(t, foundBad, "unreadable invoice must be recorded as an open pull.bill.unresolved incident")

		// 4. Once the invoice becomes readable again, re-reading Window 1 records
		// badChargeID and auto-resolves the pull.bill.unresolved incident.
		corruptBad.Store(false)
		setAppliedWatermark(watermarkBase)
		runRefreshToHorizon()

		badPayments, err = invoke[*billing.ListPage[billing.Payment]](t.Context(), iw.alpha, "ListPayments", billing.PaymentListParams{CustomerID: badCustID})
		require.NoError(t, err)
		badRecovered := false
		for _, p := range badPayments.Items {
			if p.TransactionID == badChargeID {
				badRecovered = true
			}
		}
		require.True(t, badRecovered, "once readable again, the invoice's charge must be recorded")
		openIncidents, err = invoke[*billing.ListPage[billing.Incident]](t.Context(), iw.alpha, "ListIncidents", billing.IncidentListParams{
			Type: incidents.PullBillUnresolved, Status: billing.IncidentOpen,
		})
		require.NoError(t, err)
		for _, inc := range openIncidents.Items {
			require.NotEqual(t, "invoice:"+badInvID, inc.Subject, "readable invoice must auto-resolve its pull.bill.unresolved incident")
		}
	})
}

func markStripeInvoiceLinesTruncated(t *testing.T, body []byte, targetInvID string) []byte {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return body
	}
	truncateInv := func(inv map[string]any) {
		if inv == nil || inv["id"] != targetInvID {
			return
		}
		lines, _ := inv["lines"].(map[string]any)
		if lines == nil {
			lines = map[string]any{"object": "list", "data": []any{}}
			inv["lines"] = lines
		}
		lines["has_more"] = true
	}
	if data, ok := payload["data"].([]any); ok {
		for _, item := range data {
			obj, _ := item.(map[string]any)
			if obj == nil {
				continue
			}
			truncateInv(obj)
			if latest, ok := obj["latest_invoice"].(map[string]any); ok {
				truncateInv(latest)
			}
		}
	}
	truncateInv(payload)
	out, err := json.Marshal(payload)
	require.NoError(t, err)
	return out
}
