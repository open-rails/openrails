package recurring

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/integrations/solana/subscriptions"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/solanafake"
)

type alwaysFullPosture struct{}

func (alwaysFullPosture) Posture(context.Context, uuid.UUID) controls.Posture {
	return controls.Posture{Mode: controls.Full}
}

func TestCrankersOwnerAndPullersSeparation(t *testing.T) {
	owner := solanago.NewWallet()
	p1 := solanago.NewWallet()
	p2 := solanago.NewWallet()
	stranger := solanago.NewWallet()

	crankers, err := BuildCrankers(billing.SolanaConfig{
		Owners: []billing.SolanaCrankerConfig{
			{Mode: config.CrankerLocalKeypair, PrivateKey: owner.PrivateKey.String()},
		},
		Crankers: []billing.SolanaCrankerConfig{
			{Mode: config.CrankerLocalKeypair, PrivateKey: p1.PrivateKey.String()},
			{Mode: config.CrankerLocalKeypair, PrivateKey: p2.PrivateKey.String()},
		},
	}, nil, alwaysFullPosture{})
	require.NoError(t, err)
	require.Equal(t, 3, crankers.Len())

	// Publisher is Owners[0], never Crankers[0].
	_, pub, err := crankers.Publisher(t.Context())
	require.NoError(t, err)
	require.True(t, pub.Equals(owner.PublicKey()))

	// DesiredPullers returns [p1, p2, 0, 0].
	desired, err := crankers.DesiredPullers(t.Context(), owner.PublicKey())
	require.NoError(t, err)
	require.Equal(t, [4]solanago.PublicKey{p1.PublicKey(), p2.PublicKey()}, desired)

	// Puller prefers a whitelisted hot cranker over Plan.Owner.
	_, chosen, err := crankers.Puller(t.Context(), owner.PublicKey(), [4]solanago.PublicKey{p2.PublicKey()})
	require.NoError(t, err)
	require.True(t, chosen.Equals(p2.PublicKey()))

	// When both p1 and p2 are whitelisted, Puller follows Crankers order (p1 first).
	_, chosen, err = crankers.Puller(t.Context(), owner.PublicKey(), [4]solanago.PublicKey{p2.PublicKey(), p1.PublicKey()})
	require.NoError(t, err)
	require.True(t, chosen.Equals(p1.PublicKey()))

	// Legacy plan (empty Pullers[4]) falls back to Plan.Owner seamlessly.
	_, chosen, err = crankers.Puller(t.Context(), owner.PublicKey(), [4]solanago.PublicKey{})
	require.NoError(t, err)
	require.True(t, chosen.Equals(owner.PublicKey()))

	// Plan owned by an unheld owner with no held puller returns ErrUnheldPlan.
	_, _, err = crankers.Puller(t.Context(), stranger.PublicKey(), [4]solanago.PublicKey{})
	require.ErrorIs(t, err, ErrUnheldPlan)

	// Offline Plan.Owner (not listed in Owners), but p1 IS whitelisted on-chain: Puller succeeds!
	workerOnly, err := BuildCrankers(billing.SolanaConfig{
		Crankers: []billing.SolanaCrankerConfig{
			{Mode: config.CrankerLocalKeypair, PrivateKey: p1.PrivateKey.String()},
		},
	}, nil, alwaysFullPosture{})
	require.NoError(t, err)
	_, chosen, err = workerOnly.Puller(t.Context(), owner.PublicKey(), [4]solanago.PublicKey{p1.PublicKey()})
	require.NoError(t, err)
	require.True(t, chosen.Equals(p1.PublicKey()))

	// Single-key mode (no Owners) leaves DesiredPullers empty (Plan.Owner already pulls).
	desiredSingle, err := workerOnly.DesiredPullers(t.Context(), p1.PublicKey())
	require.NoError(t, err)
	require.Equal(t, [4]solanago.PublicKey{}, desiredSingle)

	// >4 distinct non-owner pullers are rejected explicitly.
	var five []billing.SolanaCrankerConfig
	for range 5 {
		w := solanago.NewWallet()
		five = append(five, billing.SolanaCrankerConfig{Mode: config.CrankerLocalKeypair, PrivateKey: w.PrivateKey.String()})
	}
	tooMany, err := BuildCrankers(billing.SolanaConfig{
		Owners:   []billing.SolanaCrankerConfig{{Mode: config.CrankerLocalKeypair, PrivateKey: owner.PrivateKey.String()}},
		Crankers: five,
	}, nil, alwaysFullPosture{})
	require.NoError(t, err)
	_, err = tooMany.DesiredPullers(t.Context(), owner.PublicKey())
	require.Error(t, err)
}

