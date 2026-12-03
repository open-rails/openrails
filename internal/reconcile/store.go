package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/pagination"
)

// FindingRecord is a persisted finding: one cause and its episode.
type FindingRecord struct {
	ID         uuid.UUID   `json:"id"`
	MerchantID uuid.UUID   `json:"tenant_id"`
	Provider   Provider    `json:"provider,omitempty"`
	Type       FindingType `json:"finding_type"`
	CauseKey   string      `json:"cause_key"`
	// SubjectKey is the record the finding holds open last seen, else the one
	// last seen; read from its records (Tally).
	SubjectKey        string         `json:"subject_key"`
	Severity          Severity       `json:"severity"`
	Status            FindingStatus  `json:"status"`
	RequiresReview    bool           `json:"requires_review,omitempty"`
	RequiresAdmin     bool           `json:"-"`
	RecommendedAction string         `json:"recommended_action,omitempty"`
	Evidence          map[string]any `json:"evidence,omitempty"`
	LocalEvidence     map[string]any `json:"-"`
	RemoteEvidence    map[string]any `json:"-"`
	IntentEvidence    map[string]any `json:"-"`
	ResolutionEvid    map[string]any `json:"-"`
	LastSeenRun       *uuid.UUID     `json:"last_seen_run,omitempty"`
	LastSeenAt        time.Time      `json:"last_seen_at"`
	ResolvedAt        *time.Time     `json:"resolved_at,omitempty"`
	Resolution        string         `json:"resolution,omitempty"`
	ResolvedBy        string         `json:"resolved_by,omitempty"`
	Notes             string         `json:"operator_notes,omitempty"`
	CreatedAt         time.Time      `json:"created_at"`
	UpdatedAt         time.Time      `json:"updated_at"`
	// SubjectCount is how many records the cause affects now, read from its
	// records (Tally); Episode and OpenedAt the current opening. NotifiedAt
	// is when this episode alerted; AcknowledgedAt/By and SnoozedUntil a
	// person's acknowledgement of it and snooze of it, while they hold.
	SubjectCount   int64      `json:"subject_count"`
	Episode        int32      `json:"episode"`
	OpenedAt       time.Time  `json:"opened_at"`
	NotifiedAt     *time.Time `json:"notified_at,omitempty"`
	AcknowledgedAt *time.Time `json:"acknowledged_at,omitempty"`
	AcknowledgedBy string     `json:"acknowledged_by,omitempty"`
	SnoozedUntil   *time.Time `json:"snoozed_until,omitempty"`
	// PSPID is the PSP the cause is on, when it is on one.
	PSPID *uuid.UUID `json:"-"`
	// Change, Source and ApprovalRunID are a pull.* finding's proposal: what
	// approving it applies, what raised it, and the approval run that did.
	Change         *Change    `json:"-"`
	Source         string     `json:"-"`
	EvidenceDigest string     `json:"-"`
	ApprovalRunID  *uuid.UUID `json:"-"`
	// ImportID is the import an import.* finding names.
	ImportID *uuid.UUID `json:"-"`
}

// New reports a finding the upsert that answered it created: first seen now.
func (r FindingRecord) New() bool { return r.CreatedAt.Equal(r.LastSeenAt) }

// Quiet reports a finding about a provider object this book did not create:
// informational, never notified, never held against provider recovery.
func (r FindingRecord) Quiet() bool {
	quiet, _ := r.Evidence["quiet_foreign"].(bool)
	return quiet
}

// PGStore persists findings via the sqlc layer on a merchant-pinned
// connection.
type PGStore struct {
	DB  *db.DB
	Now func() time.Time
}

func marshalEvidence(m map[string]any) []byte {
	if len(m) == 0 {
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		b, _ = json.Marshal(map[string]string{"evidence_encode_error": err.Error()})
	}
	return b
}

func unmarshalEvidence(b []byte) map[string]any {
	if len(b) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return map[string]any{"evidence_decode_error": err.Error()}
	}
	return m
}

