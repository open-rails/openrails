package messages

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/helpers/notify"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/notice"
)

func TestDirectHoldsOngoingNoticesInReadOnlyWithoutSender(t *testing.T) {
	svc := &Service{
		Email: nil, // No SMTP sender configured yet.
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	rawData, err := json.Marshal(content{Title: "Payment failed", Body: "Update your card", Livemode: true})
	if err != nil {
		t.Fatalf("marshal content: %v", err)
	}
	pub := notify.Publication{
		ID:          "pub_ro_1",
		Kind:        Category(notice.UpdateMethod),
		RecipientID: uuid.NewString(),
		Data:        rawData,
	}
	baseCtx := merchant.WithID(context.Background(), billing.MerchantID(uuid.New()))

	// Recorded while writes=readonly (Send=false, ReadOnly=true): must return
	// ErrHeld so the River job stays scheduled and surfaces in
	// GET /v1/pending-actions (category=message) as a dry-run preview.
	roRecordedCtx := notice.WithDelivery(baseCtx, notice.Delivery{
		EventID:  "ntf_ro_1",
		Age:      time.Second,
		Send:     false,
		ReadOnly: true,
	})
	if err := svc.Direct().Publish(roRecordedCtx, []notify.Publication{pub}); !errors.Is(err, ErrHeld) {
		t.Fatalf("Direct().Publish(ReadOnly=true, Send=false) = %v, want ErrHeld", err)
	}

	// Recorded while full, then merchant flipped to readonly before delivery
	// (Send=true, ReadOnly=true): must also return ErrHeld.
	roFlippedCtx := notice.WithDelivery(baseCtx, notice.Delivery{
		EventID:  "ntf_ro_2",
		Age:      time.Second,
		Send:     true,
		ReadOnly: true,
	})
	if err := svc.Direct().Publish(roFlippedCtx, []notify.Publication{pub}); !errors.Is(err, ErrHeld) {
		t.Fatalf("Direct().Publish(ReadOnly=true, Send=true) = %v, want ErrHeld", err)
	}

	// Once writes flip back from readonly -> full, a notice recorded during
	// readonly (Send=false, ReadOnly=false) with no User Intelligence
	// destination completes cleanly without sending unsolicited emails.
	resumedCtx := notice.WithDelivery(baseCtx, notice.Delivery{
		EventID:  "ntf_ro_1",
		Age:      time.Minute,
		Send:     false,
		ReadOnly: false,
	})
	if err := svc.Direct().Publish(resumedCtx, []notify.Publication{pub}); err != nil {
		t.Fatalf("Direct().Publish(ReadOnly=false, Send=false) = %v, want nil", err)
	}

	// ErrHeld must never trigger notices.endpoint after HeldLate (24h).
	if detail, ok := heldFor(ErrHeld); ok || detail != "" {
		t.Fatalf("heldFor(ErrHeld) = (%q, %v), want (\"\", false)", detail, ok)
	}
}
