package pull

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
)

type stubChainReader struct {
	solanaint.ChainReader
	tx *rpc.GetTransactionResult
}

func (s *stubChainReader) GetFinalizedTransaction(_ context.Context, _ solanago.Signature) (*rpc.GetTransactionResult, error) {
	return s.tx, nil
}

type spyRevertOps struct {
	unknownCalls  int
	cancelCalls   int
	dunningCalls  int
	dunningCode   string
	revertedSigs  []string
	hasPendingChg bool
}

func (s *spyRevertOps) applyUnknown(_ context.Context, _ *models.SolanaSubscription, _ uuid.UUID, _ string) error {
	s.unknownCalls++
	return nil
}

func (s *spyRevertOps) pendingChanges(_ context.Context, _ uuid.UUID) (bool, error) {
	return s.hasPendingChg, nil
}

func (s *spyRevertOps) applyCancel(_ context.Context, _ *models.SolanaSubscription, _ resolvedPlan, _ uuid.UUID, _ recurring.CrankFailure, _ error, _ string) error {
	s.cancelCalls++
	return nil
}

func (s *spyRevertOps) applyDunning(_ context.Context, _ *models.SolanaSubscription, _ resolvedPlan, _ uuid.UUID, code, _ string) error {
	s.dunningCalls++
	s.dunningCode = code
	return nil
}

func (s *spyRevertOps) recordReverted(_ context.Context, _ uuid.UUID, sig string) error {
	s.revertedSigs = append(s.revertedSigs, sig)
	return nil
}

func signedRevertedTx(t *testing.T, metaErr any, blockTime time.Time) (string, *rpc.GetTransactionResult) {
	t.Helper()
	payer, err := solanago.NewRandomPrivateKey()
	require.NoError(t, err)
	tx, err := solanago.NewTransaction(
		[]solanago.Instruction{
			solanago.NewInstruction(solanago.SystemProgramID, solanago.AccountMetaSlice{
				solanago.Meta(payer.PublicKey()).SIGNER().WRITE(),
			}, []byte{0}),
		},
		solanago.Hash{1, 2, 3},
		solanago.TransactionPayer(payer.PublicKey()),
	)
	require.NoError(t, err)
	_, err = tx.Sign(func(key solanago.PublicKey) *solanago.PrivateKey {
		if key.Equals(payer.PublicKey()) {
			return &payer
		}
		return nil
	})
	require.NoError(t, err)
	rawTx, err := tx.MarshalBinary()
	require.NoError(t, err)
	envJSON, err := json.Marshal([]string{base64.StdEncoding.EncodeToString(rawTx), string(solanago.EncodingBase64)})
	require.NoError(t, err)
	var env rpc.TransactionResultEnvelope
	require.NoError(t, json.Unmarshal(envJSON, &env))
	bt := solanago.UnixTimeSeconds(blockTime.Unix())
	return tx.Signatures[0].String(), &rpc.GetTransactionResult{
		BlockTime:   &bt,
		Meta:        &rpc.TransactionMeta{Err: metaErr},
		Transaction: &env,
	}
}

func makePullIntent(t *testing.T, sig string, nextPullAt time.Time) gen.BillingProviderIntent {
	t.Helper()
	merchantID := uuid.New()
	subID := uuid.New()
	pspID := uuid.New()
	key := func(b byte) string {
		var k solanago.PublicKey
		k[0] = b
		return k.String()
	}
	prevEnd := nextPullAt.Add(-time.Minute)
	p := Payload{
		PullEpisode: solanasubs.PullEpisode{
			SubscriptionPDA: key(3),
			NextPullAt:      nextPullAt,
		},
		Agreement: &Agreement{
			Row: models.SolanaSubscription{
				MerchantID:       merchantID,
				SubscriptionID:   subID,
				PspID:            pspID,
				SubscriberWallet: key(1),
				AuthorityPDA:     key(2),
				SubscriptionPDA:  key(3),
				PlanPDA:          key(4),
				MerchantAddress:  key(5),
				Mint:             key(6),
				Treasury:         key(7),
				NextPullAt:       nextPullAt,
			},
			PriceID:           uuid.New(),
			ProductID:         uuid.New(),
			CustomerID:        uuid.New(),
			Description:       "Pro Monthly",
			Amount:            10_000_000,
			Currency:          "USD",
			NativeDecimals:    6,
			TokenAmount:       10_000_000,
			TokenDecimals:     6,
			PeriodHours:       720,
			EpisodeAt:         nextPullAt,
			PreviousPeriodEnd: &prevEnd,
		},
	}
	payloadRaw, err := json.Marshal(p)
	require.NoError(t, err)
	evidenceRaw, err := json.Marshal(map[string]any{"transaction_id": sig})
	require.NoError(t, err)
	return gen.BillingProviderIntent{
		ID:             uuid.New(),
		MerchantID:     merchantID,
		SubscriptionID: &subID,
		PspID:          &pspID,
		IntentType:     solanasubs.PullType,
		Payload:        payloadRaw,
		ResultEvidence: evidenceRaw,
	}
}

