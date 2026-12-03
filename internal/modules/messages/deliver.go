package messages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/notify"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/notice"
)

// Why a fact sends no message (Fate).
const (
	skipDisabled        = "disabled"
	skipTestEnvironment = "test_environment"
	skipNoSender        = "no_sender"
	skipNoContact       = "no_contact"
)

// ErrHeld is a notice that waits and is tried again: its merchant's writes
// are readonly, or its destination did not take it.
var ErrHeld = errors.New("customer notice held")

// Deliver tells the customer the job's fact through the merchant's notice
// destination: published to the endpoint the merchant's document names, else
// to the embedded host's publisher (publish), else sent direct through Email
// (send). A fact erased or pruned, and a customer erased, are told nothing.
func (s *Service) Deliver(ctx context.Context, args notice.Args) error {
	mid := billing.MerchantID(args.MerchantID)
	ctx = merchant.WithID(ctx, mid)
	fact, err := s.DB.Gen(ctx).GetNoticeFact(ctx, gen.GetNoticeFactParams{MerchantID: args.MerchantID, ID: args.EventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	customer, err := uuid.Parse(fact.CustomerID)
	if err != nil {
		return river.JobCancel(fmt.Errorf("customer notice of %s: customer: %w", args.EventID, err))
	}
	var data billing.NotificationData
	if err := json.Unmarshal(fact.Data, &data); err != nil {
		return river.JobCancel(fmt.Errorf("customer notice of %s: %w", args.EventID, err))
	}
	destination, err := s.Destinations.Channel(ctx, mid)
	if err != nil {
		return fmt.Errorf("%w: its destination: %w", ErrHeld, err)
	}
	if destination == nil || destination.Publisher == nil {
		return s.send(ctx, args.EventID, fact, data, customer)
	}
	err = s.publish(ctx, args.EventID, fact, data, customer, destination)
	var cancel *rivertype.JobCancelError
	if err != nil && !errors.Is(err, ErrHeld) && !errors.As(err, &cancel) {
		// A notice for a destination is never given up.
		err = fmt.Errorf("%w: %w", ErrHeld, err)
	}
	return err
}

// publish applies the fact's change to its notice at the destination: a
// fact that changes an ongoing notice (notice.Of) publishes or withdraws it
// under its subscription's or invoice's key, any other fact the merchant
// tells (Published) is published once under its own, each prefixed with the
// merchant's ID (notice.ID): one destination may take many merchants'. Each change carries
// the fact's recorded_at in microseconds as its sequence, so a destination
// ignores an older one arriving late. While the merchant's writes are
// readonly an ongoing notice's publication waits (ErrHeld) and a one-time
// one is never told; a withdrawal goes at once. A customer the destination
// does not address is told nothing. A refusal (notify.ErrInvalid,
// notify.ErrConflict) cancels the job with a notices.refused incident; any
// other failure waits (ErrHeld) and is tried again, never given up.
func (s *Service) publish(ctx context.Context, eventID string, fact gen.GetNoticeFactRow, data billing.NotificationData, customer uuid.UUID, destination *config.NotificationChannel) error {
	change, changesNotice := notice.Of(fact.EventType, data, eventID)
	if !changesNotice {
		if notice.IsNoticeFact(fact.EventType) {
			return nil
		}
		change = notice.OneTime(fact.EventType, eventID)
	}
	mid, _ := merchant.Require(ctx)
	q := s.DB.Gen(ctx)
	if !change.Withdrawn {
		settings, err := s.Profiles.Messages(ctx)
		if err != nil {
			return err
		}
		if !Published(settings, change.Kind, data, changesNotice) {
			return nil
		}
		posture, err := (controls.View{DB: s.DB}).Read(ctx, mid.UUID())
		if err != nil {
			return err
		}
		if posture.ReadOnly() {
			if change.Ongoing() {
				return fmt.Errorf("%w: the merchant's writes are readonly", ErrHeld)
			}
			return nil
		}
	}
	row, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: customer})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	issuer := ""
	if row.Issuer != nil {
		issuer = *row.Issuer
	}
	if destination.Addresses != nil && !destination.Addresses(issuer) {
		return nil
	}
	id, sequence := notice.ID(mid.UUID(), change.Key), fact.RecordedAt.UnixMicro()
	if change.Withdrawn {
		err = destination.Publisher.Withdraw(ctx, []notify.Withdrawal{{RecipientID: customer.String(), ID: id, Sequence: sequence}})
	} else {
		var publication notify.Publication
		var ok bool
		if publication, ok, err = s.publication(ctx, change.Kind, data, fact, customer); err != nil || !ok {
			return err
		}
		publication.ID, publication.Sequence = id, sequence
		err = destination.Publisher.Publish(ctx, []notify.Publication{publication})
	}
	if errors.Is(err, notify.ErrInvalid) || errors.Is(err, notify.ErrConflict) {
		if raised := incidents.RecordNoticeRefused(ctx, s.DB, s.Clock.Now(), incidents.NoticeRefused{
			CustomerID: customer, EventID: eventID, EventType: change.Kind, Err: err,
		}); raised != nil {
			return raised
		}
		return river.JobCancel(err)
	}
	if err != nil {
		s.Log.WarnContext(ctx, "customer notices: the destination did not take a notice; it is tried again", "merchant_id", mid, "event_id", eventID,
			"event_type", change.Kind, "error", err)
	}
	return err
}

