//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/solanafake"
	"github.com/stretchr/testify/require"
)

// merchantEndpoint is the path of the merchant's own rpc_url on the front.
const merchantEndpoint = "/merchant"

// endpointFront is a Solana PSP's two RPC endpoints over one node: the
// merchant's rpc_url (merchantEndpoint) and the network's public endpoint
// ("/"). It counts the connections they accept and records the reads each
// serves.
type endpointFront struct {
	server *httptest.Server
	mu     sync.Mutex
	conns  int
	reads  []endpointRead
	// unfinalized is a signature the merchant's node cannot yet read at
	// finalized commitment, for one read.
	unfinalized string
}

type endpointRead struct{ path, method string }

func newEndpointFront(t *testing.T, node *solanafake.Node) *endpointFront {
	t.Helper()
	u, err := url.Parse(node.URL())
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(u)
	f := &endpointFront{}
	f.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		var call struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if json.Unmarshal(data, &call) != nil {
			http.Error(w, "invalid RPC fixture input", http.StatusBadRequest)
			return
		}
		var signature string
		var opts struct {
			Commitment string `json:"commitment"`
		}
		if len(call.Params) > 0 {
			_ = json.Unmarshal(call.Params[0], &signature)
		}
		if len(call.Params) > 1 {
			_ = json.Unmarshal(call.Params[1], &opts)
		}
		f.mu.Lock()
		// The posture probe asks every endpoint its genesis by design.
		if call.Method != "getGenesisHash" {
			f.reads = append(f.reads, endpointRead{path: r.URL.Path, method: call.Method})
		}
		missing := r.URL.Path == merchantEndpoint && call.Method == "getTransaction" && opts.Commitment == "finalized" && signature != "" && signature == f.unfinalized
		if missing {
			f.unfinalized = ""
		}
		f.mu.Unlock()
		if missing {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": nil})
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	f.server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			f.mu.Lock()
			f.conns++
			f.mu.Unlock()
		}
	}
	f.server.Start()
	t.Cleanup(f.server.Close)
	return f
}

func (f *endpointFront) connections() int { f.mu.Lock(); defer f.mu.Unlock(); return f.conns }

// served is how many chain reads the endpoint at path served.
func (f *endpointFront) served(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, read := range f.reads {
		if read.path == path {
			n++
		}
	}
	return n
}

// methods lists the reads the endpoint at path served, in order.
func (f *endpointFront) methods(path string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, read := range f.reads {
		if read.path == path {
			out = append(out, read.method)
		}
	}
	return out
}

func (f *endpointFront) withholdFinalized(signature string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unfinalized = signature
}

// newEndpointWorld is a one-off Solana merchant whose PSP declares its own
// rpc_url in front of the network's public endpoint, both on front.
func newEndpointWorld(t *testing.T) (*solanaWorld, *endpointFront) {
	t.Helper()
	s := &solanaWorld{node: solanafake.New(), treasury: solanago.NewWallet(), payer: solanago.NewWallet(), cranker: solanago.NewWallet()}
	t.Cleanup(s.node.Close)
	front := newEndpointFront(t, s.node)
	s.node.SetSOLBalance(s.payer.PublicKey(), 10_000_000_000)
	s.node.Fund(s.payer.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint), 100_000_000)
	s.authorityWorld = newAuthorityWorld(t, func(w *world) {
		// Provider receipts must lie in the database's past.
		w.clock.Advance(-30 * 24 * time.Hour)
		w.clock.Advance(w.clock.Now().Truncate(time.Second).Sub(w.clock.Now()))
		s.node.SetClock(w.clock.Now)
		w.posture = "full"
		// The buyer's request limit is not under test.
		w.cfg.RateLimits.Purchase = &billing.RateLimit{}
		w.deps.ProviderEndpoints = openrails.ProviderEndpoints{SolanaRPCURL: front.server.URL}
		m := cfgMerchant(w.cfg, "alpha")
		m.PSPs = billing.PSPs{"solana": openrails.SolanaPSP{Environment: billing.EnvironmentDevnet, Treasury: s.treasury.PublicKey().String(), RPCURL: front.server.URL + merchantEndpoint}.PSPConfig()}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	s.server.Client().Timeout = 30 * time.Second
	return s, front
}

func TestSolanaEndpoints(t *testing.T) {
	t.Run("OR-J37-S77/chain-reads-reuse-the-merchants-rpc-connections", func(t *testing.T) {
		s, front := newEndpointWorld(t)
		invoice := s.invoice(t, false)
		s.walletTransaction(t, invoice)
		conns, reads := front.connections(), front.served(merchantEndpoint)
		const prepares = 10
		for range prepares {
			s.walletTransaction(t, invoice)
		}
		require.GreaterOrEqual(t, front.served(merchantEndpoint)-reads, prepares, "each wallet request reads the chain through the merchant's rpc_url")
		require.Zero(t, front.served("/"), "a healthy rpc_url serves every read")
		require.LessOrEqual(t, front.connections()-conns, 2, "%d wallet requests opened %d connections to the merchant's node", prepares, front.connections()-conns)
	})
	t.Run("OR-J37-S78/a-node-that-has-not-finalized-a-transfer-cools-no-endpoint", func(t *testing.T) {
		s, front := newEndpointWorld(t)
		invoice := s.invoice(t, false)
		prepared := s.walletTransaction(t, invoice)
		sig, err := s.node.Pay(solanafake.Transfer{Payer: s.payer.PublicKey(), Recipient: s.treasury.PublicKey().String(), Mint: solanafake.DevnetUSDCMint, Amount: 10_000_000,
			Reference: invoice.Payment.NextAction.Payload["reference"], BlockTime: s.clock.Now(), Memo: solanaMemo(t, prepared)})
		require.NoError(t, err)
		// The merchant's node lists the transfer but cannot read it at
		// finalized yet: it answers not found once.
		front.withholdFinalized(sig)
		startFleet(t, s.world)
		s.confirm(t, invoice, sig)
		require.Eventually(t, func() bool {
			s.clock.Advance(time.Second)
			current, err := s.alpha.GetInvoice(t.Context(), invoice.ID)
			return err == nil && current.Status == billing.InvoicePaid
		}, 20*time.Second, 100*time.Millisecond)
		s.paid(t, invoice, sig)
		require.Equal(t, []string{"getTransaction"}, front.methods("/"), "the public endpoint answers only the read the merchant's node could not")

		// The not-found answer cooled nothing: the next payment's reads still
		// go to the merchant's rpc_url first.
		reads := front.served(merchantEndpoint)
		status, raw := s.request(t, http.MethodPost, "/v1/me/checkout-sessions", s.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.InvoiceLineParams{{PriceID: *invoice.Lines[0].PriceID}}, ExpectedTotal: ptr(int64(10_000_000)), Payment: &billing.InvoicePaymentParams{TokenSymbol: "USDC"}}, map[string]string{"Idempotency-Key": "solana-invoice-again"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		next := readCheckout(t, raw)
		require.Nil(t, next.InvoiceID)
		s.walletPayable(t, "/v1/checkout-sessions/"+next.ID.String()+"/solana-pay")
		require.Greater(t, front.served(merchantEndpoint), reads, "the next wallet request reads through the merchant's rpc_url")
		require.Equal(t, []string{"getTransaction"}, front.methods("/"), "no read went to the public endpoint after the not-found answer")
	})
}
