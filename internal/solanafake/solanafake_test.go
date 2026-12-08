package solanafake

import (
	"encoding/json"
	"log/slog"
	"strconv"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/integrations/solana/subscriptions"
)

func TestSignaturesPopulatesAgaveFormattedMemo(t *testing.T) {
	node := New()
	t.Cleanup(node.Close)

	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	recipient := solanago.NewWallet().PublicKey()
	payer := solanago.NewWallet()
	ref := solanago.NewWallet().PublicKey()
	id := uuid.MustParse("550e8400-e29b-41d4-a716-446655440055")
	stamp := solanaint.PurchaseMemo(id)

	// 1. Pay without memo -> empty Memo in SignatureInfo (JSON memo: null).
	sigNoMemo, err := node.Pay(Transfer{
		Payer:     payer.PublicKey(),
		Recipient: recipient.String(),
		Amount:    1000,
		Reference: ref.String(),
		BlockTime: now.Add(-3 * time.Minute),
	})
	require.NoError(t, err)

	// 2. Pay with single memo -> "[48] openrails:1:<uuid>".
	sigSingleMemo, err := node.Pay(Transfer{
		Payer:     payer.PublicKey(),
		Recipient: recipient.String(),
		Amount:    1000,
		Reference: ref.String(),
		Memo:      stamp,
		BlockTime: now.Add(-2 * time.Minute),
	})
	require.NoError(t, err)

	// 3. Land signed tx with multiple memo instructions -> semicolon-joined Agave format.
	tx, err := solanago.NewTransaction(
		[]solanago.Instruction{
			solanaint.NewMemoInstruction("hello"),
			solanaint.NewMemoInstruction(stamp),
		},
		solanago.Hash{},
		solanago.TransactionPayer(payer.PublicKey()),
	)
	require.NoError(t, err)
	_, err = tx.Sign(func(key solanago.PublicKey) *solanago.PrivateKey {
		if key.Equals(payer.PublicKey()) {
			return &payer.PrivateKey
		}
		return nil
	})
	require.NoError(t, err)
	sigMultiMemo, err := node.Land(tx, now.Add(-1*time.Minute))
	require.NoError(t, err)

	client := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: node.URL(), ReadOnly: true})

	// Check Pay transactions indexed under ref.
	refSigs, err := client.GetSignaturesForAddressPage(t.Context(), ref.String(), "", 10)
	require.NoError(t, err)
	require.Len(t, refSigs, 2)
	require.Equal(t, sigSingleMemo, refSigs[0].Signature)
	require.Equal(t, "[48] "+stamp, refSigs[0].Memo)
	require.True(t, solanaint.HasPurchaseMemoHint(refSigs[0].Memo))
	require.Equal(t, sigNoMemo, refSigs[1].Signature)
	require.Empty(t, refSigs[1].Memo)

	// Check Land transaction indexed under payer.
	payerSigs, err := client.GetSignaturesForAddressPage(t.Context(), payer.PublicKey().String(), "", 10)
	require.NoError(t, err)
	require.Len(t, payerSigs, 1)
	require.Equal(t, sigMultiMemo.String(), payerSigs[0].Signature)
	require.Equal(t, "[5] hello; [48] "+stamp, payerSigs[0].Memo)
	require.True(t, solanaint.HasPurchaseMemoHint(payerSigs[0].Memo))
}

