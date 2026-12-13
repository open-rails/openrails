package converge

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// The Convergence Engine is the single idempotent driver of the internal
// DERIVE / CON / NOTIFY planes and the merchant's health incidents (its
// records' problems; rates and silences are internal/signals' rules). A
// customer's job runs it after each mutation that changed the customer
// (jobargs.QueueCustomerConverge, in that mutation's transaction); a provider pull runs
// it merchant-wide, and the hourly health pass runs Health for merchants with
// activity. A converged scope emits nothing and every repair is a no-op, so
// re-running changes nothing.

// Kind is one problem a pass reports: the incident type it raises and its
// subject there, a prefix when each finding adds its Detail. Name names it
// to failpoints. A kind with no type is a repair only, never an incident.
type Kind struct {
	Name    string
	Type    string
	Subject string
}

// pattern matches the kind's incidents' items in ListClearedItems: its type,
// then its subject as a prefix.
func (k Kind) pattern() string {
	escape := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return escape.Replace(k.Type) + findingKeySep + escape.Replace(k.Subject) + "%"
}

// The kinds the passes report.
var (
	KindAccessMissing             = Kind{"grant.missing", incidents.AccessMissing, ""}
	KindGrantExcess               = Kind{"grant.excess", incidents.AccessUnjustified, "excess"}
	KindSourceGone                = Kind{"source_reference", incidents.AccessUnjustified, "source_gone"}
	KindDuplicateOwner            = Kind{"duplicate.ownership", incidents.DriftDuplicateBilling, "ownership"}
	KindDuplicateCharge           = Kind{"duplicate.provider_charge", incidents.DriftDuplicateBilling, "charge"}
	KindDuplicateSub              = Kind{"subscription.duplicate", incidents.DriftDuplicateBilling, "subscription"}
	KindStillBillingDuplicate     = Kind{"subscription.still_billing_canceled", incidents.DriftDuplicateBilling, "still_billing_canceled"}
	KindStillBillingCanceled      = Kind{"still_billing_canceled.solo", incidents.DriftStillBillingCanceled, "still_billing_canceled"}
	KindStillBillingAccessMissing = Kind{"still_billing_canceled.access_missing", incidents.AccessMissing, "still_billing_canceled"}
	KindActiveSubAccessMissing    = Kind{"active_subscription.access_missing", incidents.AccessMissing, "active_subscription"}
	KindDriftProviderEnded        = Kind{"drift.provider_ended", incidents.DriftProviderEnded, "subscription"}
	KindDriftUnlinkedSchedule     = Kind{"drift.unlinked_schedule", incidents.DriftUnlinkedSchedule, ""}
	KindDriftTermsMismatch        = Kind{"drift.terms_mismatch", incidents.DriftTermsMismatch, "terms_mismatch"}
	KindRenewalHeld               = Kind{"renewal.held", incidents.RenewalStalled, incidents.RenewalHeld}
	KindIntentStuck               = Kind{"provider_intent.stuck", incidents.OperationUnsettled, incidents.OperationStuck}
	KindIntentAbandoned           = Kind{"provider_intent.abandoned", incidents.OperationUnsettled, incidents.OperationAbandoned}
	// Repairs only.
	KindSubscriptionGrant = Kind{Name: "subscription.missing"}
	KindAccessProjection  = Kind{Name: "access.projection"}
	KindAccessEndedNotice = Kind{Name: "access_ended.missing"}
)

// Severity is a finding's urgency label, persisted verbatim to the ledger.
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityHigh     Severity = "high"
	SeverityMedium   Severity = "medium"
	SeverityLow      Severity = "low"
)

// Shape is the 1:1-to-repair-verb classification of a divergence.
type Shape string

const (
	ShapeMissing  Shape = "MISSING"  // under-representation → MATERIALIZE
	ShapeExcess   Shape = "EXCESS"   // over-representation → RETRACT (gated)
	ShapeMismatch Shape = "MISMATCH" // wrong attribute/value → ADJUST
)

