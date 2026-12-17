package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/subscriptionderive"
)

// Engine is the pull-plane engine: it fetches each provider's declared state,
// diffs it against the local mirror, persists pull.* findings with stable
// identity and, in enforce mode, applies idempotent local mirror writes, with
// subscription transitions going through the one decider. It never mutates a
// rail: remote actions are requires_review findings, and the fetchers are
// read-only by construction. Internal-plane checks belong to the Convergence
// Engine. A run executes under exactly one merchant-scoped context.
type Engine struct {
	Fetchers map[Provider]RailFetcher
	Store    *PGStore
	Local    *PGLocalStateLoader
	// Writer applies enforce-mode local mirror writes. May be nil for
	// advisory-only engines.
	Writer *PGLocalWriter
	// Lifecycle applies subscription state convergence via ReprojectAndSync
	// (PS-2/PS-3). May be nil for advisory-only engines.
	Lifecycle *subscriptions.SubscriptionLifecycleService

	// RecoverUsagePayment qualifies an observed NMI receipt of a usage invoice
	// through its canonical financial writer before the generic subscription
	// diff. Nil leaves those receipts as visible findings.
	RecoverUsagePayment func(context.Context, uuid.UUID, string) error

	// Disputes records the dispute cases each pull read, whatever their kind,
	// so a missed webhook's case still counts. Nil records none.
	Disputes DisputeRecorder

	// Policy reads the merchant's evidence-staleness floor. A nil Policy makes
	// the decider trust only what this pass observed: stricter, never more
	// permissive.
	Policy *destructive.Gate

	// Runs records the evidence and results of enforced state changes.
	Runs *PGDestructiveRunRecorder

	// Now is the clock (defaults to time.Now UTC).
	Now func() time.Time

	// Circuit breaker for absence-based PS-2 detection: when the provider
	// reports implausibly few live subscriptions vs local state, abort the
	// provider's run instead of generating mass PS-2. Defaults: MinLocal 1
	// (no small-merchant blind spot), Ratio 0.10.
	CircuitBreakerMinLocal int
	CircuitBreakerRatio    float64

	// Actor attributes this engine's destructive runs (the operator who ran the
	// CLI, or the worker that scheduled the pass). Empty defaults to
	// "converge-enforce" — an audit trail, not authentication.
	Actor string
	Log   *slog.Logger
}

// RunParams bounds one reconcile run.
type RunParams struct {
	Mode Mode
	// Mutations, when non-nil, limits enforce-mode local writes to specific
	// mutation classes. Nil applies every safe local fix (in-process callers);
	// the operator CLI passes an explicit policy from --insert/--overwrite.
	Mutations *LocalMutationPolicy
	// Providers to reconcile; empty means every wired fetcher.
	Providers []Provider
	// PSPCoverage declares, per provider, how many PSPs the merchant has
	// active on that rail and how many this pass read. A pull arms from one
	// PSP, so anything short of complete coverage strips
	// SubscriptionsExhaustive: a roster that saw one of two accounts cannot
	// prove a subscription of the other is gone.
	PSPCoverage map[Provider]PSPCoverage
	// PSPs binds each provider section to the one merchant-scoped PSP whose
	// credentials armed its fetcher. Required: the engine scopes mirror reads
	// and stamps materialization writes with it, and a provider with no
	// binding is refused rather than run account-agnostically.
	PSPs map[Provider]PSPBinding
	// Since/Until bound the transaction window passed to the fetchers.
	Since time.Time
	Until time.Time
	// Scope narrows which optional discovery passes fetchers run during the
	// pass (e.g. FetchScopeSkipPlanDiscovery leaves external plan enumeration
	// for the final window of a multi-window refresh).
	Scope FetchScope
	// Reversals runs the reversals lane: only the window's refunds, voids and
	// disputes are diffed. It proves no coverage and resolves only reversal
	// findings it read again.
	Reversals bool
	// TransactionsOnly reads the window's transactions without the roster
	// (FetchParams.TransactionsOnly).
	TransactionsOnly bool
	// Chain places the window in a refresh's chain of windows to its horizon.
	Chain Chain
}

// LocalMutationPolicy limits a pull's local mirror writes by mutation class.
// It never permits external provider writes.
type LocalMutationPolicy struct {
	Insert    bool
	Overwrite bool
}

func (p *LocalMutationPolicy) allowsInsert() bool {
	return p == nil || p.Insert
}

func (p *LocalMutationPolicy) allows(f *Finding) bool {
	if p == nil {
		return true
	}
	switch f.Type {
	case FindingRemoteSubMissingLocal, FindingChargeMissingLocal, FindingRefundUnrecorded:
		return p.Insert
	case FindingLocalActiveRemoteDead, FindingStatusMismatch:
		return p.Overwrite
	case FindingPaymentMethodMismatch:
		if f.Apply != nil && f.Apply.AdoptPaymentMethod != nil && f.Apply.AdoptPaymentMethod.FillMissingOnly {
			return p.Insert
		}
		return p.Overwrite
	default:
		return false
	}
}

// PSPBinding is the account row a provider-pull is authorized to
// treat as authoritative. ID is billing.psps.id; AccountID is
// the raw provider-returned account identifier.
type PSPBinding struct {
	ID        uuid.UUID `json:"id"`
	Rail      string    `json:"rail"`
	AccountID string    `json:"account_id"`
}

