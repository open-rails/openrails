package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Incidents are the merchant's problems, and with a root: permission the
// deployment's: these endpoints list them and their items and let a person
// acknowledge, snooze, dismiss (with why) or resolve one. Resolving with
// Approve runs its structured recommendation first. A pull.* incident is a
// proposal, approved or dismissed as one.

// RootCan answers whether the request's caller holds the root: twin of its
// route's permission, in the root scope: the deployment's incidents are its
// alone. The in-process host does.
type RootCan func(r *httprequest.Request) error

func incidentNow(r *httprequest.Request) time.Time {
	if r.Clock != nil {
		return r.Clock.Now().UTC()
	}
	return time.Now().UTC() //openrails:clock default when no clock is supplied
}

// incidentScope is whose incidents the request reads: the merchant's, or with
// deployment the deployment's (uuid.Nil), which needs root; it has answered
// when it returns false.
func incidentScope(r *httprequest.Request, root RootCan, deployment bool) (uuid.UUID, bool) {
	if r.State == nil || r.State.DB == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "incidents unavailable")
		return uuid.Nil, false
	}
	if deployment {
		if err := root(r); err != nil {
			refuseStaffCan(r, err)
			return uuid.Nil, false
		}
		return uuid.Nil, true
	}
	mid, err := merchant.Require(r.Request.Context())
	if err != nil {
		r.InternalError("incidents: no merchant bound", err)
		return uuid.Nil, false
	}
	return mid.UUID(), true
}

// loadIncident reads the {id} incident: the merchant's, else the
// deployment's when the caller holds root. Another's is not found.
func loadIncident(r *httprequest.Request, root RootCan) (gen.BillingIncident, uuid.UUID, bool) {
	id, ok := pathID(r, billing.ParseIncidentID)
	if !ok {
		return gen.BillingIncident{}, uuid.Nil, false
	}
	mid, ok := incidentScope(r, root, false)
	if !ok {
		return gen.BillingIncident{}, uuid.Nil, false
	}
	ctx := r.Request.Context()
	q := r.State.DB.Gen(ctx)
	row, err := q.GetIncident(ctx, gen.GetIncidentParams{ID: id.UUID(), MerchantID: &mid})
	if errors.Is(err, pgx.ErrNoRows) && root(r) == nil {
		mid = uuid.Nil
		row, err = q.GetIncident(ctx, gen.GetIncidentParams{ID: id.UUID()})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		r.ErrorCode(billing.CodeResourceNotFound, "")
		return row, mid, false
	}
	if err != nil {
		r.InternalError("load incident failed", err)
		return row, mid, false
	}
	return row, mid, true
}

// views are rows as the API answers them, what an open hold holds counted
// now.
func views(ctx context.Context, q *gen.Queries, rows []gen.BillingIncident, now time.Time) ([]billing.Incident, error) {
	return incidents.Views(ctx, q, rows, now)
}

// incidentPosition is the list's keyset: severity rank, then age.
type incidentPosition struct {
	Rank int32     `json:"r"`
	At   time.Time `json:"t"`
	ID   uuid.UUID `json:"i"`
}

