package solana

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"

	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

// RPCEndpoint is one RPC endpoint of a chain.
type RPCEndpoint struct {
	Name string
	// URL is the endpoint's origin, safe to log: the path and query, where
	// providers put their keys, ride the transport only.
	URL      string
	Priority int

	target *url.URL
}

// RPCClient is a Solana PSP's RPC chain: its endpoints in priority order,
// with automatic failover between them.
type RPCClient struct {
	*rpcChain
	// readOnly blocks SendTransaction/SendTransactionSkipPreflight (the only
	// chain mutations) with ErrProviderReadOnly; reads always pass.
	readOnly bool
	// callTimeout overrides defaultRPCCallTimeout per single RPC call when > 0
	// (primarily for tests).
	callTimeout time.Duration
	Log         *slog.Logger
}

// rpcChain is one chain's endpoints, their connections and cooldowns. These
// are facts about the endpoints, not about one caller: the process builds each
// chain once and every client of it shares them.
type rpcChain struct {
	endpoints  []RPCEndpoint
	clients    []*rpc.Client
	network    string
	mu         sync.RWMutex
	failures   map[int]time.Time // endpoint index -> next retry time (live traffic only)
	liveActive atomic.Int32
	bulk       *bulkPacer
}

// chainKey names a chain: its network, the PSP's endpoint and the public one.
type chainKey struct{ network, url, public string }

var chains = struct {
	sync.Mutex
	m map[chainKey]*rpcChain
}{m: map[chainKey]*rpcChain{}}

// RPCClientConfig is a Solana PSP's RPC chain.
type RPCClientConfig struct {
	// Network is the PSP's environment: mainnet, devnet or testnet.
	Network string
	// URL is the PSP's own endpoint (secrets.rpc_url), tried first; the
	// network's public endpoint is its fallback.
	URL string
	// PublicURL replaces the network's public endpoint: a loopback fake node
	// (Deps.ProviderEndpoints).
	PublicURL string
	// ReadOnly blocks transaction submission at the wire (readonly write posture).
	ReadOnly bool
}

// PublicEndpoint is the free public RPC endpoint of network.
func PublicEndpoint(network string) string {
	switch network {
	case "devnet":
		return "https://api.devnet.solana.com"
	case "testnet":
		return "https://api.testnet.solana.com"
	default:
		return "https://api.mainnet-beta.solana.com"
	}
}

// RPCClientFor is the client of the chain cfg declares. The chain is built on
// first use and shared by the process, so its calls reuse one transport per
// endpoint and see its cooldowns; a rotated rpc_url names a new chain.
func RPCClientFor(logger *slog.Logger, cfg RPCClientConfig) *RPCClient {
	key := chainKey{network: strings.ToLower(strings.TrimSpace(cfg.Network)), url: strings.TrimSpace(cfg.URL), public: strings.TrimSpace(cfg.PublicURL)}
	if key.network == "" {
		key.network = "mainnet"
	}
	if key.public == "" {
		key.public = PublicEndpoint(key.network)
	}
	chains.Lock()
	chain := chains.m[key]
	if chain == nil {
		chain = newRPCChain(key)
		chains.m[key] = chain
		names := make([]string, len(chain.endpoints))
		for i, ep := range chain.endpoints {
			names[i] = ep.Name
		}
		logger.Debug("Solana RPC chain", "chain", strings.Join(names, " → "), "network", key.network)
	}
	chains.Unlock()
	return &RPCClient{rpcChain: chain, readOnly: cfg.ReadOnly, Log: logger}
}

// rpcEndpointPolicy enforces public-address SSRF protection on Solana RPC
// endpoints. Non-live networks (devnet, testnet) and deployment-injected
// custom public endpoints (e.g. local fake nodes in tests) allow loopback,
// while still blocking private, link-local, and metadata addresses.
func rpcEndpointPolicy(network string, customPublic bool) httpx.Policy {
	if customPublic || network == "devnet" || network == "testnet" {
		return httpx.Policy{Allow: func(ip net.IP) bool { return ip.IsLoopback() }}
	}
	return httpx.Policy{}
}

