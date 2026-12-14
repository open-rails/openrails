//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/integrations/solana/subscriptions"
	"github.com/open-rails/openrails/internal/solanafake"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Solana node is the external chain boundary. Its account/token balances
// and signatures remain independent from the real OpenRails database.
type solanaWorld struct {
	*authorityWorld
	node                     *solanafake.Node
	treasury, payer, cranker *solanago.Wallet
	wire                     *solanaWire
	timers                   *timerSeam
}

// timerSeam is the world's clock with a seam where a sleeper arms its timer
// from a reading of the clock it took a query earlier: a clock moved in
// between leaves the sleeper armed past the new time.
type timerSeam struct {
	*businessClock
	mu    sync.Mutex
	armed time.Time
	held  *heldArming
}

type heldArming struct{ arrived, release chan struct{} }

func (c *timerSeam) NewTimer(d time.Duration) clockwork.Timer {
	c.mu.Lock()
	held := c.held
	c.held, c.armed = nil, time.Now()
	c.mu.Unlock()
	if held != nil {
		close(held.arrived)
		<-held.release
	}
	return c.businessClock.NewTimer(d)
}

// holdArming parks the next sleeper's arming, once none has armed for half a
// second so the sleeper has no wake pending; wake makes it arm. It returns the
// release.
func (c *timerSeam) holdArming(t *testing.T, wake func()) func() {
	t.Helper()
	eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !c.armed.IsZero() && time.Since(c.armed) > 500*time.Millisecond
	}, 10*time.Second, 20*time.Millisecond, "the poller sleeps")
	held := &heldArming{arrived: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	release := func() { once.Do(func() { close(held.release) }) }
	t.Cleanup(release)
	c.mu.Lock()
	c.held = held
	c.mu.Unlock()
	wake()
	select {
	case <-held.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the poller never armed its sleep")
	}
	return release
}

type solanaWire struct {
	server      *httptest.Server
	mu          sync.Mutex
	sent        int
	createPlans int
	lastSent    string
	reads       map[string]int
	gate        *wireGate
	historyGate *wireGate
	signed      chan string
	aborted     chan struct{}
	failure     string
	// failMethod refuses every call of one RPC method; calls counts them all.
	failMethod string
	calls      map[string]int
}

func newSolanaWire(t *testing.T, node *solanafake.Node) *solanaWire {
	t.Helper()
	u, err := url.Parse(node.URL())
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(u)
	w := &solanaWire{reads: map[string]int{}, calls: map[string]int{}, signed: make(chan string, 1), aborted: make(chan struct{}, 1)}
	w.server = httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(out, err.Error(), 400)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		var rpc struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if json.Unmarshal(data, &rpc) != nil {
			http.Error(out, "invalid RPC fixture input", 400)
			return
		}
		w.mu.Lock()
		gate, failure := w.gate, w.failure
		w.calls[rpc.Method]++
		refused := rpc.Method == w.failMethod
		var historyGate *wireGate
		if rpc.Method == "sendTransaction" {
			w.sent++
			var encoded string
			if len(rpc.Params) > 0 && json.Unmarshal(rpc.Params[0], &encoded) == nil {
				if tx, err := solanago.TransactionFromBase64(encoded); err == nil && len(tx.Signatures) > 0 {
					w.lastSent = tx.Signatures[0].String()
					for _, ix := range tx.Message.Instructions {
						if prog, perr := tx.ResolveProgramIDIndex(ix.ProgramIDIndex); perr == nil &&
							prog.Equals(subscriptions.ProgramID) && len(ix.Data) > 0 && ix.Data[0] == 7 {
							w.createPlans++
						}
					}
				}
			}
		}
		if rpc.Method == "getTransaction" && len(rpc.Params) > 0 {
			var sig string
			_ = json.Unmarshal(rpc.Params[0], &sig)
			w.reads[sig]++
		}
		if rpc.Method == "getSignaturesForAddress" && len(rpc.Params) > 0 {
			var reference string
			_ = json.Unmarshal(rpc.Params[0], &reference)
			w.reads["reference:"+reference]++
			historyGate, w.historyGate = w.historyGate, nil
		}
		if rpc.Method == "sendTransaction" && gate != nil {
			w.gate = nil
		}
		w.mu.Unlock()
		if refused {
			out.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(out).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": -32005, "message": "Node is behind"}})
			return
		}
		if historyGate != nil {
			// Capture the node's history before admitting a later transfer, but
			// delay delivery to reproduce an in-flight poll finishing afterward.
			response := httptest.NewRecorder()
			proxy.ServeHTTP(response, r)
			historyGate.once.Do(func() { close(historyGate.arrived) })
			select {
			case <-historyGate.release:
			case <-r.Context().Done():
				return
			}
			for key, values := range response.Header() {
				out.Header()[key] = values
			}
			out.WriteHeader(response.Code)
			_, _ = out.Write(response.Body.Bytes())
			return
		}
		if rpc.Method == "sendTransaction" {
			if gate != nil {
				var signed string
				_ = json.Unmarshal(rpc.Params[0], &signed)
				w.signed <- signed
				gate.once.Do(func() { close(gate.arrived) })
				select {
				case <-gate.release:
				case <-r.Context().Done():
					w.aborted <- struct{}{}
					return
				}
			}
			if failure != "" {
				out.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(out).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": -32002, "message": "Transaction simulation failed: " + failure, "data": map[string]any{"err": failure}}})
				return
			}
		}
		proxy.ServeHTTP(out, r)
	}))
	t.Cleanup(w.server.Close)
	return w
}

func (w *solanaWire) readCount(signature string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reads[signature]
}

func (w *solanaWire) read(signature string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reads[signature] > 0
}
func (w *solanaWire) historyReads(reference string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reads["reference:"+reference]
}
func (w *solanaWire) sends() int            { w.mu.Lock(); defer w.mu.Unlock(); return w.sent }
func (w *solanaWire) createPlansCount() int { w.mu.Lock(); defer w.mu.Unlock(); return w.createPlans }

// lastSignature is the signature of the last transaction sent.
func (w *solanaWire) lastSignature() string { w.mu.Lock(); defer w.mu.Unlock(); return w.lastSent }
func (w *solanaWire) count(method string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.calls[method]
}
func (w *solanaWire) refuse(method string) { w.mu.Lock(); defer w.mu.Unlock(); w.failMethod = method }

type solanaFixtureOptions struct {
	freshWallet bool
	manualFleet bool
	network     string
	// fx replaces the fixed FX wire.
	fx http.RoundTripper
	// dunning is the merchant's dunning policy.
	dunning *billing.DunningPolicy
	// hourly is the merchant's hourly destructive budget; 0 keeps the default.
	hourly int64
	// planOwner, when non-nil, separates Plan.Owner (solana.owners) from the
	// hot puller cranker (solana.crankers).
	planOwner *solanago.Wallet
	// taxCalculator and taxSettings enable external tax calculation in the world.
	taxCalculator     billing.TaxCalculator
	taxSettings       *billing.TaxSettings
	unlimitedPurchase bool
}

