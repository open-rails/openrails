package solana

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	chainrpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	solanarpc "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const (
	// solanaPayPollInterval floors a wait for a reference that is due but held by another
	// replica's pass, so the poller never spins on it.
	solanaPayPollInterval = 500 * time.Millisecond
	// wakeChannel is where a watch started says so (StartWatch).
	wakeChannel = "openrails_solana_pay:"
	// pollBatch bounds one replica's claim per tick; pollLease is how long a
	// claimed watch stays with this replica if it dies mid-read.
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
// Implemented by *checkout.Collector.
type InvoiceSettler interface {
	// SettleSolanaTransfer settles one transfer on a purchase's reference
	// exactly once, crediting the purchase when the transfer pays it.
	SettleSolanaTransfer(ctx context.Context, collectionID uuid.UUID, t ObservedTransfer) (*Receipt, error)
	// ExpireSolanaCheckout returns checkout credit after a clean, unpaid watch.
	ExpireSolanaCheckout(ctx context.Context, d *db.DB, collection gen.BillingPaymentCollection) error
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

// SolanaPayPoller reads the chain for every watched collection's reference.
// Replicas share the work through ClaimDue; all state is on the collections.
// Between passes it sleeps until the earliest next read, or until a watch
// starts (wakeChannel); with none watched it does nothing.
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
	next, err := p.db.GenDirectory().NextSolanaPayWatch(ctx, now)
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
	leaseWait := time.Duration(next.LeaseLeftSeconds * float64(time.Second))
	return max(next.NextAttemptAt.Sub(now), leaseWait), true
}

// notePoll and noteNext key SolanaPayPoller.noted.
const (
	notePoll = "poll"
	noteNext = "next poll"
)

// causes is a poll failure without its counts and examples: the distinct
// causes of a tally, else the error's text.
func causes(err error) string {
	var tally *apperr.TallyError
	if !errors.As(err, &tally) {
		return apperr.Cause(err)
	}
	var out []string
	for _, c := range tally.Unwrap() {
		out = append(out, apperr.Cause(c))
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

// PollOnce claims the due watches and reads each once, per merchant. Its
// error counts the watches whose read failed, by cause.
func (p *SolanaPayPoller) PollOnce(ctx context.Context) error {
	now := p.clock.Now()
	refs, err := ClaimDue(ctx, p.db, now, pollLease, pollBatch)
	if err != nil || len(refs) == 0 {
		return err
	}
	byMerchant := map[uuid.UUID][]gen.BillingPaymentCollection{}
	for _, r := range refs {
		byMerchant[r.MerchantID] = append(byMerchant[r.MerchantID], r)
	}
	failed := apperr.NewTally("Solana Pay references")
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
				failed.Add(mid.String()+"/"+r.ID.String(), fmt.Errorf("merchant pass: %w", err))
			}
		}
	}
	return errors.Join(failed.Err(), ctx.Err())
}

// release hands claimed watches back when the poller stops before reading
// them, so the next process reads them at once instead of after the lease.
// It undoes ClaimDue, on a fresh connection: the pass's may be gone.
func (p *SolanaPayPoller) release(ctx context.Context, rows []gen.BillingPaymentCollection) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	now, q := p.clock.Now(), p.db.GenDirectory()
	held := apperr.NewTally("claimed watches")
	for _, r := range rows {
		if r.LeaseExpiresAt == nil {
			continue
		}
		held.Add(r.MerchantID.String()+"/"+r.ID.String(), ScheduleWatch(ctx, q, r.MerchantID, r.ID, *r.LeaseExpiresAt, now))
	}
	if err := held.Err(); err != nil {
		p.Log.WarnContext(ctx, "Solana Pay: claimed watches wait out their lease", logx.Err(err))
	}
}

// pollMerchant reads each of one merchant's claimed watches, adding each
// failed read or reschedule to failed.
func (p *SolanaPayPoller) pollMerchant(ctx context.Context, rows []gen.BillingPaymentCollection, failed *apperr.Tally) {
	for i, r := range rows {
		if ctx.Err() != nil {
			p.release(ctx, rows[i:])
			return
		}
		next, ended, err := p.check(ctx, r)
		if ctx.Err() != nil {
			p.release(ctx, rows[i:])
			return
		}
		id := r.MerchantID.String() + "/" + r.ID.String()
		if err != nil {
			failed.Add(id, fmt.Errorf("check: %w", err))
			next = max(next, errorRecheck)
		} else if ended {
			continue
		}
		if r.LeaseExpiresAt == nil {
			continue
		}
		if err := ScheduleWatch(ctx, p.db.Gen(ctx), r.MerchantID, r.ID, *r.LeaseExpiresAt, p.clock.Now().Add(next)); err != nil {
			failed.Add(id, fmt.Errorf("reschedule: %w", err))
		}
	}
}

