package intents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/abuse"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const (
	// DefaultLease is the silence an executor is allowed before its claim is
	// treated as abandoned, not how long a handler may run: the claim is
	// renewed every lease/4 while the handler executes (renewClaimWhile), so a
	// lapsed lease means a dead, partitioned or wedged executor, never a slow
	// provider call.
	DefaultLease = 2 * time.Minute
	// ParkRetryInterval is how soon an intent parked for what time fixes (an
	// unreadable read, a missing handler) is tried again; it never escalates
	// backoff. One a hold stops (internal/holds) waits on its incident instead.
	ParkRetryInterval = 5 * time.Minute
	// VerifyDelay schedules the verifier's first look at a fresh ambiguous
	// outcome. Inconclusive reads then use the greater of the handler's backoff
	// and half the operation's age, with the age delay capped at DefaultBackoff.Cap.
	VerifyDelay = time.Minute
	// ledgerWriteTimeout bounds one detached ledger transition (LedgerWriteContext).
	ledgerWriteTimeout = 10 * time.Second
)

// LedgerWriteContext detaches a ledger write from the caller's cancellation
// (db.DetachedWriteContext). Inline provider calls have their own lease bound;
// once made, its result must reach the ledger regardless, or a timed-out
// caller leaves the row in_flight until lease expiry hands it to the executor
// instead of the verifier. Handlers also use it to persist a provider receipt
// mid-flight. Merchant and PSP survive; a closed request connection is re-pinned.
func LedgerWriteContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return db.DetachedWriteContext(ctx, ledgerWriteTimeout)
}

// Runner applies financial claims and provider evidence. Production River
// dispatch calls ExecuteDueByID/VerifyByID for one accepted operation.
type Runner struct {
	// Admissions rechecks the original staff command before its first effect,
	// and is the destructive-action breaker every irreversible write passes:
	// nil parks them all.
	Admissions *destructive.Admissions
	// OnSuccessorCommitted is an internal worker handoff, not handler context.
	// Only a top-level transition+wakeup commit can acknowledge this operation.
	OnSuccessorCommitted successorCommitHook

	CardAbuseGuard    *abuse.CardAbuseGuard
	CardFailureLedger *abuse.FailureLedger

	Store    *Store
	Registry *Registry
	// Controls are the merchants' controls every intent's gates read: its
	// writes for its acting origin, its rebills for a charge OpenRails
	// initiates, its destructive arming for a destructive write. Unreadable
	// controls (or none wired) hold every intent: a runner that cannot tell
	// them must not attempt a provider write.
	Controls controls.View
	Clock    clockwork.Clock
	Lease    time.Duration
	Log      *slog.Logger
}

func (r *Runner) transitionContext(ctx context.Context) context.Context {
	if r.OnSuccessorCommitted == nil {
		return ctx
	}
	return context.WithValue(ctx, successorCommitContextKey{}, r.OnSuccessorCommitted)
}

func (r *Runner) now() time.Time { return timeutil.FirstClock(r.Clock).Now() }

func (r *Runner) lease() time.Duration {
	if r.Lease > 0 {
		return r.Lease
	}
	return DefaultLease
}

// Stats counts one execution's outcomes for logging.
type Stats struct {
	Succeeded  int
	Retryable  int
	Unknown    int
	Terminal   int
	Parked     int
	Superseded int
}

