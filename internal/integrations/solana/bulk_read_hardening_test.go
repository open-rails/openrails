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
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func testPubkey(i int) solanago.PublicKey {
	var pk solanago.PublicKey
	binary.LittleEndian.PutUint64(pk[:8], uint64(i+1))
	return pk
}

func testSignature(i int) solanago.Signature {
	var sig solanago.Signature
	binary.LittleEndian.PutUint64(sig[:8], uint64(i+1))
	return sig
}

func TestSignatureInfoPreservesMemo(t *testing.T) {
	id1 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440001")
	id2 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440002")
	memo1 := "[48] " + PurchaseMemo(id1)
	memo2 := "[5] hello; [48] " + PurchaseMemo(id2)
	memoForeign := "[11] random memo"
	sig1, sig2, sig3, sig4 := testSignature(1), testSignature(2), testSignature(3), testSignature(4)
	bt := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC).Unix()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "getEpochInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"absoluteSlot": 500, "blockHeight": 500, "epoch": 1, "slotIndex": 0, "slotsInEpoch": 432000},
			})
		case "getSignaturesForAddress":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": []any{
					map[string]any{"signature": sig1.String(), "slot": 104, "err": nil, "memo": memo1, "blockTime": bt},
					map[string]any{"signature": sig2.String(), "slot": 103, "err": nil, "memo": memo2, "blockTime": bt},
					map[string]any{"signature": sig3.String(), "slot": 102, "err": nil, "memo": memoForeign, "blockTime": bt},
					map[string]any{"signature": sig4.String(), "slot": 101, "err": nil, "memo": nil, "blockTime": bt},
				},
			})
		default:
			t.Fatalf("unexpected RPC method: %s", req.Method)
		}
	}))
	t.Cleanup(srv.Close)

	client := RPCClientFor(slog.Default(), RPCClientConfig{Network: "devnet", PublicURL: srv.URL, ReadOnly: true})
	addr := testPubkey(10).String()

	sigs, err := client.GetSignaturesForAddressPage(t.Context(), addr, "", 10)
	require.NoError(t, err)
	require.Len(t, sigs, 4)
	require.Equal(t, memo1, sigs[0].Memo)
	require.Equal(t, memo2, sigs[1].Memo)
	require.Equal(t, memoForeign, sigs[2].Memo)
	require.Empty(t, sigs[3].Memo)

	refSigs, _, err := client.ReferenceHistory(t.Context(), addr, ChainTerminal{LastValidBlockHeight: 400})
	require.NoError(t, err)
	require.Len(t, refSigs, 4)
	require.Equal(t, memo1, refSigs[0].Memo)
	require.Equal(t, memo2, refSigs[1].Memo)
	require.Equal(t, memoForeign, refSigs[2].Memo)
	require.Empty(t, refSigs[3].Memo)
}

func TestHasPurchaseMemoHint(t *testing.T) {
	id := uuid.MustParse("550e8400-e29b-41d4-a716-446655440000")
	valid := PurchaseMemo(id)

	cases := []struct {
		name string
		memo string
		want bool
	}{
		{name: "empty", memo: "", want: false},
		{name: "foreign", memo: "[12] random memo", want: false},
		{name: "solana rpc length-prefixed", memo: "[48] " + valid, want: true},
		{name: "raw openrails memo", memo: valid, want: true},
		{name: "multi-memo second entry", memo: "[7] Phantom; [48] " + valid, want: true},
		{name: "multi-memo first entry", memo: "[48] " + valid + "; [3] bye", want: true},
		{name: "invalid first valid second", memo: "[15] openrails:1:bad; [48] " + valid, want: true},
		{name: "whitespace padded", memo: "[50]  " + valid + " ", want: true},
		{name: "unicode space boundary", memo: "[50]\u00A0" + valid + "\u00A0", want: true},
		{name: "nil uuid rejected", memo: "[48] openrails:1:00000000-0000-0000-0000-000000000000", want: false},
		{name: "wrong version rejected", memo: "[48] openrails:2:" + id.String(), want: false},
		{name: "prefix glued to word rejected", memo: "[51] foo" + valid, want: false},
		{name: "suffix glued to uuid rejected", memo: "[53] " + valid + "extra", want: false},
		{name: "non-uuid suffix rejected", memo: "[24] openrails:1:not-a-uuid", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, HasPurchaseMemoHint(tc.memo))
		})
	}
}