// check reads one watched collection's reference and returns when to read it
// again, or that its watch ended: past its end, or a subscribe once paid.
func (p *SolanaPayPoller) check(ctx context.Context, row gen.BillingPaymentCollection) (time.Duration, bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return 0, false, err
	}
	if row.LeaseExpiresAt == nil {
		return 0, false, fmt.Errorf("solana: claimed watch %s carries no lease", row.ID)
	}
	lease := *row.LeaseExpiresAt
	w, err := WatchOf(row)
	if err != nil {
		return 0, false, err
	}
	var railState map[string]any
	if err := models.FromJSONB(row.RailState, &railState, "payment_collections.rail_state"); err != nil {
		return 0, false, err
	}
	if w.Kind == ReferenceSubscribe {
		ctx = db.WithPSPID(ctx, row.PspID)
	}
	// A read proves the history only up to when it began: one begun before
	// the watch's end neither ends it nor gives it up.
	began := p.clock.Now()
	holdsCredit := false
	if row.CheckoutSessionID != nil && !w.Paid() {
		checkout, err := p.db.Gen(ctx).GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: mid.UUID(), ID: *row.CheckoutSessionID})
		if err != nil {
			return 0, false, err
		}
		holdsCredit = checkout.CreditedAmount > 0 && checkout.CollectionID != nil && *checkout.CollectionID == row.ID
	}
	readErr := func() error {
		rpc, err := p.rpcBuilder.Resolve(ctx, mid)
		if err != nil {
			return err
		}
		if rpc == nil {
			return errRPCNotArmed
		}
		if w.Kind == ReferencePurchase {
			if holdsCredit && w.BuiltValidHeight != nil && !began.Before(w.EndsAt) {
				height, err := rpc.GetBlockHeight(ctx, chainrpc.CommitmentFinalized)
				if err != nil {
					return err
				}
				if height <= uint64(max(*w.BuiltValidHeight, 0)) {
					return errAwaitingFinality
				}
			}
			return p.settlePurchase(ctx, rpc, w, row, railState, lease, holdsCredit)
		}
		if w.Paid() {
			return nil
		}
		sigs, err := rpc.SignaturesBetween(ctx, w.Reference, "", "", signaturePage)
		if err != nil {
			return err
		}
		awaiting, err := p.confirmMirror(ctx, w, sigs)
		if awaiting && err == nil {
			return errAwaitingFinality
		}
		return err
	}()
	if errors.Is(readErr, errAwaitingFinality) {
		// A first payment not yet final is watched until it is, its deadline
		// notwithstanding: enrollment judges it by when it landed.
		return pendingInterval(p.clock.Now().Sub(w.CreatedAt)), false, nil
	}
	current, err := p.db.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: w.ID})
	if err != nil {
		return 0, false, errors.Join(readErr, err)
	}
	if w, err = WatchOf(current); err != nil {
		return 0, false, errors.Join(readErr, err)
	}
	now := p.clock.Now()
	next, end := watchStep(w, began, readErr)
	if end {
		if err := p.finishWatch(ctx, mid, w, current, lease, now); err != nil {
			return 0, false, err
		}
		return 0, true, nil
	}
	if why := unreadable(w, began, readErr); why != "" {
		if holdsCredit {
			return time.Hour, false, readErr
		}
		if err := p.abandon(ctx, mid, w, row.PspID, lease, why, now); err != nil {
			return 0, false, errors.Join(readErr, err)
		}
		return 0, true, nil
	}
	return next, false, readErr
}

