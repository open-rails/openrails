package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/reconcile"
	billingservice "github.com/open-rails/openrails/internal/service"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/modules/productaccess"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

// ActOnIncident handles POST /v1/merchant/incidents/{id}/actions/{action}: a
// person approves one of the open incident's actions, saying why. It needs
// the action's own permission pair (can), re-checks the facts it acts on
// before anything is sent (incident_facts_moved when they moved), and
// records on each item who approved it: the item clears once its work
// completes. A hold's release and discard act on the operations it holds.
func ActOnIncident(root RootCan, can PermCan, staff StaffCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) {
		var req billing.IncidentActionParams
		if !r.BindJSON(&req) {
			return
		}
		reason := strings.TrimSpace(req.Reason)
		if reason == "" || len(reason) > 1024 {
			r.APIError(api.Coded(billing.CodeInvalidParam, "an action says why (at most 1024 bytes)").WithParam("reason"))
			return
		}
		row, mid, ok := loadIncident(r, root)
		if !ok {
			return
		}
		action := incidents.Action(r.Param("action"))
		t, _ := incidents.Lookup(row.Type)
		spec, known := incidents.Spec(action)
		switch {
		case !known || !t.Offers(action) || mid == uuid.Nil:
			r.ErrorCode(billing.CodeIncidentNotActionable, "a "+row.Type+" incident offers no action "+string(action))
			return
		case row.State != incidents.StateOpen:
			r.ErrorCode(billing.CodeResourceConflict, "the incident is "+row.State)
			return
		}
		if err := can(r, spec.Merchant, spec.Root); err != nil {
			refuseStaffCan(r, err)
			return
		}
		if route, limited := IncidentActionRoutes[action]; limited {
			if err := staff(r, route, incidentActionWeight(req)); err != nil {
				refuseStaffCan(r, err)
				return
			}
		}
		var done []billing.IncidentActionDone
		if spec.On == incidents.OnOperations {
			done, ok = actOnHeld(r, row, mid, action, req, reason)
		} else {
			done, ok = actOnItems(r, row, mid, action, req, reason)
		}
		if !ok {
			return
		}
		ctx := r.Request.Context()
		q := r.State.DB.Gen(ctx)
		updated, err := q.GetIncident(ctx, gen.GetIncidentParams{ID: row.ID, MerchantID: &mid})
		if err != nil {
			r.InternalError("incident acted on but failed to reload", err)
			return
		}
		out, err := views(ctx, q, []gen.BillingIncident{updated}, incidentNow(r))
		if err != nil {
			r.InternalError("incident acted on but failed to reload", err)
			return
		}
		r.SuccessJSON(billing.IncidentActionResult{Incident: out[0], Done: done})
	}
}

// IncidentActionRoutes are the routes whose operation limit an action spends, as
// running their effect.
var IncidentActionRoutes = map[incidents.Action]string{
	incidents.ActionGrantAccess: "POST /v1/admin/product-access",
}

// incidentActionWeight is how many operations an incident action spends
// against its route's rate limit: one per named item (clamped to
// billing.MaxBatchItems), or one when items is omitted.
func incidentActionWeight(req billing.IncidentActionParams) int64 {
	if len(req.Items) == 0 {
		return 1
	}
	return int64(min(len(req.Items), billing.MaxBatchItems))
}

// actionDone is what an action did to one item: its execution, and the
// provider operations it queued (none: the work completed), or why it left
// it.
type actionDone struct {
	execution map[string]any
	intents   []uuid.UUID
	skipped   string
}

// factsMoved is a re-check that found the incident's facts no longer hold:
// nothing was sent.
type factsMoved struct{ msg string }

func (e *factsMoved) Error() string { return e.msg }

func factsMovedf(format string, args ...any) error {
	return &factsMoved{msg: fmt.Sprintf(format, args...)}
}

// itemWork runs one item's checked action.
type itemWork func() (actionDone, error)

// itemAction re-checks one open item's facts with its params (its
// recommendation's) and prepares its work, sending nothing: the work runs
// once every named item passed its check.
type itemAction struct {
	check func(r *httprequest.Request, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error)
	// recommended: it acts on what the item's own recommendation names, and
	// is refused on an item that recommends no such action.
	recommended bool
}

var itemActions = map[incidents.Action]itemAction{
	incidents.ActionRefundCharge:           {refundCharge, true},
	incidents.ActionCancelAndRefund:        {cancelAndRefund, true},
	incidents.ActionCancelProviderSchedule: {cancelProviderSchedule, false},
	incidents.ActionRevokeAccess:           {revokeAccess, true},
	incidents.ActionGrantAccess:            {grantAccess, true},
	incidents.ActionCancelOperation:        {cancelOperation, false},
}

