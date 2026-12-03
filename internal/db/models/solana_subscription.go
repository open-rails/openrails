package models

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// SolanaTierChangeReceipt preserves the committed result for confirmation retries.
type SolanaTierChangeReceipt struct {
	Signature        string    `json:"signature"`
	PriceID          uuid.UUID `json:"price_id"`
	SubscriptionID   uuid.UUID `json:"subscription_id"`
	AmountDueNow     int64     `json:"amount_due_now"`
	Currency         string    `json:"currency"`
	NextChargeAmount int64     `json:"next_charge_amount"`
	NextChargeDate   time.Time `json:"next_charge_date"`
	IsUpgrade        bool      `json:"is_upgrade"`
}

func (s *Subscription) SolanaTierChangeReceipt() (*SolanaTierChangeReceipt, error) {
	if len(s.Metadata) == 0 {
		return nil, nil
	}
	var metadata struct {
		Receipt *SolanaTierChangeReceipt `json:"solana_tier_change_receipt"`
	}
	if err := json.Unmarshal(s.Metadata, &metadata); err != nil {
		return nil, err
	}
	return metadata.Receipt, nil
}

// SolanaSubscription is a Solana subscription's chain accounts: its
// program account and wallet, read from its subscriptions row, and its plan's
// owner, treasury and mint, read from its price's Solana binding. It holds
// only public on-chain data, never a private key.
type SolanaSubscription struct {
	MerchantID     uuid.UUID `json:"merchant_id"`
	SubscriptionID uuid.UUID `json:"subscription_id"`
	// PspID is the Solana PSP the subscription pulls on.
	PspID uuid.UUID `json:"psp_id"`

	SubscriberWallet string `json:"subscriber_wallet"`
	AuthorityPDA     string `json:"authority_pda"`
	SubscriptionPDA  string `json:"subscription_pda"`
	PlanPDA          string `json:"plan_pda"`
	// MerchantAddress is the plan's owner: the cranker that pulls it.
	MerchantAddress string `json:"merchant_address"`
	// Treasury is the plan's destination: where every pull lands.
	Treasury string `json:"treasury"`
	Mint     string `json:"mint"`

	// PlanCreatedAtFingerprint is the on-chain plan created_at snapshotted at
	// subscribe time; a mismatch on pull means ghost-plan recreation.
	PlanCreatedAtFingerprint int64 `json:"plan_created_at_fingerprint"`

	// NextPullAt is when the next pull falls due: its dunning retry, else its
	// period end.
	NextPullAt time.Time `json:"next_pull_at"`
}