// Class is the remediation class (orthogonal to plane + shape).
type Class string

const (
	ClassAuto     Class = "AUTO"     // idempotent reversible local write, applied immediately
	ClassAdmin    Class = "ADMIN"    // consequential; queued for approval
	ClassOperator Class = "OPERATOR" // no API / too sensitive (refund, dispute); surfaced
)

// Scope narrows a Converge pass to a merchant, or to one of its customers.
type Scope struct {
	Merchant billing.MerchantID
	Customer *uuid.UUID
}

// ConvergeFinding is one divergence emitted by a plane pass. Repair, when set,
// is the idempotent local write that fixes an AUTO finding; nil means
// surface-only. RecommendedAction is the operator prose for ADMIN findings;
// the machine-executable shape rides in Evidence under recommend.ActionsKey.
type ConvergeFinding struct {
	Kind Kind
	// Detail follows the kind's subject: one incident each.
	Detail     string
	Shape      Shape
	Class      Class
	Severity   Severity
	SubjectKey string // the affected record: the incident's item
	Provider   string // "self" for internal planes; a provider name for PULL
	// PSPID is the PSP the cause is on, when it is on one.
	PSPID *uuid.UUID
	// Retracts marks a repair of another shape that closes access, so the
	// destructive gate holds it as it holds every EXCESS repair.
	Retracts          bool
	Evidence          map[string]any
	RecommendedAction string                          // prose; "" = none
	Repair            func(ctx context.Context) error // AUTO repair; nil = surface only
}

// incidentSubject returns the incident subject that persist writes and
// resolveCleared matches on so they can never drift.
func (f ConvergeFinding) incidentSubject() string {
	return f.Kind.Subject + f.Detail
}

// clearKeepKey returns the ListClearedItems keep key for f:
// type + sep + subject + sep + item key.
func (f ConvergeFinding) clearKeepKey() string {
	return f.Kind.Type + findingKeySep + f.incidentSubject() + findingKeySep + f.SubjectKey
}

// Pass is one diagnostic plane. Converge runs DERIVE then CON, and the
// NOTIFY stage after their repairs, on the converged state.
type Pass interface {
	Plane() string
	Run(ctx context.Context, scope Scope) ([]ConvergeFinding, error)
	// Standing lists the kinds a Run reports in full for its scope: an open
	// item of one of them that the run no longer reports has cleared.
	Standing() []Kind
}

// scanState carries, through one Converge, the standing kinds whose scan hit
// convergeScanCap: their unreported items may lie past the cap, so they stay
// open.
type scanState struct{ truncated map[Kind]bool }

type scanStateKey struct{}

// markTruncated records that a capped scan of kinds returned n rows.
func markTruncated(ctx context.Context, n int, kinds ...Kind) {
	if n < convergeScanCap {
		return
	}
	skipStanding(ctx, kinds...)
}

// skipStanding prevents resolveCleared from closing open items of kinds for
// this run (used when a scan hit convergeScanCap or was skipped for a narrower
// scope such as customer-scoped converge).
func skipStanding(ctx context.Context, kinds ...Kind) {
	if s, ok := ctx.Value(scanStateKey{}).(*scanState); ok {
		for _, k := range kinds {
			s.truncated[k] = true
		}
	}
}

// ConvergeEngine runs the internal plane passes and raises what they find as
// incidents, applying AUTO repairs; the destructive gate holds every
// retraction.
type ConvergeEngine struct {
	DB     *db.DB
	Now    func() time.Time
	passes []Pass
	// notify is not in passes: it detects on the state the repairs just left
	// (a window DERIVE re-projected this run never emails), so it runs after
	// the remediation loop.
	notify *notifyPass
	health *healthPass
	Log    *slog.Logger
}

