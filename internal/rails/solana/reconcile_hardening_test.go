package solana

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/integrations/solana/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/solanafake"
)

func testKey(i int) solanago.PublicKey {
	var pk solanago.PublicKey
	binary.LittleEndian.PutUint64(pk[:8], uint64(i+1))
	return pk
}

func testSig(i int) solanago.Signature {
	var sig solanago.Signature
	binary.LittleEndian.PutUint64(sig[:8], uint64(i+1))
	return sig
}

func encodeTestSubscription(delegator, delegatee solanago.PublicKey, amount, periodHours uint64, periodStart, expiresAt int64) []byte {
	buf := make([]byte, subscriptions.SubscriptionAccountSize)
	buf[0] = subscriptions.SubscriptionAccountDiscriminator
	buf[1] = 1 // version
	buf[2] = 255
	off := 3
	off += copy(buf[off:], delegator[:])
	off += copy(buf[off:], delegatee[:])
	off += copy(buf[off:], delegator[:]) // payer
	binary.LittleEndian.PutUint64(buf[off:], 1)
	off += 8
	binary.LittleEndian.PutUint64(buf[off:], amount)
	off += 8
	binary.LittleEndian.PutUint64(buf[off:], periodHours)
	off += 8
	binary.LittleEndian.PutUint64(buf[off:], uint64(periodStart))
	off += 8
	binary.LittleEndian.PutUint64(buf[off:], 0) // pulled in period
	off += 8
	binary.LittleEndian.PutUint64(buf[off:], uint64(periodStart))
	off += 8
	binary.LittleEndian.PutUint64(buf[off:], uint64(expiresAt))
	return buf
}

func encodeTestPlan(owner, mint solanago.PublicKey, planID, amount, periodHours uint64) []byte {
	buf := make([]byte, subscriptions.PlanAccountSize)
	buf[0] = 1 // plan discriminator
	off := 1
	off += copy(buf[off:], owner[:])
	buf[off] = 255
	buf[off+1] = subscriptions.PlanStatusActive
	off += 2
	binary.LittleEndian.PutUint64(buf[off:], planID)
	off += 8
	off += copy(buf[off:], mint[:])
	binary.LittleEndian.PutUint64(buf[off:], amount)
	off += 8
	binary.LittleEndian.PutUint64(buf[off:], periodHours)
	off += 8
	binary.LittleEndian.PutUint64(buf[off:], 1_700_000_000)
	return buf
}

func encodeTestMemoTransferTx(t *testing.T, payer, recipient solanago.PublicKey, lamports uint64, memo string) (string, map[string]any) {
	t.Helper()
	ixs := []solanago.Instruction{
		system.NewTransferInstruction(lamports, payer, recipient).Build(),
	}
	if memo != "" {
		ixs = append(ixs, solanaint.NewMemoInstruction(memo))
	}
	tx, err := solanago.NewTransaction(ixs, solanago.Hash{}, solanago.TransactionPayer(payer))
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)

	keys := len(tx.Message.AccountKeys)
	pre := make([]uint64, keys)
	post := make([]uint64, keys)
	pre[0] = 10_000_000_000
	post[0] = pre[0] - lamports - 5000
	for i, k := range tx.Message.AccountKeys {
		if k.Equals(recipient) {
			post[i] = lamports
		}
	}
	meta := map[string]any{
		"err":               nil,
		"fee":               5000,
		"preBalances":       pre,
		"postBalances":      post,
		"preTokenBalances":  []any{},
		"postTokenBalances": []any{},
		"innerInstructions": []any{},
		"logMessages":       []any{},
		"loadedAddresses":   map[string]any{"writable": []any{}, "readonly": []any{}},
	}
	return base64.StdEncoding.EncodeToString(raw), meta
}

