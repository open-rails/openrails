package billing

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// FindingID names one finding; on the wire "fnd_<uuid>".
type FindingID uuid.UUID

const findingIDPrefix = "fnd_"

func ParseFindingID(s string) (FindingID, error) {
	u, err := parsePrefixedID("finding", findingIDPrefix, s)
	return FindingID(u), err
}

func (id FindingID) UUID() uuid.UUID              { return uuid.UUID(id) }
func (id FindingID) IsZero() bool                 { return uuid.UUID(id) == uuid.Nil }
func (id FindingID) String() string               { return formatPrefixedID(findingIDPrefix, uuid.UUID(id)) }
func (id FindingID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *FindingID) UnmarshalText(b []byte) error {
	v, err := ParseFindingID(string(b))
	*id = v
	return err
}

// FindingStatus is where a finding stands, read from its episode and
// resolution: open (reconcile_required, requires_review) or resolved
// (auto_fixed, fixed, and ignored for a dismissed or foreign proposal).
type FindingStatus string

// FindingClass is what a finding is to an operator: an issue needs a person
// (it counts in the bell and alerts once per episode), info is state to read,
// a proposal is one change approved or dismissed on the proposals page.
type FindingClass string

const (
	FindingClassIssue    FindingClass = "issue"
	FindingClassInfo     FindingClass = "info"
	FindingClassProposal FindingClass = "proposal"
)

// FindingOutcome is how an operator resolves an open finding.
type FindingOutcome string

const (
	// FindingApprove runs the recommendation of the finding, or of one of
	// the records it affects (SubjectKey), and clears it.
	FindingApprove FindingOutcome = "approve"
	// FindingResolve closes the finding's episode: a person handled its
	// cause. Seen again, it opens a new episode.
	FindingResolve FindingOutcome = "resolve"
	// FindingDismiss closes one record of the finding (SubjectKey) as the
	// person's: seen again, that record raises nothing.
	FindingDismiss FindingOutcome = "dismiss"
)