// ProviderReport is one provider's section of the run summary.
type ProviderReport struct {
	Provider Provider `json:"provider"`
	PspID    string   `json:"psp_id,omitempty"`
	// DestructiveRunID is set when this provider's enforce pass overwrote
	// subscription state. It identifies the corresponding maintenance record.
	DestructiveRunID     string           `json:"destructive_run_id,omitempty"`
	Aborted              bool             `json:"aborted,omitempty"`
	Error                string           `json:"error,omitempty"`
	Coverage             SnapshotCoverage `json:"coverage"`
	RemoteSubscriptions  int              `json:"remote_subscriptions"`
	RemoteTransactions   int              `json:"remote_transactions"`
	RemotePaymentMethods int              `json:"remote_vault_entries"`
	LocalSubscriptions   int              `json:"local_subscriptions"`
	FindingsByType       map[string]int   `json:"findings_by_type,omitempty"`
	FindingsBySeverity   map[string]int   `json:"findings_by_severity,omitempty"`
	NewFindings          int              `json:"new_findings"`
	UpdatedFindings      int              `json:"updated_findings"`
	RequiresReview       int              `json:"requires_review"`
	AdminRequired        int              `json:"-"`
	AutoResolved         int64            `json:"auto_resolved"`
	AutoFixed            int              `json:"auto_fixed"`
	ApplySkipped         int              `json:"apply_skipped,omitempty"`
	WithheldChanges      int              `json:"withheld_changes,omitempty"`
	ApplyErrors          []string         `json:"apply_errors,omitempty"`
}

// RunSummary is the persisted summary jsonb of a run.
type RunSummary struct {
	Mode      Mode                       `json:"mode"`
	Providers map[string]*ProviderReport `json:"providers"`
	Totals    SummaryTotals              `json:"totals"`
}

// SummaryTotals aggregates across providers.
type SummaryTotals struct {
	Findings       int   `json:"findings"`
	RequiresReview int   `json:"requires_review"`
	AdminRequired  int   `json:"-"`
	AutoResolved   int64 `json:"auto_resolved"`
	AutoFixed      int   `json:"auto_fixed"`
}

// RunResult is what a run returns to its caller (CLI / admin API).
type RunResult struct {
	RunID          uuid.UUID        `json:"run_id"`
	Mode           Mode             `json:"mode"`
	Status         string           `json:"status"`
	Summary        *RunSummary      `json:"summary"`
	Findings       []FindingRecord  `json:"findings"`
	PlannedChanges []MutationRecord `json:"planned_changes,omitempty"`
	AppliedChanges []MutationRecord `json:"applied_changes,omitempty"`
}

// MutationRecord is a row-level local change planned or applied during a
// provider pull. It is derived from the reconcile apply action, not persisted.
type MutationRecord struct {
	Phase        string         `json:"phase"`
	Provider     Provider       `json:"provider"`
	FindingType  FindingType    `json:"finding_type,omitempty"`
	SubjectKey   string         `json:"subject_key,omitempty"`
	Table        string         `json:"table"`
	Operation    string         `json:"operation"`
	RowID        string         `json:"row_id,omitempty"`
	ExternalID   string         `json:"external_id,omitempty"`
	RowsAffected int            `json:"rows_affected,omitempty"`
	Evidence     map[string]any `json:"evidence,omitempty"`
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC() //openrails:clock default when no clock is supplied
}

func (e *Engine) actor() string {
	if e.Actor != "" {
		return e.Actor
	}
	return "converge-enforce"
}

func (e *Engine) rosterBreaker() RosterBreaker {
	return RosterBreaker{MinLocal: e.CircuitBreakerMinLocal, Ratio: e.CircuitBreakerRatio}
}

// Run executes one reconcile run: fetch + diff (+ apply in enforce mode) for
// every requested provider, persisting findings.
func (e *Engine) Run(ctx context.Context, params RunParams) (*RunResult, error) {
	if params.Mode != ModeAdvisory && params.Mode != ModeEnforce {
		return nil, fmt.Errorf("reconcile: invalid mode %q", params.Mode)
	}
	if params.Mode == ModeEnforce && e.Writer == nil {
		return nil, fmt.Errorf("reconcile: enforce mode requires a local writer")
	}
	e.syncDBClocks()

	providers := params.Providers
	if len(providers) == 0 {
		for p := range e.Fetchers {
			providers = append(providers, p)
		}
		sort.Slice(providers, func(i, j int) bool { return providers[i] < providers[j] })
	}
	for _, p := range providers {
		if _, ok := e.Fetchers[p]; !ok {
			return nil, fmt.Errorf("reconcile: no fetcher wired for provider %q", p)
		}
	}

	if _, err := merchant.Require(ctx); err != nil {
		return nil, fmt.Errorf("reconcile: %w", err)
	}
	// The run id correlates the pass's findings: a finding it did not see
	// again is resolved as vanished.
	runID := uuid.Must(uuid.NewV7())
	summary := &RunSummary{Mode: params.Mode, Providers: map[string]*ProviderReport{}}
	result := &RunResult{RunID: runID, Mode: params.Mode, Summary: summary}
	var providerErrs []error

	for _, p := range providers {
		rep, records, planned, applied, perr := e.runProvider(ctx, runID, p, params)
		summary.Providers[string(p)] = rep
		result.Findings = append(result.Findings, records...)
		result.PlannedChanges = append(result.PlannedChanges, planned...)
		result.AppliedChanges = append(result.AppliedChanges, applied...)
		if perr != nil {
			rep.Error = perr.Error()
			providerErrs = append(providerErrs, fmt.Errorf("%s: %w", p, perr))
			// Returned to the caller, which logs it.
			e.Log.DebugContext(ctx, "reconcile: provider run failed", logx.Err(perr), "provider", p)
		}
		summary.Totals.Findings += rep.NewFindings + rep.UpdatedFindings
		summary.Totals.RequiresReview += rep.RequiresReview
		summary.Totals.AdminRequired += rep.AdminRequired
		summary.Totals.AutoResolved += rep.AutoResolved
		summary.Totals.AutoFixed += rep.AutoFixed
	}

	result.Status = "completed"
	if len(providerErrs) > 0 {
		result.Status = "failed"
		return result, fmt.Errorf("reconcile run %s finished with provider errors: %w", runID, errors.Join(providerErrs...))
	}
	return result, nil
}

