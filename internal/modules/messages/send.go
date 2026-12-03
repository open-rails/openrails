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
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/alerting"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// Why a fact sends no message (Fate).
const (
	skipDisabled        = "disabled"
	skipTestEnvironment = "test_environment"
	skipNoSender        = "no_sender"
	skipNoContact       = "no_contact"
)

// Send tells the customer the job's fact, once. It sends nothing for a fact
// erased or pruned, a readonly merchant, an event type the merchant does
// not send, a fact on a PSP that moves no real money or a customer without
// an address. Past RateCap in a RateWindow it waits for the next window; a
// refused destination ends it; another failure is retried with River's
// backoff. A message MaxWait old is dropped instead of waiting again.
func (s *Service) Send(ctx context.Context, args billingfact.SendArgs) error {
	ctx = merchant.WithID(ctx, billing.MerchantID(args.MerchantID))
	q := s.DB.Gen(ctx)
	fact, err := q.GetNoticeFact(ctx, gen.GetNoticeFactParams{MerchantID: args.MerchantID, ID: billingfact.EventID(args.FactID)})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	posture, err := (controls.View{DB: s.DB}).Read(ctx, args.MerchantID)
	if err != nil || posture.ReadOnly() {
		return err
	}
	customer, err := uuid.Parse(fact.CustomerID)
	if err != nil {
		return river.JobCancel(fmt.Errorf("customer message of %s: customer: %w", args.FactID, err))
	}
	var data billing.NotificationData
	if err := json.Unmarshal(fact.Data, &data); err != nil {
		return river.JobCancel(fmt.Errorf("customer message of %s: %w", args.FactID, err))
	}
	settings, err := s.Profiles.Messages(ctx)
	if err != nil {
		return err
	}
	if !Enabled(settings, fact.EventType, data) {
		return nil
	}
	skip, contact, err := s.recipient(ctx, args.MerchantID, customer, data)
	if err != nil || skip != "" {
		return err
	}
	m, err := s.compose(ctx, args.MerchantID, fact.EventType, data, fact.OccurredAt, customer, contact)
	if err != nil {
		return err
	}
	m.ID = billingfact.EventID(args.FactID)
	expired := s.Clock.Now().Sub(fact.RecordedAt) >= MaxWait
	key := fmt.Sprintf("customer_message:%s:%s", args.MerchantID, customer)
	if sent, left := s.Abuse.Count(ctx, key, 1, RateWindow); sent > RateCap {
		s.Abuse.Count(ctx, key, -1, RateWindow)
		return s.capped(ctx, customer, fact.EventType, args.FactID, expired, left)
	}
	err = s.Email.Send(ctx, m)
	if err == nil {
		return nil
	}
	s.Abuse.Count(ctx, key, -1, RateWindow)
	if message.IsRefused(err) || errors.Is(err, message.ErrNoAddress) || expired {
		// The sender's error can quote the address: it is not logged.
		s.Log.WarnContext(ctx, "customer messages: not sent", "merchant_id", args.MerchantID, "fact_id", args.FactID,
			"event_type", fact.EventType, "refused", message.IsRefused(err), "expired", expired)
		return nil
	}
	return err
}

// capped holds a message past the customer's cap until the window ends,
// with the merchant's finding, or drops one too old to wait.
func (s *Service) capped(ctx context.Context, customer uuid.UUID, eventType string, factID uuid.UUID, expired bool, left time.Duration) error {
	if err := alerting.RecordMessageRateLimit(ctx, s.DB, s.Clock.Now(), alerting.MessageRateLimit{
		CustomerID: customer, FactID: factID, EventType: eventType, Cap: RateCap, Window: RateWindow, MaxWait: MaxWait,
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

// Fate is why the send job would send no message of a fact of eventType with
// data about customerID; "" sends it (but for the rate cap). It writes
// nothing.
func (s *Service) Fate(ctx context.Context, merchantID, customerID uuid.UUID, eventType string, data billing.NotificationData) (string, error) {
	settings, err := s.Profiles.Messages(ctx)
	if err != nil {
		return "", err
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