// Finding is one cause of a problem OpenRails found that needs a person, or
// that it is repairing: a discrepancy between OpenRails and a provider,
// within OpenRails' own books, or in its operation, keyed by its type, its
// PSP and its cause, with the records it affects (ListFindingSubjects) and
// what to do about it. It alerts once per episode; a person acknowledges an
// episode or snoozes it.
type Finding struct {
	ID       FindingID    `json:"id"`
	Type     string       `json:"finding_type"`
	Label    string       `json:"label"`
	Class    FindingClass `json:"class"`
	Provider *string      `json:"provider"`
	PSPID    *PSPID       `json:"psp_id"`
	// CauseKey names the cause within the type and PSP: empty for one
	// finding per type and PSP.
	CauseKey string `json:"cause_key"`
	// SubjectKey is the record it holds open last seen, else the one last
	// seen; ListFindingSubjects pages them all.
	SubjectKey string        `json:"subject_key"`
	Severity   string        `json:"severity"`
	Status     FindingStatus `json:"status"`
	// SubjectCount is how many of its records are open now.
	SubjectCount int64 `json:"subject_count"`
	// Episode counts the finding's openings; OpenedAt is when this one
	// opened. NotifiedAt is when it alerted; AcknowledgedAt/By a person's
	// acknowledgement of it; SnoozedUntil the end of a snooze that holds.
	Episode           int32          `json:"episode"`
	OpenedAt          time.Time      `json:"opened_at"`
	NotifiedAt        *time.Time     `json:"notified_at"`
	AcknowledgedAt    *time.Time     `json:"acknowledged_at"`
	AcknowledgedBy    *string        `json:"acknowledged_by"`
	SnoozedUntil      *time.Time     `json:"snoozed_until"`
	RecommendedAction *string        `json:"recommended_action"`
	Evidence          map[string]any `json:"evidence"`
	// Recommendation is the mechanical fix approving runs; nil when the
	// finding has none and only ignoring resolves it.
	Recommendation *FindingRecommendation `json:"recommendation"`
	LastSeenAt     time.Time              `json:"last_seen_at"`
	ResolvedAt     *time.Time             `json:"resolved_at"`
	Resolution     *string                `json:"resolution"`
	ResolvedBy     *string                `json:"resolved_by"`
	Notes          *string                `json:"operator_notes"`
	// Source, Change and ApprovalRunID are set on pull.* findings: what raised
	// it, the change approving it applies (nil when only dismissing resolves
	// it), and the approval run that applied it. Import is the import that
	// last raised it: a roster's proposal, or an import.* finding.
	Source        *ProposalSource `json:"source"`
	Import        *PSPImportID    `json:"import_id"`
	Change        *FindingChange  `json:"change"`
	ApprovalRunID *RunID          `json:"approval_run_id"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

// FindingRecommendation is an action approving a finding runs, with the
// alternatives an operator may pick instead.
type FindingRecommendation struct {
	Action       string                  `json:"action"`
	Params       map[string]any          `json:"params"`
	Alternatives []FindingRecommendation `json:"alternatives"`
}

// FindingListParams pages the findings queue: most severe first, then
// oldest. Status empty lists the open findings; Class empty lists the issues
// unless Type names others. Type is one finding type or a prefix ending in
// ".*" ("pull.*" lists the proposals). A snoozed finding is listed only with
// IncludeSnoozed.
//
// IDs instead reads 1 to MaxBatchItems named findings in one page, open or
// resolved; unknown ones are absent.
type FindingListParams struct {
	PageRequest
	IDs            []FindingID   `form:"ids,comma"`
	Class          FindingClass  `form:"class"`
	Status         FindingStatus `form:"status"`
	Severity       string        `form:"severity"`
	Type           string        `form:"type"`
	PSPID          PSPID         `form:"psp_id"`
	IncludeSnoozed bool          `form:"include_snoozed"`
}

// FindingSubject is one record a finding's cause affects: open until it
// clears.
type FindingSubject struct {
	SubjectKey  string         `json:"subject_key"`
	Evidence    map[string]any `json:"evidence"`
	FirstSeenAt time.Time      `json:"first_seen_at"`
	LastSeenAt  time.Time      `json:"last_seen_at"`
	ClearedAt   *time.Time     `json:"cleared_at"`
	// DismissedAt is when a person dismissed the record (DismissedBy): it is
	// not raised again.
	DismissedAt *time.Time `json:"dismissed_at"`
	DismissedBy *string    `json:"dismissed_by"`
}

// FindingSubjectListParams pages a finding's records in key order: the open
// ones unless IncludeCleared.
type FindingSubjectListParams struct {
	PageRequest
	IncludeCleared bool `form:"include_cleared"`
}

// FindingSummary is what the bell counts: open issues that need a person,
// neither acknowledged nor snoozed; Urgent are critical or high.
type FindingSummary struct {
	NeedsAttention int64 `json:"needs_attention"`
	Urgent         int64 `json:"urgent"`
}

// AcknowledgeFindingsParams acknowledges the current episode of 1 to
// MaxBatchItems open findings, every record of each: they leave the bell and
// alert no more until a new episode opens.
type AcknowledgeFindingsParams struct {
	IDs []FindingID `json:"ids"`
}

// SnoozeFindingsParams snoozes the current episode of 1 to MaxBatchItems open
// findings until Until (null wakes them): hidden from the bell and the queue
// until then, unless one grows graver or opens again.
type SnoozeFindingsParams struct {
	IDs   []FindingID `json:"ids"`
	Until *time.Time  `json:"until"`
}

// FindingResults are the findings a bulk action changed.
type FindingResults struct {
	Findings []Finding `json:"findings"`
}

// ResolveFindingParams resolves one open finding, or approves or dismisses
// one record of it (SubjectKey).
type ResolveFindingParams struct {
	Outcome    FindingOutcome `json:"outcome"`
	SubjectKey string         `json:"subject_key,omitzero"`
	Notes      string         `json:"notes"`
	// OverrideParams replace the recommendation's params when approving.
	OverrideParams json.RawMessage `json:"override_params,omitzero"`
}

// FindingResolution is a resolved finding and what approving it did.
type FindingResolution struct {
	Finding   Finding        `json:"finding"`
	Execution map[string]any `json:"execution"`
}
