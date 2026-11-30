package solana

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failures"
	solanarpc "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const (
	// solanaPayPollInterval floors a wait for a reference that is due but held by another
	// replica's pass, so the poller never spins on it.
	solanaPayPollInterval = 500 * time.Millisecond
	// wakeChannel is where a reference added or rescheduled says so (trigger solana_pay_references_wake).
	wakeChannel = "openrails_solana_pay:"
	// pollBatch bounds one replica's claim per tick; pollLease is how long a
	// claimed reference stays with this replica if it dies mid-read.
	pollBatch = 100
	pollLease = time.Minute
	// pendingRecheck floors pending reads and continues unfinished history walks.
	pendingRecheck = 3 * time.Second
	// errorRecheck backs off a reference whose read failed.
	errorRecheck = time.Minute
	// signaturePage is one history read; pagesPerPass bounds one reference's
	// share of a pass. The walk resumes from its stored cursor, so the whole
	// history is always read however many transactions name the reference.
	signaturePage = 1000
	pagesPerPass  = 10
	// observeTimeout bounds one transaction read; a node that has not caught
	// up is asked again on a later pass.
	observeTimeout = 30 * time.Second
)

// InvoiceSettler is the invoice side of a landed Solana Pay transaction.
// Implemented by *purchase.InvoiceAttemptService.
type InvoiceSettler interface {
	// SettleSolanaTransfer records one transfer on a purchase reference
	// exactly once and credits the purchase when the transfer settles it.
	SettleSolanaTransfer(ctx context.Context, reference string, t ObservedTransfer) (*Receipt, error)
	// ConfirmSolanaSubscribeSession enrolls a recurring subscribe once the
	// signature is verified as its first payment, returning
	// ErrSolanaSubscribePending while the transaction is not yet readable.
	// Idempotent.
	ConfirmSolanaSubscribeSession(ctx context.Context, sessionID uuid.UUID, signature string) error
}

// ErrSolanaSubscribePending: a recurring subscribe's payment is not yet
// readable on-chain, or no wallet has bound the session. The reference stays
// pending.
var ErrSolanaSubscribePending = errors.New("solana: recurring subscribe pending subscribe step")

// SolanaPayPoller reads the chain for every watched reference. Replicas share
// the work through ClaimDue; all state is in PostgreSQL. Between passes it sleeps
// until the earliest next_poll_at, or until a reference is added or rescheduled
// (wakeChannel); with none watched it does nothing.
type SolanaPayPoller struct {
	db         *db.DB
	rpcBuilder *MerchantRPCBuilder
	settler    InvoiceSettler
	clock      clockwork.Clock

	mu      sync.Mutex
	running bool
	stopCh  chan struct{}
	Log     *slog.Logger
	// noted is the poll and next-poll failures last logged.
	noted logx.States
}

func NewSolanaPayPoller(database *db.DB, settler InvoiceSettler, clocks ...clockwork.Clock) *SolanaPayPoller {
	return &SolanaPayPoller{db: database, settler: settler, rpcBuilder: &MerchantRPCBuilder{Postures: controls.View{DB: database}, Log: database.Log}, clock: timeutil.FirstClock(clocks...), Log: database.Log}
}

// SetMerchantRPC installs the store-aware per-merchant RPC builder.
func (p *SolanaPayPoller) SetMerchantRPC(b *MerchantRPCBuilder) {
	if b != nil {
		p.rpcBuilder = b
	}
}