func TestFetcherBatchReadsSubscriptionAndPlanPDAs(t *testing.T) {
	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	plan1 := testKey(10)
	plan2 := testKey(11)
	owner := testKey(12)
	mint := testKey(13) // non-USDC mint so no mintDecimals RPC needed

	accounts := map[string][]byte{
		plan1.String(): encodeTestPlan(owner, mint, 1, 1_000_000, 720),
		plan2.String(): encodeTestPlan(owner, mint, 2, 2_000_000, 720),
	}

	const totalDue = 125
	refs := make([]SubscriptionRef, 0, totalDue+10)
	dueSet := make(map[string]struct{}, totalDue)
	for i := range totalDue {
		pda := testKey(100 + i)
		sub := testKey(500 + i)
		plan := plan1
		if i%2 == 1 {
			plan = plan2
		}
		refs = append(refs, SubscriptionRef{
			SubscriptionPDA:  pda.String(),
			PlanPDA:          plan.String(),
			SubscriberWallet: sub.String(),
		})
		dueSet[pda.String()] = struct{}{}
		if i != 124 { // leave last subscription closed on-chain
			accounts[pda.String()] = encodeTestSubscription(sub, plan, 1_000_000, 720, now.Add(-24*time.Hour).Unix(), 0)
		}
	}
	// Non-due refs should not be fetched.
	for i := range 10 {
		refs = append(refs, SubscriptionRef{
			SubscriptionPDA:  testKey(900 + i).String(),
			PlanPDA:          plan1.String(),
			SubscriberWallet: testKey(950 + i).String(),
		})
	}

	var getAccountInfoCalls atomic.Int32
	var mu sync.Mutex
	var gmaBatches []int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "getAccountInfo":
			getAccountInfoCalls.Add(1)
			t.Errorf("unexpected individual getAccountInfo call; PDAs must be batched with getMultipleAccounts")
			w.WriteHeader(http.StatusInternalServerError)
		case "getMultipleAccounts":
			var addrs []string
			require.NoError(t, json.Unmarshal(req.Params[0], &addrs))
			mu.Lock()
			gmaBatches = append(gmaBatches, len(addrs))
			mu.Unlock()
			vals := make([]any, len(addrs))
			for i, addr := range addrs {
				if data, ok := accounts[addr]; ok {
					vals[i] = map[string]any{
						"data":       []string{base64.StdEncoding.EncodeToString(data), "base64"},
						"executable": false,
						"lamports":   1000,
						"owner":      subscriptions.ProgramID.String(),
						"rentEpoch":  0,
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"context": map[string]any{"slot": 1}, "value": vals},
			})
		case "getSignaturesForAddress":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": []any{},
			})
		default:
			t.Fatalf("unexpected RPC method: %s", req.Method)
		}
	}))
	t.Cleanup(srv.Close)

	rpcClient := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: srv.URL, ReadOnly: true})
	fetcher := NewFetcher(slog.Default(), rpcClient, func(context.Context) ([]SubscriptionRef, error) { return refs, nil })
	fetcher.Due = func(context.Context, time.Time) (map[string]struct{}, error) { return dueSet, nil }

	snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{ObservedAt: now})
	require.NoError(t, err)
	require.Equal(t, int32(0), getAccountInfoCalls.Load(), "lane 1 must batch-read PDAs without per-account getAccountInfo")
	require.Equal(t, []int{100, 25, 2}, gmaBatches, "expected 100+25 sub PDA batches and 2 plan PDAs batch")
	require.Len(t, snap.Subscriptions, totalDue)
	require.Equal(t, reconcile.SubscriptionStatusActive, snap.Subscriptions[0].Status)
	require.Equal(t, reconcile.SubscriptionStatusCanceled, snap.Subscriptions[124].Status)
	require.True(t, snap.Coverage.TransactionsPaginatedComplete)
}

