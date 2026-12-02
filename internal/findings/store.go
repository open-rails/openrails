package findings

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// Statuses: open, a finding needs a person or OpenRails is repairing it;
// closed, it was repaired as seen (auto_fixed), a dismissed or foreign
// proposal (ignored), or otherwise fixed. A finding stores no status: it is
// open while unresolved, and closed as its resolution says.
const (
	StatusRequiresReview    = "requires_review"
	StatusReconcileRequired = "reconcile_required"
	StatusAutoFixed         = "auto_fixed"
	StatusFixed             = "fixed"
	StatusIgnored           = "ignored"
)

// IsOpen reports whether a finding status is open.
func IsOpen(status string) bool {
	return status == StatusRequiresReview || status == StatusReconcileRequired
}

// Open reports whether f's episode is open.
func Open(f gen.BillingOperatorFinding) bool { return f.ResolvedAt == nil }

// NeedsPerson reports whether f is open and needs a person.
func NeedsPerson(f gen.BillingOperatorFinding) bool { return f.ResolvedAt == nil && f.RequiresReview }

// Status is f's status, read from its open state and resolution.
func Status(f gen.BillingOperatorFinding) string {
	switch {
	case NeedsPerson(f):
		return StatusRequiresReview
	case Open(f):
		return StatusReconcileRequired
	case f.Resolution == nil:
		return StatusFixed
	}
	switch *f.Resolution {
	case "enforced":
		return StatusAutoFixed
	case "dismissed", "foreign":
		return StatusIgnored
	}
	return StatusFixed
}

// Observation is one record a cause affects, seen now: the finding it raises
// is keyed by (FindingType, PspID, the cause key), and Subject is the record.
type Observation struct {
	MerchantID  uuid.UUID
	FindingType string
	// PspID names the PSP the cause is on, when it is on one.
	PspID *uuid.UUID
	// CauseKey names the cause when the type's Cause is a named one: the plan,
	// the price, the import. Ignored otherwise.
	CauseKey string
	// SubjectKey is the affected record; empty means the cause itself.
	SubjectKey string
	// Status is requires_review (a person acts), reconcile_required (OpenRails
	// is repairing it) or auto_fixed (it was repaired as it was seen).
	Status string
	// Severity escalates this record above its type's severity; a lesser
	// one is the type's.
	Severity          string
	RecommendedAction *string
	Evidence          []byte
	RunID             *uuid.UUID
	// A pull.* proposal's change, what raised it and its evidence digest;
	// ImportID is the import an import.* finding names.
	Change         []byte
	Source         *string
	EvidenceDigest *string
	ImportID       *uuid.UUID
}

// Raise opens, or observes again, the finding o's cause stands for and
// records o's subject on it. A closed finding opens a new episode, which
// alerts once after its digest window (DecideAlert). Severity is the type's,
// or o's when graver.
func Raise(ctx context.Context, q *gen.Queries, o Observation) (row gen.BillingOperatorFinding, err error) {
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		row, err = raise(ctx, q, o)
		return err
	})
	return row, err
}

