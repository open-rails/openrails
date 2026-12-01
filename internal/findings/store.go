package findings

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// Open statuses: a finding that needs a person, or that OpenRails is
// repairing. Every other status is closed.
const (
	StatusRequiresReview    = "requires_review"
	StatusReconcileRequired = "reconcile_required"
	StatusAutoFixed         = "auto_fixed"
)

// IsOpen reports whether a finding status is open.
func IsOpen(status string) bool {
	return status == StatusRequiresReview || status == StatusReconcileRequired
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
	// DeferToPull leaves a finding an import raised alone: Raise then answers
	// pgx.ErrNoRows.
	DeferToPull bool
}

// Raise opens, or observes again, the finding o's cause stands for and
// records o's subject on it. A closed finding opens a new episode, which
// alerts once after its digest window (DecideAlert). Severity is the type's,
// or o's when graver.
func Raise(ctx context.Context, q *gen.Queries, o Observation) (gen.BillingReconciliationFinding, error) {
	spec, ok := Lookup(o.FindingType)
	if !ok {
		return gen.BillingReconciliationFinding{}, fmt.Errorf("finding type %q is not registered", o.FindingType)
	}
	cause, err := spec.causeKey(o)
	if err != nil {
		return gen.BillingReconciliationFinding{}, err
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
	row, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{
		MerchantID: o.MerchantID, FindingType: o.FindingType, CauseKey: cause, SubjectKey: subject, Severity: severity, Status: status,
		RecommendedAction: o.RecommendedAction, Evidence: o.Evidence, RunID: o.RunID, PspID: o.PspID, Change: o.Change,
		Source: o.Source, EvidenceDigest: o.EvidenceDigest, ImportID: o.ImportID, DeferToPull: o.DeferToPull,
		Aggregate: spec.Cause != CauseSubject,
	})
	if err != nil {
		return row, err
	}
	// A record repaired as it was seen is cleared; any other is open exactly
	// while its finding is (a dismissed proposal seen again stays dismissed).
	err = q.UpsertFindingSubject(ctx, gen.UpsertFindingSubjectParams{
		MerchantID: row.MerchantID, FindingID: row.ID, FindingType: row.FindingType, SubjectKey: subject,
		Cleared: status == StatusAutoFixed || !IsOpen(row.Status), Evidence: recordEvidence(o, status),
	})
	if err != nil {
		return row, fmt.Errorf("record %s subject %q: %w", o.FindingType, subject, err)
	}
	if spec.Cause != CauseType && spec.Cause != CauseSubject && IsOpen(row.Status) {
		// A record has one named cause: it leaves the type's other findings.
		if _, err := q.ClearFindingSubjectElsewhere(ctx, gen.ClearFindingSubjectElsewhereParams{MerchantID: row.MerchantID,
			FindingType: row.FindingType, SubjectKey: subject, FindingID: row.ID}); err != nil {
			return row, fmt.Errorf("move %s subject %q: %w", o.FindingType, subject, err)
		}
	}
	return row, nil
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
	return q.ClearFindingSubject(ctx, gen.ClearFindingSubjectParams{MerchantID: merchantID, FindingType: findingType, SubjectKey: subject})
}

// Resolve closes the open finding of a cause with every record it holds: the
// cause no longer holds. Its next episode alerts again.
func Resolve(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, findingType string, psp *uuid.UUID, cause string) (int64, error) {
	return q.ResolveFindingCause(ctx, gen.ResolveFindingCauseParams{MerchantID: merchantID, FindingType: findingType, PspID: psp, CauseKey: cause})
}
