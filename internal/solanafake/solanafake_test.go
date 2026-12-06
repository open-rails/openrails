package solanafake

import (
	"log/slog"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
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
