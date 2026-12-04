package solanasubs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
)

// ChangeType is the rail-agnostic tier_change intent type; Solana plan changes
// carry rail = "solana".
const ChangeType = "tier_change"

// ChangeNeverLanded is the evidence key of a change whose transaction
// provably cannot land: only then may its operation be ended unsettled.
const ChangeNeverLanded = "never_landed"

// ChangeKey addresses the pending change of one prepared transaction.
func ChangeKey(reference string) string { return "solana_tier_change:" + reference }

// Change is the agreement a plan change freezes before its transaction is
// handed to the wallet: what the transaction must do, and the reference and
// last valid block height it is looked up by on chain.
type Change struct {
	Reference            string `json:"reference"`
	LastValidBlockHeight uint64 `json:"last_valid_block_height"`

	OldSubscriptionID uuid.UUID  `json:"old_subscription_id"`
	CustomerID        uuid.UUID  `json:"customer_id"`
	OldPeriodEndsAt   *time.Time `json:"old_period_ends_at"`

	PriceID            uuid.UUID `json:"price_id"`
	ProductID          uuid.UUID `json:"product_id"`
	NewSubscriptionPDA string    `json:"new_subscription_pda"`
	PlanOwner          string    `json:"plan_owner"`
	Treasury           string    `json:"treasury"`
	PlanID             uint64    `json:"plan_id"`
	MintSymbol         string    `json:"mint_symbol"`
	AmountBaseUnits    uint64    `json:"amount_base_units"`
	PeriodHours        uint64    `json:"period_hours"`
	PlanCreatedAt      int64     `json:"plan_created_at"`
	Amount             int64     `json:"amount"`
	Currency           string    `json:"currency"`

	// An upgrade pulls its prorated first charge in the transaction.
	Upgrade              bool   `json:"upgrade"`
	FirstChargeBaseUnits uint64 `json:"first_charge_base_units"`
	FirstChargeMicros    int64  `json:"first_charge_micros"`

	PreparedAt time.Time `json:"prepared_at"`
}

// DecodeChange reads a pending change's frozen agreement.
func DecodeChange(intent gen.BillingProviderIntent) (Change, error) {
	var c Change
	if intent.IntentType != ChangeType || intent.Rail != string(models.RailSolana) || len(intent.Payload) == 0 {
		return c, errors.New("not a Solana plan change")
	}
	if err := json.Unmarshal(intent.Payload, &c); err != nil {
		return c, fmt.Errorf("decode Solana plan change: %w", err)
	}
	if c.Reference == "" || c.LastValidBlockHeight == 0 || c.OldSubscriptionID == uuid.Nil || c.PriceID == uuid.Nil || c.NewSubscriptionPDA == "" {
		return c, errors.New("Solana plan change is incomplete")
	}
	return c, nil
}

// pendingChangePage is one read of a subscription's plan changes.
const pendingChangePage = 100

// PendingChanges are the subscription's plan changes whose chain outcome is
// not settled: prepared, and neither recorded nor proven never to have landed.
func PendingChanges(ctx context.Context, d *db.DB, subscriptionID uuid.UUID) ([]gen.BillingProviderIntent, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	kind := ChangeType
	rail := string(models.RailSolana)
	var pending []gen.BillingProviderIntent
	for offset := int64(0); ; offset += pendingChangePage {
		page, err := d.Gen(ctx).ListProviderIntents(ctx, gen.ListProviderIntentsParams{
			MerchantID: mid.UUID(), Rail: &rail, IntentType: &kind, SubscriptionID: &subscriptionID, PageOffset: offset, PageLimit: pendingChangePage,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range page {
			switch row.Status {
			case "pending", "in_flight", "failed_retryable", "unknown_needs_verify":
				pending = append(pending, row)
			}
		}
		if len(page) < pendingChangePage {
			return pending, nil
		}
	}
}

// ErrChangeRefused: a plan change cannot be prepared now: the subscription's
// renewal pull is due or signed and unresolved, or another change is pending.
// Only one of them takes money for a period; the change is tried again once
// it settles.
var ErrChangeRefused = errors.New("solana: the subscription's renewal or another plan change is in progress; try again once it settles")

// ChangeAdmissible refuses a plan change while the subscription's renewal
// pull is due by now or signed and unresolved, or another change is pending.
// The caller holds the subscription's lock.
func ChangeAdmissible(ctx context.Context, d *db.DB, subscriptionID uuid.UUID, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	live, err := d.Gen(ctx).SolanaPullLive(ctx, gen.SolanaPullLiveParams{MerchantID: mid.UUID(), SubscriptionID: subscriptionID, Now: now})
	if err != nil {
		return err
	}
	if live {
		return fmt.Errorf("%w: its renewal pull is due or unresolved", ErrChangeRefused)
	}
	pending, err := PendingChanges(ctx, d, subscriptionID)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		return fmt.Errorf("%w: another plan change awaits its chain outcome", ErrChangeRefused)
	}
	return nil
}