func (r *Runner) executeOne(ctx context.Context, intent gen.BillingProviderIntent, stats *Stats) {
	logEntry := r.Log.With("intent_id", intent.ID, "intent_type", intent.IntentType, "provider", intent.Rail, "origin", intent.Origin, "attempts", intent.Attempts)
	now := r.now()

	// Pin the intent's merchant so handler execution and any merchant-scoped
	// write it triggers resolve it.
	ctx = merchant.WithID(ctx, billing.MerchantID(intent.MerchantID))
	// And its PSP: every mirror row the handler creates (charge, subscription,
	// vaulted method) inherits the account the intent is addressed to.
	ctx = pinIntentAddress(ctx, intent)
	ctx = history.WithAttribution(ctx, intentHistoryAttribution(intent, "execution"))
	// The claim beats from when it is taken: the gates and the breaker's
	// admission may wait, and a claim silent past its lease is taken over.
	ctx, stopBeat := r.renewClaimWhile(ctx, logEntry, intent)
	defer stopBeat() // A panic must not keep an abandoned claim alive.

	c, err := r.Controls.Get(ctx, intent.MerchantID)
	ctx, handler, hold := r.gates(ctx, intent, c, err, now)
	if hold.Stops() {
		stopBeat()
	}
	switch {
	case hold.Superseded:
		r.supersede(ctx, logEntry, stats, intent, hold.Reason)
		return
	case !hold.Until.IsZero():
		r.park(ctx, logEntry, stats, intent, now, Deferred(hold.Reason, hold.Until))
		return
	case hold.Held.Held() && writePosture(hold.Held):
		r.holdForWritePosture(ctx, logEntry, stats, intent, now, hold.Held)
		return
	case hold.Held.Held():
		r.park(ctx, logEntry, stats, intent, now, Blocked(hold.Held))
		return
	case hold.Reason != "":
		r.park(ctx, logEntry, stats, intent, now, Parked(hold.Reason))
		return
	}

	// The destructive-action breaker: an irreversible write is held while its
	// scope is tripped, and one no admitted action spent for counts now.
	// Fails closed: a breaker error parks rather than executing unexamined.
	if IsIrreversibleIntentType(intent.IntentType) {
		err := errors.New("destructive-action breaker not wired")
		if r.Admissions != nil {
			err = r.Admissions.AdmitWrite(ctx, writeSpend(intent), spentAtAdmission(intent), func(ctx context.Context, d *db.DB) error {
				return NewStore(d).MarkSent(ctx, intent.MerchantID, intent.ID, intent.Attempts)
			})
		}
		var held *destructive.HeldError
		if err != nil {
			stopBeat()
		}
		switch {
		case errors.As(err, &held):
			r.park(ctx, logEntry, stats, intent, now, Blocked(tripHold(held.Trip)))
			return
		case err != nil:
			r.park(ctx, logEntry, stats, intent, now, Parked("destructive-action breaker check failed: "+err.Error()))
			return
		}
	}

	outcome := handler.Execute(ctx, intent)
	stopBeat()
	r.record(ctx, logEntry, stats, handler, intent, outcome, false)
}

// Hold is what keeps an intent from its provider call at the runner's
// gates; the zero Hold lets it on to its breaker and its provider call.
type Hold struct {
	// Held stops it until its incident closes (internal/holds): it waits,
	// polling nothing.
	Held holds.Hold
	// Reason says why it waits; with no hold, time fixes it and it is tried
	// again after ParkRetryInterval.
	Reason string
	// Until is when a deferred intent is due.
	Until time.Time
	// Superseded: it no longer applies.
	Superseded bool
}

// Stops reports a hold that keeps the intent from its provider call.
func (h Hold) Stops() bool {
	return h.Held.Held() || h.Reason != "" || !h.Until.IsZero() || h.Superseded
}

// writePosture reports a hold of the merchant's writes: its readonly or
// limited control, or its disagreeing replicas.
func writePosture(h holds.Hold) bool {
	return h.Type == incidents.ReplicasDisagree || h.Type == incidents.HoldControls && (h.Subject == incidents.ControlReadonly || h.Subject == incidents.ControlLimited)
}

// tripHold is the hold of a breaker trip that refused a write.
func tripHold(t destructive.Trip) holds.Hold {
	reason := fmt.Sprintf("destructive actions tripped their %s quota (%d of %d); held by incident %s", t.Window, t.Observed, t.Limit, billing.IncidentID(t.Incident))
	if t.ExpiresAt != nil {
		reason += " until " + t.ExpiresAt.UTC().Format(time.RFC3339) + " or a person resolves it"
	}
	return holds.Hold{ID: t.Incident, Type: incidents.HoldBreaker, Reason: reason}
}

// gates runs the checks before an intent's provider call, in order: its
// admitted authority, its handler, its relevance, and the one gate
// (holds.Check) over the merchant's controls c (read with err) and the open
// holds for it at now. It writes nothing.
func (r *Runner) gates(ctx context.Context, intent gen.BillingProviderIntent, c controls.Controls, err error, now time.Time) (context.Context, Handler, Hold) {
	ctx, bindErr := r.bindIntentAction(ctx, intent)
	if bindErr != nil {
		return ctx, nil, Hold{Reason: bindErr.Error()}
	}
	handler := r.Registry.Lookup(intent.IntentType)
	if handler == nil {
		// Likely deploy skew (an intent type from a newer/older build). Keep
		// it pending — a build that knows the type will drain it.
		return ctx, nil, Hold{Reason: "no handler registered for intent type " + intent.IntentType}
	}
	rel, relErr := handler.CheckRelevance(ctx, intent)
	if relErr != nil {
		// Local read failed; not an attempt — re-check soon without burning
		// backoff.
		return ctx, handler, Hold{Reason: "relevance check failed: " + relErr.Error()}
	}
	if !rel.Applicable {
		return ctx, handler, Hold{Superseded: true, Reason: rel.Reason}
	}
	if !rel.Until.IsZero() {
		return ctx, handler, Hold{Reason: rel.Reason, Until: rel.Until}
	}
	if err != nil {
		return ctx, handler, Hold{Reason: "merchant controls unreadable; refusing to attempt a provider write: " + err.Error()}
	}
	held, err := holds.Check(ctx, r.Store.db.Gen(ctx), c, Work(ctx, intent), now)
	if err != nil {
		return ctx, handler, Hold{Reason: "holds unreadable; refusing to attempt a provider write: " + err.Error()}
	}
	return ctx, handler, Hold{Held: held, Reason: held.Reason}
}

