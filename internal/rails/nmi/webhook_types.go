package nmi

import (
	"encoding/json"

	"github.com/open-rails/openrails/internal/rails"
)

type NMIWebhookEventType = string

type NMIWebhookEvent struct {
	EventID   string              `json:"event_id" validate:"required"`
	EventType NMIWebhookEventType `json:"event_type" validate:"required"`
	EventBody json.RawMessage     `json:"event_body" validate:"required"`
}

// NMI webhooks are wake-ups: OpenRails reads what happened from the Query API,
// so a body carries only the references that find it.
type NMIRecurringEventBody struct {
	SubscriptionID rails.Stringish `json:"subscription_id"`
}

type NMITransactionEventBody struct {
	TransactionID     rails.Stringish       `json:"transaction_id"`
	Amount            rails.Stringish       `json:"amount"`
	Currency          rails.Stringish       `json:"currency"`
	OrderID           rails.Stringish       `json:"order_id"`
	PONumber          rails.Stringish       `json:"ponumber"`
	CustomerID        rails.Stringish       `json:"customerid"`
	CustomerVaultID   rails.Stringish       `json:"customer_vault_id"`
	Subscription      *NMISubscriptionRef   `json:"subscription"`
	Action            *NMIAction            `json:"action"`
	TransactionDetail *NMITransactionDetail `json:"transaction"`
	// MerchantDefinedFields carry the billing book that created the transaction.
	MerchantDefinedFields json.RawMessage `json:"merchant_defined_fields"`
}

type NMITransactionDetail struct {
	TransactionID   rails.Stringish     `json:"transaction_id"`
	Amount          rails.Stringish     `json:"amount"`
	Currency        rails.Stringish     `json:"currency"`
	OrderID         rails.Stringish     `json:"order_id"`
	PONumber        rails.Stringish     `json:"ponumber"`
	CustomerID      rails.Stringish     `json:"customerid"`
	CustomerVaultID rails.Stringish     `json:"customer_vault_id"`
	Subscription    *NMISubscriptionRef `json:"subscription"`
	Action          *NMIAction          `json:"action"`
}

// NMIACUEventBody is an Account Updater summary: the vault cards and the
// schedules whose cards it changed, or advised about. It is a wake-up: only
// the ids are read; each card comes from NMI's vault.
type NMIACUEventBody struct {
	VaultUpdatedCards               []NMIACUEntry `json:"vault_updated_cards"`
	VaultUpdatedExpirationDates     []NMIACUEntry `json:"vault_updated_expiration_dates"`
	RecurringUpdatedCards           []NMIACUEntry `json:"recurring_updated_cards"`
	RecurringUpdatedExpirationDates []NMIACUEntry `json:"recurring_updated_expiration_dates"`
	// VaultUpdates and RecurringUpdates are a closed-account or
	// contact-customer summary's cards.
	VaultUpdates     []NMIACUEntry `json:"vault_updates"`
	RecurringUpdates []NMIACUEntry `json:"recurring_updates"`
}

// NMIACUEntry is one card a summary names: a vault's billing entry, or a
// schedule.
type NMIACUEntry struct {
	CustomerVaultID rails.Stringish `json:"customer_vault_id"`
	BillingID       rails.Stringish `json:"billing_id"`
	SubscriptionID  rails.Stringish `json:"subscription_id"`
	// CCNumber is the masked card number NMI checked.
	CCNumber rails.Stringish `json:"cc_number"`
}

// Entries are every card the summary names.
func (b NMIACUEventBody) Entries() []NMIACUEntry {
	var out []NMIACUEntry
	for _, list := range [][]NMIACUEntry{b.VaultUpdatedCards, b.VaultUpdatedExpirationDates, b.RecurringUpdatedCards, b.RecurringUpdatedExpirationDates, b.VaultUpdates, b.RecurringUpdates} {
		out = append(out, list...)
	}
	return out
}

// NMIChargebackBatchEventBody is NMI's chargeback.batch.complete payload. It
// carries no transaction or subscription id, so each entry is matched to a
// charge by card last4, amount and date.
type NMIChargebackBatchEventBody struct {
	Batch            *NMIChargebackBatch  `json:"batch"`
	Count            int                  `json:"count"`
	ChargebackAmount string               `json:"chargeback_amount"`
	Chargebacks      []NMIChargebackEntry `json:"chargebacks"`
}

type NMIChargebackBatch struct {
	Count       int    `json:"count"`
	TotalAmount string `json:"total_amount"`
}

type NMIChargebackEntry struct {
	ID            rails.Stringish `json:"id"`
	TransactionID rails.Stringish `json:"transaction_id,omitempty"`
	Date          string          `json:"date"`
	CustomerName  string          `json:"customer_name,omitempty"`
	CCNumber      string          `json:"cc_number"` // Last 4 digits masked
	Amount        string          `json:"amount"`
	ReasonCode    string          `json:"reason_code"`
	Reason        string          `json:"reason"`
}

type NMISubscriptionRef struct {
	SubscriptionID rails.Stringish `json:"subscription_id"`
	PlanID         rails.Stringish `json:"plan_id"`
}

type NMIAction struct {
	Amount rails.Stringish `json:"amount"`
}
