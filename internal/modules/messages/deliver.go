package messages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"slices"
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

// ErrHeld is a notice that waits and is tried again with backoff, never
// given up: its merchant's writes are readonly.
var ErrHeld = notificationinbox.ErrHeld

// Waiting is a notice that waits For before it is tried again, never given
// up: its endpoint's next call is not due, or its own call failed (Called),
// and another notice calls next. Late: the endpoint has failed for a day.
type Waiting struct {
	For    time.Duration
	Called bool
	Late   bool
	Detail string
	Err    error
}

func (w *Waiting) Error() string {
	return "customer notice waits for its destination: " + w.Err.Error()
}

func (w *Waiting) Unwrap() error { return w.Err }

// ErrSendFailed is a direct send the sender failed: the one failure River's
// backoff retries, notice.Attempts in all.
var ErrSendFailed = errors.New("customer message send failed")

// ErrDirectory is a direct send whose contact directory did not answer.
var ErrDirectory = errors.New("customer directory unavailable")

// ErrNoContact is a direct send to a customer neither the host's directory
// nor the notifier's own contacts give an email address: held until one
// does, or the message is MaxWait old.
var ErrNoContact = errors.New("customer has no email address")

// HeldLate is how old a held notice's fact is when its notices.endpoint item
// is raised.
const HeldLate = 24 * time.Hour

// Deliver tells the customer the job's fact: it decides what every
// destination is told, builds the notice and hands it to the merchant's one
// publisher (Channels.Publisher), which takes it to the destination the
// customer's issuer picks: a document endpoint, the embedded host's
// publisher, or direct (Direct). Nothing is told of a fact erased or pruned,
// a customer erased (its row gone, or its erasure on the log: nothing
// recorded after it is told), an event type the merchant does not tell (Published), a
// one-time fact recorded or told while the merchant's writes are readonly,
// or a one-time fact MaxWait old (a backlog's, logged; age). A notice carries the
// livemode its fact was recorded with (notice.Args): the destination
// decides, and direct sends none not in livemode. A withdrawal is always
// handed on, a customer's erasure's too (withdrawErased). A publication
// names its recipient and looks up no contact: its receiver holds the
// customer's.
//
// The publisher's failure is classified here: a refusal (notify.ErrInvalid,
// notify.ErrConflict) cancels the job with notices.refused; an endpoint that
// fails (notificationinbox.EndpointError) raises notices.endpoint at once
// when misconfigured, else once it has failed for a day, and the notice
// waits for its next call (Waiting); a direct send's failure is
// ErrSendFailed. Anything else (the configuration, the database, the
// directory) is returned as is, and the job holds it with backoff.
//
// A notice held a day past its fact, but by readonly writes, a failed send
// or an endpoint that is late itself, is an item of notices.endpoint named by
// its fact, which clears when it is told.
func (s *Service) Deliver(ctx context.Context, args notice.Args) error {
	ctx = merchant.WithID(ctx, billing.MerchantID(args.MerchantID))
	var fact gen.GetNoticeFactRow
	err := s.deliver(ctx, args, &fact)
	if fact.RecordedAt.IsZero() || age(fact) < HeldLate {
		return err
	}
	var cancel *rivertype.JobCancelError
	if err == nil || errors.As(err, &cancel) {
		return errors.Join(err, incidents.ClearOn(ctx, s.DB, incidents.NoticesEndpoint, "", args.EventID))
	}
	if detail, ok := heldFor(err); ok {
		raised := incidents.RecordNoticeHeld(ctx, s.DB, s.Clock.Now(), incidents.NoticeHeld{EventID: args.EventID, EventType: fact.EventType, Detail: detail})
		return errors.Join(err, raised)
	}
	return err
}

// age is how long ago fact was recorded, on the database's clock that
// recorded it, as the notice circuits judge: never Deps.Clock.
func age(fact gen.GetNoticeFactRow) time.Duration { return fact.ReadAt.Sub(fact.RecordedAt) }