func newSolanaWorld(t *testing.T, recurring bool, options ...solanaFixtureOptions) *solanaWorld {
	t.Helper()
	s := &solanaWorld{node: solanafake.New(), treasury: solanago.NewWallet(), payer: solanago.NewWallet(), cranker: solanago.NewWallet()}
	t.Cleanup(s.node.Close)
	var option solanaFixtureOptions
	if len(options) > 0 {
		option = options[0]
	}
	if option.network != "" {
		s.node.SetNetwork(option.network)
	}
	s.wire = newSolanaWire(t, s.node)
	if option.planOwner != nil {
		s.node.SetSOLBalance(option.planOwner.PublicKey(), 10_000_000_000)
	}
	s.node.SetSOLBalance(s.cranker.PublicKey(), 10_000_000_000)
	s.node.SetSOLBalance(s.payer.PublicKey(), 10_000_000_000)
	s.node.Fund(s.payer.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint), 100_000_000)
	if recurring && !option.freshWallet {
		// A returning wallet already has its on-chain delegation authority.
		// The duplicate-confirmation contract separately covers a first wallet.
		require.NoError(t, s.node.Authority(s.payer.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint), 123))
	}
	s.authorityWorld = newAuthorityWorld(t, func(w *world) {
		// The chain dates a block to the second.
		w.clock.advanceTo(w.clock.Now().Truncate(time.Second).Add(time.Second))
		s.node.SetClock(w.clock.Now)
		s.timers = &timerSeam{businessClock: w.clock}
		w.deps.Clock = s.timers
		w.posture = "full"
		w.deps.ProviderEndpoints = embedded.ProviderEndpoints{SolanaRPCURL: s.wire.server.URL}
		if option.fx != nil {
			w.deps.FXTransport = option.fx
		}
		if option.taxCalculator != nil {
			w.deps.TaxCalculator = option.taxCalculator
		}
		if option.unlimitedPurchase {
			w.cfg.RateLimits.Purchase = &billing.RateLimit{}
		}
		m := cfgMerchant(w.cfg, "alpha")
		m.PSPs = billing.PSPs{"solana": billing.SolanaPSP{Environment: billing.EnvironmentDevnet, Treasury: s.treasury.PublicKey().String(), RPCURL: s.wire.server.URL}.PSPConfig()}
		if option.dunning != nil {
			m.MerchantSettings.DunningPolicy = option.dunning
		}
		if option.taxSettings != nil {
			m.MerchantSettings.Tax = option.taxSettings
		}
		setCfgMerchant(&w.cfg, "alpha", m)
		if option.hourly > 0 {
			merchantHourly(option.hourly)(w)
		}
		if recurring {
			solCfg := billing.SolanaConfig{Crankers: []billing.SolanaCrankerConfig{{Mode: "local_keypair", PrivateKey: s.cranker.PrivateKey.String()}}}
			if option.planOwner != nil {
				solCfg.Owners = []billing.SolanaCrankerConfig{{Mode: "local_keypair", PrivateKey: option.planOwner.PrivateKey.String()}}
			}
			w.cfg.Solana = solCfg
		}
	})
	s.server.Client().Timeout = 30 * time.Second
	if !recurring && !option.manualFleet {
		startFleet(t, s.world)
	}
	return s
}

// wakePoller rings the Solana Pay poller, as a rescheduled reference does.
func (s *solanaWorld) wakePoller(t *testing.T) {
	_, err := s.pool.Exec(context.Background(), "SELECT pg_notify($1, '')", "openrails_solana_pay:"+s.schema)
	assert.NoError(t, err)
}

// advance moves the clock by d. The poller arms its sleep from a reading of
// the clock it took a query earlier, so a move in between leaves it asleep
// past the new time: a moved clock wakes it, as wakeOperations wakes River's.
func (s *solanaWorld) advance(t *testing.T, d time.Duration) {
	s.clock.Advance(d)
	s.wakePoller(t)
}

func (s *solanaWorld) solanaPrice(t *testing.T, recurring bool) billing.PriceID {
	t.Helper()
	ownership := catalog.OwnershipConsumable
	if recurring {
		ownership = catalog.OwnershipUnique
	}
	p, err := invoke[*billing.Product](t.Context(), s.alpha, "CreateProduct", billing.CreateProductParams{Key: "chain-content", DisplayName: "Chain purchase", Ownership: ownership, Entitlements: []string{"chain:paid"}})
	require.NoError(t, err)
	priceInput := billing.CreatePriceParams{ProductID: p.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), SellVia: []catalog.SellVia{catalog.SellViaSolana}}}
	if recurring {
		priceInput.BillingIntervalHours = ptr(168)
		priceInput.AccessDurationHours = ptr(168)
	}
	price, err := invoke[*billing.Price](t.Context(), s.alpha, "CreatePrice", priceInput)
	require.NoError(t, err)
	return price.ID
}

func (s *solanaWorld) invoice(t *testing.T, recurring bool) billing.Invoice {
	t.Helper()
	price := s.solanaPrice(t, recurring)
	bill := billFor(t, s.authorityWorld, "solana-invoice", price)
	status, raw := s.request(t, http.MethodPost, "/v1/me/invoices/"+bill.ID.String()+"/pay", s.aliceToken,
		billing.PayParams{Payment: billing.PaymentParams{TokenSymbol: "USDC"}, ExpectedTotal: bill.Total},
		map[string]string{"Idempotency-Key": "solana-invoice"})
	require.Equal(t, http.StatusOK, status, string(raw))
	var invoice billing.Invoice
	require.NoError(t, json.Unmarshal(raw, &invoice))
	require.NotEqual(t, billing.InvoicePaid, invoice.Status)
	require.NotNil(t, invoice.Payment.NextAction)
	require.Equal(t, "solana_pay", invoice.Payment.NextAction.Type)
	return invoice
}

func (s *solanaWorld) confirm(t *testing.T, invoice billing.Invoice, signature string) billing.Invoice {
	t.Helper()
	status, raw := s.request(t, http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/confirm", s.aliceToken, billing.ConfirmParams{Signature: ptr(signature)})
	require.Equal(t, http.StatusOK, status, string(raw))
	var result billing.Invoice
	require.NoError(t, json.Unmarshal(raw, &result))
	require.Equal(t, invoice.ID, result.ID)
	return result
}

func (s *solanaWorld) noAccess(t *testing.T, invoice billing.Invoice) {
	t.Helper()
	current, err := s.alpha.Invoices().Get(t.Context(), invoice.ID)
	require.NoError(t, err)
	require.NotEqual(t, billing.InvoicePaid, current.Status)
	access, err := s.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: invoice.CustomerID, Entitlements: []string{"chain:paid"}})
	require.NoError(t, err)
	require.False(t, access.Entitlements["chain:paid"])
	events, err := invoke[*billing.EventPage](t.Context(), s.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled", "invoice.paid"}, Limit: 100})
	require.NoError(t, err)
	require.Empty(t, events.Data)
}

func (s *solanaWorld) paid(t *testing.T, invoice billing.Invoice, signature string) {
	t.Helper()
	eventually(t, func() bool {
		current, err := s.alpha.Invoices().Get(t.Context(), invoice.ID)
		return err == nil && current.Status == billing.InvoicePaid
	}, 20*time.Second, 20*time.Millisecond)
	payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: billing.CustomerID(uuid.MustParse(s.alice.ID))})
	require.NoError(t, err)
	require.Len(t, payments.Items, 1)
	require.Equal(t, decUSD(10_000_000), payments.Items[0].Amount)
	require.Equal(t, signature, payments.Items[0].TransactionID)
	require.Equal(t, billing.PaymentSucceeded, payments.Items[0].Status)
	access, err := s.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: invoice.CustomerID, Entitlements: []string{"chain:paid"}})
	require.NoError(t, err)
	require.True(t, access.Entitlements["chain:paid"])
	events, err := invoke[*billing.EventPage](t.Context(), s.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled", "invoice.paid"}, Limit: 100})
	require.NoError(t, err)
	require.Len(t, events.Data, 2)
}

func (s *solanaWorld) walletTransaction(t *testing.T, invoice billing.Invoice) *solanago.Transaction {
	t.Helper()
	return s.walletPayable(t, "/v1/invoices/"+invoice.ID.String()+"/solana-pay")
}

func (s *solanaWorld) walletPayable(t *testing.T, path string) *solanago.Transaction {
	t.Helper()
	status, raw := s.request(t, http.MethodPost, path, s.aliceToken, map[string]string{"account": s.payer.PublicKey().String()})
	require.Equal(t, http.StatusOK, status, string(raw))
	var prepared struct {
		Transaction string `json:"transaction"`
	}
	require.NoError(t, json.Unmarshal(raw, &prepared))
	tx, err := solanago.TransactionFromBase64(prepared.Transaction)
	require.NoError(t, err)
	_, err = tx.PartialSign(func(key solanago.PublicKey) *solanago.PrivateKey {
		if key.Equals(s.payer.PublicKey()) {
			return &s.payer.PrivateKey
		}
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, tx.VerifySignatures())
	return tx
}

func solanaMemo(t *testing.T, tx *solanago.Transaction) string {
	t.Helper()
	for _, instruction := range tx.Message.Instructions {
		if tx.Message.AccountKeys[instruction.ProgramIDIndex].Equals(solanago.MemoProgramID) {
			return string(instruction.Data)
		}
	}
	t.Fatal("the public wallet transaction must bind its invoice with a memo")
	return ""
}

func (s *solanaWorld) subscribe(t *testing.T) (billing.Invoice, *billing.Subscription) {
	t.Helper()
	invoice := s.invoice(t, true)
	tx := s.walletTransaction(t, invoice)
	sig, err := s.node.Land(tx, s.clock.Now())
	require.NoError(t, err)
	s.confirm(t, invoice, sig.String())
	s.paid(t, invoice, sig.String())
	subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), s.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: invoice.CustomerID})
	require.NoError(t, err)
	require.Len(t, subs.Items, 1)
	sub, err := s.alpha.Subscriptions().Get(t.Context(), subs.Items[0].ID)
	require.NoError(t, err)
	require.Equal(t, billing.SubscriptionActive, sub.Status)
	require.Equal(t, billing.RailSolana, sub.Rail)
	sameInstant(t, s.clock.Now().Add(168*time.Hour).Truncate(time.Microsecond), *sub.CurrentPeriodEndsAt)
	require.EqualValues(t, 10_000_000, s.node.Balance(s.treasury.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)))
	require.EqualValues(t, 90_000_000, s.node.Balance(s.payer.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)))
	return invoice, sub
}

