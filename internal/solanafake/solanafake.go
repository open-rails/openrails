// Package solanafake is a loopback Solana JSON-RPC node for tests
// (Deps.ProviderEndpoints.SolanaRPCURL). It serves declared mints, token accounts,
// plans, subscription authorities and subscriptions, and lands signed
// transactions, plan creation, subscribe, cancel and resume among them, as the
// chain would: signatures must verify, token moves apply all-or-nothing, v0
// transactions need opting in, and each commitment sees only what reached it.
package solanafake

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/programs/token"

	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/integrations/solana/subscriptions"
)

// Devnet mints of the tokens OpenRails accepts.
const (
	DevnetSOLMint  = "So11111111111111111111111111111111111111112"
	DevnetUSDCMint = "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU"
)

type tokenAccount struct {
	owner, mint solanago.PublicKey
	amount      uint64
	// revoked: the owner revoked the account's delegate, so no pull moves it.
	revoked bool
}

// programError is an instruction's on-chain Custom code.
type programError struct {
	code int
	msg  string
}

func (e *programError) Error() string { return e.msg }

// Custom codes the fake answers with; any other refusal is Custom 1.
const (
	codeTokenOwnerMismatch       = 4
	codeNotSigner                = 100
	codeUnauthorized             = 130
	codeAccountNotWritable       = 131
	codePeriodAlreadyPaid        = 400
	codePlanExpired              = 501
	codeNotPlanOwner             = 504
	codeUnauthorizedDestination  = 506
	codeSubscriptionCanceled     = 508
	codeInvalidPlanStatus        = 512
	codePlanImmutableAfterSunset = 513
	codeSunsetRequiresEndTs      = 514
	codePlanEndTsCannotExtend    = 520
	codeStalePlanApproval        = 522
	codeInvalidEventAuthority    = 600
	codeInvalidSelfProgram       = 604
)

type Node struct {
	server   *httptest.Server
	mu       sync.Mutex
	accounts map[string]account
	tokens   map[string]*tokenAccount
	lamports map[string]uint64
	// landed transactions by signature, and each address's signatures in
	// landing order.
	txs    map[string]*landed
	byAddr map[string][]string
	height uint64
	// token2022 holds each Token-2022 mint's extensions.
	token2022 map[string]*extensions
	// forgotten signatures this node answers as unknown, for so many reads.
	forgotten map[string]int
	// drops is how many sent transactions this node acknowledges and drops.
	drops int
	// withheld is how many sent transactions land confirmed, not finalized.
	withheld int
	// gate stalls every answer until it closes (Hold); stalled names each
	// stalled method.
	gate    chan struct{}
	stalled chan string
	// network is the cluster getGenesisHash names: devnet unless set.
	network string
	// now is the cluster clock sent transactions land at: the wall clock unless set.
	now func() time.Time
}

type extensions struct {
	decimals byte
	fee      *solanaint.TransferFee
	hook     solanago.PublicKey
}

type account struct {
	owner solanago.PublicKey
	data  []byte
}

type landed struct {
	raw       []byte
	v0        bool
	failure   any // the on-chain error; nil when it succeeded
	finalized bool
	meta      map[string]any
	memo      *string // Agave-formatted top-level SPL Memo instructions, nil when absent
	blockTime time.Time
	slot      uint64
	// before holds the accounts it names as they were before it landed; nil
	// for one that did not exist.
	before snapshot
}

// memoProgramV1ID is the legacy SPL Memo v1 program ID; solanago.MemoProgramID
// is v2. Agave extracts both into getSignaturesForAddress's memo field.
var memoProgramV1ID = solanago.MustPublicKeyFromBase58("Memo1UhkJRfHyvLMcVucJwxXeuD728EqVDDwQDxFMNo")

// agaveMemo formats top-level SPL Memo instructions identically to Agave's
// getSignaturesForAddress: "[<byte-len>] <memo>" joined with "; ", or nil when
// the transaction has no memo instructions.
func agaveMemo(tx *solanago.Transaction) *string {
	if tx == nil {
		return nil
	}
	var parts []string
	for _, inst := range tx.Message.Instructions {
		programID, err := tx.ResolveProgramIDIndex(inst.ProgramIDIndex)
		if err != nil {
			continue
		}
		if !programID.Equals(solanago.MemoProgramID) && !programID.Equals(memoProgramV1ID) {
			continue
		}
		parts = append(parts, fmt.Sprintf("[%d] %s", len(inst.Data), string(inst.Data)))
	}
	if len(parts) == 0 {
		return nil
	}
	joined := strings.Join(parts, "; ")
	return &joined
}

type snapshot struct {
	tokens   map[string]*tokenAccount
	accounts map[string]*account
}

// Transfer is one synthesized payment a test lands with Pay.
type Transfer struct {
	Payer solanago.PublicKey
	// Sender owns the token account a token transfer debits, Payer paying
	// only the fee; zero, Payer sends. Its balance shows in the meta.
	Sender    solanago.PublicKey
	Recipient string // wallet
	Mint      string // SPL or Token-2022 mint; empty or the SOL mint pays lamports
	Amount    uint64
	Reference string
	// Also names further references on the same transaction.
	Also      []string
	Memo      string
	BlockTime time.Time

	// Split pays the amount in this many transfer instructions.
	Split int
	// Inner moves the money inside another program's call: no top-level
	// transfer instruction names the recipient, only the balances change.
	Inner bool
	// Account is the token account credited instead of the recipient's
	// associated one; it is owned by the recipient.
	Account solanago.PublicKey
	// V0 lands a versioned transaction.
	V0 bool
	// Failed lands the transaction with an on-chain error; nothing moves.
	Failed bool
	// Confirmed leaves the transaction confirmed until Finalize.
	Confirmed bool
	// Garbled serves token balances no reader can parse.
	Garbled bool
}

// New starts a devnet node holding the devnet mints.
func New() *Node {
	n := &Node{lamports: map[string]uint64{}, accounts: map[string]account{}, tokens: map[string]*tokenAccount{}, txs: map[string]*landed{}, byAddr: map[string][]string{}, height: 1_000,
		token2022: map[string]*extensions{}, forgotten: map[string]int{}, network: "devnet"}
	n.Mint(DevnetSOLMint, 9)
	n.Mint(DevnetUSDCMint, 6)
	n.server = httptest.NewServer(http.HandlerFunc(n.serve))
	return n
}

