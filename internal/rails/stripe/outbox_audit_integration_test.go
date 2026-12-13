//go:build integration

package stripe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

type staticStripeRailSource struct {
	key string
}

func (staticStripeRailSource) Armed(context.Context, string) (bool, error) { return true, nil }

func (s staticStripeRailSource) RailConfig(context.Context, string, string) (*config.ResolvedPSP, error) {
	return &config.ResolvedPSP{Stripe: &billing.StripePSP{SecretKey: s.key}}, nil
}

func (staticStripeRailSource) CustodianConfig(context.Context, string, string) (*config.ResolvedCustodian, error) {
	return nil, nil
}

func TestStripeOutboxAuditImmediateDeleteArmingAndDisputeRelevance(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "stripe_audit_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, time.December, 12, 12, 0, 0, 0, time.UTC)
	mid, pspID, prodID, priceID, custID, subID, dispID :=
		uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()

	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', false)`, mid, "st-aud-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'stripe-1', 'stripe', 'test', 'acct_1')`, pspID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`, prodID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.prices (id, merchant_id, product_id, key, public_id, kind, amount, currency, billing_interval_hours, access_duration_hours, archived, revision, edits) VALUES ($1, $2, $3, 'm', 'pro:m', 'fixed', 10000000, 'USD', 720, 720, false, 1, 0)`, priceID, mid, prodID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.customers (id, merchant_id, key) VALUES ($1, $2, 'c1')`, custID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, rail_subscription_id, collection_policy, card_subscription, status, cancel_at_period_end, started_at, current_period_starts_at, current_period_ends_at) VALUES ($1, $2, $3, $4, $5, $6, 'stripe', 'sub_past_due_1', 'provider', true, 'active', false, $7, $7, $8)`, subID, mid, custID, prodID, priceID, pspID, now, now.Add(30*24*time.Hour))
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.disputes (id, merchant_id, psp_id, rail, kind, provider_ref, customer_id, network, reason, status, amount, currency, disputed_at, chargeback_at, observed_via) VALUES ($1, $2, $3, 'stripe', 'chargeback', 'dp_1', $4, 'visa', 'fraud', 'open', 10000000, 'USD', $5, $5, 'notice')`, dispID, mid, pspID, custID, now)
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, billing.MerchantID(mid))
	clk := clockwork.NewFakeClockAt(now)

	var deleteCalls int
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"sub_past_due_1","status":"past_due","cancel_at_period_end":false}`)),
			}, nil
		}
		if req.Method == http.MethodDelete {
			deleteCalls++
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"sub_past_due_1","status":"canceled"}`)),
		}, nil
	})
	adapter := NewStripeCancelAdapter(database, staticStripeRailSource{key: "sk_test_123"}, stripeapi.NewFactory(rt, controls.Fixed(controls.Full)), clk)

	// U1: dispute-staged Stripe cancel stays relevant while chargeback is active.
	payload, _ := json.Marshal(intents.StripeCancelPayload{
		RailSubscriptionID: "sub_past_due_1",
		Reversible:         true,
		DisputeID:          billing.DisputeID(dispID).String(),
	})
	action := gen.BillingAction{
		ID:             uuid.New(),
		MerchantID:     mid,
		Rail:           "stripe",
		IntentType:     intents.TypeProviderCancel,
		SubscriptionID: &subID,
		PspID:          &pspID,
		Origin:         string(intents.OriginSystem),
		IdempotencyKey: "stripe_cancel_subscription:audit",
		Payload:        payload,
	}
	rel, err := adapter.CheckRelevance(mctx, action)
	require.NoError(t, err)
	require.True(t, rel.Applicable, "dispute-staged Stripe cancel must stay relevant while dispute is active")

	// U2: live probe sees past_due -> immediate DELETE -> must park on
	// hold.controls (disarmed) when destructive_armed = false!
	out := adapter.Execute(mctx, action)
	require.Equal(t, intents.OutcomeParked, out.Class, "immediate Stripe DELETE must park when destructive_armed=false")
	require.Equal(t, incidents.HoldControls, out.Hold.Type)
	require.Equal(t, incidents.ControlDisarmed, out.Hold.Subject)
	require.Zero(t, deleteCalls, "must NOT send DELETE /v1/subscriptions when destructive_armed=false")
}