// MerchantHolds are the merchant's controls c that hold in (holds.Controls):
// its writes (readonly holds every provider write; below full a system one no
// person approved), its rebills (held, a charge OpenRails initiates) and its
// destructive arming (disarmed, a destructive write convergence or an
// operator queued; a customer's own cancel or card removal, or the stop a
// chargeback requires, never waits on it).
func MerchantHolds(ctx context.Context, in gen.BillingProviderIntent, c controls.Controls) []holds.Hold {
	return holds.Controls(c, Work(ctx, in))
}

// RebillTypes are the charges OpenRails initiates, which the merchant's
// held rebills hold when no person asked for them.
func RebillTypes() []string {
	return []string{subscriptions.TypeManualRebill, subscriptions.TypeSubscriptionCollection, TypeInvoiceCollection, solanasubs.PullType}
}

// WaitsOnArming reports an intent the merchant's destructive arming holds: a
// delete convergence or an operator queues, but a customer's own accepted
// cancel or the stop a provider's chargeback notice requires.
func WaitsOnArming(in gen.BillingProviderIntent) bool {
	return isArmedIntent(in) && !isAcceptedCustomerCancel(in) && !isChargebackStop(in)
}

// Preview is the runner's gates for intent under the merchant controls c:
// what would hold it, read without a claim and without writing. The
// breaker's budget, checked after them, is not.
func (r *Runner) Preview(ctx context.Context, intent gen.BillingProviderIntent, c controls.Controls) Hold {
	ctx = merchant.WithID(ctx, billing.MerchantID(intent.MerchantID))
	ctx = pinIntentAddress(ctx, intent)
	_, _, hold := r.gates(ctx, intent, c, nil, r.now())
	return hold
}

// record persists what the handler did — the ledger transition — on a context
// detached from the caller's cancellation (LedgerWriteContext): the provider
// call is already made, so its outcome must land even when the caller has
// since timed out.
func (r *Runner) record(ctx context.Context, logEntry *slog.Logger, stats *Stats, handler Handler, intent gen.BillingProviderIntent, outcome Outcome, verifying bool) {
	ctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	r.apply(ctx, logEntry, stats, handler, intent, outcome, verifying)
}

// EnqueueAndExecute records the intent and immediately claims and executes it
// through the same gate/execute/classify pipeline as the scheduled executor.
// Callers branch on the returned row's Status: succeeded, pending (parked; the
// reason is last_failure_reason, not an error), unknown_needs_verify or
// failed_*. Whatever does not finish inline is drained later, so a dying
// caller loses nothing. A key that conflicts with an unclaimable row
// (succeeded, terminal, mid-lease, expired) returns that row untouched.
func (r *Runner) EnqueueAndExecute(ctx context.Context, p EnqueueParams) (gen.BillingProviderIntent, error) {
	p.Inline = true
	row, err := r.Store.Enqueue(ctx, p)
	if err != nil {
		return gen.BillingProviderIntent{}, err
	}
	return r.executeInline(ctx, row)
}

// EnqueueOwnedAndExecute is EnqueueAndExecute for work whose idempotency key
// may already name another request: owns sees the canonical row the enqueue
// returned (the existing row when the key was taken) and refuses it before
// anything executes or is returned.
func (r *Runner) EnqueueOwnedAndExecute(ctx context.Context, p EnqueueParams, owns func(gen.BillingProviderIntent) error) (gen.BillingProviderIntent, error) {
	p.Inline = true
	row, err := r.Store.Enqueue(ctx, p)
	if err != nil {
		return gen.BillingProviderIntent{}, err
	}
	if err := owns(row); err != nil {
		return gen.BillingProviderIntent{}, err
	}
	return r.executeInline(ctx, row)
}

// executeInline runs a request's accepted operation in the request.
func (r *Runner) executeInline(ctx context.Context, row gen.BillingProviderIntent) (gen.BillingProviderIntent, error) {
	ctx, cancel := db.DetachedWriteContext(ctx, r.lease())
	defer cancel()
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.BeforeInline, Kind: row.IntentType, Operation: row.ID}); err != nil {
		return gen.BillingProviderIntent{}, err
	}
	return r.ExecuteFirstByID(ctx, row.ID)
}

// ExecuteFirstByID runs the first attempt of committed work its caller just
// accepted, without enqueuing or changing its payload. An operation attempted
// already is returned as it stands: its retries belong to its scheduled wake.
func (r *Runner) ExecuteFirstByID(ctx context.Context, id uuid.UUID) (gen.BillingProviderIntent, error) {
	return r.executeByID(ctx, id, r.Store.ClaimFirstByID)
}