// respell takes the snapshot's spelling of the provider ids the loaded rows
// name by identity (rails.SubscriptionKey): always in the loaded state, so the
// diff matches them, and in the database when write is set.
func (e *Engine) respell(ctx context.Context, binding PSPBinding, snap *RemoteSnapshot, local *LocalState, write bool) error {
	byKey := make(map[string]int, len(local.Subscriptions))
	for i := range local.Subscriptions {
		if s := &local.Subscriptions[i]; s.RailSubscriptionID != "" {
			byKey[rails.SubscriptionKey(s.Rail, s.RailSubscriptionID)] = i
		}
	}
	seen := map[string]bool{}
	var refs []string
	take := func(ref string) {
		if ref == "" || seen[ref] {
			return
		}
		seen[ref] = true
		i, ok := byKey[rails.SubscriptionKey(binding.Rail, ref)]
		if !ok || local.Subscriptions[i].RailSubscriptionID == ref {
			return
		}
		local.Subscriptions[i].RailSubscriptionID = ref
		refs = append(refs, ref)
	}
	for i := range snap.Subscriptions {
		take(snap.Subscriptions[i].RailSubscriptionID)
	}
	for i := range snap.Transactions {
		take(snap.Transactions[i].SubscriptionID)
	}
	if len(refs) == 0 || !write {
		return nil
	}
	n, err := e.Writer.RespellSubscriptions(ctx, binding.ID, refs)
	if err != nil {
		return err
	}
	e.Log.InfoContext(ctx, "reconcile: provider subscription ids took the provider's spelling", "respelled", n)
	return nil
}

func (e *Engine) syncDBClocks() {
	if e.Store != nil {
		e.Store.Now = e.now
	}
	if e.Writer != nil {
		e.Writer.Now = e.now
	}
}

// evidenceFloor reads the running merchant's staleness floor off the run's own
// merchant-scoped context, so the pull path cannot be run without it.
func (e *Engine) evidenceFloor(ctx context.Context) time.Time {
	if e.Policy == nil {
		return time.Time{}
	}
	mid, ok := merchant.FromContext(ctx)
	if !ok {
		return time.Time{}
	}
	return e.Policy.EvidenceFloor(ctx, mid.UUID())
}

// DisputeByIDReader reads a single provider dispute (or early fraud warning)
// by its provider_ref. found is false only when the provider explicitly reports
// the record is missing (such as Stripe 404 resource_missing).
type DisputeByIDReader interface {
	ReadDisputeByID(ctx context.Context, kind billing.DisputeKind, providerRef string) (raw json.RawMessage, found bool, err error)
}

// DisputePullPolicy distinguishes case observations from permitted local effects.
type DisputePullPolicy struct {
	BookMovements bool
	RestoreAccess bool
}

// DisputeRecorder records the dispute cases a pull read on psp and verifies
// dirty (unverified) disputes against the PSP.
type DisputeRecorder interface {
	RecordPulledDisputes(ctx context.Context, psp uuid.UUID, provider Provider, cases []json.RawMessage, policy DisputePullPolicy) error
	VerifyUnverifiedDisputes(ctx context.Context, psp uuid.UUID, provider Provider, reader DisputeByIDReader, snap *RemoteSnapshot, policy DisputePullPolicy) error
}

// ReconcileStage is one discrete phase in a provider reconciliation run.
type ReconcileStage struct {
	Name string
	Run  func(ctx context.Context, st *providerRunState) error
}

type providerRunState struct {
	runID           uuid.UUID
	provider        Provider
	params          RunParams
	fetcher         RailFetcher
	unwrapped       RailFetcher
	traits          ProviderTraits
	binding         PSPBinding
	write           bool
	mirrorDB        *db.DB
	passStartedAt   time.Time
	now             time.Time
	rep             *ProviderReport
	local           *LocalState
	localLive       int
	snap            *RemoteSnapshot
	localPayments   []LocalPayment
	recoveryErrors  map[string]error
	findings        []Finding
	deferredCharges map[string]bool
	records         []FindingRecord
	planned         []MutationRecord
	appliedChanges  []MutationRecord
	toApply         []*Finding
}

func (e *Engine) persistRunFinding(ctx context.Context, st *providerRunState, f *Finding) error {
	rec, err := e.Store.UpsertFinding(ctx, st.runID, *f)
	if err != nil {
		return fmt.Errorf("persist finding %s/%s: %w", f.Type, f.SubjectKey, err)
	}
	st.records = append(st.records, rec)
	if rec.New() {
		st.rep.NewFindings++
	} else {
		st.rep.UpdatedFindings++
	}
	if rec.Status == FindingStatusAdminRequired {
		st.rep.RequiresReview++
		st.rep.AdminRequired++
	}
	return nil
}

