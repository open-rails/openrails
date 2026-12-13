package solanasubs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	safecast "github.com/ccoveille/go-safecast/v2"
	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/solana/subscriptions"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// A Solana subscription is its subscriptions row: its program account is
// rail_subscription_id, its subscriber wallet, plan PDA and plan creation time
// when it subscribed are rail_state (State), and its plan (owner, treasury,
// mint, amount, period) lives in billing.solana_plans. Its next pull is due at
// its dunning retry, else its period end.

// State is a Solana subscription's rail_state.
type State struct {
	SubscriberWallet string `json:"subscriber_wallet"`
	PlanPDA          string `json:"plan_pda"`
	PlanCreatedAt    int64  `json:"plan_created_at,string"`
}

// ErrPlanMismatch: the subscription's program account is not its wallet's on
// its bound plan, so nothing of the plan's may be signed for it.
var ErrPlanMismatch = errors.New("solana: the subscription's program account is not its bound plan's")

// SolanaSubscriptionRepo reads Solana subscriptions' chain accounts.
type SolanaSubscriptionRepo struct {
	db *db.DB
}

func NewSolanaSubscriptionRepo(d *db.DB) *SolanaSubscriptionRepo {
	return &SolanaSubscriptionRepo{db: d}
}

// GetBySubscriptionID returns the chain accounts of a Solana subscription,
// read from it and billing.solana_plans; not found when it has none.
func (r *SolanaSubscriptionRepo) GetBySubscriptionID(ctx context.Context, subscriptionID uuid.UUID) (*models.SolanaSubscription, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	row, err := r.db.Gen(ctx).GetSolanaSubscriptionChain(ctx, gen.GetSolanaSubscriptionChainParams{MerchantID: mid.UUID(), ID: subscriptionID})
	if err != nil {
		return nil, err
	}
	return accountsOf(row)
}

func accountsOf(row gen.GetSolanaSubscriptionChainRow) (*models.SolanaSubscription, error) {
	if row.RailSubscriptionID == nil || len(row.RailState) == 0 || strings.TrimSpace(row.PlanPda) == "" {
		return nil, fmt.Errorf("solana subscription %s has no chain record: %w", row.ID, pgx.ErrNoRows)
	}
	var state State
	if err := json.Unmarshal(row.RailState, &state); err != nil {
		return nil, fmt.Errorf("solana subscription %s state: %w", row.ID, err)
	}
	amountBaseUnits, err := safecast.Convert[uint64](row.AmountBaseUnits)
	if err != nil || amountBaseUnits == 0 {
		return nil, fmt.Errorf("solana subscription %s amount_base_units invalid", row.ID)
	}
	periodHours, err := safecast.Convert[uint64](row.PeriodHours)
	if err != nil || periodHours == 0 {
		return nil, fmt.Errorf("solana subscription %s period_hours invalid", row.ID)
	}
	out := &models.SolanaSubscription{
		MerchantID:               row.MerchantID,
		SubscriptionID:           row.ID,
		PspID:                    row.PspID,
		SubscriberWallet:         strings.TrimSpace(state.SubscriberWallet),
		SubscriptionPDA:          *row.RailSubscriptionID,
		PlanPDA:                  strings.TrimSpace(row.PlanPda),
		MerchantAddress:          strings.TrimSpace(row.PlanOwner),
		Treasury:                 strings.TrimSpace(row.Treasury),
		Mint:                     strings.TrimSpace(row.Mint),
		MintSymbol:               strings.TrimSpace(row.MintSymbol),
		AmountBaseUnits:          amountBaseUnits,
		PeriodHours:              periodHours,
		PlanCreatedAt:            row.PlanCreatedAt,
		PlanCreatedAtFingerprint: state.PlanCreatedAt,
	}
	if row.NextRetryAt != nil {
		out.NextPullAt = row.NextRetryAt.UTC()
	} else if row.CurrentPeriodEndsAt != nil {
		out.NextPullAt = row.CurrentPeriodEndsAt.UTC()
	}
	wallet, err := solanago.PublicKeyFromBase58(out.SubscriberWallet)
	if err != nil {
		return nil, fmt.Errorf("solana subscription %s wallet: %w", row.ID, err)
	}
	mint, err := solanago.PublicKeyFromBase58(out.Mint)
	if err != nil {
		return nil, fmt.Errorf("solana subscription %s mint: %w", row.ID, err)
	}
	planPDA, err := solanago.PublicKeyFromBase58(out.PlanPDA)
	if err != nil {
		return nil, fmt.Errorf("solana subscription %s plan: %w", row.ID, err)
	}
	sub, _, err := subscriptions.DeriveSubscriptionPDA(planPDA, wallet)
	if err != nil {
		return nil, err
	}
	if sub.String() != out.SubscriptionPDA {
		return nil, fmt.Errorf("solana subscription %s (%s): %w", row.ID, out.SubscriptionPDA, ErrPlanMismatch)
	}
	authority, _, err := subscriptions.DeriveSubscriptionAuthority(wallet, mint)
	if err != nil {
		return nil, err
	}
	out.AuthorityPDA = authority.String()
	return out, nil
}

// Enroll records a verified first payment's wallet and bound plan PDA on the
// subscription it opened, and schedules its next pull, in the caller's
// transaction.
func Enroll(ctx context.Context, d *db.DB, subscriptionID uuid.UUID, wallet, planPDA string, planCreatedAt int64, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(State{SubscriberWallet: wallet, PlanPDA: planPDA, PlanCreatedAt: planCreatedAt})
	if err != nil {
		return err
	}
	n, err := subscriptionlog.SetSolanaState(ctx, d.Gen(ctx), gen.SetSolanaSubscriptionStateParams{MerchantID: mid.UUID(), ID: subscriptionID, RailState: raw, Now: now})
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("solana subscription %s: %w", subscriptionID, pgx.ErrNoRows)
	}
	return SchedulePull(ctx, d, subscriptionID)
}

// PlanOwner is a cranker key owning plans with live subscriptions on a PSP:
// how many subscriptions, on how many plans.
type PlanOwner struct {
	PSPID           uuid.UUID
	MerchantID      uuid.UUID
	MerchantAddress string
	Subscriptions   int64
	Plans           int64
}

// ListActiveMerchantWallets returns each merchant's plan owners with live
// subscriptions: the keys that sign their renewals.
func (r *SolanaSubscriptionRepo) ListActiveMerchantWallets(ctx context.Context) ([]PlanOwner, error) {
	if _, ok := merchant.FromContext(ctx); ok {
		return r.planOwners(ctx)
	}
	merchantIDs, err := r.db.Gen(ctx).ListActiveMerchantIDs(ctx)
	if err != nil {
		return nil, err
	}
	var out []PlanOwner
	for _, id := range merchantIDs {
		err := r.db.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(id)), func(ctx context.Context) error {
			rows, err := r.planOwners(ctx)
			out = append(out, rows...)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (r *SolanaSubscriptionRepo) planOwners(ctx context.Context) ([]PlanOwner, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := r.db.Gen(ctx).ListSolanaPlanOwners(ctx, mid.UUID())
	if err != nil {
		return nil, err
	}
	out := make([]PlanOwner, 0, len(rows))
	for _, row := range rows {
		out = append(out, PlanOwner{PSPID: row.PspID, MerchantID: mid.UUID(), MerchantAddress: row.Owner, Subscriptions: row.Subscriptions, Plans: row.Plans})
	}
	return out, nil
}
