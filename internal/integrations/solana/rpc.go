package solana

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
)

// ChainReader is the chain-read surface: *RPCClient, or a reader that resolves
// the merchant's client per call.
type ChainReader interface {
	// GetAccountData is an account's data; nil when it does not exist.
	GetAccountData(ctx context.Context, address solanago.PublicKey) ([]byte, error)
	GetLatestBlockhash(ctx context.Context) (solanago.Hash, error)
	// LatestBlockhash is a recent blockhash with the height it stops being
	// landable at.
	LatestBlockhash(ctx context.Context) (RecentBlockhash, error)
	// GetTokenBalanceForMint is the owner's ATA balance of mint in base units;
	// 0 when the ATA does not exist.
	GetTokenBalanceForMint(ctx context.Context, owner solanago.PublicKey, mint solanago.PublicKey) (uint64, error)
	// GetFinalizedTransaction reads a transaction at finalized commitment;
	// nil while it is only confirmed.
	GetFinalizedTransaction(ctx context.Context, signature solanago.Signature) (*rpc.GetTransactionResult, error)
	// SignatureCommitment is the commitment the signature reached; "" when
	// the node does not know it.
	SignatureCommitment(ctx context.Context, signature solanago.Signature) (rpc.ConfirmationStatusType, error)
	WatchTransaction(ctx context.Context, sig solanago.Signature, commitment rpc.CommitmentType, terminal ChainTerminal) (*TransactionOutcome, error)
	// NeverLanded reports whether the signature provably never landed and
	// never will.
	NeverLanded(ctx context.Context, sig solanago.Signature, terminal ChainTerminal) (bool, error)
}

// Network is the configured cluster. CheckPosture verifies the endpoints.
func (c *RPCClient) Network() string { return c.network }

func isNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "not found")
}

// ConfirmTransaction waits for an already-seen signature (e.g. found by
// GetSignaturesForAddress) to reach commitment. The chain terminal is unknown
// here, so the wait ends only on the commitment, an on-chain error, or ctx end.
func (c *RPCClient) ConfirmTransaction(ctx context.Context, signature solanago.Signature, commitment rpc.CommitmentType) error {
	outcome, err := c.WatchTransaction(ctx, signature, commitment, ChainTerminal{})
	if err != nil {
		return fmt.Errorf("transaction confirmation for %s: %w", signature.String(), err)
	}
	if outcome.Err != nil {
		return fmt.Errorf("%w: %v", ErrFailedOnChain, outcome.Err)
	}
	return nil
}

// SignatureInfo is a pared-down view of a signature lookup.
type SignatureInfo struct {
	Signature string
	HasError  bool
	// BlockTime is the cluster-reported block time, nil when the node did not
	// return one (older ledger ranges).
	BlockTime *time.Time
	// Memo is the SPL Memo string reported by getSignaturesForAddress, empty
	// when absent. Solana RPC formats entries as "[<len>] <memo>" (joined with
	// "; " when a transaction carries multiple memo instructions).
	Memo string
}

// GetSignaturesForAddress finds transactions that reference a specific address.
func (c *RPCClient) GetSignaturesForAddress(ctx context.Context, address string, limit int) ([]SignatureInfo, error) {
	return c.GetSignaturesForAddressPage(ctx, address, "", limit)
}

// GetSignaturesForAddressPage is GetSignaturesForAddress with a pagination
// cursor: before != "" continues the newest-first walk strictly below that
// signature. limit caps the page (RPC max 1000).
func (c *RPCClient) GetSignaturesForAddressPage(ctx context.Context, address string, before string, limit int) ([]SignatureInfo, error) {
	return c.signaturesForAddress(ctx, address, before, "", limit, rpc.CommitmentFinalized)
}

// SignaturesKnown reports whether the node answering has each signature in its
// history: an empty page below a cursor proves nothing from a node that does
// not know the cursor.
func (c *RPCClient) SignaturesKnown(ctx context.Context, signatures ...string) (bool, error) {
	sigs := make([]solanago.Signature, 0, len(signatures))
	for _, s := range signatures {
		sig, err := solanago.SignatureFromBase58(s)
		if err != nil {
			return false, fmt.Errorf("invalid signature %q: %w", s, err)
		}
		sigs = append(sigs, sig)
	}
	st, err := c.getSignatureStatuses(ctx, true, sigs...)
	if err != nil {
		return false, err
	}
	if st == nil || len(st.Value) != len(sigs) {
		return false, nil
	}
	// A node whose finalized history lags can still report a cursor it only
	// holds at confirmed; only a finalized status proves the history below it.
	for _, v := range st.Value {
		if v == nil || v.ConfirmationStatus != rpc.ConfirmationStatusFinalized {
			return false, nil
		}
	}
	return true, nil
}

