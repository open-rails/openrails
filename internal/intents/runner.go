package intents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/abuse"
)

const (
	// DefaultLease is the silence an executor is allowed before its claim is
	// treated as abandoned, not how long a handler may run: the claim is
	// renewed every lease/4 while the handler executes (renewClaimWhile), so a
	// lapsed lease means a dead, partitioned or wedged executor, never a slow
	// provider call.
	DefaultLease = 2 * time.Minute
	// ParkRetryInterval is how soon a parked intent (kill switch, unconfigured
	// client) is re-checked; the write posture's is PostureHoldRecheck. Parks
	// are re-evaluated until the blocker lifts or relevance ends; they never
	// escalate backoff.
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
	// Config gates execution by origin x the merchant's write posture. nil
	// fails closed: every intent parks, since a runner that cannot tell the
	// posture must not attempt a provider write.
	Config ModeView
	// Destructive is the DB-backed operator kill switch, checked before every
	// destructive intent. Required: nil denies (destructive.Gate fails closed).
	Destructive *destructive.Gate
	Clock       clockwork.Clock
	Lease       time.Duration
	Log         *slog.Logger
}

func (r *Runner) transitionContext(ctx context.Context) context.Context {
	if r.OnSuccessorCommitted == nil {
		return ctx
	}
	return context.WithValue(ctx, successorCommitContextKey{}, r.OnSuccessorCommitted)
}