func TestGetMultipleAccountsChunkingAndFallback(t *testing.T) {
	t.Run("chunks over 100 pubkeys preserving order and missing nils", func(t *testing.T) {
		const total = 235
		keys := make([]solanago.PublicKey, total)
		expected := make(map[string][]byte, total)
		for i := range total {
			keys[i] = testPubkey(1000 + i)
			if i%7 != 0 { // leave every 7th account missing (nil)
				expected[keys[i].String()] = []byte{byte(i), byte(i >> 8), 0xAB}
			}
		}

		var mu sync.Mutex
		var batchSizes []int

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     json.RawMessage   `json:"id"`
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			require.Equal(t, "getMultipleAccounts", req.Method)
			require.Len(t, req.Params, 2)

			var addrs []string
			require.NoError(t, json.Unmarshal(req.Params[0], &addrs))
			var opts struct {
				Commitment string `json:"commitment"`
				Encoding   string `json:"encoding"`
			}
			require.NoError(t, json.Unmarshal(req.Params[1], &opts))
			require.Equal(t, "confirmed", opts.Commitment)
			require.Equal(t, "base64", opts.Encoding)

			mu.Lock()
			batchSizes = append(batchSizes, len(addrs))
			mu.Unlock()

			vals := make([]any, len(addrs))
			for i, addr := range addrs {
				if data, ok := expected[addr]; ok {
					vals[i] = map[string]any{
						"data":       []string{base64.StdEncoding.EncodeToString(data), "base64"},
						"executable": false,
						"lamports":   1000,
						"owner":      solanago.SystemProgramID.String(),
						"rentEpoch":  0,
					}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"context": map[string]any{"slot": 1}, "value": vals},
			})
		}))
		t.Cleanup(srv.Close)

		client := RPCClientFor(slog.Default(), RPCClientConfig{Network: "devnet", PublicURL: srv.URL, ReadOnly: true})
		got, err := client.GetMultipleAccounts(t.Context(), keys)
		require.NoError(t, err)
		require.Equal(t, []int{100, 100, 35}, batchSizes)
		require.Len(t, got, total)
		for i, k := range keys {
			want, ok := expected[k.String()]
			if !ok {
				require.Nil(t, got[i], "index %d should be nil for missing account", i)
			} else {
				require.Equal(t, want, got[i], "index %d data mismatch", i)
			}
		}
	})

	t.Run("falls back to getAccountInfo on -32601 without cooling endpoint or retrying batch on later chunks", func(t *testing.T) {
		const count = 105 // 2 chunks (100 + 5)
		keys := make([]solanago.PublicKey, count)
		for i := range count {
			keys[i] = testPubkey(5000 + i)
		}
		want0 := []byte{1, 2, 3, 4}
		want104 := []byte{9, 8, 7, 6}
		var getMultipleCalls atomic.Int32
		var getAccountInfoCalls atomic.Int32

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
				getMultipleCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"error": map[string]any{"code": -32601, "message": "method not found"},
				})
			case "getAccountInfo":
				getAccountInfoCalls.Add(1)
				var addr string
				require.NoError(t, json.Unmarshal(req.Params[0], &addr))
				var val any
				switch addr {
				case keys[0].String():
					val = map[string]any{
						"data":       []string{base64.StdEncoding.EncodeToString(want0), "base64"},
						"executable": false,
						"lamports":   1000,
						"owner":      solanago.SystemProgramID.String(),
						"rentEpoch":  0,
					}
				case keys[104].String():
					val = map[string]any{
						"data":       []string{base64.StdEncoding.EncodeToString(want104), "base64"},
						"executable": false,
						"lamports":   1000,
						"owner":      solanago.SystemProgramID.String(),
						"rentEpoch":  0,
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{"context": map[string]any{"slot": 1}, "value": val},
				})
			default:
				t.Fatalf("unexpected RPC method: %s", req.Method)
			}
		}))
		t.Cleanup(srv.Close)

		fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID json.RawMessage `json:"id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]any{"code": -32601, "message": "method not found"},
			})
		}))
		t.Cleanup(fallback.Close)

		client := RPCClientFor(slog.Default(), RPCClientConfig{Network: "devnet", URL: srv.URL, PublicURL: fallback.URL, ReadOnly: true})
		got, err := client.GetMultipleAccounts(t.Context(), keys)
		require.NoError(t, err)
		require.Equal(t, int32(1), getMultipleCalls.Load(), "must only probe getMultipleAccounts on the first chunk once -32601 is seen")
		require.Equal(t, int32(count), getAccountInfoCalls.Load())
		require.Equal(t, []int{0, 1}, client.getActiveEndpoints(), "-32601 must not cool live endpoints")
		require.Equal(t, want0, got[0])
		require.Nil(t, got[1])
		require.Equal(t, want104, got[104])
	})
}

func TestGetProgramAccountsUsesDataSliceAndBatchesMultipleAccounts(t *testing.T) {
	const count = 150
	const closedIdx = 42
	keys := make([]solanago.PublicKey, count)
	payloads := make(map[string][]byte, count)
	for i := range count {
		keys[i] = testPubkey(2000 + i)
		if i != closedIdx {
			payloads[keys[i].String()] = []byte{0x02, byte(i), byte(i >> 8)}
		}
	}
	program := testPubkey(9999)

	var gpaCalls atomic.Int32
	var gmaBatches []int
	var mu sync.Mutex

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
			gpaCalls.Add(1)
			var opts struct {
				DataSlice *struct {
					Offset *uint64 `json:"offset"`
					Length *uint64 `json:"length"`
				} `json:"dataSlice"`
			}
			require.NoError(t, json.Unmarshal(req.Params[1], &opts))
			require.NotNil(t, opts.DataSlice, "getProgramAccounts must set dataSlice")
			require.NotNil(t, opts.DataSlice.Offset)
			require.NotNil(t, opts.DataSlice.Length)
			require.Equal(t, uint64(0), *opts.DataSlice.Offset)
			require.Equal(t, uint64(0), *opts.DataSlice.Length)

			res := make([]any, 0, count)
			for _, k := range keys {
				res = append(res, map[string]any{
					"pubkey": k.String(),
					"account": map[string]any{
						"data":       []string{"", "base64"},
						"executable": false,
						"lamports":   1000,
						"owner":      program.String(),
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
				data, ok := payloads[addr]
				if !ok {
					continue // closed between finalized key listing and confirmed batch read
				}
				vals[i] = map[string]any{
					"data":       []string{base64.StdEncoding.EncodeToString(data), "base64"},
					"executable": false,
					"lamports":   1000,
					"owner":      program.String(),
					"rentEpoch":  0,
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"context": map[string]any{"slot": 1}, "value": vals},
			})
		default:
			t.Fatalf("unexpected method: %s", req.Method)
		}
	}))
	t.Cleanup(srv.Close)

	client := RPCClientFor(slog.Default(), RPCClientConfig{Network: "devnet", PublicURL: srv.URL, ReadOnly: true})
	accounts, err := client.GetProgramAccounts(t.Context(), program, []ProgramAccountFilter{{Offset: 0, Bytes: []byte{2}}})
	require.NoError(t, err)
	require.Equal(t, int32(1), gpaCalls.Load())
	require.Equal(t, []int{100, 50}, gmaBatches)
	require.Len(t, accounts, count-1, "closed nil account must be skipped")
	for _, acc := range accounts {
		require.NotEqual(t, keys[closedIdx], acc.Address)
		require.Equal(t, payloads[acc.Address.String()], acc.Data)
	}
}

func TestBulk429BacksOffBulkWithoutCoolingLiveEndpoint(t *testing.T) {
	var primaryBulk429 atomic.Bool
	primaryBulk429.Store(true)
	var primaryHits atomic.Int32
	var fallbackHits atomic.Int32

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		if primaryBulk429.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":429,"message":"Too many requests"}}`))
			return
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": req.ID,
			"result": map[string]any{"context": map[string]any{"slot": 1}, "value": uint64(42)},
		})
	}))
	t.Cleanup(primary.Close)

	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": req.ID,
			"result": map[string]any{"context": map[string]any{"slot": 1}, "value": uint64(99)},
		})
	}))
	t.Cleanup(fallback.Close)

	client := RPCClientFor(slog.Default(), RPCClientConfig{
		Network:   "devnet",
		URL:       primary.URL,
		PublicURL: fallback.URL,
		ReadOnly:  true,
	})
	// Fast backoff timings for deterministic unit tests.
	client.bulk.spacing = 1 * time.Millisecond
	client.bulk.throttledSpacing = 2 * time.Millisecond
	client.bulk.backoffBase = 5 * time.Millisecond
	client.bulk.backoffMax = 20 * time.Millisecond

	addr := testPubkey(77)

	// 1. Bulk request hits 429 on primary for all 3 attempts: backs off bulk,
	// does NOT spill onto fallback, and does NOT put primary into live cooldown.
	start := time.Now()
	_, err := client.GetBalance(Bulk(t.Context()), addr)
	elapsed := time.Since(start)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrAllRPCEndpointsFailed)
	require.Equal(t, int32(bulkRateLimitAttempts), primaryHits.Load(), "bulk should retry primary with backoff")
	require.Equal(t, int32(0), fallbackHits.Load(), "bulk 429 must not spill onto public fallback")
	require.GreaterOrEqual(t, elapsed, 5*time.Millisecond, "bulk 429 must back off between retries")

	// Primary MUST NOT be in cooldown for live traffic!
	require.Equal(t, []int{0, 1}, client.getActiveEndpoints(), "bulk 429 must never put primary endpoint into live cooldown")

	// 2. Immediate live request goes straight to primary (not demoted to fallback).
	primaryBulk429.Store(false)
	bal, err := client.GetBalance(t.Context(), addr)
	require.NoError(t, err)
	require.Equal(t, uint64(42), bal, "live request must still use primary paid endpoint")
	require.Equal(t, int32(0), fallbackHits.Load(), "live request must not hit fallback")

	// 3. Bulk recovery: primary returns 429 on first 2 attempts, succeeds on 3rd.
	var bulkAttempt atomic.Int32
	primary2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := bulkAttempt.Add(1)
		if n <= 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":429,"message":"Too many requests"}}`))
			return
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": req.ID,
			"result": map[string]any{"context": map[string]any{"slot": 1}, "value": uint64(777)},
		})
	}))
	t.Cleanup(primary2.Close)

	client2 := RPCClientFor(slog.Default(), RPCClientConfig{
		Network:   "devnet",
		URL:       primary2.URL,
		PublicURL: fallback.URL,
		ReadOnly:  true,
	})
	client2.bulk.spacing = 1 * time.Millisecond
	client2.bulk.throttledSpacing = 2 * time.Millisecond
	client2.bulk.backoffBase = 5 * time.Millisecond
	client2.bulk.backoffMax = 20 * time.Millisecond

	bal, err = client2.GetBalance(Bulk(t.Context()), addr)
	require.NoError(t, err)
	require.Equal(t, uint64(777), bal)
	require.Equal(t, int32(3), bulkAttempt.Load())
	require.Equal(t, int32(0), fallbackHits.Load())
	require.Equal(t, []int{0, 1}, client2.getActiveEndpoints())
}