func newRPCChain(key chainKey) *rpcChain {
	var endpoints []RPCEndpoint
	var policies []httpx.Policy
	if key.url != "" {
		endpoints = append(endpoints, newSecretEndpoint("rpc_url", key.url, len(endpoints)))
		policies = append(policies, rpcEndpointPolicy(key.network, false))
	}
	endpoints = append(endpoints, newSecretEndpoint("Solana "+key.network+" public", key.public, len(endpoints)))
	policies = append(policies, rpcEndpointPolicy(key.network, key.public != PublicEndpoint(key.network)))
	clients := make([]*rpc.Client, len(endpoints))
	for i, ep := range endpoints {
		clients[i] = newEndpointClient(ep, policies[i])
	}
	return &rpcChain{
		endpoints: endpoints,
		clients:   clients,
		network:   key.network,
		failures:  make(map[int]time.Time),
		bulk:      newBulkPacerForKey(bulkBackoffKey(key)),
	}
}

// failureCooldown is how long we wait before retrying a failed endpoint.
const failureCooldown = 30 * time.Second

// rateLimitCooldown is how long we wait before retrying an endpoint that returned 429.
const rateLimitCooldown = 2 * time.Minute

// getActiveEndpoints returns endpoints that aren't in cooldown, preserving priority order.
func (c *RPCClient) getActiveEndpoints() []int {
	c.mu.RLock()
	defer c.mu.RUnlock()

	now := time.Now()
	active := make([]int, 0, len(c.endpoints))

	for i := range c.endpoints {
		if retryAt, failed := c.failures[i]; failed {
			if now.Before(retryAt) {
				continue // Still in cooldown
			}
		}
		active = append(active, i)
	}

	// If all endpoints are in cooldown, return all of them (we have to try something)
	if len(active) == 0 {
		for i := range c.endpoints {
			active = append(active, i)
		}
	}

	return active
}

