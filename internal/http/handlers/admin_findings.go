package handlers

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/findings"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Findings are the operator queue, one per cause: these endpoints list them
// and the records each affects, count what the bell shows, acknowledge or
// snooze episodes in bulk, and resolve one at a time (approve runs a
// structured recommendation; resolve closes the episode). Approving in bulk
// is not offered: bulk destructive operations are what the destructive-action
// breaker guards against.

func findingsStore(r *httprequest.Request) (*reconcile.PGStore, bool) {
	if r.State == nil || r.State.DB == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "findings ledger unavailable")
		return nil, false
	}
	store := &reconcile.PGStore{DB: r.State.DB}
	if r.Clock != nil {
		store.Now = r.Clock.Now
	}
	return store, true
}

// findingView is a finding as the admin API answers it.
func findingView(rec reconcile.FindingRecord) billing.Finding { return rec.View() }

// AdminListFindings handles GET /v1/merchant/findings: the operator work
// list, open findings by default, most severe first, then oldest.
func AdminListFindings(r *httprequest.Request) {
	store, ok := findingsStore(r)
	if !ok {
		return
	}
	var q billing.FindingListParams
	if !bindList(r, &q, &q.PageRequest) {
		return
	}
	ids, ok := listIDs(r, q.IDs)
	if !ok {
		return
	}
	class := findings.Class(strings.TrimSpace(string(q.Class)))
	switch class {
	case "", findings.ClassIssue, findings.ClassInfo, findings.ClassProposal:
	default:
		r.APIError(api.Coded(billing.CodeInvalidParam, `class must be "issue", "info" or "proposal"`).WithParam("class"))
		return
	}
	filter := reconcile.QueueFilter{
		IDs: uuidutil.Of(ids), Class: class, Severity: strings.TrimSpace(q.Severity), Type: strings.TrimSpace(q.Type),
		Status: strings.TrimSpace(string(q.Status)), IncludeSnoozed: q.IncludeSnoozed, Page: q.PageRequest,
	}
	if !q.PSPID.IsZero() {
		psp := q.PSPID.UUID()
		filter.PSPID = &psp
	}
	items, err := store.ListQueueFindings(r.Request.Context(), filter)
	if err != nil {
		writeRefusal(r, err, "list findings failed")
		return
	}
	r.SuccessJSON(pagination.Map(items, findingView))
}

// AdminGetFinding handles GET /v1/merchant/findings/{id}.
func AdminGetFinding(r *httprequest.Request) {
	store, ok := findingsStore(r)
	if !ok {
		return
	}
	id, ok := pathID(r, billing.ParseFindingID)
	if !ok {
		return
	}
	finding, err := store.GetFinding(r.Request.Context(), id.UUID())
	if errors.Is(err, pgx.ErrNoRows) {
		r.ErrorCode(billing.CodeResourceNotFound, "")
		return
	}
	if err != nil {
		r.InternalError("load finding failed", err)
		return
	}
	r.SuccessJSON(findingView(finding))
}

// AdminListFindingSubjects handles GET /v1/merchant/findings/{id}/subjects:
// the records a finding's cause affects, the open ones unless
// include_cleared, in key order.
func AdminListFindingSubjects(r *httprequest.Request) {
	store, ok := findingsStore(r)
	if !ok {
		return
	}
	id, ok := pathID(r, billing.ParseFindingID)
	if !ok {
		return
	}
	var q billing.FindingSubjectListParams
	if !bindList(r, &q, &q.PageRequest) {
		return
	}
	if _, err := store.GetFinding(r.Request.Context(), id.UUID()); errors.Is(err, pgx.ErrNoRows) {
		r.ErrorCode(billing.CodeResourceNotFound, "")
		return
	} else if err != nil {
		r.InternalError("load finding failed", err)
		return
	}
	page, err := store.ListFindingSubjects(r.Request.Context(), id.UUID(), q.IncludeCleared, q.PageRequest)
	if err != nil {
		writeRefusal(r, err, "list finding subjects failed")
		return
	}
	r.SuccessJSON(pagination.Map(page, reconcile.FindingSubject.View))
}

// AdminFindingSummary handles GET /v1/merchant/findings/summary: what the
// bell counts.
func AdminFindingSummary(r *httprequest.Request) {
	store, ok := findingsStore(r)
	if !ok {
		return
	}
	total, urgent, err := store.FindingsNeedingAttention(r.Request.Context())
	if err != nil {
		r.InternalError("count findings failed", err)
		return
	}
	r.SuccessJSON(billing.FindingSummary{NeedsAttention: total, Urgent: urgent})
}

// AdminAcknowledgeFindings handles POST /v1/merchant/findings/acknowledge:
// the current episode of each open finding named, all its records.
func AdminAcknowledgeFindings(r *httprequest.Request) {
	store, ok := findingsStore(r)
	if !ok {
		return
	}
	var req billing.AcknowledgeFindingsParams
	if !r.BindJSON(&req) {
		return
	}
	ids, ok := findingBatch(r, req.IDs)
	if !ok {
		return
	}
	recs, err := store.AcknowledgeFindings(r.Request.Context(), ids, resolveActorIdentity(r))
	if err != nil {
		r.InternalError("acknowledge findings failed", err)
		return
	}
	r.SuccessJSON(findingResults(recs))
}