// NewConvergeEngine wires the engine with the DERIVE → CON passes, the
// post-repair NOTIFY stage and the health pass. It reads the caller's clock
// when one is given.
func NewConvergeEngine(database *db.DB, clocks ...clockwork.Clock) *ConvergeEngine {
	clock := timeutil.FirstClock(clocks...)
	e := &ConvergeEngine{DB: database, Now: func() time.Time { return clock.Now() }, Log: database.Log}
	e.passes = []Pass{&derivePass{e: e}, &conPass{e: e}}
	e.notify = &notifyPass{e: e, lookback: accessEndedLookback}
	e.health = &healthPass{e: e}
	return e
}

// ConvergeResult is a per-scope tally of what one Converge pass did.
type ConvergeResult struct {
	Scope             Scope
	Findings          int
	AutoFixed         int
	ReconcileRequired int
	RequiresReview    int
	AdminRequired     int
	Operator          int
	// Held counts the retractions the destructive gate refused; HeldReason is why.
	Held       int
	HeldReason string
	RunID      *uuid.UUID
}

// Converge runs DERIVE then CON for the scope, persists and remediates each
// finding, then runs NOTIFY on the converged state. Must run merchant-scoped.
// A clean scope does no writes besides closing what cleared.
func (e *ConvergeEngine) Converge(ctx context.Context, scope Scope) (ConvergeResult, error) {
	standing := e.notify.Standing()
	for _, p := range e.passes {
		standing = append(standing, p.Standing()...)
	}
	return e.run(ctx, scope, func(ctx context.Context) ([]ConvergeFinding, error) {
		var collected []ConvergeFinding
		for _, p := range e.passes {
			fs, err := p.Run(ctx, scope)
			if err != nil {
				return nil, fmt.Errorf("converge %s pass: %w", p.Plane(), err)
			}
			collected = append(collected, fs...)
		}
		return collected, nil
	}, e.notify, standing)
}

// Health evaluates the merchant's health incidents (held renewals, stuck and
// abandoned provider operations) and sends access-ended notices or finds
// missing ones.
func (e *ConvergeEngine) Health(ctx context.Context, merchantID billing.MerchantID) (ConvergeResult, error) {
	scope := Scope{Merchant: merchantID}
	return e.run(ctx, scope, func(ctx context.Context) ([]ConvergeFinding, error) {
		return e.health.Run(ctx, scope)
	}, &notifyPass{e: e, lookback: accessLapseLookback}, e.health.Standing())
}

// ObserveStillBilling runs the provider-vs-local drift detectors and the
// read-only duplicate-subscription scan for the merchant (duplicate active
// subscriptions, still-billing canceled schedules, provider-ended/paused/absent
// schedules, unlinked provider schedules, terms mismatches, and active
// subscriptions backed by an active provider schedule with zero live access),
// persisting new findings and closing those that cleared. Safe under
// writes = readonly: performs zero subscription mutations, access revocations,
// customer notices, or provider writes when readonly.
func (e *ConvergeEngine) ObserveStillBilling(ctx context.Context, merchantID billing.MerchantID) (ConvergeResult, error) {
	scope := Scope{Merchant: merchantID}
	cp := &conPass{e: e}
	return e.run(ctx, scope, func(ctx context.Context) ([]ConvergeFinding, error) {
		now := e.Now()
		dups, err := cp.duplicateSubFindings(ctx, scope, now)
		if err != nil {
			return nil, err
		}
		drift, err := cp.driftFindings(ctx, scope, now)
		if err != nil {
			return nil, err
		}
		return append(dups, drift...), nil
	}, nil, []Kind{
		KindDuplicateSub,
		KindStillBillingDuplicate,
		KindStillBillingCanceled,
		KindStillBillingAccessMissing,
		KindActiveSubAccessMissing,
		KindDriftProviderEnded,
		KindDriftUnlinkedSchedule,
		KindDriftTermsMismatch,
	})
}

// ObserveDuplicateSubscriptions runs only the read-only duplicate-subscription
// scan for the merchant, raising and clearing drift.duplicate_billing
// (subscription) incidents with zero PSP, subscription, access, or notice writes.
func (e *ConvergeEngine) ObserveDuplicateSubscriptions(ctx context.Context, merchantID billing.MerchantID) (ConvergeResult, error) {
	scope := Scope{Merchant: merchantID}
	cp := &conPass{e: e}
	return e.run(ctx, scope, func(ctx context.Context) ([]ConvergeFinding, error) {
		return cp.duplicateSubFindings(ctx, scope, e.Now())
	}, nil, []Kind{KindDuplicateSub})
}

