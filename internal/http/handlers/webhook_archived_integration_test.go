//go:build integration

package handlers

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/rails"
	ccbillrail "github.com/open-rails/openrails/internal/rails/ccbill"
	nmirail "github.com/open-rails/openrails/internal/rails/nmi"
	striperail "github.com/open-rails/openrails/internal/rails/stripe"
)

type webhookSpyTransport struct {
	calls atomic.Int32
}

func (s *webhookSpyTransport) RoundTrip(*http.Request) (*http.Response, error) {
	s.calls.Add(1)
	return nil, fmt.Errorf("unexpected outbound provider call during archived PSP webhook")
}

func signStripeWebhookHeader(secret string, ts time.Time, body []byte) string {
	tStr := strconv.FormatInt(ts.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(tStr + "."))
	mac.Write(body)
	return "t=" + tStr + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

func signNMIWebhookHeader(secret, nonce string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(nonce + "."))
	mac.Write(body)
	return "t=" + nonce + ",s=" + hex.EncodeToString(mac.Sum(nil))
}

func TestWebhooksForArchivedPSPsReturnIgnoredWithZeroOutboundCalls(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "wh_arch_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, environment, status) VALUES ($1, $2, 'test', 'active')`, mid.UUID(), "wh-arch-"+uuid.NewString()[:8])
	require.NoError(t, err)

	stripeSecret := "whsec_archived_stripe_test"
	nmiSecret := "nmi_wh_archived_secret"
	ccbillToken := "ccbill-archived-webhook-token-0123456789"

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "WH Arch"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"stripe": {
				Value: merchantdocs.PSP{
					Rail:        "stripe",
					Environment: "test",
					AccountID:   "acct_wh_arch_1",
					Archived:    true,
					Secrets: map[string]string{
						"secret_key":             "sk_test_wh_arch_1",
						"webhook_signing_secret": stripeSecret,
					},
				},
			},
			"nmi": {
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "test",
					AccountID:   "gw_wh_arch_1",
					Archived:    true,
					Secrets: map[string]string{
						"security_key":           "nmi_sec_wh_arch_1",
						"webhook_signing_secret": nmiSecret,
					},
				},
			},
			"ccbill": {
				Value: merchantdocs.PSP{
					Rail:        "ccbill",
					Environment: "sandbox",
					AccountID:   "945280",
					Archived:    true,
					Settings:    map[string]any{"subaccounts": []string{"0001"}, "default_subaccount": "0001"},
					Secrets: map[string]string{
						"salt.0001":     "ccbill_salt_arch_1",
						"webhook_token": ccbillToken,
					},
				},
			},
		},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)

	svc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	svc.WithRails(rails.DefaultStatic())
	cache.SetSync(svc.SyncConfig)
	_, err = cache.Reload(ctx, mid)
	require.NoError(t, err)

	spyTransport := &webhookSpyTransport{}
	stripeFactory := stripeapi.NewFactory(spyTransport, controls.Fixed(controls.Full))
	reg := rails.NewRegistry(
		striperail.New(striperail.Deps{
			MerchantsFn:   func() *merchants.Service { return svc },
			StripeClients: stripeFactory,
			Log:           logger,
		}),
		nmirail.New(nmirail.Deps{
			DB:          database,
			MerchantsFn: func() *merchants.Service { return svc },
			NMIClients:  &nmirail.NMIFactory{Transport: spyTransport, Log: logger},
			Log:         logger,
		}),
		ccbillrail.New(ccbillrail.Deps{
			DB:             database,
			MerchantsFn:    func() *merchants.Service { return svc },
			WebhookSources: []string{"127.0.0.1/32"},
			Log:            logger,
		}),
	)

	// WebhookDispatcher is intentionally nil: if an archived webhook ever
	// reached dispatch, the handler would return 500 instead of 200 ignored.
	state := &app.Runtime{
		Config:    &billing.Config{},
		DB:        database,
		Merchants: svc,
		Rails:     reg,
		Log:       logger,
	}

	assertIgnored := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		var receipt WebhookReceipt
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &receipt))
		require.Equal(t, "ignored", receipt.Status)
		require.Zero(t, spyTransport.calls.Load(), "archived PSP webhook must make zero outbound provider calls")
	}

	t.Run("Stripe classic webhook", func(t *testing.T) {
		body := []byte(`{"id":"evt_arch_classic","type":"invoice.payment_succeeded","data":{"object":{"id":"in_1"}}}`)
		req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/stripe/acct_wh_arch_1", bytes.NewReader(body))
		req.SetPathValue("rail", "stripe")
		req.SetPathValue("account_id", "acct_wh_arch_1")
		req.Header.Set("Stripe-Signature", signStripeWebhookHeader(stripeSecret, time.Now(), body))
		rec := httptest.NewRecorder()
		Webhook(httprequest.New(logger, rec, req, state))
		assertIgnored(t, rec)
	})

	t.Run("Stripe thin webhook makes zero hydration GETs", func(t *testing.T) {
		body := []byte(`{"id":"evt_arch_thin","object":"v2.core.event","type":"v2.billing.meter.error_report_triggered","related_object":{"id":"sub_thin_1","type":"subscription","url":"/v1/subscriptions/sub_thin_1"}}`)
		req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/stripe/acct_wh_arch_1", bytes.NewReader(body))
		req.SetPathValue("rail", "stripe")
		req.SetPathValue("account_id", "acct_wh_arch_1")
		req.Header.Set("Stripe-Signature", signStripeWebhookHeader(stripeSecret, time.Now(), body))
		rec := httptest.NewRecorder()
		Webhook(httprequest.New(logger, rec, req, state))
		assertIgnored(t, rec)
	})

	t.Run("NMI webhook", func(t *testing.T) {
		body := []byte(`{"event_id":"nmi_evt_arch_1","event_type":"transaction.sale.success","event_body":{"transaction_id":"tx_1","merchant":{"id":"gw_wh_arch_1"}}}`)
		req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/nmi/gw_wh_arch_1", bytes.NewReader(body))
		req.SetPathValue("rail", "nmi")
		req.SetPathValue("account_id", "gw_wh_arch_1")
		req.Header.Set("Webhook-Signature", signNMIWebhookHeader(nmiSecret, "nonce123", body))
		rec := httptest.NewRecorder()
		Webhook(httprequest.New(logger, rec, req, state))
		assertIgnored(t, rec)
	})

	t.Run("CCBill webhook", func(t *testing.T) {
		body := []byte(`clientAccnum=945280&clientSubacc=0001&subscriptionId=sub_cc_1&transactionId=tx_cc_1`)
		req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/ccbill/945280/"+ccbillToken+"?eventType=RenewalSuccess", bytes.NewReader(body))
		req.RemoteAddr = "64.38.212.10:12345"
		req.SetPathValue("rail", "ccbill")
		req.SetPathValue("account_id", "945280")
		req.SetPathValue("token", ccbillToken)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		Webhook(httprequest.New(logger, rec, req, state))
		assertIgnored(t, rec)
	})
}