func TestPerCallRPCTimeoutAbortsHungEndpoint(t *testing.T) {
	release := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(release)
		hung.Close()
	})

	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": req.ID,
			"result": map[string]any{"context": map[string]any{"slot": 1}, "value": uint64(123)},
		})
	}))
	t.Cleanup(fast.Close)

	t.Run("per-call timeout aborts hung primary well before 5m and fails over", func(t *testing.T) {
		client := RPCClientFor(slog.Default(), RPCClientConfig{
			Network:   "devnet",
			URL:       hung.URL,
			PublicURL: fast.URL,
			ReadOnly:  true,
		})
		client.callTimeout = 100 * time.Millisecond

		start := time.Now()
		// Parent ctx has a 2-minute deadline (far longer than callTimeout).
		parentCtx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()

		bal, err := client.GetBalance(parentCtx, testPubkey(1))
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.Equal(t, uint64(123), bal)
		require.Less(t, elapsed, 2*time.Second, "hung endpoint must be aborted by per-call timeout, not 5m rpcHTTPTimeout")
	})

	t.Run("shorter parent context deadline is respected without cooling primary", func(t *testing.T) {
		client := RPCClientFor(slog.Default(), RPCClientConfig{
			Network:   "devnet",
			URL:       hung.URL + "/parent-ctx-test",
			PublicURL: fast.URL,
			ReadOnly:  true,
		})
		client.callTimeout = 10 * time.Second

		parentCtx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := client.GetBalance(parentCtx, testPubkey(2))
		elapsed := time.Since(start)
		require.Error(t, err)
		require.True(t, errors.Is(err, context.DeadlineExceeded))
		require.Less(t, elapsed, time.Second)
		require.Equal(t, []int{0, 1}, client.getActiveEndpoints(), "parent ctx expiry must not poison endpoint health")
	})
}