// ExecuteDueByID runs committed work for its scheduled wake, only once its next
// attempt is due, so a second wake of the same operation never runs it before
// its backoff.
func (r *Runner) ExecuteDueByID(ctx context.Context, id uuid.UUID) (gen.BillingProviderIntent, error) {
	return r.executeByID(ctx, id, r.Store.ClaimDueByID)
}

// ExecuteNowByID runs committed work whatever its backoff. It is only for an
// explicit retry by the operation's owner that no scheduled wake makes.
func (r *Runner) ExecuteNowByID(ctx context.Context, id uuid.UUID) (gen.BillingProviderIntent, error) {
	return r.executeByID(ctx, id, r.Store.ClaimNowByID)
}

func (r *Runner) executeByID(ctx context.Context, id uuid.UUID, claim func(context.Context, uuid.UUID, time.Time, time.Duration) (gen.BillingProviderIntent, bool, error)) (gen.BillingProviderIntent, error) {
	// The in_flight claim is the record that a call may follow: it commits
	// before the call, never with a caller's transaction.
	if r.Store.db.Tx() != nil {
		return gen.BillingProviderIntent{}, errors.New("intents: a provider write's claim must commit before its call, outside any transaction")
	}
	row, err := r.Store.Get(ctx, id)
	if err != nil {
		return gen.BillingProviderIntent{}, err
	}
	if ManualPaymentMethodDelete(row) && !manualDeleteAllowed(ctx, row.ID) {
		return row, ErrManualPaymentMethodDeleteRequired
	}
	switch row.Status {
	case StatusPending, StatusFailedRetryable:
		// claimable below
	default:
		return row, nil
	}

	claimed, ok, err := claim(ctx, row.ID, r.now(), r.lease())
	if err != nil {
		return gen.BillingProviderIntent{}, err
	}
	if !ok {
		// Raced into an unclaimable state (another executor's lease, expiry
		// sweep, attempted already or not yet due); the durable row stands
		// and the scheduled pipeline owns it.
		return r.Store.Get(ctx, row.ID)
	}

	var stats Stats
	r.executeOne(ctx, claimed, &stats)
	return r.Store.Get(ctx, row.ID)
}

// renewClaimWhile attaches the run's claim to ctx and beats its lease every
// lease/4 until the returned stop is called. A beat renews only the claim this
// run holds; one that matches nothing means the lease lapsed or another
// executor claimed the row, so the claim is marked lost and every later
// provider charge of this run is refused (RequireClaim). The handler's outcome
// is still recorded, guarded by the next executor's verify-before-write.
// Renewal errors (DB unreachable) are logged and retried on the next beat.
func (r *Runner) renewClaimWhile(ctx context.Context, logEntry *slog.Logger, in gen.BillingProviderIntent) (context.Context, func()) {
	ctx, held := withClaim(ctx, in)
	lease := r.lease()
	hbCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := r.newTicker(lease / 4)
		defer ticker.Stop()
		beatFailed := false
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.Chan():
			}
			renewed, err := r.Store.RenewClaim(hbCtx, in.ID, in.Status, in.ClaimToken, lease)
			switch {
			case err != nil && hbCtx.Err() == nil:
				// One run's renewals fail alike: the first is logged.
				level := slog.LevelDebug
				if !beatFailed {
					level, beatFailed = slog.LevelWarn, true
				}
				logEntry.Log(ctx, level, "intent lease renewal failed; retrying next beat", logx.Err(err))
			case err == nil && !renewed:
				held.lose()
				logEntry.WarnContext(ctx, "intent claim no longer held by this run; it sends nothing further")
				_ = failpoint.Hit(hbCtx, failpoint.Site{Point: failpoint.ClaimLost, Kind: in.IntentType, Operation: in.ID, Subscription: subscriptionOf(in)})
				return
			}
		}
	}()
	return ctx, func() {
		cancel()
		<-done
	}
}

func subscriptionOf(in gen.BillingProviderIntent) uuid.UUID {
	if in.SubscriptionID == nil {
		return uuid.Nil
	}
	return *in.SubscriptionID
}

func (r *Runner) newTicker(d time.Duration) clockwork.Ticker {
	if r.Clock != nil {
		return r.Clock.NewTicker(d)
	}
	return clockwork.NewRealClock().NewTicker(d) //openrails:clock lease heartbeat cadence is elapsed physical time
}

// terminalCommitter is internal to the runner contract. Only converted handlers
// opt in; the marker never bypasses durable-state readback.
type terminalCommitter interface{ CommitsTerminalOutcome() bool }

// intentTerminalCommitter lets a rail-dispatched handler commit terminal
// outcomes for some rails while leaving others to the runner.
type intentTerminalCommitter interface {
	CommitsTerminalOutcomeFor(gen.BillingProviderIntent) bool
}