func findingEvidence(f Finding) []byte {
	evidence := map[string]any{}
	if f.Provider != "" && f.Provider != "self" {
		evidence["provider"] = string(f.Provider)
	}
	if len(f.LocalEvidence) > 0 {
		evidence["local"] = f.LocalEvidence
	}
	if len(f.RemoteEvidence) > 0 {
		evidence["remote"] = f.RemoteEvidence
	}
	if len(f.IntentEvidence) > 0 {
		evidence["intent"] = f.IntentEvidence
	}
	if f.Provenance != "" {
		evidence["provenance"] = f.Provenance
	}
	if f.Quiet {
		evidence["quiet_foreign"] = true
	}
	return marshalEvidence(evidence)
}

func nestedEvidence(evidence map[string]any, key string) map[string]any {
	if len(evidence) == 0 {
		return nil
	}
	nested, _ := evidence[key].(map[string]any)
	return nested
}

// UpsertFinding raises f, one record of its cause, in run runID.
func (s *PGStore) UpsertFinding(ctx context.Context, runID uuid.UUID, f Finding) (FindingRecord, error) {
	var action *string
	if f.RecommendedAction != "" {
		action = &f.RecommendedAction
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return FindingRecord{}, err
	}
	var pspID *uuid.UUID
	if f.PSPID != uuid.Nil {
		pspID = &f.PSPID
	}
	proposal, err := proposalColumns(f)
	if err != nil {
		return FindingRecord{}, err
	}
	row, err := findings.Raise(ctx, s.DB.Gen(ctx), findings.Observation{
		MerchantID:        tid.UUID(),
		FindingType:       string(f.Type),
		SubjectKey:        f.SubjectKey,
		Status:            string(f.Status),
		Severity:          string(f.Severity),
		RecommendedAction: action,
		Evidence:          findingEvidence(f),
		RunID:             &runID,
		PspID:             pspID,
		Change:            proposal.change,
		Source:            proposal.source,
		EvidenceDigest:    proposal.digest,
	})
	if err != nil {
		return FindingRecord{}, err
	}
	return FindingRecordFromRow(row, s.now()), nil
}

type proposalCols struct {
	change []byte
	source *string
	digest *string
}

// proposalColumns are a finding's proposal columns: a pull.* finding names
// its source (the pull plane unless it says otherwise) and carries its change
// with the change's evidence digest.
func proposalColumns(f Finding) (proposalCols, error) {
	var out proposalCols
	if !strings.HasPrefix(string(f.Type), "pull.") {
		return out, nil
	}
	source := string(f.Source)
	if source == "" {
		source = string(billing.ProposalSourcePull)
	}
	out.source = &source
	if f.Change == nil {
		return out, nil
	}
	raw, err := json.Marshal(f.Change)
	if err != nil {
		return out, fmt.Errorf("encode change: %w", err)
	}
	digest := f.Change.Digest()
	out.change, out.digest = raw, &digest
	return out, nil
}

func (s *PGStore) ListActionablePullFindings(ctx context.Context, pspID uuid.UUID) ([]FindingRecord, error) {
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return nil, scopeErr
	}
	rows, err := s.DB.Gen(ctx).ListActionablePullFindingsForPSP(ctx, gen.ListActionablePullFindingsForPSPParams{MerchantID: scopeMerchantID.UUID(), PspID: pspID})
	if err != nil {
		return nil, err
	}
	out := make([]FindingRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, FindingRecordFromRow(row, s.now()))
	}
	return out, nil
}

// autoResolveBatch bounds one auto-resolve statement: the loop still resolves
// the whole backlog, as many short transactions instead of one that holds the
// findings table for its length.
const autoResolveBatch = 1000