func raise(ctx context.Context, q *gen.Queries, o Observation) (gen.BillingOperatorFinding, error) {
	spec, ok := Lookup(o.FindingType)
	if !ok {
		return gen.BillingOperatorFinding{}, fmt.Errorf("finding type %q is not registered", o.FindingType)
	}
	cause, err := spec.causeKey(o)
	if err != nil {
		return gen.BillingOperatorFinding{}, err
	}
	status := o.Status
	if status == "" {
		status = StatusRequiresReview
	}
	severity := spec.Severity
	if o.Severity != "" && SeverityRank(o.Severity) < SeverityRank(severity) {
		severity = o.Severity
	}
	subject := o.SubjectKey
	if subject == "" {
		subject = scopeSubject(cause, o.PspID)
	}
	if err := q.LockObservationFindings(ctx, gen.LockObservationFindingsParams{MerchantID: o.MerchantID, FindingType: o.FindingType,
		PspID: o.PspID, CauseKey: cause, SubjectKey: subject}); err != nil {
		return gen.BillingOperatorFinding{}, fmt.Errorf("lock %s findings: %w", o.FindingType, err)
	}
	// A record a person dismissed stays closed: seen again, it raises nothing.
	if dismissed, err := q.SeeDismissedFindingSubject(ctx, gen.SeeDismissedFindingSubjectParams{MerchantID: o.MerchantID, FindingType: o.FindingType,
		PspID: o.PspID, CauseKey: cause, SubjectKey: subject}); err != nil {
		return gen.BillingOperatorFinding{}, fmt.Errorf("read %s dismissal of %q: %w", o.FindingType, subject, err)
	} else if len(dismissed) > 0 {
		return dismissed[0], nil
	}
	row, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{
		MerchantID: o.MerchantID, FindingType: o.FindingType, CauseKey: cause, Severity: severity, Status: status,
		RecommendedAction: o.RecommendedAction, Evidence: o.Evidence, RunID: o.RunID, PspID: o.PspID, Change: o.Change,
		Source: o.Source, EvidenceDigest: o.EvidenceDigest, ImportID: o.ImportID,
		Aggregate: spec.Cause != CauseSubject,
	})
	if err != nil {
		return row, err
	}
	// A record repaired as it was seen is cleared; any other is open exactly
	// while its finding is (a dismissed proposal seen again stays dismissed).
	cleared := status == StatusAutoFixed || !Open(row)
	if cleared {
		rows, err := q.ClearFindingSubjectOf(ctx, gen.ClearFindingSubjectOfParams{MerchantID: row.MerchantID, FindingID: row.ID, SubjectKey: subject})
		if err != nil {
			return row, fmt.Errorf("clear %s subject %q: %w", o.FindingType, subject, err)
		}
		if err := requeueReads(ctx, q, row.MerchantID, rows); err != nil {
			return row, err
		}
	}
	err = q.UpsertFindingSubject(ctx, gen.UpsertFindingSubjectParams{
		MerchantID: row.MerchantID, FindingID: row.ID, FindingType: row.FindingType, SubjectKey: subject,
		Cleared: cleared, Evidence: recordEvidence(o, status),
	})
	if err != nil {
		return row, fmt.Errorf("record %s subject %q: %w", o.FindingType, subject, err)
	}
	// Every writer locks findings before records, so this settles exactly: a
	// record repaired as it was seen may have been the open aggregate's last.
	if err := q.SettleFindings(ctx, gen.SettleFindingsParams{MerchantID: row.MerchantID, FindingIds: []uuid.UUID{row.ID}}); err != nil {
		return row, fmt.Errorf("settle %s finding: %w", o.FindingType, err)
	}
	if spec.Cause != CauseType && spec.Cause != CauseSubject && Open(row) {
		// A record has one named cause: it leaves the type's other findings.
		moved, err := q.ClearFindingSubjectElsewhere(ctx, gen.ClearFindingSubjectElsewhereParams{MerchantID: row.MerchantID,
			FindingType: row.FindingType, SubjectKey: subject, FindingID: row.ID})
		if err != nil {
			return row, fmt.Errorf("move %s subject %q: %w", o.FindingType, subject, err)
		}
		if err := SubjectsCleared(ctx, q, row.MerchantID, moved); err != nil {
			return row, err
		}
	}
	return row, nil
}

// SubjectsCleared settles records a statement just cleared (each row moved
// from open to cleared): an open finding with no open record left closes
// (auto_vanished), and a parked Stripe fee read whose unread record a person
// cleared is read again. Every writer that clears records calls it in the
// same transaction.
func SubjectsCleared(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, rows []gen.BillingOperatorFindingRecord) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.FindingID)
	}
	if err := q.SettleFindings(ctx, gen.SettleFindingsParams{MerchantID: merchantID, FindingIds: sortedUnique(ids)}); err != nil {
		return fmt.Errorf("settle cleared findings: %w", err)
	}
	return requeueReads(ctx, q, merchantID, rows)
}

// Closed clears the open records of findings a statement just closed (moved
// out of reconcile_required or requires_review). Every writer that closes a
// finding calls it in the same transaction.
func Closed(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.ClearClosedFindingSubjects(ctx, gen.ClearClosedFindingSubjectsParams{MerchantID: merchantID, FindingIds: sortedUnique(ids)})
	if err != nil {
		return fmt.Errorf("clear closed finding subjects: %w", err)
	}
	return SubjectsCleared(ctx, q, merchantID, rows)
}

