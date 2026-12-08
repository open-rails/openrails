package recurring

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/integrations/solana/subscriptions"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/solanafake"
)

type memPlanStore struct {
	plans      []PlanRecord
	walletSubs map[string][]string
}

func (m *memPlanStore) ListPlansByTerms(_ context.Context, merchantID billing.MerchantID, pspID uuid.UUID, mint string, amountBaseUnits, periodHours uint64, treasury string) ([]PlanRecord, error) {
	var out []PlanRecord
	for _, p := range m.plans {
		if p.MerchantID == merchantID && p.PSPID == pspID && p.Mint == mint &&
			p.AmountBaseUnits == amountBaseUnits && p.PeriodHours == periodHours && p.Treasury == treasury {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b PlanRecord) int {
		if a.Slot < b.Slot {
			return -1
		}
		if a.Slot > b.Slot {
			return 1
		}
		return 0
	})
	return out, nil
}

func (m *memPlanStore) UpsertPlan(_ context.Context, rec PlanRecord, _ time.Time) (PlanRecord, error) {
	for i, p := range m.plans {
		if p.MerchantID == rec.MerchantID && p.PSPID == rec.PSPID && p.Mint == rec.Mint &&
			p.AmountBaseUnits == rec.AmountBaseUnits && p.PeriodHours == rec.PeriodHours &&
			p.Treasury == rec.Treasury && p.Slot == rec.Slot {
			m.plans[i] = rec
			return rec, nil
		}
	}
	m.plans = append(m.plans, rec)
	return rec, nil
}

func (m *memPlanStore) ListWalletSubscriptionPDAs(_ context.Context, _ billing.MerchantID, _ uuid.UUID, wallet string) ([]string, error) {
	return append([]string(nil), m.walletSubs[wallet]...), nil
}

type countingSubmitter struct {
	Submitter
	createPlanCalls int
}

func (c *countingSubmitter) Submit(ctx context.Context, tenantID billing.MerchantID, owner solanago.PublicKey, instructions []solanago.Instruction) (solanago.Signature, error) {
	for _, ix := range instructions {
		if ix.ProgramID().Equals(subscriptions.ProgramID) {
			if data, err := ix.Data(); err == nil && len(data) > 0 && data[0] == 7 {
				c.createPlanCalls++
			}
		}
	}
	return c.Submitter.Submit(ctx, tenantID, owner, instructions)
}