// runProvider fetches, diffs, persists, applies (enforce), and auto-resolves
// for one provider via an ordered []ReconcileStage pipeline. A returned error
// means the provider's reconciliation did not complete and NOTHING was
// persisted or fixed for it.
func (e *Engine) runProvider(ctx context.Context, runID uuid.UUID, provider Provider, params RunParams) (*ProviderReport, []FindingRecord, []MutationRecord, []MutationRecord, error) {
	fetcher := e.Fetchers[provider]
	st := &providerRunState{
		runID:     runID,
		provider:  provider,
		params:    params,
		fetcher:   fetcher,
		unwrapped: UnwrapFetcher(fetcher),
		traits:    TraitsFor(provider),
		rep: &ProviderReport{
			Provider:           provider,
			FindingsByType:     map[string]int{},
			FindingsBySeverity: map[string]int{},
		},
	}
	if e.Writer != nil && e.Writer.DB != nil {
		st.mirrorDB = e.Writer.DB
	} else if e.Local != nil && e.Local.DB != nil {
		st.mirrorDB = e.Local.DB
	}
	stages := []ReconcileStage{
		{Name: "load_and_fetch", Run: e.stageLoadAndFetch},
		{Name: "respell_and_guard", Run: e.stageRespellAndGuard},
		{Name: "mirror_and_accept", Run: e.stageMirrorAndAccept},
		{Name: "load_and_recover_payments", Run: e.stageLoadAndRecoverPayments},
		{Name: "diff_and_confirm", Run: e.stageDiffAndConfirm},
		{Name: "classify_and_persist", Run: e.stageClassifyAndPersist},
		{Name: "enforce_applies", Run: e.stageEnforceApplies},
		{Name: "disputes", Run: e.stageDisputes},
		{Name: "auto_resolve", Run: e.stageAutoResolve},
		{Name: "snapshot_history", Run: e.stageSnapshotHistory},
	}
	for _, stage := range stages {
		if err := stage.Run(ctx, st); err != nil {
			return st.rep, st.records, st.planned, st.appliedChanges, err
		}
	}
	return st.rep, st.records, st.planned, st.appliedChanges, nil
}

func (e *Engine) stageLoadAndFetch(ctx context.Context, st *providerRunState) error {
	binding, ok := st.params.PSPs[st.provider]
	if !ok || binding.ID == uuid.Nil {
		return fmt.Errorf("no PSP binding for provider %s: a pull must name the PSP its credentials armed from", st.provider)
	}
	st.binding = binding
	st.rep.PspID = binding.ID.String()
	// Local rows load BEFORE the fetch: a row created while the roster was
	// being read is absent from it without being gone at the provider.
	local, err := e.Local.Load(ctx, st.provider, binding.ID)
	if err != nil {
		return fmt.Errorf("load local state: %w", err)
	}
	st.local = local
	st.rep.LocalSubscriptions = len(local.Subscriptions)
	st.passStartedAt = e.now()
	snap, err := st.fetcher.Fetch(ctx, FetchParams{
		Since:            st.params.Since,
		Until:            st.params.Until,
		ObservedAt:       st.passStartedAt,
		PspID:            binding.ID.String(),
		Rail:             binding.Rail,
		AccountID:        binding.AccountID,
		Reversals:        st.params.Reversals,
		Scope:            st.params.Scope,
		TransactionsOnly: st.params.TransactionsOnly,
		Chain:            st.params.Chain,
	})
	if err != nil {
		return fmt.Errorf("fetch: %w", err)
	}
	snap.PspID = binding.ID.String()
	if st.params.Reversals {
		narrowToReversals(snap)
	}
	if cov, ok := st.params.PSPCoverage[st.provider]; ok && !cov.Complete() && snap.Coverage.SubscriptionsExhaustive {
		snap.Coverage.SubscriptionsExhaustive = false
		e.Log.WarnContext(ctx, "reconcile: rail is covered by only some of its active PSPs; the roster is NOT an absence proof", "provider", st.provider, "active_psps", cov.Declared, "pulled_psps", cov.Pulled)
	}
	st.snap = snap
	st.rep.Coverage = snap.Coverage
	st.rep.RemoteSubscriptions = len(snap.Subscriptions)
	st.rep.RemoteTransactions = len(snap.Transactions)
	st.rep.RemotePaymentMethods = len(snap.PaymentMethods)
	return nil
}

func (e *Engine) stageRespellAndGuard(ctx context.Context, st *providerRunState) error {
	st.write = st.params.Mode == ModeEnforce && e.Writer != nil && st.params.Mutations.allowsInsert()
	if err := e.respell(ctx, st.binding, st.snap, st.local, st.write); err != nil {
		return fmt.Errorf("respell provider subscription ids: %w", err)
	}
	for i := range st.local.Subscriptions {
		s := &st.local.Subscriptions[i]
		if s.RailSubscriptionID != "" && s.IsLive() {
			st.localLive++
		}
	}
	if _, ok := st.unwrapped.(CallbackRebillConfirmer); st.traits.UnsignedCallbacks && !st.params.Reversals && !ok {
		return fmt.Errorf("%s fetcher cannot confirm the rebills its unsigned callbacks reported", st.provider)
	}
	if (st.params.Mutations == nil || st.params.Mutations.Overwrite) && st.traits.AbsenceMeansCanceled && st.snap.Capabilities.Subscriptions && st.snap.Coverage.SubscriptionsExhaustive {
		tripped, reason := e.rosterBreaker().Implausible(st.provider, len(st.snap.Subscriptions), st.localLive)
		logx.EmitMetric(ctx, e.Log, logx.MetricRosterRatio, []any{"provider", string(st.provider), "remote_live", len(st.snap.Subscriptions), "local_live", st.localLive, "ratio", ratioOf(len(st.snap.Subscriptions), st.localLive), "threshold", e.rosterBreaker().ratio(), "tripped", tripped})
		if tripped {
			st.rep.Aborted = true
			return errors.New(reason)
		}
	}
	return nil
}