// actOnItems re-checks every named item's facts, else the incident's one
// open item's, sending nothing until all of them hold, then acts on each in
// order. An item acted on before with the action answers what its record
// states and is not acted on again. It has answered when it returns false.
func actOnItems(r *httprequest.Request, row gen.BillingIncident, mid uuid.UUID, action incidents.Action, req billing.IncidentActionParams, reason string) ([]billing.IncidentActionDone, bool) {
	act, built := itemActions[action]
	switch {
	case !built:
		r.ErrorCode(billing.CodeIncidentNotActionable, string(action)+" is declared but not built yet")
		return nil, false
	case len(req.Operations) > 0 || req.Expect != nil:
		r.APIError(api.Coded(billing.CodeInvalidParam, string(action)+" acts on items, not operations").WithParam("operations"))
		return nil, false
	}
	items, ok := namedItems(r, row, req.Items)
	if !ok {
		return nil, false
	}
	ctx, actor := r.Request.Context(), resolveActorIdentity(r)
	q := r.State.DB.Gen(ctx)
	done := make([]billing.IncidentActionDone, len(items))
	works := make([]itemWork, len(items))
	for i, item := range items {
		d, replayed, err := recorded(ctx, q, mid, item, action)
		if err != nil {
			r.InternalError("read the item's earlier approval failed", err)
			return nil, false
		}
		if replayed {
			done[i] = d
			continue
		}
		if item.ClearedAt != nil {
			r.APIError(api.Coded(billing.CodeInvalidParam, "the incident holds no open item "+item.Key).WithParam("items"))
			return nil, false
		}
		params, recommended := itemParams(row, item, action)
		if act.recommended && !recommended {
			r.APIError(api.Coded(billing.CodeIncidentNotActionable, "item "+item.Key+" recommends no "+string(action)+"; nothing was sent").WithParam("items"))
			return nil, false
		}
		if works[i], err = act.check(r, row, item, params, reason); err != nil {
			refuseAction(r, row, mid, action, actor, item.Key, err, false, nil)
			return nil, false
		}
	}
	ran := false
	for i, work := range works {
		if work == nil {
			continue
		}
		// What the work commits can end the item's condition, and a converge
		// it sets off can run before Acted: each operation it queues records
		// the approval on the item first (incidents.Queued).
		bound := r.Request
		r.Request = bound.WithContext(incidents.Approving(bound.Context(), row.ID, items[i].Key, action, actor))
		out, err := work()
		r.Request = bound
		if err != nil {
			refuseAction(r, row, mid, action, actor, items[i].Key, err, ran, done[:i])
			return nil, false
		}
		ran = true
		d := billing.IncidentActionDone{Key: items[i].Key, Outcome: billing.IncidentActionCompleted, Operations: []billing.ProviderIntentID{}, Execution: out.execution}
		if d.Execution == nil {
			d.Execution = map[string]any{}
		}
		if out.skipped != "" {
			d.Outcome, d.Detail = billing.IncidentActionSkipped, &out.skipped
			done[i] = d
			continue
		}
		if err := incidents.Acted(ctx, q, mid, row.ID, items[i].Key, action, actor, reason, out.intents); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			r.InternalError("the action ran but could not be recorded", err)
			return nil, false
		}
		if len(out.intents) > 0 {
			d.Outcome, d.Operations = billing.IncidentActionQueued, incidents.Operations(out.intents)
		}
		done[i] = d
	}
	return done, true
}

// refuseAction answers the refusal of item key's action: a re-check that
// found its facts moved (incident_facts_moved), else a failure the incident
// notes. ran: work of the items before it ran; before is what the call did
// to them (metadata done), each answering the same again when named again.
func refuseAction(r *httprequest.Request, row gen.BillingIncident, mid uuid.UUID, action incidents.Action, actor, key string, err error, ran bool, before []billing.IncidentActionDone) {
	sent := "nothing was sent"
	if ran {
		sent = "the items before it were acted on (metadata.done); naming them again answers what they did"
	}
	var out *api.APIError
	var moved *factsMoved
	if errors.As(err, &moved) {
		out = api.Coded(billing.CodeIncidentFactsMoved, "item "+key+": "+moved.msg+"; "+sent).WithParam("items")
	} else {
		ctx := r.Request.Context()
		if nerr := incidents.Failed(ctx, r.State.DB.Gen(ctx), mid, row.ID, action, actor, err); nerr != nil {
			r.Log.ErrorContext(ctx, "incident action: the failure could not be noted", logx.Err(nerr), "incident_id", row.ID)
		}
		setRetryAfter(r, err)
		out = incidentActionRefusal(err)
		out.Message = "item " + key + ": " + out.Message + "; " + sent
	}
	if len(before) > 0 {
		metadata := map[string]any{"done": before}
		for k, v := range out.Metadata {
			metadata[k] = v
		}
		out.Metadata = metadata
	}
	r.APIError(out)
}

// namedItems are the incident's items keys names, open or acted on, else
// its one open item; it has answered when it returns false.
func namedItems(r *httprequest.Request, row gen.BillingIncident, keys []string) ([]gen.BillingIncidentItem, bool) {
	ctx := r.Request.Context()
	q := r.State.DB.Gen(ctx)
	if len(keys) == 0 {
		open, err := q.ListIncidentItems(ctx, gen.ListIncidentItemsParams{IncidentID: row.ID, RowLimit: 2})
		if err != nil {
			r.InternalError("load incident items failed", err)
			return nil, false
		}
		if len(open) != 1 {
			r.APIError(api.Coded(billing.CodeInvalidParam, "name the items to act on: the incident holds "+strconv.Itoa(len(open))+" or more open").WithParam("items"))
			return nil, false
		}
		return open, true
	}
	if len(keys) > billing.MaxBatchItems {
		r.APIError(api.Coded(billing.CodeInvalidParam, fmt.Sprintf("items names 1 to %d items", billing.MaxBatchItems)).WithParam("items"))
		return nil, false
	}
	out := make([]gen.BillingIncidentItem, 0, len(keys))
	seen := map[string]bool{}
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if seen[key] {
			continue
		}
		seen[key] = true
		item, err := q.GetIncidentItem(ctx, gen.GetIncidentItemParams{IncidentID: row.ID, Key: key})
		if errors.Is(err, pgx.ErrNoRows) {
			r.APIError(api.Coded(billing.CodeInvalidParam, "the incident holds no item "+key).WithParam("items"))
			return nil, false
		}
		if err != nil {
			r.InternalError("load incident item failed", err)
			return nil, false
		}
		out = append(out, item)
	}
	return out, true
}

// recorded is what an earlier approval of action on item did, as the item
// records it: completed, queued while an operation it queued may still run,
// or skipped once its work ended without all of it succeeding. False when
// none did, or when a retryable action's every operation failed: it then runs
// again, keyed to this attempt (approvalAttempt).
func recorded(ctx context.Context, q *gen.Queries, mid uuid.UUID, item gen.BillingIncidentItem, action incidents.Action) (billing.IncidentActionDone, bool, error) {
	d := billing.IncidentActionDone{Key: item.Key, Outcome: billing.IncidentActionCompleted, Operations: incidents.Operations(item.IntentIds), Execution: map[string]any{}}
	if item.Action == nil || *item.Action != string(action) {
		return d, false, nil
	}
	if item.ClearedAt != nil || len(item.IntentIds) == 0 {
		return d, true, nil
	}
	status, err := operationStatuses(ctx, q, mid, item.IntentIds)
	if err != nil {
		return d, false, err
	}
	switch end := endOf(item, status); {
	case end.retry && retryable[action]:
		return d, false, nil
	case len(end.failed) > 0:
		detail := "its work did not complete (" + strings.Join(operationNames(end.failed), ", ") + " did not succeed): dismiss it once handled"
		d.Outcome, d.Detail = billing.IncidentActionSkipped, &detail
		return d, true, nil
	}
	for _, id := range item.IntentIds {
		if s, found := status[id]; found && s != intents.StatusSucceeded {
			d.Outcome = billing.IncidentActionQueued
		}
	}
	return d, true, nil
}