// finishWatch ends a watch whose chain history was cleanly read past its end
// (or a subscribe once paid). An unpaid collection still waiting on its
// customer closes expired on that chain evidence so retention can prune it.
func (p *SolanaPayPoller) finishWatch(ctx context.Context, mid billing.MerchantID, w Watch, collection gen.BillingPaymentCollection, lease, now time.Time) error {
	return p.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := p.db.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if collection.CheckoutSessionID != nil {
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: collection.CustomerID}); err != nil {
				return err
			}
		}
		ended, err := EndWatch(ctx, q, mid.UUID(), w.ID, lease, now)
		if err != nil || !ended || w.Paid() {
			return err
		}
		reason := "the customer did not pay before it expired"
		_, err = q.CloseCollection(ctx, gen.CloseCollectionParams{
			MerchantID: mid.UUID(),
			ID:         w.ID,
			Status:     models.OperationExpired,
			Reason:     &reason,
			Now:        now,
		})
		if err != nil || collection.CheckoutSessionID == nil {
			return err
		}
		return p.settler.ExpireSolanaCheckout(ctx, d, collection)
	})
}

// watchReadGrace is how long past its end a watch whose reads keep failing
// is read again: a failure that passes may still show its transfer.
const watchReadGrace = 24 * time.Hour

// unreadable is why a watch past its end stops though its last read failed:
// no RPC armed for the merchant or a node without the reference's history,
// which no retry mends, or a failure lasting watchReadGrace. "" reads again.
func unreadable(w Watch, now time.Time, readErr error) string {
	switch {
	case readErr == nil || w.EndsAt.IsZero() || now.Before(w.EndsAt):
		return ""
	case errors.Is(readErr, errRPCNotArmed):
		return "rpc_not_armed"
	case errors.Is(readErr, errHistoryGap):
		return "history_gap"
	case !now.Before(w.EndsAt.Add(watchReadGrace)):
		return "read_failing"
	}
	return ""
}

// abandon ends a watch no read can finish and raises it for a person to read
// the chain. No evidence, no action: the collection is neither settled nor
// expired by it. If another replica took over the lease, nothing is raised.
func (p *SolanaPayPoller) abandon(ctx context.Context, mid billing.MerchantID, w Watch, psp uuid.UUID, lease time.Time, why string, now time.Time) error {
	body, err := json.Marshal(map[string]any{"operation_id": billing.ProviderOperationID(w.ID).String(), "reference": w.Reference,
		"watch_ended_at": w.EndsAt.UTC().Format(time.RFC3339), "reason": why})
	if err != nil {
		return err
	}
	var pspID *uuid.UUID
	if psp != uuid.Nil {
		pspID = &psp
	}
	action := fmt.Sprintf("OpenRails stopped reading Solana Pay reference %s (operation %s) past its watch's end: its chain reads fail (%s). Read the reference on chain: a transfer to it paid this collection and is not yet credited; none leaves nothing owed.",
		w.Reference, billing.ProviderOperationID(w.ID), why)
	return p.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		ended, err := EndWatch(ctx, q, mid.UUID(), w.ID, lease, now)
		if err != nil || !ended {
			return err
		}
		_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: mid.UUID(), PSP: pspID, Type: incidents.OperationUnsettled, Subject: incidents.OperationUnwatched,
			Action: action, Evidence: body}, incidents.Item{Key: w.ID.String(), Body: body})
		return err
	})
}

// watchStep is when a watch is read next, or that it ends: a paid subscribe
// at once, any other only once a read begun past its end (now) succeeded and
// paged through every signature. Settlement judges a transfer by when it
// landed, so that last read still credits an on-time one.
func watchStep(w Watch, now time.Time, readErr error) (time.Duration, bool) {
	switch {
	case w.Kind == ReferenceSubscribe && w.Paid():
		return 0, true
	case readErr != nil:
		return 0, false
	case len(w.ScanStack) > 0:
		return pendingRecheck, false
	case !now.Before(w.EndsAt):
		return 0, true
	case w.Pending(now) || w.Kind == ReferenceSubscribe:
		return pendingInterval(now.Sub(w.CreatedAt)), false
	}
	return watchInterval(now.Sub(w.CreatedAt)), false
}

// errRPCNotArmed: the merchant has no Solana RPC to read with.
var errRPCNotArmed = errors.New("solana: merchant RPC not armed")

// errAwaitingFinality: a subscribe's first payment landed and is not final.
var errAwaitingFinality = errors.New("solana: first payment awaits finality")

// errHistoryGap: the node answering does not hold the history a page below a
// cursor must come from, so its short or empty answer proves nothing.
var errHistoryGap = errors.New("solana: node does not hold the reference's history; read again later")

