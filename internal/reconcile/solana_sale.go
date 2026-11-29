package reconcile

import (
	"context"
	"errors"
	"fmt"

	solanago "github.com/gagliardetto/solana-go"

	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
)

// SolanaTransfer is what one landed transaction paid a wallet, as the chain
// records it: the asset ("" for native SOL), its base units and decimals.
type SolanaTransfer struct {
	Mint      string
	BaseUnits uint64
	Decimals  int
	Payer     string
	// Failed: the transaction failed on chain and moved nothing.
	Failed bool
}

// ErrNoSolanaTransfer is a transaction that moved no single asset into the
// wallet.
var ErrNoSolanaTransfer = errors.New("solana: no single transfer into the wallet")

// ReadSolanaTransfer reads a transaction by its signature and reports the
// one asset it moved into wallet.
func ReadSolanaTransfer(ctx context.Context, rpc *solanaint.RPCClient, signature, wallet string) (SolanaTransfer, error) {
	key, err := solanago.PublicKeyFromBase58(wallet)
	if err != nil {
		return SolanaTransfer{}, fmt.Errorf("solana: wallet %q: %w", wallet, err)
	}
	tx, meta, err := (&SolanaFetcher{RPC: rpc}).fetchParsedTx(ctx, signature)
	if err != nil {
		return SolanaTransfer{}, err
	}
	var out SolanaTransfer
	if len(tx.Message.AccountKeys) > 0 {
		out.Payer = tx.Message.AccountKeys[0].String()
	}
	if meta != nil && meta.Err != nil {
		out.Failed = true
		return out, nil
	}
	moved, ok, why := walletTransferMoney(meta, tx, key)
	if !ok {
		return out, fmt.Errorf("%w: %s", ErrNoSolanaTransfer, why)
	}
	out.Mint, out.BaseUnits, out.Decimals = moved.Mint, moved.BaseUnits, 9
	if moved.Mint != "" {
		out.Decimals = -1
		for _, b := range meta.PostTokenBalances {
			if b.Mint.String() == moved.Mint && b.UiTokenAmount != nil {
				out.Decimals = int(b.UiTokenAmount.Decimals)
				break
			}
		}
	}
	return out, nil
}