// ConfirmedSignatures lists up to limit signatures naming address at confirmed
// commitment, newest first, strictly older than before (empty = newest).
func (c *RPCClient) ConfirmedSignatures(ctx context.Context, address, before string, limit int) ([]SignatureInfo, error) {
	return c.signaturesForAddress(ctx, address, before, "", limit, rpc.CommitmentConfirmed)
}

// SignaturesBetween lists finalized signatures naming address, newest first,
// strictly older than before and strictly newer than until (either may be empty).
func (c *RPCClient) SignaturesBetween(ctx context.Context, address, before, until string, limit int) ([]SignatureInfo, error) {
	return c.signaturesForAddress(ctx, address, before, until, limit, rpc.CommitmentFinalized)
}

func (c *RPCClient) signaturesForAddress(ctx context.Context, address, before, until string, limit int, commitment rpc.CommitmentType) ([]SignatureInfo, error) {
	pubkey, err := solanago.PublicKeyFromBase58(strings.TrimSpace(address))
	if err != nil {
		return nil, fmt.Errorf("invalid address: %w", err)
	}

	opts := &rpc.GetSignaturesForAddressOpts{
		Commitment: commitment,
	}
	if limit > 0 {
		limitVal := limit
		opts.Limit = &limitVal
	}
	if before = strings.TrimSpace(before); before != "" {
		sig, err := solanago.SignatureFromBase58(before)
		if err != nil {
			return nil, fmt.Errorf("invalid before cursor: %w", err)
		}
		opts.Before = sig
	}
	if until = strings.TrimSpace(until); until != "" {
		sig, err := solanago.SignatureFromBase58(until)
		if err != nil {
			return nil, fmt.Errorf("invalid until cursor: %w", err)
		}
		opts.Until = sig
	}

	resp, err := c.getSignaturesForAddressWithOpts(ctx, pubkey, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to get signatures for address %s: %w", pubkey.String(), err)
	}

	results := make([]SignatureInfo, 0, len(resp))
	for _, sig := range resp {
		info := SignatureInfo{
			Signature: sig.Signature.String(),
			HasError:  sig.Err != nil,
		}
		if sig.BlockTime != nil {
			t := sig.BlockTime.Time().UTC()
			info.BlockTime = &t
		}
		if sig.Memo != nil {
			info.Memo = *sig.Memo
		}
		results = append(results, info)
	}

	return results, nil
}

// MaxMultipleAccountsBatch is Solana RPC's maximum pubkeys per getMultipleAccounts call.
const MaxMultipleAccountsBatch = 100

// GetMultipleAccounts returns raw account data for each address in addresses,
// preserving order, with nil entries for accounts that do not exist. Requests
// are chunked at MaxMultipleAccountsBatch (100) per RPC call and read at
// Confirmed commitment (matching GetAccountData). If an endpoint reports JSON-RPC
// method-not-found (-32601), it falls back cleanly to per-account GetAccountData.
func (c *RPCClient) GetMultipleAccounts(ctx context.Context, addresses []solanago.PublicKey) ([][]byte, error) {
	if len(addresses) == 0 {
		return nil, nil
	}
	out := make([][]byte, len(addresses))
	useSingleFallback := false
	for start := 0; start < len(addresses); start += MaxMultipleAccountsBatch {
		end := min(start+MaxMultipleAccountsBatch, len(addresses))
		chunk := addresses[start:end]
		if useSingleFallback {
			for i, addr := range chunk {
				data, gerr := c.GetAccountData(ctx, addr)
				if gerr != nil {
					return nil, gerr
				}
				out[start+i] = data
			}
			continue
		}
		resp, err := c.getMultipleAccountsWithOpts(ctx, chunk, &rpc.GetMultipleAccountsOpts{
			Commitment: rpc.CommitmentConfirmed,
			Encoding:   solanago.EncodingBase64,
		})
		if err != nil {
			if isMethodNotFoundError(err) {
				useSingleFallback = true
				for i, addr := range chunk {
					data, gerr := c.GetAccountData(ctx, addr)
					if gerr != nil {
						return nil, gerr
					}
					out[start+i] = data
				}
				continue
			}
			return nil, fmt.Errorf("failed to get multiple accounts (batch %d..%d): %w", start, end, err)
		}
		if resp == nil || len(resp.Value) != len(chunk) {
			got := 0
			if resp != nil {
				got = len(resp.Value)
			}
			return nil, fmt.Errorf("failed to get multiple accounts (batch %d..%d): unexpected result length %d (want %d)", start, end, got, len(chunk))
		}
		for i, acc := range resp.Value {
			if acc != nil && acc.Data != nil {
				out[start+i] = acc.Data.GetBinary()
			}
		}
	}
	return out, nil
}

