package alerting

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/reconcile"
)

// Operational problems a person must look at are findings, in the one queue
// the console and the findings API read.
const (
	// FindingLedgerUnbooked is a provider event OpenRails could not book; the
	// finding names the command that fixes its case, or says to escalate to engineering.
	FindingLedgerUnbooked reconcile.FindingType = "consistency.ledger.unbooked"
	// FindingSolanaCrankerLowGas is a Solana cranker wallet low on the SOL its
	// pulls pay fees with. It resolves itself once a pull pass finds it funded.
	FindingSolanaCrankerLowGas reconcile.FindingType = "life.solana.cranker_low_gas"
	// FindingCustomerMessagesRateLimited is a customer whose messages reached
	// the hourly cap: something sends them far more than billing should.
	FindingCustomerMessagesRateLimited reconcile.FindingType = "life.customer.messages_rate_limited"
	// FindingCustomerMessagesSenderRefused is a mail server that refused the
	// merchant's sender, or a sender with no From address, so its customer
	// messages wait for it.
	FindingCustomerMessagesSenderRefused reconcile.FindingType = "life.customer.messages_sender_refused"
	// FindingCustomerMessagesSendFailing is a sender whose messages keep
	// failing: a message's third failed attempt raises it.
	FindingCustomerMessagesSendFailing reconcile.FindingType = "life.customer.messages_send_failing"
	// FindingCustomerMessagesNoSender is a deployment with no email sender,
	// so its customer messages fail no_sender.
	FindingCustomerMessagesNoSender reconcile.FindingType = "life.customer.messages_no_sender"
	// FindingWebhookReplayRefused is a signed delivery dated before its
	// replay record would be kept, refused unapplied.
	FindingWebhookReplayRefused reconcile.FindingType = "life.webhook.replay_refused"
)

// LedgerRepair is a provider event OpenRails could not book. Its finding names
// the command that fixes its case, or says to escalate to engineering.
type LedgerRepair struct {
	Provider          string
	Operation         string
	TransactionID     string
	CustomerID        string
	IdempotencyKey    string
	OriginalPaymentID *uuid.UUID
	SubscriptionID    *uuid.UUID
	Err               error
	Metadata          map[string]any
	// Action replaces the generic recommended action when set.
	Action string
}

// RecordLedgerRepair raises a consistency.ledger.unbooked finding. Its subject
// is the IdempotencyKey, else the event itself: its operation, transaction and
// the resources it names. A repeat observes the same finding again.
func RecordLedgerRepair(ctx context.Context, database *db.DB, now time.Time, repair LedgerRepair) error {
	if database == nil {
		return fmt.Errorf("ledger repair: database is required")
	}
	provider := strings.TrimSpace(repair.Provider)
	operation := strings.TrimSpace(repair.Operation)
	transaction := strings.TrimSpace(repair.TransactionID)
	evidence := map[string]any{"provider": provider, "operation": operation, "fired_at": now.UTC().Format(time.RFC3339)}
	if transaction != "" {
		evidence["transaction_id"] = transaction
	}
	if customer := strings.TrimSpace(repair.CustomerID); customer != "" {
		id, err := billing.ParseCustomerID(customer)
		if err != nil {
			return fmt.Errorf("ledger repair: customer: %w", err)
		}
		evidence["customer_id"] = id.String()
	}
	if repair.OriginalPaymentID != nil {
		evidence["original_payment_id"] = billing.PaymentID(*repair.OriginalPaymentID).String()
	}
	if repair.SubscriptionID != nil {
		evidence["subscription_id"] = billing.SubscriptionID(*repair.SubscriptionID).String()
	}
	if repair.Err != nil {
		evidence["error"] = repair.Err.Error()
	}
	metadata := map[string]any{}
	for key, value := range repair.Metadata {
		if strings.TrimSpace(key) != "" {
			metadata[key] = value
		}
	}
	if len(metadata) > 0 {
		evidence["metadata"] = metadata
	}
	subject := strings.TrimSpace(repair.IdempotencyKey)
	if subject == "" {
		// The same unbookable event is the same finding; a transaction alone
		// does not tell two refunds of it apart.
		subject = strings.Join([]string{provider, operation, transaction}, ":") + ":" +
			repairDigest(provider, operation, transaction, evidence["customer_id"], evidence["original_payment_id"], evidence["subscription_id"], evidence["error"], metadata)
	}
	action := strings.TrimSpace(provider + " " + operation)
	if transaction != "" {
		action += " (transaction " + transaction + ")"
	}
	action += " was not booked to the ledger"
	if repair.Err != nil {
		action += ": " + repair.Err.Error()
	}
	action += ". No OpenRails command books it; escalate it to engineering."
	if repair.Action != "" {
		action = repair.Action
	}
	_, err := (&reconcile.PGStore{DB: database}).RaiseFinding(ctx, reconcile.RaisedFinding{
		Type: FindingLedgerUnbooked, SubjectKey: subject,
		RecommendedAction: action, Evidence: evidence,
	})
	if err != nil {
		return fmt.Errorf("ledger repair: %w", err)
	}
	return nil
}