func (e *Engine) stageMirrorAndAccept(ctx context.Context, st *providerRunState) error {
	if st.mirrorDB != nil && !st.params.Reversals && st.snap.Capabilities.Subscriptions {
		if mid, ok := merchant.FromContext(ctx); ok {
			src := ObservationSourceRoster
			if st.params.TransactionsOnly {
				src = ObservationSourceHistory
			}
			if _, tripped, mErr := MirrorProviderSnapshot(ctx, st.mirrorDB, mid.UUID(), st.binding.ID, st.snap, st.passStartedAt, src, st.localLive, e.rosterBreaker()); mErr != nil {
				e.Log.WarnContext(ctx, "reconcile: mirroring provider schedules failed; the next pass refreshes them", logx.Err(mErr), "provider", st.provider, "psp_id", st.binding.ID)
				st.rep.ApplyErrors = append(st.rep.ApplyErrors, fmt.Sprintf("mirror provider schedules: %v", mErr))
			} else if tripped {
				e.Log.WarnContext(ctx, "reconcile: provider schedule absence sweep skipped by roster breaker", "provider", st.provider, "psp_id", st.binding.ID, "local_live", st.localLive)
			}
		}
	}
	if st.params.Mode == ModeEnforce && st.params.Mutations.allowsInsert() && st.snap.Capabilities.Subscriptions {
		reader, _ := st.unwrapped.(TransactionByIDReader)
		exhaustive := st.snap.Coverage.SubscriptionsExhaustive && st.traits.AbsenceMeansCanceled
		res, err := e.Writer.AcceptProviderSchedules(ctx, st.binding.ID, st.snap, exhaustive, reader)
		if err != nil {
			e.Log.WarnContext(ctx, "reconcile: accepting provider schedules failed; their findings stay open", logx.Err(err), "provider", st.provider)
			st.rep.ApplyErrors = append(st.rep.ApplyErrors, fmt.Sprintf("accept provider schedules: %v", err))
		}
		if res.Accepted+res.Unresolved > 0 {
			e.Log.InfoContext(ctx, "reconcile: imported schedules evaluated against the provider's recurring records", "provider", st.provider, "accepted", res.Accepted, "unresolved", res.Unresolved, "receipts_placed", res.Replayed)
		}
	}
	return nil
}

func (e *Engine) stageLoadAndRecoverPayments(ctx context.Context, st *providerRunState) error {
	txnIDs := collectTxnLookupIDs(st.snap)
	localPayments, err := e.Local.PaymentsByTransactionIDs(ctx, st.provider, st.binding.ID, txnIDs)
	if err != nil {
		return fmt.Errorf("load local payments: %w", err)
	}
	st.localPayments = localPayments
	st.recoveryErrors = map[string]error{}
	recoverer, hasRecoverer := st.unwrapped.(UsagePaymentRecoverer)
	if !hasRecoverer || !st.traits.RecoversUsagePayments || st.params.Mode != ModeEnforce || !st.params.Mutations.allowsInsert() || e.RecoverUsagePayment == nil || st.params.Reversals {
		return nil
	}
	known := make(map[string]bool, len(localPayments))
	for _, payment := range localPayments {
		known[payment.TransactionID] = true
	}
	recovered := false
	for _, transaction := range st.snap.Transactions {
		if known[transaction.TransactionID] || !recoverer.IsUsageInvoiceReceipt(transaction) {
			continue
		}
		if err := e.RecoverUsagePayment(ctx, st.binding.ID, transaction.TransactionID); err != nil {
			st.recoveryErrors[transaction.TransactionID] = err
		} else {
			recovered = true
		}
	}
	if recovered {
		reloaded, err := e.Local.PaymentsByTransactionIDs(ctx, st.provider, st.binding.ID, txnIDs)
		if err != nil {
			return fmt.Errorf("reload recovered invoice payments: %w", err)
		}
		st.localPayments = reloaded
	}
	return nil
}

func (e *Engine) stageDiffAndConfirm(ctx context.Context, st *providerRunState) error {
	st.now = e.now()
	var dunning collection.Policy
	if e.Local != nil {
		dunning = merchantDunningPolicy(ctx, e.Local.DB)
	}
	var resolveAliases func(*RemoteSnapshot, map[string]*LocalPayment) map[string]bool
	if r, ok := st.unwrapped.(PaymentAliasResolver); ok {
		resolveAliases = r.ResolvePaymentAliases
	}
	var diffRefund func(*RemoteTransaction, map[string]*LocalPayment, time.Time) (Finding, bool)
	if r, ok := st.unwrapped.(RefundDiffer); ok {
		diffRefund = r.DiffRefund
	}
	findings := diffProvider(st.provider, st.snap, st.local, st.localPayments, st.now, diffOptions{
		Materialize:           st.params.Mode == ModeEnforce && st.params.Mutations.allowsInsert(),
		EvidenceFloor:         e.evidenceFloor(ctx),
		Dunning:               dunning,
		ResolvePaymentAliases: resolveAliases,
		DiffRefund:            diffRefund,
	})
	for i := range findings {
		finding := &findings[i]
		if err := st.recoveryErrors[finding.SubjectKey]; err != nil && finding.Type == FindingChargeMissingLocal {
			finding.Apply = nil
			finding.Status, finding.RequiresAdmin = FindingStatusRequiresReview, true
			finding.RecommendedAction = "invoice receipt remains unresolved: " + err.Error()
		}
	}
	findings, st.deferredCharges = e.deferOperationCharges(ctx, st.provider, st.binding.ID, st.fetcher, st.snap, findings)
	e.wakeObservedUnknownOperations(ctx, st.provider, st.binding.ID, st.snap, st.now)
	findings = confirmPaymentMethodFindings(ctx, e.Log, st.provider, st.fetcher, st.local, findings)
	var mirrorMerchant uuid.UUID
	if mid, ok := merchant.FromContext(ctx); ok {
		mirrorMerchant = mid.UUID()
	}
	findings = confirmRosterAbsencesMirror(ctx, e.Log, st.mirrorDB, mirrorMerchant, st.binding.ID, st.provider, st.fetcher, findings, st.now)
	bindApplyActions(findings, st.binding.ID)
	findings = e.classifyProvenance(ctx, st.binding.ID, st.snap, findings)
	if confirmer, ok := st.unwrapped.(CallbackRebillConfirmer); ok && !st.params.Reversals {
		unconfirmed, err := confirmer.ConfirmCallbackRebills(ctx, e.Local.DB, e.Store, st.binding.ID, st.snap, st.params.Until, st.now)
		if err != nil {
			return fmt.Errorf("confirm callback rebills: %w", err)
		}
		findings = append(findings, unconfirmed...)
	}
	st.findings = findings
	return nil
}