func (c *RPCClient) log() *slog.Logger {
	if c != nil && c.Log != nil {
		return c.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (c *RPCClient) withCallTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return c.withCallTimeoutFor(ctx, defaultRPCCallTimeout)
}

func (c *RPCClient) withCallTimeoutFor(ctx context.Context, fallback time.Duration) (context.Context, context.CancelFunc) {
	timeout := c.callTimeout
	if timeout <= 0 {
		timeout = fallback
	}
	if timeout <= 0 {
		timeout = defaultRPCCallTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

// markFailed records a failure for an endpoint, logging when it starts
// cooling: one still cooling (every endpoint is tried then) logs nothing.
func (c *RPCClient) markFailed(idx int, cooldown time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cooldown <= 0 {
		cooldown = failureCooldown
	}
	retryAt, cooling := c.failures[idx]
	c.failures[idx] = time.Now().Add(cooldown)
	if !cooling || time.Now().After(retryAt) {
		c.log().Warn("RPC endpoint failed, entering cooldown", "endpoint", c.endpoints[idx].Name, "url", c.endpoints[idx].URL, "cooldown", cooldown)
	}
}

// markSuccess clears the failure status for an endpoint.
func (c *RPCClient) markSuccess(idx int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.failures, idx)
}

func isRateLimitError(err error) bool {
	if err == nil {
		return false
	}

	var rpcErr *jsonrpc.RPCError
	if errors.As(err, &rpcErr) && (rpcErr.Code == 429 || rpcErr.Code == -32429) {
		return true
	}

	var httpErr *jsonrpc.HTTPError
	if errors.As(err, &httpErr) && httpErr.Code == 429 {
		return true
	}

	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "too many requests") || strings.Contains(lower, "rate limit")
}

func isMethodNotFoundError(err error) bool {
	var rpcErr *jsonrpc.RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == -32601
}

// isNonRetryableRPCError reports application-level JSON-RPC client/preflight
// errors (-32600, -32601, -32602, -32002, -32003, -32004) and permanent HTTP
// 400/422 refusals. The endpoint itself is healthy and rejected the request,
// so callers get the error immediately without cooling the endpoint or failing
// over to another RPC.
func isNonRetryableRPCError(err error) bool {
	if err == nil {
		return false
	}
	var rpcErr *jsonrpc.RPCError
	if errors.As(err, &rpcErr) {
		switch rpcErr.Code {
		case -32600, -32601, -32602, -32002, -32003, -32004:
			return true
		}
	}
	var httpErr *jsonrpc.HTTPError
	if errors.As(err, &httpErr) && (httpErr.Code == http.StatusBadRequest || httpErr.Code == http.StatusUnprocessableEntity) {
		return true
	}
	return false
}

// withFallback executes a function against RPC endpoints with automatic failover
// and a per-call timeout. Bulk contexts (Bulk(ctx)) are paced separately and
// back off on 429 without cooling live endpoint health.
func (c *RPCClient) withFallback(ctx context.Context, operation string, fn func(context.Context, *rpc.Client) error) error {
	return c.withFallbackTimeout(ctx, operation, defaultRPCCallTimeout, fn)
}

func (c *RPCClient) withFallbackTimeout(ctx context.Context, operation string, timeout time.Duration, fn func(context.Context, *rpc.Client) error) error {
	if isBulk(ctx) {
		return c.withBulkFallback(ctx, operation, timeout, fn)
	}
	return c.withLiveFallback(ctx, operation, timeout, fn)
}

// withLiveFallback tries endpoints in priority order, skipping those in
// cooldown. A not-found answer (say, a transaction the node has not finalized)
// is the endpoint working: it cools nothing, and the next endpoint is asked.
func (c *RPCClient) withLiveFallback(ctx context.Context, operation string, timeout time.Duration, fn func(context.Context, *rpc.Client) error) error {
	if ctx.Err() != nil {
		return &allEndpointsFailedError{operation: operation, err: ctx.Err()}
	}
	c.liveActive.Add(1)
	defer c.liveActive.Add(-1)

	activeEndpoints := c.getActiveEndpoints()

	var lastErr error
	for _, idx := range activeEndpoints {
		if ctx.Err() != nil {
			return &allEndpointsFailedError{operation: operation, err: ctx.Err()}
		}
		client := c.clients[idx]
		endpoint := c.endpoints[idx]

		err := func() error {
			callCtx, cancel := c.withCallTimeoutFor(ctx, timeout)
			defer cancel()
			return fn(callCtx, client)
		}()
		if err == nil {
			c.markSuccess(idx)
			return nil
		}

		lastErr = err
		if ctx.Err() != nil {
			// Caller canceled or parent deadline expired: do not poison endpoint health.
			return &allEndpointsFailedError{operation: operation, err: ctx.Err()}
		}
		if errors.Is(err, rpc.ErrNotFound) {
			c.markSuccess(idx)
			continue
		}
		if isNonRetryableRPCError(err) {
			c.markSuccess(idx)
			return err
		}
		cooldown := failureCooldown
		if isRateLimitError(err) {
			cooldown = rateLimitCooldown
		}

		c.markFailed(idx, cooldown)

		// Belt-and-braces over the credential-free endpoint URL: upstream error
		// text is third-party-formatted and must never be logged verbatim.
		c.log().DebugContext(ctx, "RPC operation failed, trying next endpoint", "endpoint", endpoint.Name, "operation", operation, "error", logx.RedactSecrets(rpcErrorText(err)))
	}

	return &allEndpointsFailedError{operation: operation, err: lastErr}
}

// withBulkFallback executes a bulk read through the chain's dedicated bulk
// pacer. Rate limits (HTTP/RPC 429) back off bulk traffic cleanly and retry
// the same endpoint without ever triggering live endpoint cooldowns or spilling
// bulk traffic onto the public fallback endpoint.
func (c *RPCClient) withBulkFallback(ctx context.Context, operation string, timeout time.Duration, fn func(context.Context, *rpc.Client) error) error {
	if ctx.Err() != nil {
		return &allEndpointsFailedError{operation: operation, err: ctx.Err()}
	}
	activeEndpoints := c.getActiveEndpoints()

	var lastErr error
	for _, idx := range activeEndpoints {
		client := c.clients[idx]
		endpoint := c.endpoints[idx]

		for attempt := 0; attempt < bulkRateLimitAttempts; attempt++ {
			if ctx.Err() != nil {
				return &allEndpointsFailedError{operation: operation, err: ctx.Err()}
			}
			release, err := c.bulk.admit(ctx, &c.liveActive)
			if err != nil {
				return &allEndpointsFailedError{operation: operation, err: err}
			}

			err = func() error {
				defer release()
				callCtx, cancel := c.withCallTimeoutFor(ctx, timeout)
				defer cancel()
				return fn(callCtx, client)
			}()

			if err == nil {
				c.bulk.onSuccess()
				return nil
			}

			lastErr = err
			if ctx.Err() != nil {
				return &allEndpointsFailedError{operation: operation, err: ctx.Err()}
			}
			if errors.Is(err, rpc.ErrNotFound) {
				c.bulk.onSuccess()
				break
			}
			if isNonRetryableRPCError(err) {
				c.bulk.onSuccess()
				return err
			}
			if isRateLimitError(err) {
				wait := c.bulk.onRateLimitContext(ctx)
				c.log().WarnContext(ctx, "Solana bulk RPC rate-limited; backing off bulk reads without cooling live endpoint",
					"endpoint", endpoint.Name, "operation", operation, "attempt", attempt+1, "backoff", wait)
				if attempt+1 < bulkRateLimitAttempts {
					continue
				}
				return &allEndpointsFailedError{operation: operation, err: lastErr}
			}

			// Non-429 error (timeout, 5xx, transport): try next endpoint without
			// poisoning live endpoint health.
			c.log().DebugContext(ctx, "Solana bulk RPC operation failed, trying next endpoint",
				"endpoint", endpoint.Name, "operation", operation, "error", logx.RedactSecrets(rpcErrorText(err)))
			break
		}
	}

	return &allEndpointsFailedError{operation: operation, err: lastErr}
}

// ErrAllRPCEndpointsFailed marks a transport-level failure of every armed
// endpoint. Its message carries upstream detail for operators: HTTP handlers
// map it to a generic message, never echo it to a client.
var ErrAllRPCEndpointsFailed = errors.New("all RPC endpoints failed")

// allEndpointsFailedError keeps the underlying error in the chain (callers
// still errors.Is it against rpc.ErrNotFound) while its rendered message is
// redacted.
type allEndpointsFailedError struct {
	operation string
	err       error
}

func (e *allEndpointsFailedError) Error() string {
	return fmt.Sprintf("all RPC endpoints failed for %s: %s", e.operation, logx.RedactSecrets(rpcErrorText(e.err)))
}

// rpcErrorText is err as one line: a JSON-RPC error by its code and message,
// not the multi-line dump its own Error prints.
func rpcErrorText(err error) string {
	var rpcErr *jsonrpc.RPCError
	if errors.As(err, &rpcErr) {
		return fmt.Sprintf("rpc error %d: %s", rpcErr.Code, rpcErr.Message)
	}
	return err.Error()
}

func (e *allEndpointsFailedError) Unwrap() []error { return []error{ErrAllRPCEndpointsFailed, e.err} }

// GetBalance returns the SOL balance for an address with automatic failover.
func (c *RPCClient) GetBalance(ctx context.Context, address solanago.PublicKey) (uint64, error) {
	var balance uint64
	err := c.withFallback(ctx, "GetBalance", func(callCtx context.Context, client *rpc.Client) error {
		resp, err := client.GetBalance(callCtx, address, rpc.CommitmentFinalized)
		if err != nil {
			return err
		}
		balance = resp.Value
		return nil
	})
	return balance, err
}

// sendTransactionSkipPreflight submits WITHOUT the RPC preflight simulation. For
// a transaction that depends on very recently created/modified accounts (e.g. a
// subscription pull right after subscribe), the node's preflight simulates
// against a lagging bank and spuriously fails (InvalidAccountOwner / not-found)
// even though the transaction executes fine. Callers MUST confirm the signature
// afterward (WatchTransaction) since a skipped-preflight failure still lands.
func (c *RPCClient) sendTransactionSkipPreflight(ctx context.Context, tx *solanago.Transaction) (solanago.Signature, error) {
	if c.readOnly {
		return solanago.Signature{}, ErrProviderReadOnly
	}
	if err := c.requireArmed(ctx); err != nil {
		return solanago.Signature{}, err
	}
	var sig solanago.Signature
	err := c.withFallback(ctx, "SendTransactionSkipPreflight", func(callCtx context.Context, client *rpc.Client) error {
		resp, err := client.SendTransactionWithOpts(callCtx, tx, rpc.TransactionOpts{
			SkipPreflight:       true,
			PreflightCommitment: rpc.CommitmentConfirmed,
		})
		if err != nil {
			return err
		}
		sig = resp
		return nil
	})
	return sig, err
}

// GetAccountData returns an account's raw data bytes, or (nil, nil) when the
// account does not exist. Uses Confirmed commitment so freshly-written state
// (e.g. a just-initialized PDA) is visible without waiting for finalization.
func (c *RPCClient) GetAccountData(ctx context.Context, address solanago.PublicKey) ([]byte, error) {
	var data []byte
	err := c.withFallback(ctx, "GetAccountData", func(callCtx context.Context, client *rpc.Client) error {
		ai, err := client.GetAccountInfoWithOpts(callCtx, address, &rpc.GetAccountInfoOpts{Commitment: rpc.CommitmentConfirmed})
		if err != nil {
			if errors.Is(err, rpc.ErrNotFound) {
				data = nil
				return nil
			}
			return err
		}
		if ai == nil || ai.Value == nil {
			data = nil
			return nil
		}
		data = ai.Value.Data.GetBinary()
		return nil
	})
	return data, err
}

// getAccountOwnerAndData returns an account's owning program and data; nil
// data when the account does not exist.
func (c *RPCClient) getAccountOwnerAndData(ctx context.Context, address solanago.PublicKey) (solanago.PublicKey, []byte, error) {
	var owner solanago.PublicKey
	var data []byte
	err := c.withFallback(ctx, "GetAccountInfo", func(callCtx context.Context, client *rpc.Client) error {
		ai, err := client.GetAccountInfoWithOpts(callCtx, address, &rpc.GetAccountInfoOpts{Commitment: rpc.CommitmentConfirmed})
		if err != nil {
			if errors.Is(err, rpc.ErrNotFound) {
				return nil
			}
			return err
		}
		if ai != nil && ai.Value != nil {
			owner, data = ai.Value.Owner, ai.Value.Data.GetBinary()
		}
		return nil
	})
	return owner, data, err
}

// minContextSlotReadAttempts / minContextSlotReadBackoff bound the slot-gated
// read retry. A node that lags the requested minContextSlot returns an error;
// we retry the whole fallback chain (a different node may already be caught up)
// until one answers at or beyond the slot, or the bound is reached.
const (
	minContextSlotReadAttempts = 8
	minContextSlotReadBackoff  = 500 * time.Millisecond
)

// GetAccountDataAtSlot is GetAccountData gated on minContextSlot: the read is
// evaluated only against a node that has reached `minSlot` (the slot our write
// confirmed at), so a lagging node returns a retryable error instead of stale
// data. minSlot == 0 behaves exactly like GetAccountData (no gating).
func (c *RPCClient) GetAccountDataAtSlot(ctx context.Context, address solanago.PublicKey, minSlot uint64) ([]byte, error) {
	if minSlot == 0 {
		return c.GetAccountData(ctx, address)
	}
	opts := &rpc.GetAccountInfoOpts{
		Commitment:     rpc.CommitmentConfirmed,
		MinContextSlot: &minSlot,
	}
	var data []byte
	read := func(ctx context.Context) error {
		return c.withFallback(ctx, "GetAccountDataAtSlot", func(callCtx context.Context, client *rpc.Client) error {
			ai, err := client.GetAccountInfoWithOpts(callCtx, address, opts)
			if err != nil {
				if errors.Is(err, rpc.ErrNotFound) {
					data = nil
					return nil
				}
				return err
			}
			if ai == nil || ai.Value == nil {
				data = nil
				return nil
			}
			data = ai.Value.Data.GetBinary()
			return nil
		})
	}
	if err := retryMinContextSlot(ctx, read); err != nil {
		return nil, err
	}
	return data, nil
}

// GetBalanceAtSlot is GetBalance gated on minContextSlot. The vendored
// getBalance lacks a MinContextSlot opts variant, so we read the slot the node
// served the response at (RPCContext.Context.Slot) and retry the fallback chain
// until a node answers at or beyond minSlot. minSlot == 0 == GetBalance.
func (c *RPCClient) GetBalanceAtSlot(ctx context.Context, address solanago.PublicKey, minSlot uint64) (uint64, error) {
	if minSlot == 0 {
		return c.GetBalance(ctx, address)
	}
	var balance uint64
	read := func(ctx context.Context) error {
		return c.withFallback(ctx, "GetBalanceAtSlot", func(callCtx context.Context, client *rpc.Client) error {
			resp, err := client.GetBalance(callCtx, address, rpc.CommitmentConfirmed)
			if err != nil {
				return err
			}
			if resp.Context.Slot < minSlot {
				return fmt.Errorf("minimum context slot has not been reached: served=%d want>=%d", resp.Context.Slot, minSlot)
			}
			balance = resp.Value
			return nil
		})
	}
	if err := retryMinContextSlot(ctx, read); err != nil {
		return 0, err
	}
	return balance, nil
}

// getTokenAccountBalanceAtSlot is getTokenAccountBalance gated on minContextSlot.
// As with GetBalanceAtSlot, the vendored method lacks a MinContextSlot opts
// variant, so we gate on the served RPCContext slot. minSlot == 0 ==
// getTokenAccountBalance.
func (c *RPCClient) getTokenAccountBalanceAtSlot(ctx context.Context, account solanago.PublicKey, minSlot uint64) (*rpc.GetTokenAccountBalanceResult, error) {
	if minSlot == 0 {
		return c.getTokenAccountBalance(ctx, account)
	}
	var result *rpc.GetTokenAccountBalanceResult
	read := func(ctx context.Context) error {
		return c.withFallback(ctx, "GetTokenAccountBalanceAtSlot", func(callCtx context.Context, client *rpc.Client) error {
			resp, err := client.GetTokenAccountBalance(callCtx, account, rpc.CommitmentConfirmed)
			if err != nil {
				return err
			}
			if resp.Context.Slot < minSlot {
				return fmt.Errorf("minimum context slot has not been reached: served=%d want>=%d", resp.Context.Slot, minSlot)
			}
			result = resp
			return nil
		})
	}
	if err := retryMinContextSlot(ctx, read); err != nil {
		return nil, err
	}
	return result, nil
}

// retryMinContextSlot runs read() until it succeeds without a min-context-slot
// error, ctx is canceled, or the attempt bound is reached. A min-context-slot
// error means every active node still lags the requested slot; we back off and
// retry (nodes catch up within a few hundred ms). Non-slot errors and success
// return immediately.
func retryMinContextSlot(ctx context.Context, read func(context.Context) error) error {
	return retryMinContextSlotWithBackoff(ctx, minContextSlotReadBackoff, read)
}

func retryMinContextSlotWithBackoff(
	ctx context.Context,
	backoff time.Duration,
	read func(context.Context) error,
) error {
	var lastErr error
	for attempt := 0; attempt < minContextSlotReadAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
		}
		err := read(ctx)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isMinContextSlotError(err) {
			return err // a real error (not lag) — surface it immediately
		}
	}
	return fmt.Errorf("solana: node never reached minimum context slot after %d attempts: %w", minContextSlotReadAttempts, lastErr)
}

