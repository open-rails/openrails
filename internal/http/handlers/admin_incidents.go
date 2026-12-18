package handlers

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/incidentactions"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Incidents are the merchant's problems, and with a root: permission the
// deployment's: these endpoints list them and their items and let a person
// acknowledge, snooze, dismiss (with why), resolve one, or approve one of its
// actions (ActOnIncident).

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
	if _, admitted := billingauth.RootFromContext(r.Request.Context()); admitted {
		return uuid.Nil, true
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

// callerIsRoot reports whether the request's caller holds the route's root:
// permission in the root scope. A refusal is no; when authorization cannot
// answer, it has answered 503 and ok is false.
func callerIsRoot(r *httprequest.Request, root RootCan) (isRoot, ok bool) {
	if root == nil {
		return false, true
	}
	err := root(r)
	var gate billingauth.GateError
	if err == nil || errors.As(err, &gate) && gate.Code != "" {
		return err == nil, true
	}
	r.Log.WarnContext(r.Request.Context(), "incidents: could not ask whether the caller holds root", logx.Err(err))
	r.ErrorCode(billing.CodeAuthorizationUnavailable, "")
	return false, false
}

// loadIncident reads the {id} incident: the merchant's, else the
// deployment's when the caller holds root. Ops-audience incidents are hidden
// from non-root callers. Another's is not found.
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
	row, err := q.GetIncident(ctx, gen.GetIncidentParams{ID: id.UUID(), MerchantID: scopeOf(mid)})
	missing := errors.Is(err, pgx.ErrNoRows)
	// Root decides what the merchant's own incidents leave: the
	// deployment's, and an ops-audience one.
	if mid != uuid.Nil && (missing || err == nil && incidents.IsOps(row.Type)) {
		isRoot, ok := callerIsRoot(r, root)
		switch {
		case !ok:
			return gen.BillingIncident{}, uuid.Nil, false
		case !isRoot:
			r.ErrorCode(billing.CodeResourceNotFound, "")
			return gen.BillingIncident{}, uuid.Nil, false
		case missing:
			mid = uuid.Nil
			row, err = q.GetIncident(ctx, gen.GetIncidentParams{ID: id.UUID()})
		}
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
	out, err := incidents.Views(ctx, q, rows, now)
	if err != nil {
		return nil, err
	}
	actor, err := destructive.ActorFromContext(ctx)
	if err == nil {
		for i, row := range rows {
			out[i].HoldOpenedByCaller = resetHold(row) && destructive.HoldOpenedBy(row, actor)
		}
	}
	return out, nil
}

// incidentPosition is the list's keyset: severity rank, then age.
type incidentPosition struct {
	Rank int32     `json:"r"`
	At   time.Time `json:"t"`
	ID   uuid.UUID `json:"i"`
}

// ListIncidents handles GET /v1/incidents: open incidents unless a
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
		if _, isDeploymentRoute := billingauth.RootFromContext(r.Request.Context()); isDeploymentRoute {
			if p.Scope == billing.IncidentScopeMerchant {
				r.APIError(api.Coded(billing.CodeInvalidParam, `scope must be "deployment" for deployment incidents`).WithParam("scope"))
				return
			}
			if !p.PSPID.IsZero() {
				r.APIError(api.Coded(billing.CodeInvalidParam, "psp_id is only supported for merchant incidents").WithParam("psp_id"))
				return
			}
		}
		switch p.Status {
		case "", billing.IncidentOpen, billing.IncidentResolved, billing.IncidentDismissed:
		default:
			r.APIError(api.Coded(billing.CodeInvalidParam, `status must be "open", "resolved" or "dismissed"`).WithParam("status"))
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
		var excludeTypes []string
		if mid != uuid.Nil {
			isRoot, ok := callerIsRoot(r, root)
			if !ok {
				return
			}
			if !isRoot {
				excludeTypes = incidents.OpsTypes()
			}
		}
		if ids != nil {
			rows, err := q.ListIncidentsByIDs(ctx, gen.ListIncidentsByIDsParams{Ids: uuidutil.Of(ids), MerchantID: scopeOf(mid), ExcludeTypes: excludeTypes})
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
		state, typ, severity := optional(string(p.Status)), optional(strings.TrimSpace(p.Type)), optional(strings.TrimSpace(p.Severity))
		var rows []gen.BillingIncident
		if mid == uuid.Nil {
			rows, err = q.ListDeploymentIncidents(ctx, gen.ListDeploymentIncidentsParams{State: state, Type: typ, Severity: severity,
				IncludeSnoozed: p.IncludeSnoozed, NeedsPerson: p.NeedsPerson, Acknowledged: p.Acknowledged, Now: now,
				AfterRank: afterRank, AfterAt: afterAt, AfterID: afterID, RowLimit: pagination.Fetch(limit)})
		} else {
			params := gen.ListIncidentsParams{MerchantID: mid, State: state, Type: typ, ExcludeTypes: excludeTypes, Severity: severity,
				IncludeSnoozed: p.IncludeSnoozed, NeedsPerson: p.NeedsPerson, Acknowledged: p.Acknowledged, Now: now,
				AfterRank: afterRank, AfterAt: afterAt, AfterID: afterID, RowLimit: pagination.Fetch(limit)}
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
		r.SuccessJSON(billing.ListPage[billing.Incident]{Items: out, HasMore: page.HasMore, Next: page.Next})
	}
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// GetIncident handles GET /v1/incidents/{id}.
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

// RetryIncidentNotice requeues one failed publication for the current notice.
func RetryIncidentNotice(root RootCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) {
		row, mid, ok := loadIncident(r, root)
		if !ok {
			return
		}
		jobID, err := strconv.ParseInt(r.Request.PathValue("job_id"), 10, 64)
		if err != nil || jobID <= 0 {
			r.APIError(api.Coded(billing.CodeInvalidParam, "job_id must be a positive River job ID").WithParam("job_id"))
			return
		}
		if err := incidents.RetryNotice(r.Request.Context(), r.State.DB, row.ID, scopeOf(mid), jobID); err != nil {
			writeRefusal(r, err, "retry incident notice failed")
			return
		}
		r.NoContent()
	}
}

// ListIncidentItems handles GET /v1/incidents/{id}/items: its items,
// the open ones unless include_cleared, in key order.
func ListIncidentItems(root RootCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) {
		var p billing.IncidentItemListParams
		if !bindList(r, &p, &p.PageRequest) {
			return
		}
		row, mid, ok := loadIncident(r, root)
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
		ends, err := incidentactions.ApprovalEnds(ctx, r.State.DB.Gen(ctx), mid, page.Items)
		if err != nil {
			r.InternalError("list incident items failed", err)
			return
		}
		r.SuccessJSON(pagination.Map(page, func(i gen.BillingIncidentItem) billing.IncidentItem {
			v, end := incidents.ItemView(i), ends[i.Key]
			v.ActionFailed, v.FailedOperations = len(end.Failed) > 0, incidents.Operations(end.Failed)
			v.Actions = incidentactions.ItemOffers(row, i, end.Retry)
			return v
		}))
	}
}

// AcknowledgeIncident handles POST /v1/incidents/{id}/acknowledge:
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

// SnoozeIncident handles POST /v1/incidents/{id}/snooze: the open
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
		if _, err := q.SnoozeIncidents(ctx, gen.SnoozeIncidentsParams{Until: req.Until, Ids: []uuid.UUID{row.ID}, MerchantID: scopeOf(mid)}); err != nil {
			r.InternalError("snooze incident failed", err)
			return
		}
		answerIncident(r, row.ID, mid)
	}
}