func (s *solanaWorld) renewed(t *testing.T, sub *billing.Subscription, end time.Time) {
	t.Helper()
	eventually(t, func() bool {
		current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
		return err == nil && current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.Equal(end)
	}, 20*time.Second, 20*time.Millisecond)
	payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
	require.NoError(t, err)
	require.Len(t, payments.Items, 2)
	for _, payment := range payments.Items {
		require.Equal(t, decUSD(10_000_000), payment.Amount)
		require.Equal(t, billing.PaymentSucceeded, payment.Status)
	}
	require.EqualValues(t, 20_000_000, s.node.Balance(s.treasury.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)))
	require.EqualValues(t, 80_000_000, s.node.Balance(s.payer.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)))
	facts, err := invoke[*billing.EventPage](t.Context(), s.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled"}, Limit: 100})
	require.NoError(t, err)
	require.Len(t, facts.Data, 2)
}

func TestSolanaContracts(t *testing.T) {
	t.Run("OR-J08-S80/a-qualified-solana-transfer-settles-or-holds-an-expired-checkout", func(t *testing.T) {
		for _, held := range []bool{false, true} {
			name := "still-buyable"
			if held {
				name = "owned-by-then"
			}
			t.Run(name, func(t *testing.T) {
				s := newSolanaWorld(t, false, solanaFixtureOptions{manualFleet: true})
				product, err := invoke[*billing.Product](t.Context(), s.alpha, "CreateProduct", billing.CreateProductParams{
					Key: "chain-session", DisplayName: "Chain checkout", Ownership: catalog.OwnershipUnique, Entitlements: []string{"chain:paid"},
				})
				require.NoError(t, err)
				price, err := invoke[*billing.Price](t.Context(), s.alpha, "CreatePrice", billing.CreatePriceParams{
					ProductID: product.ID, Currency: "USD", Kind: "fixed",
					FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), SellVia: []catalog.SellVia{catalog.SellViaSolana}},
				})
				require.NoError(t, err)
				status, raw := s.request(t, http.MethodPost, "/v1/me/checkout-sessions", s.aliceToken,
					billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}})
				require.Equal(t, http.StatusCreated, status, string(raw))
				var session billing.CheckoutSession
				require.NoError(t, json.Unmarshal(raw, &session))
				path := "/v1/me/checkout-sessions/" + session.ID.String()
				status, raw = s.request(t, http.MethodPost, path+"/pay", s.aliceToken,
					billing.PayParams{ExpectedTotal: session.Total, Payment: billing.PaymentParams{TokenSymbol: "USDC"}},
					map[string]string{"Idempotency-Key": "solana-checkout"})
				require.Equal(t, http.StatusOK, status, string(raw))
				require.NoError(t, json.Unmarshal(raw, &session))
				require.NotNil(t, session.Payment.NextAction)
				wallet := s.walletPayable(t, "/v1/checkout-sessions/"+session.ID.String()+"/solana-pay")
				ref := session.Payment.NextAction.Payload["reference"]
				require.NotEmpty(t, ref)
				status, raw = s.request(t, http.MethodPost, path+"/expire", s.aliceToken, nil)
				require.Equal(t, http.StatusOK, status, string(raw))
				// An open bill holds nothing; owning the product does.
				billFor(t, s.authorityWorld, "bill-before-transfer", price.ID)
				if held {
					_, err := s.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customerOf(s.alice), ProductID: product.ID, Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("owned-before-transfer"))
					require.NoError(t, err)
				}
				s.clock.Advance(time.Second)
				signature, err := s.node.Pay(solanafake.Transfer{
					Payer: s.payer.PublicKey(), Recipient: s.treasury.PublicKey().String(), Mint: solanafake.DevnetUSDCMint,
					Amount: 10_000_000, Reference: ref, BlockTime: s.clock.Now(), Memo: solanaMemo(t, wallet),
				})
				require.NoError(t, err)
				startFleet(t, s.world)
				var current billing.CheckoutSession
				eventually(t, func() bool {
					s.advance(t, time.Second)
					status, raw, err := s.do(t.Context(), http.MethodGet, path, s.aliceToken, nil)
					return err == nil && status == http.StatusOK && json.Unmarshal(raw, &current) == nil && current.Payment.PaymentID != nil
				}, 20*time.Second, 100*time.Millisecond)
				payment, err := s.alpha.Payments().Get(t.Context(), *current.Payment.PaymentID)
				require.NoError(t, err)
				require.Equal(t, signature, payment.TransactionID)
				if held {
					require.Equal(t, billing.CheckoutSessionExpired, current.Status)
					require.Nil(t, current.InvoiceID)
					require.Equal(t, &current.ID, payment.CheckoutSessionID)
					require.Nil(t, payment.InvoiceID)
				} else {
					require.Equal(t, billing.CheckoutSessionComplete, current.Status)
					require.NotNil(t, current.InvoiceID)
					require.Equal(t, current.InvoiceID, payment.InvoiceID)
				}
			})
		}
	})

	t.Run("OR-J08-S83/the-solana-poller-enrolls-the-membership-from-a-finalized-checkout-payment", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		price := s.solanaPrice(t, true)
		status, raw := s.request(t, http.MethodPost, "/v1/me/checkout-sessions", s.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(decUSD(10_000_000)),
			Payment: &billing.PaymentParams{TokenSymbol: "USDC"},
		}, map[string]string{"Idempotency-Key": "solana-membership-checkout"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Nil(t, session.InvoiceID)
		tx := s.walletPayable(t, "/v1/checkout-sessions/"+session.ID.String()+"/solana-pay")
		sig, err := s.node.Land(tx, s.clock.Now())
		require.NoError(t, err)
		startFleet(t, s.world)
		path := "/v1/me/checkout-sessions/" + session.ID.String()
		var settled billing.CheckoutSession
		eventually(t, func() bool {
			s.advance(t, time.Second)
			status, raw, err := s.do(t.Context(), http.MethodGet, path, s.aliceToken, nil)
			return err == nil && status == http.StatusOK && json.Unmarshal(raw, &settled) == nil && settled.Status == billing.CheckoutSessionComplete
		}, 20*time.Second, 100*time.Millisecond, "the poller settles the purchase without a browser confirmation")
		require.NotNil(t, settled.InvoiceID)
		bill, err := s.alpha.Invoices().Get(t.Context(), *settled.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, bill.Status)
		require.Equal(t, &session.ID, bill.CheckoutSessionID)
		require.NotNil(t, bill.Lines[0].SubscriptionID)
		sub, err := s.alpha.Subscriptions().Get(t.Context(), *bill.Lines[0].SubscriptionID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, sub.Status)
		payment, err := s.alpha.Payments().Get(t.Context(), *bill.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, sig.String(), payment.TransactionID)
	})

	t.Run("OR-J08-S148/a-replaced-solana-quote-keeps-its-credit-until-the-chain-proves-it-unpaid", func(t *testing.T) {
		s := newSolanaWorld(t, false)
		pass, err := invoke[*billing.Product](t.Context(), s.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "pass-s148", DisplayName: "Pass", Entitlements: []string{"pass:s148"},
		})
		require.NoError(t, err)
		product, err := invoke[*billing.Product](t.Context(), s.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "chain-s148", DisplayName: "Chain S148", Ownership: catalog.OwnershipConsumable, RequiredEntitlements: []string{"pass:s148"},
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), s.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), SellVia: []catalog.SellVia{catalog.SellViaSolana}},
		})
		require.NoError(t, err)
		aliceID := customerOf(s.alice)
		grantPass := func(key string) {
			t.Helper()
			ends := s.clock.Now().Add(15 * time.Minute)
			_, err := s.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{
				CustomerID: aliceID, ProductID: pass.ID, Reason: billing.GrantReasonComp, EndsAt: &ends,
			}}, openrails.WithIdempotencyKey(key))
			require.NoError(t, err)
		}
		grantPass("wallet-pass")
		_, err = s.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: aliceID, Currency: "USD", Amount: decUSD(4_000_000), Source: "critical", SourceID: "s148",
		}})
		require.NoError(t, err)
		balance := func() catalog.Decimal {
			t.Helper()
			funds, err := invoke[*billing.CreditBalance](t.Context(), s.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
			require.NoError(t, err)
			return funds.Balance
		}

		// Opening the session previews credit without drawing it.
		status, raw := s.request(t, http.MethodPost, "/v1/me/checkout-sessions", s.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}},
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.Equal(t, decUSD(4_000_000), session.CreditedAmount)
		require.Equal(t, decUSD(6_000_000), session.AmountDue)
		require.Equal(t, decUSD(4_000_000), balance())

		// Paying opens the Solana quote and draws the credit for that attempt.
		path := "/v1/me/checkout-sessions/" + session.ID.String()
		status, raw = s.request(t, http.MethodPost, path+"/pay", s.aliceToken,
			billing.PayParams{ExpectedTotal: session.AmountDue, Payment: billing.PaymentParams{TokenSymbol: "USDC"}},
			map[string]string{"Idempotency-Key": "s148-solana"})
		require.Equal(t, http.StatusOK, status, string(raw))
		session = readCheckout(t, raw)
		require.NotNil(t, session.Payment.NextAction)
		require.Equal(t, decUSD(0), balance())

		// Replacing the expired quote keeps the existing allocation.
		walletPath := "/v1/checkout-sessions/" + session.ID.String() + "/solana-pay"
		first := s.walletPayable(t, walletPath)
		s.clock.Advance(16 * time.Minute)
		s.node.AdvanceBlocks(200)
		status, raw = s.request(t, http.MethodPost, walletPath, s.aliceToken, map[string]string{"account": s.payer.PublicKey().String()})
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"entitlement_required"`)
		require.Equal(t, decUSD(0), balance())

		grantPass("renewed-wallet-pass")
		fresh := s.walletPayable(t, walletPath)
		require.NotEqual(t, solanaMemo(t, first), solanaMemo(t, fresh))
		require.Equal(t, decUSD(0), balance())

		// Expiry forbids a new payment. The watch still owns the offered transaction.
		status, raw = s.request(t, http.MethodPost, path+"/expire", s.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, decUSD(0), balance())
		s.node.AdvanceBlocks(400)
		s.clock.Advance(8 * 24 * time.Hour)
		eventually(t, func() bool { return balance() == decUSD(4_000_000) }, 20*time.Second, 50*time.Millisecond)
	})

	t.Run("OR-J37-S75/an-unpaid-reference-is-read-less-often-as-it-ages", func(t *testing.T) {
		s := newSolanaWorld(t, false, solanaFixtureOptions{manualFleet: true})
		invoice := s.invoice(t, false)
		s.walletTransaction(t, invoice)
		reference := invoice.Payment.NextAction.Payload["reference"]
		table := pgx.Identifier{s.schema, "payment_collections"}.Sanitize()
		var created, next time.Time
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT created_at, next_attempt_at FROM "+table+" WHERE reference = $1 AND rail_state ? 'watch_ends_at'", reference).Scan(&created, &next))
		require.WithinDuration(t, created, next, 3*time.Second)
		sequence := pgx.Identifier{s.schema, "scan_progress_writes"}.Sanitize()
		function := pgx.Identifier{s.schema, "count_scan_progress_writes"}.Sanitize()
		_, err := s.pool.Exec(t.Context(), "CREATE SEQUENCE "+sequence+"; CREATE FUNCTION "+function+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM nextval('"+sequence+"'); RETURN NEW; END $$; CREATE TRIGGER count_scan_progress_writes AFTER UPDATE OF rail_state ON "+table+" FOR EACH ROW WHEN ("+
			"(OLD.rail_state -> 'seen_until', OLD.rail_state -> 'scan_stack', OLD.rail_state -> 'scan_below') IS DISTINCT FROM (NEW.rail_state -> 'seen_until', NEW.rail_state -> 'scan_stack', NEW.rail_state -> 'scan_below')"+
			") EXECUTE FUNCTION "+function+"()")
		require.NoError(t, err)
		startFleet(t, s.world)
		for _, step := range []struct {
			age, interval time.Duration
		}{{0, 3 * time.Second}, {2 * time.Minute, 12 * time.Second}, {10 * time.Minute, 30 * time.Second}} {
			at := created.Add(step.age)
			reads := s.wire.historyReads(reference)
			switch step.age {
			case 0:
				reads = 0
			case 2 * time.Minute:
				// The clock moves after the poller read it and before it arms
				// its sleep: it sleeps past the move until woken.
				release := s.timers.holdArming(t, func() { s.wakePoller(t) })
				s.advance(t, at.Sub(s.clock.Now()))
				release()
			default:
				s.advance(t, at.Sub(s.clock.Now()))
			}
			eventually(t, func() bool {
				if s.clock.Now().Before(at.Add(time.Second)) {
					s.advance(t, 100*time.Millisecond)
				}
				err := s.pool.QueryRow(t.Context(), "SELECT next_attempt_at FROM "+table+" WHERE reference = $1", reference).Scan(&next)
				return err == nil && s.wire.historyReads(reference) > reads && next.After(s.clock.Now()) && next.Before(at.Add(45*time.Second))
			}, 10*time.Second, 20*time.Millisecond)
			require.WithinDuration(t, at.Add(step.interval), next, 2*time.Second, "reference age %s", step.age)
			if step.age == 0 {
				require.LessOrEqual(t, next.Sub(s.clock.Now()), 3*time.Second)
			}
		}
		var called bool
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT is_called FROM "+sequence).Scan(&called))
		require.False(t, called, "an idle read writes no scan progress")
	})
	t.Run("OR-J37-S02/signed-pull-survives-process-death-before-network-submission", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		// The period's pull is due its margin after the period end.
		s.clock.advanceTo(due.Add(time.Minute))
		queue := hostFleet(t, s.world)
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		defer gate.unblock()
		s.wire.mu.Lock()
		s.wire.gate = gate
		s.wire.mu.Unlock()
		beforeSends := s.wire.sends()
		child := startWorkerProcess(t, s.world, nil)
		select {
		case <-gate.arrived:
		case <-time.After(20 * time.Second):
			t.Fatal("signed pull did not reach the external send barrier")
		}
		signed := <-s.wire.signed
		tx, err := solanago.TransactionFromBase64(signed)
		require.NoError(t, err)
		require.NoError(t, tx.VerifySignatures())
		sig := tx.Signatures[0].String()
		jobs, err := queue.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
		require.NoError(t, err)
		require.NotEmpty(t, jobs.Jobs)
		child.kill(t)
		select {
		case <-s.wire.aborted:
		case <-time.After(5 * time.Second):
			t.Fatal("the killed process did not abandon its unsent RPC")
		}
		gate.unblock()
		require.EqualValues(t, 10_000_000, s.node.Balance(s.treasury.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)))
		s.clock.Advance(20 * time.Minute)
		lapseClaims(t, s.world)
		replacement := startWorkerProcess(t, s.world, nil)
		for _, job := range jobs.Jobs {
			_, err := queue.Insert(t.Context(), replayedOperation{Payload: job.EncodedArgs}, &river.InsertOpts{Queue: queueBilling})
			require.NoError(t, err)
		}
		eventually(t, func() bool { return s.wire.read(sig) }, 20*time.Second, 20*time.Millisecond, "replacement must know the exact signature written before the original send")
		// The read is seen on arrival. The verdict schedules the next read from
		// the clock at the instant it is recorded, so it is recorded before the
		// transaction lands and the clock moves.
		operations := pgx.Identifier{s.schema, "actions"}.Sanitize()
		t.Cleanup(func() {
			if !t.Failed() {
				return
			}
			var state string
			err := s.pool.QueryRow(context.Background(), "SELECT format('status=%s attempts=%s next_attempt_at=%s lease_expires_at=%s reason=%s', status, attempts, next_attempt_at, lease_expires_at, last_failure_reason) FROM "+operations+" WHERE intent_type = 'solana_pull' ORDER BY created_at, id LIMIT 1").Scan(&state)
			t.Logf("pull operation at %s: %s (%v)", s.clock.Now().UTC().Format(time.RFC3339), state, err)
			wakes, err := queue.JobList(context.Background(), river.NewJobListParams().Kinds("openrails.provider_operation").First(100))
			if err != nil {
				t.Logf("pull operation jobs: %v", err)
				return
			}
			for _, job := range wakes.Jobs {
				t.Logf("pull operation job %d: state=%s attempt=%d scheduled_at=%s", job.ID, job.State, job.Attempt, job.ScheduledAt.UTC().Format(time.RFC3339))
			}
		})
		eventually(t, func() bool {
			var unresolved bool
			err := s.pool.QueryRow(t.Context(), "SELECT status = 'unknown_needs_verify' AND lease_expires_at IS NULL AND last_failure_reason = 'recorded pull signature still unresolved' FROM "+operations+" WHERE intent_type = 'solana_pull' ORDER BY created_at, id LIMIT 1").Scan(&unresolved)
			return err == nil && unresolved
		}, 20*time.Second, 20*time.Millisecond, "replacement must record the unresolved signature before it lands")
		require.Equal(t, beforeSends+1, s.wire.sends(), "unknown signature is not permission to submit another pull")
		landedAt := s.clock.Now()
		landed, err := s.node.Land(tx, landedAt)
		require.NoError(t, err)
		require.Equal(t, sig, landed.String())
		s.toNextRead(t)
		replacement.advance(t, s.clock.Now())
		for _, job := range jobs.Jobs {
			for range 2 {
				_, err := queue.Insert(t.Context(), replayedOperation{Payload: job.EncodedArgs}, &river.InsertOpts{Queue: queueBilling})
				require.NoError(t, err)
			}
		}
		s.renewed(t, sub, landedAt.Add(168*time.Hour))
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		var recorded bool
		for _, payment := range payments.Items {
			recorded = recorded || payment.TransactionID == sig
		}
		require.True(t, recorded)
		require.Equal(t, beforeSends+1, s.wire.sends())
		replacement.kill(t)
	})
	t.Run("OR-J37-S04/duplicate-confirmations-and-workers-cannot-pull-a-period-twice", func(t *testing.T) {
		s := newSolanaWorld(t, true, solanaFixtureOptions{freshWallet: true})
		invoice, sub := s.subscribe(t)
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		for range 2 {
			s.confirm(t, invoice, paid.Items[0].TransactionID)
		}
		due := *sub.CurrentPeriodEndsAt
		s.clock.advanceTo(due.Add(pullMargin))
		fleet := startFleet(t, s.world)
		// Two wakes of the period's pull run at once.
		for _, job := range operationJobs(t, fleet) {
			_, err := fleet.Insert(t.Context(), replayedOperation{Payload: job.EncodedArgs}, &river.InsertOpts{Queue: queueBilling})
			require.NoError(t, err)
		}
		wakeOperations(t, fleet)
		s.renewed(t, sub, due.Add(pullMargin).Add(168*time.Hour))
		settleOperations(t, fleet)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		s.renewed(t, sub, due.Add(pullMargin).Add(168*time.Hour))
	})
	t.Run("OR-J37-S63/a-wallet-that-is-the-plans-cranker-is-refused-a-co-signed-subscribe", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		usdc := solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)
		// Funded and delegated, so only the cranker identity can refuse it.
		s.node.Fund(s.cranker.PublicKey(), usdc, 100_000_000)
		require.NoError(t, s.node.Authority(s.cranker.PublicKey(), usdc, 123))
		invoice := s.invoice(t, true)
		sends := s.wire.sends()
		status, raw := s.request(t, http.MethodPost, "/v1/invoices/"+invoice.ID.String()+"/solana-pay", s.aliceToken, map[string]string{"account": s.cranker.PublicKey().String()})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"invalid_param"`)
		var prepared struct {
			Transaction string `json:"transaction"`
		}
		require.NoError(t, json.Unmarshal(raw, &prepared))
		require.Empty(t, prepared.Transaction, "the cranker signs no transaction for its own wallet")
		require.Equal(t, sends, s.wire.sends())
		require.EqualValues(t, 100_000_000, s.node.Balance(s.cranker.PublicKey(), usdc))
		s.noAccess(t, invoice)
	})
	t.Run("OR-J37-S05", func(t *testing.T) {
		t.Run("wrong-chain-identity", func(t *testing.T) {
			s := newSolanaWorld(t, false, solanaFixtureOptions{network: "mainnet"})
			product, err := invoke[*billing.Product](t.Context(), s.alpha, "CreateProduct", billing.CreateProductParams{Key: "wrong-chain", DisplayName: "Wrong chain"})
			require.NoError(t, err)
			price, err := invoke[*billing.Price](t.Context(), s.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)}})
			require.NoError(t, err)
			status, raw := s.request(t, http.MethodPost, "/v1/me/checkout-sessions", s.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Payment: &billing.PaymentParams{TokenSymbol: "USDC"}}, map[string]string{"Idempotency-Key": "wrong-chain-purchase"})
			require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
			require.Contains(t, string(raw), `"code":"payment_option_unavailable"`)
			payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: billing.CustomerID(uuid.MustParse(s.alice.ID))})
			require.NoError(t, err)
			require.Empty(t, payments.Items)
			require.Zero(t, s.wire.sends())
		})
		t.Run("foreign-wallet-and-unrelated-instructions", func(t *testing.T) {
			s := newSolanaWorld(t, true)
			invoice := s.invoice(t, true)
			status, raw := s.request(t, http.MethodPost, "/v1/invoices/"+invoice.ID.String()+"/solana-pay", s.aliceToken, map[string]string{"account": "invalid-wallet"})
			require.Equal(t, http.StatusBadRequest, status, string(raw))
			s.walletTransaction(t, invoice)
			foreign := solanago.NewWallet().PublicKey()
			status, raw = s.request(t, http.MethodPost, "/v1/invoices/"+invoice.ID.String()+"/solana-pay", s.aliceToken, map[string]string{"account": foreign.String()})
			require.Equal(t, http.StatusConflict, status, string(raw))
			sig, err := s.node.Pay(solanafake.Transfer{Payer: foreign, Recipient: s.treasury.PublicKey().String(), Mint: solanafake.DevnetUSDCMint, Amount: 10_000_000, Reference: invoice.Payment.NextAction.Payload["reference"], BlockTime: s.clock.Now()})
			require.NoError(t, err)
			status, raw = s.request(t, http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/confirm", s.aliceToken, billing.ConfirmParams{Signature: ptr(sig)})
			require.Equal(t, http.StatusBadRequest, status, string(raw))
			s.noAccess(t, invoice)
			payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: invoice.CustomerID})
			require.NoError(t, err)
			require.Empty(t, payments.Items)
		})
		for _, fault := range []string{"BlockhashNotFound", "insufficient funds for fee"} {
			t.Run(fault, func(t *testing.T) {
				s := newSolanaWorld(t, true)
				_, sub := s.subscribe(t)
				s.wire.mu.Lock()
				s.wire.failure = fault
				s.wire.mu.Unlock()
				s.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(pullMargin))
				before := s.wire.sends()
				fleet := startFleet(t, s.world)
				wakeOperations(t, fleet)
				eventually(t, func() bool { return s.wire.sends() > before }, 20*time.Second, 20*time.Millisecond, "the explicit external RPC refusal must actually occur")
				settleOperations(t, fleet)
				current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
				require.NoError(t, err)
				same(t, sub.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt)
				payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
				require.NoError(t, err)
				require.Len(t, payments.Items, 1)
				require.EqualValues(t, 10_000_000, s.node.Balance(s.treasury.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)))
				require.EqualValues(t, 90_000_000, s.node.Balance(s.payer.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)))
				facts, err := invoke[*billing.EventPage](t.Context(), s.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled"}, Limit: 100})
				require.NoError(t, err)
				require.Len(t, facts.Data, 1)
			})
		}
	})
	t.Run("OR-J37-S01/foreign-or-underpaid-transfer-cannot-settle-the-invoice", func(t *testing.T) {
		s := newSolanaWorld(t, false, solanaFixtureOptions{manualFleet: true})
		invoice := s.invoice(t, false)
		prepared := s.walletTransaction(t, invoice)
		action := invoice.Payment.NextAction
		require.Equal(t, solanafake.DevnetUSDCMint, action.Payload["token_mint"])
		require.Equal(t, s.treasury.PublicKey().String(), action.Payload["recipient"])
		require.Equal(t, "10.000000", action.Payload["token_amount"])
		ref := action.Payload["reference"]
		require.NotEmpty(t, ref)
		base := solanafake.Transfer{Payer: s.payer.PublicKey(), Recipient: s.treasury.PublicKey().String(), Mint: solanafake.DevnetUSDCMint, Amount: 10_000_000, Reference: ref, BlockTime: s.clock.Now(), Memo: solanaMemo(t, prepared)}
		var invalidSignatures []string
		for _, profile := range []string{"foreign-treasury", "wrong-mint", "underpaid"} {
			t.Run(profile, func(t *testing.T) {
				bad := base
				switch profile {
				case "foreign-treasury":
					bad.Recipient = solanago.NewWallet().PublicKey().String()
				case "wrong-mint":
					bad.Mint = solanafake.DevnetSOLMint
				case "underpaid":
					bad.Amount = 9_000_000
				}
				sig, err := s.node.Pay(bad)
				require.NoError(t, err)
				invalidSignatures = append(invalidSignatures, sig)
				s.confirm(t, invoice, sig)
				s.noAccess(t, invoice)
			})
		}
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		defer gate.unblock()
		s.wire.mu.Lock()
		s.wire.historyGate = gate
		s.wire.mu.Unlock()
		startFleet(t, s.world)
		select {
		case <-gate.arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("the poller never read the invalid transfers")
		}
		sig, err := s.node.Pay(base)
		require.NoError(t, err)
		s.confirm(t, invoice, sig)
		gate.unblock()
		eventually(t, func() bool {
			for _, invalid := range invalidSignatures {
				if !s.wire.read(invalid) {
					return false
				}
			}
			return true
		}, 10*time.Second, 20*time.Millisecond)
		s.noAccess(t, invoice)
		// The in-flight history response did not contain the later payment.
		// Let the injected business clock advance through normal rechecks;
		// waiting in wall time alone leaves the next poll permanently in future.
		eventually(t, func() bool {
			s.clock.Advance(time.Second)
			current, err := s.alpha.Invoices().Get(t.Context(), invoice.ID)
			return err == nil && current.Status == billing.InvoicePaid
		}, 20*time.Second, 100*time.Millisecond)
		s.paid(t, invoice, sig)
	})
	t.Run("OR-J37-S03/unknown-reverted-and-unfinalized-transfers-do-not-create-money", func(t *testing.T) {
		s := newSolanaWorld(t, false)
		invoice := s.invoice(t, false)
		prepared := s.walletTransaction(t, invoice)
		unknown, err := s.payer.PrivateKey.Sign([]byte("unknown chain transaction"))
		require.NoError(t, err)
		s.confirm(t, invoice, unknown.String())
		s.noAccess(t, invoice)
		transfer := solanafake.Transfer{Payer: s.payer.PublicKey(), Recipient: s.treasury.PublicKey().String(), Mint: solanafake.DevnetUSDCMint, Amount: 10_000_000, Reference: invoice.Payment.NextAction.Payload["reference"], BlockTime: s.clock.Now(), Failed: true, Memo: solanaMemo(t, prepared)}
		reverted, err := s.node.Pay(transfer)
		require.NoError(t, err)
		s.confirm(t, invoice, reverted)
		s.noAccess(t, invoice)
		transfer.Failed, transfer.Confirmed = false, true
		beforeReads := s.wire.historyReads(transfer.Reference)
		sig, err := s.node.Pay(transfer)
		require.NoError(t, err)
		s.clock.Advance(4 * time.Second)
		s.confirm(t, invoice, sig)
		eventually(t, func() bool { return s.wire.historyReads(transfer.Reference) > beforeReads }, 10*time.Second, 20*time.Millisecond)
		holds(t, func() bool {
			current, err := s.alpha.Invoices().Get(t.Context(), invoice.ID)
			return err != nil || current.Status != billing.InvoicePaid
		}, 1200*time.Millisecond, 30*time.Millisecond, "a merely confirmed transfer must not settle before finality")
		s.noAccess(t, invoice)
		s.node.Finalize(sig)
		s.clock.Advance(4 * time.Second)
		for range 2 {
			s.confirm(t, invoice, sig)
		}
		s.paid(t, invoice, sig)
	})
	t.Run("OR-J37-S73/a-first-subscription-payment-confirmed-and-not-finalized-enrolls-nothing-until-it-finalizes", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		invoice := s.invoice(t, true)
		tx := s.walletTransaction(t, invoice)
		sig, err := s.node.LandConfirmed(tx, s.clock.Now())
		require.NoError(t, err)
		sends := s.wire.sends()
		pending := s.confirm(t, invoice, sig.String())
		require.NotEqual(t, billing.InvoicePaid, pending.Status, "a confirmed transaction is landed, its settlement pending")
		s.noAccess(t, invoice)
		subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), s.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: invoice.CustomerID})
		require.NoError(t, err)
		require.Empty(t, subs.Items, "nothing is enrolled before finality")
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: invoice.CustomerID})
		require.NoError(t, err)
		require.Empty(t, payments.Items)
		require.Equal(t, sends, s.wire.sends(), "the server sends nothing for a pending first payment")

		s.node.Finalize(sig.String())
		s.confirm(t, invoice, sig.String())
		s.paid(t, invoice, sig.String())
		subs, err = invoke[*billing.ListPage[billing.Subscription]](t.Context(), s.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: invoice.CustomerID})
		require.NoError(t, err)
		require.Len(t, subs.Items, 1)
		require.Equal(t, billing.SubscriptionActive, subs.Items[0].Status)
		require.Equal(t, sends, s.wire.sends())
	})
	t.Run("OR-J37-S80/a-transfer-the-poll-reads-twice-is-credited-once", func(t *testing.T) {
		s := newSolanaWorld(t, false, solanaFixtureOptions{manualFleet: true})
		invoice := s.invoice(t, false)
		memo := solanaMemo(t, s.walletTransaction(t, invoice))
		ref := invoice.Payment.NextAction.Payload["reference"]
		sig := s.payReference(t, invoice, memo, 10_000_000, s.clock.Now())
		startFleet(t, s.world)
		s.paidByPoll(t, invoice)
		s.paid(t, invoice, sig)

		// The watch forgets how far it read: the next read walks the
		// reference's whole history again and meets the credited transfer.
		reads := s.wire.readCount(sig)
		s.rescan(t, ref)
		eventually(t, func() bool {
			s.advance(t, time.Second)
			return s.wire.readCount(sig) > reads && s.scannedThrough(t, ref) == sig
		}, 20*time.Second, 100*time.Millisecond, "the transfer is read again and the walk completes")
		s.paid(t, invoice, sig)
		require.Empty(t, s.unbookedTransfers(t), "a transfer read again is settled already: it raises nothing")
	})
	t.Run("OR-J37-S81/money-a-transfer-brings-uncredited-is-kept-under-the-transfer-and-grants-nothing", func(t *testing.T) {
		s := newSolanaWorld(t, false, solanaFixtureOptions{manualFleet: true})
		invoice := s.invoice(t, false)
		memo := solanaMemo(t, s.walletTransaction(t, invoice))
		ref := invoice.Payment.NextAction.Payload["reference"]
		short := s.payReference(t, invoice, memo, 9_000_000, s.clock.Now())
		// Past the credit deadline: the quote's 15 minutes and the late window's 30.
		s.clock.Advance(46 * time.Minute)
		late := s.payReference(t, invoice, memo, 10_000_000, s.clock.Now())
		startFleet(t, s.world)
		eventually(t, func() bool {
			s.advance(t, time.Second)
			kept := s.unbookedTransfers(t)
			return kept[short] == "underpaid" && kept[late] == "late"
		}, 20*time.Second, 100*time.Millisecond, "each uncredited transfer is an item under it")
		s.noAccess(t, invoice)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: invoice.CustomerID})
		require.NoError(t, err)
		require.Empty(t, payments.Items, "nothing is credited")

		// The item keeps what a refund needs.
		var evidence map[string]any
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT body -> 'metadata' FROM "+pgx.Identifier{s.schema, "incident_items"}.Sanitize()+
			" WHERE type = 'ledger.unbooked' AND key = $1", "solana-pay:"+short).Scan(&evidence))
		require.Equal(t, "9000000", evidence["received_amount"])
		require.Equal(t, "10000000", evidence["expected_amount"])
		require.Equal(t, s.payer.PublicKey().String(), evidence["payer"])
		require.Equal(t, s.treasury.PublicKey().String(), evidence["recipient"])
		require.Equal(t, ref, evidence["reference"])

		// A person refunds the short transfer and dismisses its item saying how.
		unbooked := s.unbooked(t)
		require.Len(t, unbooked, 1, "one incident holds every uncredited transfer")
		_, err = invoke[*billing.Incident](t.Context(), s.alpha, "DismissIncident", unbooked[0].ID, billing.DismissIncidentParams{Item: "solana-pay:" + short, Reason: "refunded 9 USDC to the payer"})
		require.NoError(t, err)

		// Read again, neither transfer is raised again or credited.
		reads := s.wire.readCount(short)
		s.rescan(t, ref)
		eventually(t, func() bool {
			s.advance(t, time.Second)
			return s.wire.readCount(short) > reads && s.scannedThrough(t, ref) == late
		}, 20*time.Second, 100*time.Millisecond, "the history is read again")
		require.Equal(t, map[string]string{late: "late"}, s.unbookedTransfers(t), "the dismissed item stays settled")
		s.noAccess(t, invoice)
	})
	t.Run("OR-J37-S82/a-second-transfer-to-a-paid-reference-is-kept-and-credits-nothing", func(t *testing.T) {
		s := newSolanaWorld(t, false, solanaFixtureOptions{manualFleet: true})
		invoice := s.invoice(t, false)
		memo := solanaMemo(t, s.walletTransaction(t, invoice))
		first := s.payReference(t, invoice, memo, 10_000_000, s.clock.Now())
		startFleet(t, s.world)
		s.paidByPoll(t, invoice)
		s.clock.Advance(time.Minute)
		second := s.payReference(t, invoice, memo, 10_000_000, s.clock.Now())
		eventually(t, func() bool {
			s.advance(t, time.Second)
			return s.unbookedTransfers(t)[second] == "already_paid"
		}, 20*time.Second, 100*time.Millisecond, "the second transfer is a record under it")
		s.paid(t, invoice, first)
		require.NotContains(t, s.unbookedTransfers(t), first)
	})
	t.Run("OR-J37-S92/a-watch-no-read-can-finish-past-its-end-stops-and-is-raised", func(t *testing.T) {
		t.Run("reads-failing-for-a-day", func(t *testing.T) {
			s := newSolanaWorld(t, false, solanaFixtureOptions{manualFleet: true})
			invoice := s.invoice(t, false)
			s.walletTransaction(t, invoice)
			id, ends := s.watchOf(t, invoice)
			// Every history read fails, as a node fallen behind answers.
			s.wire.refuse("getSignaturesForAddress")
			fleet := startFleet(t, s.world)
			// Past its end the watch reads on through a failure that may pass.
			s.advance(t, ends.Add(time.Hour).Sub(s.clock.Now()))
			// An hourly billing pass running past the quote deadline must not
			// expire an unread Solana Pay collection without chain evidence.
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			reads := s.wire.count("getSignaturesForAddress")
			eventually(t, func() bool {
				s.advance(t, time.Minute)
				return s.wire.count("getSignaturesForAddress") > reads
			}, 20*time.Second, 100*time.Millisecond, "the failing read is tried again")
			require.True(t, s.watching(t, id))
			// A day past its end it stops and is raised.
			s.unwatched(t, invoice, id, ends.Add(watchReadGrace), "read_failing")
			// Even after the watch is abandoned, a billing pass leaves it open.
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			var after string
			require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT status FROM "+pgx.Identifier{s.schema, "payment_collections"}.Sanitize()+" WHERE id = $1", id).Scan(&after))
			require.Equal(t, "requires_action", after, "no evidence, no action: billing pass must not close an unwatched Solana Pay collection")
		})
		t.Run("a-node-without-the-history", func(t *testing.T) {
			s := newSolanaWorld(t, false, solanaFixtureOptions{manualFleet: true})
			invoice := s.invoice(t, false)
			memo := solanaMemo(t, s.walletTransaction(t, invoice))
			id, ends := s.watchOf(t, invoice)
			ref := invoice.Payment.NextAction.Payload["reference"]
			short := s.payReference(t, invoice, memo, 9_000_000, s.clock.Now())
			startFleet(t, s.world)
			eventually(t, func() bool {
				s.advance(t, time.Second)
				return s.scannedThrough(t, ref) == short
			}, 20*time.Second, 100*time.Millisecond, "the short transfer is read")
			// The node answering has pruned the history: no read past the
			// transfer can be proven whole, past the end at once.
			s.node.Forget(short, 1_000_000)
			s.unwatched(t, invoice, id, ends.Add(time.Minute), "history_gap")
		})
	})
	t.Run("OR-J37-S93/a-read-begun-before-a-watch-ends-does-not-end-it", func(t *testing.T) {
		s := newSolanaWorld(t, false, solanaFixtureOptions{manualFleet: true})
		invoice := s.invoice(t, false)
		memo := solanaMemo(t, s.walletTransaction(t, invoice))
		id, ends := s.watchOf(t, invoice)
		// The poller reads the reference a minute before the watch ends; the
		// answer arrives after it.
		s.clock.Advance(ends.Add(-time.Minute).Sub(s.clock.Now()))
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		t.Cleanup(gate.unblock)
		s.wire.mu.Lock()
		s.wire.historyGate = gate
		s.wire.mu.Unlock()
		startFleet(t, s.world)
		select {
		case <-gate.arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("the poller never read the reference")
		}
		// A transfer lands in the watch's last minute, after the answer was taken.
		late := s.payReference(t, invoice, memo, 10_000_000, s.clock.Now())
		s.clock.Advance(2 * time.Minute)
		gate.unblock()
		eventually(t, func() bool {
			s.advance(t, 10*time.Minute)
			_, recorded := s.unbookedTransfers(t)[late]
			return recorded
		}, 20*time.Second, 100*time.Millisecond, "a read begun past the end finds the transfer and a person is told")
		eventually(t, func() bool {
			s.advance(t, 10*time.Minute)
			return !s.watching(t, id)
		}, 20*time.Second, 100*time.Millisecond, "then the watch ends")
	})
	t.Run("OR-J37-S86/an-expired-quote-offers-its-transaction-again-until-it-can-no-longer-land", func(t *testing.T) {
		s := newSolanaWorld(t, false)
		invoice := s.invoice(t, false)
		first := s.walletTransaction(t, invoice)
		path := "/v1/invoices/" + invoice.ID.String() + "/solana-pay"
		// The quote expires; the chain can still include the transaction offered.
		s.clock.Advance(16 * time.Minute)
		again := s.walletPayable(t, path)
		require.Equal(t, first.Signatures[0], again.Signatures[0], "the wallet is offered the same transaction: two payable ones could both land")
		require.Equal(t, solanaMemo(t, first), solanaMemo(t, again))
		// Once the chain finalizes past its last valid block, a fresh quote replaces it.
		s.node.AdvanceBlocks(200)
		fresh := s.walletPayable(t, path)
		require.NotEqual(t, solanaMemo(t, first), solanaMemo(t, fresh), "a fresh quote is a new collection")
	})
	t.Run("OR-J37-S97/a-skewed-replica-never-seizes-another-replicas-live-solana-pay-watch-lease", func(t *testing.T) {
		s := newSolanaWorld(t, false, solanaFixtureOptions{manualFleet: true})
		invoice := s.invoice(t, false)
		memo := solanaMemo(t, s.walletTransaction(t, invoice))
		reference := invoice.Payment.NextAction.Payload["reference"]
		id, _ := s.watchOf(t, invoice)

		ahead := newBusinessClock(t, s.clock.Now().Add(3*time.Minute))
		set := newReplicaSet(t, s.world, 2, func(_ int, _ *embedded.Config, deps *embedded.Deps) { deps.Clock = ahead })
		pollerA := engine.Graph(set.replicas[0].engine).Runtime.SolanaPayPoller
		pollerB := engine.Graph(set.replicas[1].engine).Runtime.SolanaPayPoller

		// Replica A claims the watch and stalls mid-read on the RPC boundary.
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		t.Cleanup(gate.unblock)
		s.wire.mu.Lock()
		s.wire.historyGate = gate
		s.wire.mu.Unlock()

		pollADone := make(chan error, 1)
		go func() { pollADone <- pollerA.PollOnce(t.Context()) }()
		select {
		case <-gate.arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("replica A never claimed and read the watch")
		}

		table := pgx.Identifier{s.schema, "payment_collections"}.Sanitize()
		var leaseA *time.Time
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT lease_expires_at FROM "+table+" WHERE id = $1", id).Scan(&leaseA))
		require.NotNil(t, leaseA, "claimed watch carries a live DB-clock lease")

		// Replica B's clock is three minutes ahead (past the 1m lease duration on
		// app time): it must not seize Replica A's live DB lease.
		require.NoError(t, pollerB.PollOnce(t.Context()))
		require.Equal(t, 1, s.wire.historyReads(reference), "a replica three minutes ahead cannot seize a live watch lease")
		var leaseAfterB *time.Time
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT lease_expires_at FROM "+table+" WHERE id = $1", id).Scan(&leaseAfterB))
		require.NotNil(t, leaseAfterB)
		sameInstant(t, *leaseA, *leaseAfterB, "replica A keeps its live lease untouched")

		// Release Replica A: its pass finishes cleanly and drops its lease.
		s.wire.mu.Lock()
		s.wire.historyGate = nil
		s.wire.mu.Unlock()
		gate.unblock()
		require.NoError(t, <-pollADone)

		// Once the customer pays and the watch is due, Replica B claims and settles it once.
		sig := s.payReference(t, invoice, memo, 10_000_000, s.clock.Now())
		require.NoError(t, pollerB.PollOnce(t.Context()))
		current, err := s.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, current.Status)
		require.NotNil(t, current.Payment.PaymentID)
		payment, err := s.alpha.Payments().Get(t.Context(), *current.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, sig, payment.TransactionID)
	})
}

