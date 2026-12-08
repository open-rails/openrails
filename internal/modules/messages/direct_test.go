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
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/notify"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/notice"
)

type staticContacts struct {
	email string
}

func (c staticContacts) Recipients(_ context.Context, _ message.Scope, subjects []string) (map[string]message.Recipient, error) {
	out := make(map[string]message.Recipient, len(subjects))
	for _, s := range subjects {
		out[s] = message.Recipient{UserID: s, Email: c.email}
	}
	return out, nil
}

type hookSender struct {
	onSend func(message.Message) error
}

func (s *hookSender) Send(_ context.Context, m message.Message) error { return s.onSend(m) }
func (s *hookSender) CheckHealth(context.Context) error               { return nil }

func TestDirectRollbackAcrossHourBoundaryDoesNotPolluteNextHour(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 12, 59, 59, 0, time.UTC)
	clock := clockwork.NewFakeClockAt(t0)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	abuse := abusestate.New(logger, nil)
	abuse.SetClock(clock.Now)

	mid := billing.MerchantID(uuid.New())
	customerID := uuid.New()
	database := db.NewWithPgxTx(logger, &deliverTestTx{merchantID: mid.UUID(), customerID: customerID})

	sender := &hookSender{
		onSend: func(message.Message) error {
			// Send takes 2 seconds, crossing into 13:00:01 UTC, then fails.
			clock.Advance(2 * time.Second)
			return errors.New("smtp timeout")
		},
	}

	svc := &Service{
		Email: sender,
		Recipients: identity.Notifier{
			Host: staticContacts{email: "alice@example.com"},
			Kept: identity.Kept{DB: database},
		},
		Abuse: abuse,
		Clock: clock,
		Log:   logger,
	}

	rawData, err := json.Marshal(content{Title: "Receipt", Body: "Thanks", Livemode: true})
	require.NoError(t, err)
	pub := notify.Publication{
		ID:          "pub_1",
		Kind:        "openrails.one_off_purchase_completed",
		RecipientID: customerID.String(),
		Data:        rawData,
	}

	ctx := merchant.WithID(context.Background(), mid)
	ctx = notice.WithDelivery(ctx, notice.Delivery{Send: true, EventID: "evt_1", Age: time.Second})

	err = svc.Direct().Publish(ctx, []notify.Publication{pub})
	require.ErrorIs(t, err, ErrSendFailed)

	// Now in the 13:00 hour: the failed 12:59 send must NOT have written -1 into
	// the 13:00 hour window (which would allow RateCap+1 sends in 13:00).
	sent := 0
	sender.onSend = func(message.Message) error {
		sent++
		return nil
	}
	for range RateCap {
		require.NoError(t, svc.Direct().Publish(ctx, []notify.Publication{pub}))
	}
	require.Equal(t, RateCap, sent)

	// The (RateCap+1)th send in the 13:00 hour MUST hit the cap (count == RateCap+1).
	key := "customer_message:" + mid.String() + ":" + customerID.String()
	nextCount, _ := abuse.Count(ctx, key, 1, RateWindow)
	require.EqualValues(t, RateCap+1, nextCount, "13:00 window must have exactly RateCap sends, not RateCap-1")
}