// DismissIncident handles POST /v1/incidents/{id}/dismiss: a person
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

// personResolvable refuses what a person does not close here: a hold (its
// cause clearing, or a reset: resolveHold).
func personResolvable(r *httprequest.Request, row gen.BillingIncident) bool {
	if t, _ := incidents.Lookup(row.Type); t.Hold != "" {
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

// ResolveIncident handles POST /v1/incidents/{id}/resolve: a person
// handled the cause of the open (or dismissed) incident, or of one item. A
// breaker trip or an erasure hold resolves only as its reset, for one hold
// allows.
func ResolveIncident(root RootCan, hold HoldCan) func(r *httprequest.Request) {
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
		if row.State == incidents.StateResolved {
			r.ErrorCode(billing.CodeResourceConflict, "the incident is "+row.State)
			return
		}
		ctx, actor := r.Request.Context(), resolveActorIdentity(r)
		reason, item := strings.TrimSpace(req.Reason), strings.TrimSpace(req.Item)
		q := r.State.DB.Gen(ctx)
		if item != "" {
			err := incidents.ClearItemByPerson(ctx, q, mid, row.ID, item, actor, reason)
			if errors.Is(err, pgx.ErrNoRows) {
				r.APIError(api.Coded(billing.CodeInvalidParam, "the incident holds no open item "+item).WithParam("item"))
				return
			}
			if err != nil {
				r.InternalError("resolve incident failed", err)
				return
			}
		} else if _, err := incidents.Close(ctx, q, mid, row.ID, incidents.StateResolved, actor, reason); errors.Is(err, pgx.ErrNoRows) {
			r.ErrorCode(billing.CodeResourceConflict, "the incident is no longer open")
			return
		} else if err != nil {
			r.InternalError("resolve incident failed", err)
			return
		}
		answerIncident(r, row.ID, mid)
	}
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
	if root, ok := billingauth.RootFromContext(r.Request.Context()); ok {
		return root.Subject
	}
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
	case strings.TrimSpace(req.Item) != "":
		r.APIError(api.Coded(billing.CodeInvalidParam, "a hold resolves whole").WithParam("item"))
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
	bound, _ := merchant.FromContext(ctx)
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
	r.SuccessJSON(out[0])
}