func (p *SolanaPayPoller) Start(ctx context.Context) {
	p.mu.Lock()
	if p.running {
		p.mu.Unlock()
		return
	}
	p.running = true
	p.stopCh = make(chan struct{})
	stop := p.stopCh
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		if p.stopCh == stop {
			p.running = false
		}
		p.mu.Unlock()
	}()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	wake := make(chan struct{}, 1)
	go p.listen(ctx, wake)
	for ctx.Err() == nil {
		// A failing poll warns when what fails changes, and says once when
		// polls succeed again.
		switch err := p.PollOnce(ctx); {
		case ctx.Err() != nil:
		case err == nil:
			if p.noted.Clear(notePoll) {
				p.Log.InfoContext(ctx, "Solana Pay polls succeed again")
			}
		case p.noted.Changed(notePoll, causes(err)):
			p.Log.WarnContext(ctx, "Solana Pay poll failed", logx.Err(err))
		default:
			p.Log.DebugContext(ctx, "Solana Pay poll failed", logx.Err(err))
		}
		var timer clockwork.Timer
		var due <-chan time.Time
		if wait, ok := p.untilNext(ctx); ok {
			timer = p.clock.NewTimer(max(wait, solanaPayPollInterval))
			due = timer.Chan()
		}
		select {
		case <-ctx.Done():
		case <-wake:
		case <-due:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// untilNext is how long until a watched reference is due; false with none watched.
func (p *SolanaPayPoller) untilNext(ctx context.Context) (time.Duration, bool) {
	now := p.clock.Now()
	next, err := p.db.GenDirectory().NextSolanaPayPoll(ctx, now)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false
	}
	if err != nil {
		if ctx.Err() == nil && p.noted.Changed(noteNext, err.Error()) {
			p.Log.WarnContext(ctx, "Solana Pay: next poll unread; reading again later", logx.Err(err))
		}
		return errorRecheck, true
	}
	p.noted.Clear(noteNext)
	return next.Sub(now), true
}

// notePoll and noteNext key SolanaPayPoller.noted.
const (
	notePoll = "poll"
	noteNext = "next poll"
)

// causes is a poll failure without its counts and examples: the distinct
// causes of a tally, else the error's text.
func causes(err error) string {
	var tally *failures.Error
	if !errors.As(err, &tally) {
		return failures.Cause(err)
	}
	var out []string
	for _, c := range tally.Unwrap() {
		out = append(out, failures.Cause(c))
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

// listen rings wake for each wakeChannel notification, and once on every
// (re)connect for any it missed, until ctx ends, on a session of its own.
func (p *SolanaPayPoller) listen(ctx context.Context, wake chan<- struct{}) {
	if p.db.Pool() == nil {
		return
	}
	ring := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	p.db.Listen(ctx, db.Listener{
		Channel:   wakeChannel + p.db.DataPool().Schema(),
		Connected: func(context.Context) { ring() },
		Notified:  func(context.Context, string) { ring() },
		Interrupted: func(ctx context.Context, err error) {
			p.Log.WarnContext(ctx, "Solana Pay: wake notifications interrupted; reconnecting", logx.Err(err))
		},
	})
}

func (p *SolanaPayPoller) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running && p.stopCh != nil {
		close(p.stopCh)
		p.running = false
	}
}

// PollOnce claims the due references and reads each once, per merchant. Its
// error counts the references whose read failed, by cause.
func (p *SolanaPayPoller) PollOnce(ctx context.Context) error {
	now := p.clock.Now()
	refs, err := ClaimDue(ctx, p.db, now, now.Add(pollLease), pollBatch)
	if err != nil || len(refs) == 0 {
		return err
	}
	byMerchant := map[uuid.UUID][]gen.BillingSolanaPayReference{}
	for _, r := range refs {
		byMerchant[r.MerchantID] = append(byMerchant[r.MerchantID], r)
	}
	failed := failures.New("Solana Pay references")
	for mid, group := range byMerchant {
		mctx := merchant.WithID(ctx, billing.MerchantID(mid))
		if ctx.Err() != nil {
			p.release(mctx, group)
			continue
		}
		if err := p.db.RunInMerchantConn(mctx, func(ctx context.Context) error {
			p.pollMerchant(ctx, group, failed)
			return nil
		}); err != nil {
			if ctx.Err() != nil {
				p.release(mctx, group)
				continue
			}
			for _, r := range group {
				failed.Add(mid.String()+"/"+r.Reference, fmt.Errorf("merchant pass: %w", err))
			}
		}
	}
	return errors.Join(failed.Err(), ctx.Err())
}

// release hands claimed references back when the poller stops before
// reading them, so the next process reads them at once instead of after the
// lease. It undoes ClaimDue, on a fresh connection: the pass's may be gone.
func (p *SolanaPayPoller) release(ctx context.Context, refs []gen.BillingSolanaPayReference) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	now, q := p.clock.Now(), p.db.GenDirectory()
	held := failures.New("claimed references")
	for _, r := range refs {
		held.Add(r.MerchantID.String()+"/"+r.Reference, q.ScheduleSolanaPayPoll(ctx, gen.ScheduleSolanaPayPollParams{MerchantID: r.MerchantID, Reference: r.Reference, NextPollAt: now}))
	}
	if err := held.Err(); err != nil {
		p.Log.WarnContext(ctx, "Solana Pay: claimed references wait out their lease", logx.Err(err))
	}
}

// pollMerchant reads each of one merchant's claimed references, adding each
// failed read or reschedule to failed.
func (p *SolanaPayPoller) pollMerchant(ctx context.Context, refs []gen.BillingSolanaPayReference, failed *failures.Tally) {
	ledger := NewPayLedger(p.db)
	for i, r := range refs {
		if ctx.Err() != nil {
			p.release(ctx, refs[i:])
			return
		}
		next, err := p.check(ctx, ledger, r)
		if ctx.Err() != nil {
			p.release(ctx, refs[i:])
			return
		}
		id := r.MerchantID.String() + "/" + r.Reference
		if err != nil {
			failed.Add(id, fmt.Errorf("check: %w", err))
			next = errorRecheck
		}
		if err := ledger.Schedule(ctx, r.Reference, p.clock.Now().Add(next)); err != nil {
			failed.Add(id, fmt.Errorf("reschedule: %w", err))
		}
	}
}

// check reads one reference and returns when to read it again.
func (p *SolanaPayPoller) check(ctx context.Context, ledger *PayLedger, ref gen.BillingSolanaPayReference) (time.Duration, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return 0, err
	}
	row, err := p.db.Gen(ctx).GetInvoiceAttemptByID(ctx, gen.GetInvoiceAttemptByIDParams{MerchantID: mid.UUID(), ID: ref.InvoiceAttemptID})
	if err != nil {
		return 0, err
	}
	session, err := models.InvoiceAttemptFromGen(row)
	if err != nil {
		return 0, err
	}
	if ReferenceKind(ref.Kind) == ReferenceSubscribe {
		ctx = db.WithPSPID(ctx, session.PspID)
	}
	rpc, err := p.rpcBuilder.Resolve(ctx, mid)
	if err != nil {
		return 0, err
	}
	if rpc == nil {
		return 0, errors.New("solana: merchant RPC not armed")
	}
	var readErr error
	if ReferenceKind(ref.Kind) == ReferencePurchase {
		readErr = p.settlePurchase(ctx, rpc, ledger, ref, session)
	} else {
		sigs, err := rpc.SignaturesBetween(ctx, ref.Reference, "", "", signaturePage)
		if err != nil {
			readErr = err
		} else {
			var awaiting bool
			awaiting, readErr = p.confirmMirror(ctx, ledger, ref, sigs)
			if awaiting && readErr == nil {
				return pendingInterval(p.clock.Now().Sub(ref.CreatedAt)), nil
			}
		}
	}
	// Expiry never waits on the chain read: settlement judges a transfer by
	// when it landed, so an expired reference still credits an on-time one.
	now := p.clock.Now()
	if _, err := ledger.Expire(ctx, ref.Reference, now); err != nil {
		return 0, errors.Join(readErr, err)
	}
	if readErr != nil {
		return 0, readErr
	}
	current, err := ledger.Get(ctx, ref.Reference)
	if err != nil {
		return 0, err
	}
	if len(current.ScanStack) > 0 {
		return pendingRecheck, nil
	}
	if current.Status == ReferencePending {
		return pendingInterval(now.Sub(current.CreatedAt)), nil
	}
	return watchInterval(now.Sub(current.CreatedAt)), nil
}