// retryable are the actions approved again once their every operation
// failed: each keys its operations to the attempt (approvalAttempt), a refund
// by its incident and attempt (incidentRefundKey), a provider stop by its
// admission (providerStop), so a retry reserves and sends operations of its
// own. Any other's failed item, and one whose work partly succeeded, is
// dismissed, never retried.
var retryable = map[incidents.Action]bool{incidents.ActionRefundCharge: true, incidents.ActionCancelAndRefund: true,
	incidents.ActionCancelProviderSchedule: true}

// failedWork reports an operation that ended without succeeding: final, and
// never reached its provider to effect.
func failedWork(status string) bool {
	return status == intents.StatusFailedTerminal || status == intents.StatusSuperseded || status == intents.StatusExpired
}

// approvalEnd is how an approval's work ended once none of it may still run:
// failed, its operations that ended without succeeding (none while one may
// still run, or when every one succeeded), and retry, whether every one did.
type approvalEnd struct {
	failed []uuid.UUID
	retry  bool
}

// endOf is how the open, acted item's work ended, by its operations'
// statuses. One gone (retention) counts as done, never as failed.
func endOf(item gen.BillingIncidentItem, status map[uuid.UUID]string) approvalEnd {
	if item.Action == nil || item.ClearedAt != nil || len(item.IntentIds) == 0 {
		return approvalEnd{}
	}
	var failed []uuid.UUID
	for _, id := range item.IntentIds {
		switch s, found := status[id]; {
		case !found || s == intents.StatusSucceeded:
		case failedWork(s):
			failed = append(failed, id)
		default:
			return approvalEnd{}
		}
	}
	return approvalEnd{failed: failed, retry: len(failed) == len(item.IntentIds)}
}

// operationNames are ids in their wire spelling.
func operationNames(ids []uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, billing.ProviderIntentID(id).String())
	}
	return out
}

// operationStatuses are the statuses of the merchant's operations ids
// names, by id.
func operationStatuses(ctx context.Context, q *gen.Queries, mid uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	out := map[uuid.UUID]string{}
	if len(ids) == 0 || mid == uuid.Nil {
		return out, nil
	}
	rows, err := q.IntentStatuses(ctx, gen.IntentStatusesParams{MerchantID: mid, Ids: ids})
	if err != nil {
		return nil, err
	}
	for _, in := range rows {
		out[in.ID] = in.Status
	}
	return out, nil
}

// approvalEnds are how the items' approvals ended (endOf), by key, from one
// read of their operations.
func approvalEnds(ctx context.Context, q *gen.Queries, mid uuid.UUID, items []gen.BillingIncidentItem) (map[string]approvalEnd, error) {
	var ids []uuid.UUID
	for _, item := range items {
		if item.Action != nil && item.ClearedAt == nil {
			ids = append(ids, item.IntentIds...)
		}
	}
	status, err := operationStatuses(ctx, q, mid, ids)
	if err != nil {
		return nil, err
	}
	out := map[string]approvalEnd{}
	for _, item := range items {
		out[item.Key] = endOf(item, status)
	}
	return out, nil
}

// itemOffers are the item actions a person may approve on item now: none
// on a deployment's or a closed incident, or an item cleared, or acted on
// unless every operation of its approval failed (retry), and then only a
// retryable action; one its recommendation must name only where it names it.
func itemOffers(row gen.BillingIncident, item gen.BillingIncidentItem, retry bool) []string {
	out := []string{}
	if row.MerchantID == nil || row.State != incidents.StateOpen || item.ClearedAt != nil || item.Action != nil && !retry {
		return out
	}
	t, _ := incidents.Lookup(row.Type)
	for _, action := range t.Actions {
		act, built := itemActions[action]
		if !built || item.Action != nil && !retryable[action] {
			continue
		}
		if _, recommended := itemParams(row, item, action); act.recommended && !recommended {
			continue
		}
		out = append(out, string(action))
	}
	return out
}

// itemParams are the params of the item's own recommendation for action:
// its body's, or the incident's evidence for the item that is the incident's
// subject itself and has no body. False when it recommends no such action:
// another item's recommendation is never this one's.
func itemParams(row gen.BillingIncident, item gen.BillingIncidentItem, action incidents.Action) (map[string]any, bool) {
	raw := item.Body
	if len(raw) == 0 && item.Key == incidents.SubjectKey(row) {
		raw = row.Evidence
	}
	evidence := map[string]any{}
	if len(raw) == 0 || json.Unmarshal(raw, &evidence) != nil {
		return map[string]any{}, false
	}
	rec, ok := recommend.FromEvidence(evidence)
	if !ok || rec.Action != string(action) {
		return map[string]any{}, false
	}
	if rec.Params == nil {
		rec.Params = map[string]any{}
	}
	return rec.Params, true
}

// refundCharge re-reads the charge at its PSP, and that a duplicate
// purchase's kept one stands, then refunds it through the admin refund
// producer, admitted and keyed by the incident.
func refundCharge(r *httprequest.Request, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error) {
	payID, err := paramTypedID(params, "refund_payment_id", billing.ParsePaymentID)
	if err != nil {
		return nil, err
	}
	if err := keptPurchaseStands(r, params); err != nil {
		return nil, err
	}
	if err := rereadCharge(r, payID.UUID()); err != nil {
		return nil, err
	}
	attempt := approvalAttempt(item)
	return func() (actionDone, error) {
		result := map[string]any{}
		if err := admitRefunds(r, row, []uuid.UUID{payID.UUID()}, attempt, params, reason); err != nil {
			return actionDone{}, err
		}
		if err := refundPaymentForIncident(r, row, payID.UUID(), attempt, params, reason, result); err != nil {
			return actionDone{execution: result}, err
		}
		return actionDone{execution: result, intents: queuedRefund(r, row, payID.UUID(), attempt, result)}, nil
	}, nil
}