// repairDigest names an unbookable event by its operation and the resources
// it is about, so distinct events never share a finding.
func repairDigest(parts ...any) string {
	raw, _ := json.Marshal(parts)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}

// CrankerGas is one Solana cranker wallet's SOL balance on a merchant's PSP.
type CrankerGas struct {
	PSPID     uuid.UUID
	Wallet    string
	Network   string
	Lamports  uint64
	Threshold uint64
}

func (g CrankerGas) subject() string { return g.PSPID.String() + ":" + g.Wallet }

// RecordCrankerGas raises the wallet's low-gas finding when it is below its
// threshold, and resolves it when it is not.
func RecordCrankerGas(ctx context.Context, database *db.DB, now time.Time, gas CrankerGas) error {
	if database == nil {
		return fmt.Errorf("cranker gas: database is required")
	}
	store := &reconcile.PGStore{DB: database}
	if gas.Lamports >= gas.Threshold {
		return store.ResolveRaisedFinding(ctx, FindingSolanaCrankerLowGas, gas.subject())
	}
	_, err := store.RaiseFinding(ctx, reconcile.RaisedFinding{
		Type: FindingSolanaCrankerLowGas, SubjectKey: gas.subject(),
		RecommendedAction: fmt.Sprintf("Solana cranker %s on %s has %d lamports, below %d: top it up with SOL or its pulls fail. It resolves itself once a pull pass finds it funded.",
			gas.Wallet, gas.Network, gas.Lamports, gas.Threshold),
		Evidence: map[string]any{"psp_id": gas.PSPID.String(), "wallet": gas.Wallet, "network": gas.Network,
			"lamports": gas.Lamports, "threshold_lamports": gas.Threshold, "observed_at": now.UTC().Format(time.RFC3339)},
	})
	if err != nil {
		return fmt.Errorf("cranker gas: %w", err)
	}
	return nil
}

// MessageRateLimit is a customer message held back by the hourly cap.
type MessageRateLimit struct {
	CustomerID uuid.UUID
	MessageID  uuid.UUID
	EventType  string
	Cap        int
	Window     time.Duration
	MaxWait    time.Duration
}