// payReference lands a transfer of amount on the invoice's reference at
// landedAt, stamped with its wallet transaction's memo, and returns its
// signature.
func (s *solanaWorld) payReference(t *testing.T, invoice billing.Invoice, memo string, amount uint64, landedAt time.Time) string {
	t.Helper()
	sig, err := s.node.Pay(solanafake.Transfer{Payer: s.payer.PublicKey(), Recipient: s.treasury.PublicKey().String(), Mint: solanafake.DevnetUSDCMint,
		Amount: amount, Reference: invoice.Payment.NextAction.Payload["reference"], BlockTime: landedAt, Memo: memo})
	require.NoError(t, err)
	return sig
}

// paidByPoll waits for the poller to settle the invoice.
func (s *solanaWorld) paidByPoll(t *testing.T, invoice billing.Invoice) {
	t.Helper()
	eventually(t, func() bool {
		s.advance(t, time.Second)
		current, err := s.alpha.Invoices().Get(t.Context(), invoice.ID)
		return err == nil && current.Status == billing.InvoicePaid
	}, 20*time.Second, 100*time.Millisecond, "the poller credits the transfer")
}

// watchReadGrace is how long past its end a watch whose reads keep failing
// is read.
const watchReadGrace = 24 * time.Hour

// watchOf is the invoice's Solana Pay collection and when its watch ends.
func (s *solanaWorld) watchOf(t *testing.T, invoice billing.Invoice) (uuid.UUID, time.Time) {
	t.Helper()
	var id uuid.UUID
	var ends string
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT id, rail_state ->> 'watch_ends_at' FROM "+pgx.Identifier{s.schema, "payment_collections"}.Sanitize()+
		" WHERE reference = $1", invoice.Payment.NextAction.Payload["reference"]).Scan(&id, &ends))
	at, err := time.Parse(time.RFC3339Nano, ends)
	require.NoError(t, err)
	return id, at
}