// errHistoryGap: the node answering does not hold the history a page below a
// cursor must come from, so its short or empty answer proves nothing.
var errHistoryGap = errors.New("solana: node does not hold the reference's history; read again later")

// settlePurchase walks the reference's whole signature history, oldest
// first, and hands every signature not yet recorded to the purchase: the
// first transfer that settles the reference is credited and every other one
// is recorded. The walk's position is stored, so a pass resumes where the last
// one stopped and no signature is skipped however many name the reference.
//
// The walk goes down from the newest signature one full page at a time,
// pushing each page's oldest signature as the next cursor, until a page is
// short: that page is complete, so it is processed and its cursor popped. A
// full page is complete only when it ends at the cursor just walked below;
// otherwise newer signatures arrived and the walk goes down again. A short
// answer is trusted only from a node that holds both its cursor and the
// newest signature already processed.
func (p *SolanaPayPoller) settlePurchase(ctx context.Context, rpc *solanarpc.RPCClient, ledger *PayLedger, ref gen.BillingSolanaPayReference, session *models.InvoiceAttempt) error {
	known, err := ledger.KnownSignatures(ctx, ref.Reference)
	if err != nil {
		return err
	}
	seen, below, stack := "", "", append([]string{}, ref.ScanStack...)
	if ref.SeenUntil != nil {
		seen = *ref.SeenUntil
	}
	if ref.ScanBelow != nil {
		below = *ref.ScanBelow
	}
	savedSeen, savedBelow := seen, below
	if len(stack) == 0 {
		stack, below = []string{""}, ""
	}
	save := func() error {
		if seen == savedSeen && below == savedBelow && slices.Equal(stack, ref.ScanStack) {
			return nil
		}
		return ledger.SaveScan(ctx, ref.Reference, nonEmpty(seen), stack, nonEmpty(below))
	}
	for range pagesPerPass {
		cursor := stack[len(stack)-1]
		page, err := rpc.SignaturesBetween(ctx, ref.Reference, cursor, seen, signaturePage)
		if err != nil {
			return errors.Join(err, save())
		}
		page = distinctSignatures(page)
		full := len(page) >= signaturePage
		if full && (below == "" || page[len(page)-1].Signature != below) {
			stack, below = append(stack, page[len(page)-1].Signature), ""
			continue
		}
		if !full {
			if proof := nonEmptyAll(cursor, seen); len(proof) > 0 {
				held, err := rpc.SignaturesKnown(ctx, proof...)
				if err != nil {
					return errors.Join(err, save())
				}
				if !held {
					return errors.Join(errHistoryGap, save())
				}
			}
		}
		for i := len(page) - 1; i >= 0; i-- {
			if page[i].HasError || known[page[i].Signature] {
				continue
			}
			if err := p.settleSignature(ctx, rpc, ref, session, page[i].Signature); err != nil {
				return errors.Join(err, save())
			}
			known[page[i].Signature] = true
		}
		if len(page) > 0 {
			seen = page[0].Signature
		}
		stack, below = stack[:len(stack)-1], cursor
		if len(stack) == 0 {
			below = ""
			break
		}
	}
	return save()
}