// RecordMessageRateLimit raises the customer's rate-limited finding; a later
// message held back observes it again.
func RecordMessageRateLimit(ctx context.Context, database *db.DB, now time.Time, limit MessageRateLimit) error {
	if database == nil {
		return fmt.Errorf("message rate limit: database is required")
	}
	customer := billing.CustomerID(limit.CustomerID).String()
	_, err := (&reconcile.PGStore{DB: database}).RaiseFinding(ctx, reconcile.RaisedFinding{
		Type: FindingCustomerMessagesRateLimited, SubjectKey: customer,
		RecommendedAction: fmt.Sprintf("Customer %s reached %d messages in %s, so a %s message waits until they are under it, for up to %.0f hours, then ends rate_limited. Find what records so many billing facts for them.",
			customer, limit.Cap, limit.Window, limit.EventType, limit.MaxWait.Hours()),
		Evidence: map[string]any{"customer_id": customer, "message_id": limit.MessageID.String(), "event_type": limit.EventType,
			"cap": limit.Cap, "window_seconds": int64(limit.Window / time.Second), "observed_at": now.UTC().Format(time.RFC3339)},
	})
	if err != nil {
		return fmt.Errorf("message rate limit: %w", err)
	}
	return nil
}

// MessageSenderRefusal is a mail server's refusal of the sender of a
// customer message (its credentials at AUTH, its from address at MAIL FROM,
// the message at DATA), or no From address at all (step From).
type MessageSenderRefusal struct {
	// From is the merchant's from address; empty is the sender's own.
	From string
	Step string
	Code int
	// Reply is the server's text; empty at DATA, whose reply can quote the
	// recipient.
	Reply     string
	MessageID uuid.UUID
	EventType string
	// MaxWait is how long a message waits for the sender to be fixed.
	MaxWait time.Duration
}

// senderSubject is the sender-refused finding's subject for from, the
// merchant's from address; empty is the deployment's sender.
func senderSubject(from string) string {
	if from == "" {
		return "deployment_sender"
	}
	return from
}

// RecordMessageSenderRefused raises the merchant's sender-refused finding,
// one per from address; a later refusal observes it again. Its alert email
// goes through the sender that refused, so it may not arrive; the console
// and webhooks show it.
func RecordMessageSenderRefused(ctx context.Context, database *db.DB, now time.Time, r MessageSenderRefusal) error {
	if database == nil {
		return fmt.Errorf("message sender refused: database is required")
	}
	subject, sender := senderSubject(r.From), "from_email "+r.From
	if r.From == "" {
		sender = "the deployment's sender"
	}
	action := fmt.Sprintf("The mail server refused %s at %s (%d %s), so customer messages wait and are tried again for up to %.0f hours, then fail sender_refused. Fix the sender's credentials or let it send as this address.",
		sender, r.Step, r.Code, r.Reply, r.MaxWait.Hours())
	switch r.Step {
	case "From":
		action = fmt.Sprintf("Customer messages have no From address, so they wait and are tried again for up to %.0f hours, then fail no_from_address. Set the merchant's profile from_email or the sender's From.", r.MaxWait.Hours())
	case "DATA":
		action = fmt.Sprintf("The mail server refused a message from %s at DATA (%d); each is retried until its last attempt. Check the sender's domain authentication (SPF, DKIM, DMARC) and its mail policy.", sender, r.Code)
	}
	_, err := (&reconcile.PGStore{DB: database}).RaiseFinding(ctx, reconcile.RaisedFinding{
		Type: FindingCustomerMessagesSenderRefused, SubjectKey: subject, RecommendedAction: action,
		Evidence: map[string]any{"from_email": r.From, "step": r.Step, "reply_code": r.Code, "reply": r.Reply,
			"message_id": r.MessageID.String(), "event_type": r.EventType, "observed_at": now.UTC().Format(time.RFC3339)},
	})
	if err != nil {
		return fmt.Errorf("message sender refused: %w", err)
	}
	return nil
}

// ResolveMessageSenderRefused closes the sender-refused finding of from once
// the sender accepts a message from it.
func ResolveMessageSenderRefused(ctx context.Context, database *db.DB, from string) error {
	if err := (&reconcile.PGStore{DB: database}).ResolveRaisedFinding(ctx, FindingCustomerMessagesSenderRefused, senderSubject(from)); err != nil {
		return fmt.Errorf("message sender recovered: %w", err)
	}
	return nil
}