func TestUpdatePlanAndPullersAuthorization(t *testing.T) {
	node := New()
	t.Cleanup(node.Close)

	now := time.Date(2026, time.December, 8, 12, 0, 0, 0, time.UTC)
	node.SetClock(func() time.Time { return now })

	owner := solanago.NewWallet()
	puller1 := solanago.NewWallet()
	puller2 := solanago.NewWallet()
	stranger := solanago.NewWallet()
	treasury := solanago.NewWallet()
	subscriber := solanago.NewWallet()
	mint := solanago.MustPublicKeyFromBase58(DevnetUSDCMint)
	planID := uint64(77)

	planPDA, planBump, err := subscriptions.DerivePlanPDA(owner.PublicKey(), planID)
	require.NoError(t, err)
	subPDA, _, err := subscriptions.DeriveSubscriptionPDA(planPDA, subscriber.PublicKey())
	require.NoError(t, err)
	saPDA, _, err := subscriptions.DeriveSubscriptionAuthority(subscriber.PublicKey(), mint)
	require.NoError(t, err)
	eventAuth, _, err := subscriptions.DeriveEventAuthority()
	require.NoError(t, err)
	delegatorATA := node.Fund(subscriber.PublicKey(), mint, 50_000_000)
	receiverATA := node.Fund(treasury.PublicKey(), mint, 0)

	client := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: node.URL()})
	var blockhashSeq byte
	land := func(signer *solanago.Wallet, ixs ...solanago.Instruction) (solanago.Signature, error) {
		blockhashSeq++
		var bh solanago.Hash
		bh[0] = blockhashSeq
		tx, err := solanago.NewTransaction(ixs, bh, solanago.TransactionPayer(signer.PublicKey()))
		require.NoError(t, err)
		_, err = tx.Sign(func(key solanago.PublicKey) *solanago.PrivateKey {
			if key.Equals(signer.PublicKey()) {
				return &signer.PrivateKey
			}
			return nil
		})
		require.NoError(t, err)
		return node.Land(tx, now)
	}
	txFailedWithCode := func(sig solanago.Signature, wantCode int) {
		t.Helper()
		res, err := client.GetFinalizedTransaction(t.Context(), sig)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.NotNil(t, res.Meta)
		require.NotNil(t, res.Meta.Err)
		require.Contains(t, errString(res.Meta.Err), `"Custom":`+itoa(wantCode))
	}
	txSucceeded := func(sig solanago.Signature) {
		t.Helper()
		res, err := client.GetFinalizedTransaction(t.Context(), sig)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.NotNil(t, res.Meta)
		require.Nil(t, res.Meta.Err)
	}

	// Create plan owned by owner with puller1 whitelisted in Pullers[0].
	createIx, err := subscriptions.BuildCreatePlan(subscriptions.CreatePlanParams{
		Merchant:     owner.PublicKey(),
		PlanPDA:      planPDA,
		Mint:         mint,
		TokenProgram: solanago.TokenProgramID,
		PlanID:       planID,
		Terms:        subscriptions.PlanTerms{Amount: 10_000_000, PeriodHours: 24, CreatedAt: now.Unix()},
		Destinations: [4]solanago.PublicKey{treasury.PublicKey()},
		Pullers:      [4]solanago.PublicKey{puller1.PublicKey()},
		MetadataURI:  "https://example.com/v1",
	})
	require.NoError(t, err)
	sig, err := land(owner, createIx)
	require.NoError(t, err)
	txSucceeded(sig)

	// Subscribe subscriber to the plan.
	require.NoError(t, node.Authority(subscriber.PublicKey(), mint, 10))
	subIx := subscriptions.BuildSubscribe(subscriptions.SubscribeParams{
		Subscriber:                     subscriber.PublicKey(),
		Merchant:                       owner.PublicKey(),
		PlanPDA:                        planPDA,
		SubscriptionPDA:                subPDA,
		SubscriptionAuthorityPDA:       saPDA,
		EventAuthority:                 eventAuth,
		PlanID:                         planID,
		PlanBump:                       planBump,
		ExpectedMint:                   mint,
		ExpectedAmount:                 10_000_000,
		ExpectedPeriodHours:            24,
		ExpectedCreatedAt:              now.Unix(),
		ExpectedSubscriptionAuthInitID: 10,
	})
	sig, err = land(subscriber, subIx)
	require.NoError(t, err)
	txSucceeded(sig)

	pullIx := func(caller solanago.PublicKey) solanago.Instruction {
		return subscriptions.BuildTransferSubscription(subscriptions.TransferSubscriptionParams{
			SubscriptionPDA:       subPDA,
			PlanPDA:               planPDA,
			SubscriptionAuthority: saPDA,
			DelegatorATA:          delegatorATA,
			ReceiverATA:           receiverATA,
			Caller:                caller,
			Mint:                  mint,
			TokenProgram:          solanago.TokenProgramID,
			EventAuthority:        eventAuth,
			Amount:                10_000_000,
			Delegator:             subscriber.PublicKey(),
		})
	}

	// Non-whitelisted caller (stranger) is refused with Unauthorized (130).
	sig, err = land(stranger, pullIx(stranger.PublicKey()))
	require.NoError(t, err)
	txFailedWithCode(sig, codeUnauthorized)
	require.EqualValues(t, 0, node.Balance(treasury.PublicKey(), mint))

	// Whitelisted puller1 succeeds.
	sig, err = land(puller1, pullIx(puller1.PublicKey()))
	require.NoError(t, err)
	txSucceeded(sig)
	require.EqualValues(t, 10_000_000, node.Balance(treasury.PublicKey(), mint))

	// Non-owner (puller1) cannot call update_plan (NotPlanOwner = 504).
	rawPlan, ok := node.Account(planPDA)
	require.True(t, ok)
	live, err := subscriptions.DecodePlanAccount(rawPlan)
	require.NoError(t, err)

	badOwnerIx, err := subscriptions.BuildUpdatePlan(subscriptions.UpdatePlanParams{
		Owner:               puller1.PublicKey(),
		PlanPDA:             planPDA,
		EventAuthority:      eventAuth,
		Status:              subscriptions.PlanStatusActive,
		EndTs:               live.EndTs,
		Pullers:             [4]solanago.PublicKey{puller2.PublicKey()},
		MetadataURI:         live.MetadataURI,
		ExpectedCreatedAt:   live.CreatedAt,
		ExpectedEndTs:       live.EndTs,
		ExpectedPullers:     live.Pullers,
		ExpectedMetadataURI: live.MetadataURI,
	})
	require.NoError(t, err)
	sig, err = land(puller1, badOwnerIx)
	require.NoError(t, err)
	txFailedWithCode(sig, codeNotPlanOwner)

	// Stale ExpectedPullers is rejected (StalePlanApproval = 522).
	staleIx, err := subscriptions.BuildUpdatePlan(subscriptions.UpdatePlanParams{
		Owner:               owner.PublicKey(),
		PlanPDA:             planPDA,
		EventAuthority:      eventAuth,
		Status:              subscriptions.PlanStatusActive,
		EndTs:               live.EndTs,
		Pullers:             [4]solanago.PublicKey{puller2.PublicKey()},
		MetadataURI:         live.MetadataURI,
		ExpectedCreatedAt:   live.CreatedAt,
		ExpectedEndTs:       live.EndTs,
		ExpectedPullers:     [4]solanago.PublicKey{stranger.PublicKey()},
		ExpectedMetadataURI: live.MetadataURI,
	})
	require.NoError(t, err)
	sig, err = land(owner, staleIx)
	require.NoError(t, err)
	txFailedWithCode(sig, codeStalePlanApproval)

	// Owner rotates pullers from [puller1] to [puller2].
	rotateIx, err := subscriptions.BuildUpdatePlan(subscriptions.UpdatePlanParams{
		Owner:               owner.PublicKey(),
		PlanPDA:             planPDA,
		EventAuthority:      eventAuth,
		Status:              subscriptions.PlanStatusActive,
		EndTs:               live.EndTs,
		Pullers:             [4]solanago.PublicKey{puller2.PublicKey()},
		MetadataURI:         "https://example.com/v2",
		ExpectedCreatedAt:   live.CreatedAt,
		ExpectedEndTs:       live.EndTs,
		ExpectedPullers:     live.Pullers,
		ExpectedMetadataURI: live.MetadataURI,
	})
	require.NoError(t, err)
	sig, err = land(owner, rotateIx)
	require.NoError(t, err)
	txSucceeded(sig)

	rawPlan, ok = node.Account(planPDA)
	require.True(t, ok)
	updated, err := subscriptions.DecodePlanAccount(rawPlan)
	require.NoError(t, err)
	require.Equal(t, [4]solanago.PublicKey{puller2.PublicKey()}, updated.Pullers)
	require.Equal(t, "https://example.com/v2", updated.MetadataURI)

	// Advance to next billing period: retired puller1 is refused, new puller2 succeeds.
	now = now.Add(25 * time.Hour)
	sig, err = land(puller1, pullIx(puller1.PublicKey()))
	require.NoError(t, err)
	txFailedWithCode(sig, codeUnauthorized)
	require.EqualValues(t, 10_000_000, node.Balance(treasury.PublicKey(), mint))

	sig, err = land(puller2, pullIx(puller2.PublicKey()))
	require.NoError(t, err)
	txSucceeded(sig)
	require.EqualValues(t, 20_000_000, node.Balance(treasury.PublicKey(), mint))

	// Owner itself remains authorized to pull.
	now = now.Add(25 * time.Hour)
	sig, err = land(owner, pullIx(owner.PublicKey()))
	require.NoError(t, err)
	txSucceeded(sig)
	require.EqualValues(t, 30_000_000, node.Balance(treasury.PublicKey(), mint))
}

func errString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func itoa(n int) string { return strconv.Itoa(n) }