// settlePurchase walks the reference's whole signature history, oldest
// first, and hands every signature to the purchase: the first transfer that
// settles it is credited and every other one judged once (a transfer seen
// again is settlement's to recognize). The walk's position is stored, so a
// pass resumes where the last one stopped and no signature is skipped however
// many name the reference.
//
// The walk goes down from the newest signature one full page at a time,
// pushing each page's oldest signature as the next cursor, until a page is
// short: that page is complete, so it is processed and its cursor popped. A
// full page is complete only when it ends at the cursor just walked below;
// otherwise newer signatures arrived and the walk goes down again. A short
// answer is trusted only from a node that holds both its cursor and the
// newest signature already processed.
func (p *SolanaPayPoller) settlePurchase(ctx context.Context, rpc *solanarpc.RPCClient, w Watch, session gen.BillingPaymentCollection, railState map[string]any, lease time.Time, holdsCredit bool) error {
	seen, below, stack := w.SeenUntil, w.ScanBelow, append([]string{}, w.ScanStack...)
	if len(stack) == 0 {
		stack, below = []string{""}, ""
	}
	save := func() error {
		if seen == w.SeenUntil && below == w.ScanBelow && slices.Equal(stack, w.ScanStack) {
			return nil
		}
		return SaveScan(ctx, p.db, w.ID, lease, seen, stack, below)
	}
	for range pagesPerPass {
		cursor := stack[len(stack)-1]
		page, err := rpc.SignaturesBetween(ctx, w.Reference, cursor, seen, signaturePage)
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
			if page[i].HasError {
				continue
			}
			if err := p.settleSignature(ctx, rpc, w, session, railState, page[i].Signature, holdsCredit); err != nil {
				return errors.Join(err, save())
			}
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
func (p *SolanaPayPoller) settleSignature(ctx context.Context, rpc *solanarpc.RPCClient, w Watch, session gen.BillingPaymentCollection, railState map[string]any, signature string, holdsCredit bool) error {
	// OpenRails built the transaction and stamped its memo.
	policy := solanarpc.MemoRequired
	octx, cancel := context.WithTimeout(ctx, observeTimeout)
	obs, err := rpc.ObserveTransfer(octx, solanarpc.ObserveTransferRequest{
		Signature: signature, Recipient: stateString(railState, "recipient"), TokenMint: stateString(railState, "token_mint"),
		Reference: w.Reference, MemoLocalID: session.ID, MemoPolicy: policy,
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
	receipt, err := p.settler.SettleSolanaTransfer(ctx, w.ID, t)
	if err != nil {
		return err
	}
	if receipt.ReviewReason != "" {
		p.Log.WarnContext(ctx, "Solana transfer recorded for review", "reference", w.Reference, "signature", signature, "disposition", receipt.Disposition, "reason", receipt.ReviewReason)
		if holdsCredit && receipt.Disposition == Review {
			return fmt.Errorf("requiring review: %s", receipt.ReviewReason)
		}
	}
	return nil
}

// confirmMirror routes a landed subscribe to its attempt's enrollment, which
// settles the collection with its transaction. awaiting reports a subscribe
// whose funded step has not landed.
func (p *SolanaPayPoller) confirmMirror(ctx context.Context, w Watch, sigs []solanarpc.SignatureInfo) (bool, error) {
	for _, sig := range sigs {
		if sig.HasError {
			continue
		}
		err := p.settler.ConfirmSolanaSubscribeSession(ctx, w.ID, sig.Signature)
		if errors.Is(err, ErrSolanaSubscribePending) {
			return true, nil
		}
		if err != nil {
			p.Log.WarnContext(ctx, "Solana session mirror failed", logx.Err(err), "reference", w.Reference, "signature", sig.Signature)
			continue
		}
		return false, nil
	}
	return false, nil
}

// pendingInterval spaces idle pending reads out as a collection ages, up to 30 seconds.
func pendingInterval(age time.Duration) time.Duration {
	return min(max(age/10, pendingRecheck), 30*time.Second)
}

// watchInterval spaces reads of a settled collection out as it ages: minutes
// at first, six hours near the end of its watch window.
func watchInterval(age time.Duration) time.Duration {
	return min(max(age/4, time.Minute), 6*time.Hour)
}

func stateString(state map[string]any, key string) string {
	v, _ := state[key].(string)
	return strings.TrimSpace(v)
}