// AutoResolveVanished resolves the PSP's open or dismissed findings of types
// this run did not raise.
func (s *PGStore) AutoResolveVanished(ctx context.Context, pspID uuid.UUID, runID uuid.UUID, types []FindingType) (int64, error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return 0, err
	}
	names := make([]string, 0, len(types))
	for _, t := range types {
		names = append(names, string(t))
	}
	var total int64
	for {
		n, err := findings.CloseWith(ctx, s.DB.Gen(ctx), tid.UUID(), func(q *gen.Queries) ([]uuid.UUID, error) {
			return q.AutoResolveVanishedReconciliationFindings(ctx, gen.AutoResolveVanishedReconciliationFindingsParams{
				MerchantID:   tid.UUID(),
				PspID:        pspID,
				RunID:        &runID,
				FindingTypes: names,
				RowLimit:     autoResolveBatch,
			})
		})
		total += n
		if err != nil {
			return total, err
		}
		if n < autoResolveBatch {
			return total, nil
		}
	}
}

func (s *PGStore) MarkFindingVanished(ctx context.Context, id uuid.UUID) error {
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return scopeErr
	}
	_, err := findings.CloseWith(ctx, s.DB.Gen(ctx), scopeMerchantID.UUID(), func(q *gen.Queries) ([]uuid.UUID, error) {
		return q.MarkReconciliationFindingVanished(ctx, gen.MarkReconciliationFindingVanishedParams{MerchantID: scopeMerchantID.UUID(), ID: id})
	})
	return err
}

func (s *PGStore) MarkFindingAutoFixed(ctx context.Context, id uuid.UUID, resolutionEvidence map[string]any) error {
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return scopeErr
	}
	_, err := findings.CloseWith(ctx, s.DB.Gen(ctx), scopeMerchantID.UUID(), func(q *gen.Queries) ([]uuid.UUID, error) {
		return q.MarkReconciliationFindingAutoFixed(ctx, gen.MarkReconciliationFindingAutoFixedParams{
			MerchantID:         scopeMerchantID.UUID(),
			ID:                 id,
			ResolutionEvidence: marshalEvidence(resolutionEvidence),
		})
	})
	return err
}

// GetFinding reads one finding with what its records say.
func (s *PGStore) GetFinding(ctx context.Context, id uuid.UUID) (FindingRecord, error) {
	row, err := s.DB.Gen(ctx).GetReconciliationFinding(ctx, id)
	if err != nil {
		return FindingRecord{}, err
	}
	recs := []FindingRecord{FindingRecordFromRow(row, s.now())}
	err = Tally(ctx, s.DB.Gen(ctx), row.MerchantID, recs)
	return recs[0], err
}

// Tally reads what the records of recs say now: each one's open count and
// latest record, and an open cause finding's waiting work (blocks.Current).
func Tally(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, recs []FindingRecord) error {
	if len(recs) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(recs))
	for i, rec := range recs {
		ids[i] = rec.ID
	}
	rows, err := q.TallyFindingRecords(ctx, gen.TallyFindingRecordsParams{MerchantID: merchantID, FindingIds: ids})
	if err != nil {
		return fmt.Errorf("tally finding records: %w", err)
	}
	byID := make(map[uuid.UUID]gen.TallyFindingRecordsRow, len(rows))
	for _, row := range rows {
		if row.FindingID != nil {
			byID[*row.FindingID] = row
		}
	}
	for i := range recs {
		t := byID[recs[i].ID]
		recs[i].SubjectCount, recs[i].SubjectKey = t.OpenRecords, t.LastSubjectKey
		if recs[i].ResolvedAt != nil {
			continue
		}
		if recs[i].Evidence, err = blocks.Current(ctx, q, merchantID, string(recs[i].Type), recs[i].CauseKey, recs[i].Evidence); err != nil {
			return fmt.Errorf("finding %s: %w", recs[i].ID, err)
		}
	}
	return nil
}

// Gauge type sets: named counts over open findings, one per error category.
// FindingAccessUnjustified is live product access whose source is proven
// absent or reversed: the freeloader the DERIVE sweep reports.
const FindingAccessUnjustified = "derive.access.unjustified"