func TestEnumeratePlanSubscriptionsUsesDataSliceAndBatchesOnlyUnknowns(t *testing.T) {
	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	plan := testKey(20)
	owner := testKey(21)
	mint := testKey(22)

	const totalOnChain = 130
	const knownCount = 20
	allKeys := make([]solanago.PublicKey, totalOnChain)
	accounts := map[string][]byte{
		plan.String(): encodeTestPlan(owner, mint, 1, 500_000, 720),
	}
	knownRefs := make([]SubscriptionRef, 0, knownCount)
	for i := range totalOnChain {
		k := testKey(2000 + i)
		allKeys[i] = k
		subWallet := testKey(3000 + i)
		accounts[k.String()] = encodeTestSubscription(subWallet, plan, 500_000, 720, now.Add(-12*time.Hour).Unix(), 0)
		if i < knownCount {
			knownRefs = append(knownRefs, SubscriptionRef{
				SubscriptionPDA:  k.String(),
				PlanPDA:          plan.String(),
				SubscriberWallet: subWallet.String(),
			})
		}
	}

	var mu sync.Mutex
	var gmaBatches []int
	var sawDataSlice atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "getProgramAccounts":
			var opts struct {
				DataSlice *struct {
					Offset *uint64 `json:"offset"`
					Length *uint64 `json:"length"`
				} `json:"dataSlice"`
			}
			require.NoError(t, json.Unmarshal(req.Params[1], &opts))
			require.NotNil(t, opts.DataSlice)
			require.Equal(t, uint64(0), *opts.DataSlice.Offset)
			require.Equal(t, uint64(0), *opts.DataSlice.Length)
			sawDataSlice.Store(true)

			res := make([]any, 0, len(allKeys))
			for _, k := range allKeys {
				res = append(res, map[string]any{
					"pubkey": k.String(),
					"account": map[string]any{
						"data":       []string{"", "base64"},
						"executable": false,
						"lamports":   1000,
						"owner":      subscriptions.ProgramID.String(),
						"rentEpoch":  0,
					},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
		case "getMultipleAccounts":
			var addrs []string
			require.NoError(t, json.Unmarshal(req.Params[0], &addrs))
			mu.Lock()
			gmaBatches = append(gmaBatches, len(addrs))
			mu.Unlock()
			vals := make([]any, len(addrs))
			for i, addr := range addrs {
				if data, ok := accounts[addr]; ok {
					vals[i] = map[string]any{
						"data":       []string{base64.StdEncoding.EncodeToString(data), "base64"},
						"executable": false,
						"lamports":   1000,
						"owner":      subscriptions.ProgramID.String(),
						"rentEpoch":  0,
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"context": map[string]any{"slot": 1}, "value": vals},
			})
		default:
			t.Fatalf("unexpected RPC method: %s", req.Method)
		}
	}))
	t.Cleanup(srv.Close)

	rpcClient := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: srv.URL, ReadOnly: true})
	fetcher := NewFetcher(slog.Default(), rpcClient, func(context.Context) ([]SubscriptionRef, error) { return knownRefs, nil })
	// Empty dueSet so lane 1 does zero reads while still registering knownRefs in `known`.
	fetcher.Due = func(context.Context, time.Time) (map[string]struct{}, error) { return map[string]struct{}{}, nil }
	fetcher.Plans = func(context.Context) ([]string, error) { return []string{plan.String()}, nil }

	snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{ObservedAt: now})
	require.NoError(t, err)
	require.True(t, sawDataSlice.Load(), "enumeratePlanSubscriptions must request dataSlice {0, 0}")
	// Plan prefetch (1) + 110 unknown subscriptions chunked as 100 + 10.
	require.Equal(t, []int{1, 100, 10}, gmaBatches)
	require.Len(t, snap.Subscriptions, totalOnChain-knownCount)
}

