package intents

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/railresolve"
)

type fixedNMIResolver struct {
	client *nmi.NMIClient
}

func (f fixedNMIResolver) ResolveNMIClient(context.Context, uuid.UUID, *uuid.UUID) (*nmi.NMIClient, bool, error) {
	return f.client, f.client != nil, nil
}

func testRefundIntent(t *testing.T, intentType, rail, target string, origin Origin) gen.BillingProviderIntent {
	t.Helper()
	raw, err := json.Marshal(RefundPayload{
		OriginalPaymentID: uuid.New(),
		ReservationID:     uuid.New(),
		AmountCents:       500,
		Currency:          "USD",
		ProviderTarget:    target,
	})
	if err != nil {
		t.Fatal(err)
	}
	pspID := uuid.New()
	return gen.BillingProviderIntent{
		ID:             uuid.New(),
		MerchantID:     uuid.New(),
		Rail:           rail,
		IntentType:     intentType,
		IdempotencyKey: "refund:test:" + uuid.NewString(),
		Status:         StatusInFlight,
		Attempts:       1,
		Origin:         string(origin),
		PspID:          &pspID,
		Payload:        raw,
	}
}

// A zero or negative partial refund must never escalate to a full refund of
// the remaining payment balance.
func TestQueueRefundPartialNonPositiveQueuesNothing(t *testing.T) {
	pspID := uuid.New()
	payment := &models.Payment{
		ID:            uuid.New(),
		Rail:          models.RailStripe,
		PspID:         &pspID,
		Amount:        50_000_000,
		Currency:      "USD",
		TransactionID: "ch_test_paid",
	}
	for _, amount := range []int64{0, -1, -50_000_000} {
		key, reservation, err := queueRefund(
			context.Background(), nil, uuid.New(), payment, false, amount,
			"refund:key", invoiceLatePaymentRefundKey, "owned", billing.RefundDuplicate, nil, clockwork.NewFakeClock(),
		)
		if err != nil {
			t.Fatalf("queueRefund(full=false, amount=%d): unexpected error: %v", amount, err)
		}
		if key != "" || reservation != uuid.Nil {
			t.Fatalf("queueRefund(full=false, amount=%d) = (%q, %s), want empty", amount, key, reservation)
		}
	}
}

// Pre-send gates (readonly posture, sandbox posture gate, and destructive
// admission) must park before fenceSend touches the database or stamps
// refund_sent_at. Leaving DB nil ensures any premature fenceSend call panics.
func TestNMIRefundExecuteParksBeforeFenceSend(t *testing.T) {
	clock := clockwork.NewFakeClock()

	t.Run("readonly client", func(t *testing.T) {
		client := &nmi.NMIClient{
			SecurityKey: "test-key",
			V5BaseURL:   "http://127.0.0.1:18080/api/v5",
			ReadOnly:    true,
		}
		h := NewNMIRefundHandler(nil, fixedNMIResolver{client: client}, clock)
		intent := testRefundIntent(t, TypeNMIRefund, "nmi", "txn_1", OriginSystem)
		ctx := merchant.WithID(context.Background(), billing.MerchantID(intent.MerchantID))
		out := h.Execute(ctx, intent)
		if out.Class != OutcomeParked {
			t.Fatalf("outcome = %v (%s), want OutcomeParked", out.Class, out.Reason)
		}
		if out.Evidence["destructive_before_effect"] != true {
			t.Fatalf("evidence = %v, want destructive_before_effect=true", out.Evidence)
		}
	})

	t.Run("disarmed posture gate", func(t *testing.T) {
		client := &nmi.NMIClient{
			SecurityKey:     "test-key",
			V5BaseURL:       "https://secure.nmi.com/api/v5",
			Environment:     config.ClassTest,
			LoopbackFixture: true, // non-loopback URL triggers ErrDisarmed without network I/O
		}
		h := NewNMIRefundHandler(nil, fixedNMIResolver{client: client}, clock)
		intent := testRefundIntent(t, TypeNMIRefund, "nmi", "txn_2", OriginSystem)
		ctx := merchant.WithID(context.Background(), billing.MerchantID(intent.MerchantID))
		out := h.Execute(ctx, intent)
		if out.Class != OutcomeParked {
			t.Fatalf("outcome = %v (%s), want OutcomeParked", out.Class, out.Reason)
		}
		if out.Evidence["destructive_before_effect"] != true {
			t.Fatalf("evidence = %v, want destructive_before_effect=true", out.Evidence)
		}
	})

	t.Run("missing destructive admission", func(t *testing.T) {
		client := &nmi.NMIClient{
			SecurityKey:     "test-key",
			V5BaseURL:       "http://127.0.0.1:18080/api/v5",
			Environment:     config.ClassTest,
			LoopbackFixture: true,
		}
		h := NewNMIRefundHandler(nil, fixedNMIResolver{client: client}, clock)
		intent := testRefundIntent(t, TypeNMIRefund, "nmi", "txn_3", OriginAdmin)
		ctx := merchant.WithID(context.Background(), billing.MerchantID(intent.MerchantID))
		out := h.Execute(ctx, intent)
		if out.Class != OutcomeParked {
			t.Fatalf("outcome = %v (%s), want OutcomeParked", out.Class, out.Reason)
		}
		if out.Evidence["destructive_before_effect"] != true {
			t.Fatalf("evidence = %v, want destructive_before_effect=true", out.Evidence)
		}
	})
}

