package stripe

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/stripemock"
)

type stubRailConfigSource struct {
	psp *config.ResolvedPSP
}

func (s stubRailConfigSource) Armed(context.Context, string) (bool, error) { return true, nil }
func (s stubRailConfigSource) RailConfig(context.Context, string, string) (*config.ResolvedPSP, error) {
	return s.psp, nil
}
func (s stubRailConfigSource) CustodianConfig(context.Context, string, string) (*config.ResolvedCustodian, error) {
	return nil, nil
}

func newTestStripeRail(t *testing.T) (*Rail, *stripemock.Mock, rails.PSPTarget) {
	t.Helper()
	mock := stripemock.NewUnstarted(stripemock.Options{})
	mid, pspID := uuid.New(), uuid.New()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	acct := "acct_" + suffix
	key := "sk_test_acct_" + suffix
	clients := stripeapi.NewWiredFactory(mock, controls.Fixed(controls.Full))
	clients.RegisterPosture("hosted/"+suffix, mid, pspID, acct, key)
	r := New(Deps{
		RailConfigsFn: func() railresolve.Source {
			return stubRailConfigSource{psp: &config.ResolvedPSP{
				ID:        pspID,
				Rail:      models.RailStripe,
				AccountID: acct,
				Stripe:    &billing.StripePSP{SecretKey: key},
			}}
		},
		StripeClients: clients,
	})
	return r, mock, rails.PSPTarget{MerchantID: billing.MerchantID(mid), ID: pspID, Rail: models.RailStripe}
}

func TestCreateHostedCheckoutSendsAllLinesAndQuantities(t *testing.T) {
	r, mock, target := newTestStripeRail(t)
	ctx := merchant.WithID(t.Context(), target.MerchantID)

	res, err := r.CreateHostedCheckout(ctx, target, rails.HostedCheckoutRequest{
		OperationID:   uuid.New(),
		MerchantID:    target.MerchantID.UUID(),
		UserID:        uuid.NewString(),
		OrderID:       "in_multi_line",
		CustomerRef:   "cus_123",
		CustomerEmail: "fallback@example.com",
		Currency:      "USD",
		SuccessURL:    "https://shop.example/return",
		CancelURL:     "https://shop.example/return",
		Lines: []rails.HostedCheckoutLine{
			{Name: "Seat Pack", UnitAmount: 500, Quantity: 3},
			{Name: "Setup Fee", UnitAmount: 1000, Quantity: 0},
			{Name: "Discounted Addon", UnitAmount: 250, Quantity: -2},
		},
		IdempotencyKey: "order:multi-line",
	})
	require.NoError(t, err)
	require.NotEmpty(t, res.SessionID)
	require.NotEmpty(t, res.URL)

	sent := mock.Submitted("/v1/checkout/sessions")
	require.Len(t, sent, 1)
	form := sent[0].Form
	require.Equal(t, "cus_123", form.Get("customer"))
	require.Empty(t, form.Get("customer_email"), "resolved customer takes precedence over customer_email")

	require.Equal(t, "usd", form.Get("line_items[0][price_data][currency]"))
	require.Equal(t, "500", form.Get("line_items[0][price_data][unit_amount]"))
	require.Equal(t, "Seat Pack", form.Get("line_items[0][price_data][product_data][name]"))
	require.Equal(t, "3", form.Get("line_items[0][quantity]"))

	require.Equal(t, "usd", form.Get("line_items[1][price_data][currency]"))
	require.Equal(t, "1000", form.Get("line_items[1][price_data][unit_amount]"))
	require.Equal(t, "Setup Fee", form.Get("line_items[1][price_data][product_data][name]"))
	require.Equal(t, "1", form.Get("line_items[1][quantity]"))

	require.Equal(t, "usd", form.Get("line_items[2][price_data][currency]"))
	require.Equal(t, "250", form.Get("line_items[2][price_data][unit_amount]"))
	require.Equal(t, "Discounted Addon", form.Get("line_items[2][price_data][product_data][name]"))
	require.Equal(t, "1", form.Get("line_items[2][quantity]"))

	// Invalid subsequent line must be rejected before calling Stripe.
	_, err = r.CreateHostedCheckout(ctx, target, rails.HostedCheckoutRequest{
		OrderID:    "in_bad_second_line",
		Currency:   "USD",
		SuccessURL: "https://shop.example/return",
		Lines: []rails.HostedCheckoutLine{
			{Name: "Valid Line", UnitAmount: 500, Quantity: 1},
			{Name: "   ", UnitAmount: 100, Quantity: 1},
		},
	})
	require.Error(t, err)
	require.Len(t, mock.Submitted("/v1/checkout/sessions"), 1)
}