func TestScanMerchantWalletMemoPrefilterSkipsNonOpenRailsTxs(t *testing.T) {
	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-2 * time.Hour)
	wallet := testKey(400)
	payer := testKey(401)

	id1 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440011")
	id2 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440012")
	id3 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440013")

	sig1, sig2, sig3 := testSig(1), testSig(2), testSig(3)
	raw1, meta1 := encodeTestMemoTransferTx(t, payer, wallet, 1_000_000, solanaint.PurchaseMemo(id1))
	raw2, meta2 := encodeTestMemoTransferTx(t, payer, wallet, 2_000_000, solanaint.PurchaseMemo(id2))
	raw3, meta3 := encodeTestMemoTransferTx(t, payer, wallet, 3_000_000, solanaint.PurchaseMemo(id3))

	type txEntry struct {
		raw  string
		meta map[string]any
		bt   int64
	}
	txBySig := map[string]txEntry{
		sig1.String(): {raw: raw1, meta: meta1, bt: now.Add(-10 * time.Minute).Unix()},
		sig2.String(): {raw: raw2, meta: meta2, bt: now.Add(-20 * time.Minute).Unix()},
		sig3.String(): {raw: raw3, meta: meta3, bt: now.Add(-30 * time.Minute).Unix()},
	}

	// Build 53 signatures: 30 null-memo, 20 foreign-memo, 3 valid OpenRails memos
	// (testing Solana RPC "[48] openrails:1:...", multi-memo, and raw formats).
	var sigEntries []map[string]any
	bt := now.Add(-5 * time.Minute).Unix()
	for i := range 30 {
		sigEntries = append(sigEntries, map[string]any{
			"signature": testSig(100 + i).String(), "slot": 1000 - i, "err": nil, "memo": nil, "blockTime": bt,
		})
	}
	sigEntries = append(sigEntries, map[string]any{
		"signature": sig1.String(), "slot": 900, "err": nil, "memo": "[48] " + solanaint.PurchaseMemo(id1), "blockTime": txBySig[sig1.String()].bt,
	})
	for i := range 20 {
		sigEntries = append(sigEntries, map[string]any{
			"signature": testSig(200 + i).String(), "slot": 800 - i, "err": nil, "memo": "[12] foreign memo", "blockTime": bt,
		})
	}
	sigEntries = append(sigEntries, map[string]any{
		"signature": sig2.String(), "slot": 700, "err": nil, "memo": "[7] Phantom; [48] " + solanaint.PurchaseMemo(id2), "blockTime": txBySig[sig2.String()].bt,
	})
	sigEntries = append(sigEntries, map[string]any{
		"signature": sig3.String(), "slot": 600, "err": nil, "memo": solanaint.PurchaseMemo(id3), "blockTime": txBySig[sig3.String()].bt,
	})

	var mu sync.Mutex
	var fetchedTxs []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "getSignaturesForAddress":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": sigEntries})
		case "getTransaction":
			var sig string
			require.NoError(t, json.Unmarshal(req.Params[0], &sig))
			mu.Lock()
			fetchedTxs = append(fetchedTxs, sig)
			mu.Unlock()
			entry, ok := txBySig[sig]
			if !ok {
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": nil})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"slot":        900,
					"blockTime":   entry.bt,
					"transaction": []string{entry.raw, "base64"},
					"meta":        entry.meta,
					"version":     "legacy",
				},
			})
		default:
			t.Fatalf("unexpected RPC method: %s", req.Method)
		}
	}))
	t.Cleanup(srv.Close)

	rpcClient := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: srv.URL, ReadOnly: true})
	fetcher := NewFetcher(slog.Default(), rpcClient, func(context.Context) ([]SubscriptionRef, error) { return nil, nil })
	fetcher.MerchantWallet = wallet.String()

	snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: now, ObservedAt: now})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{sig1.String(), sig2.String(), sig3.String()}, fetchedTxs,
		"GetTransaction must ONLY be called for signatures with a valid openrails memo")
	require.Len(t, snap.Transactions, 3)
	require.True(t, snap.Coverage.TransactionsPaginatedComplete)
}