// GetLatestBlockhash gets the latest blockhash with automatic failover.
func (c *RPCClient) GetLatestBlockhash(ctx context.Context) (solanago.Hash, error) {
	var blockhash solanago.Hash
	err := c.withFallback(ctx, "GetLatestBlockhash", func(callCtx context.Context, client *rpc.Client) error {
		resp, err := client.GetLatestBlockhash(callCtx, rpc.CommitmentFinalized)
		if err != nil {
			return err
		}
		blockhash = resp.Value.Blockhash
		return nil
	})
	return blockhash, err
}

// LatestBlockhash gets the latest blockhash WITH the chain terminal it carries
// (lastValidBlockHeight), with automatic failover.
func (c *RPCClient) LatestBlockhash(ctx context.Context) (RecentBlockhash, error) {
	var out RecentBlockhash
	err := c.withFallback(ctx, "GetLatestBlockhash", func(callCtx context.Context, client *rpc.Client) error {
		resp, err := client.GetLatestBlockhash(callCtx, rpc.CommitmentFinalized)
		if err != nil {
			return err
		}
		out = RecentBlockhash{Hash: resp.Value.Blockhash, LastValidBlockHeight: resp.Value.LastValidBlockHeight}
		return nil
	})
	return out, err
}

// getEpoch returns the cluster's current epoch at confirmed commitment.
func (c *RPCClient) getEpoch(ctx context.Context) (uint64, error) {
	var epoch uint64
	err := c.withFallback(ctx, "GetEpochInfo", func(callCtx context.Context, client *rpc.Client) error {
		info, err := client.GetEpochInfo(callCtx, rpc.CommitmentConfirmed)
		if err != nil {
			return err
		}
		epoch = info.Epoch
		return nil
	})
	return epoch, err
}