// AdminSnoozeFindings handles POST /v1/merchant/findings/snooze: the current
// episode of each open finding named, until a time (null wakes them).
func AdminSnoozeFindings(r *httprequest.Request) {
	store, ok := findingsStore(r)
	if !ok {
		return
	}
	var req billing.SnoozeFindingsParams
	if !r.BindJSON(&req) {
		return
	}
	ids, ok := findingBatch(r, req.IDs)
	if !ok {
		return
	}
	if req.Until != nil && !req.Until.After(store.Clock()) {
		r.APIError(api.Coded(billing.CodeInvalidParam, "until must be in the future, or null to wake them").WithParam("until"))
		return
	}
	recs, err := store.SnoozeFindings(r.Request.Context(), ids, req.Until, resolveActorIdentity(r))
	if err != nil {
		r.InternalError("snooze findings failed", err)
		return
	}
	r.SuccessJSON(findingResults(recs))
}

// findingBatch is a bulk action's 1 to billing.MaxBatchItems findings.
func findingBatch(r *httprequest.Request, ids []billing.FindingID) ([]uuid.UUID, bool) {
	if !batchItems(r, len(ids), billing.MaxBatchItems) {
		return nil, false
	}
	unique, ok := uniqueIDs(r, "ids", ids)
	return uuidutil.Of(unique), ok
}

func findingResults(recs []reconcile.FindingRecord) billing.FindingResults {
	out := billing.FindingResults{Findings: make([]billing.Finding, 0, len(recs))}
	for _, rec := range recs {
		out.Findings = append(out.Findings, findingView(rec))
	}
	return out
}

func findingIsOpen(f reconcile.FindingRecord) bool {
	return f.Status == reconcile.FindingStatusRequiresReview ||
		f.Status == reconcile.FindingStatusReconcileRequired
}

// resolveActorIdentity is the stamped resolved_by: the authorized staff
// member's id, person or machine.
func resolveActorIdentity(r *httprequest.Request) string {
	if staff, ok := r.Staff(); ok {
		return staff.Subject
	}
	return "unknown"
}

// AdminResolveFinding resolves one finding: approve runs the recommendation
// of the finding, or of one record of it (subject_key), with params merged
// with override_params, and marks it fixed or clears the record; resolve
// closes the episode (a person handled its cause); dismiss closes one record
// as the person's, never raised again. A failed run leaves the
// finding open with the error in its notes; the next sweep re-measures, so a
// fix that did not take reopens by re-detection. A pull.* finding is a
// proposal, resolved only through internal/proposals. Approving a
// recommendation that acts on a customer's money or access also needs what
// its own staff routes need (FindingActionRoutes), asked of can.
//
//	POST /v1/merchant/findings/{id}/resolve
func AdminResolveFinding(can StaffCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) { resolveFinding(r, can) }
}

func resolveFinding(r *httprequest.Request, can StaffCan) {
	store, ok := findingsStore(r)
	if !ok {
		return
	}
	ctx := r.Request.Context()
	id, ok := pathID(r, billing.ParseFindingID)
	if !ok {
		return
	}
	var req billing.ResolveFindingParams
	if !r.BindJSON(&req) {
		return
	}
	outcome := billing.FindingOutcome(strings.ToLower(strings.TrimSpace(string(req.Outcome))))
	if outcome != billing.FindingApprove && outcome != billing.FindingResolve && outcome != billing.FindingDismiss {
		r.APIError(api.Coded(billing.CodeInvalidParam, `outcome must be "approve", "resolve" or "dismiss"`).WithParam("outcome"))
		return
	}
	if outcome == billing.FindingDismiss && strings.TrimSpace(req.SubjectKey) == "" {
		r.APIError(api.Coded(billing.CodeInvalidParam, "dismiss names the record it closes").WithParam("subject_key"))
		return
	}
	notes := strings.TrimSpace(req.Notes)

	finding, err := store.GetFinding(ctx, id.UUID())
	if errors.Is(err, pgx.ErrNoRows) {
		r.ErrorCode(billing.CodeResourceNotFound, "")
		return
	}
	if err != nil {
		r.InternalError("load finding failed", err)
		return
	}
	if strings.HasPrefix(string(finding.Type), "pull.") {
		r.ErrorCode(billing.CodeFindingRequiresMerchantConfig, "a pull.* finding is a proposal: approve or dismiss it as one")
		return
	}
	if string(finding.Type) == blocks.Breaker("").FindingType() {
		r.ErrorCode(billing.CodePermissionRequired, "destructive incidents require explicit operator clearance")
		return
	}
	// Kept provider facts are not resolved away: their cause's fix places
	// them, and one is discarded only as a person's dismissal saying why.
	if spec, ok := findings.Lookup(string(finding.Type)); ok && spec.Kept {
		if outcome != billing.FindingDismiss {
			r.ErrorCode(billing.CodeFindingNotActionable, "its records are provider facts no read restores: fix their cause, or discard one by dismissing it with notes saying why")
			return
		}
		if notes == "" {
			r.APIError(api.Coded(billing.CodeInvalidParam, "discarding a kept provider fact says why").WithParam("notes"))
			return
		}
	}
	if !findingIsOpen(finding) {
		r.ErrorCode(billing.CodeResourceConflict, "finding already resolved (status="+string(finding.Status)+", resolution="+finding.Resolution+")")
		return
	}
	execution, ok := resolveFindingOutcome(r, store, finding, string(outcome), strings.TrimSpace(req.SubjectKey), notes, req.OverrideParams, can)
	if !ok {
		return
	}
	updated, err := store.GetFinding(ctx, id.UUID())
	if err != nil {
		r.InternalError("finding resolved but failed to reload", err)
		return
	}
	if execution == nil {
		execution = map[string]any{}
	}
	r.SuccessJSON(billing.FindingResolution{Finding: findingView(updated), Execution: execution})
}