func TestScanMerchantWalletPaginatesPast1000AndFlagsCaps(t *testing.T) {
	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-6 * time.Hour)
	wallet := testKey(500)
	payer := testKey(501)

	idEarly := uuid.MustParse("550e8400-e29b-41d4-a716-446655440021")
	idLate := uuid.MustParse("550e8400-e29b-41d4-a716-446655440022")
	rawEarly, metaEarly := encodeTestMemoTransferTx(t, payer, wallet, 1_000_000, solanaint.PurchaseMemo(idEarly))
	rawLate, metaLate := encodeTestMemoTransferTx(t, payer, wallet, 2_000_000, solanaint.PurchaseMemo(idLate))

	// Build 1,505 signatures:
	// - 1,500 in-window signatures (with valid memos at index 10 and index 1450,
	//   proving we paginate past the old 1,000 cap!)
	// - 5 older-than-Since signatures at the tail to cleanly end the window.
	allSigs := make([]map[string]any, 0, 1505)
	txs := map[string]struct {
		raw  string
		meta map[string]any
		bt   int64
	}{}
	for i := range 1505 {
		sig := testSig(10_000 + i).String()
		bt := now.Add(-time.Duration(i+1) * time.Second).Unix()
		if i >= 1500 {
			bt = since.Add(-time.Duration(i-1499) * time.Minute).Unix()
		}
		var memo any
		switch i {
		case 10:
			memo = "[48] " + solanaint.PurchaseMemo(idEarly)
			txs[sig] = struct {
				raw  string
				meta map[string]any
				bt   int64
			}{raw: rawEarly, meta: metaEarly, bt: bt}
		case 1450:
			memo = "[48] " + solanaint.PurchaseMemo(idLate)
			txs[sig] = struct {
				raw  string
				meta map[string]any
				bt   int64
			}{raw: rawLate, meta: metaLate, bt: bt}
		}
		allSigs = append(allSigs, map[string]any{
			"signature": sig, "slot": 100_000 - i, "err": nil, "memo": memo, "blockTime": bt,
		})
	}

	var sigPageCalls atomic.Int32
	var getTxCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "getSignaturesForAddress":
			sigPageCalls.Add(1)
			var opts struct {
				Before string `json:"before"`
				Limit  int    `json:"limit"`
			}
			if len(req.Params) > 1 {
				_ = json.Unmarshal(req.Params[1], &opts)
			}
			start := 0
			if opts.Before != "" {
				for idx, s := range allSigs {
					if s["signature"] == opts.Before {
						start = idx + 1
						break
					}
				}
			}
			end := min(start+opts.Limit, len(allSigs))
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": allSigs[start:end]})
		case "getTransaction":
			getTxCalls.Add(1)
			var sig string
			require.NoError(t, json.Unmarshal(req.Params[0], &sig))
			entry := txs[sig]
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"slot":        99_000,
					"blockTime":   entry.bt,
					"transaction": []string{entry.raw, "base64"},
					"meta":        entry.meta,
					"version":     "legacy",
				},
			})
		default:
			t.Fatalf("unexpected RPC method: %s", req.Method)
		}
	}))
	t.Cleanup(srv.Close)

	rpcClient := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: srv.URL, ReadOnly: true})

	t.Run("walks 1500+ signatures in 2 pages with only 2 GetTransaction calls", func(t *testing.T) {
		sigPageCalls.Store(0)
		getTxCalls.Store(0)
		fetcher := NewFetcher(slog.Default(), rpcClient, func(context.Context) ([]SubscriptionRef, error) { return nil, nil })
		fetcher.MerchantWallet = wallet.String()

		snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: now, ObservedAt: now})
		require.NoError(t, err)
		require.Equal(t, int32(2), sigPageCalls.Load())
		require.Equal(t, int32(2), getTxCalls.Load())
		require.Len(t, snap.Transactions, 2, "must discover both index-10 and index-1450 transactions")
		require.True(t, snap.Coverage.TransactionsPaginatedComplete)
	})

	t.Run("hitting WalletScanTxCap bounds GetTransaction and marks snapshot incomplete", func(t *testing.T) {
		getTxCalls.Store(0)
		fetcher := NewFetcher(slog.Default(), rpcClient, func(context.Context) ([]SubscriptionRef, error) { return nil, nil })
		fetcher.MerchantWallet = wallet.String()
		fetcher.WalletScanTxCap = 1

		snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: now, ObservedAt: now})
		require.NoError(t, err)
		require.Equal(t, int32(1), getTxCalls.Load())
		require.Len(t, snap.Transactions, 1)
		require.False(t, snap.Coverage.TransactionsPaginatedComplete, "hitting WalletScanTxCap must mark snapshot incomplete")
	})

	t.Run("hitting WalletScanCap marks snapshot incomplete", func(t *testing.T) {
		fetcher := NewFetcher(slog.Default(), rpcClient, func(context.Context) ([]SubscriptionRef, error) { return nil, nil })
		fetcher.MerchantWallet = wallet.String()
		fetcher.WalletScanPageSize = 500
		fetcher.WalletScanCap = 1000

		snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: now, ObservedAt: now})
		require.NoError(t, err)
		require.False(t, snap.Coverage.TransactionsPaginatedComplete, "hitting WalletScanCap before Since must mark snapshot incomplete")
	})
}