func TestVerifyFinalizedRevertTransitionsInsteadOfLooping(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	nextPullAt := now.Add(-time.Minute)

	t.Run("insufficient funds routes to dunning and terminates intent", func(t *testing.T) {
		sig, txRes := signedRevertedTx(t, map[string]any{"InstructionError": []any{0, map[string]any{"Custom": 1}}}, now)
		ops := &spyRevertOps{}
		h := NewHandler(Handler{Clock: clockwork.NewFakeClockAt(now), Chain: &stubChainReader{tx: txRes}, revertOps: ops})
		intent := makePullIntent(t, sig, nextPullAt)

		out := h.Verify(t.Context(), intent)
		require.Equal(t, intents.OutcomeTerminal, out.Class)
		require.Equal(t, 1, ops.dunningCalls)
		require.Equal(t, string(recurring.InsufficientFunds), ops.dunningCode)
		require.Equal(t, 0, ops.cancelCalls)
		require.Equal(t, []string{sig}, ops.revertedSigs)
		require.Equal(t, sig, out.Evidence["transaction_id"])
		require.Equal(t, sig, out.Evidence["reverted_transaction_id"])
		require.Equal(t, string(recurring.InsufficientFunds), out.Evidence["decline_code"])
	})

	t.Run("delegate revoked cancels subscription and terminates intent", func(t *testing.T) {
		sig, txRes := signedRevertedTx(t, map[string]any{"InstructionError": []any{0, map[string]any{"Custom": 4}}}, now)
		ops := &spyRevertOps{}
		h := NewHandler(Handler{Clock: clockwork.NewFakeClockAt(now), Chain: &stubChainReader{tx: txRes}, revertOps: ops})
		intent := makePullIntent(t, sig, nextPullAt)

		out := h.Verify(t.Context(), intent)
		require.Equal(t, intents.OutcomeTerminal, out.Class)
		require.Equal(t, 1, ops.cancelCalls)
		require.Equal(t, 0, ops.dunningCalls)
		require.Equal(t, []string{sig}, ops.revertedSigs)
		require.Equal(t, string(recurring.DeclinedStopRecurring), out.Evidence["decline_code"])
	})

	t.Run("terminal revert while plan change pending defers instead of canceling", func(t *testing.T) {
		sig, txRes := signedRevertedTx(t, map[string]any{"InstructionError": []any{0, map[string]any{"Custom": 508}}}, now)
		ops := &spyRevertOps{hasPendingChg: true}
		h := NewHandler(Handler{Clock: clockwork.NewFakeClockAt(now), Chain: &stubChainReader{tx: txRes}, revertOps: ops})
		intent := makePullIntent(t, sig, nextPullAt)

		out := h.Verify(t.Context(), intent)
		require.Equal(t, intents.OutcomeParked, out.Class)
		require.Equal(t, 0, ops.cancelCalls)
		require.Equal(t, []string{sig}, ops.revertedSigs)
		require.Equal(t, now.Add(pendingChangeRecheck), out.Until)
	})

	t.Run("already paid before period end defers until chain clock catches up", func(t *testing.T) {
		chainBefore := nextPullAt.Add(-30 * time.Second)
		sig, txRes := signedRevertedTx(t, map[string]any{"InstructionError": []any{0, map[string]any{"Custom": 400}}}, chainBefore)
		ops := &spyRevertOps{}
		h := NewHandler(Handler{Clock: clockwork.NewFakeClockAt(now), Chain: &stubChainReader{tx: txRes}, revertOps: ops})
		intent := makePullIntent(t, sig, nextPullAt)

		out := h.Verify(t.Context(), intent)
		require.Equal(t, intents.OutcomeParked, out.Class)
		require.Equal(t, 0, ops.unknownCalls)
		require.Equal(t, []string{sig}, ops.revertedSigs)
		require.Equal(t, now.Add(30*time.Second+solanasubs.PullMargin), out.Until)
	})

	t.Run("already paid at or after period end marks unknown and terminates", func(t *testing.T) {
		sig, txRes := signedRevertedTx(t, map[string]any{"InstructionError": []any{0, map[string]any{"Custom": 400}}}, now)
		ops := &spyRevertOps{}
		h := NewHandler(Handler{Clock: clockwork.NewFakeClockAt(now), Chain: &stubChainReader{tx: txRes}, revertOps: ops})
		intent := makePullIntent(t, sig, nextPullAt)

		out := h.Verify(t.Context(), intent)
		require.Equal(t, intents.OutcomeTerminal, out.Class)
		require.Equal(t, 1, ops.unknownCalls)
		require.Empty(t, ops.revertedSigs)
		require.Equal(t, true, out.Evidence["needs_qualification"])
		require.Equal(t, sig, out.Evidence["transaction_id"])
	})

	t.Run("operational revert remains retryable and releases signature", func(t *testing.T) {
		sig, txRes := signedRevertedTx(t, "insufficient funds for fee", now)
		ops := &spyRevertOps{}
		h := NewHandler(Handler{Clock: clockwork.NewFakeClockAt(now), Chain: &stubChainReader{tx: txRes}, revertOps: ops})
		intent := makePullIntent(t, sig, nextPullAt)

		out := h.Verify(t.Context(), intent)
		require.Equal(t, intents.OutcomeRetryable, out.Class)
		require.Equal(t, 0, ops.dunningCalls)
		require.Equal(t, 0, ops.cancelCalls)
		require.Equal(t, []string{sig}, ops.revertedSigs)
	})
}

func TestRecordedSignatureIgnoresAlreadyRevertedSignature(t *testing.T) {
	ev, err := json.Marshal(map[string]any{
		"transaction_id":          "sigA",
		"reverted_transaction_id": "sigA",
	})
	require.NoError(t, err)
	got, err := recordedSignature(gen.BillingProviderIntent{ResultEvidence: ev})
	require.NoError(t, err)
	require.Empty(t, got)

	ev2, err := json.Marshal(map[string]any{
		"transaction_id":          "sigB",
		"reverted_transaction_id": "sigA",
	})
	require.NoError(t, err)
	got, err = recordedSignature(gen.BillingProviderIntent{ResultEvidence: ev2})
	require.NoError(t, err)
	require.Equal(t, "sigB", got)
}