// ListIncidents handles GET /v1/merchant/incidents: open incidents unless a
// state is named, most severe first, then oldest.
func ListIncidents(root RootCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) {
		var p billing.IncidentListParams
		if !bindList(r, &p, &p.PageRequest) {
			return
		}
		switch p.Scope {
		case "", billing.IncidentScopeMerchant, billing.IncidentScopeDeployment:
		default:
			r.APIError(api.Coded(billing.CodeInvalidParam, `scope must be "merchant" or "deployment"`).WithParam("scope"))
			return
		}
		switch p.State {
		case "", billing.IncidentOpen, billing.IncidentResolved, billing.IncidentDismissed:
		default:
			r.APIError(api.Coded(billing.CodeInvalidParam, `state must be "open", "resolved" or "dismissed"`).WithParam("state"))
			return
		}
		ids, ok := listIDs(r, p.IDs)
		if !ok {
			return
		}
		mid, ok := incidentScope(r, root, p.Scope == billing.IncidentScopeDeployment)
		if !ok {
			return
		}
		ctx, now := r.Request.Context(), incidentNow(r)
		q := r.State.DB.Gen(ctx)
		if ids != nil {
			rows, err := q.ListIncidentsByIDs(ctx, gen.ListIncidentsByIDsParams{Ids: uuidutil.Of(ids), MerchantID: scopeOf(mid)})
			if err != nil {
				r.InternalError("list incidents failed", err)
				return
			}
			out, err := views(ctx, q, rows, now)
			if err != nil {
				r.InternalError("list incidents failed", err)
				return
			}
			r.SuccessJSON(billing.ListPage[billing.Incident]{Items: out})
			return
		}
		limit, err := pagination.Limit(p.PageRequest)
		if err != nil {
			writeRefusal(r, err, "list incidents failed")
			return
		}
		var after incidentPosition
		present, err := pagination.Decode(p.Cursor, &after)
		if err != nil {
			writeRefusal(r, err, "list incidents failed")
			return
		}
		var afterRank *int32
		var afterAt *time.Time
		var afterID *uuid.UUID
		if present {
			afterRank, afterAt, afterID = &after.Rank, &after.At, &after.ID
		}
		state, typ, severity := optional(string(p.State)), optional(strings.TrimSpace(p.Type)), optional(strings.TrimSpace(p.Severity))
		var rows []gen.BillingIncident
		if mid == uuid.Nil {
			rows, err = q.ListDeploymentIncidents(ctx, gen.ListDeploymentIncidentsParams{State: state, Type: typ, Severity: severity,
				IncludeSnoozed: p.IncludeSnoozed, Now: now, AfterRank: afterRank, AfterAt: afterAt, AfterID: afterID, RowLimit: pagination.Fetch(limit)})
		} else {
			params := gen.ListIncidentsParams{MerchantID: mid, State: state, Type: typ, Severity: severity,
				IncludeSnoozed: p.IncludeSnoozed, Now: now, AfterRank: afterRank, AfterAt: afterAt, AfterID: afterID, RowLimit: pagination.Fetch(limit)}
			if !p.PSPID.IsZero() {
				psp := p.PSPID.UUID()
				params.PspID = &psp
			}
			rows, err = q.ListIncidents(ctx, params)
		}
		if err != nil {
			r.InternalError("list incidents failed", err)
			return
		}
		page := pagination.Cut(rows, limit, func(f gen.BillingIncident) any {
			return incidentPosition{Rank: incidents.Severity(f.Severity).Rank(), At: f.CreatedAt, ID: f.ID}
		})
		out, err := views(ctx, q, page.Items, now)
		if err != nil {
			r.InternalError("list incidents failed", err)
			return
		}
		r.SuccessJSON(billing.ListPage[billing.Incident]{Items: out, Next: page.Next})
	}
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// GetIncident handles GET /v1/merchant/incidents/{id}.
func GetIncident(root RootCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) {
		row, _, ok := loadIncident(r, root)
		if !ok {
			return
		}
		ctx := r.Request.Context()
		out, err := views(ctx, r.State.DB.Gen(ctx), []gen.BillingIncident{row}, incidentNow(r))
		if err != nil {
			r.InternalError("load incident failed", err)
			return
		}
		r.SuccessJSON(out[0])
	}
}

// ListIncidentItems handles GET /v1/merchant/incidents/{id}/items: its items,
// the open ones unless include_cleared, in key order.
func ListIncidentItems(root RootCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) {
		var p billing.IncidentItemListParams
		if !bindList(r, &p, &p.PageRequest) {
			return
		}
		row, _, ok := loadIncident(r, root)
		if !ok {
			return
		}
		limit, err := pagination.Limit(p.PageRequest)
		if err != nil {
			writeRefusal(r, err, "list incident items failed")
			return
		}
		var after string
		if _, err := pagination.Decode(p.Cursor, &after); err != nil {
			writeRefusal(r, err, "list incident items failed")
			return
		}
		ctx := r.Request.Context()
		rows, err := r.State.DB.Gen(ctx).ListIncidentItems(ctx, gen.ListIncidentItemsParams{IncidentID: row.ID, IncludeCleared: p.IncludeCleared,
			After: after, RowLimit: pagination.Fetch(limit)})
		if err != nil {
			r.InternalError("list incident items failed", err)
			return
		}
		page := pagination.Cut(rows, limit, func(i gen.BillingIncidentItem) any { return i.Key })
		r.SuccessJSON(pagination.Map(page, incidents.ItemView))
	}
}