// ObserveAccessEnded runs the NOTIFY pass over AccessEndedLookback to record
// subscription_ended (AccessEnded: true) notices for recently closed last-access
// windows without mutating PSPs, subscriptions, or product_access. Safe under
// writes = readonly: notices are recorded on the event log and held in
// openrails.customer_notice until writes leave readonly.
func (e *ConvergeEngine) ObserveAccessEnded(ctx context.Context, merchantID billing.MerchantID) (ConvergeResult, error) {
	scope := Scope{Merchant: merchantID}
	return e.run(ctx, scope, func(context.Context) ([]ConvergeFinding, error) {
		return nil, nil
	}, &notifyPass{e: e, lookback: accessEndedLookback}, nil)
}

// run persists and remediates what collect reports, then what notify finds
// on the converged state, and closes the open standing findings of the scope
// it no longer reports.
func (e *ConvergeEngine) run(ctx context.Context, scope Scope, collect func(context.Context) ([]ConvergeFinding, error), notify *notifyPass, standing []Kind) (res ConvergeResult, runErr error) {
	res.Scope = scope
	if scope.Merchant.UUID() == uuid.Nil {
		return res, fmt.Errorf("converge: scope.Merchant required")
	}
	scans := &scanState{truncated: map[Kind]bool{}}
	ctx = context.WithValue(ctx, scanStateKey{}, scans)
	// A pass closes what it no longer sees, but only what was last seen
	// before it began to look (resolveCleared).
	observedFrom, err := e.DB.Gen(ctx).ConvergeObservedFrom(ctx)
	if err != nil {
		return res, fmt.Errorf("converge: read the database clock: %w", err)
	}
	collected, err := collect(ctx)
	if err != nil {
		return res, err
	}

	q := e.DB.Gen(ctx)
	// A run id stamps first_seen_run/last_seen_run on the findings, minted
	// only when there is something to persist.
	var runID *uuid.UUID
	apply := func(findings []ConvergeFinding) error {
		if len(findings) == 0 {
			return nil
		}
		if runID == nil {
			run := uuid.Must(uuid.NewV7())
			runID = &run
			res.RunID = runID
		}
		for i := range findings {
			status, held, err := e.remediate(ctx, findings[i])
			if err != nil {
				return err
			}
			if held != "" {
				res.Held++
				res.HeldReason = held
			}
			if perr := e.persist(ctx, q, scope, *runID, findings[i], status, held); perr != nil {
				return perr
			}
			res.Findings++
			switch status {
			case "auto_fixed":
				res.AutoFixed++
			case "reconcile_required":
				res.ReconcileRequired++
			case "requires_review":
				res.RequiresReview++
				res.AdminRequired++
			}
			if findings[i].Class == ClassOperator {
				res.Operator++
			}
		}
		return nil
	}
	if err := apply(collected); err != nil {
		return res, err
	}

	// NOTIFY detects on the state the repairs above just converged, so a
	// window DERIVE re-projected in this very run never emails "access ended".
	var notifyFindings []ConvergeFinding
	if notify != nil {
		var err error
		notifyFindings, err = notify.Run(ctx, scope)
		if err != nil {
			return res, fmt.Errorf("converge %s pass: %w", notify.Plane(), err)
		}
		if err := apply(notifyFindings); err != nil {
			return res, err
		}
	}
	if err := e.resolveCleared(ctx, q, scope, scans, observedFrom, standing, append(collected, notifyFindings...)); err != nil {
		return res, err
	}

	return res, nil
}

