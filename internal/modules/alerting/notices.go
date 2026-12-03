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
	FactID     uuid.UUID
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
		RecommendedAction: fmt.Sprintf("Customer %s reached %d messages in %s, so a %s message waits for the next window, for up to %.0f hours, then is dropped. Find what records so many billing facts for them.",
			customer, limit.Cap, limit.Window, limit.EventType, limit.MaxWait.Hours()),
		Evidence: map[string]any{"customer_id": customer, "event_id": "ntf_" + limit.FactID.String(), "event_type": limit.EventType,
			"cap": limit.Cap, "window_seconds": int64(limit.Window / time.Second), "observed_at": now.UTC().Format(time.RFC3339)},
	})
	if err != nil {
		return fmt.Errorf("message rate limit: %w", err)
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
