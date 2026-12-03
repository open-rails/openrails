package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/modules/alerting"
)

func TestHandleChargebackCompleteParseFailure(t *testing.T) {
	pspID := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b")
	ctx := db.WithPSPID(context.Background(), pspID)
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	t.Run("records-durable-alert-and-returns-non-retryable", func(t *testing.T) {
		var recorded []alerting.LedgerRepair
		svc := &NMIWebhookService{
			Clock: clockwork.NewFakeClockAt(now),
			Rail:  "nmi",
			Log:   slog.New(slog.DiscardHandler),
			Data: NMIWebhookEvent{
				EventID:   "evt-cb-bad-1",
				EventType: EventTypeNMIChargebackComplete,
				EventBody: json.RawMessage(`{"chargebacks": "not-an-array"}`),
			},
			recordLedgerRepair: func(_ context.Context, _ *db.DB, at time.Time, repair alerting.LedgerRepair) error {
				if !at.Equal(now) {
					t.Errorf("alert timestamp = %v, want %v", at, now)
				}
				recorded = append(recorded, repair)
				return nil
			},
		}

		err := svc.handleChargebackComplete(ctx)
		if err == nil {
			t.Fatal("handleChargebackComplete returned nil on invalid JSON body")
		}
		if !IsWebhookErrorNonRetryable(err) {
			t.Fatalf("expected non-retryable error, got: %v", err)
		}
		if len(recorded) != 1 {
			t.Fatalf("recorded %d alerts, want 1", len(recorded))
		}
		got := recorded[0]
		if got.Provider != "nmi" || got.Operation != "chargeback_batch_parse_failed" {
			t.Fatalf("unexpected alert: %+v", got)
		}
		if got.TransactionID != "chargeback_batch:evt-cb-bad-1" {
			t.Fatalf("transaction id = %q, want chargeback_batch:evt-cb-bad-1", got.TransactionID)
		}
		if got.IdempotencyKey != "nmi:chargeback_batch_parse_failed:evt-cb-bad-1:"+pspID.String() {
			t.Fatalf("idempotency key = %q", got.IdempotencyKey)
		}
		if got.Err == nil {
			t.Fatal("expected parse error attached to alert")
		}
	})

	t.Run("alert-persistence-failure-stays-retryable", func(t *testing.T) {
		svc := &NMIWebhookService{
			Clock: clockwork.NewFakeClockAt(now),
			Rail:  "nmi",
			Log:   slog.New(slog.DiscardHandler),
			Data: NMIWebhookEvent{
				EventID:   "evt-cb-bad-2",
				EventType: EventTypeNMIChargebackComplete,
				EventBody: json.RawMessage(`{invalid`),
			},
			recordLedgerRepair: func(context.Context, *db.DB, time.Time, alerting.LedgerRepair) error {
				return errors.New("database temporarily unavailable")
			},
		}

		err := svc.handleChargebackComplete(ctx)
		if err == nil {
			t.Fatal("expected error when alert persistence fails")
		}
		if IsWebhookErrorNonRetryable(err) {
			t.Fatalf("alert persistence failure must remain retryable, got: %v", err)
		}
	})
}