// keptPurchaseStands refuses the action on a duplicate purchase once the
// purchase it keeps (kept_access_id) ended, or was revoked or refunded: the
// duplicate is gone, and acting would leave the customer none.
func keptPurchaseStands(r *httprequest.Request, params map[string]any) error {
	if paramString(params, "kept_access_id") == "" {
		return nil
	}
	id, err := paramUUID(params, "kept_access_id")
	if err != nil {
		return err
	}
	ctx := r.Request.Context()
	access, err := r.State.EntitlementService.GetAccessByID(ctx, id)
	switch {
	case db.IsNotFound(err):
		return factsMovedf("the purchase kept, access %s, is gone", id)
	case err != nil:
		return fmt.Errorf("re-read the purchase kept, access %s: %w", id, err)
	case !access.IsActiveAt(incidentNow(r)):
		return factsMovedf("the purchase kept, access %s, has ended", id)
	case access.PaymentID == nil:
		return nil
	}
	refunded, err := r.State.PaymentService.GetRefundTotalByPaymentID(ctx, *access.PaymentID)
	if err != nil {
		return fmt.Errorf("re-read the refunds of the purchase kept, payment %s: %w", billing.PaymentID(*access.PaymentID), err)
	}
	if refunded > 0 {
		return factsMovedf("the purchase kept, payment %s, was refunded", billing.PaymentID(*access.PaymentID))
	}
	return nil
}

// rereadCharge refuses a charge its PSP no longer holds settled, or that was
// refunded, voided or charged back there.
func rereadCharge(r *httprequest.Request, paymentID uuid.UUID) error {
	ctx := r.Request.Context()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	payment, err := r.State.PaymentService.GetByID(ctx, paymentID)
	if err != nil {
		return paramErrorf("payment %s not found", billing.PaymentID(paymentID))
	}
	if payment.PspID == nil {
		return paramErrorf("payment %s names no PSP to refund it at", billing.PaymentID(paymentID))
	}
	standing, err := r.State.PullClients().ReadCharge(ctx, mid, *payment.PspID, payment.TransactionID, payment.OccurredAt)
	switch {
	case errors.Is(err, reconcile.ErrUnreadable):
		return paramErrorf("payment %s's PSP cannot be read back: refund it at the provider, then dismiss the item", billing.PaymentID(paymentID))
	case err != nil:
		return fmt.Errorf("re-read charge %s at its PSP: %w", payment.TransactionID, err)
	case !standing.Settled:
		return factsMovedf("the PSP no longer holds charge %s settled", payment.TransactionID)
	case standing.Reversed:
		return factsMovedf("charge %s is already refunded, voided or charged back at the PSP", payment.TransactionID)
	}
	return nil
}

// admitRefunds admits the destructive refunds of payments a call has not
// asked for yet, binding them to the request.
func admitRefunds(r *httprequest.Request, row gen.BillingIncident, payments []uuid.UUID, attempt string, params map[string]any, reason string) error {
	if r.State.DestructiveAdmissions == nil {
		return errors.New("destructive incident admission is not wired")
	}
	ctx := r.Request.Context()
	billingSvc, err := billingservice.New(r.Log, r.State)
	if err != nil {
		return err
	}
	request, err := incidentRefundRequest(params, reason)
	if err != nil {
		return err
	}
	var commands []destructive.Command
	for _, id := range payments {
		key := incidentRefundKey(row.ID, id, attempt)
		if found, err := billingSvc.RefundReplayed(ctx, id, key); err != nil {
			return err
		} else if found {
			continue
		}
		command, err := billingSvc.RefundCommand(ctx, id, request, key)
		if err != nil {
			return err
		}
		commands = append(commands, command)
	}
	if len(commands) == 0 {
		return nil
	}
	actions, err := r.State.DestructiveAdmissions.AdmitBatch(ctx, commands)
	if err != nil {
		return err
	}
	r.Request = r.Request.WithContext(destructive.BindPreparedActions(ctx, actions))
	return nil
}

// queuedRefund is the refund operation of payment an action queued, none
// when its refund completed or none was asked.
func queuedRefund(r *httprequest.Request, row gen.BillingIncident, payment uuid.UUID, attempt string, result map[string]any) []uuid.UUID {
	if result["refund"] != "queued" {
		return nil
	}
	ctx := r.Request.Context()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil
	}
	in, err := r.State.DB.Gen(ctx).GetProviderIntentByIdempotencyKey(ctx, gen.GetProviderIntentByIdempotencyKeyParams{MerchantID: mid.UUID(),
		IdempotencyKey: intents.RefundIdempotencyKey(payment, incidentRefundKey(row.ID, payment, attempt))})
	if err != nil {
		return nil
	}
	return []uuid.UUID{in.ID}
}

// queuedCancel is the provider cancel of subscription an action's cancel
// queued, none when it queued none.
func queuedCancel(r *httprequest.Request, subscription string, result map[string]any) []uuid.UUID {
	id, err := billing.ParseSubscriptionID(subscription)
	if result["provider_cancel"] != "queued" || err != nil {
		return nil
	}
	ctx := r.Request.Context()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil
	}
	sub, err := r.State.SubscriptionRepo.GetByID(ctx, id.UUID())
	if err != nil {
		return nil
	}
	typ, ok := intents.ProviderCancelType(sub)
	if !ok {
		return nil
	}
	in, err := r.State.DB.Gen(ctx).LatestSubscriptionIntent(ctx, gen.LatestSubscriptionIntentParams{MerchantID: mid.UUID(), SubscriptionID: sub.ID, IntentType: typ})
	if err != nil {
		return nil
	}
	return []uuid.UUID{in}
}

// cancelAndRefund cancels a duplicate of the kept subscription its params
// name and refunds its charges since that began, each re-read at its PSP
// first and what the duplicate keeps re-checked (checkDuplicate). A retry
// keys its refunds and its provider stop to the attempt.
func cancelAndRefund(r *httprequest.Request, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error) {
	plan, err := checkDuplicate(r, row, item, params)
	if err != nil {
		return nil, err
	}
	return func() (actionDone, error) {
		result := map[string]any{}
		err := executeCancelDuplicate(r, row, plan, reason, result)
		return actionDone{execution: result, intents: queuedDuplicate(r, row, plan.attempt, result)}, err
	}, nil
}