func TestPlanServicePublishAndSyncPlanPullers(t *testing.T) {
	node := solanafake.New()
	t.Cleanup(node.Close)
	now := time.Date(2026, time.December, 8, 12, 0, 0, 0, time.UTC)
	node.SetClock(func() time.Time { return now })

	owner := solanago.NewWallet()
	p1 := solanago.NewWallet()
	p2 := solanago.NewWallet()
	treasury := solanago.NewWallet()
	mid := billing.MerchantID(uuid.New())
	ctx := merchant.WithID(t.Context(), mid)

	rpcClient := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: node.URL()})
	crankers, err := BuildCrankers(billing.SolanaConfig{
		Owners:   []billing.SolanaCrankerConfig{{Mode: config.CrankerLocalKeypair, PrivateKey: owner.PrivateKey.String()}},
		Crankers: []billing.SolanaCrankerConfig{{Mode: config.CrankerLocalKeypair, PrivateKey: p1.PrivateKey.String()}},
	}, nil, alwaysFullPosture{})
	require.NoError(t, err)

	submitter := NewSignerSubmitter(crankers, func(context.Context, billing.MerchantID) (*solanaint.RPCClient, error) {
		return rpcClient, nil
	})
	tokens := func(context.Context) (string, map[string]config.TokenConfig) {
		return "devnet", map[string]config.TokenConfig{
			"USDC": {Mint: solanafake.DevnetUSDCMint},
		}
	}
	treasuryFn := func(context.Context, billing.MerchantID) (solanago.PublicKey, error) {
		return treasury.PublicKey(), nil
	}
	planSvc := NewPlanServiceWithReader(submitter, rpcClient, tokens, treasuryFn)
	planSvc.now = func() time.Time { return now }

	// Publish plan: Plan.Owner is owner, Pullers[0] is p1.
	handle, err := planSvc.PublishPlan(ctx, PublishPlanInput{
		MerchantID:      mid,
		PlanID:          101,
		TokenSymbol:     "USDC",
		AmountBaseUnits: 10_000_000,
		AmountDecimals:  6,
		PeriodHours:     168,
	})
	require.NoError(t, err)
	require.Equal(t, owner.PublicKey().String(), handle.MerchantAddress)

	planPDA := solanago.MustPublicKeyFromBase58(handle.PlanPDA)
	onchain, err := planSvc.ReadPlanAccount(ctx, planPDA)
	require.NoError(t, err)
	require.True(t, onchain.Owner.Equals(owner.PublicKey()))
	require.Equal(t, [4]solanago.PublicKey{p1.PublicKey()}, onchain.Pullers)

	// Already synced: no-op.
	res, err := planSvc.SyncPlanPullers(ctx, SyncPlanPullersInput{MerchantID: mid, PlanPDA: planPDA})
	require.NoError(t, err)
	require.False(t, res.Changed)
	require.Empty(t, res.Signature)

	// Rotate configured pullers to [p2].
	next, err := BuildCrankers(billing.SolanaConfig{
		Owners:   []billing.SolanaCrankerConfig{{Mode: config.CrankerLocalKeypair, PrivateKey: owner.PrivateKey.String()}},
		Crankers: []billing.SolanaCrankerConfig{{Mode: config.CrankerLocalKeypair, PrivateKey: p2.PrivateKey.String()}},
	}, nil, alwaysFullPosture{})
	require.NoError(t, err)
	crankers.Replace(next)

	// DryRun reports planned change without submitting.
	dry, err := planSvc.SyncPlanPullers(ctx, SyncPlanPullersInput{MerchantID: mid, PlanPDA: planPDA, DryRun: true})
	require.NoError(t, err)
	require.True(t, dry.Changed)
	require.True(t, dry.DryRun)
	require.Empty(t, dry.Signature)
	require.Equal(t, [4]solanago.PublicKey{p1.PublicKey()}, dry.Before)
	require.Equal(t, [4]solanago.PublicKey{p2.PublicKey()}, dry.After)

	// Real SyncPlanPullers submits update_plan signed by Plan.Owner.
	updated, err := planSvc.SyncPlanPullers(ctx, SyncPlanPullersInput{MerchantID: mid, PlanPDA: planPDA})
	require.NoError(t, err)
	require.True(t, updated.Changed)
	require.NotEmpty(t, updated.Signature)
	require.Equal(t, [4]solanago.PublicKey{p2.PublicKey()}, updated.After)

	// Verify on-chain PlanAccount updated and immutable fields untouched.
	afterChain, err := planSvc.ReadPlanAccount(ctx, planPDA)
	require.NoError(t, err)
	require.True(t, afterChain.Owner.Equals(owner.PublicKey()))
	require.Equal(t, [4]solanago.PublicKey{treasury.PublicKey()}, afterChain.Destinations)
	require.Equal(t, [4]solanago.PublicKey{p2.PublicKey()}, afterChain.Pullers)

	// Verify update_plan transaction was signed by Plan.Owner.
	sig := solanago.MustSignatureFromBase58(updated.Signature)
	txRes, err := rpcClient.GetFinalizedTransaction(ctx, sig)
	require.NoError(t, err)
	tx, err := txRes.Transaction.GetTransaction()
	require.NoError(t, err)
	require.True(t, tx.Message.IsSigner(owner.PublicKey()))
	require.False(t, tx.Message.IsSigner(p2.PublicKey()))

	// Verify unauthorized (130) and unauthorized destination (506) classify as Operational (never dun subscriber).
	cf130 := ClassifyCrankError(errors.New(`on-chain pull reverted: {"InstructionError":[0,{"Custom":130}]}`))
	require.Equal(t, MerchantConfigurationError, cf130.Code)
	require.Equal(t, Operational, cf130.Category)
	require.Equal(t, 130, cf130.OnChainCode)

	cf506 := ClassifyCrankError(errors.New(`on-chain pull reverted: {"InstructionError":[0,{"Custom":506}]}`))
	require.Equal(t, MerchantConfigurationError, cf506.Code)
	require.Equal(t, Operational, cf506.Category)
	require.Equal(t, 506, cf506.OnChainCode)

	// Ensure PlanStatusActive constant stays set on updated plan.
	require.Equal(t, subscriptions.PlanStatusActive, afterChain.Status)
}
