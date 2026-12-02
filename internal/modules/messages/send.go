package messages

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/mail"
	"net/textproto"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/alerting"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	delivery "github.com/open-rails/user-intelligence/delivery/postgres"
)

// Send settles args' message on the job's attempt. A message already settled
// or erased is done. Each attempt resolves, in order, whether the merchant's
// provider writes are readonly, whether the merchant sends its event type,
// whether the fact's PSP moves real money and the customer's address; each
// that stops it is where it ends. Otherwise it renders it, and sends it
// unless the hourly cap holds it. The cap, a mail outage and a refused
// sender snooze the job without using an attempt until the message is
// MaxWait old; then it ends. On the last attempt another error fails it.
func (s *Service) Send(ctx context.Context, args billingfact.SendArgs, last bool) error {
	ctx = merchant.WithID(ctx, billing.MerchantID(args.MerchantID))
	q := s.DB.Gen(ctx)
	receipt, err := db.MessageReceipts(q).Get(ctx, q.DBTX(), delivery.Key{ScopeID: args.MerchantID, ID: args.MessageID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if receipt.Status != statusQueued && receipt.Status != statusSending {
		return nil
	}
	m := messageForDelivery{Receipt: receipt}
	e, err := q.GetNotificationFactForDelivery(ctx, gen.GetNotificationFactForDeliveryParams{
		MerchantID: args.MerchantID, ID: "ntf_" + receipt.SourceID.String(),
	})
	if err == nil {
		m.Data, m.OccurredAt = e.Data, &e.OccurredAt
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	err = s.send(ctx, m, last)
	if err != nil && last {
		var failed sendError
		var snoozed *river.JobSnoozeError
		if !errors.As(err, &failed) && !errors.As(err, &snoozed) {
			_ = s.settle(ctx, m, settled{status: statusFailed, attempts: m.Attempts, code: errUnavailable})
		}
	}
	return err
}

type messageForDelivery struct {
	delivery.Receipt
	Data       []byte
	OccurredAt *time.Time
}

// maxRecipient is the longest address the log holds.
const maxRecipient = 320

const (
	// outageRetry is how long a message waits out a mail outage or a
	// refused sender.
	outageRetry = 15 * time.Minute
	// capRetry is how long a message past the cap waits: about one send
	// leaves the window meanwhile.
	capRetry = RateWindow / RateCap
	// sendFailingAttempts is the attempt whose failure raises the
	// send-failing finding: one blip is not an outage.
	sendFailingAttempts = 3
)

// expired is whether m has waited as long as a message may.
func expired(m messageForDelivery, now time.Time) bool {
	return now.Sub(m.CreatedAt) >= MaxWait
}

// sendError is a send the sender refused, its message settled already.
type sendError struct{ error }

func (s *Service) send(ctx context.Context, m messageForDelivery, last bool) error {
	end := func(status delivery.Status, code string) error {
		return s.settle(ctx, m, settled{status: status, attempts: m.Attempts, code: code})
	}
	posture, err := (controls.View{DB: s.DB}).Read(ctx, m.ScopeID)
	if err != nil {
		return err
	}
	if posture.ReadOnly() {
		return end(statusReadOnly, "")
	}
	settings, err := s.Profiles.Messages(ctx)
	if err != nil {
		return err
	}
	var data billing.NotificationData
	unreadable := m.Data != nil && json.Unmarshal(m.Data, &data) != nil
	if !Enabled(settings, m.Category, data) {
		return end(statusDisabled, "")
	}
	if m.Data == nil || m.OccurredAt == nil {
		return end(statusFailed, errEventMissing)
	}
	if unreadable {
		return end(statusFailed, errEventUnreadable)
	}
	r, err := s.recipient(ctx, m.ScopeID, m.SubjectID, data)
	if err != nil {
		return err
	}
	if r.status != "" {
		if err := end(r.status, r.code); err != nil || r.code != errNoSender {
			return err
		}
		return s.noSender(ctx)
	}
	contact, to := r.contact, r.to
	profile, err := s.profile(ctx)
	if err != nil {
		return err
	}
	units, err := s.Profiles.Registry(ctx)
	if err != nil {
		return err
	}
	greet := contact.Name
	if greet == "" {
		greet = contact.Username
	}
	product, err := s.productName(ctx, m.ScopeID, data)
	if err != nil {
		return err
	}
	content, err := s.render(ctx, settings, messageData(fact{
		EventType: m.Category, Data: data, OccurredAt: *m.OccurredAt, CustomerID: m.SubjectID,
		Customer: greet, ProductName: product, Profile: profile, Units: units,
	}))
	var retry hostError
	switch {
	case errors.As(err, &retry) && !last:
		return err
	case err != nil:
		s.Log.WarnContext(ctx, "customer messages: render failed", "merchant_id", m.ScopeID, "message_id", m.ID, "event_type", m.Category, logx.Err(err))
		return end(statusFailed, errRenderFailed)
	}
	claimed, err := s.claim(ctx, m, to.Address)
	if err != nil || !claimed {
		return err
	}
	attempts := m.Attempts + 1
	sendErr := s.Email.Send(ctx, config.Email{
		From: config.EmailAddress{Name: profile.DisplayName, Address: profile.FromEmail}, To: to.Address,
		Subject: content.Subject, Text: content.Text, HTML: content.HTML,
	})
	now := s.Clock.Now().UTC()
	if sendErr == nil {
		if err := s.settle(ctx, m, settled{status: statusSent, attempts: attempts, sentAt: &now}); err != nil {
			return err
		}
		s.senderAccepted(ctx, profile.FromEmail)
		return nil
	}
	refusal, step, reply := refusalOf(sendErr)
	if refusal == recipientRefused {
		return s.settle(ctx, m, settled{status: statusFailed, attempts: attempts, code: errRefused})
	}
	code := errSendFailed
	switch {
	case refusal == senderRefused && step == stepFrom:
		code = errNoFromAddress
	case refusal == senderRefused:
		code = errSenderRefused
	}
	// A wait uses no attempt; a message too old to wait again ends.
	waits, ended := refusal.waits(), false
	if waits && expired(m, now) {
		waits, ended = false, true
	}
	status := statusQueued
	if ended || last && !waits {
		status = statusFailed
	}
	settleErr := s.settle(ctx, m, settled{status: status, attempts: attempts, code: code})
	switch {
	case refusal == senderRefused || refusal == dataRefused:
		settleErr = errors.Join(settleErr, s.senderRefused(ctx, m, profile.FromEmail, step, reply, now))
	case attempts >= sendFailingAttempts:
		settleErr = errors.Join(settleErr, s.sendFailing(ctx, m, profile.FromEmail, attempts))
	}
	switch {
	case waits:
		return errors.Join(river.JobSnooze(outageRetry), settleErr)
	case settleErr != nil:
		return errors.Join(sendErr, settleErr)
	case ended:
		return nil
	}
	return sendError{sendErr}
}

// recipient is whom a readable, enabled message goes to, or the status it
// ends with instead (a test PSP's, no sender, no contact).
type recipient struct {
	status  delivery.Status
	code    string
	contact identity.Contact
	to      *mail.Address
}

func (s *Service) recipient(ctx context.Context, merchantID, customerID uuid.UUID, data billing.NotificationData) (recipient, error) {
	test, err := s.DB.Gen(ctx).CustomerMessageOnTestPSP(ctx, gen.CustomerMessageOnTestPSPParams{
		MerchantID: merchantID, PaymentID: optional(data.PaymentID.UUID()),
		InvoiceID: optional(data.InvoiceID.UUID()), SubscriptionID: optional(data.SubscriptionID.UUID()), PspID: optional(data.PSPID.UUID()),
	})
	if err != nil {
		return recipient{}, err
	}
	if test {
		return recipient{status: statusTestEnvironment}, nil
	}
	if s.Email == nil {
		return recipient{status: statusFailed, code: errNoSender}, nil
	}
	found, err := s.Contacts.Contacts(ctx, billing.MerchantID(merchantID), []uuid.UUID{customerID})
	if err != nil {
		return recipient{}, err
	}
	contact := found[customerID]
	if contact.Email == "" {
		return recipient{status: statusNoContact}, nil
	}
	to, err := mail.ParseAddress(contact.Email)
	if err != nil || len(to.Address) > maxRecipient {
		return recipient{status: statusFailed, code: errInvalidRecipient}, nil
	}
	return recipient{contact: contact, to: to}, nil
}

// Fate is what the send job would do with a message of a fact of eventType
// with data about customerID: "" sends it (but for the rate cap), else the
// status it ends with and why. It writes nothing.
func (s *Service) Fate(ctx context.Context, merchantID, customerID uuid.UUID, eventType string, data billing.NotificationData) (billing.MessageStatus, string, error) {
	settings, err := s.Profiles.Messages(ctx)
	if err != nil {
		return "", "", err
	}
	if !Enabled(settings, eventType, data) {
		return APIStatus(statusDisabled), "", nil
	}
	r, err := s.recipient(ctx, merchantID, customerID, data)
	if err != nil || r.status == "" {
		return "", "", err
	}
	return APIStatus(r.status), r.code, nil
}

// claim marks the message sending to recipient unless the customer was sent
// RateCap messages in the last RateWindow; then it waits, its job snoozed,
// or once MaxWait old it is rate_limited, and the merchant has a finding.
// False when it does not send, as when another send claimed or ended it
// since m was read.
func (s *Service) claim(ctx context.Context, m messageForDelivery, recipient string) (bool, error) {
	now := s.Clock.Now().UTC()
	claimed, waits := false, false
	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		store := db.MessageReceipts(gen.New(tx))
		result, err := store.Claim(ctx, tx, m.Receipt, delivery.Attempt{Address: recipient, Now: now, Since: now.Add(-RateWindow), Limit: RateCap})
		if err != nil || result == delivery.Stale {
			return err
		}
		if result == delivery.Capped {
			if waits = !expired(m, now); !waits {
				settled, err := store.Settle(ctx, tx, m.Receipt, delivery.Settlement{Status: statusRateLimited, Now: now})
				if err != nil || !settled {
					return err
				}
			}
			return alerting.RecordMessageRateLimit(ctx, s.DB.NewWithPgxTx(tx), now, alerting.MessageRateLimit{
				CustomerID: m.SubjectID, MessageID: m.ID, EventType: m.Category, Cap: RateCap, Window: RateWindow, MaxWait: MaxWait,
			})
		}
		claimed = true
		return nil
	})
	if err == nil && waits {
		return false, river.JobSnooze(capRetry)
	}
	return claimed, err
}

// settled is where a message moves.
type settled struct {
	status   delivery.Status
	attempts int32
	code     string
	sentAt   *time.Time
}

// settleTimeout bounds a settle. It runs whatever the job's context says, so
// a message the sender took, or its last attempt's failure, is recorded
// after a timeout too.
const settleTimeout = 10 * time.Second

func (s *Service) settle(ctx context.Context, m messageForDelivery, v settled) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	q := s.DB.Gen(ctx)
	m.Attempts = v.attempts
	next := delivery.Settlement{Status: v.status, ErrorCode: v.code, SentAt: v.sentAt, Now: s.Clock.Now().UTC()}
	_, err := db.MessageReceipts(q).Settle(ctx, q.DBTX(), m.Receipt, next)
	return err
}