// publication is the fact's notice of kind to customer, its id and sequence
// unset; false when its merchant is gone.
func (s *Service) publication(ctx context.Context, kind string, data billing.NotificationData, fact gen.GetNoticeFactRow, customer uuid.UUID) (notify.Publication, bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return notify.Publication{}, false, err
	}
	merchantRow, err := s.DB.Gen(ctx).GetLiveMerchant(ctx, mid.UUID())
	if errors.Is(err, pgx.ErrNoRows) {
		return notify.Publication{}, false, nil
	}
	if err != nil {
		return notify.Publication{}, false, err
	}
	var contact identity.Contact
	if s.Contacts != nil {
		found, err := s.Contacts.Contacts(ctx, mid, []uuid.UUID{customer})
		if err != nil {
			return notify.Publication{}, false, err
		}
		contact = found[customer]
	}
	data.NoticeKind = ""
	// The greeting's name only: the destination knows where to reach them.
	m, err := s.compose(ctx, mid.UUID(), kind, data, fact.OccurredAt, customer, identity.Contact{Name: contact.Name, Username: contact.Username})
	if err != nil {
		return notify.Publication{}, false, err
	}
	raw, err := json.Marshal(contentOf(m, merchantRow.Slug))
	if err != nil {
		return notify.Publication{}, false, err
	}
	return notify.Publication{RecipientID: customer.String(), Kind: Category(kind), Data: raw, CreatedAt: fact.OccurredAt,
		ActionRequested: billing.CustomerNotificationActionRequested(kind)}, true, nil
}

// send sends the fact's message direct, once. It sends nothing for a
// notice's update or resolution (a case is emailed once), a readonly
// merchant, an event type the merchant does not send, a fact on a PSP that
// moves no real money or a customer without an address. Past RateCap in a
// RateWindow it waits for the next window; a refused destination ends it;
// another failure is retried with River's backoff. A message MaxWait old is
// dropped instead of waiting again.
func (s *Service) send(ctx context.Context, eventID string, fact gen.GetNoticeFactRow, data billing.NotificationData, customer uuid.UUID) error {
	if notice.IsNoticeFact(fact.EventType) {
		return nil
	}
	mid, _ := merchant.Require(ctx)
	posture, err := (controls.View{DB: s.DB}).Read(ctx, mid.UUID())
	if err != nil || posture.ReadOnly() {
		return err
	}
	settings, err := s.Profiles.Messages(ctx)
	if err != nil {
		return err
	}
	if !Enabled(settings, fact.EventType, data) {
		return nil
	}
	skip, contact, err := s.recipient(ctx, mid.UUID(), customer, data)
	if err != nil || skip != "" {
		return err
	}
	m, err := s.compose(ctx, mid.UUID(), fact.EventType, data, fact.OccurredAt, customer, contact)
	if err != nil {
		return err
	}
	m.ID = eventID
	expired := s.Clock.Now().Sub(fact.RecordedAt) >= MaxWait
	key := fmt.Sprintf("customer_message:%s:%s", mid, customer)
	if sent, left := s.Abuse.Count(ctx, key, 1, RateWindow); sent > RateCap {
		s.Abuse.Count(ctx, key, -1, RateWindow)
		return s.capped(ctx, customer, fact.EventType, eventID, expired, left)
	}
	err = s.Email.Send(ctx, m)
	if err == nil {
		return nil
	}
	s.Abuse.Count(ctx, key, -1, RateWindow)
	if message.IsRefused(err) || errors.Is(err, message.ErrNoAddress) || expired {
		// The sender's error can quote the address: it is not logged.
		s.Log.WarnContext(ctx, "customer messages: not sent", "merchant_id", mid, "event_id", eventID,
			"event_type", fact.EventType, "refused", message.IsRefused(err), "expired", expired)
		return nil
	}
	return err
}