// Extend the sets here, not the queries, when a type joins a gauge.
var (
	// OrphanedFindingTypes: paying without access (money collected,
	// entitlement absent or wrongly revoked). derive.subscription.missing is
	// auto-repaired in the same sweep and never sits open, so only the
	// admin-side derive.grant.missing counts.
	OrphanedFindingTypes = []string{
		"derive.grant.missing",
	}
	// FreeloaderFindingTypes: access without paying, whose source is proven
	// absent or reversed (stale is not freeloading). derive.grant_effect.mismatch
	// (revoke direction) is auto-repaired in the same sweep, so it is not here.
	FreeloaderFindingTypes = []string{
		FindingAccessUnjustified,
	}
	// DuplicateCoverageFindingTypes: DOUBLE-BILLED — the same (customer,
	// product) holding overlapping paid coverage twice.
	DuplicateCoverageFindingTypes = []string{
		"consistency.duplicate.ownership",
		"consistency.duplicate.provider_charge",
		string(FindingDuplicateSubscriptions),
	}
)

// QueueFilter narrows the operator work list. Empty Status = open findings
// only (reconcile_required | requires_review). Class selects the types
// listed: issues unless Type names some; Type is one type or a prefix ending
// in "*".
type QueueFilter struct {
	// IDs, when not nil, reads those findings instead, in one page.
	IDs            []uuid.UUID
	Class          findings.Class
	Severity       string
	Type           string
	Status         string
	PSPID          *uuid.UUID
	IncludeSnoozed bool
	Page           billing.PageRequest
}

// queueTypes are the finding types a filter lists.
func (f QueueFilter) queueTypes() []string {
	var out []string
	for _, spec := range findings.Specs() {
		switch {
		case f.Class != "" && spec.Class != f.Class:
		case f.Class == "" && f.Type == "" && spec.Class != findings.ClassIssue:
		case f.Type == "":
			out = append(out, spec.Type)
		default:
			if prefix, ok := strings.CutSuffix(f.Type, "*"); ok && strings.HasPrefix(spec.Type, prefix) || spec.Type == f.Type {
				out = append(out, spec.Type)
			}
		}
	}
	return out
}

// ListQueueFindings pages the operator work list: most severe first, then
// oldest.
func (s *PGStore) ListQueueFindings(ctx context.Context, filter QueueFilter) (billing.ListPage[FindingRecord], error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[FindingRecord]{}, err
	}
	if filter.IDs != nil {
		rows, err := s.DB.Gen(ctx).ListReconciliationFindingsByIDs(ctx, gen.ListReconciliationFindingsByIDsParams{MerchantID: tid.UUID(), Ids: filter.IDs})
		if err != nil {
			return billing.ListPage[FindingRecord]{}, err
		}
		var page billing.ListPage[FindingRecord]
		for _, row := range rows {
			page.Items = append(page.Items, FindingRecordFromRow(row, s.now()))
		}
		return page, Tally(ctx, s.DB.Gen(ctx), tid.UUID(), page.Items)
	}
	limit, err := pagination.Limit(filter.Page)
	if err != nil {
		return billing.ListPage[FindingRecord]{}, err
	}
	var after queuePosition
	present, err := pagination.Decode(filter.Page.Cursor, &after)
	if err != nil {
		return billing.ListPage[FindingRecord]{}, err
	}
	params := gen.ListFindingQueueParams{MerchantID: tid.UUID(), FindingTypes: filter.queueTypes(), PspID: filter.PSPID,
		IncludeSnoozed: filter.IncludeSnoozed, Now: s.now(), RowLimit: pagination.Fetch(limit)}
	if present {
		params.AfterRank, params.AfterAt, params.AfterID = &after.Rank, &after.At, &after.ID
	}
	if filter.Status != "" {
		params.Status = &filter.Status
	}
	if filter.Severity != "" {
		params.Severity = &filter.Severity
	}
	rows, err := s.DB.Gen(ctx).ListFindingQueue(ctx, params)
	if err != nil {
		return billing.ListPage[FindingRecord]{}, err
	}
	out := make([]FindingRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, FindingRecordFromRow(row, s.now()))
	}
	page := pagination.Cut(out, limit, func(f FindingRecord) any {
		return queuePosition{Rank: severityRank(f.Severity), At: f.CreatedAt, ID: f.ID}
	})
	return page, Tally(ctx, s.DB.Gen(ctx), tid.UUID(), page.Items)
}