// getEpochInfo returns one node's slot and block height at commitment, with
// automatic failover.
func (c *RPCClient) getEpochInfo(ctx context.Context, commitment rpc.CommitmentType) (*rpc.GetEpochInfoResult, error) {
	var info *rpc.GetEpochInfoResult
	err := c.withFallback(ctx, "GetEpochInfo", func(callCtx context.Context, client *rpc.Client) error {
		out, err := client.GetEpochInfo(callCtx, commitment)
		if err != nil {
			return err
		}
		if out == nil {
			return errors.New("solana: empty epoch info")
		}
		info = out
		return nil
	})
	return info, err
}

// GetBlockHeight returns the cluster's current block height at the given
// commitment, with automatic failover.
func (c *RPCClient) GetBlockHeight(ctx context.Context, commitment rpc.CommitmentType) (uint64, error) {
	var height uint64
	err := c.withFallback(ctx, "GetBlockHeight", func(callCtx context.Context, client *rpc.Client) error {
		h, err := client.GetBlockHeight(callCtx, commitment)
		if err != nil {
			return err
		}
		height = h
		return nil
	})
	return height, err
}

// GetMinimumBalanceForRentExemption returns the minimum balance with automatic failover.
func (c *RPCClient) GetMinimumBalanceForRentExemption(ctx context.Context, dataSize uint64) (uint64, error) {
	var balance uint64
	err := c.withFallback(ctx, "GetMinimumBalanceForRentExemption", func(callCtx context.Context, client *rpc.Client) error {
		resp, err := client.GetMinimumBalanceForRentExemption(callCtx, dataSize, rpc.CommitmentFinalized)
		if err != nil {
			return err
		}
		balance = resp
		return nil
	})
	return balance, err
}