// capped holds a message past the customer's cap until the window ends,
// with the merchant's finding, or drops one too old to wait.
func (s *Service) capped(ctx context.Context, customer uuid.UUID, eventType, eventID string, expired bool, left time.Duration) error {
	if err := incidents.RecordMessageRateLimit(ctx, s.DB, s.Clock.Now(), incidents.MessageRateLimit{
		CustomerID: customer, EventID: eventID, EventType: eventType, Cap: RateCap, Window: RateWindow, MaxWait: MaxWait,
	}); err != nil {
		return err
	}
	if expired {
		return nil
	}
	return river.JobSnooze(left)
}

// recipient is the customer's address, or why the fact sends nothing.
func (s *Service) recipient(ctx context.Context, merchantID, customerID uuid.UUID, data billing.NotificationData) (string, identity.Contact, error) {
	test, err := s.DB.Gen(ctx).CustomerMessageOnTestPSP(ctx, gen.CustomerMessageOnTestPSPParams{
		MerchantID: merchantID, PaymentID: optional(data.PaymentID.UUID()),
		InvoiceID: optional(data.InvoiceID.UUID()), SubscriptionID: optional(data.SubscriptionID.UUID()), PspID: optional(data.PSPID.UUID()),
	})
	if err != nil || test {
		return skipTestEnvironment, identity.Contact{}, err
	}
	if s.Email == nil {
		return skipNoSender, identity.Contact{}, nil
	}
	found, err := s.Contacts.Contacts(ctx, billing.MerchantID(merchantID), []uuid.UUID{customerID})
	if err != nil {
		return "", identity.Contact{}, err
	}
	contact := found[customerID]
	if _, err := mail.ParseAddress(contact.Email); err != nil {
		return skipNoContact, identity.Contact{}, nil
	}
	return "", contact, nil
}

// Fate is why the notice job would tell nothing of a fact of eventType with
// data about customerID; "" tells it (but for the rate cap of a direct send).
// It writes nothing.
func (s *Service) Fate(ctx context.Context, merchantID, customerID uuid.UUID, eventType string, data billing.NotificationData) (string, error) {
	settings, err := s.Profiles.Messages(ctx)
	if err != nil {
		return "", err
	}
	destination, err := s.Destinations.Channel(ctx, billing.MerchantID(merchantID))
	if err != nil {
		return "", err
	}
	if destination != nil && destination.Publisher != nil {
		_, changesNotice := notice.Of(eventType, data, "")
		if !Published(settings, eventType, data, changesNotice) {
			return skipDisabled, nil
		}
		return "", nil
	}
	if !Enabled(settings, eventType, data) {
		return skipDisabled, nil
	}
	skip, _, err := s.recipient(ctx, merchantID, customerID, data)
	return skip, err
}

// compose is the fact's message to contact, from the merchant's profile.
func (s *Service) compose(ctx context.Context, merchantID uuid.UUID, eventType string, data billing.NotificationData, at time.Time, customer uuid.UUID, contact identity.Contact) (message.Message, error) {
	cfg, _, err := s.Profiles.Get(ctx)
	if err != nil && !errors.Is(err, merchantconfig.ErrNoSettings) {
		return message.Message{}, err
	}
	units, err := s.Profiles.Registry(ctx)
	if err != nil {
		return message.Message{}, err
	}
	product, err := s.productName(ctx, merchantID, data)
	if err != nil {
		return message.Message{}, err
	}
	card, err := s.DB.Gen(ctx).CustomerMessageCard(ctx, gen.CustomerMessageCardParams{MerchantID: merchantID, CustomerID: customer,
		PaymentID: optional(data.PaymentID.UUID()), SubscriptionID: optional(data.SubscriptionID.UUID())})
	if err != nil {
		return message.Message{}, err
	}
	name := contact.Name
	if name == "" {
		name = contact.Username
	}
	return compose(fact{
		EventType: eventType, Data: data, OccurredAt: at, CustomerID: customer, Customer: name, Email: contact.Email,
		ProductName: product, Profile: cfg.Profile, Units: units, CardLast4: card,
	}), nil
}

// productName is what a subscription fact is about when it names nothing:
// its product's display name, else its key.
func (s *Service) productName(ctx context.Context, merchantID uuid.UUID, data billing.NotificationData) (string, error) {
	if data.ProductName != "" {
		return "", nil
	}
	q := s.DB.Gen(ctx)
	product := data.ProductID.UUID()
	if product == uuid.Nil && !data.SubscriptionID.IsZero() {
		sub, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: merchantID, ID: data.SubscriptionID.UUID()})
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		product = sub.ProductID
	}
	if product == uuid.Nil {
		return "", nil
	}
	p, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: merchantID, ID: product})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if name := strings.TrimSpace(p.DisplayName); name != "" {
		return name, nil
	}
	return p.Key, nil
}

func optional(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}
