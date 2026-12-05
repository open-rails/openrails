package incidents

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
	"github.com/open-rails/openrails/internal/merchant"
)

// Subjects of the merged types' incidents, each one problem of its type.
const (
	CrankerLowGas        = "low_gas"
	WebhookReplayRefused = "replay"
)

// RaiseOn raises in for the merchant on ctx, through d.
func RaiseOn(ctx context.Context, d *db.DB, in Incident, items ...Item) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	in.Merchant = mid.UUID()
	_, err = Raise(ctx, d.Gen(ctx), in, items...)
	return err
}

// ClearOn clears the items of the merchant on ctx's incident of a type and
// subject, through d.
func ClearOn(ctx context.Context, d *db.DB, typ, subject string, keys ...string) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	_, err = ClearSubject(ctx, d.Gen(ctx), mid.UUID(), typ, subject, keys...)
	return err
}

// LedgerRepair is a provider event OpenRails could not book. Its incident
// names the command that fixes its case, or says to escalate to engineering.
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

// RecordLedgerRepair raises the merchant's ledger.unbooked incident with the
// event as its item: its IdempotencyKey, else the event itself (its
// operation, transaction and the resources it names). A repeat sees it again.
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
		// The same unbookable event is the same item; a transaction alone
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
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	if err := RaiseOn(ctx, database, Incident{Type: LedgerUnbooked, Action: action, Evidence: raw}, Item{Key: subject, Body: raw}); err != nil {
		return fmt.Errorf("ledger repair: %w", err)
	}
	return nil
}

// repairDigest names an unbookable event by its operation and the resources
// it is about, so distinct events never share an item.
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

func (g CrankerGas) key() string { return g.PSPID.String() + ":" + g.Wallet }

// RecordCrankerGas raises the wallet as an item of the solana.cranker
// incident "low_gas" while it is below its threshold, and clears it when it
// is not.
func RecordCrankerGas(ctx context.Context, database *db.DB, now time.Time, gas CrankerGas) error {
	if database == nil {
		return fmt.Errorf("cranker gas: database is required")
	}
	if gas.Lamports >= gas.Threshold {
		return ClearOn(ctx, database, SolanaCranker, CrankerLowGas, gas.key())
	}
	raw, err := json.Marshal(map[string]any{"psp_id": gas.PSPID.String(), "wallet": gas.Wallet, "network": gas.Network,
		"lamports": gas.Lamports, "threshold_lamports": gas.Threshold, "observed_at": now.UTC().Format(time.RFC3339)})
	if err != nil {
		return err
	}
	err = RaiseOn(ctx, database, Incident{Type: SolanaCranker, Subject: CrankerLowGas, Evidence: raw,
		Action: fmt.Sprintf("Solana cranker %s on %s has %d lamports, below %d: top it up with SOL or its pulls fail. It resolves itself once a pull pass finds it funded.",
			gas.Wallet, gas.Network, gas.Lamports, gas.Threshold)}, Item{Key: gas.key(), Body: raw})
	if err != nil {
		return fmt.Errorf("cranker gas: %w", err)
	}
	return nil
}

// MessageRateLimit is a customer message held back by the hourly cap.
type MessageRateLimit struct {
	CustomerID uuid.UUID
	// EventID is the fact's (ntf_<id>).
	EventID   string
	EventType string
	Cap       int
	Window    time.Duration
	MaxWait   time.Duration
}

// RecordMessageRateLimit raises the customer as an item of the merchant's
// messages.rate_limited incident; a later message held back sees it again.
func RecordMessageRateLimit(ctx context.Context, database *db.DB, now time.Time, limit MessageRateLimit) error {
	if database == nil {
		return fmt.Errorf("message rate limit: database is required")
	}
	customer := billing.CustomerID(limit.CustomerID).String()
	raw, err := json.Marshal(map[string]any{"customer_id": customer, "event_id": limit.EventID, "event_type": limit.EventType,
		"cap": limit.Cap, "window_seconds": int64(limit.Window / time.Second), "observed_at": now.UTC().Format(time.RFC3339)})
	if err != nil {
		return err
	}
	err = RaiseOn(ctx, database, Incident{Type: MessagesRateLimited, Evidence: raw,
		Action: fmt.Sprintf("Customer %s reached %d messages in %s, so a %s message waits for the next window, for up to %.0f hours, then is dropped. Find what records so many billing facts for them.",
			customer, limit.Cap, limit.Window, limit.EventType, limit.MaxWait.Hours())}, Item{Key: customer, Body: raw})
	if err != nil {
		return fmt.Errorf("message rate limit: %w", err)
	}
	return nil
}