// ErrProviderReadOnly is returned by every transaction-submission method in
// readonly mode: a hard failure of the operation, never a skip signal.
var ErrProviderReadOnly = errors.New("solana: transaction submission is blocked (readonly write posture)")

// SendTransaction submits a transaction with automatic failover.
func (c *RPCClient) SendTransaction(ctx context.Context, tx *solanago.Transaction) (solanago.Signature, error) {
	if c.readOnly {
		return solanago.Signature{}, ErrProviderReadOnly
	}
	if err := c.requireArmed(ctx); err != nil {
		return solanago.Signature{}, err
	}
	var sig solanago.Signature
	err := c.withFallback(ctx, "SendTransaction", func(callCtx context.Context, client *rpc.Client) error {
		resp, err := client.SendTransaction(callCtx, tx)
		if err != nil {
			return err
		}
		sig = resp
		return nil
	})
	if err == nil {
		c.log().DebugContext(ctx, "Transaction sent to Solana", "network", c.network)
	}
	return sig, err
}

// GetTransaction retrieves transaction details at confirmed commitment with
// automatic failover.
func (c *RPCClient) GetTransaction(ctx context.Context, signature solanago.Signature) (*rpc.GetTransactionResult, error) {
	return c.getTransactionAt(ctx, signature, rpc.CommitmentConfirmed)
}