// ResolveConfig closes a merchant's open configuration finding once its cause
// is gone (a configuration finding's subject is its cause).
func ResolveConfig(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, findingType, subject string) (int64, error) {
	return CloseWith(ctx, q, merchantID, func(q *gen.Queries) ([]uuid.UUID, error) {
		return q.ResolveConfigFinding(ctx, gen.ResolveConfigFindingParams{MerchantID: merchantID, FindingType: findingType, SubjectKey: subject})
	})
}

// Unread fee reads park behind this finding. Clearing one requeues its read.
const feeUnreadType = "fees.unread"

func requeueReads(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, rows []gen.BillingOperatorFindingRecord) error {
	var psps []uuid.UUID
	var refs []string
	for _, r := range rows {
		if r.FindingType != feeUnreadType {
			continue
		}
		psp, ref, ok := strings.Cut(r.SubjectKey, "/")
		id, err := uuid.Parse(psp)
		if !ok || err != nil || ref == "" {
			continue
		}
		psps, refs = append(psps, id), append(refs, ref)
	}
	if len(refs) == 0 {
		return nil
	}
	if err := q.RequeueParkedStripeFeeReads(ctx, gen.RequeueParkedStripeFeeReadsParams{MerchantID: merchantID, PspIds: psps, Refs: refs}); err != nil {
		return fmt.Errorf("requeue stripe fee reads: %w", err)
	}
	return nil
}

func sortedUnique(ids []uuid.UUID) []uuid.UUID {
	out := slices.Clone(ids)
	slices.SortFunc(out, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	return slices.Compact(out)
}

// recordEvidence is a record's own evidence: what it was seen with, its
// status and what to do about it, which the finding holds only for its
// latest record.
func recordEvidence(o Observation, status string) []byte {
	evidence := map[string]any{}
	if len(o.Evidence) > 0 && json.Unmarshal(o.Evidence, &evidence) != nil {
		return o.Evidence
	}
	evidence["status"] = status
	if o.RecommendedAction != nil && *o.RecommendedAction != "" {
		evidence["recommended_action"] = *o.RecommendedAction
	}
	out, err := json.Marshal(evidence)
	if err != nil {
		return o.Evidence
	}
	return out
}

// scopeSubject is the record a cause-level observation names: the cause, else
// its PSP, else the merchant.
func scopeSubject(cause string, psp *uuid.UUID) string {
	switch {
	case cause != "":
		return cause
	case psp != nil:
		return "psp:" + psp.String()
	}
	return "merchant"
}

// Clear clears an affected record of a type wherever an open finding holds
// it; a finding whose last record cleared closes (auto_vanished).
func Clear(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, findingType, subject string) (int64, error) {
	return ClearWith(ctx, q, merchantID, func(q *gen.Queries) ([]gen.BillingOperatorFindingRecord, error) {
		return q.ListFindingSubjectToClear(ctx, gen.ListFindingSubjectToClearParams{MerchantID: merchantID, FindingType: findingType, SubjectKey: subject})
	})
}

// ClearByPerson is Clear for a record a person resolved: a finding whose last
// record it was closes as theirs (admin_fixed, with their notes).
func ClearByPerson(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, findingType, subject, actor, notes string) (n int64, err error) {
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		rows, err := q.ListFindingSubjectToClear(ctx, gen.ListFindingSubjectToClearParams{MerchantID: merchantID, FindingType: findingType, SubjectKey: subject})
		if err != nil {
			return err
		}
		rows, err = clearSubjects(ctx, q, merchantID, rows)
		if err != nil {
			return err
		}
		n = int64(len(rows))
		if err := SubjectsCleared(ctx, q, merchantID, rows); err != nil || n == 0 {
			return err
		}
		ids := make([]uuid.UUID, 0, len(rows))
		for _, r := range rows {
			ids = append(ids, r.FindingID)
		}
		var noted *string
		if notes != "" {
			noted = &notes
		}
		return q.AttributeFindingClose(ctx, gen.AttributeFindingCloseParams{MerchantID: merchantID, FindingIds: sortedUnique(ids), ResolvedBy: actor, OperatorNotes: noted})
	})
	return n, err
}