// SetSOLBalance sets a native balance for monitoring tests. It does not
// simulate transaction fees or change token balances.
func (n *Node) SetSOLBalance(wallet solanago.PublicKey, lamports uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.lamports[wallet.String()] = lamports
}

func (n *Node) URL() string { return n.server.URL }

// SetClock lands sent transactions at now, a scenario's timeline.
func (n *Node) SetClock(now func() time.Time) {
	n.mu.Lock()
	n.now = now
	n.mu.Unlock()
}

// SetNetwork makes the node answer getGenesisHash as network's cluster:
// mainnet, devnet or testnet.
func (n *Node) SetNetwork(network string) {
	n.mu.Lock()
	n.network = network
	n.mu.Unlock()
}

// Hold stalls every answer until release, as a node that stops responding;
// stalled names each stalled method. A caller that gives up is let go.
func (n *Node) Hold() (stalled <-chan string, release func()) {
	gate, names := make(chan struct{}), make(chan string, 64)
	n.mu.Lock()
	n.gate, n.stalled = gate, names
	n.mu.Unlock()
	var once sync.Once
	return names, func() {
		once.Do(func() {
			n.mu.Lock()
			n.gate, n.stalled = nil, nil
			n.mu.Unlock()
			close(gate)
		})
	}
}
func (n *Node) Close() { n.server.Close() }

// Mint stores an initialized SPL Token mint account.
func (n *Node) Mint(address string, decimals byte) {
	n.put(address, solanago.TokenProgramID, mintData(decimals))
}

// Mint2022 stores an initialized Token-2022 mint account.
func (n *Node) Mint2022(address string, decimals byte) {
	n.mu.Lock()
	n.token2022[address] = &extensions{decimals: decimals}
	n.mu.Unlock()
	n.writeMint2022(address)
}

// SetTransferFee sets a Token-2022 mint's transfer fee from now on.
func (n *Node) SetTransferFee(mint string, basisPoints uint16, maximumFee uint64) {
	n.mu.Lock()
	n.token2022[mint].fee = &solanaint.TransferFee{MaximumFee: maximumFee, BasisPts: basisPoints}
	n.mu.Unlock()
	n.writeMint2022(mint)
}

// SetTransferHook sets a Token-2022 mint's transfer hook program.
func (n *Node) SetTransferHook(mint string, program solanago.PublicKey) {
	n.mu.Lock()
	n.token2022[mint].hook = program
	n.mu.Unlock()
	n.writeMint2022(mint)
}

// Forget makes the node answer sig as unknown for the next reads that name
// it, as a lagging or pruned node does.
func (n *Node) Forget(sig string, reads int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.forgotten[sig] = reads
}

// Drop makes the node acknowledge the next count sent transactions without
// landing them, as a congested leader drops them. AdvanceBlocks expires them.
func (n *Node) Drop(count int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.drops = count
}

// dropped acknowledges a sent transaction the node drops.
func (n *Node) dropped(encoded string) (solanago.Signature, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.drops == 0 {
		return solanago.Signature{}, false
	}
	tx, err := solanago.TransactionFromBase64(encoded)
	if err != nil || len(tx.Signatures) == 0 || tx.VerifySignatures() != nil {
		return solanago.Signature{}, false
	}
	n.drops--
	return tx.Signatures[0], true
}

// forgets consumes one forgotten read of sig; n.mu held.
func (n *Node) forgets(sig string) bool {
	if n.forgotten[sig] > 0 {
		n.forgotten[sig]--
		return true
	}
	return false
}

func (n *Node) writeMint2022(address string) {
	n.mu.Lock()
	ext := *n.token2022[address]
	n.mu.Unlock()
	data := append(mintData(ext.decimals), make([]byte, 165-82)...)
	data = append(data, 1) // account type: mint
	const feeLen, hookLen uint16 = 108, 64
	tlv := func(typ, size uint16, value []byte) {
		head := make([]byte, 4)
		binary.LittleEndian.PutUint16(head, typ)
		binary.LittleEndian.PutUint16(head[2:], size)
		data = append(append(data, head...), value[:size]...)
	}
	if ext.fee != nil {
		v := make([]byte, feeLen)
		for _, off := range []int{72, 90} { // older and newer fee: the same, in force from epoch 0
			binary.LittleEndian.PutUint64(v[off+8:], ext.fee.MaximumFee)
			binary.LittleEndian.PutUint16(v[off+16:], ext.fee.BasisPts)
		}
		tlv(1, feeLen, v)
	}
	if !ext.hook.IsZero() {
		tlv(14, hookLen, append(make([]byte, 32), ext.hook[:]...))
	}
	n.put(address, solanaint.Token2022ProgramID, data)
}

func mintData(decimals byte) []byte {
	data := make([]byte, 82)
	data[44] = decimals
	data[45] = 1
	return data
}

// Plan publishes an active, perpetual subscription plan at its program
// address, paying only into destinations when it names any.
func (n *Node) Plan(owner solanago.PublicKey, planID uint64, mint string, amount, periodHours uint64, destinations ...solanago.PublicKey) (solanago.PublicKey, error) {
	address, bump, err := subscriptions.DerivePlanPDA(owner, planID)
	if err != nil {
		return solanago.PublicKey{}, err
	}
	mintKey, err := solanago.PublicKeyFromBase58(mint)
	if err != nil {
		return solanago.PublicKey{}, err
	}
	data := make([]byte, subscriptions.PlanAccountSize)
	data[0] = 1 // plan discriminator
	off := 1
	off += copy(data[off:], owner[:])
	data[off], data[off+1] = bump, subscriptions.PlanStatusActive
	off += 2
	binary.LittleEndian.PutUint64(data[off:], planID)
	off += 8
	off += copy(data[off:], mintKey[:])
	binary.LittleEndian.PutUint64(data[off:], amount)
	binary.LittleEndian.PutUint64(data[off+8:], periodHours)
	binary.LittleEndian.PutUint64(data[off+16:], 1_700_000_000)
	off += 32 // terms and end_ts
	for _, d := range destinations {
		off += copy(data[off:], d[:])
	}
	n.put(address.String(), subscriptions.ProgramID, data)
	return address, nil
}