// AcknowledgeIncident handles POST /v1/merchant/incidents/{id}/acknowledge:
// someone is on the open incident.
func AcknowledgeIncident(root RootCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) {
		row, mid, ok := loadIncident(r, root)
		if !ok {
			return
		}
		ctx := r.Request.Context()
		q := r.State.DB.Gen(ctx)
		if _, err := q.AcknowledgeIncidents(ctx, gen.AcknowledgeIncidentsParams{Actor: resolveActorIdentity(r), Ids: []uuid.UUID{row.ID}, MerchantID: scopeOf(mid)}); err != nil {
			r.InternalError("acknowledge incident failed", err)
			return
		}
		answerIncident(r, row.ID, mid)
	}
}

// SnoozeIncident handles POST /v1/merchant/incidents/{id}/snooze: the open
// incident hides until a time (null wakes it), unless it grows graver.
func SnoozeIncident(root RootCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) {
		var req billing.SnoozeIncidentParams
		if !r.BindJSON(&req) {
			return
		}
		if req.Until != nil && !req.Until.After(incidentNow(r)) {
			r.APIError(api.Coded(billing.CodeInvalidParam, "until must be in the future, or null to wake it").WithParam("until"))
			return
		}
		row, mid, ok := loadIncident(r, root)
		if !ok {
			return
		}
		ctx := r.Request.Context()
		q := r.State.DB.Gen(ctx)
		if _, err := q.SnoozeIncidents(ctx, gen.SnoozeIncidentsParams{Until: req.Until, Actor: resolveActorIdentity(r), Ids: []uuid.UUID{row.ID}, MerchantID: scopeOf(mid)}); err != nil {
			r.InternalError("snooze incident failed", err)
			return
		}
		answerIncident(r, row.ID, mid)
	}
}

// DismissIncident handles POST /v1/merchant/incidents/{id}/dismiss: a person
// accepts the open incident, saying why; with item, dismisses that one item,
// which is never raised again.
func DismissIncident(root RootCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) {
		var req billing.DismissIncidentParams
		if !r.BindJSON(&req) {
			return
		}
		reason, item := strings.TrimSpace(req.Reason), strings.TrimSpace(req.Item)
		if reason == "" {
			r.APIError(api.Coded(billing.CodeInvalidParam, "a dismissal says why").WithParam("reason"))
			return
		}
		row, mid, ok := loadIncident(r, root)
		if !ok || !personResolvable(r, row) {
			return
		}
		t, _ := incidents.Lookup(row.Type)
		ctx, actor := r.Request.Context(), resolveActorIdentity(r)
		q := r.State.DB.Gen(ctx)
		if item != "" {
			dismissed, err := incidents.DismissItem(ctx, q, mid, row.ID, item, actor, reason)
			if err != nil {
				r.InternalError("dismiss incident item failed", err)
				return
			}
			if !dismissed {
				r.APIError(api.Coded(billing.CodeInvalidParam, "the incident holds no open item "+item).WithParam("item"))
				return
			}
			answerIncident(r, row.ID, mid)
			return
		}
		if t.Kept {
			r.ErrorCode(billing.CodeIncidentNotActionable, "its items are provider facts no read restores: fix their cause, or dismiss one item saying why")
			return
		}
		if _, err := incidents.Close(ctx, q, mid, row.ID, incidents.StateDismissed, actor, reason); errors.Is(err, pgx.ErrNoRows) {
			r.ErrorCode(billing.CodeResourceConflict, "the incident is not open")
			return
		} else if err != nil {
			r.InternalError("dismiss incident failed", err)
			return
		}
		answerIncident(r, row.ID, mid)
	}
}