// resolveCleared clears the open items of the scope's standing kinds the pass
// no longer reports. A customer's items carry customer_id in their body. An
// item another pass saw after observedFrom stays open: this pass's scan is
// older than that sighting.
func (e *ConvergeEngine) resolveCleared(ctx context.Context, q *gen.Queries, scope Scope, scans *scanState, observedFrom time.Time, standing []Kind, reported []ConvergeFinding) error {
	var patterns []string
	for _, k := range standing {
		if k.Type != "" && !scans.truncated[k] {
			patterns = append(patterns, k.pattern())
		}
	}
	if len(patterns) == 0 {
		return nil
	}
	keep := make([]string, 0, len(reported))
	for _, f := range reported {
		if f.Kind.Type == "" {
			continue
		}
		keep = append(keep, f.clearKeepKey())
	}
	var customer *string
	if scope.Customer != nil {
		id := scope.Customer.String()
		customer = &id
	}
	rows, err := q.ListClearedItems(ctx, gen.ListClearedItemsParams{MerchantID: scope.Merchant.UUID(), Standing: patterns,
		CustomerID: customer, ObservedFrom: observedFrom, Keep: keep})
	if err == nil {
		_, err = incidents.ClearItems(ctx, q, scope.Merchant.UUID(), rows)
	}
	if err != nil {
		return fmt.Errorf("converge: clear what no longer holds: %w", err)
	}
	return nil
}

// findingKeySep joins an item's type, subject and key (ListClearedItems).
const findingKeySep = "\x1f"

// remediate decides a finding's ledger status and applies its repair. Local
// access bounding for already-canceled subscriptions executes immediately
// without waiting on destructive_armed.
func (e *ConvergeEngine) remediate(ctx context.Context, f ConvergeFinding) (status, held string, err error) {
	switch f.Class {
	case ClassAuto:
		if f.Repair != nil {
			if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.BeforeRepair, Kind: f.Kind.Name, Subscription: subjectSubscription(f.SubjectKey)}); err != nil {
				return "", "", err
			}
			if err := f.Repair(ctx); err != nil {
				return "", "", fmt.Errorf("converge: repair %s (%s): %w", f.Kind.Name, f.SubjectKey, err)
			}
			return "auto_fixed", "", nil
		}
		return "reconcile_required", "", nil
	default:
		return "requires_review", "", nil // queued for human review
	}
}

// persist raises a finding as an item of its kind's incident, cleared when
// it was repaired as it was seen; a repair-only kind raises nothing. The
// shape, class, hold and details ride in its evidence.
func (e *ConvergeEngine) persist(ctx context.Context, q *gen.Queries, scope Scope, runID uuid.UUID, f ConvergeFinding, status, held string) error {
	if f.Kind.Type == "" {
		return nil
	}
	meta := map[string]any{
		"shape": string(f.Shape), "class": string(f.Class),
	}
	for k, v := range f.Evidence {
		meta[k] = v
	}
	if held != "" {
		meta["held_by"], meta["held_reason"] = "kill_switch", held
	}
	payload := map[string]any{"local": meta}
	if f.Provider != "" && f.Provider != "self" {
		payload["provider"] = f.Provider
	}
	evidence, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("converge: marshal evidence %s: %w", f.Kind.Name, err)
	}
	in := incidents.Incident{Merchant: scope.Merchant.UUID(), Type: f.Kind.Type, PSP: f.PSPID, Subject: f.incidentSubject(),
		Severity: incidents.Severity(f.Severity), Repairing: status == "reconcile_required", Action: f.RecommendedAction, Evidence: evidence, Run: &runID}
	if _, err := incidents.Raise(ctx, q, in, incidents.Item{Key: f.SubjectKey, Body: evidence, Cleared: status == "auto_fixed"}); err != nil {
		return fmt.Errorf("converge: raise %s (%s): %w", f.Kind.Name, f.SubjectKey, err)
	}
	return nil
}

// subjectSubscription is the subscription a "subscription:<id>" subject names.
func subjectSubscription(subject string) uuid.UUID {
	id, _ := uuid.Parse(strings.TrimPrefix(subject, "subscription:"))
	return id
}