func (s *PGStore) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC() //openrails:clock default when no clock is supplied
}

// Clock is the store's now.
func (s *PGStore) Clock() time.Time { return s.now() }

// FindingSubjectEvidence is the evidence of one open record of a finding.
func (s *PGStore) FindingSubjectEvidence(ctx context.Context, id uuid.UUID, subject string) (map[string]any, error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	row, err := s.DB.Gen(ctx).GetOpenFindingSubject(ctx, gen.GetOpenFindingSubjectParams{MerchantID: tid.UUID(), FindingID: id, SubjectKey: subject})
	if err != nil {
		return nil, err
	}
	return unmarshalEvidence(row.Evidence), nil
}

// ClearFindingSubject clears one record of a finding a person resolved; the
// finding closes with its last, as theirs.
func (s *PGStore) ClearFindingSubject(ctx context.Context, f FindingRecord, subject, actor, notes string) error {
	_, err := findings.ClearByPerson(ctx, s.DB.Gen(ctx), f.MerchantID, string(f.Type), subject, actor, notes)
	return err
}

// DismissFindingSubject closes one open record of f as the person's; its
// subject seen again raises nothing. It answers whether the record was open.
func (s *PGStore) DismissFindingSubject(ctx context.Context, f FindingRecord, subject, actor, notes string) (bool, error) {
	return findings.Dismiss(ctx, s.DB.Gen(ctx), f.MerchantID, f.ID, subject, actor, notes)
}

// FindingSubject is one record a finding's cause affects.
type FindingSubject struct {
	SubjectKey string
	Evidence   map[string]any
	LastSeenAt time.Time
	ClearedAt  *time.Time
	CreatedAt  time.Time
	// DismissedAt: a person dismissed it (DismissedBy).
	DismissedAt *time.Time
	DismissedBy *string
}

// ListFindingSubjects pages the records a finding's cause affects, the open
// ones unless includeCleared, in key order.
func (s *PGStore) ListFindingSubjects(ctx context.Context, id uuid.UUID, includeCleared bool, page billing.PageRequest) (billing.ListPage[FindingSubject], error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[FindingSubject]{}, err
	}
	limit, err := pagination.Limit(page)
	if err != nil {
		return billing.ListPage[FindingSubject]{}, err
	}
	var after string
	if _, err := pagination.Decode(page.Cursor, &after); err != nil {
		return billing.ListPage[FindingSubject]{}, err
	}
	rows, err := s.DB.Gen(ctx).ListFindingSubjects(ctx, gen.ListFindingSubjectsParams{MerchantID: tid.UUID(), FindingID: id,
		IncludeCleared: includeCleared, After: after, RowLimit: pagination.Fetch(limit)})
	if err != nil {
		return billing.ListPage[FindingSubject]{}, err
	}
	out := make([]FindingSubject, 0, len(rows))
	for _, row := range rows {
		out = append(out, FindingSubject{SubjectKey: row.SubjectKey, Evidence: unmarshalEvidence(row.Evidence),
			LastSeenAt: row.LastSeenAt, ClearedAt: row.ClearedAt, CreatedAt: row.CreatedAt, DismissedAt: row.DismissedAt, DismissedBy: row.DismissedBy})
	}
	return pagination.Cut(out, limit, func(f FindingSubject) any { return f.SubjectKey }), nil
}

// FindingsNeedingAttention counts what the bell counts: open issues that need
// a person, unacknowledged and not snoozed; urgent are critical or high.
func (s *PGStore) FindingsNeedingAttention(ctx context.Context) (total, urgent int64, err error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return 0, 0, err
	}
	row, err := s.DB.Gen(ctx).CountFindingsNeedingAttention(ctx, gen.CountFindingsNeedingAttentionParams{
		MerchantID: tid.UUID(), FindingTypes: findings.TypesOf(findings.ClassIssue), Now: s.now()})
	return row.Total, row.Urgent, err
}