// NoticeRefused is a customer notice its destination refused for good
// (notify.ErrInvalid or notify.ErrConflict), or an erasure's withdrawals it
// refused (Notices).
type NoticeRefused struct {
	CustomerID uuid.UUID
	// EventID is the fact's (ntf_<id>), or the erasure's (evt_<id>).
	EventID, EventType string
	// Notices are the refused withdrawals' notice ids, an erasure's.
	Notices []string
	Err     error
}

// RecordNoticeRefused raises the notice as an item of the merchant's
// notices.refused incident.
func RecordNoticeRefused(ctx context.Context, database *db.DB, now time.Time, r NoticeRefused) error {
	if database == nil {
		return fmt.Errorf("notice refused: database is required")
	}
	customer := billing.CustomerID(r.CustomerID).String()
	evidence := map[string]any{"customer_id": customer, "event_id": r.EventID, "event_type": r.EventType,
		"error": fmt.Sprint(r.Err), "observed_at": now.UTC().Format(time.RFC3339)}
	action := fmt.Sprintf("The notice destination refused the %s notice of fact %s to customer %s: %v. Correct the destination, then resolve this; the notice is not sent again.",
		r.EventType, r.EventID, customer, r.Err)
	if len(r.Notices) > 0 {
		evidence["notices"] = r.Notices
		action = fmt.Sprintf("The notice destination refused to withdraw %d notices of customer %s, erased by %s: %v. The evidence names them; remove them at the destination, then resolve this.",
			len(r.Notices), customer, r.EventID, r.Err)
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	err = RaiseOn(ctx, database, Incident{Type: NoticesRefused, Evidence: raw, Action: action}, Item{Key: r.EventID, Body: raw})
	if err != nil {
		return fmt.Errorf("notice refused: %w", err)
	}
	return nil
}

// ErasureHeld is a contact erasure the customer directory has not answered
// for a day.
type ErasureHeld struct {
	ErasureID, CustomerID uuid.UUID
	StartedAt             time.Time
}

// RecordErasureHeld raises the erasure as an item of the merchant's
// erasures.held incident, named by the erasure.
func RecordErasureHeld(ctx context.Context, database *db.DB, now time.Time, h ErasureHeld) error {
	if database == nil {
		return fmt.Errorf("erasure held: database is required")
	}
	raw, err := json.Marshal(map[string]any{"erasure_id": h.ErasureID.String(), "customer_id": billing.CustomerID(h.CustomerID).String(),
		"started_at": h.StartedAt.UTC().Format(time.RFC3339), "observed_at": now.UTC().Format(time.RFC3339)})
	if err != nil {
		return err
	}
	err = RaiseOn(ctx, database, Incident{Type: ErasuresHeld, Evidence: raw,
		Action: fmt.Sprintf("The erasure %s of customer %s has waited since %s for the customer directory, which does not answer it. Restore the directory; it is tried again every ten minutes.",
			h.ErasureID, billing.CustomerID(h.CustomerID), h.StartedAt.UTC().Format(time.RFC3339))}, Item{Key: h.ErasureID.String(), Body: raw})
	if err != nil {
		return fmt.Errorf("erasure held: %w", err)
	}
	return nil
}

// NoticeEndpoint is a merchant's notice destination that takes no notice:
// Endpoint names it among the merchant's ("default", "issuer:<issuer>",
// "host"), Digest its configuration, Detail what a person may read of its
// failure (no raw transport error).
type NoticeEndpoint struct {
	Endpoint, Digest, Detail string
	// Misconfigured: a person must fix it; else it has failed for a day.
	Misconfigured bool
}

// RecordNoticeEndpoint raises the destination as an item of the merchant's
// notices.endpoint incident.
func RecordNoticeEndpoint(ctx context.Context, database *db.DB, now time.Time, e NoticeEndpoint) error {
	if database == nil {
		return fmt.Errorf("notice endpoint: database is required")
	}
	raw, err := json.Marshal(map[string]any{"endpoint": e.Endpoint, "digest": e.Digest, "misconfigured": e.Misconfigured,
		"error": e.Detail, "observed_at": now.UTC().Format(time.RFC3339)})
	if err != nil {
		return err
	}
	why := "has failed for a day"
	if e.Misconfigured {
		why = "is misconfigured"
	}
	err = RaiseOn(ctx, database, Incident{Type: NoticesEndpoint, Evidence: raw,
		Action: fmt.Sprintf("The %s notice destination %s: %s. One notice tries it again, at most hourly, and the rest wait for it; fix it, and they go.", e.Endpoint, why, e.Detail)},
		Item{Key: e.Endpoint, Body: raw})
	if err != nil {
		return fmt.Errorf("notice endpoint: %w", err)
	}
	return nil
}

// NoticeHeld is a customer notice held a day past its fact for a reason of
// its own: Detail is what a person may read of it.
type NoticeHeld struct {
	// EventID is the fact's (ntf_<id>).
	EventID, EventType, Detail string
}

// RecordNoticeHeld raises the notice as an item of the merchant's
// notices.endpoint incident, named by its fact.
func RecordNoticeHeld(ctx context.Context, database *db.DB, now time.Time, h NoticeHeld) error {
	if database == nil {
		return fmt.Errorf("notice held: database is required")
	}
	raw, err := json.Marshal(map[string]any{"event_id": h.EventID, "event_type": h.EventType, "error": h.Detail,
		"observed_at": now.UTC().Format(time.RFC3339)})
	if err != nil {
		return err
	}
	err = RaiseOn(ctx, database, Incident{Type: NoticesEndpoint, Evidence: raw,
		Action: fmt.Sprintf("The %s notice of fact %s has waited a day: %s. It is tried again, at most hourly, and goes once that is fixed.", h.EventType, h.EventID, h.Detail)},
		Item{Key: h.EventID, Body: raw})
	if err != nil {
		return fmt.Errorf("notice held: %w", err)
	}
	return nil
}

// WebhookReplay is a signed provider delivery refused as a replay.
type WebhookReplay struct {
	Provider, EventID, EventType string
	DatedAt                      time.Time
}

// RecordWebhookReplay raises the delivery as an item of the merchant's
// psp.webhooks incident "replay"; a repeat sees it again.
func RecordWebhookReplay(ctx context.Context, database *db.DB, now time.Time, r WebhookReplay) error {
	if database == nil {
		return fmt.Errorf("webhook replay: database is required")
	}
	raw, err := json.Marshal(map[string]any{"provider": r.Provider, "event_id": r.EventID, "event_type": r.EventType,
		"dated_at": r.DatedAt.UTC().Format(time.RFC3339), "refused_at": now.UTC().Format(time.RFC3339)})
	if err != nil {
		return err
	}
	err = RaiseOn(ctx, database, Incident{Type: PSPWebhooks, Subject: WebhookReplayRefused, Evidence: raw,
		Action: fmt.Sprintf("A signed %s delivery of event %s (%s) dated %s came after its replay record would be kept, and was refused unapplied. If it was replayed, its signing secret has leaked: rotate it. If it was a genuine late notice, a provider refresh reads what it announced.",
			r.Provider, r.EventID, r.EventType, r.DatedAt.UTC().Format(time.RFC3339))}, Item{Key: r.Provider + ":" + r.EventID, Body: raw})
	if err != nil {
		return fmt.Errorf("webhook replay: %w", err)
	}
	return nil
}