// distinctSignatures drops a signature a node listed twice.
func distinctSignatures(page []solanarpc.SignatureInfo) []solanarpc.SignatureInfo {
	seen := make(map[string]bool, len(page))
	out := page[:0]
	for _, s := range page {
		if !seen[s.Signature] {
			seen[s.Signature] = true
			out = append(out, s)
		}
	}
	return out
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nonEmptyAll(values ...string) []string {
	var out []string
	for _, v := range values {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// settleSignature reads one transaction and records it through the purchase.
// Only an error worth retrying is returned: a transaction that is foreign,
// failed or unreadable is recorded as such.
func (p *SolanaPayPoller) settleSignature(ctx context.Context, rpc *solanarpc.RPCClient, ref gen.BillingSolanaPayReference, session *models.InvoiceAttempt, signature string) error {
	// OpenRails built the transaction and stamped its memo.
	policy := solanarpc.MemoRequired
	octx, cancel := context.WithTimeout(ctx, observeTimeout)
	obs, err := rpc.ObserveTransfer(octx, solanarpc.ObserveTransferRequest{
		Signature: signature, Recipient: stateString(session.RailState, "recipient"), TokenMint: stateString(session.RailState, "token_mint"),
		Reference: ref.Reference, MemoLocalID: session.ID, MemoPolicy: policy,
	})
	cancel()
	t := ObservedTransfer{Signature: signature}
	switch {
	case errors.Is(err, solanarpc.ErrForeignTransfer), errors.Is(err, solanarpc.ErrFailedOnChain):
		t.Foreign = true
	case errors.Is(err, solanarpc.ErrUnreadableTransfer):
		t.Unreadable = true
	case err != nil:
		return err
	default:
		t.Amount, t.Other, t.Payer, t.LandedAt = obs.Amount, obs.Other, obs.Payer, obs.LandedAt
	}
	receipt, err := p.settler.SettleSolanaTransfer(ctx, ref.Reference, t)
	if err != nil {
		return err
	}
	if receipt.ReviewReason != "" {
		p.Log.WarnContext(ctx, "Solana transfer recorded for review", "reference", ref.Reference, "signature", signature, "disposition", receipt.Disposition, "reason", receipt.ReviewReason)
	}
	return nil
}

// confirmMirror routes a landed subscribe to its attempt's enrollment.
// awaiting reports a subscribe whose funded step has not landed.
func (p *SolanaPayPoller) confirmMirror(ctx context.Context, ledger *PayLedger, ref gen.BillingSolanaPayReference, sigs []solanarpc.SignatureInfo) (bool, error) {
	if ref.Status != ReferencePending {
		return false, nil
	}
	for _, sig := range sigs {
		if sig.HasError {
			continue
		}
		err := p.settler.ConfirmSolanaSubscribeSession(ctx, ref.InvoiceAttemptID, sig.Signature)
		if errors.Is(err, ErrSolanaSubscribePending) {
			return true, nil
		}
		if err != nil {
			p.Log.WarnContext(ctx, "Solana session mirror failed", logx.Err(err), "reference", ref.Reference, "signature", sig.Signature)
			continue
		}
		_, err = ledger.Confirm(ctx, ref.Reference, sig.Signature, p.clock.Now())
		return false, err
	}
	return false, nil
}

// pendingInterval spaces idle pending reads out as a reference ages, up to 30 seconds.
func pendingInterval(age time.Duration) time.Duration {
	return min(max(age/10, pendingRecheck), 30*time.Second)
}

// watchInterval spaces reads of a settled reference out as it ages: minutes
// at first, six hours near the end of its watch window.
func watchInterval(age time.Duration) time.Duration {
	return min(max(age/4, time.Minute), 6*time.Hour)
}

func stateString(state map[string]any, key string) string {
	v, _ := state[key].(string)
	return strings.TrimSpace(v)
}