// personResolvable refuses what a person does not close here: a proposal (its
// own routes) and a hold (its cause clearing, or a reset: resolveHold).
func personResolvable(r *httprequest.Request, row gen.BillingIncident) bool {
	t, _ := incidents.Lookup(row.Type)
	switch {
	case t.Proposal:
		r.ErrorCode(billing.CodeIncidentIsProposal, "a pull.* incident is a proposal: approve or dismiss it as one")
		return false
	case t.Hold != "":
		r.ErrorCode(billing.CodeIncidentNotActionable, "it holds work until its cause clears: "+t.Fix)
		return false
	}
	return true
}

// HoldCan answers whether the request may resolve a breaker trip or an
// erasure hold, answering the refusal when it may not.
type HoldCan func(r *httprequest.Request, row gen.BillingIncident) bool

// resetHold reports a hold a person resolves: a breaker trip, an erasure hold.
func resetHold(row gen.BillingIncident) bool {
	return row.Type == incidents.HoldBreaker || row.Type == incidents.HoldErasures
}

// ResolveIncident handles POST /v1/merchant/incidents/{id}/resolve: a person
// handled the cause of the open (or dismissed) incident, or of one item. With
// approve, the recommendation of the incident or item runs first; it also
// needs what that action's own routes need, asked of can. A breaker trip or
// an erasure hold resolves only as its reset, for one hold allows.
func ResolveIncident(root RootCan, can StaffCan, hold HoldCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) {
		var req billing.ResolveIncidentParams
		if !r.BindJSON(&req) {
			return
		}
		row, mid, ok := loadIncident(r, root)
		if !ok {
			return
		}
		if resetHold(row) {
			if hold(r, row) {
				resolveHold(r, row, req)
			}
			return
		}
		if !personResolvable(r, row) {
			return
		}
		if t, _ := incidents.Lookup(row.Type); t.Kept {
			r.ErrorCode(billing.CodeIncidentNotActionable, "its items are provider facts no read restores: fix their cause, or dismiss one item saying why")
			return
		}
		if row.State == incidents.StateResolved || req.Approve && row.State != incidents.StateOpen {
			r.ErrorCode(billing.CodeResourceConflict, "the incident is "+row.State)
			return
		}
		ctx, actor := r.Request.Context(), resolveActorIdentity(r)
		reason, item := strings.TrimSpace(req.Reason), strings.TrimSpace(req.Item)
		q := r.State.DB.Gen(ctx)
		var execution map[string]any
		if req.Approve {
			var ok bool
			if execution, item, ok = approve(r, row, mid, item, reason, req.OverrideParams, can); !ok {
				return
			}
		}
		var err error
		switch {
		case item != "":
			err = incidents.ClearItemByPerson(ctx, q, mid, row.ID, item, actor, reason)
			if errors.Is(err, pgx.ErrNoRows) {
				if execution == nil {
					r.APIError(api.Coded(billing.CodeInvalidParam, "the incident holds no open item "+item).WithParam("item"))
					return
				}
				// The approved work cleared its item itself.
				err = nil
			}
		case execution != nil:
			err = resolveApproved(ctx, q, mid, row.ID, actor, reason, execution)
		default:
			_, err = incidents.Close(ctx, q, mid, row.ID, incidents.StateResolved, actor, reason)
			if errors.Is(err, pgx.ErrNoRows) {
				r.ErrorCode(billing.CodeResourceConflict, "the incident is no longer open")
				return
			}
		}
		if err != nil {
			r.InternalError("resolve incident failed", err)
			return
		}
		updated, err := q.GetIncident(ctx, gen.GetIncidentParams{ID: row.ID, MerchantID: scopeOf(mid)})
		if err != nil {
			r.InternalError("incident resolved but failed to reload", err)
			return
		}
		out, err := views(ctx, q, []gen.BillingIncident{updated}, incidentNow(r))
		if err != nil {
			r.InternalError("incident resolved but failed to reload", err)
			return
		}
		if execution == nil {
			execution = map[string]any{}
		}
		r.SuccessJSON(billing.IncidentResolution{Incident: out[0], Execution: execution})
	}
}