// resolveFindingOutcome resolves one open finding's episode, or approves the
// recommendation of the finding or of one of its records (subject), returning
// the completed execution effects; on a refusal it has answered.
func resolveFindingOutcome(r *httprequest.Request, store *reconcile.PGStore, finding reconcile.FindingRecord, outcome, subject, notes string, overrideParams json.RawMessage, can StaffCan) (map[string]any, bool) {
	ctx := r.Request.Context()
	id := finding.ID
	actor := resolveActorIdentity(r)
	if outcome == string(billing.FindingDismiss) {
		dismissed, err := store.DismissFindingSubject(ctx, finding, subject, actor, notes)
		if err != nil {
			r.InternalError("failed to dismiss the finding's record", err)
			return nil, false
		}
		if !dismissed {
			r.APIError(api.Coded(billing.CodeInvalidParam, "the finding holds no open record "+subject).WithParam("subject_key"))
			return nil, false
		}
		return nil, true
	}
	if outcome == string(billing.FindingResolve) {
		okRow, err := store.ResolveFindingFixed(ctx, id, notes, actor, nil)
		if err != nil {
			r.InternalError("failed to resolve finding", err)
			return nil, false
		}
		if !okRow {
			r.ErrorCode(billing.CodeResourceConflict, "finding is no longer open")
			return nil, false
		}
		return nil, true
	}

	// approve: mechanical execution requires a structured recommendation, the
	// finding's or the named record's.
	evidence := finding.Evidence
	if subject != "" {
		record, err := store.FindingSubjectEvidence(ctx, id, subject)
		if errors.Is(err, pgx.ErrNoRows) {
			r.APIError(api.Coded(billing.CodeInvalidParam, "the finding holds no open record "+subject).WithParam("subject_key"))
			return nil, false
		}
		if err != nil {
			r.InternalError("load finding record failed", err)
			return nil, false
		}
		evidence = record
	}
	rec, hasRec := recommend.FromEvidence(evidence)
	if !hasRec {
		r.ErrorCode(billing.CodeFindingNotActionable, "")
		return nil, false
	}
	keys, known := FindingActionRoutes[rec.Action]
	if !known {
		r.ErrorCode(billing.CodeFindingNotActionable, "the recommendation names an action this version does not authorize")
		return nil, false
	}
	if err := staffCanAll(r, can, keys, 1); err != nil {
		refuseStaffCan(r, err)
		return nil, false
	}
	overrides, err := recommend.DecodeParams(overrideParams)
	var params map[string]any
	if err == nil {
		params, err = recommend.ApplyOverrides(rec.Params, overrides)
	}
	if err != nil {
		r.APIError(api.Coded(billing.CodeInvalidParam, "invalid override_params: "+err.Error()).WithParam("override_params"))
		return nil, false
	}
	execution, execErr := executeFindingAction(r, finding, rec.Action, params, notes)
	if execErr != nil {
		// PARTIAL FAILURE: the finding stays OPEN; the error (plus whatever
		// completed — the compensation state) is appended to operator notes.
		note := "approve by " + actor + " failed: " + execErr.Error()
		if len(execution) > 0 {
			note += " (completed: " + compactJSON(execution) + ")"
		}
		if nerr := store.AppendFindingNotes(ctx, id, note); nerr != nil {
			r.InternalError("execution failed and the failure note could not be recorded", errors.Join(execErr, nerr))
			return nil, false
		}
		setRetryAfter(r, execErr)
		r.APIError(findingActionRefusal(execErr))
		return nil, false
	}
	if subject != "" {
		// One record approved: it clears; the finding closes with its last.
		if err := store.ClearFindingSubject(ctx, finding, subject, actor, notes); err != nil {
			r.InternalError("recommendation executed but its record could not be cleared", err)
			return nil, false
		}
		return execution, true
	}
	okRow, err := store.ResolveFindingFixed(ctx, id, notes, actor, execution)
	if err != nil {
		r.InternalError("recommendation executed but finding could not be marked fixed", err)
		return nil, false
	}
	if !okRow {
		r.ErrorCode(billing.CodeResourceConflict, "recommendation executed but the finding was no longer open")
		return nil, false
	}
	return execution, true
}