// AcknowledgeFindings acknowledges the current episode of the open findings
// named: they leave the bell and alert no more this episode.
func (s *PGStore) AcknowledgeFindings(ctx context.Context, ids []uuid.UUID, actor string) ([]FindingRecord, error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Gen(ctx).AcknowledgeFindings(ctx, gen.AcknowledgeFindingsParams{Now: s.now(), Actor: actor, MerchantID: tid.UUID(), Ids: ids})
	if err != nil {
		return nil, err
	}
	recs := recordsOf(rows, s.now())
	return recs, Tally(ctx, s.DB.Gen(ctx), tid.UUID(), recs)
}

// SnoozeFindings snoozes the current episode of the open findings named until
// a time (nil wakes them): hidden until then, unless one grows graver or
// opens again.
func (s *PGStore) SnoozeFindings(ctx context.Context, ids []uuid.UUID, until *time.Time, actor string) ([]FindingRecord, error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Gen(ctx).SnoozeFindings(ctx, gen.SnoozeFindingsParams{Until: until, Actor: actor, Now: s.now(), MerchantID: tid.UUID(), Ids: ids})
	if err != nil {
		return nil, err
	}
	recs := recordsOf(rows, s.now())
	return recs, Tally(ctx, s.DB.Gen(ctx), tid.UUID(), recs)
}

func recordsOf(rows []gen.BillingOperatorFinding, now time.Time) []FindingRecord {
	out := make([]FindingRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, FindingRecordFromRow(row, now))
	}
	return out
}

// queuePosition is the findings queue's keyset: severity rank, then age.
type queuePosition struct {
	Rank int32     `json:"r"`
	At   time.Time `json:"t"`
	ID   uuid.UUID `json:"i"`
}

// severityRank orders the queue as its query does: critical first.
func severityRank(s Severity) int32 {
	switch s {
	case SeverityCritical:
		return 0
	case SeverityHigh:
		return 1
	case SeverityMedium:
		return 2
	}
	return 3
}

// RaisedFinding is one record of a cause, raised outside a run: it needs a
// person. CauseKey names the cause when its type's is a named one.
type RaisedFinding struct {
	Type       FindingType
	CauseKey   string
	SubjectKey string
	// PSPID names the PSP the finding is about, when it is about one.
	PSPID *uuid.UUID
	// Severity escalates the record above its type's severity.
	Severity          Severity
	RecommendedAction string
	Evidence          map[string]any
}

// RaiseFinding opens, or observes again, a finding raised outside a run.
func (s *PGStore) RaiseFinding(ctx context.Context, f RaisedFinding) (FindingRecord, error) {
	var action *string
	if f.RecommendedAction != "" {
		action = &f.RecommendedAction
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return FindingRecord{}, err
	}
	row, err := findings.Raise(ctx, s.DB.Gen(ctx), findings.Observation{
		MerchantID: tid.UUID(), FindingType: string(f.Type), CauseKey: f.CauseKey, SubjectKey: f.SubjectKey, Severity: string(f.Severity),
		Status: string(FindingStatusRequiresReview), RecommendedAction: action, Evidence: marshalEvidence(f.Evidence), PspID: f.PSPID,
	})
	if err != nil {
		return FindingRecord{}, err
	}
	return FindingRecordFromRow(row, s.now()), nil
}

// ResolveRaisedFinding clears a record that recovered; its finding closes
// with its last record.
func (s *PGStore) ResolveRaisedFinding(ctx context.Context, findingType FindingType, subjectKey string) error {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	_, err = findings.Clear(ctx, s.DB.Gen(ctx), tid.UUID(), string(findingType), subjectKey)
	return err
}

