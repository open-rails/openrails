package models

import (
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

// SolanaSubscription is a Solana subscription's chain accounts: its
// program account, wallet and plan PDA, read from its subscriptions row, and
// its plan's owner, treasury, mint and immutable on-chain terms, read from
// billing.solana_plans. It holds only public on-chain data, never a private key.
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

	// Plan terms read from billing.solana_plans; excluded from pull intent
	// payload JSON because Agreement records them at top level.
	MintSymbol      string `json:"-"`
	AmountBaseUnits uint64 `json:"-"`
	PeriodHours     uint64 `json:"-"`
	PlanCreatedAt   int64  `json:"-"`

	// PlanCreatedAtFingerprint is the on-chain plan created_at snapshotted at
	// subscribe time; a mismatch on pull means ghost-plan recreation.
	PlanCreatedAtFingerprint int64 `json:"plan_created_at_fingerprint"`

	// NextPullAt is when the next pull falls due: its dunning retry, else its
	// period end.
	NextPullAt time.Time `json:"next_pull_at"`
}