func TestBulkFallbackPanicDoesNotLeakPacerSlot(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"context": map[string]any{"slot": 1}, "value": uint64(1)}})
	}))
	t.Cleanup(srv.Close)

	client := RPCClientFor(slog.Default(), RPCClientConfig{Network: "devnet", PublicURL: srv.URL, ReadOnly: true})
	client.bulk.spacing = 1 * time.Millisecond

	// Trigger more panics than bulkMaxInFlight; if slots leaked, the (bulkMaxInFlight+1)th
	// call or subsequent GetBalance would deadlock forever.
	for range bulkMaxInFlight + 2 {
		require.Panics(t, func() {
			_ = client.withFallback(Bulk(t.Context()), "PanicTest", func(context.Context, *rpc.Client) error {
				panic("simulated rpc client panic")
			})
		})
	}
	require.Equal(t, 0, len(client.bulk.slots), "panicking bulk attempt must release its pacer slot")

	ctx, cancel := context.WithTimeout(Bulk(t.Context()), 2*time.Second)
	defer cancel()
	bal, err := client.GetBalance(ctx, testPubkey(88))
	require.NoError(t, err)
	require.Equal(t, uint64(1), bal)
}

func TestBulkPacerThrottleDecaysAndRespectsCanceledCtx(t *testing.T) {
	t.Run("time decay restores steady spacing", func(t *testing.T) {
		p := newBulkPacer()
		p.spacing = 1 * time.Millisecond
		p.throttledSpacing = 20 * time.Millisecond
		p.throttleDecay = 25 * time.Millisecond
		p.backoffBase = 1 * time.Millisecond
		p.backoffMax = 2 * time.Millisecond

		require.Equal(t, p.spacing, p.currentSpacing(time.Now()))
		_ = p.onRateLimit()
		require.Equal(t, p.throttledSpacing, p.currentSpacing(time.Now()))

		time.Sleep(35 * time.Millisecond)
		require.Equal(t, p.spacing, p.currentSpacing(time.Now()), "throttled spacing must decay after throttleDecay")
	})

	t.Run("consecutive successes decay throttle early", func(t *testing.T) {
		p := newBulkPacer()
		p.spacing = 1 * time.Millisecond
		p.throttledSpacing = 20 * time.Millisecond
		p.throttleDecay = 5 * time.Minute
		p.throttleSuccessReset = 3
		p.backoffBase = 1 * time.Millisecond
		p.backoffMax = 2 * time.Millisecond

		_ = p.onRateLimit()
		require.Equal(t, p.throttledSpacing, p.currentSpacing(time.Now()))
		p.onSuccess()
		p.onSuccess()
		require.Equal(t, p.throttledSpacing, p.currentSpacing(time.Now()))
		p.onSuccess()
		require.Equal(t, p.spacing, p.currentSpacing(time.Now()), "throttle must clear after throttleSuccessReset successes")
	})

	t.Run("pre-canceled context never grabs a pacer slot", func(t *testing.T) {
		p := newBulkPacer()
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		for range 10 {
			release, err := p.admit(canceled, nil)
			require.ErrorIs(t, err, context.Canceled)
			require.Nil(t, release)
			require.Equal(t, 0, len(p.slots))
		}
	})
}