// queuedDuplicate is every operation a duplicate's cancel queued: its
// refunds, keyed to attempt, and its provider cancel.
func queuedDuplicate(r *httprequest.Request, row gen.BillingIncident, attempt string, result map[string]any) []uuid.UUID {
	subscription, _ := result["subscription_id"].(string)
	out := queuedCancel(r, subscription, result)
	refunds, _ := result["refunds"].([]map[string]any)
	for _, o := range refunds {
		id, _ := o["payment_id"].(string)
		if pay, err := billing.ParsePaymentID(id); err == nil {
			out = append(out, queuedRefund(r, row, pay.UUID(), attempt, o)...)
		}
	}
	return out
}

// cancelProviderSchedule re-reads the ended subscription's schedule at its
// provider, then queues its stop there, admitted as the person's cancel.
func cancelProviderSchedule(r *httprequest.Request, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error) {
	ctx := r.Request.Context()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	subID, err := itemSubscription(item, params)
	if err != nil {
		return nil, err
	}
	sub, err := r.State.SubscriptionRepo.GetByID(ctx, subID)
	if err != nil {
		return nil, paramErrorf("subscription %s not found", billing.SubscriptionID(subID))
	}
	if sub.Status.Live() {
		return nil, factsMovedf("subscription %s is live again", billing.SubscriptionID(subID))
	}
	if _, ok := intents.ProviderCancelType(sub); !ok {
		return nil, paramErrorf("no provider schedule bills subscription %s", billing.SubscriptionID(subID))
	}
	if err := stopPending(ctx, r.State.DB.Gen(ctx), sub); err != nil {
		return nil, err
	}
	live, err := scheduleBills(r, mid, sub)
	if err != nil {
		return nil, err
	}
	if !live {
		return nil, factsMovedf("the provider no longer bills schedule %s", sub.RailSubscriptionID)
	}
	if r.State.DestructiveAdmissions == nil {
		return nil, errors.New("destructive incident admission is not wired")
	}
	command, err := providerStop(ctx, row, item, incidents.ActionCancelProviderSchedule, mid, sub, approvalAttempt(item))
	if err != nil {
		return nil, err
	}
	return func() (actionDone, error) {
		intent, err := stopProviderSchedule(r, row, command, sub, reason)
		if err != nil {
			return actionDone{}, err
		}
		return actionDone{execution: map[string]any{"subscription_id": command.Target, "provider_cancel": "queued"}, intents: []uuid.UUID{intent}}, nil
	}, nil
}

// scheduleBills re-reads at its provider whether sub's schedule still bills;
// a PSP that cannot be read back, or a schedule it states no status for,
// refuses.
func scheduleBills(r *httprequest.Request, mid billing.MerchantID, sub *models.Subscription) (bool, error) {
	live, err := r.State.PullClients().ScheduleLive(r.Request.Context(), mid, sub)
	switch {
	case errors.Is(err, reconcile.ErrUnreadable):
		return false, paramErrorf("its PSP cannot be read back: stop schedule %s at the provider, then dismiss the item", sub.RailSubscriptionID)
	case errors.Is(err, reconcile.ErrNoStatus):
		return false, paramErrorf("its provider states no status for schedule %s: stop it there if it bills, then dismiss the item", sub.RailSubscriptionID)
	case err != nil:
		return false, fmt.Errorf("re-read schedule %s at its provider: %w", sub.RailSubscriptionID, err)
	}
	return live, nil
}

// stopPending refuses a stop of sub's provider schedule while another may
// still run (a customer's deferred delete, a cancel's): it would be a second.
func stopPending(ctx context.Context, q *gen.Queries, sub *models.Subscription) error {
	id, err := q.PendingProviderStop(ctx, gen.PendingProviderStopParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("read the pending stops of %s: %w", billing.SubscriptionID(sub.ID), err)
	}
	return factsMovedf("a stop of schedule %s is queued already (operation %s)", sub.RailSubscriptionID, billing.ProviderIntentID(id))
}

// providerStop is the person's admitted stop of sub's provider schedule for
// an item of the incident, by action: keyed on the item and its target, and
// on attempt for a retry. A replay finds the stop it queued; a retry is a
// new admission, whose id keys a stop of its own (intents.ProviderCancelKey).
func providerStop(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, action incidents.Action, mid billing.MerchantID, sub *models.Subscription, attempt string) (destructive.Command, error) {
	actor, err := destructive.ActorFromContext(ctx)
	if err != nil {
		return destructive.Command{}, err
	}
	target := billing.SubscriptionID(sub.ID).String()
	digest := destructive.Digest([]any{row.ID, item.Key, target})
	key := "incident:" + string(action) + ":" + digest
	if attempt != "" {
		key += ":after:" + attempt
	}
	return destructive.Command{MerchantID: mid.UUID(), Kind: destructive.CancelSubscription, Target: target, Units: 1, Actor: actor, Digest: digest, Key: key}, nil
}

// stopProviderSchedule queues the stop of sub's provider schedule under
// command, unless its subscription is live again, and answers the operation:
// the one command queued before, on a replay. Another person's approval of
// the same stop answers resource_conflict.
func stopProviderSchedule(r *httprequest.Request, row gen.BillingIncident, command destructive.Command, sub *models.Subscription, reason string) (uuid.UUID, error) {
	var intent uuid.UUID
	err := destructive.RunLocal(r.Request.Context(), r.State.DB, r.State.DestructiveAdmissions, command, func(ctx context.Context, _ pgx.Tx, txdb *db.DB) (bool, error) {
		locked, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, sub.ID)
		if err != nil {
			return false, err
		}
		if locked.Status.Live() {
			return false, factsMovedf("subscription %s is live again", billing.SubscriptionID(sub.ID))
		}
		// The stop this admission queued before: a replay.
		if key, ok := intents.ProviderCancelKey(ctx, locked); ok {
			in, err := txdb.Gen(ctx).GetProviderIntentByIdempotencyKey(ctx, gen.GetProviderIntentByIdempotencyKeyParams{MerchantID: command.MerchantID, IdempotencyKey: key})
			if err == nil {
				intent = in.ID
				return false, nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return false, err
			}
		}
		if err := stopPending(ctx, txdb.Gen(ctx), locked); err != nil {
			return false, err
		}
		why := "incident " + billing.IncidentID(row.ID).String() + ": " + reason
		if err := intents.NewProviderCancelScheduler(txdb, intents.OriginAdmin, why).ScheduleProviderCancel(ctx, locked, incidentNow(r)); err != nil {
			return false, err
		}
		key, _ := intents.ProviderCancelKey(ctx, locked)
		in, err := txdb.Gen(ctx).GetProviderIntentByIdempotencyKey(ctx, gen.GetProviderIntentByIdempotencyKeyParams{MerchantID: command.MerchantID, IdempotencyKey: key})
		if err != nil {
			return false, fmt.Errorf("read the queued provider cancel: %w", err)
		}
		intent = in.ID
		return true, nil
	})
	if errors.Is(err, destructive.ErrConflict) {
		return uuid.Nil, api.Coded(billing.CodeResourceConflict, "another person approved this item's stop: read the incident again")
	}
	return intent, err
}