// Authority stores an owner's SubscriptionAuthority for mint, as a returning
// subscriber has one.
func (n *Node) Authority(owner, mint solanago.PublicKey, initID uint64) error {
	address, _, err := subscriptions.DeriveSubscriptionAuthority(owner, mint)
	if err != nil {
		return err
	}
	data := make([]byte, 106)
	binary.LittleEndian.PutUint64(data[98:], initID)
	n.put(address.String(), subscriptions.ProgramID, data)
	return nil
}

// Fund sets the balance of owner's associated token account for mint.
func (n *Node) Fund(owner, mint solanago.PublicKey, amount uint64) solanago.PublicKey {
	ata, _, err := solanago.FindAssociatedTokenAddress(owner, mint)
	if err != nil {
		panic(err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.tokens[ata.String()] = &tokenAccount{owner: owner, mint: mint, amount: amount}
	return ata
}

// Balance is owner's associated token account balance for mint.
func (n *Node) Balance(owner, mint solanago.PublicKey) uint64 {
	ata, _, _ := solanago.FindAssociatedTokenAddress(owner, mint)
	n.mu.Lock()
	defer n.mu.Unlock()
	if acct := n.tokens[ata.String()]; acct != nil {
		return acct.amount
	}
	return 0
}

// Land executes a signed transaction at blockTime and returns its signature.
// Like the chain it refuses a transaction whose signatures do not verify or
// that already landed; a token move that cannot apply lands the transaction as
// failed with no effect.
func (n *Node) Land(tx *solanago.Transaction, blockTime time.Time) (solanago.Signature, error) {
	return n.land(tx, blockTime, true)
}

func (n *Node) land(tx *solanago.Transaction, blockTime time.Time, finalized bool) (solanago.Signature, error) {
	if err := tx.VerifySignatures(); err != nil {
		return solanago.Signature{}, fmt.Errorf("solanafake: refused: %w", err)
	}
	sig := tx.Signatures[0]
	raw, err := tx.MarshalBinary()
	if err != nil {
		return solanago.Signature{}, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, dup := n.txs[sig.String()]; dup {
		return solanago.Signature{}, errors.New("solanafake: refused: already processed")
	}
	pre := n.tokenBalances(tx)
	before := snapshot{tokens: map[string]*tokenAccount{}, accounts: map[string]*account{}}
	for _, key := range tx.Message.AccountKeys {
		addr := key.String()
		before.tokens[addr], before.accounts[addr] = nil, nil
		if acct := n.tokens[addr]; acct != nil {
			saved := *acct
			before.tokens[addr] = &saved
		}
		if acct, ok := n.accounts[addr]; ok {
			acct.data = append([]byte(nil), acct.data...)
			before.accounts[addr] = &acct
		}
	}
	saved := map[string]tokenAccount{}
	for addr, acct := range n.tokens {
		saved[addr] = *acct
	}
	savedData := map[string][]byte{}
	for addr, acct := range n.accounts {
		savedData[addr] = append([]byte(nil), acct.data...)
	}
	var failure any
	var created, createdTokens []string
	for i, inst := range tx.Message.Instructions {
		account, token, err := n.apply(tx, inst, blockTime)
		if account != "" {
			created = append(created, account)
		}
		if token != "" {
			createdTokens = append(createdTokens, token)
		}
		if err != nil {
			code := 1
			var custom *programError
			if errors.As(err, &custom) {
				code = custom.code
			}
			failure = map[string]any{"InstructionError": []any{i, map[string]any{"Custom": code}}}
			for _, addr := range createdTokens {
				delete(n.tokens, addr)
			}
			for addr, acct := range saved {
				*n.tokens[addr] = acct
			}
			for addr, data := range savedData {
				restored := n.accounts[addr]
				restored.data = data
				n.accounts[addr] = restored
			}
			for _, addr := range created {
				if _, existed := savedData[addr]; !existed {
					delete(n.accounts, addr)
				}
			}
			break
		}
	}
	n.height++
	n.txs[sig.String()] = &landed{
		slot: n.height, blockTime: blockTime, raw: raw, v0: tx.Message.IsVersioned(), failure: failure, finalized: finalized,
		memo:   agaveMemo(tx),
		before: before,
		meta: map[string]any{
			"err": failure, "preBalances": []any{}, "postBalances": []any{},
			"preTokenBalances": pre, "postTokenBalances": n.tokenBalances(tx),
			"innerInstructions": []any{}, "logMessages": []any{},
			"loadedAddresses": map[string]any{"writable": []any{}, "readonly": []any{}},
		},
	}
	for _, key := range tx.Message.AccountKeys {
		n.byAddr[key.String()] = append(n.byAddr[key.String()], sig.String())
	}
	return sig, nil
}

// LandConfirmed is Land for a transaction the cluster has confirmed and not
// yet finalized: its effects apply, and finalized reads miss it until Finalize.
func (n *Node) LandConfirmed(tx *solanago.Transaction, blockTime time.Time) (solanago.Signature, error) {
	return n.land(tx, blockTime, false)
}

// WithholdFinality lands the next count sent transactions confirmed: finalized
// reads miss them until Finalize.
func (n *Node) WithholdFinality(count int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.withheld = count
}

// Abandon drops a transaction that never finalized with the fork that held it:
// no read knows it any more, and the accounts it names are as before it
// landed. It panics when a later transaction landed, whose effects it cannot
// tell apart.
func (n *Node) Abandon(sig string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	tx, ok := n.txs[sig]
	if !ok || tx.finalized {
		return
	}
	for other, later := range n.txs {
		if other != sig && later.slot > tx.slot {
			panic("solanafake: Abandon after a later transaction landed")
		}
	}
	for addr, saved := range tx.before.tokens {
		if saved == nil {
			delete(n.tokens, addr)
		} else if acct := n.tokens[addr]; acct != nil {
			*acct = *saved
		} else {
			restored := *saved
			n.tokens[addr] = &restored
		}
	}
	for addr, saved := range tx.before.accounts {
		if saved == nil {
			delete(n.accounts, addr)
		} else {
			n.accounts[addr] = *saved
		}
	}
	delete(n.txs, sig)
	for addr, sigs := range n.byAddr {
		kept := sigs[:0]
		for _, s := range sigs {
			if s != sig {
				kept = append(kept, s)
			}
		}
		n.byAddr[addr] = kept
	}
}

// apply executes one instruction's effect, returning the address of a program
// account and of a token account it created; n.mu held.
func (n *Node) apply(tx *solanago.Transaction, inst solanago.CompiledInstruction, blockTime time.Time) (string, string, error) {
	program, err := tx.ResolveProgramIDIndex(inst.ProgramIDIndex)
	if err != nil {
		return "", "", err
	}
	accounts, err := inst.ResolveInstructionAccounts(&tx.Message)
	if err != nil {
		return "", "", err
	}
	data := inst.Data
	switch {
	case program.Equals(solanago.TokenProgramID) && len(data) >= 9 && data[0] == 3 && len(accounts) >= 2: // Transfer
		return "", "", n.move(accounts[0].PublicKey, accounts[1].PublicKey, binary.LittleEndian.Uint64(data[1:9]))
	case program.Equals(solanago.TokenProgramID) && len(data) >= 9 && data[0] == 12 && len(accounts) >= 3: // TransferChecked
		return "", "", n.move(accounts[0].PublicKey, accounts[2].PublicKey, binary.LittleEndian.Uint64(data[1:9]))
	case program.Equals(solanago.TokenProgramID) && len(data) == 1 && data[0] == 5 && len(accounts) >= 2: // Revoke
		if acct := n.tokens[accounts[0].PublicKey.String()]; acct != nil && accounts[1].IsSigner && acct.owner.Equals(accounts[1].PublicKey) {
			acct.revoked = true
			return "", "", nil
		}
		return "", "", errors.New("revoke refused: not the account's owner")
	case program.Equals(subscriptions.ProgramID) && len(data) >= 9 && data[0] == 10 && len(accounts) >= 6: // transfer_subscription
		if !accounts[5].IsSigner {
			return "", "", &programError{codeNotSigner, "transfer_subscription refused: caller is not a signer"}
		}
		if err := n.mayPull(accounts[1].PublicKey, accounts[5].PublicKey, accounts[4].PublicKey); err != nil {
			return "", "", err
		}
		if acct := n.tokens[accounts[3].PublicKey.String()]; acct != nil && acct.revoked {
			return "", "", &programError{codeTokenOwnerMismatch, "transfer_subscription refused: delegate revoked"}
		}
		if err := n.pullSubscription(accounts[0].PublicKey, binary.LittleEndian.Uint64(data[1:9]), blockTime); err != nil {
			return "", "", err
		}
		return "", "", n.move(accounts[3].PublicKey, accounts[4].PublicKey, binary.LittleEndian.Uint64(data[1:9]))
	case program.Equals(subscriptions.ProgramID) && len(data) == subscribeDataSize && data[0] == 11 && len(accounts) >= 4: // subscribe
		address, err := n.subscribe(accounts, data)
		return address, "", err
	case program.Equals(subscriptions.ProgramID) && len(data) == 1 && (data[0] == 12 || data[0] == 13) && len(accounts) >= 3: // cancel_subscription, resume_subscription
		return "", "", n.cancelOrResume(accounts, data[0] == 12)
	case program.Equals(subscriptions.ProgramID) && len(data) == 1 && data[0] == 0 && len(accounts) >= 2: // initialize_subscription_authority
		authority := make([]byte, 106)
		binary.LittleEndian.PutUint64(authority[98:], n.height)
		address := accounts[1].PublicKey.String()
		n.accounts[address] = account{owner: subscriptions.ProgramID, data: authority}
		return address, "", nil
	case program.Equals(subscriptions.ProgramID) && len(data) == createPlanDataSize && data[0] == 7 && len(accounts) >= 3: // create_plan
		address, err := n.createPlan(accounts, data, blockTime)
		return address, "", err
	case program.Equals(subscriptions.ProgramID) && len(data) == subscriptions.UpdatePlanDataSize && data[0] == 8 && len(accounts) >= 4: // update_plan
		return "", "", n.updatePlan(accounts, data, blockTime)
	case program.Equals(subscriptions.AssociatedTokenProgramID) && len(data) == 1 && data[0] == 1 && len(accounts) >= 4: // CreateIdempotent
		ata := accounts[1].PublicKey.String()
		if n.tokens[ata] != nil {
			return "", "", nil
		}
		n.tokens[ata] = &tokenAccount{owner: accounts[2].PublicKey, mint: accounts[3].PublicKey}
		return "", ata, nil
	}
	return "", "", nil
}

// mayPull refuses a pull the program would: its caller must be the plan's
// owner or a non-zero entry in its pullers[4] whitelist, and its receiver's
// owner one of the plan's destinations when it names any. A plan this node
// does not hold is not checked. n.mu held.
func (n *Node) mayPull(planAddress, caller, receiver solanago.PublicKey) error {
	stored, ok := n.accounts[planAddress.String()]
	if !ok {
		return nil
	}
	plan, err := subscriptions.DecodePlanAccount(stored.data)
	if err != nil {
		return err
	}
	authorized := plan.Owner.Equals(caller)
	if !authorized && !caller.IsZero() {
		for _, p := range plan.Pullers {
			if !p.IsZero() && p.Equals(caller) {
				authorized = true
				break
			}
		}
	}
	if !authorized {
		return &programError{codeUnauthorized, "transfer_subscription refused: Unauthorized"}
	}
	named := false
	for _, d := range plan.Destinations {
		if d.IsZero() {
			continue
		}
		named = true
		if acct := n.tokens[receiver.String()]; acct != nil && acct.owner.Equals(d) {
			return nil
		}
	}
	if named {
		return &programError{codeUnauthorizedDestination, "transfer_subscription refused: UnauthorizedDestination"}
	}
	return nil
}

// subscribeDataSize is subscribe's data: discriminator, plan id, plan bump,
// mint, amount, period hours, created_at and the authority's init id.
const subscribeDataSize = 1 + 8 + 1 + 32 + 8 + 8 + 8 + 8

// subscribe stores the subscriber's subscription to the plan with the terms it
// names, open (not canceled) and not yet pulled; an occupied subscription PDA
// fails just as the on-chain program's account init does. n.mu held.
func (n *Node) subscribe(accounts []*solanago.AccountMeta, data []byte) (string, error) {
	address := accounts[3].PublicKey.String()
	if _, taken := n.accounts[address]; taken {
		return "", errors.New("subscribe refused: subscription account already in use")
	}
	sub := make([]byte, subscriptions.SubscriptionAccountSize)
	sub[0], sub[1] = subscriptions.SubscriptionAccountDiscriminator, 1
	off := 3
	off += copy(sub[off:], accounts[0].PublicKey[:])
	off += copy(sub[off:], accounts[2].PublicKey[:])
	off += copy(sub[off:], accounts[0].PublicKey[:])
	off += copy(sub[off:], data[66:74])
	copy(sub[off:], data[42:66])
	n.accounts[address] = account{owner: subscriptions.ProgramID, data: sub}
	return address, nil
}

// Subscription account offsets past the header and terms.
const (
	subPeriodHoursOffset = 3 + 3*32 + 8 + 8
	subPeriodStartOffset = subPeriodHoursOffset + 8 + 8 + 8
	subExpiresAtOffset   = subPeriodStartOffset + 8
)

// pullSubscription refuses a pull of a canceled subscription, as the program
// does past expires_at_ts, and opens the pulled period. A subscription this
// node does not hold is not checked. n.mu held.
func (n *Node) pullSubscription(address solanago.PublicKey, amount uint64, blockTime time.Time) error {
	stored, ok := n.accounts[address.String()]
	if !ok {
		return nil
	}
	now := uint64(blockTime.Unix()) // #nosec G115 -- the fake's clock is after 1970
	expires := binary.LittleEndian.Uint64(stored.data[subExpiresAtOffset:])
	if expires != 0 && now >= expires {
		return &programError{codeSubscriptionCanceled, "transfer_subscription refused: subscription canceled"}
	}
	start := binary.LittleEndian.Uint64(stored.data[subPeriodStartOffset:])
	period := 3600 * binary.LittleEndian.Uint64(stored.data[subPeriodHoursOffset:])
	pulled := binary.LittleEndian.Uint64(stored.data[subPeriodStartOffset-8:])
	limit := binary.LittleEndian.Uint64(stored.data[subPeriodHoursOffset-8:])
	if start == 0 || now >= start+period {
		start, pulled = now, 0
	}
	if amount > limit || pulled > limit-amount {
		return &programError{codePeriodAlreadyPaid, "transfer_subscription refused: period already paid"}
	}
	binary.LittleEndian.PutUint64(stored.data[subPeriodStartOffset:], start)
	binary.LittleEndian.PutUint64(stored.data[subPeriodStartOffset-8:], pulled+amount)
	return nil
}

// cancelOrResume sets, or clears, the subscription's expires_at_ts: the end
// of the period it is in. Only its subscriber may. n.mu held.
func (n *Node) cancelOrResume(accounts []*solanago.AccountMeta, cancel bool) error {
	stored, ok := n.accounts[accounts[2].PublicKey.String()]
	if !ok {
		return nil
	}
	if !accounts[0].IsSigner || !solanago.PublicKeyFromBytes(stored.data[3:35]).Equals(accounts[0].PublicKey) {
		return errors.New("cancel refused: not the subscriber")
	}
	var expires uint64
	if cancel {
		expires = binary.LittleEndian.Uint64(stored.data[subPeriodStartOffset:]) + 3600*binary.LittleEndian.Uint64(stored.data[subPeriodHoursOffset:])
	}
	binary.LittleEndian.PutUint64(stored.data[subExpiresAtOffset:], expires)
	return nil
}

// createPlanDataSize is create_plan's data: discriminator, plan id, mint,
// amount, period hours, created_at, end_ts, destinations, pullers, metadata.
const createPlanDataSize = 1 + 8 + 32 + 8 + 8 + 8 + 8 + 4*32 + 4*32 + 128

// createPlan stores the merchant's plan at its program address, stamped with
// the cluster clock as the program does; an occupied address fails. n.mu held.
func (n *Node) createPlan(accounts []*solanago.AccountMeta, data []byte, blockTime time.Time) (string, error) {
	owner := accounts[0].PublicKey
	address, bump, err := subscriptions.DerivePlanPDA(owner, binary.LittleEndian.Uint64(data[1:9]))
	if err != nil || !accounts[0].IsSigner || !address.Equals(accounts[1].PublicKey) {
		return "", errors.New("create_plan refused: not the owner's plan address")
	}
	if _, taken := n.accounts[address.String()]; taken {
		return "", errors.New("create_plan refused: account already in use")
	}
	plan := make([]byte, 0, subscriptions.PlanAccountSize)
	plan = append(append(plan, 1), owner[:]...)
	plan = append(append(plan, bump, subscriptions.PlanStatusActive), data[1:57]...)
	plan = binary.LittleEndian.AppendUint64(plan, uint64(blockTime.Unix())) // #nosec G115 -- the fake's clock is after 1970
	plan = append(plan, data[65:]...)
	n.accounts[address.String()] = account{owner: subscriptions.ProgramID, data: plan}
	return address.String(), nil
}

// Plan account mutable field offsets (491-byte layout).
const (
	planStatusOffset      = 1 + 32 + 1
	planEndTsOffset       = planStatusOffset + 1 + 8 + 32 + 8 + 8 + 8
	planPullersOffset     = planEndTsOffset + 8 + 4*32
	planMetadataURIOffset = planPullersOffset + 4*32
)

// updatePlan mutates a plan's status, end_ts, pullers and metadata_uri,
// enforcing owner signature, stale-approval checks, and sunset rules as the
// official program does. n.mu held.
func (n *Node) updatePlan(accounts []*solanago.AccountMeta, data []byte, blockTime time.Time) error {
	if !accounts[0].IsSigner {
		return &programError{codeNotSigner, "update_plan refused: owner is not a signer"}
	}
	if !accounts[1].IsWritable {
		return &programError{codeAccountNotWritable, "update_plan refused: plan_pda is not writable"}
	}
	eventAuth, _, err := subscriptions.DeriveEventAuthority()
	if err != nil || !accounts[2].PublicKey.Equals(eventAuth) {
		return &programError{codeInvalidEventAuthority, "update_plan refused: invalid event authority"}
	}
	if !accounts[3].PublicKey.Equals(subscriptions.ProgramID) {
		return &programError{codeInvalidSelfProgram, "update_plan refused: invalid self program"}
	}
	u, err := subscriptions.DecodeUpdatePlanData(data)
	if err != nil {
		return err
	}
	planAddr := accounts[1].PublicKey.String()
	stored, ok := n.accounts[planAddr]
	if !ok || !stored.owner.Equals(subscriptions.ProgramID) {
		return errors.New("update_plan refused: plan account missing")
	}
	plan, err := subscriptions.DecodePlanAccount(stored.data)
	if err != nil {
		return err
	}
	if !plan.Owner.Equals(accounts[0].PublicKey) {
		return &programError{codeNotPlanOwner, "update_plan refused: caller is not the plan owner"}
	}
	if plan.CreatedAt != u.ExpectedCreatedAt ||
		plan.EndTs != u.ExpectedEndTs ||
		plan.Pullers != u.ExpectedPullers ||
		plan.MetadataURI != u.ExpectedMetadataURI {
		return &programError{codeStalePlanApproval, "update_plan refused: stale plan approval"}
	}
	if plan.Status == subscriptions.PlanStatusSunset {
		if u.Status != subscriptions.PlanStatusSunset || u.EndTs != plan.EndTs || u.MetadataURI != plan.MetadataURI {
			return &programError{codePlanImmutableAfterSunset, "update_plan refused: plan immutable after sunset"}
		}
		for _, np := range u.Pullers {
			if np.IsZero() {
				continue
			}
			found := false
			for _, cp := range plan.Pullers {
				if cp.Equals(np) {
					found = true
					break
				}
			}
			if !found {
				return &programError{codePlanImmutableAfterSunset, "update_plan refused: sunset plan can only remove pullers"}
			}
		}
	} else {
		if u.Status != subscriptions.PlanStatusSunset && u.Status != subscriptions.PlanStatusActive {
			return &programError{codeInvalidPlanStatus, "update_plan refused: invalid plan status"}
		}
		if u.Status == subscriptions.PlanStatusSunset && u.EndTs == 0 {
			return &programError{codeSunsetRequiresEndTs, "update_plan refused: sunset requires non-zero end_ts"}
		}
		if plan.EndTs != 0 && blockTime.Unix() > plan.EndTs {
			return &programError{codePlanExpired, "update_plan refused: plan expired"}
		}
		if plan.EndTs != 0 && (u.EndTs == 0 || u.EndTs > plan.EndTs) {
			return &programError{codePlanEndTsCannotExtend, "update_plan refused: finite end_ts cannot extend"}
		}
	}
	stored.data[planStatusOffset] = u.Status
	binary.LittleEndian.PutUint64(stored.data[planEndTsOffset:planEndTsOffset+8], uint64(u.EndTs)) // #nosec G115 -- signed i64 unix timestamp serialized little-endian
	for i, p := range u.Pullers {
		copy(stored.data[planPullersOffset+i*32:planPullersOffset+(i+1)*32], p[:])
	}
	clear(stored.data[planMetadataURIOffset : planMetadataURIOffset+128])
	copy(stored.data[planMetadataURIOffset:planMetadataURIOffset+128], u.MetadataURI)
	n.accounts[planAddr] = stored
	return nil
}

// Account is the program account stored at address.
func (n *Node) Account(address solanago.PublicKey) ([]byte, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	acct, ok := n.accounts[address.String()]
	return acct.data, ok
}

// Transactions counts the landed transactions that name address.
func (n *Node) Transactions(address solanago.PublicKey) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.byAddr[address.String()])
}

func (n *Node) move(from, to solanago.PublicKey, amount uint64) error {
	src, dst := n.tokens[from.String()], n.tokens[to.String()]
	if src == nil || dst == nil || !src.mint.Equals(dst.mint) || src.amount < amount {
		return errors.New("token move refused")
	}
	src.amount -= amount
	dst.amount += amount
	return nil
}

// tokenBalances is the transaction's token balances as meta reports them;
// n.mu held.
func (n *Node) tokenBalances(tx *solanago.Transaction) []any {
	out := []any{}
	for i, key := range tx.Message.AccountKeys {
		acct := n.tokens[key.String()]
		if acct == nil {
			continue
		}
		decimals, program := 6, solanago.TokenProgramID
		if mint, ok := n.accounts[acct.mint.String()]; ok && len(mint.data) > 44 {
			decimals, program = int(mint.data[44]), mint.owner
		}
		out = append(out, map[string]any{
			"accountIndex": i, "mint": acct.mint.String(), "owner": acct.owner.String(), "programId": program.String(),
			"uiTokenAmount": map[string]any{"amount": strconv.FormatUint(acct.amount, 10), "decimals": decimals, "uiAmountString": strconv.FormatUint(acct.amount, 10)},
		})
	}
	return out
}

func (n *Node) send(encoded string) (solanago.Signature, error) {
	tx, err := solanago.TransactionFromBase64(encoded)
	if err != nil {
		return solanago.Signature{}, fmt.Errorf("solanafake: decode transaction: %w", err)
	}
	n.mu.Lock()
	now := n.now
	finalized := n.withheld == 0
	if !finalized {
		n.withheld--
	}
	n.mu.Unlock()
	if now == nil {
		now = time.Now
	}
	return n.land(tx, now(), finalized)
}

// Pay lands a synthesized payment and returns its signature.
func (n *Node) Pay(t Transfer) (string, error) {
	recipient, err := solanago.PublicKeyFromBase58(t.Recipient)
	if err != nil {
		return "", err
	}
	refs := []*solanago.AccountMeta{}
	for _, r := range append([]string{t.Reference}, t.Also...) {
		key, err := solanago.PublicKeyFromBase58(r)
		if err != nil {
			return "", err
		}
		refs = append(refs, solanago.Meta(key))
	}
	var ixs []solanago.Instruction
	if t.Memo != "" {
		ixs = append(ixs, solanaint.NewMemoInstruction(t.Memo))
	}
	parts := max(t.Split, 1)
	native := t.Mint == "" || t.Mint == DevnetSOLMint
	var credited solanago.PublicKey
	var mint solanago.PublicKey
	var program solanago.PublicKey
	if native {
		credited = recipient
	} else {
		if mint, err = solanago.PublicKeyFromBase58(t.Mint); err != nil {
			return "", err
		}
		n.mu.Lock()
		program = n.accounts[t.Mint].owner
		n.mu.Unlock()
		if program.IsZero() {
			return "", errors.New("solanafake: unknown mint " + t.Mint)
		}
		credited = t.Account
		if credited.IsZero() {
			if credited, err = solanaint.AssociatedTokenAddress(recipient, mint, program); err != nil {
				return "", err
			}
		}
	}
	if t.Inner {
		// A program call that names the credited account and the references;
		// the transfer happens inside it.
		accounts := append([]*solanago.AccountMeta{solanago.Meta(t.Payer).SIGNER().WRITE(), solanago.Meta(credited).WRITE()}, refs...)
		ixs = append(ixs, solanago.NewInstruction(solanago.NewWallet().PublicKey(), accounts, []byte{1}))
	} else {
		for i := range parts {
			amount := t.Amount / uint64(parts)
			if i == parts-1 {
				amount = t.Amount - amount*uint64(parts-1)
			}
			if native {
				ix := system.NewTransferInstruction(amount, t.Payer, recipient)
				ix.AccountMetaSlice = append(ix.AccountMetaSlice, refs...)
				ixs = append(ixs, ix.Build())
				continue
			}
			owner := t.Payer
			if !t.Sender.IsZero() {
				owner = t.Sender
			}
			from, err := solanaint.AssociatedTokenAddress(owner, mint, program)
			if err != nil {
				return "", err
			}
			built := token.NewTransferCheckedInstruction(amount, 6, from, mint, credited, owner, nil).Build()
			data, err := built.Data()
			if err != nil {
				return "", err
			}
			ixs = append(ixs, solanago.NewInstruction(program, append(built.Accounts(), refs...), data))
		}
	}
	tx, err := solanago.NewTransaction(ixs, solanago.Hash{}, solanago.TransactionPayer(t.Payer))
	if err != nil {
		return "", err
	}
	if t.V0 {
		if _, err := tx.Message.SetVersion(solanago.MessageVersionV0); err != nil {
			return "", err
		}
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return "", err
	}
	keys := len(tx.Message.AccountKeys)
	pre, post := make([]uint64, keys), make([]uint64, keys)
	meta := map[string]any{"err": nil, "fee": 5000, "preBalances": pre, "postBalances": post, "preTokenBalances": []any{}, "postTokenBalances": []any{},
		"loadedAddresses": map[string]any{"writable": []any{}, "readonly": []any{}}, "innerInstructions": []any{}, "logMessages": []any{}}
	idx := -1
	for i, k := range tx.Message.AccountKeys {
		if k.Equals(credited) {
			idx = i
		}
	}
	moved := t.Amount
	n.mu.Lock()
	if ext := n.token2022[t.Mint]; ext != nil && ext.fee != nil {
		moved -= ext.fee.For(t.Amount)
	}
	n.mu.Unlock()
	if t.Failed {
		meta["err"] = map[string]any{"InstructionError": []any{len(ixs) - 1, "Custom"}}
		moved = 0
	}
	pre[0], post[0] = 10_000_000_000, 10_000_000_000-5000
	if native {
		post[idx] = moved
	} else {
		balance := func(amount uint64) []any {
			return []any{map[string]any{"accountIndex": idx, "mint": t.Mint, "owner": recipient.String(), "programId": program.String(),
				"uiTokenAmount": map[string]any{"amount": strconv.FormatUint(amount, 10), "decimals": 6}}}
		}
		meta["preTokenBalances"], meta["postTokenBalances"] = balance(0), balance(moved)
		if !t.Sender.IsZero() && !t.Inner {
			from, err := solanaint.AssociatedTokenAddress(t.Sender, mint, program)
			if err != nil {
				return "", err
			}
			for i, k := range tx.Message.AccountKeys {
				if !k.Equals(from) {
					continue
				}
				held := func(amount uint64) map[string]any {
					return map[string]any{"accountIndex": i, "mint": t.Mint, "owner": t.Sender.String(), "programId": program.String(),
						"uiTokenAmount": map[string]any{"amount": strconv.FormatUint(amount, 10), "decimals": 6}}
				}
				debited := t.Amount
				if t.Failed {
					debited = 0
				}
				meta["preTokenBalances"] = append(meta["preTokenBalances"].([]any), held(t.Amount))
				meta["postTokenBalances"] = append(meta["postTokenBalances"].([]any), held(t.Amount-debited))
			}
		}
	}
	if t.Garbled {
		meta["postTokenBalances"] = []any{map[string]any{"accountIndex": idx, "mint": t.Mint, "owner": recipient.String(),
			"uiTokenAmount": map[string]any{"amount": "not-a-number", "decimals": 6}}}
	}
	var sig solanago.Signature
	if _, err := rand.Read(sig[:]); err != nil {
		return "", err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.height++
	n.txs[sig.String()] = &landed{raw: raw, v0: t.V0, failure: meta["err"], finalized: !t.Confirmed, meta: meta, memo: agaveMemo(tx), blockTime: t.BlockTime, slot: n.height}
	for _, ref := range append([]string{t.Reference}, t.Also...) {
		n.byAddr[ref] = append(n.byAddr[ref], sig.String())
	}
	return sig.String(), nil
}

// Finalize moves a confirmed transaction to finalized.
func (n *Node) Finalize(sig string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if tx, ok := n.txs[sig]; ok {
		tx.finalized = true
	}
}

// AdvanceBlocks moves the chain's block height, expiring blockhashes.
func (n *Node) AdvanceBlocks(blocks uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.height += blocks
}

func (n *Node) put(address string, owner solanago.PublicKey, data []byte) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.accounts[address] = account{owner: owner, data: data}
}

// visible reports whether a transaction is served at the commitment a request
// names (finalized when it names none).
func (tx *landed) visible(opts map[string]json.RawMessage) bool {
	var commitment string
	_ = json.Unmarshal(opts["commitment"], &commitment)
	return tx.finalized || commitment == "confirmed" || commitment == "processed"
}

func options(params []json.RawMessage, i int) map[string]json.RawMessage {
	opts := map[string]json.RawMessage{}
	if len(params) > i {
		_ = json.Unmarshal(params[i], &opts)
	}
	return opts
}

// signatures answers getSignaturesForAddress newest first, honouring the
// commitment, limit and before/until cursors.
func (n *Node) signatures(params []json.RawMessage) []any {
	var address, before, until string
	var pageSize int
	if len(params) > 0 {
		_ = json.Unmarshal(params[0], &address)
	}
	opts := options(params, 1)
	_ = json.Unmarshal(opts["limit"], &pageSize)
	_ = json.Unmarshal(opts["before"], &before)
	_ = json.Unmarshal(opts["until"], &until)
	n.mu.Lock()
	defer n.mu.Unlock()
	out := []any{}
	if before != "" && n.forgets(before) {
		return out
	}
	sigs := n.byAddr[address]
	skipping := before != ""
	for i := len(sigs) - 1; i >= 0; i-- {
		if until != "" && sigs[i] == until {
			break
		}
		if skipping {
			skipping = sigs[i] != before
			continue
		}
		tx := n.txs[sigs[i]]
		if !tx.visible(opts) {
			continue
		}
		if pageSize > 0 && len(out) == pageSize {
			break
		}
		status := "finalized"
		if !tx.finalized {
			status = "confirmed"
		}
		var memo any
		if tx.memo != nil {
			memo = *tx.memo
		}
		out = append(out, map[string]any{"signature": sigs[i], "slot": tx.slot, "err": tx.failure, "memo": memo, "blockTime": tx.blockTime.Unix(), "confirmationStatus": status})
	}
	return out
}

func (n *Node) serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	n.mu.Lock()
	gate, stalled := n.gate, n.stalled
	n.mu.Unlock()
	if gate != nil {
		select {
		case stalled <- req.Method:
		default:
		}
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
	}
	reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	switch req.Method {
	case "getBalance":
		var address string
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params[0], &address)
		}
		n.mu.Lock()
		reply["result"] = map[string]any{"context": map[string]any{"slot": n.height}, "value": n.lamports[address]}
		n.mu.Unlock()
	case "getAccountInfo":
		var address string
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params[0], &address)
		}
		n.mu.Lock()
		acct, ok := n.accounts[address]
		if !ok {
			if tok := n.tokens[address]; tok != nil {
				data := make([]byte, 165)
				copy(data[0:32], tok.mint[:])
				copy(data[32:64], tok.owner[:])
				binary.LittleEndian.PutUint64(data[64:72], tok.amount)
				data[108] = 1 // initialized SPL token account
				if !tok.revoked {
					authority, _, err := subscriptions.DeriveSubscriptionAuthority(tok.owner, tok.mint)
					if err == nil {
						binary.LittleEndian.PutUint32(data[72:76], 1)
						copy(data[76:108], authority[:])
						binary.LittleEndian.PutUint64(data[121:129], ^uint64(0))
					}
				}
				acct, ok = account{owner: solanago.TokenProgramID, data: data}, true
			}
		}
		slot := n.height
		n.mu.Unlock()
		var value any
		if ok {
			value = map[string]any{"data": []string{base64.StdEncoding.EncodeToString(acct.data), "base64"}, "executable": false, "lamports": 1_000_000, "owner": acct.owner.String(), "rentEpoch": 0, "space": len(acct.data)}
		}
		reply["result"] = map[string]any{"context": map[string]any{"slot": slot}, "value": value}
	case "getTokenAccountBalance":
		var address string
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params[0], &address)
		}
		n.mu.Lock()
		if acct := n.tokens[address]; acct != nil {
			reply["result"] = map[string]any{"context": map[string]any{"slot": n.height}, "value": map[string]any{"amount": strconv.FormatUint(acct.amount, 10), "decimals": 6, "uiAmountString": strconv.FormatUint(acct.amount, 10)}}
		} else {
			reply["error"] = map[string]any{"code": -32602, "message": "Invalid param: could not find account"}
		}
		n.mu.Unlock()
	case "sendTransaction":
		// The server's own submissions (recurring pulls) land at once, finalized
		// unless WithholdFinality holds them at confirmed; a token move that cannot apply lands failed.
		var encoded string
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params[0], &encoded)
		}
		if sig, ok := n.dropped(encoded); ok {
			reply["result"] = sig.String()
		} else if sig, err := n.send(encoded); err != nil {
			reply["error"] = map[string]any{"code": -32002, "message": err.Error()}
		} else {
			reply["result"] = sig.String()
		}
	case "getSignaturesForAddress":
		reply["result"] = n.signatures(req.Params)
	case "getSignatureStatuses":
		var sigs []string
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params[0], &sigs)
		}
		n.mu.Lock()
		values := make([]any, len(sigs))
		for i, sig := range sigs {
			if tx, ok := n.txs[sig]; ok && !n.forgets(sig) {
				status := "finalized"
				if !tx.finalized {
					status = "confirmed"
				}
				values[i] = map[string]any{"slot": tx.slot, "confirmations": nil, "confirmationStatus": status, "err": tx.failure}
			}
		}
		reply["result"] = map[string]any{"context": map[string]any{"slot": n.height}, "value": values}
		n.mu.Unlock()
	case "getTransaction":
		var sig string
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params[0], &sig)
		}
		opts := options(req.Params, 1)
		n.mu.Lock()
		tx, ok := n.txs[sig]
		forgotten := n.forgets(sig)
		n.mu.Unlock()
		switch {
		case !ok || forgotten || !tx.visible(opts):
			reply["result"] = nil
		case tx.v0 && opts["maxSupportedTransactionVersion"] == nil:
			reply["error"] = map[string]any{"code": -32015, "message": "Transaction version (0) is not supported by the requesting client. Please try the request again with the following configuration parameter: \"maxSupportedTransactionVersion\": 0"}
		default:
			result := map[string]any{"slot": tx.slot, "blockTime": tx.blockTime.Unix(), "transaction": []string{base64.StdEncoding.EncodeToString(tx.raw), "base64"}, "meta": tx.meta}
			if tx.v0 {
				result["version"] = 0
			} else {
				result["version"] = "legacy"
			}
			reply["result"] = result
		}
	case "getEpochInfo":
		n.mu.Lock()
		reply["result"] = map[string]any{"absoluteSlot": n.height, "blockHeight": n.height, "epoch": 5, "slotIndex": 0, "slotsInEpoch": 432_000, "transactionCount": nil}
		n.mu.Unlock()
	case "getGenesisHash":
		n.mu.Lock()
		reply["result"] = solanaint.GenesisHash(n.network)
		n.mu.Unlock()
	case "getBlockHeight":
		n.mu.Lock()
		reply["result"] = n.height
		n.mu.Unlock()
	case "getLatestBlockhash":
		var hash solanago.Hash
		n.mu.Lock()
		binary.LittleEndian.PutUint64(hash[:], n.height)
		reply["result"] = map[string]any{"context": map[string]any{"slot": n.height}, "value": map[string]any{"blockhash": hash.String(), "lastValidBlockHeight": n.height + 150}}
		n.mu.Unlock()
	default:
		reply["error"] = map[string]any{"code": -32601, "message": "method not available on the loopback node: " + req.Method}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reply)
}