func TestPlanServiceResolvePlanLazyMintReuseAndSlotAllocation(t *testing.T) {
	node := solanafake.New()
	t.Cleanup(node.Close)
	now := time.Date(2026, time.December, 8, 12, 0, 0, 0, time.UTC)
	node.SetClock(func() time.Time { return now })

	owner := solanago.NewWallet()
	puller := solanago.NewWallet()
	treasury := solanago.NewWallet()
	alice := solanago.NewWallet()
	bob := solanago.NewWallet()
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	ctx := merchant.WithID(t.Context(), mid)

	rpcClient := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: node.URL()})
	crankers, err := BuildCrankers(billing.SolanaConfig{
		Owners:   []billing.SolanaCrankerConfig{{Mode: config.CrankerLocalKeypair, PrivateKey: owner.PrivateKey.String()}},
		Crankers: []billing.SolanaCrankerConfig{{Mode: config.CrankerLocalKeypair, PrivateKey: puller.PrivateKey.String()}},
	}, nil, alwaysFullPosture{})
	require.NoError(t, err)

	baseSub := NewSignerSubmitter(crankers, func(context.Context, billing.MerchantID) (*solanaint.RPCClient, error) { return rpcClient, nil })
	sub := &countingSubmitter{Submitter: baseSub}
	tokens := NetworkTokens("devnet", map[string]config.TokenConfig{"USDC": {Mint: solanafake.DevnetUSDCMint}})
	planSvc := NewPlanServiceWithReader(sub, rpcClient, tokens, func(context.Context, billing.MerchantID) (solanago.PublicKey, error) {
		return treasury.PublicKey(), nil
	})
	planSvc.now = func() time.Time { return now }

	store := &memPlanStore{walletSubs: map[string][]string{}}

	// 1. Alice (CA, $10.88 USDC / 720h) lazily mints slot 0.
	caAlice, err := planSvc.ResolvePlan(ctx, store, ResolvePlanInput{
		MerchantID: mid, PSPID: pspID, SubscriberWallet: alice.PublicKey().String(),
		TokenSymbol: "USDC", AmountBaseUnits: 10_880_000, AmountDecimals: 6, PeriodHours: 720, Treasury: treasury.PublicKey().String(),
	})
	require.NoError(t, err)
	require.Equal(t, 1, sub.createPlanCalls, "first subscriber at $10.88 mints 1 plan")
	require.Equal(t, owner.PublicKey().String(), caAlice.MerchantAddress)
	require.EqualValues(t, 10_880_000, caAlice.AmountBaseUnits)

	// Verify on-chain Plan.Owner and Pullers[0] match the configured owner and cranker.
	acct, err := planSvc.ReadPlanAccount(ctx, solanago.MustPublicKeyFromBase58(caAlice.PlanPDA))
	require.NoError(t, err)
	require.True(t, acct.Owner.Equals(owner.PublicKey()))
	require.True(t, acct.Pullers[0].Equals(puller.PublicKey()))
	require.EqualValues(t, 10_880_000, acct.Amount)

	// Record Alice's subscription PDA on slot 0.
	aliceSub0, _, err := subscriptions.DeriveSubscriptionPDA(solanago.MustPublicKeyFromBase58(caAlice.PlanPDA), alice.PublicKey())
	require.NoError(t, err)
	store.walletSubs[alice.PublicKey().String()] = append(store.walletSubs[alice.PublicKey().String()], aliceSub0.String())

	// 2. Bob (CA, $10.88 USDC / 720h) reuses slot 0 with ZERO new create_plan txs.
	caBob, err := planSvc.ResolvePlan(ctx, store, ResolvePlanInput{
		MerchantID: mid, PSPID: pspID, SubscriberWallet: bob.PublicKey().String(),
		TokenSymbol: "USDC", AmountBaseUnits: 10_880_000, AmountDecimals: 6, PeriodHours: 720, Treasury: treasury.PublicKey().String(),
	})
	require.NoError(t, err)
	require.Equal(t, 1, sub.createPlanCalls, "second subscriber at identical terms reuses cached plan")
	require.Equal(t, caAlice.PlanPDA, caBob.PlanPDA)
	require.Equal(t, caAlice.PlanID, caBob.PlanID)

	// 3. Alice buys a SECOND subscription at $10.88 USDC / 720h with the SAME wallet:
	//    slot 0 is occupied for Alice -> allocates and mints slot 1.
	caAlice2, err := planSvc.ResolvePlan(ctx, store, ResolvePlanInput{
		MerchantID: mid, PSPID: pspID, SubscriberWallet: alice.PublicKey().String(),
		TokenSymbol: "USDC", AmountBaseUnits: 10_880_000, AmountDecimals: 6, PeriodHours: 720, Treasury: treasury.PublicKey().String(),
	})
	require.NoError(t, err)
	require.Equal(t, 2, sub.createPlanCalls, "same wallet's second sub at identical terms allocates slot 1")
	require.NotEqual(t, caAlice.PlanPDA, caAlice2.PlanPDA)
	require.EqualValues(t, 10_880_000, caAlice2.AmountBaseUnits)

	// 4. Bob buys a SECOND subscription at $10.88 USDC / 720h -> reuses slot 1 without a 3rd create_plan!
	bobSub0, _, err := subscriptions.DeriveSubscriptionPDA(solanago.MustPublicKeyFromBase58(caBob.PlanPDA), bob.PublicKey())
	require.NoError(t, err)
	store.walletSubs[bob.PublicKey().String()] = append(store.walletSubs[bob.PublicKey().String()], bobSub0.String())

	caBob2, err := planSvc.ResolvePlan(ctx, store, ResolvePlanInput{
		MerchantID: mid, PSPID: pspID, SubscriberWallet: bob.PublicKey().String(),
		TokenSymbol: "USDC", AmountBaseUnits: 10_880_000, AmountDecimals: 6, PeriodHours: 720, Treasury: treasury.PublicKey().String(),
	})
	require.NoError(t, err)
	require.Equal(t, 2, sub.createPlanCalls, "Bob's second sub reuses cached slot 1")
	require.Equal(t, caAlice2.PlanPDA, caBob2.PlanPDA)

	// 5. Oregon buyer ($10.00 USDC / 720h) lazily mints a separate Plan PDA with amount 10_000_000.
	orBob, err := planSvc.ResolvePlan(ctx, store, ResolvePlanInput{
		MerchantID: mid, PSPID: pspID, SubscriberWallet: bob.PublicKey().String(),
		TokenSymbol: "USDC", AmountBaseUnits: 10_000_000, AmountDecimals: 6, PeriodHours: 720, Treasury: treasury.PublicKey().String(),
	})
	require.NoError(t, err)
	require.Equal(t, 3, sub.createPlanCalls)
	require.NotEqual(t, caAlice.PlanPDA, orBob.PlanPDA)
	require.EqualValues(t, 10_000_000, orBob.AmountBaseUnits)

	// 6. Unheld cached slot (owned by a retired key with no held pullers) is skipped.
	retired := solanago.NewWallet()
	retiredPlanID := LazyPlanID(mid.UUID(), pspID, solanafake.DevnetUSDCMint, 5_000_000, 168, treasury.PublicKey(), 0)
	retiredPDA, err := node.Plan(retired.PublicKey(), retiredPlanID, solanafake.DevnetUSDCMint, 5_000_000, 168, treasury.PublicKey())
	require.NoError(t, err)
	_, err = store.UpsertPlan(ctx, PlanRecord{
		MerchantID: mid, PSPID: pspID, Mint: solanafake.DevnetUSDCMint, MintSymbol: "USDC",
		AmountBaseUnits: 5_000_000, PeriodHours: 168, Treasury: treasury.PublicKey().String(), Slot: 0,
		PlanPDA: retiredPDA.String(), PlanID: retiredPlanID, PlanOwner: retired.PublicKey().String(), PlanCreatedAt: 1_700_000_000,
	}, now)
	require.NoError(t, err)

	fresh, err := planSvc.ResolvePlan(ctx, store, ResolvePlanInput{
		MerchantID: mid, PSPID: pspID, SubscriberWallet: alice.PublicKey().String(),
		TokenSymbol: "USDC", AmountBaseUnits: 5_000_000, AmountDecimals: 6, PeriodHours: 168, Treasury: treasury.PublicKey().String(),
	})
	require.NoError(t, err)
	require.Equal(t, 4, sub.createPlanCalls)
	require.NotEqual(t, retiredPDA.String(), fresh.PlanPDA, "unheld slot 0 must be skipped in favor of a pullable slot")
	require.Equal(t, owner.PublicKey().String(), fresh.MerchantAddress)
}