// resolveApproved resolves an open incident whose recommendation executed,
// recording the execution under evidence.resolution.
func resolveApproved(ctx context.Context, q *gen.Queries, mid, id uuid.UUID, actor, reason string, execution map[string]any) error {
	raw, err := json.Marshal(execution)
	if err != nil {
		return err
	}
	rows, err := q.ResolveIncidentApproved(ctx, gen.ResolveIncidentApprovedParams{ID: id, MerchantID: mid, ResolvedBy: &actor, Reason: optional(reason), ResolutionEvidence: raw})
	if err != nil {
		return err
	}
	closed := make([]incidents.Closed, 0, len(rows))
	for _, r := range rows {
		closed = append(closed, incidents.Closed{Incident: r, Before: incidents.StateOpen})
	}
	return incidents.Closing(ctx, q, closed)
}

// approve runs the recommendation of the incident's item (the one it holds
// open, unless named), with overrides merged into its params, after asking
// can for what the action's own routes need. A failed run leaves the
// incident open with the error as its reason. It answers what completed and
// the item; on a refusal it has answered.
func approve(r *httprequest.Request, row gen.BillingIncident, mid uuid.UUID, item, reason string, overrideParams json.RawMessage, can StaffCan) (map[string]any, string, bool) {
	ctx := r.Request.Context()
	q := r.State.DB.Gen(ctx)
	if mid == uuid.Nil {
		r.ErrorCode(billing.CodeIncidentNotActionable, "a deployment's incident carries no recommendation to approve")
		return nil, item, false
	}
	evidence := map[string]any{}
	body := row.Evidence
	if item == "" {
		open, err := q.ListIncidentItems(ctx, gen.ListIncidentItemsParams{IncidentID: row.ID, RowLimit: 2})
		if err != nil {
			r.InternalError("load incident items failed", err)
			return nil, item, false
		}
		if len(open) > 1 {
			r.APIError(api.Coded(billing.CodeInvalidParam, "the incident holds several items: name the one to approve").WithParam("item"))
			return nil, item, false
		}
		if len(open) == 1 {
			item, body = open[0].Key, open[0].Body
		}
	} else {
		it, err := q.GetOpenIncidentItem(ctx, gen.GetOpenIncidentItemParams{IncidentID: row.ID, Key: item})
		if errors.Is(err, pgx.ErrNoRows) {
			r.APIError(api.Coded(billing.CodeInvalidParam, "the incident holds no open item "+item).WithParam("item"))
			return nil, item, false
		}
		if err != nil {
			r.InternalError("load incident item failed", err)
			return nil, item, false
		}
		body = it.Body
	}
	if len(body) > 0 {
		_ = json.Unmarshal(body, &evidence)
	}
	rec, hasRec := recommend.FromEvidence(evidence)
	if !hasRec {
		r.ErrorCode(billing.CodeIncidentNotActionable, "")
		return nil, item, false
	}
	keys, known := IncidentActionRoutes[rec.Action]
	if !known {
		r.ErrorCode(billing.CodeIncidentNotActionable, "the recommendation names an action this version does not authorize")
		return nil, item, false
	}
	if err := staffCanAll(r, can, keys, 1); err != nil {
		refuseStaffCan(r, err)
		return nil, item, false
	}
	overrides, err := recommend.DecodeParams(overrideParams)
	var params map[string]any
	if err == nil {
		params, err = recommend.ApplyOverrides(rec.Params, overrides)
	}
	if err != nil {
		r.APIError(api.Coded(billing.CodeInvalidParam, "invalid override_params: "+err.Error()).WithParam("override_params"))
		return nil, item, false
	}
	execution, execErr := executeIncidentAction(r, row, item, rec.Action, params, reason)
	if execErr != nil {
		// A partial failure: the incident stays open, the error (and what
		// completed) appended to its reason.
		note := "approve by " + resolveActorIdentity(r) + " failed: " + execErr.Error()
		if len(execution) > 0 {
			note += " (completed: " + compactJSON(execution) + ")"
		}
		if _, nerr := q.AppendIncidentReason(ctx, gen.AppendIncidentReasonParams{ID: row.ID, MerchantID: mid, Note: note}); nerr != nil {
			r.InternalError("execution failed and the failure note could not be recorded", errors.Join(execErr, nerr))
			return nil, item, false
		}
		setRetryAfter(r, execErr)
		r.APIError(incidentActionRefusal(execErr))
		return nil, item, false
	}
	return execution, item, true
}