// MessageSendFailure is a customer message its sender failed again. It names
// no recipient or error: either may quote the address.
type MessageSendFailure struct {
	From      string
	Attempts  int32
	MessageID uuid.UUID
	EventType string
}

// RecordMessageSendFailing raises the sender's send-failing finding; a later
// failure observes it again.
func RecordMessageSendFailing(ctx context.Context, database *db.DB, f MessageSendFailure) error {
	_, err := (&reconcile.PGStore{DB: database}).RaiseFinding(ctx, reconcile.RaisedFinding{
		Type: FindingCustomerMessagesSendFailing, SubjectKey: senderSubject(f.From),
		RecommendedAction: "Customer messages keep failing to send. Each is tried again; one the mail server cannot be reached for waits until it is too old to send. Check the email sender and the way to its mail server.",
		Evidence:          map[string]any{"from_email": f.From, "attempts": f.Attempts, "message_id": f.MessageID.String(), "event_type": f.EventType},
	})
	if err != nil {
		return fmt.Errorf("message send failing: %w", err)
	}
	return nil
}

// RecordMessageNoSender raises the merchant's no-sender finding.
func RecordMessageNoSender(ctx context.Context, database *db.DB) error {
	_, err := (&reconcile.PGStore{DB: database}).RaiseFinding(ctx, reconcile.RaisedFinding{
		Type: FindingCustomerMessagesNoSender, SubjectKey: "no_sender",
		RecommendedAction: "Customer messages fail no_sender: the deployment has no email sender. Wire one (Deps.Email, or email_smtp on the server), or turn off the messages the merchant does not send.",
	})
	if err != nil {
		return fmt.Errorf("message no sender: %w", err)
	}
	return nil
}

// ResolveMessageSendFailing closes the send-failing finding of from once the
// sender accepts a message from it.
func ResolveMessageSendFailing(ctx context.Context, database *db.DB, from string) error {
	if err := (&reconcile.PGStore{DB: database}).ResolveRaisedFinding(ctx, FindingCustomerMessagesSendFailing, senderSubject(from)); err != nil {
		return fmt.Errorf("message send recovered: %w", err)
	}
	return nil
}

// ResolveMessageNoSender closes the no-sender finding once a sender accepts
// a message.
func ResolveMessageNoSender(ctx context.Context, database *db.DB) error {
	if err := (&reconcile.PGStore{DB: database}).ResolveRaisedFinding(ctx, FindingCustomerMessagesNoSender, "no_sender"); err != nil {
		return fmt.Errorf("message sender wired: %w", err)
	}
	return nil
}

// WebhookReplay is a signed provider delivery refused as a replay.
type WebhookReplay struct {
	Provider, EventID, EventType string
	DatedAt                      time.Time
}

// RecordWebhookReplay raises the delivery's life.webhook.replay_refused
// finding; a repeat observes it again.
func RecordWebhookReplay(ctx context.Context, database *db.DB, now time.Time, r WebhookReplay) error {
	if database == nil {
		return fmt.Errorf("webhook replay: database is required")
	}
	_, err := (&reconcile.PGStore{DB: database}).RaiseFinding(ctx, reconcile.RaisedFinding{
		Type: FindingWebhookReplayRefused, SubjectKey: r.Provider + ":" + r.EventID,
		RecommendedAction: fmt.Sprintf("A signed %s delivery of event %s (%s) dated %s came after its replay record would be kept, and was refused unapplied. If it was replayed, its signing secret has leaked: rotate it. If it was a genuine late notice, a provider refresh reads what it announced.",
			r.Provider, r.EventID, r.EventType, r.DatedAt.UTC().Format(time.RFC3339)),
		Evidence: map[string]any{"provider": r.Provider, "event_id": r.EventID, "event_type": r.EventType,
			"dated_at": r.DatedAt.UTC().Format(time.RFC3339), "refused_at": now.UTC().Format(time.RFC3339)},
	})
	if err != nil {
		return fmt.Errorf("webhook replay: %w", err)
	}
	return nil
}