// itemSubscription is the subscription an item names: its params', else its
// key ("<uuid>" or "subscription:<uuid>").
func itemSubscription(item gen.BillingIncidentItem, params map[string]any) (uuid.UUID, error) {
	if id, ok, err := paramOptionalTypedID(params, "subscription_id", billing.ParseSubscriptionID); err != nil || ok {
		return id.UUID(), err
	}
	id, err := uuid.Parse(strings.TrimPrefix(item.Key, "subscription:"))
	if err != nil {
		return uuid.Nil, paramErrorf("item %s names no subscription", item.Key)
	}
	return id, nil
}

// revokeAccess ends one product-access window (as of a time), or what a
// live subscription grants.
func revokeAccess(r *httprequest.Request, _ gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, _ string) (itemWork, error) {
	if _, ok := params["access_id"]; ok {
		if _, err := paramUUID(params, "access_id"); err != nil {
			return nil, err
		}
		return func() (actionDone, error) {
			result := map[string]any{}
			return actionDone{execution: result}, executeRevokeProductAccess(r, params, result)
		}, nil
	}
	ctx := r.Request.Context()
	subID, err := itemSubscription(item, params)
	if err != nil {
		return nil, err
	}
	customer, err := paramUUID(params, "customer_id")
	if err != nil {
		return nil, err
	}
	sub, err := r.State.SubscriptionRepo.GetByID(ctx, subID)
	if err != nil {
		return nil, paramErrorf("subscription %s not found", billing.SubscriptionID(subID))
	}
	if !sub.Status.Live() {
		return nil, factsMovedf("subscription %s has ended", billing.SubscriptionID(subID))
	}
	return func() (actionDone, error) {
		if err := r.State.EntitlementService.RevokeSourcesForSubscriptionAsOf(ctx, customer.String(), subID, incidentNow(r), models.AccessRevokeChargeback,
			models.AccessSourceSubscription, models.AccessSourceGrace); err != nil {
			return actionDone{}, err
		}
		return actionDone{execution: map[string]any{"subscription_id": billing.SubscriptionID(subID).String(), "access": "revoked"}}, nil
	}, nil
}

// grantAccess grants the product the item names free.
func grantAccess(r *httprequest.Request, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, _ string) (itemWork, error) {
	if _, err := paramUUID(params, "customer_id"); err != nil {
		return nil, err
	}
	if _, err := paramTypedID(params, "product_id", billing.ParseProductID); err != nil {
		return nil, err
	}
	return func() (actionDone, error) {
		result := map[string]any{}
		return actionDone{execution: result}, executeGrantProduct(r, row, item.Key, params, result)
	}, nil
}

// cancelOperation cancels the provider operation an item names, unless it
// may have reached its provider.
func cancelOperation(r *httprequest.Request, _ gen.BillingIncident, item gen.BillingIncidentItem, _ map[string]any, reason string) (itemWork, error) {
	id, err := uuid.Parse(item.Key)
	if err != nil {
		return nil, paramErrorf("item %s names no provider operation", item.Key)
	}
	return func() (actionDone, error) {
		ctx := destructive.BindAdmissions(r.Request.Context(), r.State.DestructiveAdmissions)
		out, err := intents.NewStore(r.State.DB).Cancel(ctx, intents.CancelRequest{Filter: intents.CancelFilter{IDs: []uuid.UUID{id}}, Reason: reason})
		if err != nil {
			return actionDone{}, err
		}
		op := billing.ProviderIntentID(id).String()
		if len(out.Canceled) == 0 {
			return actionDone{skipped: "operation " + op + " may be running or have reached its provider: it is read back there"}, nil
		}
		return actionDone{execution: map[string]any{"operation_id": op, "canceled": true}}, nil
	}, nil
}