func TestStripeCheckoutSessionOpEscapesPathID(t *testing.T) {
	r, mock, target := newTestStripeRail(t)

	var seenEscapedPath string
	mock.Intercept(func(req *http.Request) bool {
		return strings.HasPrefix(req.URL.Path, "/v1/checkout/sessions/")
	}, func(req *http.Request, _ func() *http.Response) (*http.Response, error) {
		seenEscapedPath = req.URL.EscapedPath()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    req,
			Body:       http.NoBody,
		}, nil
	})

	_, _ = r.ReadHostedCheckout(t.Context(), target, "cs_test/../../customers")
	require.Equal(t, "/v1/checkout/sessions/cs_test%2F..%2F..%2Fcustomers", seenEscapedPath)
}

func TestPushPriceMigrationGuardsNilOrZeroPeriodEnd(t *testing.T) {
	r := New(Deps{})
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	zero := time.Time{}

	for _, tc := range []struct {
		name string
		end  *time.Time
	}{
		{"nil current period end", nil},
		{"zero current period end", &zero},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := r.PushPriceMigration(t.Context(), rails.PSPTarget{}, rails.PriceMigrationPushRequest{
				Subscription: &models.Subscription{
					CurrentPeriodStartsAt: &start,
					CurrentPeriodEndsAt:   tc.end,
				},
			})
			var blocked *rails.PriceMigrationBlockedError
			require.True(t, errors.As(err, &blocked), "expected PriceMigrationBlockedError, got %v", err)
			require.Equal(t, "rail_push_failed", blocked.Reason)
			require.Contains(t, blocked.Detail, "current period end")
		})
	}
}

func TestReleaseSubscriptionScheduleAndIdempotentRetry(t *testing.T) {
	r, mock, target := newTestStripeRail(t)
	ctx := merchant.WithID(t.Context(), target.MerchantID)

	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	mock.AddPrice(stripemock.Price{ID: "price_old", Product: "prod_1", Amount: 1000, Interval: "month"})
	mock.AddPrice(stripemock.Price{ID: "price_new", Product: "prod_1", Amount: 1500, Interval: "month"})
	cus := mock.AddCustomer("alice@example.com", "Alice", nil)
	pm := mock.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	subID := mock.AddSubscription(cus, pm, "price_old", 1000, start, end)

	months := 1
	pushKey := "mig_1:sub_1"
	err := r.PushPriceMigration(ctx, target, rails.PriceMigrationPushRequest{
		Subscription: &models.Subscription{
			MerchantID:            target.MerchantID.UUID(),
			PspID:                 target.ID,
			Rail:                  models.RailStripe,
			RailSubscriptionID:    subID,
			CurrentPeriodStartsAt: &start,
			CurrentPeriodEndsAt:   &end,
		},
		SourceProviderRef:     "price_old",
		TargetProviderRef:     "price_new",
		BillingIntervalMonths: &months,
		IdempotencyKey:        pushKey,
	})
	require.NoError(t, err)

	scheduleID, _ := mock.Subscription(subID)["schedule"].(string)
	require.NotEmpty(t, scheduleID)

	before, err := r.GetScheduleState(ctx, target, scheduleID)
	require.NoError(t, err)
	require.Equal(t, "active", before.Status)
	require.Equal(t, subID, before.SubscriptionID)
	require.Equal(t, pushKey, before.PriceMigrationKey)

	releaseKey := "price_migration_release:mig_1:sub_1"
	released, err := r.ReleaseSubscriptionSchedule(ctx, target, scheduleID, releaseKey)
	require.NoError(t, err)
	require.Equal(t, scheduleID, released.ID)
	require.Equal(t, "released", released.Status)
	require.Empty(t, released.SubscriptionID)
	require.Nil(t, mock.Subscription(subID)["schedule"])

	// GetScheduleState reflects the released and detached state cleanly.
	after, err := r.GetScheduleState(ctx, target, scheduleID)
	require.NoError(t, err)
	require.Equal(t, "released", after.Status)
	require.Empty(t, after.SubscriptionID)

	// Verify idempotency header was sent on the release request.
	sent := mock.Submitted("/v1/subscription_schedules/" + scheduleID + "/release")
	require.Len(t, sent, 1)
	require.Equal(t, releaseKey, sent[0].IdempotencyKey)

	// Idempotent retry with the same idempotency key replays the released state.
	replayed, err := r.ReleaseSubscriptionSchedule(ctx, target, scheduleID, releaseKey)
	require.NoError(t, err)
	require.Equal(t, "released", replayed.Status)
	require.Empty(t, replayed.SubscriptionID)

	// Idempotent retry on an already-released schedule with a new key recovers
	// via GetScheduleState and succeeds without error.
	retried, err := r.ReleaseSubscriptionSchedule(ctx, target, scheduleID, releaseKey+":retry")
	require.NoError(t, err)
	require.Equal(t, "released", retried.Status)
	require.Empty(t, retried.SubscriptionID)
}

