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
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
)

// Why a fact sends no message (Fate).
const (
	skipDisabled        = "disabled"
	skipTestEnvironment = "test_environment"
	skipNoSender        = "no_sender"
	skipNoContact       = "no_contact"
	skipReadOnly        = "readonly"
)

// ErrHeld is a notice that waits and is tried again, never given up: its
// merchant's writes are readonly, or its destination did not take it.
var ErrHeld = notificationinbox.ErrHeld

// ErrWaits is a notice whose destination takes none until a person fixes it
// (notices.endpoint): it waits without trying, woken when the destination's
// configuration changes or the incident closes.
var ErrWaits = errors.New("customer notice waits for its destination")

// Late is how long after its job was queued a notice its destination still
// does not take raises notices.endpoint.
const Late = 24 * time.Hour

// Deliver tells the customer the job's fact, queued at queued: it decides
// what every destination is told, builds the notice and hands it to the
// merchant's one publisher (Channels.Publisher), which takes it to the
// destination the customer's issuer picks: a document endpoint, the embedded
// host's publisher, or direct (Direct). Nothing is told of a fact erased or
// pruned, a customer erased, an event type the merchant does not tell
// (Published), a fact on a PSP that moves no real money, a one-time fact
// recorded or told while the merchant's writes are readonly, or a one-time
// fact MaxWait old (a backlog's). A withdrawal is always handed on.
//
// The publisher's failure is classified here: a refusal (notify.ErrInvalid,
// notify.ErrConflict) cancels the job with notices.refused; a broken
// destination (notificationinbox.EndpointError) raises notices.endpoint and
// the notice waits for its fix (ErrWaits); a destination's other failure,
// or a hold for readonly writes, waits and is tried again (ErrHeld), never
// given up, raising notices.endpoint once the notice is Late; a direct
// send's failure is retried with River's backoff.
func (s *Service) Deliver(ctx context.Context, args notice.Args, queued time.Time) error {
	mid := billing.MerchantID(args.MerchantID)
	ctx = merchant.WithID(ctx, mid)
	q := s.DB.Gen(ctx)
	fact, err := q.GetNoticeFact(ctx, gen.GetNoticeFactParams{MerchantID: args.MerchantID, ID: args.EventID})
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
	change, changesNotice := notice.Of(fact.EventType, data, args.EventID)
	if !changesNotice {
		change = notice.OneTime(fact.EventType, args.EventID)
	}
	oneTime := notice.OneTimeFact(fact.EventType, changesNotice)
	if oneTime && (args.ReadOnly || s.Clock.Now().Sub(fact.RecordedAt) >= MaxWait) {
		return nil
	}
	row, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: args.MerchantID, ID: customer})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	delivery := notice.Delivery{EventID: args.EventID, RecordedAt: fact.RecordedAt}
	if row.Issuer != nil {
		delivery.Issuer = *row.Issuer
	}
	id, sequence := notice.ID(mid.UUID(), change.Key), fact.RecordedAt.UnixMicro()
	publisher := s.Destinations.Publisher(s.DB, mid, s.Direct())
	if change.Withdrawn {
		err = publisher.Withdraw(notice.WithDelivery(ctx, delivery), []notify.Withdrawal{{RecipientID: customer.String(), ID: id, Sequence: sequence}})
		return s.failed(ctx, args, change, customer, queued, err)
	}
	settings, err := s.Profiles.Messages(ctx)
	if err != nil {
		return err
	}
	if !Published(settings, change.Kind, data, changesNotice) {
		return nil
	}
	test, err := q.CustomerMessageOnTestPSP(ctx, gen.CustomerMessageOnTestPSPParams{
		MerchantID: args.MerchantID, PaymentID: optional(data.PaymentID.UUID()),
		InvoiceID: optional(data.InvoiceID.UUID()), SubscriptionID: optional(data.SubscriptionID.UUID()), PspID: optional(data.PSPID.UUID()),
	})
	if err != nil || test {
		return err
	}
	posture, err := (controls.View{DB: s.DB}).Read(ctx, args.MerchantID)
	if err != nil {
		return err
	}
	if delivery.ReadOnly = posture.ReadOnly(); delivery.ReadOnly && oneTime {
		return nil
	}
	delivery.Send = !notice.IsNoticeFact(fact.EventType) && !args.ReadOnly && Enabled(settings, fact.EventType, data)
	publication, ok, err := s.publication(ctx, change.Kind, data, fact, customer, &delivery)
	if err != nil || !ok {
		return err
	}
	publication.ID, publication.Sequence = id, sequence
	err = publisher.Publish(notice.WithDelivery(ctx, delivery), []notify.Publication{publication})
	return s.failed(ctx, args, change, customer, queued, err)
}