// actOnHeld releases (approves) or discards (cancels) the operations a hold
// holds: those named, else every one parked on it, which must number the
// person's expect. It has answered when it returns false.
func actOnHeld(r *httprequest.Request, row gen.BillingIncident, mid uuid.UUID, action incidents.Action, req billing.IncidentActionParams, reason string) ([]billing.IncidentActionDone, bool) {
	ctx := destructive.BindAdmissions(r.Request.Context(), r.State.DestructiveAdmissions)
	q := r.State.DB.Gen(ctx)
	switch {
	case len(req.Items) > 0:
		r.APIError(api.Coded(billing.CodeInvalidParam, string(action)+" acts on the operations the hold holds, not items").WithParam("items"))
		return nil, false
	case len(req.Operations) > billing.MaxBatchItems:
		r.APIError(api.Coded(billing.CodeInvalidParam, fmt.Sprintf("operations names 1 to %d operations", billing.MaxBatchItems)).WithParam("operations"))
		return nil, false
	case len(req.Operations) > 0 && req.Expect != nil:
		r.APIError(api.Coded(billing.CodeInvalidParam, string(action)+" names its operations or expects every one held, not both").WithParam("expect"))
		return nil, false
	case len(req.Operations) == 0 && req.Expect == nil:
		r.APIError(api.Coded(billing.CodeInvalidParam, string(action)+" names its operations, or expects how many the hold holds to act on every one").WithParam("expect"))
		return nil, false
	}
	var ids []uuid.UUID
	var done []billing.IncidentActionDone
	if len(req.Operations) == 0 {
		expect := *req.Expect
		if expect < 0 || expect >= math.MaxInt32 {
			r.APIError(api.Coded(billing.CodeInvalidParam, fmt.Sprintf("expect counts the operations the hold holds: 0 to %d", math.MaxInt32-1)).WithParam("expect"))
			return nil, false
		}
		// One past expect tells a count that grew since it was read.
		held, err := q.ListHeldOperations(ctx, gen.ListHeldOperationsParams{MerchantID: mid, IncidentID: row.ID, RowLimit: int32(expect) + 1})
		if err != nil {
			r.InternalError("list held operations failed", err)
			return nil, false
		}
		if len(held) != expect {
			waiting, err := incidents.Held(ctx, q, row.ID)
			if err != nil {
				r.InternalError("count held operations failed", err)
				return nil, false
			}
			r.APIError(api.Coded(billing.CodeExpectedCountMismatch, fmt.Sprintf("the hold holds %d operations, not %d; %s acted on none", waiting.Operations, expect, action)).
				WithParam("expect").WithMetadata(map[string]any{"count": waiting.Operations}))
			return nil, false
		}
		ids = held
	}
	for _, op := range req.Operations {
		in, err := q.GetProviderIntent(ctx, gen.GetProviderIntentParams{MerchantID: mid, ID: op.UUID()})
		if errors.Is(err, pgx.ErrNoRows) || op.IsZero() {
			r.APIError(api.Coded(billing.CodeInvalidParam, "provider operation "+op.String()+" is not the merchant's").WithParam("operations"))
			return nil, false
		}
		if err != nil {
			r.InternalError("load provider operation failed", err)
			return nil, false
		}
		if in.BlockedBy == nil || *in.BlockedBy != row.ID {
			detail := "the incident does not hold it"
			done = append(done, billing.IncidentActionDone{Key: op.String(), Outcome: billing.IncidentActionSkipped, Operations: []billing.ProviderIntentID{op}, Detail: &detail, Execution: map[string]any{}})
			continue
		}
		ids = append(ids, op.UUID())
	}
	if len(ids) == 0 {
		return done, true
	}
	decided, skipped := map[uuid.UUID]bool{}, map[uuid.UUID]string{}
	if action == incidents.ActionReleaseHeld {
		out, err := intents.NewStore(r.State.DB).Approve(ctx, intents.ApproveRequest{IDs: ids, Reason: reason, At: incidentNow(r)})
		if err != nil {
			writeRefusal(r, err, "release held operations failed")
			return nil, false
		}
		for _, in := range out.Approved {
			decided[in.ID] = true
		}
		for _, in := range out.Skipped {
			skipped[in.ID] = "it is no waiting system operation, or a person approved it before"
		}
	} else {
		out, err := intents.NewStore(r.State.DB).Cancel(ctx, intents.CancelRequest{Filter: intents.CancelFilter{IDs: ids}, Reason: reason})
		if err != nil {
			writeRefusal(r, err, "discard held operations failed")
			return nil, false
		}
		for _, c := range out.Canceled {
			decided[c.Intent.ID] = true
		}
		for _, in := range out.Skipped {
			skipped[in.ID] = "it may be running or have reached its provider"
		}
	}
	for _, id := range ids {
		op := billing.ProviderIntentID(id)
		d := billing.IncidentActionDone{Key: op.String(), Outcome: billing.IncidentActionCompleted, Operations: []billing.ProviderIntentID{op}, Execution: map[string]any{}}
		if !decided[id] {
			why := skipped[id]
			if why == "" {
				why = "it was not decided"
			}
			d.Outcome, d.Detail = billing.IncidentActionSkipped, &why
		}
		done = append(done, d)
	}
	return done, true
}

// incidentParamError marks operator-fixable input problems (bad/missing
// params, unsupported rail).
type incidentParamError struct{ msg string }

func (e *incidentParamError) Error() string { return e.msg }

func paramErrorf(format string, args ...any) error {
	return &incidentParamError{msg: fmt.Sprintf(format, args...)}
}

// incidentActionRefusal answers a failed action: operator input problems are
// invalid_param, a refused refund keeps its code, anything else is
// incident_action_failed. The incident stays open in every case.
func incidentActionRefusal(err error) *api.APIError {
	message := "the action failed; the incident stays open: " + err.Error()
	var param *incidentParamError
	if errors.As(err, &param) {
		return api.Coded(billing.CodeInvalidParam, message)
	}
	if refusal := refusalOf(err); refusal != nil {
		out := *refusal
		out.Message = message
		return &out
	}
	var refusal *api.APIError
	if errors.As(err, &refusal) {
		out := *refusal
		out.Message = message
		return &out
	}
	return api.Coded(billing.CodeIncidentActionFailed, message)
}

func compactJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

// paramAmount parses an `amount` param as an exact positive int64 in native
// units at the payment currency's scale (RefundPaymentParams.Amount): a
// json.Number integer (params decode with UseNumber) or a decimal string. A
// float64 is refused, never truncated.
func paramAmount(raw any) (int64, error) {
	const want = "recommendation param \"amount\" must be a positive integer in native units at the payment currency's scale"
	var text string
	switch v := raw.(type) {
	case json.Number:
		text = v.String()
	case string:
		text = strings.TrimSpace(v)
	case float64, float32:
		return 0, paramErrorf(want + ", not a floating-point value")
	default:
		return 0, paramErrorf(want)
	}
	amount, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, paramErrorf(want+" (got %q)", text)
	}
	if amount <= 0 {
		return 0, paramErrorf(want)
	}
	return amount, nil
}