// ProgramAccountFilter is one memcmp filter for GetProgramAccounts: account
// data must equal Bytes at Offset. Filters AND together.
type ProgramAccountFilter struct {
	Offset uint64
	Bytes  []byte
}

// ProgramAccount is one account returned by GetProgramAccounts.
type ProgramAccount struct {
	Address solanago.PublicKey
	Data    []byte
}

// GetProgramAccountKeys lists the public keys of accounts owned by program that
// match every memcmp filter, using a zero-length dataSlice so the RPC node
// filters on-chain without serializing full account payloads over the wire.
func (c *RPCClient) GetProgramAccountKeys(ctx context.Context, program solanago.PublicKey, filters []ProgramAccountFilter) ([]solanago.PublicKey, error) {
	zero := uint64(0)
	opts := &rpc.GetProgramAccountsOpts{
		Commitment: rpc.CommitmentFinalized,
		Encoding:   solanago.EncodingBase64,
		DataSlice:  &rpc.DataSlice{Offset: &zero, Length: &zero},
	}
	for _, f := range filters {
		opts.Filters = append(opts.Filters, rpc.RPCFilter{
			Memcmp: &rpc.RPCFilterMemcmp{Offset: f.Offset, Bytes: solanago.Base58(f.Bytes)},
		})
	}
	resp, err := c.getProgramAccountsWithOpts(ctx, program, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to get program account keys for %s: %w", program.String(), err)
	}
	out := make([]solanago.PublicKey, 0, len(resp))
	for _, acc := range resp {
		out = append(out, acc.Pubkey)
	}
	return out, nil
}

// GetProgramAccounts lists the accounts owned by program that match every
// memcmp filter: a bulk point-in-time listing (no slot gating). It fetches
// matching pubkeys first with a zero-length dataSlice, then batch-fetches
// account data via chunked getMultipleAccounts calls.
func (c *RPCClient) GetProgramAccounts(ctx context.Context, program solanago.PublicKey, filters []ProgramAccountFilter) ([]ProgramAccount, error) {
	keys, err := c.GetProgramAccountKeys(ctx, program, filters)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return []ProgramAccount{}, nil
	}
	datas, err := c.GetMultipleAccounts(ctx, keys)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch program account data for %s: %w", program.String(), err)
	}
	out := make([]ProgramAccount, 0, len(keys))
	for i, key := range keys {
		if datas[i] == nil {
			// Account closed between finalized key listing and confirmed batch read.
			continue
		}
		out = append(out, ProgramAccount{Address: key, Data: datas[i]})
	}
	return out, nil
}

// GetTokenBalanceForMint returns the SPL token balance for a specific mint owned by a wallet.
// It derives the Associated Token Account (ATA) address and queries its balance.
// Returns 0 if the account doesn't exist or has no balance.
func (c *RPCClient) GetTokenBalanceForMint(ctx context.Context, owner solanago.PublicKey, mint solanago.PublicKey) (uint64, error) {
	ata, _, err := solanago.FindAssociatedTokenAddress(owner, mint)
	if err != nil {
		return 0, fmt.Errorf("failed to derive ATA for mint %s: %w", mint.String(), err)
	}

	resp, err := c.getTokenAccountBalance(ctx, ata)
	if err != nil {
		// Account might not exist (user has never held this token)
		if strings.Contains(err.Error(), "could not find account") ||
			strings.Contains(err.Error(), "Invalid param") {
			return 0, nil
		}
		return 0, fmt.Errorf("failed to get token balance: %w", err)
	}

	if resp.Value == nil {
		return 0, nil
	}

	balance, err := strconv.ParseUint(resp.Value.Amount, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("failed to parse token balance %q: %w", resp.Value.Amount, err)
	}
	return balance, nil
}