// Dismiss closes one open record of a finding as a person's: it clears, its
// subject seen again raises nothing (Raise), and a finding whose last record
// it was closes as theirs. It answers whether the record was open.
func Dismiss(ctx context.Context, q *gen.Queries, merchantID, findingID uuid.UUID, subject, actor, notes string) (dismissed bool, err error) {
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		if err := q.LockFindings(ctx, gen.LockFindingsParams{MerchantID: merchantID, FindingIds: []uuid.UUID{findingID}}); err != nil {
			return fmt.Errorf("lock dismissed finding: %w", err)
		}
		rows, err := q.DismissFindingSubject(ctx, gen.DismissFindingSubjectParams{MerchantID: merchantID, FindingID: findingID, SubjectKey: subject, DismissedBy: actor})
		if err != nil {
			return err
		}
		if dismissed = len(rows) > 0; !dismissed {
			return nil
		}
		if err := SubjectsCleared(ctx, q, merchantID, rows); err != nil {
			return err
		}
		var noted *string
		if notes != "" {
			noted = &notes
		}
		return q.AttributeFindingClose(ctx, gen.AttributeFindingCloseParams{MerchantID: merchantID, FindingIds: []uuid.UUID{findingID}, ResolvedBy: actor, OperatorNotes: noted})
	})
	return dismissed, err
}

// ClearMany is Clear for many records of one type.
func ClearMany(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, findingType string, subjects []string) (int64, error) {
	return ClearWith(ctx, q, merchantID, func(q *gen.Queries) ([]gen.BillingOperatorFindingRecord, error) {
		return q.ListFindingSubjectsToClear(ctx, gen.ListFindingSubjectsToClearParams{MerchantID: merchantID, FindingType: findingType, SubjectKeys: subjects})
	})
}

// ClearWith selects records, locks their findings in id order, then clears
// and settles the records still open, all in the same transaction.
func ClearWith(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, selectRecords func(q *gen.Queries) ([]gen.BillingOperatorFindingRecord, error)) (n int64, err error) {
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		rows, err := selectRecords(q)
		if err != nil {
			return err
		}
		rows, err = clearSubjects(ctx, q, merchantID, rows)
		if err != nil {
			return err
		}
		n = int64(len(rows))
		return SubjectsCleared(ctx, q, merchantID, rows)
	})
	return n, err
}

func clearSubjects(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, rows []gen.BillingOperatorFindingRecord) ([]gen.BillingOperatorFindingRecord, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	ids := make([]uuid.UUID, len(rows))
	keys := make([]string, len(rows))
	seen := make([]time.Time, len(rows))
	for i, row := range rows {
		ids[i], keys[i], seen[i] = row.FindingID, row.SubjectKey, row.LastSeenAt
	}
	if err := q.LockFindings(ctx, gen.LockFindingsParams{MerchantID: merchantID, FindingIds: sortedUnique(ids)}); err != nil {
		return nil, fmt.Errorf("lock cleared findings: %w", err)
	}
	cleared, err := q.ClearSelectedFindingSubjects(ctx, gen.ClearSelectedFindingSubjectsParams{MerchantID: merchantID, FindingIds: ids, SubjectKeys: keys, LastSeenAts: seen})
	if err != nil {
		return nil, fmt.Errorf("clear selected finding subjects: %w", err)
	}
	return cleared, nil
}

// CloseWith runs close, a statement closing findings (RETURNING their ids),
// and clears their records in the same transaction.
func CloseWith(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, close func(q *gen.Queries) ([]uuid.UUID, error)) (n int64, err error) {
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		ids, err := close(q)
		if err != nil {
			return err
		}
		n = int64(len(ids))
		return Closed(ctx, q, merchantID, ids)
	})
	return n, err
}

// Resolve closes the open finding of a cause with every record it holds: the
// cause no longer holds. Its next episode alerts again.
func Resolve(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, findingType string, psp *uuid.UUID, cause string) (int64, error) {
	return CloseWith(ctx, q, merchantID, func(q *gen.Queries) ([]uuid.UUID, error) {
		return q.ResolveFindingCause(ctx, gen.ResolveFindingCauseParams{MerchantID: merchantID, FindingType: findingType, PspID: psp, CauseKey: cause})
	})
}
