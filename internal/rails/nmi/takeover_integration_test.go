//go:build integration

package nmi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type recordingTakeoverConvergeEnqueuer struct {
	calls atomic.Int32
}

func (e *recordingTakeoverConvergeEnqueuer) EnqueueSubscriptionConverge(context.Context, webhooks.ConvergeRequest) error {
	e.calls.Add(1)
	return nil
}

func TestNMIScheduleTakeoverDeleteBeforeFlipAndSuppression(t *testing.T) {
	ctx := t.Context()
	database, schema := testNMIPostgresWithRiver(t, "nmi_takeover")
	database.SetMerchantConfig(auditAMerchantConfig{})

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clk := clockwork.NewFakeClockAt(now)
	lc := subscriptions.NewSubscriptionLifecycleService(
		database,
		catalog.NewProductService(database),
		catalog.NewPriceService(database),
		entitlements.NewEntitlementService(database, clk),
		payments.NewPaymentService(database, clk),
		clk,
	)

	mid := billing.MerchantID(uuid.New())
	pspID, prodID, priceID := uuid.New(), uuid.New(), uuid.New()
	_, err := database.DataPool().Exec(ctx,
		`INSERT INTO `+schema+`.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
		mid.UUID(), "takeover-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	start := now.Add(-20 * 24 * time.Hour).Truncate(24 * time.Hour)
	nextBill := start.Add(30 * 24 * time.Hour)

	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
	gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})
	vaultID := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1230"})
	schedID := gateway.AddSchedule(nmimock.Schedule{Vault: vaultID, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: nextBill})

	custID, pmID, subID := uuid.New(), uuid.New(), uuid.New()
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "acct-takeover",
		}); err != nil {
			return err
		}
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, amount, currency, billing_interval_hours, access_duration_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro:monthly:v1', $3, 'fixed', false, false, 10000000, 'USD', 720, 720, false, $4, $4)`,
			mid.UUID(), priceID, prodID, start); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
			return err
		}
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmID, MerchantID: mid.UUID(), CustomerID: custID, Rail: "nmi",
			RailCustomerRef: vaultID, RailMethodRef: "1", PspID: &pspID, CreatedAt: start, UpdatedAt: start,
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, payment_method_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, access_duration_hours_snapshot, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi_schedule', true, $8, 'active', 720, $9, $9, $10, $11)`,
			mid.UUID(), subID, custID, prodID, priceID, pmID, pspID, schedID, start, nextBill, now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.mandates (id, merchant_id, customer_id, payment_method_id, psp_id, rail, kind, subscription_id, status, card_brand, initial_transaction_id, accepted_at)
			 VALUES ($1, $2, $3, $4, $5, 'nmi', 'recurring', $6, 'active', 'visa', 'init-txn-tk', $7)`,
			uuid.New(), mid.UUID(), custID, pmID, pspID, subID, start)
		return err
	}))

	// 1. Refuse non-operator scheduling (empty actor).
	_, err = intents.ScheduleNMIScheduleTakeover(mctx, database, intents.NMIScheduleTakeoverParams{
		MerchantID: mid.UUID(), SubscriptionID: subID, CustomerID: custID,
		PSPID: pspID, RailSubscriptionID: schedID, Actor: "", NextAttemptAt: now,
	})
	require.Error(t, err, "must refuse nmi_schedule_takeover without an operator actor")

	// 2. Stage operator-triggered nmi_schedule_takeover action.
	action, err := intents.ScheduleNMIScheduleTakeover(mctx, database, intents.NMIScheduleTakeoverParams{
		MerchantID: mid.UUID(), SubscriptionID: subID, CustomerID: custID,
		PSPID: pspID, RailSubscriptionID: schedID, Actor: "ops@example.com",
		Reason: "duplicate overlap credit and takeover", NextAttemptAt: now,
	})
	require.NoError(t, err)
	require.Equal(t, intents.TypeNMIScheduleTakeover, action.IntentType)
	require.True(t, action.Irreversible)
	require.Equal(t, string(intents.OriginAdmin), action.Origin)

	// 3. While takeover action is active, NMI recurring.subscription.delete webhook is suppressed!
	enq := &recordingTakeoverConvergeEnqueuer{}
	bodyRaw, err := json.Marshal(map[string]any{"subscription_id": schedID})
	require.NoError(t, err)
	whCtx := db.WithPSPID(mctx, pspID)
	whSvc := &NMIWebhookService{
		DB:               database,
		Log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
		ConvergeEnqueuer: enq,
		Rail:             string(models.RailNMI),
		Data:             NMIWebhookEvent{EventType: EventTypeNMIDeleteSubscription, EventBody: bodyRaw},
	}
	require.NoError(t, whSvc.markDirtyFromRecurringEvent(whCtx))
	require.Equal(t, int32(0), enq.calls.Load(), "NMI delete webhook must be suppressed while nmi_schedule_takeover is active")

	// 4. While takeover action is active, reconcile ConvergeSubscriptionFromSnapshot (exhaustive absence / provider_ended) is suppressed!
	var conv reconcile.SubscriptionConvergence
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		subModel, getErr := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
		if getErr != nil {
			return getErr
		}
		var cerr error
		conv, cerr = reconcile.ConvergeSubscriptionFromSnapshot(ctx, database.Log, database, lc, subModel, &reconcile.RemoteSnapshot{
			Provider:     reconcile.ProviderNMI,
			FetchedAt:    now,
			Coverage:     reconcile.SnapshotCoverage{SubscriptionsExhaustive: true},
			Capabilities: reconcile.Capabilities{Subscriptions: true},
		}, now, 0)
		return cerr
	}))
	require.False(t, conv.Applied, "reconcile provider_ended must be suppressed while nmi_schedule_takeover is active")
	subRow, err := database.Gen(ctx).GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subID})
	require.NoError(t, err)
	require.Equal(t, "active", subRow.Status)
	require.Equal(t, string(models.CollectionPolicyNMISchedule), subRow.CollectionPolicy)

	// 5. Delete-before-flip safety: if NMI delete fails, local subscription MUST NOT flip to engine!
	client := newMockNMIClient(t, gateway)
	baseTransport := gateway.Transport()
	var failDeletes atomic.Bool
	client.UseTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if failDeletes.Load() {
			if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/subscriptions/") {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Body:       io.NopCloser(strings.NewReader("simulated gateway 500")),
					Header:     make(http.Header),
				}, nil
			}
			if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "transact") {
				raw, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				if strings.Contains(string(raw), "delete_subscription") {
					return &http.Response{
						StatusCode: http.StatusInternalServerError,
						Body:       io.NopCloser(strings.NewReader("simulated gateway 500")),
						Header:     make(http.Header),
					}, nil
				}
			}
		}
		return baseTransport.RoundTrip(r)
	}))
	handler := NewNMIScheduleTakeoverHandler(database, staticNMIResolver{client: client}, clk)

	failDeletes.Store(true)
	out := handler.Execute(mctx, action)
	require.Equal(t, intents.OutcomeAmbiguous, out.Class, "gateway 500 after send must return ambiguous without flipping locally: %+v", out)
	subRow, err = database.Gen(ctx).GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subID})
	require.NoError(t, err)
	require.Equal(t, string(models.CollectionPolicyNMISchedule), subRow.CollectionPolicy, "must NEVER flip to engine when NMI delete fails")
	require.NotNil(t, subRow.RailSubscriptionID)
	require.Equal(t, schedID, *subRow.RailSubscriptionID)

	// 6. When NMI delete succeeds and schedule is confirmed absent, local subscription flips cleanly to engine!
	failDeletes.Store(false)
	out = handler.Execute(mctx, action)
	require.Equal(t, intents.OutcomeSucceeded, out.Class, "takeover must succeed once NMI schedule is deleted and verified absent: %+v", out)

	subRow, err = database.Gen(ctx).GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subID})
	require.NoError(t, err)
	require.Equal(t, "active", subRow.Status)
	require.Equal(t, string(models.CollectionPolicyEngine), subRow.CollectionPolicy)
	require.Nil(t, subRow.RailSubscriptionID, "rail_subscription_id must be cleared on engine takeover")
	require.NotNil(t, subRow.PaymentMethodID)
	require.Equal(t, pmID, *subRow.PaymentMethodID)

	// Confirm schedule is gone at NMI.
	_, found, err := client.GetSubscription(ctx, schedID)
	require.NoError(t, err)
	require.False(t, found, "NMI schedule must be deleted at gateway")
}