func TestStripeRefundExecuteParksBeforeFenceSend(t *testing.T) {
	clock := clockwork.NewFakeClock()
	stripeRails := func(secretKey string) railresolve.Source {
		return railresolve.FixedSet{
			"stripe": &config.ResolvedPSP{
				Rail:        models.RailStripe,
				Environment: config.ClassTest,
				AccountID:   "acct_test",
				Stripe:      &config.StripeRailConfig{SecretKey: secretKey},
			},
		}
	}

	t.Run("readonly merchant posture", func(t *testing.T) {
		clients := stripeapi.NewFactory(stripeapi.HostRewriteTransport("http://127.0.0.1:18080"), controls.Fixed(controls.ReadOnly))
		h := NewStripeRefundHandler(nil, nil, stripeRails("sk_test_readonly"), clock, clients)
		intent := testRefundIntent(t, TypeStripeRefund, "stripe", "ch_1", OriginSystem)
		ctx := merchant.WithID(context.Background(), billing.MerchantID(intent.MerchantID))
		out := h.Execute(ctx, intent)
		if out.Class != OutcomeParked {
			t.Fatalf("outcome = %v (%s), want OutcomeParked", out.Class, out.Reason)
		}
		if out.Evidence["destructive_before_effect"] != true {
			t.Fatalf("evidence = %v, want destructive_before_effect=true", out.Evidence)
		}
	})

	t.Run("disarmed live key on fixture transport", func(t *testing.T) {
		clients := stripeapi.NewFactory(stripeapi.HostRewriteTransport("http://127.0.0.1:18080"), controls.Fixed(controls.Full))
		h := NewStripeRefundHandler(nil, nil, stripeRails("sk_live_disarmed"), clock, clients)
		intent := testRefundIntent(t, TypeStripeRefund, "stripe", "ch_2", OriginSystem)
		ctx := merchant.WithID(context.Background(), billing.MerchantID(intent.MerchantID))
		out := h.Execute(ctx, intent)
		if out.Class != OutcomeParked {
			t.Fatalf("outcome = %v (%s), want OutcomeParked", out.Class, out.Reason)
		}
		if out.Evidence["destructive_before_effect"] != true {
			t.Fatalf("evidence = %v, want destructive_before_effect=true", out.Evidence)
		}
	})

	t.Run("disarmed undeclared key on wired transport", func(t *testing.T) {
		clients := stripeapi.NewWiredFactory(stripeapi.HostRewriteTransport("http://127.0.0.1:18080"), controls.Fixed(controls.Full))
		h := NewStripeRefundHandler(nil, nil, stripeRails("sk_test_undeclared_"+uuid.NewString()), clock, clients)
		intent := testRefundIntent(t, TypeStripeRefund, "stripe", "ch_3", OriginSystem)
		ctx := merchant.WithID(context.Background(), billing.MerchantID(intent.MerchantID))
		out := h.Execute(ctx, intent)
		if out.Class != OutcomeParked {
			t.Fatalf("outcome = %v (%s), want OutcomeParked", out.Class, out.Reason)
		}
		if out.Evidence["destructive_before_effect"] != true {
			t.Fatalf("evidence = %v, want destructive_before_effect=true", out.Evidence)
		}
	})

	t.Run("missing destructive admission", func(t *testing.T) {
		clients := stripeapi.NewFactory(stripeapi.HostRewriteTransport("http://127.0.0.1:18080"), controls.Fixed(controls.Full))
		h := NewStripeRefundHandler(nil, nil, stripeRails("sk_test_admit"), clock, clients)
		intent := testRefundIntent(t, TypeStripeRefund, "stripe", "ch_4", OriginAdmin)
		ctx := merchant.WithID(context.Background(), billing.MerchantID(intent.MerchantID))
		out := h.Execute(ctx, intent)
		if out.Class != OutcomeParked {
			t.Fatalf("outcome = %v (%s), want OutcomeParked", out.Class, out.Reason)
		}
		if out.Evidence["destructive_before_effect"] != true {
			t.Fatalf("evidence = %v, want destructive_before_effect=true", out.Evidence)
		}
	})
}