func (r *Runner) now() time.Time {
	if r.Clock != nil {
		return r.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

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

func (r *Runner) executeOne(ctx context.Context, intent gen.BillingProviderIntent, stats *Stats) *destructive.HeldError {
	logEntry := r.Log.With("intent_id", intent.ID, "intent_type", intent.IntentType, "provider", intent.Rail, "origin", intent.Origin, "attempts", intent.Attempts)
	now := r.now()

	// Pin the intent's merchant so handler execution and any merchant-scoped
	// write it triggers resolve it.
	ctx = merchant.WithID(ctx, billing.MerchantID(intent.MerchantID))
	// And its PSP: every mirror row the handler creates (charge, subscription,
	// vaulted method) inherits the account the intent is addressed to.
	ctx = pinIntentAddress(ctx, intent)
	ctx = history.WithAttribution(ctx, intentHistoryAttribution(intent, "execution"))

	ctx = WithChargeAdmissions(ctx, r.Admissions)
	ctx, handler, hold := r.gates(ctx, intent, r.Config, r.Destructive)
	switch hold.Kind {
	case HoldAdmission, HoldHandler, HoldRelevance, HoldDestructive:
		r.park(withHistoryHold(ctx, string(hold.Kind)), logEntry, stats, intent, now, Parked(hold.Reason))
		return nil
	case HoldSuperseded:
		r.supersede(ctx, logEntry, stats, intent.ID, hold.Reason)
		return nil
	case HoldDeferred:
		r.park(ctx, logEntry, stats, intent, now, Deferred(hold.Reason, hold.Until))
		return nil
	case HoldWritePosture:
		r.holdForWritePosture(ctx, logEntry, stats, intent, now, hold.Reason)
		return nil
	}

	// Fence every irreversible dispatch and record its logical spend before send.
	if IsIrreversibleIntentType(intent.IntentType) {
		err := errors.New("destructive-action breaker not wired")
		if r.Admissions != nil {
			err = r.Admissions.AdmitExternalWrite(ctx, writeSpend(ctx, intent), "provider_intent:"+intent.ID.String(), func(ctx context.Context, d *db.DB) error {
				return NewStore(d).MarkSent(ctx, intent.MerchantID, intent.ID, intent.Attempts)
			})
		}
		var held *destructive.HeldError
		switch {
		case errors.As(err, &held):
			r.park(withHistoryHold(ctx, "destructive_guard"), logEntry, stats, intent, now, Parked(fmt.Sprintf("destructive actions tripped their %s quota (%s, %d of %d); held until the window rolls back or a person resets it", held.Hold.Window, held.Hold.Scope, held.Hold.Observed, held.Hold.Limit)))
			return held
		case err != nil:
			r.park(withHistoryHold(ctx, "breaker_unavailable"), logEntry, stats, intent, now, Parked("destructive-action breaker check failed: "+err.Error()))
			return nil
		}
	}

	if err := r.logOperation(ctx, intent, OperationAttempting, "", nil); err != nil {
		r.park(ctx, logEntry, stats, intent, now, Parked("operation log unavailable: "+err.Error()))
		return nil
	}
	ctx, stopBeat := r.renewClaimWhile(ctx, logEntry, intent)
	defer stopBeat() // A panic must not keep an abandoned claim alive.
	outcome := handler.Execute(ctx, intent)
	stopBeat()
	r.record(ctx, logEntry, stats, handler, intent, outcome, outcome.Reason, false)
	return nil
}

// HoldKind is what keeps an intent from its provider call at the runner's
// gates.
type HoldKind string

const (
	HoldNone         HoldKind = ""
	HoldAdmission    HoldKind = "admission_unavailable"
	HoldHandler      HoldKind = "handler_unavailable"
	HoldRelevance    HoldKind = "relevance_unavailable"
	HoldSuperseded   HoldKind = "superseded"
	HoldDeferred     HoldKind = "deferred"
	HoldWritePosture HoldKind = "write_posture"
	HoldDestructive  HoldKind = "destructive_guard"
)

// Hold is one gate's verdict: none lets the intent on to its breaker and its
// provider call.
type Hold struct {
	Kind   HoldKind
	Reason string
	// Until is when a deferred intent is due.
	Until time.Time
}

// destructiveAllower is the merchant's destructive arming as the runner reads
// it before a destructive intent.
type destructiveAllower interface {
	AllowDestructive(ctx context.Context, merchantID uuid.UUID) (bool, string)
}

// gates runs the checks before an intent's provider call, in order: its
// admitted authority, its handler, its relevance, the merchant's writes for
// its acting origin, and the destructive arming. It writes nothing.
func (r *Runner) gates(ctx context.Context, intent gen.BillingProviderIntent, mode ModeView, armed destructiveAllower) (context.Context, Handler, Hold) {
	ctx, err := r.bindIntentAction(ctx, intent)
	if err != nil {
		return ctx, nil, Hold{Kind: HoldAdmission, Reason: err.Error()}
	}
	handler := r.Registry.Lookup(intent.IntentType)
	if handler == nil {
		// Likely deploy skew (an intent type from a newer/older build). Keep
		// it pending — a build that knows the type will drain it.
		return ctx, nil, Hold{Kind: HoldHandler, Reason: "no handler registered for intent type " + intent.IntentType}
	}
	rel, err := handler.CheckRelevance(ctx, intent)
	if err != nil {
		// Local read failed; not an attempt — re-check soon without burning
		// backoff.
		return ctx, handler, Hold{Kind: HoldRelevance, Reason: "relevance check failed: " + err.Error()}
	}
	if !rel.Applicable {
		return ctx, handler, Hold{Kind: HoldSuperseded, Reason: rel.Reason}
	}
	if !rel.Until.IsZero() {
		return ctx, handler, Hold{Kind: HoldDeferred, Reason: rel.Reason, Until: rel.Until}
	}
	if blocked, reason := GateExecution(ctx, mode, intent.MerchantID, ActingOrigin(intent)); blocked {
		return ctx, handler, Hold{Kind: HoldWritePosture, Reason: reason}
	}
	// The maintenance kill switch gates convergence/operator destruction. A
	// canonical authenticated customer delete is their own stored-card decision,
	// and a customer's accepted cancel their own billing decision; both still
	// pass provider mode and the destructive-action breaker.
	if WaitsOnArming(intent) && !requestedPaymentMethodDelete(ctx, intent) {
		if armed == nil {
			return ctx, handler, Hold{Kind: HoldDestructive, Reason: "destructive gate not wired; refusing destructive actions (fail closed)"}
		}
		if allowed, reason := armed.AllowDestructive(ctx, intent.MerchantID); !allowed {
			return ctx, handler, Hold{Kind: HoldDestructive, Reason: reason}
		}
	}
	return ctx, handler, Hold{}
}

// WaitsOnArming reports an intent the merchant's destructive arming holds: a
// delete convergence or an operator queues, but a customer's own accepted
// cancel or the stop a provider's chargeback notice requires.
func WaitsOnArming(in gen.BillingProviderIntent) bool {
	_, armed := armedIntentTypes[in.IntentType]
	return armed && !isAcceptedCustomerCancel(in) && !isChargebackStop(in)
}

// Preview is the runner's gates for intent under mode, with the merchant's
// destructive actions armed or not: what would hold it, read without a claim
// and without writing. The breaker's budget, checked after them, is not.
func (r *Runner) Preview(ctx context.Context, intent gen.BillingProviderIntent, mode ModeView, armed bool) Hold {
	ctx = merchant.WithID(ctx, billing.MerchantID(intent.MerchantID))
	ctx = pinIntentAddress(ctx, intent)
	_, _, hold := r.gates(ctx, intent, mode, fixedArming(armed))
	return hold
}

// fixedArming is arming a preview assumes.
type fixedArming bool

func (f fixedArming) AllowDestructive(_ context.Context, merchantID uuid.UUID) (bool, string) {
	if f {
		return true, ""
	}
	return false, "destructive actions are not armed for merchant " + merchantID.String()
}

// record persists what the handler did — the operation log's result phase and
// the ledger transition — on a context detached from the caller's cancellation
// (LedgerWriteContext): the provider call is already made, so its outcome must
// land even when the caller has since timed out.
func (r *Runner) record(ctx context.Context, logEntry *slog.Logger, stats *Stats, handler Handler, intent gen.BillingProviderIntent, outcome Outcome, reason string, verifying bool) {
	ctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	if err := r.logOperation(ctx, intent, operationPhase(outcome), reason, outcome.Evidence); err != nil {
		logEntry.ErrorContext(ctx, "intent ledger: operation result log failed", logx.Err(err))
	}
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

func (r *Runner) executeByID(ctx context.Context, id uuid.UUID, claim func(context.Context, uuid.UUID, time.Time, time.Time) (gen.BillingProviderIntent, bool, error)) (gen.BillingProviderIntent, error) {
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

	now := r.now()
	claimed, ok, err := claim(ctx, row.ID, now, now.Add(r.lease()))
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
	held := r.executeOne(ctx, claimed, &stats)
	stored, err := r.Store.Get(ctx, row.ID)
	if err == nil && held != nil && ManualPaymentMethodDelete(claimed) {
		return stored, held
	}
	return stored, err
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
			now := r.now()
			renewed, err := r.Store.RenewClaim(hbCtx, in.ID, in.Status, in.Attempts, now, now.Add(lease))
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
	return clockwork.NewRealClock().NewTicker(d)
}

// terminalCommitter is internal to the runner contract. Only converted handlers
// opt in; the marker never bypasses durable-state readback.
type terminalCommitter interface{ CommitsTerminalOutcome() bool }

// apply writes one classified outcome to the ledger, detached from the
// caller's cancellation. verifying selects how OutcomeAmbiguous is read: still
// inconclusive (back off by attempts and operation age) or fresh (first verify soon).
func (r *Runner) apply(ctx context.Context, logEntry *slog.Logger, stats *Stats, handler Handler, intent gen.BillingProviderIntent, outcome Outcome, verifying bool) {
	ctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	ctx = r.transitionContext(ctx)
	now := r.now()
	terminalOwned := false
	if owner, ok := handler.(terminalCommitter); ok && owner.CommitsTerminalOutcome() && (outcome.Class == OutcomeSucceeded || outcome.Class == OutcomeTerminal) {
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
			err = r.Store.MarkSucceeded(ctx, intent.ID, now, outcome.Evidence)
		}
	case OutcomeRetryable:
		next := now.Add(handler.Backoff(intent.Attempts))
		if verifying && (intent.IntentType == "subscription_collection" || intent.IntentType == TypeInvoiceCollection) {
			submitted, malformed := hasSubmissionEvidence(intent)
			if !submitted && malformed == nil {
				if blocked, reason := GateExecution(ctx, r.Config, intent.MerchantID, ActingOrigin(intent)); blocked {
					err = r.Store.MarkUnknown(withHistoryHold(ctx, "write_posture"), intent.ID, now.Add(ParkRetryInterval), reason, nil)
					applied = OutcomeAmbiguous
					break
				}
				// Verified-unsubmitted recovery is ready work, not a failed
				// provider attempt. Execute still rechecks every write guard.
				next = now
			}
		}
		err = r.Store.MarkFailedRetryable(ctx, intent.ID, next, outcome.Reason)
	case OutcomeAmbiguous:
		delay := VerifyDelay
		if verifying {
			// Verification age starts at submission, or creation before submission.
			started := intent.CreatedAt
			if submitted, err := time.Parse(time.RFC3339Nano, EvidenceString(intent, "submitted_at")); err == nil {
				started = submitted
			}
			delay = max(handler.Backoff(intent.Attempts), min(now.Sub(started)/2, DefaultBackoff.Cap))
		}
		err = r.Store.MarkUnknown(ctx, intent.ID, now.Add(delay), outcome.Reason, outcome.Evidence)
	case OutcomeTerminal:
		if !terminalOwned {
			err = r.Store.MarkFailedTerminal(ctx, intent.ID, outcome.Reason, outcome.Evidence)
		}
	case OutcomeParked:
		if verifying {
			err = r.Store.MarkUnknown(withHistoryHold(ctx, "execution_held"), intent.ID, now.Add(ParkRetryInterval), outcome.Reason, outcome.Evidence)
			applied = OutcomeAmbiguous
		} else {
			if unsent, _ := outcome.Evidence["destructive_before_effect"].(bool); unsent {
				if err := r.Store.park(ctx, intent.ID, now.Add(ParkRetryInterval), outcome.Reason, []byte(`{"destructive_before_effect":true}`), true); err != nil {
					logEntry.ErrorContext(ctx, "cannot persist unsent destructive operation", logx.Err(err))
				} else {
					stats.Parked++
				}
				return
			}
			r.park(ctx, logEntry, stats, intent, now, outcome)
			return
		}
	default:
		err = r.Store.MarkUnknown(ctx, intent.ID, now.Add(ParkRetryInterval), "unrecognized outcome class", nil)
		applied = OutcomeAmbiguous
	}
	if err != nil {
		logEntry.ErrorContext(ctx, "intent ledger: outcome transition failed; lease expiry will re-surface the intent", logx.Err(err))
		return
	}
	// Reporting follows a confirmed write/read. A failed transition is never a
	// successful payment or terminal refusal in worker statistics.
	switch applied {
	case OutcomeSucceeded:
		attemptsNoted.Clear(intent.ID)
		stats.Succeeded++
		logEntry.InfoContext(ctx, "intent succeeded", "evidence", outcome.Evidence)
		keepPayload, keepEvidence := prunePolicyFor(handler)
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

// prunePolicy lets a handler keep the heavy columns the prune would otherwise
// drop from its succeeded tombstone. Implement it only when something reads
// the column after success: archive replay of the payload, or the catalog
// status view's verification booleans (internal/service/catalog_extras.go).
// The default drops the payload and slims evidence to pruneEvidenceKeys.
type prunePolicy interface {
	PrunePolicy() (keepPayload, keepEvidence bool)
}

// terminalPayloadPruner is implemented by handlers whose live payload contains
// a short-lived credential that must not remain after terminal classification.
type terminalPayloadPruner interface {
	PruneTerminalPayload() bool
}

// prunePolicyFor resolves the handler's prune policy, defaulting to the
// aggressive slim (drop payload, slim evidence to the pointer keys).
func prunePolicyFor(handler Handler) (keepPayload, keepEvidence bool) {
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
func (r *Runner) park(ctx context.Context, logEntry *slog.Logger, stats *Stats, intent gen.BillingProviderIntent, now time.Time, outcome Outcome) {
	ctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	ctx = r.transitionContext(ctx)
	until := outcome.Until
	deferred := !until.IsZero()
	var err error
	if deferred {
		err = r.Store.Defer(ctx, intent.ID, until)
	} else {
		until = now.Add(ParkRetryInterval)
		if controlHold(outcome.Reason) {
			// A change of the merchant's controls wakes it; the recheck is a
			// backstop, and an expiry is kept.
			until = now.Add(PostureHoldRecheck)
			if intent.ExpiresAt != nil && intent.ExpiresAt.After(now) && intent.ExpiresAt.Before(until) {
				until = *intent.ExpiresAt
			}
		}
		err = r.Store.Park(ctx, intent.ID, until, outcome.Reason)
	}
	if err != nil {
		logEntry.ErrorContext(ctx, "intent ledger: park failed; lease expiry will re-surface the intent", logx.Err(err))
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

func (r *Runner) supersede(ctx context.Context, logEntry *slog.Logger, stats *Stats, id uuid.UUID, reason string) {
	ctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	if err := r.Store.MarkSuperseded(ctx, id, reason); err != nil {
		logEntry.ErrorContext(ctx, "intent ledger: mark superseded failed; lease expiry will re-surface the intent", logx.Err(err))
		return
	}
	stats.Superseded++
	logEntry.DebugContext(ctx, "intent superseded (no longer applicable)", "reason", reason)
}

func (r *Runner) logOperation(ctx context.Context, intent gen.BillingProviderIntent, phase OperationPhase, reason string, evidence map[string]any) error {
	return r.Store.LogOperation(ctx, intent, phase, reason, operationEvidence(intent, evidence))
}

func operationPhase(outcome Outcome) OperationPhase {
	switch outcome.Class {
	case OutcomeSucceeded:
		return OperationSucceeded
	case OutcomeAmbiguous:
		return OperationUnknown
	case OutcomeParked:
		return OperationParked
	default:
		return OperationFailed
	}
}

func operationEvidence(intent gen.BillingProviderIntent, evidence map[string]any) map[string]any {
	out := map[string]any{}
	if intent.SubscriptionID != nil {
		out["subscription_id"] = intent.SubscriptionID.String()
	}
	if intent.PaymentID != nil {
		out["payment_id"] = intent.PaymentID.String()
	}
	if intent.PriceID != nil {
		out["price_id"] = intent.PriceID.String()
	}
	for k, v := range evidence {
		out[k] = v
	}
	return out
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
	now := r.now()
	in, ok, err := r.Store.ClaimUnknownByID(ctx, id, now, now.Add(r.lease()))
	if err != nil {
		return gen.BillingProviderIntent{}, err
	}
	if !ok {
		return r.Store.Get(ctx, id)
	}
	ctx = merchant.WithID(ctx, billing.MerchantID(in.MerchantID))
	ctx = pinIntentAddress(ctx, in)
	ctx = history.WithAttribution(ctx, intentHistoryAttribution(in, "verification"))
	ctx, err = r.bindIntentAction(ctx, in)
	if err != nil {
		return in, err
	}
	h := r.Registry.Lookup(in.IntentType)
	out := Ambiguous("no verifier registered")
	logger := r.Log.With("intent_id", in.ID)
	ctx = WithChargeAdmissions(ctx, r.Admissions)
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

// PostureHoldRecheck is how long an operation its merchant's write posture
// holds waits before the gate looks again; a change of writes wakes it first.
const PostureHoldRecheck = 24 * time.Hour

// controlHold is a park reason a change of the merchant's controls lifts:
// destructive actions not armed, or its rebills held.
func controlHold(reason string) bool {
	return strings.HasPrefix(reason, destructive.NotArmedPrefix) || strings.HasPrefix(reason, controls.RebillsHeldPrefix)
}

// HoldLifted reports a pending operation its merchant's write posture or
// controls held that, read now, they admit: its wake runs it now, not at the
// recheck. Unreadable controls lift nothing.
func (r *Runner) HoldLifted(ctx context.Context, in gen.BillingProviderIntent) bool {
	if r.Config == nil || in.Status != StatusPending || in.LeaseExpiresAt != nil || in.LastFailureReason == nil {
		return false
	}
	switch reason := *in.LastFailureReason; {
	case strings.HasPrefix(reason, postureHoldPrefix):
		return r.postureLifted(ctx, in)
	case strings.HasPrefix(reason, destructive.NotArmedPrefix):
		allowed, _ := r.Destructive.AllowDestructive(ctx, in.MerchantID) // a nil gate refuses
		return allowed
	case strings.HasPrefix(reason, controls.RebillsHeldPrefix):
		holds, ok := r.Config.(interface {
			RebillHold(context.Context, uuid.UUID) string
		})
		return ok && holds.RebillHold(ctx, in.MerchantID) == ""
	}
	return false
}

// postureLifted is HoldLifted for a write-posture hold.
func (r *Runner) postureLifted(ctx context.Context, in gen.BillingProviderIntent) bool {
	var p controls.Posture
	if reader, ok := r.Config.(interface {
		Read(context.Context, uuid.UUID) (controls.Posture, error)
	}); ok {
		var err error
		if p, err = reader.Read(ctx, in.MerchantID); err != nil {
			return false
		}
	} else {
		p = r.Config.Posture(ctx, in.MerchantID)
	}
	if postureHolds(p, ActingOrigin(in)) {
		return false
	}
	postureHoldsLogged.Delete(in.MerchantID)
	return true
}

// postureHoldsLogged is each merchant's hold last logged in this process.
var postureHoldsLogged sync.Map

// notePostureHold logs once per merchant, and again when the reason changes,
// that its operations wait for its writes.
func (r *Runner) notePostureHold(ctx context.Context, merchantID uuid.UUID, reason string) {
	if prev, ok := postureHoldsLogged.Swap(merchantID, reason); ok && prev == reason {
		return
	}
	pending := StatusPending
	n, err := r.Store.db.Gen(ctx).CountProviderIntents(ctx, gen.CountProviderIntentsParams{MerchantID: merchantID, Status: &pending})
	if err != nil {
		n = -1
	}
	r.Log.WarnContext(ctx, "provider operations wait for the merchant's writes; a change of writes wakes them",
		"merchant_id", merchantID, "pending", n, "reason", reason)
}

// A held write must not strand a possibly submitted operation in an execute
// state. Redispatch it through Verify, which can record positive receipts while
// the write gate remains closed, without issuing another provider mutation.
func (r *Runner) holdForWritePosture(ctx context.Context, logger *slog.Logger, stats *Stats, in gen.BillingProviderIntent, now time.Time, reason string) {
	ctx = withHistoryHold(ctx, "write_posture")
	submitted, malformed := hasSubmissionEvidence(in)
	if in.IntentType == "subscription_collection" || in.IntentType == TypeInvoiceCollection || submitted || malformed != nil {
		writeCtx, cancel := LedgerWriteContext(ctx)
		defer cancel()
		if err := r.Store.MarkUnknown(r.transitionContext(writeCtx), in.ID, now, reason, nil); err != nil {
			logger.ErrorContext(ctx, "cannot schedule held operation readback", logx.Err(err))
			return
		}
		stats.Parked++
		return
	}
	// It waits for a change of writes, which wakes it; the recheck is only
	// a backstop, and an expiry is kept.
	until := now.Add(PostureHoldRecheck)
	if in.ExpiresAt != nil && in.ExpiresAt.After(now) && in.ExpiresAt.Before(until) {
		until = *in.ExpiresAt
	}
	writeCtx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	if err := r.Store.Park(r.transitionContext(writeCtx), in.ID, until, reason); err != nil {
		logger.ErrorContext(ctx, "intent ledger: park failed; lease expiry will re-surface the intent", logx.Err(err))
		return
	}
	stats.Parked++
	logger.DebugContext(ctx, "intent waits for the merchant's writes", "reason", reason, "until", until)
	r.notePostureHold(ctx, in.MerchantID, reason)
}