func TestGetProgramAccountsUses60sCallTimeout(t *testing.T) {
	client := RPCClientFor(slog.Default(), RPCClientConfig{Network: "devnet", PublicURL: "http://127.0.0.1:1/timeout-check", ReadOnly: true})

	var normalRemaining, gpaRemaining time.Duration
	require.NoError(t, client.withFallback(t.Context(), "NormalOp", func(callCtx context.Context, _ *rpc.Client) error {
		d, ok := callCtx.Deadline()
		require.True(t, ok)
		normalRemaining = time.Until(d)
		return nil
	}))
	require.NoError(t, client.withFallbackTimeout(t.Context(), "GetProgramAccounts", programAccountsRPCCallTimeout, func(callCtx context.Context, _ *rpc.Client) error {
		d, ok := callCtx.Deadline()
		require.True(t, ok)
		gpaRemaining = time.Until(d)
		return nil
	}))

	require.InDelta(t, defaultRPCCallTimeout.Seconds(), normalRemaining.Seconds(), 2.0)
	require.InDelta(t, programAccountsRPCCallTimeout.Seconds(), gpaRemaining.Seconds(), 2.0)
	require.Greater(t, gpaRemaining, normalRemaining+30*time.Second)
}

func TestIsRateLimitErrorExtendedCodes(t *testing.T) {
	require.True(t, isRateLimitError(&jsonrpc.RPCError{Code: 429, Message: "busy"}))
	require.True(t, isRateLimitError(&jsonrpc.RPCError{Code: -32429, Message: "exceeded"}))
	require.True(t, isRateLimitError(&jsonrpc.HTTPError{Code: 429}))
	require.True(t, isRateLimitError(errors.New("RPC rate limit exceeded")))
	require.True(t, isRateLimitError(errors.New("Too Many Requests")))
	require.False(t, isRateLimitError(&jsonrpc.RPCError{Code: -32601, Message: "method not found"}))
}