func commitsTerminalOutcome(handler Handler, in gen.BillingProviderIntent) bool {
	if owner, ok := handler.(intentTerminalCommitter); ok {
		return owner.CommitsTerminalOutcomeFor(in)
	}
	owner, ok := handler.(terminalCommitter)
	return ok && owner.CommitsTerminalOutcome()
}

// intentBackoff lets a rail-dispatched handler select per-rail retry backoff.
type intentBackoff interface {
	BackoffFor(gen.BillingProviderIntent) time.Duration
}

func backoffFor(handler Handler, in gen.BillingProviderIntent) time.Duration {
	if b, ok := handler.(intentBackoff); ok {
		return b.BackoffFor(in)
	}
	return handler.Backoff(in.Attempts)
}

// apply writes one classified outcome to the ledger, detached from the
// caller's cancellation. verifying selects how OutcomeAmbiguous is read: still
// inconclusive (back off by attempts and operation age) or fresh (first verify soon).
func (r *Runner) apply(ctx context.Context, logEntry *slog.Logger, stats *Stats, handler Handler, intent gen.BillingProviderIntent, outcome Outcome, verifying bool) {
	ctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	ctx = r.transitionContext(ctx)
	now := r.now()
	terminalOwned := false
	if commitsTerminalOutcome(handler, intent) && (outcome.Class == OutcomeSucceeded || outcome.Class == OutcomeTerminal) {
		expected := StatusSucceeded
		if outcome.Class == OutcomeTerminal {
			expected = StatusFailedTerminal
		}
		current, err := r.Store.Get(ctx, intent.ID)
		if err != nil {
			logEntry.ErrorContext(ctx, "intent ledger: cannot verify transactionally completed outcome", logx.Err(err))
			return
		}
		if current.Status != expected {
			logEntry.ErrorContext(ctx, "intent ledger: handler did not commit its terminal outcome", "expected", expected, "actual", current.Status)
			return
		}
		terminalOwned = true
	}
	var err error
	applied := outcome.Class
	switch outcome.Class {
	case OutcomeSucceeded:
		if !terminalOwned {
			err = r.Store.MarkSucceeded(ctx, intent, now, outcome.Evidence)
		}
	case OutcomeRetryable:
		next := now.Add(backoffFor(handler, intent))
		if verifying && (intent.IntentType == "subscription_collection" || intent.IntentType == TypeInvoiceCollection) {
			submitted, malformed := hasSubmissionEvidence(intent)
			if !submitted && malformed == nil {
				// Read back unsent while a control holds it: it waits on the
				// control, not a re-read.
				c, cerr := r.Controls.Get(ctx, intent.MerchantID)
				if cerr != nil {
					err = r.Store.MarkUnknown(ctx, intent, now.Add(ParkRetryInterval), "merchant controls unreadable: "+cerr.Error(), nil)
					applied = OutcomeAmbiguous
					break
				}
				if held := MerchantHolds(ctx, intent, c); len(held) > 0 {
					err = r.block(ctx, logEntry, intent, held[0], nil, false, nil)
					applied = OutcomeParked
					break
				}
				// Verified-unsubmitted recovery is ready work, not a failed
				// provider attempt. Execute still rechecks every write guard.
				next = now
			}
		}
		if !verifying {
			if hold, unavailable := r.unavailable(ctx, intent, now); unavailable {
				// Its PSP has not answered for an hour: it waits for an answer.
				err = r.block(ctx, logEntry, intent, hold, nil, true, nil)
				applied = OutcomeParked
				break
			}
		}
		err = r.Store.MarkFailedRetryable(ctx, intent, next, outcome.Reason)
	case OutcomeAmbiguous:
		delay := VerifyDelay
		if verifying {
			delay = max(backoffFor(handler, intent), min(now.Sub(submittedAt(handler, intent))/2, DefaultBackoff.Cap))
		}
		err = r.Store.MarkUnknown(ctx, intent, now.Add(delay), outcome.Reason, outcome.Evidence)
	case OutcomeTerminal:
		if !terminalOwned {
			err = r.Store.MarkFailedTerminal(ctx, intent, outcome.Reason, outcome.Evidence)
		}
	case OutcomeParked:
		if verifying {
			err = r.Store.MarkUnknown(ctx, intent, now.Add(ParkRetryInterval), outcome.Reason, outcome.Evidence)
			applied = OutcomeAmbiguous
		} else {
			if unsent, _ := outcome.Evidence["destructive_before_effect"].(bool); unsent && !outcome.Hold.Held() {
				if err := r.Store.park(ctx, intent, now.Add(ParkRetryInterval), outcome.Reason, []byte(`{"destructive_before_effect":true}`)); err != nil {
					if !fencedOut(ctx, logEntry, err, StatusPending, outcome.Reason) {
						logEntry.ErrorContext(ctx, "cannot persist unsent destructive operation", logx.Err(err))
					}
				} else {
					stats.Parked++
				}
				return
			}
			r.park(ctx, logEntry, stats, intent, now, outcome)
			return
		}
	default:
		err = r.Store.MarkUnknown(ctx, intent, now.Add(ParkRetryInterval), "unrecognized outcome class", nil)
		applied = OutcomeAmbiguous
	}
	if err != nil {
		if !fencedOut(ctx, logEntry, err, applied.String(), outcome.Reason) {
			logEntry.ErrorContext(ctx, "intent ledger: outcome transition failed; lease expiry will re-surface the intent", logx.Err(err))
		}
		return
	}
	// Reporting follows a confirmed write/read. A failed transition is never a
	// successful payment or terminal refusal in worker statistics.
	switch applied {
	case OutcomeSucceeded:
		attemptsNoted.Clear(intent.ID)
		stats.Succeeded++
		logEntry.InfoContext(ctx, "intent succeeded", "evidence", outcome.Evidence)
		keepPayload, keepEvidence := prunePolicyFor(handler, intent)
		if err := r.Store.PruneSucceeded(ctx, intent.ID, outcome.Evidence, keepPayload, keepEvidence); err != nil {
			logEntry.WarnContext(ctx, "intent ledger: prune failed; full durable result retained", logx.Err(err))
		}
	case OutcomeRetryable:
		stats.Retryable++
		logEntry.Log(ctx, attemptLevel(intent.ID, "retry", outcome.Reason), "intent attempt failed; will retry", "reason", outcome.Reason)
	case OutcomeAmbiguous:
		stats.Unknown++
		logEntry.Log(ctx, attemptLevel(intent.ID, "ambiguous", outcome.Reason), "intent outcome ambiguous; verifier will resolve via provider reads", "reason", outcome.Reason)
	case OutcomeTerminal:
		attemptsNoted.Clear(intent.ID)
		level := slog.LevelError
		if outcome.Evidence["declined"] == true {
			// A decline is an outcome, not a failure of OpenRails.
			level = slog.LevelInfo
			r.recordInvoiceCardDecline(ctx, intent)
		}
		stats.Terminal++
		logEntry.Log(ctx, level, "intent failed terminally", "reason", outcome.Reason)
		if pruneTerminalPayloadFor(handler) {
			if err := r.Store.PruneTerminalPayload(ctx, intent.ID); err != nil {
				logEntry.WarnContext(ctx, "intent ledger: terminal payload prune failed", logx.Err(err))
			}
		}
	}
}