// failed classifies the publisher's answer to one change (Deliver).
func (s *Service) failed(ctx context.Context, args notice.Args, change notice.Change, customer uuid.UUID, queued time.Time, err error) error {
	var endpoint *notificationinbox.EndpointError
	var snooze *rivertype.JobSnoozeError
	switch {
	case err == nil, errors.As(err, &snooze):
		return err
	case errors.Is(err, notify.ErrInvalid) || errors.Is(err, notify.ErrConflict):
		if raised := incidents.RecordNoticeRefused(ctx, s.DB, s.Clock.Now(), incidents.NoticeRefused{
			CustomerID: customer, EventID: args.EventID, EventType: change.Kind, Err: err,
		}); raised != nil {
			return raised
		}
		return river.JobCancel(err)
	case errors.Is(err, ErrHeld):
		return err
	case !errors.As(err, &endpoint):
		return err
	case endpoint.Broken:
		if !endpoint.Waiting {
			s.Log.WarnContext(ctx, "customer notices: the destination is broken; its notices wait", "event_id", args.EventID, "endpoint", endpoint.Endpoint, "error", err)
			if raised := incidents.RecordNoticeEndpoint(ctx, s.DB, s.Clock.Now(), incidents.NoticeEndpoint{
				Endpoint: endpoint.Endpoint, Digest: endpoint.Digest, Broken: true, Err: endpoint.Err}); raised != nil {
				return raised
			}
		}
		return fmt.Errorf("%w: %w", ErrWaits, err)
	}
	s.Log.WarnContext(ctx, "customer notices: the destination did not take a notice; it is tried again", "event_id", args.EventID,
		"event_type", change.Kind, "endpoint", endpoint.Endpoint, "error", err)
	//openrails:clock River queues and snoozes on its own wall clock
	if !queued.IsZero() && time.Since(queued) >= Late {
		if raised := incidents.RecordNoticeEndpoint(ctx, s.DB, s.Clock.Now(), incidents.NoticeEndpoint{
			Endpoint: endpoint.Endpoint, Digest: endpoint.Digest, Err: endpoint.Err}); raised != nil {
			return raised
		}
	}
	return fmt.Errorf("%w: %w", ErrHeld, err)
}

// publication is the fact's notice of kind to customer, its id and sequence
// unset; false when its merchant is gone. It notes in d the customer's
// contact and the message's sender, for a direct send.
func (s *Service) publication(ctx context.Context, kind string, data billing.NotificationData, fact gen.GetNoticeFactRow, customer uuid.UUID, d *notice.Delivery) (notify.Publication, bool, error) {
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
		d.Contact = &notice.Contact{Name: contact.Name, Email: contact.Email}
	}
	data.NoticeKind = ""
	m, err := s.compose(ctx, mid.UUID(), kind, data, fact.OccurredAt, customer, contact)
	if err != nil {
		return notify.Publication{}, false, err
	}
	d.From = m.From
	raw, err := json.Marshal(contentOf(m, merchantRow.Slug))
	if err != nil {
		return notify.Publication{}, false, err
	}
	return notify.Publication{RecipientID: customer.String(), Kind: Category(kind), Data: raw, CreatedAt: fact.OccurredAt,
		ActionRequested: billing.CustomerNotificationActionRequested(kind)}, true, nil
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

// recipient is why a direct send of a fact with data to customerID sends
// nothing: a PSP that moves no real money, no sender, no address.
func (s *Service) recipient(ctx context.Context, merchantID, customerID uuid.UUID, data billing.NotificationData) (string, error) {
	test, err := s.DB.Gen(ctx).CustomerMessageOnTestPSP(ctx, gen.CustomerMessageOnTestPSPParams{
		MerchantID: merchantID, PaymentID: optional(data.PaymentID.UUID()),
		InvoiceID: optional(data.InvoiceID.UUID()), SubscriptionID: optional(data.SubscriptionID.UUID()), PspID: optional(data.PSPID.UUID()),
	})
	if err != nil || test {
		return skipTestEnvironment, err
	}
	if s.Email == nil {
		return skipNoSender, nil
	}
	found, err := s.Contacts.Contacts(ctx, billing.MerchantID(merchantID), []uuid.UUID{customerID})
	if err != nil {
		return "", err
	}
	if _, err := mail.ParseAddress(found[customerID].Email); err != nil {
		return skipNoContact, nil
	}
	return "", nil
}

// Fate is why the notice job would tell nothing of a fact of eventType with
// data about customerID; "" tells it (but for the rate cap of a direct send).
// It writes nothing.
func (s *Service) Fate(ctx context.Context, merchantID, customerID uuid.UUID, eventType string, data billing.NotificationData) (string, error) {
	settings, err := s.Profiles.Messages(ctx)
	if err != nil {
		return "", err
	}
	_, changesNotice := notice.Of(eventType, data, "")
	if !Published(settings, eventType, data, changesNotice) {
		return skipDisabled, nil
	}
	if notice.OneTimeFact(eventType, changesNotice) {
		posture, err := (controls.View{DB: s.DB}).Read(ctx, merchantID)
		if err != nil {
			return "", err
		}
		if posture.ReadOnly() {
			return skipReadOnly, nil
		}
	}
	issuer := ""
	row, err := s.DB.Gen(ctx).GetCustomer(ctx, gen.GetCustomerParams{MerchantID: merchantID, ID: customerID})
	switch {
	case err == nil && row.Issuer != nil:
		issuer = *row.Issuer
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return "", err
	}
	publishes, err := s.Destinations.Publishes(ctx, billing.MerchantID(merchantID), issuer)
	if err != nil {
		return "", err
	}
	if publishes {
		test, err := s.DB.Gen(ctx).CustomerMessageOnTestPSP(ctx, gen.CustomerMessageOnTestPSPParams{
			MerchantID: merchantID, PaymentID: optional(data.PaymentID.UUID()),
			InvoiceID: optional(data.InvoiceID.UUID()), SubscriptionID: optional(data.SubscriptionID.UUID()), PspID: optional(data.PSPID.UUID()),
		})
		if err != nil || test {
			return skipTestEnvironment, err
		}
		return "", nil
	}
	if !Enabled(settings, eventType, data) {
		return skipDisabled, nil
	}
	return s.recipient(ctx, merchantID, customerID, data)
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