// GetFinalizedTransaction retrieves transaction details at finalized
// commitment with automatic failover; nil while it is only confirmed.
func (c *RPCClient) GetFinalizedTransaction(ctx context.Context, signature solanago.Signature) (*rpc.GetTransactionResult, error) {
	return c.getTransactionAt(ctx, signature, rpc.CommitmentFinalized)
}

// SignatureCommitment is the highest commitment a history-searching status
// read reports for signature; "" when the node does not know it.
func (c *RPCClient) SignatureCommitment(ctx context.Context, signature solanago.Signature) (rpc.ConfirmationStatusType, error) {
	st, err := c.getSignatureStatuses(ctx, true, signature)
	if err != nil {
		return "", err
	}
	if st == nil || len(st.Value) != 1 || st.Value[0] == nil {
		return "", nil
	}
	return st.Value[0].ConfirmationStatus, nil
}

// getTransactionAt retrieves a transaction at commitment. Versioned (v0)
// transactions are requested explicitly; without it the node refuses them.
func (c *RPCClient) getTransactionAt(ctx context.Context, signature solanago.Signature, commitment rpc.CommitmentType) (*rpc.GetTransactionResult, error) {
	var result *rpc.GetTransactionResult
	version := uint64(0)
	err := c.withFallback(ctx, "GetTransaction", func(callCtx context.Context, client *rpc.Client) error {
		resp, err := client.GetTransaction(callCtx, signature, &rpc.GetTransactionOpts{
			Commitment:                     commitment,
			Encoding:                       solanago.EncodingBase64,
			MaxSupportedTransactionVersion: &version,
		})
		if err != nil {
			return err
		}
		result = resp
		return nil
	})
	return result, err
}