// ResolveFindingFixed marks an OPEN finding fixed/admin_fixed with operator
// notes, attribution and execution evidence (evidence.resolution). Returns
// false when the finding was not open.
func (s *PGStore) ResolveFindingFixed(ctx context.Context, id uuid.UUID, notes, resolvedBy string, resolutionEvidence map[string]any) (bool, error) {
	var notesPtr *string
	if notes != "" {
		notesPtr = &notes
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	n, err := findings.CloseWith(ctx, s.DB.Gen(ctx), mid.UUID(), func(q *gen.Queries) ([]uuid.UUID, error) {
		return q.AdminResolveReconciliationFinding(ctx, gen.AdminResolveReconciliationFindingParams{
			ID:                 id,
			OperatorNotes:      notesPtr,
			ResolvedBy:         &resolvedBy,
			ResolutionEvidence: marshalEvidence(resolutionEvidence),
		})
	})
	return n > 0, err
}

// AppendFindingNotes appends an execution-failure note to an OPEN finding
// (partial failure: the finding stays open, never half-marked fixed).
func (s *PGStore) AppendFindingNotes(ctx context.Context, id uuid.UUID, note string) error {
	_, err := s.DB.Gen(ctx).AppendReconciliationFindingNotes(ctx, gen.AppendReconciliationFindingNotesParams{
		ID:   id,
		Note: note,
	})
	return err
}

// FindingRecordFromRow reads row as of now: a snooze shows until it ends.
// Its count and latest record are its records' (Tally).
func FindingRecordFromRow(row gen.BillingOperatorFinding, now time.Time) FindingRecord {
	evidence := unmarshalEvidence(row.Evidence)
	provider, _ := evidence["provider"].(string)
	if row.Rail != nil {
		provider = *row.Rail
	}
	requiresReview := findings.NeedsPerson(row)
	rec := FindingRecord{
		ID:             row.ID,
		MerchantID:     row.MerchantID,
		Provider:       Provider(provider),
		Type:           FindingType(row.FindingType),
		CauseKey:       row.CauseKey,
		Severity:       Severity(row.Severity),
		Status:         FindingStatus(findings.Status(row)),
		RequiresReview: requiresReview,
		RequiresAdmin:  requiresReview,
		Evidence:       evidence,
		LocalEvidence:  nestedEvidence(evidence, "local"),
		RemoteEvidence: nestedEvidence(evidence, "remote"),
		IntentEvidence: nestedEvidence(evidence, "intent"),
		ResolutionEvid: nestedEvidence(evidence, "resolution"),
		LastSeenRun:    row.LastSeenRun,
		LastSeenAt:     row.LastSeenAt,
		ResolvedAt:     row.ResolvedAt,
		CreatedAt:      row.CreatedAt,
		UpdatedAt:      row.UpdatedAt,
		Episode:        row.Episode,
		OpenedAt:       row.OpenedAt,
		ApprovalRunID:  row.ApprovalRunID,
		ImportID:       row.ImportID,

		PSPID: row.PspID,
	}
	if row.RecommendedAction != nil {
		rec.RecommendedAction = *row.RecommendedAction
	}
	if row.Resolution != nil {
		rec.Resolution = *row.Resolution
	}
	if row.ResolvedBy != nil {
		rec.ResolvedBy = *row.ResolvedBy
	}
	if row.OperatorNotes != nil {
		rec.Notes = *row.OperatorNotes
	}
	if row.NotifiedEpisode != nil && *row.NotifiedEpisode == row.Episode {
		rec.NotifiedAt = row.NotifiedAt
	}
	if findings.Acknowledged(row) {
		rec.AcknowledgedAt = row.AcknowledgedAt
		if row.AcknowledgedBy != nil {
			rec.AcknowledgedBy = *row.AcknowledgedBy
		}
	}
	if findings.Snoozed(row, now) {
		rec.SnoozedUntil = row.SnoozedUntil
	}
	if row.Source != nil {
		rec.Source = *row.Source
	}
	if row.EvidenceDigest != nil {
		rec.EvidenceDigest = *row.EvidenceDigest
	}
	if change, err := DecodeChange(row.Change); err == nil {
		rec.Change = change
	}
	return rec
}