// A push whose untagged phases reached Stripe under key:phases, its answer
// lost, is retried with the tag: Stripe must not refuse the retry for reusing
// that key with other parameters, and the subscription keeps one schedule.
func TestPushPriceMigrationRetriesAPushWhoseUntaggedPhasesLanded(t *testing.T) {
	r, mock, target := newTestStripeRail(t)
	ctx := merchant.WithID(t.Context(), target.MerchantID)

	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	mock.AddPrice(stripemock.Price{ID: "price_old", Product: "prod_1", Amount: 1000, Interval: "month"})
	mock.AddPrice(stripemock.Price{ID: "price_new", Product: "prod_1", Amount: 1500, Interval: "month"})
	cus := mock.AddCustomer("alice@example.com", "Alice", nil)
	pm := mock.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	subID := mock.AddSubscription(cus, pm, "price_old", 1000, start, end)
	key := "mig_1:sub_1"
	months := 1

	scoped := r.scopedContext(ctx, target)
	svc := r.requestService()
	created, err := svc.CreateScheduleFromSubscription(scoped, subID, key)
	require.NoError(t, err)
	require.Len(t, created.Phases, 1)
	_, err = svc.stripePostForm(scoped, "/v1/subscription_schedules/"+created.ID, schedulePhasesForm(created.Phases[0], "price_new", nil, &months), key+":phases")
	require.NoError(t, err)

	err = r.PushPriceMigration(ctx, target, rails.PriceMigrationPushRequest{
		Subscription: &models.Subscription{
			MerchantID:            target.MerchantID.UUID(),
			PspID:                 target.ID,
			Rail:                  models.RailStripe,
			RailSubscriptionID:    subID,
			CurrentPeriodStartsAt: &start,
			CurrentPeriodEndsAt:   &end,
		},
		SourceProviderRef:     "price_old",
		TargetProviderRef:     "price_new",
		BillingIntervalMonths: &months,
		IdempotencyKey:        key,
	})
	require.NoError(t, err)
	require.Len(t, mock.Mutations("/v1/subscription_schedules"), 3, "one create and two phase writes; the create's retry replayed")
	require.Equal(t, created.ID, mock.Subscription(subID)["schedule"])
	state, err := r.GetScheduleState(ctx, target, created.ID)
	require.NoError(t, err)
	require.Equal(t, key, state.PriceMigrationKey)
	require.Len(t, state.Phases, 2)
	require.Equal(t, "price_new", state.Phases[1].PriceID)
}

func TestReleaseSubscriptionScheduleEscapesPathID(t *testing.T) {
	r, mock, target := newTestStripeRail(t)
	ctx := merchant.WithID(t.Context(), target.MerchantID)

	var seenEscapedPath string
	var seenKey string
	mock.Intercept(func(req *http.Request) bool {
		if req.Method != http.MethodPost {
			return false
		}
		seenEscapedPath = req.URL.EscapedPath()
		seenKey = req.Header.Get(stripeapi.IdempotencyKeyHeader)
		return true
	}, func(req *http.Request, _ func() *http.Response) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    req,
			Body:       http.NoBody,
		}, nil
	})

	_, _ = r.ReleaseSubscriptionSchedule(ctx, target, "sub_sched/../../subscriptions", "idem_release_1")
	require.Equal(t, "/v1/subscription_schedules/sub_sched%2F..%2F..%2Fsubscriptions/release", seenEscapedPath)
	require.Equal(t, "idem_release_1", seenKey)
}

