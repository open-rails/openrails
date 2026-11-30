package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	solrpc "github.com/gagliardetto/solana-go/rpc"

	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
)

// SolanaTransfer is what one landed transaction paid a wallet, as the chain
// records it: the asset ("" for native SOL), its base units and decimals.
type SolanaTransfer struct {
	Mint      string
	BaseUnits uint64
	Decimals  int
	// From is the one wallet the token left, "" when the chain does not
	// show a single sender (native SOL included).
	From string
	// At is the transaction's block time, nil when the chain gives none.
	At *time.Time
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
	tx, meta, at, err := (&SolanaFetcher{RPC: rpc}).fetchParsedTxAt(ctx, signature)
	if err != nil {
		return SolanaTransfer{}, err
	}
	out := SolanaTransfer{At: at}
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
		out.From = tokenSender(meta, moved.Mint, key)
	}
	return out, nil
}

// tokenSender is the one owner other than wallet whose balance of mint the
// transaction lowered, "" when none or several did. The fee payer is no
// sender: it may be a relayer.
func tokenSender(meta *solrpc.TransactionMeta, mint string, wallet solanago.PublicKey) string {
	held := func(balances []solrpc.TokenBalance) map[uint16]solrpc.TokenBalance {
		out := map[uint16]solrpc.TokenBalance{}
		for _, b := range balances {
			if b.Mint.String() == mint && b.Owner != nil && !b.Owner.Equals(wallet) && b.UiTokenAmount != nil {
				out[b.AccountIndex] = b
			}
		}
		return out
	}
	amount := func(b solrpc.TokenBalance) (uint64, bool) {
		n, err := strconv.ParseUint(b.UiTokenAmount.Amount, 10, 64)
		return n, err == nil
	}
	pre, post := held(meta.PreTokenBalances), held(meta.PostTokenBalances)
	senders := map[string]bool{}
	for idx, b := range pre {
		before, ok := amount(b)
		if !ok {
			return ""
		}
		after := uint64(0)
		if p, still := post[idx]; still {
			if after, ok = amount(p); !ok {
				return ""
			}
		}
		if after < before {
			senders[b.Owner.String()] = true
		}
	}
	if len(senders) != 1 {
		return ""
	}
	for owner := range senders {
		return owner
	}
	return ""
}