// watching reports a collection whose reference the poller still reads.
func (s *solanaWorld) watching(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	var on bool
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT rail_state ? 'watch_ends_at' FROM "+pgx.Identifier{s.schema, "payment_collections"}.Sanitize()+
		" WHERE id = $1", id).Scan(&on))
	return on
}

// unwatched moves the clock to at and waits for the collection's watch to stop
// as unreadable for why: raised for a person, the collection and its bill as
// they were.
func (s *solanaWorld) unwatched(t *testing.T, invoice billing.Invoice, id uuid.UUID, at time.Time, why string) {
	t.Helper()
	operations := pgx.Identifier{s.schema, "payment_collections"}.Sanitize()
	collection := func() (status string, settled *string) {
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT status, transaction_id FROM "+operations+" WHERE id = $1", id).Scan(&status, &settled))
		return status, settled
	}
	status, settled := collection()
	s.advance(t, at.Sub(s.clock.Now()))
	eventually(t, func() bool {
		s.advance(t, time.Minute)
		return !s.watching(t, id)
	}, 20*time.Second, 100*time.Millisecond, "the watch stops")
	var reason string
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT body ->> 'reason' FROM "+pgx.Identifier{s.schema, "incident_items"}.Sanitize()+
		" WHERE type = 'operation.unsettled' AND key = $1 AND cleared_at IS NULL", id.String()).Scan(&reason))
	require.Equal(t, why, reason, "a person is told to read the chain")
	after, afterSettled := collection()
	require.Equal(t, status, after, "no evidence, no action: the collection is not closed by it")
	require.Equal(t, settled, afterSettled)
	current, err := s.alpha.Invoices().Get(t.Context(), invoice.ID)
	require.NoError(t, err)
	require.NotEqual(t, billing.InvoicePaid, current.Status)
}