func (e *Engine) stageClassifyAndPersist(ctx context.Context, st *providerRunState) error {
	st.records = make([]FindingRecord, 0, len(st.findings))
	for i := range st.findings {
		f := &st.findings[i]
		f.PSPID = st.binding.ID
		st.rep.FindingsByType[string(f.Type)]++
		st.rep.FindingsBySeverity[string(f.Severity)]++
		correction := f.Apply != nil && f.Status == FindingStatusReconcileRequired
		if f.Apply != nil {
			st.planned = append(st.planned, mutationRecordsForFinding(st.provider, f, nil, "planned")...)
		}
		switch {
		case correction && !st.params.Mutations.allows(f):
			st.rep.WithheldChanges++
		case correction && st.params.Mode == ModeEnforce:
			st.toApply = append(st.toApply, f)
			continue
		}
		if err := e.persistRunFinding(ctx, st, f); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) stageEnforceApplies(ctx context.Context, st *providerRunState) error {
	if st.params.Mode != ModeEnforce {
		return nil
	}
	destRunID, runErr := e.openDestructiveRun(ctx, st.provider, st.binding, st.snap, countStateOverwrites(st.toApply))
	if runErr != nil {
		return runErr
	}
	runAffected := map[string]int{}
	if destRunID != uuid.Nil {
		st.rep.DestructiveRunID = destRunID.String()
	}
	for _, f := range st.toApply {
		evidence, didApply, err := e.applyFinding(ctx, f)
		if err != nil {
			st.rep.ApplyErrors = append(st.rep.ApplyErrors, fmt.Sprintf("%s/%s: %v", f.Type, f.SubjectKey, err))
		} else if !didApply {
			st.rep.ApplySkipped++
		}
		if err != nil || !didApply {
			if err := e.persistRunFinding(ctx, st, f); err != nil {
				return err
			}
			continue
		}
		if destRunID != uuid.Nil && f.Apply.Reproject != nil {
			runAffected["subscriptions"]++
		}
		st.appliedChanges = append(st.appliedChanges, mutationRecordsForFinding(st.provider, f, evidence, "applied")...)
		e.Log.DebugContext(ctx, "reconcile: enforce applied local fix", "type", f.Type, "subject_key", f.SubjectKey, "provider", st.provider, "evidence", evidence)
		if err := e.Store.ResolveFinding(ctx, *f); err != nil {
			st.rep.ApplyErrors = append(st.rep.ApplyErrors, fmt.Sprintf("%s/%s: resolve: %v", f.Type, f.SubjectKey, err))
			continue
		}
		st.rep.AutoFixed++
	}
	if destRunID != uuid.Nil {
		status := "completed"
		if len(st.rep.ApplyErrors) > 0 {
			status = "failed"
		}
		if ferr := e.Runs.Finish(ctx, destRunID, status, runAffected); ferr != nil {
			e.Log.ErrorContext(ctx, "reconcile: could not close the destructive run", logx.Err(ferr), "destructive_run_id", destRunID)
		}
	}
	return nil
}

func (e *Engine) stageDisputes(ctx context.Context, st *providerRunState) error {
	disputePolicy := DisputePullPolicy{BookMovements: st.write, RestoreAccess: st.write && (st.params.Mutations == nil || st.params.Mutations.Overwrite)}
	if e.Disputes != nil && len(st.snap.Disputes) > 0 {
		if err := e.Disputes.RecordPulledDisputes(ctx, st.binding.ID, st.provider, st.snap.Disputes, disputePolicy); err != nil {
			e.Log.WarnContext(ctx, "reconcile: recording pulled disputes failed; the next pull records them", logx.Err(err), "provider", st.provider)
			st.rep.ApplyErrors = append(st.rep.ApplyErrors, fmt.Sprintf("record pulled disputes: %v", err))
		}
	}
	if e.Disputes != nil && st.params.Mode != ModeAdvisory {
		reader, _ := st.unwrapped.(DisputeByIDReader)
		if err := e.Disputes.VerifyUnverifiedDisputes(ctx, st.binding.ID, st.provider, reader, st.snap, disputePolicy); err != nil {
			e.Log.WarnContext(ctx, "reconcile: verifying unverified disputes failed; the next pull retries them", logx.Err(err), "provider", st.provider)
			st.rep.ApplyErrors = append(st.rep.ApplyErrors, fmt.Sprintf("verify unverified disputes: %v", err))
		}
	}
	return nil
}

func (e *Engine) stageAutoResolve(ctx context.Context, st *providerRunState) error {
	var resolvable []FindingType
	if st.snap.Capabilities.Vault {
		resolvable = []FindingType{FindingPaymentMethodMismatch}
	}
	if st.snap.Coverage.SubscriptionsExhaustive {
		resolvable = stateRosterFindingTypes
	}
	if len(resolvable) > 0 {
		resolved, err := e.Store.AutoResolveVanished(ctx, st.binding.ID, st.runID, resolvable)
		if err != nil {
			return fmt.Errorf("auto-resolve vanished findings: %w", err)
		}
		st.rep.AutoResolved = resolved
	}
	observedTransactions := make(map[string]bool, len(st.snap.Transactions))
	observedInvoices := map[string]bool{}
	for _, transaction := range st.snap.Transactions {
		observedTransactions[transaction.TransactionID] = true
		if transaction.Type == TransactionTypeSettlement && transaction.ProviderBill != nil && transaction.TransactionID != "" {
			observedInvoices[transaction.TransactionID] = true
		}
	}
	actionable, err := e.Store.ListActionablePullFindings(ctx, st.binding.ID)
	if err != nil {
		return fmt.Errorf("list actionable findings: %w", err)
	}
	for _, rec := range actionable {
		if rec.LastSeenRun != nil && *rec.LastSeenRun == st.runID {
			continue
		}
		if !shouldAutoResolveActionable(rec, st.params.Reversals, observedTransactions, observedInvoices, st.deferredCharges) {
			continue
		}
		if err := e.Store.MarkFindingVanished(ctx, rec.ID); err != nil {
			if rec.Type == FindingType(FindingBillUnresolved) {
				return fmt.Errorf("auto-resolve bill finding %s: %w", rec.ID, err)
			}
			return fmt.Errorf("auto-resolve windowed finding %s: %w", rec.ID, err)
		}
		st.rep.AutoResolved++
	}
	return nil
}

func shouldAutoResolveActionable(
	rec FindingRecord,
	reversals bool,
	observedTransactions, observedInvoices, deferredCharges map[string]bool,
) bool {
	switch rec.Type {
	case FindingRefundUnrecorded, FindingChargebackActiveSub, FindingReversalUnlinked:
		return observedTransactions[rec.CauseKey]
	case FindingChargeMissingLocal:
		return !reversals && observedTransactions[rec.CauseKey] && !deferredCharges[rec.CauseKey]
	case FindingType(FindingBillUnresolved):
		if reversals {
			return false
		}
		invID, ok := strings.CutPrefix(rec.CauseKey, "invoice:")
		return ok && observedInvoices[invID]
	default:
		return false
	}
}

func (e *Engine) stageSnapshotHistory(ctx context.Context, st *providerRunState) error {
	applier, ok := st.unwrapped.(SnapshotHistoryApplier)
	if !ok || st.params.Mode != ModeEnforce || !st.params.Mutations.allowsInsert() || st.params.Reversals || e.Local == nil {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	if err := applier.ApplySnapshotHistory(ctx, e.Local.DB, mid.UUID(), st.binding.ID, st.snap, st.now); err != nil {
		return fmt.Errorf("recover from snapshot rows: %w", err)
	}
	return nil
}

// narrowToReversals makes a snapshot a reversals-lane read whatever its
// fetcher returned: refunds, voids and disputes, with the sales they name kept
// only as context for the alias check, no roster or vault, and no coverage
// claim.
func narrowToReversals(snap *RemoteSnapshot) {
	named := map[string]bool{}
	for _, t := range snap.Transactions {
		if t.isReversal() {
			named[decodeBreadcrumbs(t.Raw).Charge] = true
			named[t.OriginalTransactionID] = true
		}
	}
	delete(named, "")
	var kept []RemoteTransaction
	for _, t := range snap.Transactions {
		if t.isReversal() || (t.Type == TransactionTypeSale && named[t.TransactionID]) {
			kept = append(kept, t)
		}
	}
	snap.Transactions, snap.ReversalsOnly = kept, true
	snap.Subscriptions, snap.PaymentMethods, snap.UnreadableBills = nil, nil, nil
	snap.Capabilities.Subscriptions, snap.Capabilities.Vault = false, false
	snap.Coverage = SnapshotCoverage{}
}

// countStateOverwrites is how many of this pass's applies would OVERWRITE
// existing subscription state — the decider transitions. The other apply kinds
// (backfill a payment, record a refund, adopt a vault entry, materialize a
// missing subscription) are additive inserts: they destroy nothing, so they
// do not by themselves make a pass destructive.
func countStateOverwrites(findings []*Finding) int {
	n := 0
	for _, f := range findings {
		if f.Apply != nil && f.Apply.Reproject != nil {
			n++
		}
	}
	return n
}

// openDestructiveRun opens the run for a converge-enforce pass about to
// overwrite subscription state, or returns uuid.Nil when it overwrites
// nothing. It is the no-bypass gate: an enforce pass with state transitions
// requires its maintenance recorder.
func (e *Engine) openDestructiveRun(ctx context.Context, provider Provider, binding PSPBinding, snap *RemoteSnapshot, plannedOverwrites int) (uuid.UUID, error) {
	if plannedOverwrites == 0 {
		return uuid.Nil, nil
	}
	if e.Runs == nil {
		return uuid.Nil, fmt.Errorf("reconcile: enforce mode with %d subscription state transitions requires a maintenance run recorder", plannedOverwrites)
	}
	var pspID *uuid.UUID
	note := fmt.Sprintf("converge-enforce pull %s", provider)
	if binding.ID != uuid.Nil {
		id := binding.ID
		pspID = &id
		note = fmt.Sprintf("converge-enforce pull %s account %s", provider, binding.AccountID)
	}
	var coverage any
	if snap != nil {
		coverage = snap.Coverage
	}
	return e.Runs.Open(ctx, OpenDestructiveRunParams{
		PspID: pspID, Kind: DestructiveRunKindApproval, Actor: e.actor(),
		Coverage: coverage, ExpectedRows: plannedOverwrites, Note: note,
	})
}

// bindApplyActions stamps the pull's PSP onto every local write the pass will
// perform. runProvider refuses a section without a PSP, so no mirror row the
// pull path creates is unattributed.
func bindApplyActions(findings []Finding, psp uuid.UUID) {
	pspID := &psp
	for i := range findings {
		a := findings[i].Apply
		if a == nil {
			continue
		}
		if a.BackfillPayment != nil {
			a.BackfillPayment.PspID = pspID
		}
		if a.RecordRefund != nil {
			a.RecordRefund.PspID = pspID
		}
		if a.Materialize != nil {
			a.Materialize.PspID = psp
			if a.Materialize.Backfill != nil {
				a.Materialize.Backfill.PspID = pspID
			}
		}
	}
}

// applyFinding executes one finding's local-write instruction. Returns the
// resolution evidence, whether anything changed (false = the local state was
// already converged or the write was skipped), and the first hard error.
func (e *Engine) applyFinding(ctx context.Context, f *Finding) (map[string]any, bool, error) {
	a := f.Apply
	now := e.now()
	evidence := map[string]any{"applied_at": now.Format(time.RFC3339)}
	switch {
	case a.Reproject != nil:
		// Subscription state transitions route through ReprojectAndSync.
		if e.Lifecycle == nil {
			return nil, false, fmt.Errorf("no lifecycle service wired (enforce with subscription transitions requires Engine.Lifecycle)")
		}
		e.Lifecycle.SetClock(clockwork.NewFakeClockAt(now))
		opts := subscriptions.ReprojectOptions{
			CheckAccess: true,
		}
		if a.Reproject.ProviderReadAt != nil && !a.Reproject.ProviderReadAt.IsZero() {
			opts.ProviderRead = &subscriptionderive.ProviderReadPayload{ReadAt: a.Reproject.ProviderReadAt.UTC()}
			opts.IgnorePSPStale = true
		}
		out, err := e.Lifecycle.ReprojectAndSync(ctx, nil, a.Reproject.SubscriptionID, now, opts)
		if err != nil {
			return nil, false, err
		}
		evidence["transition"] = string(out.Derived.Status)
		if a.Reproject.Reason != "" {
			evidence["transition_reason"] = a.Reproject.Reason
		}
		return evidence, out.Changed, nil

	case a.BackfillPayment != nil:
		changed, err := e.Writer.BackfillPayment(ctx, *a.BackfillPayment)
		if err != nil {
			return nil, false, err
		}
		evidence["payment_backfilled"] = changed
		if a.BackfillPayment.Grant != nil {
			evidence["access_granted_for"] = a.BackfillPayment.Grant.ProductID.String()
		}
		return evidence, changed, nil

	case a.RecordRefund != nil:
		changed, err := e.Writer.RecordRefund(ctx, *a.RecordRefund)
		if err != nil {
			return nil, false, err
		}
		evidence["refund_recorded"] = changed
		return evidence, changed, nil

	case a.AdoptPaymentMethod != nil:
		changed, err := e.Writer.AdoptPaymentMethod(ctx, *a.AdoptPaymentMethod)
		if err != nil {
			return nil, false, err
		}
		evidence["vault_adopted"] = changed
		return evidence, changed, nil

	case a.Materialize != nil:
		res, err := e.Writer.MaterializeSubscription(ctx, *a.Materialize)
		if err != nil {
			return nil, false, err
		}
		if !res.Created {
			return nil, false, nil // already materialized: skipped, re-diffed next run
		}
		evidence["materialized_subscription_id"] = res.SubscriptionID.String()
		evidence["identity_via"] = a.Materialize.IdentityVia
		evidence["price_id"] = a.Materialize.PriceID.String()
		evidence["status"] = a.Materialize.Status
		evidence["access_granted"] = res.AccessGranted
		evidence["payment_backfilled"] = res.PaymentBackfilled
		if a.Materialize.Backfill != nil {
			evidence["backfill_transaction_id"] = a.Materialize.Backfill.TransactionID
		}
		return evidence, true, nil
	}
	return nil, false, fmt.Errorf("finding %s/%s has an empty apply action", f.Type, f.SubjectKey)
}

// collectTxnLookupIDs gathers every transaction identity the diff needs to
// look up locally: the snapshot's own transaction ids plus the original
// charge ids that refunds/disputes reference (Stripe re_/dp_ objects carry
// the ch_ id in "charge").
func collectTxnLookupIDs(snap *RemoteSnapshot) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(id string) {
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	for i := range snap.Transactions {
		t := &snap.Transactions[i]
		add(t.TransactionID)
		add(t.OriginalTransactionID)
		bc := decodeBreadcrumbs(t.Raw)
		add(bc.Charge)
		add(bc.PaymentIntent)
	}
	return out
}