func TestFetchSignaturesPaginatesPast50UntilSinceAndFlagsTruncation(t *testing.T) {
	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-3 * time.Hour)
	subPDA := testKey(600)
	planPDA := testKey(601)
	owner := testKey(602)
	mint := testKey(603)

	subBytes := encodeTestSubscription(testKey(604), planPDA, 1_000_000, 720, now.Add(-24*time.Hour).Unix(), 0)
	planBytes := encodeTestPlan(owner, mint, 1, 1_000_000, 720)

	// 120 total signatures on the PDA: first 75 are in-window (>= Since),
	// remaining 45 are strictly before Since.
	const inWindow = 75
	const totalSigs = 120
	allSigs := make([]map[string]any, 0, totalSigs)
	for i := range totalSigs {
		bt := now.Add(-time.Duration(i+1) * time.Minute).Unix()
		if i >= inWindow {
			bt = since.Add(-time.Duration(i-inWindow+1) * time.Minute).Unix()
		}
		allSigs = append(allSigs, map[string]any{
			"signature": testSig(50_000 + i).String(), "slot": 50_000 - i, "err": nil, "memo": nil, "blockTime": bt,
		})
	}

	var mu sync.Mutex
	var cursors []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "getMultipleAccounts":
			var addrs []string
			require.NoError(t, json.Unmarshal(req.Params[0], &addrs))
			vals := make([]any, len(addrs))
			for i, addr := range addrs {
				switch addr {
				case subPDA.String():
					vals[i] = map[string]any{"data": []string{base64.StdEncoding.EncodeToString(subBytes), "base64"}, "owner": subscriptions.ProgramID.String()}
				case planPDA.String():
					vals[i] = map[string]any{"data": []string{base64.StdEncoding.EncodeToString(planBytes), "base64"}, "owner": subscriptions.ProgramID.String()}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"context": map[string]any{"slot": 1}, "value": vals},
			})
		case "getSignaturesForAddress":
			var opts struct {
				Before string `json:"before"`
				Limit  int    `json:"limit"`
			}
			if len(req.Params) > 1 {
				_ = json.Unmarshal(req.Params[1], &opts)
			}
			mu.Lock()
			cursors = append(cursors, opts.Before)
			mu.Unlock()
			start := 0
			if opts.Before != "" {
				for idx, s := range allSigs {
					if s["signature"] == opts.Before {
						start = idx + 1
						break
					}
				}
			}
			end := min(start+opts.Limit, len(allSigs))
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": allSigs[start:end]})
		case "getTransaction":
			// Return nil so fetchSignatures exercises its fast signature-only fallback without needing 75 full txs.
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": nil})
		default:
			t.Fatalf("unexpected RPC method: %s", req.Method)
		}
	}))
	t.Cleanup(srv.Close)

	rpcClient := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: srv.URL, ReadOnly: true})
	source := func(context.Context) ([]SubscriptionRef, error) {
		return []SubscriptionRef{{SubscriptionPDA: subPDA.String(), PlanPDA: planPDA.String(), SubscriberWallet: testKey(604).String()}}, nil
	}

	t.Run("paginates past 50 signatures until BlockTime < Since", func(t *testing.T) {
		mu.Lock()
		cursors = nil
		mu.Unlock()

		fetcher := NewFetcher(slog.Default(), rpcClient, source)
		fetcher.SignatureLimit = 30

		snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: now, ObservedAt: now})
		require.NoError(t, err)
		require.Len(t, snap.Transactions, inWindow, "must paginate past 50 and return all 75 in-window signatures")
		require.True(t, snap.Coverage.TransactionsPaginatedComplete)
		require.Len(t, cursors, 3, "expected 3 pages of 30 to reach index 75")
		require.Empty(t, cursors[0])
		require.Equal(t, allSigs[29]["signature"], cursors[1])
		require.Equal(t, allSigs[59]["signature"], cursors[2])
	})

	t.Run("flags truncation when SignatureCap is reached before Since", func(t *testing.T) {
		fetcher := NewFetcher(slog.Default(), rpcClient, source)
		fetcher.SignatureLimit = 25
		fetcher.SignatureCap = 60

		snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: now, ObservedAt: now})
		require.NoError(t, err)
		require.Len(t, snap.Transactions, 60)
		require.False(t, snap.Coverage.TransactionsPaginatedComplete, "hitting SignatureCap before Since must mark snapshot incomplete")
	})
}