// heldFor is what a person may read of why a notice is held, when its own
// item tells it: not a hold of readonly writes or of the rate cap, a direct
// send River retries, nor a wait for an endpoint late itself, whose own item
// tells it.
func heldFor(err error) (string, bool) {
	var snooze *rivertype.JobSnoozeError
	var waiting *Waiting
	switch {
	case errors.As(err, &snooze), errors.Is(err, ErrSendFailed):
		return "", false
	case errors.As(err, &waiting):
		return waiting.Detail, waiting.Called && !waiting.Late
	case errors.Is(err, ErrHeld):
		return "", false
	case errors.Is(err, ErrDirectory):
		return "the customer directory did not answer", true
	case errors.Is(err, ErrNoContact):
		return "the customer directory holds no email address for the customer", true
	}
	return "the merchant's configuration or OpenRails' database could not be read; the logs name the error", true
}

func (s *Service) deliver(ctx context.Context, args notice.Args, out *gen.GetNoticeFactRow) error {
	if len(args.Erased) > 0 {
		return s.withdrawErased(ctx, args, out)
	}
	mid := billing.MerchantID(args.MerchantID)
	q := s.DB.Gen(ctx)
	fact, err := q.GetNoticeFact(ctx, gen.GetNoticeFactParams{MerchantID: args.MerchantID, ID: args.EventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	*out = fact
	if fact.CustomerErased {
		return nil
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
	if oneTime && args.ReadOnly {
		return nil
	}
	if old := age(fact); oneTime && old >= MaxWait {
		s.Log.WarnContext(ctx, "customer notices: too old to tell; dropped", "merchant_id", mid, "event_id", args.EventID,
			"event_type", fact.EventType, "age", old.Round(time.Minute).String())
		return nil
	}
	row, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: args.MerchantID, ID: customer})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	delivery := notice.Delivery{EventID: args.EventID, Age: age(fact)}
	if row.Issuer != nil {
		delivery.Issuer = *row.Issuer
	}
	id, sequence := notice.ID(mid.UUID(), change.Key), fact.RecordedAt.UnixMicro()
	publisher := s.Destinations.Publisher(s.DB, mid, s.Direct())
	if change.Withdrawn {
		err = publisher.Withdraw(notice.WithDelivery(ctx, delivery), []notify.Withdrawal{{RecipientID: customer.String(), ID: id, Sequence: sequence}})
		return s.failed(ctx, args, change, customer, err)
	}
	settings, err := s.Profiles.Messages(ctx)
	if err != nil {
		return err
	}
	if !Published(settings, change.Kind, data, changesNotice) {
		return nil
	}
	posture, err := (controls.View{DB: s.DB}).Read(ctx, args.MerchantID)
	if err != nil {
		return err
	}
	if delivery.ReadOnly = posture.ReadOnly(); delivery.ReadOnly && oneTime {
		return nil
	}
	delivery.Send = !notice.IsNoticeFact(fact.EventType) && !args.ReadOnly && Enabled(settings, fact.EventType, data)
	publication, ok, err := s.publication(ctx, change.Kind, data, fact, customer, args.Livemode, &delivery)
	if err != nil || !ok {
		return err
	}
	publication.ID, publication.Sequence = id, sequence
	err = publisher.Publish(notice.WithDelivery(ctx, delivery), []notify.Publication{publication})
	return s.failed(ctx, args, change, customer, err)
}

// withdrawErased withdraws at the customer's destination the notices its
// erasure names (notice.Args.Erased), in batches, each under the sequence of
// its customer.erased fact: past every change its customer's facts made, so
// a publication of theirs that arrives later is ignored. A withdrawal of a
// notice never shown leaves the receiver its fence alone. A batch the
// destination refuses holds back none of the rest: the notices it named are
// an item of notices.refused, and the job completes. Direct keeps no notice
// and ignores them.
func (s *Service) withdrawErased(ctx context.Context, args notice.Args, out *gen.GetNoticeFactRow) error {
	mid := billing.MerchantID(args.MerchantID)
	q := s.DB.Gen(ctx)
	fact, err := q.GetErasureFact(ctx, gen.GetErasureFactParams{MerchantID: args.MerchantID, ID: args.EventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	out.EventType, out.RecordedAt, out.ReadAt = string(billing.HostEventCustomerErased), fact.RecordedAt, fact.ReadAt
	customer, err := uuid.Parse(fact.CustomerID)
	if err != nil {
		return river.JobCancel(fmt.Errorf("erasure %s: customer: %w", args.EventID, err))
	}
	row, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: args.MerchantID, ID: customer})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	delivery := notice.Delivery{EventID: args.EventID, Age: age(*out)}
	if row.Issuer != nil {
		delivery.Issuer = *row.Issuer
	}
	publisher := s.Destinations.Publisher(s.DB, mid, s.Direct())
	sequence := fact.RecordedAt.UnixMicro()
	var refused []string
	var refusal error
	for keys := range slices.Chunk(args.Erased, notify.MaxMutations) {
		batch := make([]notify.Withdrawal, len(keys))
		for i, key := range keys {
			batch[i] = notify.Withdrawal{RecipientID: customer.String(), ID: notice.ID(mid.UUID(), key), Sequence: sequence}
		}
		err := publisher.Withdraw(notice.WithDelivery(ctx, delivery), batch)
		switch {
		case err == nil:
		case errors.Is(err, notify.ErrInvalid) || errors.Is(err, notify.ErrConflict):
			for _, w := range batch {
				refused = append(refused, w.ID)
			}
			refusal = err
		default:
			return s.failed(ctx, args, notice.Change{Kind: out.EventType, Withdrawn: true}, customer, err)
		}
	}
	if len(refused) == 0 {
		return nil
	}
	return incidents.RecordNoticeRefused(ctx, s.DB, s.Clock.Now(), incidents.NoticeRefused{
		CustomerID: customer, EventID: args.EventID, EventType: out.EventType, Notices: refused, Err: refusal})
}

// failed classifies the publisher's answer to one change (Deliver).
func (s *Service) failed(ctx context.Context, args notice.Args, change notice.Change, customer uuid.UUID, err error) error {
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
	case !errors.As(err, &endpoint):
		return err
	}
	waiting := &Waiting{For: endpoint.Wait, Called: endpoint.Called, Late: endpoint.Late, Detail: endpoint.Detail, Err: err}
	if !endpoint.Called {
		return waiting
	}
	s.Log.WarnContext(ctx, "customer notices: the destination did not take a notice", "event_id", args.EventID, "event_type", change.Kind,
		"endpoint", endpoint.Endpoint, "misconfigured", endpoint.Misconfigured, "error", err)
	if endpoint.Misconfigured || endpoint.Late {
		if raised := incidents.RecordNoticeEndpoint(ctx, s.DB, s.Clock.Now(), incidents.NoticeEndpoint{
			Endpoint: endpoint.Endpoint, Digest: endpoint.Digest, Detail: endpoint.Detail, Misconfigured: endpoint.Misconfigured}); raised != nil {
			return raised
		}
	}
	return waiting
}