// senderAccepted resolves the merchant's mail findings: the sender took a
// message from from. A failure waits for the next message.
func (s *Service) senderAccepted(ctx context.Context, from string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	if err := errors.Join(alerting.ResolveMessageSenderRefused(ctx, s.DB, from), alerting.ResolveMessageSendFailing(ctx, s.DB, from),
		alerting.ResolveMessageNoSender(ctx, s.DB)); err != nil {
		s.Log.WarnContext(ctx, "customer messages: mail findings were not resolved", logx.Err(err))
	}
}

// senderRefused raises the merchant's finding for a sender the mail server
// refused at step, or one with no From address.
func (s *Service) senderRefused(ctx context.Context, m messageForDelivery, from, step string, reply *textproto.Error, now time.Time) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	r := alerting.MessageSenderRefusal{From: from, Step: step, MessageID: m.ID, EventType: m.Category, MaxWait: MaxWait}
	if reply != nil {
		r.Code = reply.Code
		// A reply to DATA can quote the recipient.
		if step != "DATA" {
			r.Reply = reply.Msg
		}
	}
	return alerting.RecordMessageSenderRefused(ctx, s.DB, now, r)
}

// sendFailing raises the send-failing finding of from.
func (s *Service) sendFailing(ctx context.Context, m messageForDelivery, from string, attempts int32) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	return alerting.RecordMessageSendFailing(ctx, s.DB, alerting.MessageSendFailure{From: from, Attempts: attempts, MessageID: m.ID, EventType: m.Category})
}