// SimulateTransaction simulates a transaction with automatic failover.
func (c *RPCClient) SimulateTransaction(ctx context.Context, tx *solanago.Transaction) (*rpc.SimulateTransactionResponse, error) {
	var result *rpc.SimulateTransactionResponse
	err := c.withFallback(ctx, "SimulateTransaction", func(callCtx context.Context, client *rpc.Client) error {
		resp, err := client.SimulateTransaction(callCtx, tx)
		if err != nil {
			return err
		}
		result = resp
		return nil
	})
	return result, err
}

// getSignatureStatuses gets signature statuses with automatic failover.
func (c *RPCClient) getSignatureStatuses(ctx context.Context, searchHistory bool, sigs ...solanago.Signature) (*rpc.GetSignatureStatusesResult, error) {
	var result *rpc.GetSignatureStatusesResult
	err := c.withFallback(ctx, "GetSignatureStatuses", func(callCtx context.Context, client *rpc.Client) error {
		resp, err := client.GetSignatureStatuses(callCtx, searchHistory, sigs...)
		if err != nil {
			return err
		}
		result = resp
		return nil
	})
	return result, err
}

// getTokenAccountBalance gets token account balance with automatic failover.
func (c *RPCClient) getTokenAccountBalance(ctx context.Context, account solanago.PublicKey) (*rpc.GetTokenAccountBalanceResult, error) {
	var result *rpc.GetTokenAccountBalanceResult
	err := c.withFallback(ctx, "GetTokenAccountBalance", func(callCtx context.Context, client *rpc.Client) error {
		resp, err := client.GetTokenAccountBalance(callCtx, account, rpc.CommitmentFinalized)
		if err != nil {
			return err
		}
		result = resp
		return nil
	})
	return result, err
}

// getSignaturesForAddressWithOpts gets signatures for an address with automatic failover.
func (c *RPCClient) getSignaturesForAddressWithOpts(ctx context.Context, address solanago.PublicKey, opts *rpc.GetSignaturesForAddressOpts) ([]*rpc.TransactionSignature, error) {
	var result []*rpc.TransactionSignature
	err := c.withFallback(ctx, "GetSignaturesForAddress", func(callCtx context.Context, client *rpc.Client) error {
		resp, err := client.GetSignaturesForAddressWithOpts(callCtx, address, opts)
		if err != nil {
			return err
		}
		result = resp
		return nil
	})
	return result, err
}

// getProgramAccountsWithOpts lists program-owned accounts with automatic failover.
// Uses a longer per-call timeout (programAccountsRPCCallTimeout = 60s) so large
// plans do not spuriously fail over onto the public Solana endpoint.
func (c *RPCClient) getProgramAccountsWithOpts(ctx context.Context, program solanago.PublicKey, opts *rpc.GetProgramAccountsOpts) (rpc.GetProgramAccountsResult, error) {
	var result rpc.GetProgramAccountsResult
	err := c.withFallbackTimeout(ctx, "GetProgramAccounts", programAccountsRPCCallTimeout, func(callCtx context.Context, client *rpc.Client) error {
		resp, err := client.GetProgramAccountsWithOpts(callCtx, program, opts)
		if err != nil {
			return err
		}
		result = resp
		return nil
	})
	return result, err
}

// getMultipleAccountsWithOpts reads up to 100 accounts in one RPC call with automatic failover.
func (c *RPCClient) getMultipleAccountsWithOpts(ctx context.Context, addresses []solanago.PublicKey, opts *rpc.GetMultipleAccountsOpts) (*rpc.GetMultipleAccountsResult, error) {
	var result *rpc.GetMultipleAccountsResult
	err := c.withFallback(ctx, "GetMultipleAccounts", func(callCtx context.Context, client *rpc.Client) error {
		resp, err := client.GetMultipleAccountsWithOpts(callCtx, addresses, opts)
		if err != nil {
			return err
		}
		result = resp
		return nil
	})
	return result, err
}

// GetEndpoint returns the primary endpoint URL (first in chain).
func (c *RPCClient) GetEndpoint() string {
	if len(c.endpoints) == 0 {
		return ""
	}
	return c.endpoints[0].URL
}