func paramString(params map[string]any, key string) string {
	if v, ok := params[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func paramUUID(params map[string]any, key string) (uuid.UUID, error) {
	raw := paramString(params, key)
	if raw == "" {
		return uuid.Nil, paramErrorf("recommendation param %q is required", key)
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, paramErrorf("recommendation param %q is not a valid uuid: %s", key, raw)
	}
	return id, nil
}

// paramTypedID reads a typed id param in its wire spelling; the bare UUID is
// refused like everywhere else on the wire.
func paramTypedID[T interface{ IsZero() bool }](params map[string]any, key string, parse func(string) (T, error)) (T, error) {
	var zero T
	raw := paramString(params, key)
	if raw == "" {
		return zero, paramErrorf("recommendation param %q is required", key)
	}
	id, err := parse(raw)
	if err != nil || id.IsZero() {
		return zero, paramErrorf("recommendation param %q is not a valid id: %s", key, raw)
	}
	return id, nil
}

func paramOptionalTypedID[T interface{ IsZero() bool }](params map[string]any, key string, parse func(string) (T, error)) (T, bool, error) {
	var zero T
	if params[key] == nil || paramString(params, key) == "" {
		return zero, false, nil
	}
	id, err := paramTypedID(params, key, parse)
	if err != nil {
		return zero, false, err
	}
	return id, true, nil
}

// executeRevokeProductAccess revokes one product-access window as of a time.
func executeRevokeProductAccess(r *httprequest.Request, params map[string]any, result map[string]any) error {
	svc := r.State.ProductAccessService
	if svc == nil {
		return errors.New("product access service unavailable")
	}
	ctx := r.Request.Context()
	accessID, err := paramUUID(params, "access_id")
	if err != nil {
		return err
	}
	var asOf *time.Time
	if raw := paramString(params, "as_of"); raw != "" {
		parsed, perr := time.Parse(time.RFC3339, raw)
		if perr != nil {
			return paramErrorf("recommendation param \"as_of\" must be RFC3339: %s", raw)
		}
		t := parsed.UTC()
		asOf = &t
	}
	access, err := r.State.EntitlementService.GetAccessByID(ctx, accessID)
	if err != nil {
		return paramErrorf("product access %s not found", accessID)
	}
	if access.RevokedAt != nil {
		result["revoke"] = "noop_already_revoked"
		return nil
	}
	if _, err := svc.RevokeProductAccessAsOf(ctx, accessID, models.AccessRevokeAdmin, asOf); err != nil {
		return fmt.Errorf("revoke product access %s: %w", accessID, err)
	}
	result["revoke"] = "revoked"
	result["access_id"] = accessID.String()
	return nil
}

// executeGrantProduct grants the product free (makes freeloader access
// legitimate), once per incident.
func executeGrantProduct(r *httprequest.Request, incident gen.BillingIncident, item string, params map[string]any, result map[string]any) error {
	svc := productAccessService(r)
	if svc == nil {
		return errors.New("product access service unavailable")
	}
	ctx := r.Request.Context()
	customerID, err := paramUUID(params, "customer_id")
	if err != nil {
		return err
	}
	productID, err := paramTypedID(params, "product_id", billing.ParseProductID)
	if err != nil {
		return err
	}
	admin, ok := r.Staff()
	if !ok {
		return errors.New("missing admin identity")
	}
	grant := productaccess.Grant{CustomerID: customerID, ProductID: productID.UUID(), Reason: models.GrantReasonStaff, Actor: admin.Subject, IdempotencyKey: fmt.Sprintf("incident:%s:%d:%s", incident.ID, incident.Episode, item)}
	if reason := paramString(params, "reason"); reason != "" {
		grant.Note = &reason
		result["reason"] = reason
	}
	window, created, err := svc.GrantProduct(ctx, grant)
	if err != nil {
		return fmt.Errorf("grant product: %w", err)
	}
	result["access_id"] = window.ID.String()
	result["grant_created"] = created
	return nil
}

// refundPaymentForIncident refunds through the admin refund producer, as POST
// /v1/admin/payments/{id}/refunds does, keyed by the incident and attempt
// (incidentRefundKey).
func refundPaymentForIncident(r *httprequest.Request, incident gen.BillingIncident, paymentID uuid.UUID, attempt string, params map[string]any, reason string, result map[string]any) error {
	if r.State.PaymentService == nil {
		return errors.New("payment service unavailable")
	}
	ctx := r.Request.Context()
	if _, err := r.State.PaymentService.GetByID(ctx, paymentID); err != nil {
		return paramErrorf("refund payment %s not found", paymentID)
	}
	request, err := incidentRefundRequest(params, reason)
	if err != nil {
		return err
	}
	idempotencyKey := incidentRefundKey(incident.ID, paymentID, attempt)
	billingSvc, err := billingservice.New(r.Log, r.State)
	if err != nil {
		return err
	}
	refund, settled, err := billingSvc.ExecuteRefund(ctx, paymentID, request, idempotencyKey)
	if err != nil {
		return fmt.Errorf("refund payment %s: %w", paymentID, err)
	}
	result["refund_payment_id"] = billing.PaymentID(paymentID).String()
	if refund != nil {
		result["refund_amount"] = strconv.FormatInt(-refund.Amount, 10)
	}
	if refund != nil {
		result["refund_id"] = refund.ID.String()
	}
	// 201 = executed inline; 202 = queued on the durable intent ledger (the
	// scheduled executor/verifier owns completion — effectively-once).
	if !settled {
		result["refund"] = "queued"
	} else {
		result["refund"] = "completed"
	}
	return nil
}

// incidentRefundKey keys an incident's refund of payment: its first
// approval's, or a retry's after the failed approval whose last operation
// attempt names, so the retry reserves and sends a refund of its own while
// concurrent retries of one failure share one.
func incidentRefundKey(incident, payment uuid.UUID, attempt string) string {
	key := "incident:" + incident.String() + ":refund:" + payment.String()
	if attempt != "" {
		key += ":after:" + attempt
	}
	return key
}

// approvalAttempt is the attempt an approval of item is: none for its first,
// else its failed approval's last operation (a retry runs only once every
// one failed: recorded).
func approvalAttempt(item gen.BillingIncidentItem) string {
	if item.Action == nil || len(item.IntentIds) == 0 {
		return ""
	}
	return item.IntentIds[len(item.IntentIds)-1].String()
}

func incidentRefundRequest(params map[string]any, reason string) (billing.RefundPaymentParams, error) {
	request := billing.RefundPaymentParams{Full: true, Reason: reason}
	if raw, ok := params["amount"]; ok && raw != nil {
		amount, err := paramAmount(raw)
		if err != nil {
			return request, err
		}
		request = billing.RefundPaymentParams{Amount: amount, Reason: reason}
	}
	if revoke, ok := params["revoke_access"].(bool); ok {
		request.RevokeAccess = revoke
	}
	if why := billing.RefundReason(paramString(params, "refund_reason")); why != "" {
		request.RefundReason = why
	}
	return request, nil
}