// submissionDater is a handler that records its operation's submission
// itself rather than as evidence's submitted_at.
type submissionDater interface {
	SubmittedAt(gen.BillingProviderIntent) (time.Time, bool)
}

// submittedAt is when intent was last sent, on the business clock, from which
// its verification ages; before any record of a send, its creation.
func submittedAt(handler Handler, intent gen.BillingProviderIntent) time.Time {
	if d, ok := handler.(submissionDater); ok {
		if at, ok := d.SubmittedAt(intent); ok {
			return at
		}
	}
	if at, err := time.Parse(time.RFC3339Nano, EvidenceString(intent, "submitted_at")); err == nil {
		return at
	}
	return intent.CreatedAt
}

// prunePolicy lets a handler keep the heavy columns the prune would otherwise
// drop from its succeeded tombstone. Implement it only when something reads
// the column after success: archive replay of the payload, or the catalog
// status view's verification booleans (internal/service/catalog_extras.go).
// The default drops the payload and slims evidence to pruneEvidenceKeys.
type prunePolicy interface {
	PrunePolicy() (keepPayload, keepEvidence bool)
}

// intentPrunePolicy lets a multi-rail handler choose its prune policy per
// operation.
type intentPrunePolicy interface {
	PrunePolicyFor(gen.BillingProviderIntent) (keepPayload, keepEvidence bool)
}

// terminalPayloadPruner is implemented by handlers whose live payload contains
// a short-lived credential that must not remain after terminal classification.
type terminalPayloadPruner interface {
	PruneTerminalPayload() bool
}

// prunePolicyFor resolves the handler's prune policy, defaulting to the
// aggressive slim (drop payload, slim evidence to the pointer keys).
func prunePolicyFor(handler Handler, in gen.BillingProviderIntent) (keepPayload, keepEvidence bool) {
	if pp, ok := handler.(intentPrunePolicy); ok {
		return pp.PrunePolicyFor(in)
	}
	if pp, ok := handler.(prunePolicy); ok {
		return pp.PrunePolicy()
	}
	return false, false
}

func pruneTerminalPayloadFor(handler Handler) bool {
	policy, ok := handler.(terminalPayloadPruner)
	return ok && policy.PruneTerminalPayload()
}

// attemptsNoted is each operation's retry or ambiguity last logged.
var attemptsNoted logx.States

// attemptLevel is Warn for an operation's first retry or ambiguity of a
// reason, Debug for the same again.
func attemptLevel(id uuid.UUID, what, reason string) slog.Level {
	if attemptsNoted.Changed(id, what+": "+reason) {
		return slog.LevelWarn
	}
	return slog.LevelDebug
}