// publication is the fact's notice of kind to customer, its id and sequence
// unset; false when its merchant is gone. It names the customer by id only
// and notes in d the message's sender, for a direct send.
func (s *Service) publication(ctx context.Context, kind string, data billing.NotificationData, fact gen.GetNoticeFactRow, customer uuid.UUID, livemode bool, d *notice.Delivery) (notify.Publication, bool, error) {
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
	data.NoticeKind = ""
	m, err := s.compose(ctx, mid.UUID(), kind, data, fact.OccurredAt, customer)
	if err != nil {
		return notify.Publication{}, false, err
	}
	d.From = m.From
	raw, err := json.Marshal(contentOf(m, merchantRow.Slug, livemode))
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
	found, err := s.Recipients.Recipients(ctx, billing.MerchantID(merchantID), []uuid.UUID{customerID})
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
		return "", nil
	}
	if !Enabled(settings, eventType, data) {
		return skipDisabled, nil
	}
	return s.recipient(ctx, merchantID, customerID, data)
}

// compose is the fact's message to customer, from the merchant's profile.
func (s *Service) compose(ctx context.Context, merchantID uuid.UUID, eventType string, data billing.NotificationData, at time.Time, customer uuid.UUID) (message.Message, error) {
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
	return compose(fact{
		EventType: eventType, Data: data, OccurredAt: at, CustomerID: customer,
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