func TestScanMerchantWalletDoesNotSwallowMemoMatchedErrors(t *testing.T) {
	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-1 * time.Hour)
	wallet := testKey(700)
	payer := testKey(701)
	id := uuid.MustParse("550e8400-e29b-41d4-a716-446655440099")
	sig := testSig(7001)
	rawTx, metaTx := encodeTestMemoTransferTx(t, payer, wallet, 5_000_000, solanaint.PurchaseMemo(id))
	bt := now.Add(-10 * time.Minute).Unix()

	sigEntries := []map[string]any{
		{"signature": sig.String(), "slot": 100, "err": nil, "memo": "[48] " + solanaint.PurchaseMemo(id), "blockTime": bt},
	}

	t.Run("transient GetTransaction RPC error fails fetch instead of producing complete snapshot", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "getSignaturesForAddress":
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": sigEntries})
			case "getTransaction":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`internal server error`))
			default:
				t.Fatalf("unexpected RPC method: %s", req.Method)
			}
		}))
		t.Cleanup(srv.Close)

		rpcClient := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: srv.URL, ReadOnly: true})
		fetcher := NewFetcher(slog.Default(), rpcClient, func(context.Context) ([]SubscriptionRef, error) { return nil, nil })
		fetcher.MerchantWallet = wallet.String()

		snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: now, ObservedAt: now})
		require.Error(t, err, "transient GetTransaction failure on a memo-matched OpenRails payment must fail the fetch")
		require.Nil(t, snap)
	})

	t.Run("Resolve DB error fails fetch instead of dropping memo-matched payment", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "getSignaturesForAddress":
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": sigEntries})
			case "getTransaction":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{
						"slot":        100,
						"blockTime":   bt,
						"transaction": []string{rawTx, "base64"},
						"meta":        metaTx,
						"version":     "legacy",
					},
				})
			default:
				t.Fatalf("unexpected RPC method: %s", req.Method)
			}
		}))
		t.Cleanup(srv.Close)

		dbErr := errors.New("connection reset by peer")
		rpcClient := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: srv.URL, ReadOnly: true})
		fetcher := NewFetcher(slog.Default(), rpcClient, func(context.Context) ([]SubscriptionRef, error) { return nil, nil })
		fetcher.MerchantWallet = wallet.String()
		fetcher.Resolve = func(context.Context, uuid.UUID) (*LocalRecord, error) { return nil, dbErr }

		snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: now, ObservedAt: now})
		require.ErrorIs(t, err, dbErr)
		require.Nil(t, snap)
	})

	t.Run("not-found GetTransaction on memo-matched payment fails fetch", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "getSignaturesForAddress":
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": sigEntries})
			case "getTransaction":
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": nil})
			default:
				t.Fatalf("unexpected RPC method: %s", req.Method)
			}
		}))
		t.Cleanup(srv.Close)

		rpcClient := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: srv.URL, ReadOnly: true})
		fetcher := NewFetcher(slog.Default(), rpcClient, func(context.Context) ([]SubscriptionRef, error) { return nil, nil })
		fetcher.MerchantWallet = wallet.String()

		snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: now, ObservedAt: now})
		require.Error(t, err, "lagging RPC returning null for memo-matched tx must fail fetch, not silently drop payment")
		require.Nil(t, snap)
	})

	t.Run("unparseable transaction payload marks snapshot incomplete", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "getSignaturesForAddress":
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": sigEntries})
			case "getTransaction":
				// Non-null RPC response with corrupt/unparseable base64 transaction bytes.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{
						"slot":        100,
						"blockTime":   bt,
						"transaction": []string{base64.StdEncoding.EncodeToString([]byte{0xFF, 0xFF}), "base64"},
						"meta":        nil,
						"version":     "legacy",
					},
				})
			default:
				t.Fatalf("unexpected RPC method: %s", req.Method)
			}
		}))
		t.Cleanup(srv.Close)

		rpcClient := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: srv.URL, ReadOnly: true})
		fetcher := NewFetcher(slog.Default(), rpcClient, func(context.Context) ([]SubscriptionRef, error) { return nil, nil })
		fetcher.MerchantWallet = wallet.String()

		snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: now, ObservedAt: now})
		require.NoError(t, err)
		require.False(t, snap.Coverage.TransactionsPaginatedComplete, "skipping an unparseable memo-matched tx must mark snapshot incomplete")
	})
}