func TestReleaseSubscriptionScheduleBlockedByReadOnlyPosture(t *testing.T) {
	mock := stripemock.NewUnstarted(stripemock.Options{})
	mid, pspID := uuid.New(), uuid.New()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	acct := "acct_" + suffix
	key := "sk_test_acct_" + suffix
	clients := stripeapi.NewWiredFactory(mock, controls.Fixed(controls.ReadOnly))
	clients.RegisterPosture("hosted/"+suffix, mid, pspID, acct, key)
	r := New(Deps{
		RailConfigsFn: func() railresolve.Source {
			return stubRailConfigSource{psp: &config.ResolvedPSP{
				ID:        pspID,
				Rail:      models.RailStripe,
				AccountID: acct,
				Stripe:    &billing.StripePSP{SecretKey: key},
			}}
		},
		StripeClients: clients,
	})
	target := rails.PSPTarget{MerchantID: billing.MerchantID(mid), ID: pspID, Rail: models.RailStripe}
	ctx := merchant.WithID(t.Context(), target.MerchantID)

	_, err := r.ReleaseSubscriptionSchedule(ctx, target, "sub_sched_readonly", "idem_readonly")
	require.ErrorIs(t, err, stripeapi.ErrProviderReadOnly)
	require.ErrorIs(t, err, rails.ErrProviderReadOnly)
	require.Empty(t, mock.Submitted("/v1/subscription_schedules/sub_sched_readonly/release"))
}

func TestReadHostedCheckoutFetchesPaymentIntentStatusForUnpaidCompleteSession(t *testing.T) {
	r, mock, target := newTestStripeRail(t)
	ctx := merchant.WithID(t.Context(), target.MerchantID)

	created, err := r.CreateHostedCheckout(ctx, target, rails.HostedCheckoutRequest{
		OperationID:    uuid.New(),
		MerchantID:     target.MerchantID.UUID(),
		UserID:         uuid.NewString(),
		OrderID:        "in_async_pi",
		Currency:       "USD",
		SuccessURL:     "https://shop.example/return",
		CancelURL:      "https://shop.example/return",
		Lines:          []rails.HostedCheckoutLine{{Name: "Async Debit", UnitAmount: 2500, Quantity: 1}},
		IdempotencyKey: "order:async-pi",
	})
	require.NoError(t, err)

	_, err = mock.CompleteCheckoutSessionPending(ctx, created.SessionID)
	require.ErrorIs(t, err, stripemock.ErrNoWebhook)

	// While processing, both ReadHostedCheckout and ExpireHostedCheckout surface PaymentIntentStatus="processing".
	readSession, err := r.ReadHostedCheckout(ctx, target, created.SessionID)
	require.NoError(t, err)
	require.Equal(t, "complete", readSession.Status)
	require.Equal(t, "unpaid", readSession.PaymentStatus)
	require.NotEmpty(t, readSession.PaymentIntent)
	require.Equal(t, "processing", readSession.PaymentIntentStatus)

	expSession, err := r.ExpireHostedCheckout(ctx, target, created.SessionID)
	require.NoError(t, err)
	require.Equal(t, "processing", expSession.PaymentIntentStatus)

	// Failed delayed debit transitions PI to requires_payment_method while session stays complete/unpaid.
	_, err = mock.SettleDelayedCheckout(ctx, created.SessionID, false)
	require.ErrorIs(t, err, stripemock.ErrNoWebhook)

	failedRead, err := r.ReadHostedCheckout(ctx, target, created.SessionID)
	require.NoError(t, err)
	require.Equal(t, "complete", failedRead.Status)
	require.Equal(t, "unpaid", failedRead.PaymentStatus)
	require.Equal(t, "requires_payment_method", failedRead.PaymentIntentStatus)

	failedExpire, err := r.ExpireHostedCheckout(ctx, target, created.SessionID)
	require.NoError(t, err)
	require.Equal(t, "requires_payment_method", failedExpire.PaymentIntentStatus)

	// Mismatched PI identity must not be trusted.
	mock.Intercept(func(req *http.Request) bool {
		return req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/v1/payment_intents/")
	}, func(req *http.Request, _ func() *http.Response) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    req,
			Body:       io.NopCloser(strings.NewReader(`{"id":"pi_wrong","status":"requires_payment_method"}`)),
		}, nil
	})
	mismatched, err := r.ReadHostedCheckout(ctx, target, created.SessionID)
	require.NoError(t, err)
	require.Empty(t, mismatched.PaymentIntentStatus)

	// PI read error leaves PaymentIntentStatus empty without failing session read.
	mock.Intercept(func(req *http.Request) bool {
		return req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/v1/payment_intents/")
	}, func(req *http.Request, _ func() *http.Response) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    req,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"api_error","message":"down"}}`)),
		}, nil
	})
	errored, err := r.ReadHostedCheckout(ctx, target, created.SessionID)
	require.NoError(t, err)
	require.Empty(t, errored.PaymentIntentStatus)
}