// noSender raises the merchant's no-sender finding.
func (s *Service) noSender(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	return alerting.RecordMessageNoSender(ctx, s.DB)
}

// hostError is a failure of the host's renderer: retried like a send.
type hostError struct{ error }

// render renders data's message: the host's renderer's when it takes it, else
// the merchant's templates over the built-in ones. Contacts carry no
// language, so it is written in the merchant's default.
func (s *Service) render(ctx context.Context, settings billing.MessageSettings, data billing.MessageData) (billing.MessageContent, error) {
	if s.Renderer != nil {
		data.Language = languages(settings, "")[0]
		content, ok, err := s.Renderer(ctx, data)
		if err != nil {
			return content, hostError{err}
		}
		if ok {
			if strings.TrimSpace(content.Subject) == "" || strings.TrimSpace(content.Text) == "" && strings.TrimSpace(content.HTML) == "" {
				return content, errors.New("the host's renderer returned no subject or body")
			}
			return content, nil
		}
	}
	return Render(settings, "", data)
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

// profile is the merchant's profile: its name, links and from address.
func (s *Service) profile(ctx context.Context) (models.MerchantProfileConfiguration, error) {
	cfg, _, err := s.Profiles.Get(ctx)
	if errors.Is(err, merchantconfig.ErrNoSettings) {
		return models.MerchantProfileConfiguration{}, nil
	}
	return cfg.Profile, err
}

// refusal is what a sender's error says of the message.
type refusal int

const (
	// retryable: another attempt may send it; it uses one.
	retryable refusal = iota
	// recipientRefused: the mail server refused the recipient for good.
	recipientRefused
	// senderRefused: the deployment's sender cannot send as it is (a 5xx to
	// AUTH or MAIL FROM, or no From address); the message waits for it.
	senderRefused
	// dataRefused: a 5xx to DATA, which may be about this message (its size
	// or content); it uses an attempt like any retry.
	dataRefused
	// outage: the mail server, or the way to it, is down (a network error, a
	// timeout, a 4xx before RCPT TO); the message waits.
	outage
)

// waits is whether the message waits without using an attempt.
func (r refusal) waits() bool { return r == senderRefused || r == outage }

// stepFrom is senderRefused's step for a send with no From address.
const stepFrom = "From"

// refusalOf reads a sender's error, with the step a sender refusal answered.
// helpers/smtp names the step a reply answered ("smtp: RCPT TO: 550 …") and
// exposes nothing else, so the step is read from its text: only a 5xx to
// RCPT TO refuses this recipient for good.
func refusalOf(err error) (refusal, string, *textproto.Error) {
	if errors.Is(err, config.ErrNoFromAddress) {
		return senderRefused, stepFrom, nil
	}
	if errors.Is(err, context.Canceled) {
		return retryable, "", nil
	}
	var reply *textproto.Error
	if !errors.As(err, &reply) {
		var network net.Error
		if errors.As(err, &network) || errors.Is(err, context.DeadlineExceeded) {
			return outage, "", nil
		}
		return retryable, "", nil
	}
	step := ""
	for _, s := range []string{"RCPT TO", "MAIL FROM", "AUTH", "DATA"} {
		if strings.Contains(err.Error(), s+": ") {
			step = s
			break
		}
	}
	switch {
	case reply.Code >= 400 && reply.Code <= 499 && step != "RCPT TO" && step != "DATA":
		return outage, "", reply
	case reply.Code < 500 || reply.Code > 599:
		return retryable, "", reply
	}
	switch step {
	case "RCPT TO":
		return recipientRefused, step, reply
	case "MAIL FROM", "AUTH":
		return senderRefused, step, reply
	case "DATA":
		return dataRefused, step, reply
	}
	return retryable, "", reply
}

func optional(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}
