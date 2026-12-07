package solana

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
	"github.com/stretchr/testify/require"
)

func TestWithLiveFallbackDoesNotCoolOrFailoverOnNonRetryableErrors(t *testing.T) {
	jsonRPCCodes := []int{-32600, -32601, -32602, -32002, -32003, -32004}
	for _, code := range jsonRPCCodes {
		t.Run("rpc_code", func(t *testing.T) {
			var primaryHits, fallbackHits atomic.Int32
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				primaryHits.Add(1)
				var req struct {
					ID json.RawMessage `json:"id"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": code, "message": "simulation/client refusal"},
				})
			}))
			t.Cleanup(primary.Close)

			fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fallbackHits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(fallback.Close)

			client := RPCClientFor(slog.New(slog.DiscardHandler), RPCClientConfig{
				Network:   "devnet",
				URL:       primary.URL,
				PublicURL: fallback.URL,
				ReadOnly:  true,
			})

			err := client.withLiveFallback(t.Context(), "SendTransaction", defaultRPCCallTimeout, func(callCtx context.Context, c *rpc.Client) error {
				_, callErr := c.GetSlot(callCtx, rpc.CommitmentConfirmed)
				return callErr
			})

			require.Error(t, err)
			require.NotErrorIs(t, err, ErrAllRPCEndpointsFailed, "code %d must return application error, not ErrAllRPCEndpointsFailed", code)
			var rpcErr *jsonrpc.RPCError
			require.True(t, errors.As(err, &rpcErr))
			require.Equal(t, code, rpcErr.Code)
			require.Equal(t, int32(1), primaryHits.Load())
			require.Equal(t, int32(0), fallbackHits.Load(), "code %d must never fail over to public RPC", code)
			require.Equal(t, []int{0, 1}, client.getActiveEndpoints(), "code %d must not cool primary endpoint", code)
		})
	}

	httpStatuses := []int{http.StatusBadRequest, http.StatusUnprocessableEntity}
	for _, status := range httpStatuses {
		t.Run("http_"+http.StatusText(status), func(t *testing.T) {
			var primaryHits, fallbackHits atomic.Int32
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				primaryHits.Add(1)
				w.WriteHeader(status)
				_, _ = w.Write([]byte("invalid request"))
			}))
			t.Cleanup(primary.Close)

			fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fallbackHits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(fallback.Close)

			client := RPCClientFor(slog.New(slog.DiscardHandler), RPCClientConfig{
				Network:   "devnet",
				URL:       primary.URL,
				PublicURL: fallback.URL,
				ReadOnly:  true,
			})

			err := client.withLiveFallback(t.Context(), "SendTransaction", defaultRPCCallTimeout, func(callCtx context.Context, c *rpc.Client) error {
				_, callErr := c.GetSlot(callCtx, rpc.CommitmentConfirmed)
				return callErr
			})

			require.Error(t, err)
			require.NotErrorIs(t, err, ErrAllRPCEndpointsFailed)
			require.Equal(t, int32(1), primaryHits.Load())
			require.Equal(t, int32(0), fallbackHits.Load(), "HTTP %d must never fail over to public RPC", status)
			require.Equal(t, []int{0, 1}, client.getActiveEndpoints(), "HTTP %d must not cool primary endpoint", status)
		})
	}

	t.Run("HTTP 500 still cools primary and fails over to fallback", func(t *testing.T) {
		var primaryHits, fallbackHits atomic.Int32
		primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			primaryHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(primary.Close)

		fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fallbackHits.Add(1)
			var req struct {
				ID json.RawMessage `json:"id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": 42})
		}))
		t.Cleanup(fallback.Close)

		client := RPCClientFor(slog.New(slog.DiscardHandler), RPCClientConfig{
			Network:   "devnet",
			URL:       primary.URL,
			PublicURL: fallback.URL,
			ReadOnly:  true,
		})

		var slot uint64
		err := client.withLiveFallback(t.Context(), "GetSlot", defaultRPCCallTimeout, func(callCtx context.Context, c *rpc.Client) error {
			var callErr error
			slot, callErr = c.GetSlot(callCtx, rpc.CommitmentConfirmed)
			return callErr
		})

		require.NoError(t, err)
		require.Equal(t, uint64(42), slot)
		require.Equal(t, int32(1), primaryHits.Load())
		require.Equal(t, int32(1), fallbackHits.Load())
		require.Equal(t, []int{1}, client.getActiveEndpoints(), "HTTP 500 must cool primary endpoint")
	})
}