// rescan makes the reference's watch forget how far it read, due now.
func (s *solanaWorld) rescan(t *testing.T, reference string) {
	t.Helper()
	tag, err := s.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{s.schema, "payment_collections"}.Sanitize()+
		" SET rail_state = rail_state - ARRAY['seen_until', 'scan_stack', 'scan_below']::text[], next_attempt_at = $2 WHERE reference = $1 AND rail_state ? 'watch_ends_at'", reference, s.clock.Now())
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected(), "the collection is still watched")
	s.wakePoller(t)
}

// scannedThrough is the newest signature the reference's watch has read
// through.
func (s *solanaWorld) scannedThrough(t *testing.T, reference string) string {
	t.Helper()
	var seen *string
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT rail_state ->> 'seen_until' FROM "+pgx.Identifier{s.schema, "payment_collections"}.Sanitize()+
		" WHERE reference = $1", reference).Scan(&seen))
	if seen == nil {
		return ""
	}
	return *seen
}

// unbookedTransfers are the open items of uncredited Solana transfers, by
// signature, with why each was not credited.
func (s *solanaWorld) unbookedTransfers(t *testing.T) map[string]string {
	t.Helper()
	rows, err := s.pool.Query(t.Context(), "SELECT substr(key, length('solana-pay:') + 1), body -> 'metadata' ->> 'review_reason' FROM "+
		pgx.Identifier{s.schema, "incident_items"}.Sanitize()+" WHERE type = 'ledger.unbooked' AND key LIKE 'solana-pay:%' AND cleared_at IS NULL")
	require.NoError(t, err)
	out := map[string]string{}
	for rows.Next() {
		var sig, reason string
		require.NoError(t, rows.Scan(&sig, &reason))
		out[sig] = reason
	}
	require.NoError(t, rows.Err())
	return out
}
