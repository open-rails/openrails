package messages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/notify"

	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/notice"
)

// direct is the built-in notifier: a notify.Publisher that sends a notice's
// message, greeted, through Email to the address its Recipients (the host's
// directory, Deps.Contacts, over the notifier's own contacts) hold for the
// customer. It sends a publication the notice job says a
// message tells (notice.Delivery.Send), once: never an update or a
// withdrawal, nothing while the merchant's writes are readonly, and nothing
// of a notice not in livemode (a fact on a test PSP). It holds the direct
// sends' own policies: a message MaxWait old is dropped, a customer is sent
// at most RateCap a RateWindow (past it the job waits for the next window,
// with the merchant's messages.rate_limited incident), and a destination the
// sender refuses for good is not retried. A failed lookup of the contact is
// returned as is, held, as is a customer neither source gives an address
// (ErrNoContact); a failed send is ErrSendFailed. It has no SMS
// sender, so it sends email only.
type direct struct{ s *Service }

// Direct is s's built-in notifier.
func (s *Service) Direct() notify.Publisher { return direct{s} }

func (d direct) Withdraw(context.Context, []notify.Withdrawal, ...pgx.Tx) error { return nil }

func (d direct) Publish(ctx context.Context, batch []notify.Publication, _ ...pgx.Tx) error {
	for _, p := range batch {
		if err := d.send(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

func (d direct) send(ctx context.Context, p notify.Publication) error {
	s := d.s
	del, ok := notice.DeliveryOf(ctx)
	if !ok {
		return nil
	}
	if del.ReadOnly {
		return ErrHeld
	}
	if !del.Send {
		return nil
	}
	mid, _ := merchant.Require(ctx)
	if del.Age >= MaxWait {
		s.Log.WarnContext(ctx, "customer messages: too old to send", "merchant_id", mid, "event_id", del.EventID, "event_type", p.Kind)
		return nil
	}
	c, err := contentFromData(p)
	if err != nil {
		return err
	}
	if !c.Livemode || s.Email == nil {
		return nil
	}
	customer, err := uuid.Parse(p.RecipientID)
	if err != nil {
		return fmt.Errorf("%w: recipient %q", notify.ErrInvalid, p.RecipientID)
	}
	found, err := s.Recipients.Recipients(ctx, mid, []uuid.UUID{customer})
	if err != nil {
		return fmt.Errorf("%w: contact of %s: %w", ErrDirectory, customer, err)
	}
	to := found[customer]
	if _, err := mail.ParseAddress(to.Email); err != nil {
		return fmt.Errorf("%w: %s", ErrNoContact, customer)
	}
	m := greet(c.message(p.Kind), to.Name)
	m.ID, m.To, m.From = del.EventID, message.Recipient{UserID: p.RecipientID, Email: to.Email}, del.From
	key := fmt.Sprintf("customer_message:%s:%s", mid, customer)
	at := s.Abuse.Now()
	if sent, left := s.Abuse.CountAt(ctx, key, 1, RateWindow, at); sent > RateCap {
		s.Abuse.CountAt(ctx, key, -1, RateWindow, at)
		return s.capped(ctx, customer, factKind(p.Kind), del.EventID, false, left)
	}
	err = s.Email.Send(ctx, m)
	if err == nil {
		return nil
	}
	s.Abuse.CountAt(ctx, key, -1, RateWindow, at)
	if message.IsRefused(err) || errors.Is(err, message.ErrNoAddress) || del.Age >= MaxWait {
		// The sender's error can quote the address: it is not logged.
		s.Log.WarnContext(ctx, "customer messages: not sent", "merchant_id", mid, "event_id", del.EventID,
			"event_type", p.Kind, "refused", message.IsRefused(err))
		return nil
	}
	return fmt.Errorf("%w: %w", ErrSendFailed, err)
}

// contentFromData is a publication's data.
func contentFromData(p notify.Publication) (content, error) {
	var c content
	if err := json.Unmarshal(p.Data, &c); err != nil {
		return content{}, fmt.Errorf("%w: notice %s: %v", notify.ErrInvalid, p.ID, err)
	}
	return c, nil
}

// message is c's words under kind: the message a direct send sends.
func (c content) message(kind string) message.Message {
	m := message.Message{Category: kind, Title: c.Title, Body: c.Body, Locale: c.Locale, Fields: make([]message.Field, len(c.Fields))}
	for i, f := range c.Fields {
		m.Fields[i] = message.Field{Key: f.Key, Label: f.Label, Value: f.Value, Type: f.Type}
	}
	if c.Link != nil {
		m.Link = &message.Link{Label: c.Link.Label, URL: c.Link.URL}
	}
	return m
}