// answerIncident answers the incident as it now stands.
func answerIncident(r *httprequest.Request, id, mid uuid.UUID) {
	ctx := r.Request.Context()
	q := r.State.DB.Gen(ctx)
	row, err := q.GetIncident(ctx, gen.GetIncidentParams{ID: id, MerchantID: scopeOf(mid)})
	if err != nil {
		r.InternalError("reload incident failed", err)
		return
	}
	out, err := views(ctx, q, []gen.BillingIncident{row}, incidentNow(r))
	if err != nil {
		r.InternalError("reload incident failed", err)
		return
	}
	r.SuccessJSON(out[0])
}

// scopeOf is a merchant's id, or nil for the deployment's.
func scopeOf(mid uuid.UUID) *uuid.UUID {
	if mid == uuid.Nil {
		return nil
	}
	return &mid
}

// resolveActorIdentity is who acted: the admitted staff member's subject,
// person or machine.
func resolveActorIdentity(r *httprequest.Request) string {
	if staff, ok := r.Staff(); ok {
		return staff.Subject
	}
	return "unknown"
}

// resolveHold resets an open breaker trip or erasure hold for the person
// the route admitted, saying why: what it held runs, and its windows or
// budget restart. The person whose action opened it cannot.
func resolveHold(r *httprequest.Request, row gen.BillingIncident, req billing.ResolveIncidentParams) {
	reason := strings.TrimSpace(req.Reason)
	switch {
	case req.Approve || strings.TrimSpace(req.Item) != "":
		r.APIError(api.Coded(billing.CodeInvalidParam, "a hold resolves whole, approving nothing").WithParam("item"))
		return
	case reason == "" || len(reason) > 2000:
		r.APIError(api.Coded(billing.CodeInvalidParam, "resolving a hold says why (at most 2000 bytes)").WithParam("reason"))
		return
	case r.State.DestructiveAdmissions == nil:
		r.ErrorCode(billing.CodeServiceUnavailable, "destructive admissions unavailable")
		return
	}
	ctx := r.Request.Context()
	actor, err := destructive.ActorFromContext(ctx)
	if err != nil {
		r.ErrorCode(billing.CodePermissionRequired, "")
		return
	}
	bound, err := merchant.Require(ctx)
	if err != nil {
		r.ErrorCode(billing.CodePermissionRequired, "")
		return
	}
	reset, err := r.State.DestructiveAdmissions.Reset(ctx, bound.UUID(), row, actor, reason)
	switch {
	case errors.Is(err, destructive.ErrSelfClear):
		r.ErrorCode(billing.CodePermissionRequired, "the person whose action opened a hold cannot resolve it")
		return
	case errors.Is(err, destructive.ErrHoldEnded):
		r.ErrorCode(billing.CodeResourceConflict, "the hold already ended")
		return
	case err != nil:
		writeRefusal(r, err, "resolve hold failed")
		return
	}
	out, err := views(ctx, r.State.DB.Gen(ctx), []gen.BillingIncident{reset}, incidentNow(r))
	if err != nil {
		r.InternalError("hold resolved but failed to reload", err)
		return
	}
	r.SuccessJSON(billing.IncidentResolution{Incident: out[0], Execution: map[string]any{}})
}