// parksNoted are the park reasons each merchant logged: a reason every
// recheck meets again logs once per merchant.
var parksNoted logx.States

// parkKey is one merchant's park reason.
type parkKey struct {
	merchant uuid.UUID
	reason   string
}

// park and supersede are ledger transitions like apply and detach the same way.
// A park a hold stops blocks on its incident (block); any other is tried again
// after ParkRetryInterval, or at a deferral's time.
func (r *Runner) park(ctx context.Context, logEntry *slog.Logger, stats *Stats, intent gen.BillingProviderIntent, now time.Time, outcome Outcome) {
	if outcome.Hold.Held() {
		var recovery []byte
		if unsent, _ := outcome.Evidence["destructive_before_effect"].(bool); unsent {
			recovery = []byte(`{"destructive_before_effect":true}`)
		}
		if err := r.block(ctx, logEntry, intent, outcome.Hold, recovery, false, outcome.pspHeld); err != nil {
			if !fencedOut(ctx, logEntry, err, StatusPending, outcome.Reason) {
				logEntry.ErrorContext(ctx, "intent ledger: block failed; lease expiry will re-surface the intent", logx.Err(err))
			}
			return
		}
		stats.Parked++
		return
	}
	ctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	ctx = r.transitionContext(ctx)
	until := outcome.Until
	deferred := !until.IsZero()
	var err error
	if deferred {
		err = r.Store.Defer(ctx, intent, until)
	} else {
		until = now.Add(ParkRetryInterval)
		err = r.Store.Park(ctx, intent, until, outcome.Reason)
	}
	if err != nil {
		if !fencedOut(ctx, logEntry, err, StatusPending, outcome.Reason) {
			logEntry.ErrorContext(ctx, "intent ledger: park failed; lease expiry will re-surface the intent", logx.Err(err))
		}
		return
	}
	stats.Parked++
	// A deferral is a wait the operation asked for; a park reason repeats on
	// every recheck. Each logs at Debug once the merchant's reason is logged.
	if deferred || !parksNoted.Changed(parkKey{intent.MerchantID, outcome.Reason}, "") {
		logEntry.DebugContext(ctx, "intent parked (stays pending)", "reason", outcome.Reason, "until", until)
		return
	}
	logEntry.WarnContext(ctx, "intent parked (stays pending)", "reason", outcome.Reason, "until", until, "merchant_id", intent.MerchantID)
}

// block parks intent on h's incident, opening it when h names none (Park),
// polling nothing until it closes; a PSP whose credentials are missing is
// noted, so a change of its configuration is watched for. An incident that
// closed meanwhile leaves a park time fixes. The first block of a merchant's
// hold logs once.
func (r *Runner) block(ctx context.Context, logEntry *slog.Logger, intent gen.BillingProviderIntent, h holds.Hold, recovery []byte, attempted bool, held *psphold.Held) error {
	ctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	ctx = r.transitionContext(ctx)
	d := r.Store.db
	err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		h.ID, err = holds.Park(ctx, d.NewWithPgxTx(tx).Gen(ctx), h)
		return err
	})
	if err == nil {
		err = r.Store.Block(ctx, intent, h.ID, h.Reason, recovery, attempted, r.now())
	}
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, ErrHoldClosed) {
		return r.Store.Park(ctx, intent, r.now().Add(ParkRetryInterval), h.Reason)
	}
	if err != nil {
		return err
	}
	psphold.Note(ctx, r.Log, held)
	if blocksNoted.Changed(parkKey{intent.MerchantID, h.ID.String()}, "") {
		logEntry.WarnContext(ctx, "provider operations wait on a holding incident; it closing runs them", "incident_id", h.ID, "type", h.Type, "reason", h.Reason, "merchant_id", intent.MerchantID)
	} else {
		logEntry.DebugContext(ctx, "intent blocked", "incident_id", h.ID, "reason", h.Reason)
	}
	return nil
}

// unavailable is the hold of a failure on a PSP that has not answered for
// holds.UnavailableAfter, and whether it holds: the PSP's next answer
// releases what waits on it, not a retry each.
func (r *Runner) unavailable(ctx context.Context, in gen.BillingProviderIntent, now time.Time) (holds.Hold, bool) {
	if in.PspID == nil {
		return holds.Hold{}, false
	}
	since, held, err := holds.Unavailable(ctx, r.Store.db.Gen(ctx), in.MerchantID, *in.PspID, now)
	if err != nil || !held {
		return holds.Hold{}, false
	}
	return holds.PSPUnavailable(in.MerchantID, *in.PspID, since), true
}

// blocksNoted are the holds each merchant logged.
var blocksNoted logx.States