func TestScanMerchantWalletDiscoversPaymentsAgainstSolanaFake(t *testing.T) {
	node := solanafake.New()
	t.Cleanup(node.Close)

	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-1 * time.Hour)
	wallet := testKey(800)
	payer := testKey(801)
	localID := uuid.MustParse("550e8400-e29b-41d4-a716-446655440077")

	// Land an OpenRails memo-stamped payment, an un-memo'd transfer, and a foreign-memo transfer.
	openRailsSig, err := node.Pay(solanafake.Transfer{
		Payer:     payer,
		Recipient: wallet.String(),
		Amount:    2_000_000,
		Reference: testKey(810).String(),
		Also:      []string{wallet.String()},
		Memo:      solanaint.PurchaseMemo(localID),
		BlockTime: now.Add(-15 * time.Minute),
	})
	require.NoError(t, err)

	_, err = node.Pay(solanafake.Transfer{
		Payer:     payer,
		Recipient: wallet.String(),
		Amount:    1_000_000,
		Reference: testKey(811).String(),
		Also:      []string{wallet.String()},
		BlockTime: now.Add(-10 * time.Minute),
	})
	require.NoError(t, err)

	_, err = node.Pay(solanafake.Transfer{
		Payer:     payer,
		Recipient: wallet.String(),
		Amount:    1_500_000,
		Reference: testKey(812).String(),
		Also:      []string{wallet.String()},
		Memo:      "foreign payment memo",
		BlockTime: now.Add(-5 * time.Minute),
	})
	require.NoError(t, err)

	rpcClient := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: node.URL(), ReadOnly: true})
	fetcher := NewFetcher(slog.Default(), rpcClient, func(context.Context) ([]SubscriptionRef, error) { return nil, nil })
	fetcher.MerchantWallet = wallet.String()

	snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: now, ObservedAt: now})
	require.NoError(t, err)
	require.Len(t, snap.Transactions, 1)
	require.Equal(t, openRailsSig, snap.Transactions[0].TransactionID)
	require.True(t, snap.Coverage.TransactionsPaginatedComplete)
}

func TestStalledPaginationCursorReturnsError(t *testing.T) {
	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-2 * time.Hour)
	stuckSig := testSig(9001).String()
	bt := now.Add(-5 * time.Minute).Unix()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "getMultipleAccounts":
			var addrs []string
			require.NoError(t, json.Unmarshal(req.Params[0], &addrs))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"context": map[string]any{"slot": 1}, "value": make([]any, len(addrs))},
			})
		case "getSignaturesForAddress":
			// Broken node ignores `before` and repeats the exact same page forever.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": []any{
					map[string]any{"signature": testSig(9000).String(), "slot": 100, "err": nil, "memo": nil, "blockTime": bt},
					map[string]any{"signature": stuckSig, "slot": 99, "err": nil, "memo": nil, "blockTime": bt},
				},
			})
		default:
			t.Fatalf("unexpected RPC method: %s", req.Method)
		}
	}))
	t.Cleanup(srv.Close)

	rpcClient := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: srv.URL, ReadOnly: true})

	t.Run("fetchSignatures detects stalled cursor", func(t *testing.T) {
		fetcher := NewFetcher(slog.Default(), rpcClient, func(context.Context) ([]SubscriptionRef, error) {
			return []SubscriptionRef{{SubscriptionPDA: testKey(901).String(), PlanPDA: testKey(902).String()}}, nil
		})
		fetcher.SignatureLimit = 2
		_, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: now, ObservedAt: now})
		require.Error(t, err)
		require.Contains(t, err.Error(), "stalled")
	})

	t.Run("scanMerchantWallet detects stalled cursor", func(t *testing.T) {
		fetcher := NewFetcher(slog.Default(), rpcClient, func(context.Context) ([]SubscriptionRef, error) { return nil, nil })
		fetcher.MerchantWallet = testKey(903).String()
		fetcher.WalletScanPageSize = 2
		_, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{Since: since, Until: now, ObservedAt: now})
		require.Error(t, err)
		require.Contains(t, err.Error(), "stalled")
	})
}

func TestPrefetchPlansPropagatesContextCancellation(t *testing.T) {
	rpcClient := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: "http://127.0.0.1:1/prefetch-cancel", ReadOnly: true})
	fetcher := NewFetcher(slog.Default(), rpcClient, func(context.Context) ([]SubscriptionRef, error) { return nil, nil })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := fetcher.prefetchPlans(ctx, []string{testKey(950).String()}, map[string]*subscriptions.PlanAccount{})
	require.ErrorIs(t, err, context.Canceled)
}