func (r *Runner) supersede(ctx context.Context, logEntry *slog.Logger, stats *Stats, in gen.BillingProviderIntent, reason string) {
	ctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	if err := r.Store.MarkSuperseded(ctx, in, reason); err != nil {
		if !fencedOut(ctx, logEntry, err, StatusSuperseded, reason) {
			logEntry.ErrorContext(ctx, "intent ledger: mark superseded failed; lease expiry will re-surface the intent", logx.Err(err))
		}
		return
	}
	stats.Superseded++
	logEntry.DebugContext(ctx, "intent superseded (no longer applicable)", "reason", reason)
}

// fencedOut logs a transition its claim no longer held: the store kept its
// answer beside the live claim's (ErrClaimFenced).
func fencedOut(ctx context.Context, logEntry *slog.Logger, err error, status, reason string) bool {
	if !errors.Is(err, ErrClaimFenced) {
		return false
	}
	logEntry.WarnContext(ctx, "intent outcome reached after its claim lapsed; kept as evidence, not applied", "outcome", status, "reason", reason)
	return true
}

// PinIntentAddress puts the account the intent is addressed to on the context,
// so rail lookups and DB queries stay pinned to the intent's accepted PSP.
func PinIntentAddress(ctx context.Context, intent gen.BillingProviderIntent) context.Context {
	return pinIntentAddress(ctx, intent)
}

// pinIntentAddress puts the account the intent is addressed to on the context,
// so every mirror row a handler or verifier writes inherits the intent's
// provenance instead of re-resolving it. An intent names a PSP, a custodian,
// or both (custodian-proxy write); provider_intents_addressed_check
// guarantees at least one.
func pinIntentAddress(ctx context.Context, intent gen.BillingProviderIntent) context.Context {
	ctx = db.WithPSPID(ctx, derefUUID(intent.PspID))
	return db.WithCustodianID(ctx, derefUUID(intent.CustodianID))
}

func derefUUID(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}

// VerifyByID reconciles one submitted operation on an explicit request replay.
// It claims the same lease as the scheduled verifier and performs no provider
// writes. A retryable result may subsequently enter the execute write gates.
func (r *Runner) VerifyByID(ctx context.Context, id uuid.UUID) (gen.BillingProviderIntent, error) {
	row, err := r.Store.Get(ctx, id)
	if err != nil {
		return row, err
	}
	if ManualPaymentMethodDelete(row) && !manualDeleteAllowed(ctx, id) {
		return row, ErrManualPaymentMethodDeleteRequired
	}
	// Bound before the claim: a failure leaves nothing claimed.
	ctx = merchant.WithID(ctx, billing.MerchantID(row.MerchantID))
	if ctx, err = r.bindIntentAction(ctx, row); err != nil {
		return row, err
	}
	in, ok, err := r.Store.ClaimUnknownByID(ctx, id, r.lease())
	if err != nil {
		return gen.BillingProviderIntent{}, err
	}
	if !ok {
		return r.Store.Get(ctx, id)
	}
	ctx = pinIntentAddress(ctx, in)
	ctx = history.WithAttribution(ctx, intentHistoryAttribution(in, "verification"))
	h := r.Registry.Lookup(in.IntentType)
	out := Ambiguous("no verifier registered")
	logger := r.Log.With("intent_id", in.ID)
	verifyCtx, stop := r.renewClaimWhile(ctx, logger, in)
	defer stop()
	if h != nil {
		out = h.Verify(verifyCtx, in)
	}
	stop()
	var stats Stats
	r.apply(ctx, logger, &stats, h, in, out, true)
	return r.Store.Get(ctx, id)
}

// A held write must not strand a possibly submitted operation in an execute
// state. Redispatch it through Verify, which can record positive receipts while
// the write gate remains closed, without issuing another provider mutation; a
// readback that proves it unsent then blocks it. A collection tried before is
// read back so; one on its first claim never reached its provider and, like
// any other write, waits on the hold of the merchant's writes, which then
// names it.
func (r *Runner) holdForWritePosture(ctx context.Context, logger *slog.Logger, stats *Stats, in gen.BillingProviderIntent, now time.Time, hold holds.Hold) {
	submitted, malformed := hasSubmissionEvidence(in)
	collection := in.IntentType == "subscription_collection" || in.IntentType == TypeInvoiceCollection
	if collection && in.Attempts > 1 || submitted || malformed != nil {
		writeCtx, cancel := LedgerWriteContext(ctx)
		defer cancel()
		if err := r.Store.MarkUnknown(r.transitionContext(writeCtx), in, now, hold.Reason, nil); err != nil {
			if !fencedOut(ctx, logger, err, StatusUnknownNeedsVerify, hold.Reason) {
				logger.ErrorContext(ctx, "cannot schedule held operation readback", logx.Err(err))
			}
			return
		}
		stats.Parked++
		return
	}
	r.park(ctx, logger, stats, in, now, Blocked(hold))
}
